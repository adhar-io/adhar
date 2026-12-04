package provider

import (
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/types"
)

// GPU nodes on kubeadm compute mode.
//
// A cloud's managed Kubernetes ships an NVIDIA node image; a raw instance is
// plain Ubuntu, so the models pool's GPU node gets three things here, before
// its kubelet registers (EnableWorkerKubelet → prepareGPUNode):
//
//  1. the NVIDIA datacenter driver (580 server branch, open kernel modules —
//     NVIDIA's recommendation from Turing on, and what A100/H100 run), from
//     Ubuntu's own archive, prebuilt signed modules first, DKMS as fallback;
//  2. the NVIDIA Container Toolkit, pinned, from NVIDIA's apt repository;
//  3. containerd's default runtime switched to nvidia (`nvidia-ctk runtime
//     configure --set-as-default`), so the device plugin and every model pod
//     see the GPU without a RuntimeClass the Model composition would have to
//     name.
//
// It runs on every models-pool machine and decides from the HARDWARE whether
// it is a GPU node (`lspci -d 10de:`), not from the machine type: the scale
// path (the node autoscaler, `adhar cluster scale`) knows only a machine name,
// and a GPU type set by gpuMachineType that no table lists must still work. A
// CPU models node runs the probe and nothing else.
//
// The GPU node then registers with nvidia.com/gpu.present=true — the label the
// Model composition keys vLLM on — and the NVIDIA device plugin DaemonSet
// (NVIDIADevicePluginManifest, applied by `adhar up`) advertises
// nvidia.com/gpu on it.

// Pinned NVIDIA software. Each was verified to exist on 2026-12-05:
//   - driver: nvidia-headless-580-server-open / nvidia-utils-580-server
//     580.196.07 in noble-updates/restricted (and the jammy server branch);
//   - toolkit: nvidia-container-toolkit 1.20.2-1 in
//     https://nvidia.github.io/libnvidia-container/stable/deb;
//   - device plugin: nvcr.io/nvidia/k8s-device-plugin:v0.20.2 (Apache-2.0).
const (
	NVIDIADriverBranch       = "580-server-open"
	NVIDIAUtilsPackage       = "nvidia-utils-580-server"
	NVIDIAToolkitVersion     = "1.20.2-1"
	NVIDIADevicePluginImage  = "nvcr.io/nvidia/k8s-device-plugin:v0.20.2"
	gpuPresentMarker         = "ADHAR_GPU=present"
	gpuAbsentMarker          = "ADHAR_GPU=none"
	gpuPrepareTimeout        = 25 * time.Minute
	nvidiaToolkitRepoBaseURL = "https://nvidia.github.io/libnvidia-container"
)

// gpuNodeScript is what prepareGPUNode runs, as root. Idempotent: a node that
// already has a working driver and toolkit only re-asserts the containerd
// runtime. It prints exactly one of the two markers last.
var gpuNodeScript = `set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
APT_WAIT="` + aptLockWait + `"
if ! command -v lspci >/dev/null 2>&1; then apt-get $APT_WAIT install -y pciutils >/dev/null; fi
if ! lspci -d 10de: 2>/dev/null | grep -qiE '3d controller|vga|display'; then
  echo "` + gpuAbsentMarker + `"
  exit 0
fi
# 1. Driver — prebuilt signed modules for the running kernel when the archive
# has them, DKMS otherwise.
if ! nvidia-smi -L >/dev/null 2>&1; then
  apt-get $APT_WAIT update -q
  if ! apt-get $APT_WAIT install -y --no-install-recommends \
      "linux-modules-nvidia-` + NVIDIADriverBranch + `-$(uname -r)" \
      "nvidia-headless-no-dkms-` + NVIDIADriverBranch + `" ` + NVIDIAUtilsPackage + `; then
    apt-get $APT_WAIT install -y --no-install-recommends "linux-headers-$(uname -r)" \
      "nvidia-headless-` + NVIDIADriverBranch + `" ` + NVIDIAUtilsPackage + `
  fi
  modprobe nvidia
  nvidia-smi -pm 1 >/dev/null 2>&1 || true
fi
nvidia-smi -L
# 2. Container toolkit, pinned.
if ! dpkg-query -W -f='${Version}' nvidia-container-toolkit 2>/dev/null | grep -qx '` + NVIDIAToolkitVersion + `'; then
  curl -fsSL ` + nvidiaToolkitRepoBaseURL + `/gpgkey | gpg --dearmor --yes -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg
  curl -fsSL ` + nvidiaToolkitRepoBaseURL + `/stable/deb/nvidia-container-toolkit.list \
    | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' \
    > /etc/apt/sources.list.d/nvidia-container-toolkit.list
  apt-get $APT_WAIT update -q
  apt-get $APT_WAIT install -y --allow-downgrades \
    nvidia-container-toolkit=` + NVIDIAToolkitVersion + ` nvidia-container-toolkit-base=` + NVIDIAToolkitVersion + ` \
    libnvidia-container-tools=` + NVIDIAToolkitVersion + ` libnvidia-container1=` + NVIDIAToolkitVersion + `
  apt-mark hold nvidia-container-toolkit nvidia-container-toolkit-base libnvidia-container-tools libnvidia-container1
fi
# 3. containerd: nvidia as the DEFAULT runtime on this node only.
nvidia-ctk runtime configure --runtime=containerd --set-as-default
systemctl restart containerd
echo "` + gpuPresentMarker + `"
`

// GPUNodeScript is the script prepareGPUNode runs (exposed for tests and for
// an operator preparing a node by hand).
func GPUNodeScript() string { return gpuNodeScript }

// gpuFoundIn reads the script's verdict from its output: the LAST marker wins,
// and no marker is an error (the script died before deciding).
func gpuFoundIn(out string) (bool, error) {
	p, a := strings.LastIndex(out, gpuPresentMarker), strings.LastIndex(out, gpuAbsentMarker)
	switch {
	case p < 0 && a < 0:
		return false, fmt.Errorf("GPU node preparation printed no verdict (output: %s)", LastLines(out, 10))
	case p > a:
		return true, nil
	default:
		return false, nil
	}
}

// prepareGPUNode runs the GPU preparation on a models-pool machine over SSH and
// reports whether it has a GPU.
var prepareGPUNode = func(signer ssh.Signer, user, ip string) (bool, error) {
	out, err := SSHRun(signer, user, ip, gpuNodeScript, gpuPrepareTimeout)
	if err != nil {
		return false, fmt.Errorf("preparing the GPU node %s (NVIDIA driver %s, toolkit %s): %w",
			ip, NVIDIADriverBranch, NVIDIAToolkitVersion, err)
	}
	return gpuFoundIn(out)
}

// registrationAfterGPUProbe is what a worker registers with once its GPU (if
// it asked) has been looked for: the GPU label when one was found.
func registrationAfterGPUProbe(signer ssh.Signer, user, ip string, reg NodeRegistration) (NodeRegistration, error) {
	if !reg.DetectGPU {
		return reg, nil
	}
	gpu, err := prepareGPUNode(signer, user, ip)
	if err != nil {
		return reg, err
	}
	if gpu {
		reg = reg.withGPU()
	}
	return reg, nil
}

// ModelPoolRegistration is the models pool's label and taint: adhar.io/node-pool=models
// and adhar.io/models=true:NoSchedule. DetectGPU makes the join path probe the
// hardware and add nvidia.com/gpu.present=true on a GPU node.
func ModelPoolRegistration() NodeRegistration {
	return NodeRegistration{
		Labels:    map[string]string{globals.BatchNodePoolLabel: globals.ModelNodePoolValue},
		Taints:    []types.TaintSpec{{Key: globals.ModelNodePoolTaintKey, Value: globals.ModelNodePoolTaintValue, Effect: "NoSchedule"}},
		DetectGPU: true,
	}
}

// withGPU is the registration of a node whose GPU was found.
func (r NodeRegistration) withGPU() NodeRegistration {
	labels := make(map[string]string, len(r.Labels)+1)
	for k, v := range r.Labels {
		labels[k] = v
	}
	labels[globals.GPUPresentLabel] = "true"
	r.Labels = labels
	return r
}

// modelPoolMachine matches a machine of the models node group, the way
// batchPoolMachine matches the batch pool's.
var modelPoolMachine = regexp.MustCompile(`(^|-)` + regexp.QuoteMeta(globals.ModelNodeGroupName) + `-[0-9]+$`)

// IsModelPoolMachine reports whether a compute-mode machine belongs to the
// models node pool, by its `-models-<n>` name.
func IsModelPoolMachine(machineName string) bool {
	return modelPoolMachine.MatchString(strings.TrimSpace(machineName))
}

// IsPoolMachine reports whether a machine belongs to ANY dedicated pool (batch
// or models). A scale path counting the GENERAL workers by anything coarser
// than the group name must leave every pool's machines out.
func IsPoolMachine(machineName string) bool {
	return IsBatchPoolMachine(machineName) || IsModelPoolMachine(machineName)
}

// PoolMachineMatches reports whether a machine belongs to nodeGroup when the
// group is a dedicated pool, or to none of the pools when it is not.
func PoolMachineMatches(nodeGroup, machineName string) bool {
	switch nodeGroup {
	case globals.BatchNodeGroupName:
		return IsBatchPoolMachine(machineName)
	case globals.ModelNodeGroupName:
		return IsModelPoolMachine(machineName)
	}
	return !IsPoolMachine(machineName)
}

//go:embed resources/nvidia-device-plugin.yaml
var nvidiaDevicePluginManifest string

// NVIDIADevicePluginManifest is the NVIDIA device plugin DaemonSet (upstream's
// deployments/static/nvidia-device-plugin.yml at v0.20.2, Apache-2.0),
// narrowed to nodes labelled nvidia.com/gpu.present=true and tolerating the
// models pool's taint. `adhar up` applies it wherever the cluster's GPU nodes
// get no device plugin from the cloud (compute mode on every cloud, EKS, AKS,
// DOKS ≥ 1.37, Civo); GKE runs its own.
func NVIDIADevicePluginManifest() string { return nvidiaDevicePluginManifest }

// NeedsNVIDIADevicePlugin reports whether `adhar up` must apply the device
// plugin for a GPU models pool on this provider and cluster mode.
func NeedsNVIDIADevicePlugin(providerName, clusterMode string) bool {
	return !(CanonicalProviderName(providerName) == "gcp" && ClusterModeIsManaged(clusterMode))
}
