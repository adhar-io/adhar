package provider

// Shared machinery for "compute mode" cluster creation: providers provision
// raw VMs from their cloud and adhar bootstraps Kubernetes on them with
// kubeadm — containerd runtime, kube-proxy skipped (the platform bootstrap
// installs Cilium with kubeProxyReplacement, exactly like the local Kind
// flow), and no CNI preinstalled. Nodes therefore report NotReady until the
// platform bootstrap installs Cilium; a cluster counts as created once the
// API server answers.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/types"

	"golang.org/x/crypto/ssh"
)

// KubeadmDefaultK8sMinor selects the pkgs.k8s.io package stream when the
// cluster spec does not pin a Kubernetes version. It is DERIVED from the
// platform-wide default (globals.DefaultKubernetesVersion) rather than typed
// here: the two were once maintained by hand and drifted — globals said
// v1.37.0 while this stayed "1.36" — so a DigitalOcean install came up on the
// latest 1.36 patch while Kind ran 1.37. With the derivation, bumping the one
// constant in globals moves every provider, and apt installs the newest patch
// of that minor on each node at provisioning time.
var KubeadmDefaultK8sMinor = minorOf(globals.DefaultKubernetesVersion, kubeadmFallbackK8sMinor)

// kubeadmFallbackK8sMinor is used only if globals carries an unparseable
// version; it must never be the value anyone edits to change the platform.
const kubeadmFallbackK8sMinor = "1.38"

// minorOf extracts "MAJOR.MINOR" from "v1.37.0" / "1.37" / "1.37.2", or
// returns fallback when the input has no numeric major.minor.
func minorOf(version, fallback string) string {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.Split(v, ".")
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		if strings.IndexFunc(parts[0]+parts[1], func(r rune) bool { return r < '0' || r > '9' }) == -1 {
			return parts[0] + "." + parts[1]
		}
	}
	return fallback
}

const (
	// KubeadmCloudInitMarker is touched by the node-preparation script so the
	// provider knows a VM finished preparing before it drives kubeadm via SSH.
	KubeadmCloudInitMarker = "/var/lib/adhar/cloud-init-done"
)

// CriticalPathImages are the images the platform bootstrap needs before ANY
// workload can schedule: the Cilium CNI and its Envoy/operator. Until they are
// on the node, every pod stays Pending, so on a cold node their download is
// pure added latency on `adhar up`.
//
// Node prep pre-pulls them in the background (see KubeadmNodePrepScript) so the
// download overlaps `kubeadm join` instead of following it, and the Kind
// provider seeds the same set from the host cache. Keep in sync with
// platform/controllers/adharplatform/resources/cilium/install.yaml
// (TestCiliumVersionIsPinnedConsistently fails when they drift).
var CriticalPathImages = []string{
	"quay.io/cilium/cilium:v1.20.5",
	"quay.io/cilium/cilium-envoy:v1.39.6-1794557904-dee711ff0e84b106edd0abcdd71961af1b870359",
	"quay.io/cilium/operator-generic:v1.20.5",
}

const (

	// KubeadmPodCIDR matches the pod network the platform's Cilium install
	// expects (same value the Kind flow uses). It is only the default: a
	// cluster meant to join a Cilium Cluster Mesh must be initialised with a
	// Pod CIDR that does not overlap any of its peers, so the environment's
	// `podCIDR` clusterConfig entry wins when it is set.
	KubeadmPodCIDR = "10.244.0.0/16"
)

// PodCIDROrDefault returns the Pod CIDR a cluster spec asks for, or the
// platform default when it says nothing.
func PodCIDROrDefault(spec *types.ClusterSpec) string {
	if spec != nil && spec.Networking.PodCIDR != "" {
		return spec.Networking.PodCIDR
	}
	return KubeadmPodCIDR
}

// K8sMinorFromVersion derives the pkgs.k8s.io minor stream ("1.34") from a
// requested version ("", "1.34", "1.34.2", "v1.34.2").
func K8sMinorFromVersion(requested string) string {
	return minorOf(requested, KubeadmDefaultK8sMinor)
}

// KubeadmNodePrepScript returns the VM user-data/startup script that prepares
// an Ubuntu VM as a Kubernetes node: containerd with the systemd cgroup
// driver, kubeadm/kubelet/kubectl from the pinned pkgs.k8s.io minor stream,
// swap off, kernel modules and sysctls, and the completion marker.
func KubeadmNodePrepScript(k8sMinor string) string {
	return fmt.Sprintf(`#!/bin/bash
set -euxo pipefail

export DEBIAN_FRONTEND=noninteractive

# Make the machine's own hostname resolvable.
#
# Without this every single sudo prints
#   sudo: unable to resolve host <name>: Name or service not known
# on STDERR, and that line then contaminates anything that captures a command's
# output. It corrupted the fetched kubeconfig — the warning landed above
# "apiVersion: v1" and the platform bootstrap died on
# "yaml: mapping values are not allowed in this context" — after a cluster had
# been built successfully (Azure, 2026-09-26). Cloud images that do not seed
# /etc/hosts from the instance name hit this; it costs one line to prevent.
HOSTNAME_SELF="$(hostname)"
if ! grep -qE "[[:space:]]${HOSTNAME_SELF}([[:space:]]|$)" /etc/hosts; then
  echo "127.0.1.1 ${HOSTNAME_SELF}" >>/etc/hosts
fi

# Kernel prerequisites
cat >/etc/modules-load.d/k8s.conf <<'EOF'
overlay
br_netfilter
EOF
modprobe overlay
modprobe br_netfilter
cat >/etc/sysctl.d/k8s.conf <<'EOF'
net.bridge.bridge-nf-call-iptables  = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.ipv4.ip_forward                 = 1
# Kubernetes nodes run dozens of controllers, each holding inotify instances
# and watches. The kernel defaults (128 instances / 8192 watches) are exhausted
# on a dense platform node and controller-runtime managers then die with
# "too many open files" (observed: chaos-mesh restarting ~60 times).
fs.inotify.max_user_instances       = 8192
fs.inotify.max_user_watches         = 524288
fs.file-max                         = 2097152
EOF
sysctl --system

# Swap must be off for kubelet
swapoff -a
sed -i '/ swap / s/^/#/' /etc/fstab || true

# Resilient node DNS. Cloud images point /etc/resolv.conf at the
# systemd-resolved stub (127.0.0.53). The stub is a single local daemon: when
# it is unavailable — it is among the first processes the kernel OOM-killer
# reaps on a loaded node — every containerd image pull fails with
# "connection refused on 127.0.0.53" and pods across the cluster get stuck in
# ImagePullBackOff even though the network is fine. Pin /etc/resolv.conf to the
# real upstream resolvers instead (taken from resolved's own upstream list, so
# the cloud/on-prem provider's servers are preserved, with public resolvers
# only as a last resort) so image pulls never depend on a local daemon.
# CoreDNS forwards to this file too, so cluster DNS gains the same resilience.
upstreams=""
if [ -s /run/systemd/resolve/resolv.conf ]; then
  upstreams=$(grep -E '^nameserver' /run/systemd/resolve/resolv.conf | awk '{print $2}' | grep -v '^127\.' || true)
fi
if [ -z "$upstreams" ]; then
  upstreams=$(grep -E '^nameserver' /etc/resolv.conf 2>/dev/null | awk '{print $2}' | grep -v '^127\.' || true)
fi
if [ -z "$upstreams" ]; then
  upstreams="1.1.1.1 8.8.8.8"
fi
{
  echo "# Managed by adhar (node prep): static upstream resolvers so container"
  echo "# image pulls do not depend on the local systemd-resolved stub."
  for ns in $upstreams; do echo "nameserver $ns"; done
  echo "options timeout:2 attempts:3"
} >/etc/resolv.conf.adhar
rm -f /etc/resolv.conf
mv /etc/resolv.conf.adhar /etc/resolv.conf
# Keep resolved running for the rest of the system, with the same upstreams.
mkdir -p /etc/systemd/resolved.conf.d
{
  echo "[Resolve]"
  echo "DNS=$(echo $upstreams | tr '\n' ' ')"
  echo "FallbackDNS=1.1.1.1 8.8.8.8"
} >/etc/systemd/resolved.conf.d/adhar.conf
systemctl restart systemd-resolved 2>/dev/null || true

# apt WAITS for the dpkg lock instead of failing on it. Ubuntu runs
# unattended-upgrades on first boot, and it holds /var/lib/dpkg/lock-frontend
# for the first minute or two of a machine's life — exactly when cloud-init runs
# this script. Without the timeout apt exits immediately:
#
#   E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process
#      1806 (unattended-upgr)
#
# cloud-init then marks scripts_user failed, kubeadm is never installed, and the
# node never joins. The create sits in WaitForNodePrep for its full 15 minutes
# and fails with a timeout that says nothing about apt. It is a RACE, so it
# fails some bring-ups and not others: a live Civo run joined all three nodes,
# the next one lost both workers to it (2026-10-06). DPkg::Lock::Timeout needs
# apt >= 1.9.11; Ubuntu 22.04 ships 2.4.
APT_WAIT="%[4]s"
apt-get $APT_WAIT update
apt-get $APT_WAIT install -y containerd apt-transport-https ca-certificates curl gpg

# systemd limits. containerd runs every container as a transient systemd scope
# ("cri-containerd-<id>.scope"); on a dense node the defaults run out and pods
# fail to start with "unable to apply cgroup configuration: unable to start
# unit" / FailedCreatePodContainer, which looks like an image or app fault but
# is the node refusing to create the cgroup.
mkdir -p /etc/systemd/system.conf.d
cat >/etc/systemd/system.conf.d/adhar.conf <<'EOF'
[Manager]
DefaultTasksMax=infinity
DefaultLimitNOFILE=1048576:1048576
EOF
systemctl daemon-reexec || true

# containerd with the systemd cgroup driver
mkdir -p /etc/containerd
containerd config default >/etc/containerd/config.toml
sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
# Per-registry host config (certs.d) for BOTH pull paths of containerd 2.x.
# The CRI images plugin already defaults config_path to certs.d, but pulls
# go through the transfer service (use_local_image_pull = false), whose own
# config_path is empty — so a hosts.toml/CA dropped into certs.d (the
# harbor package's node DaemonSet, for kpack-built images on the adhar-controlplane
# Harbor) was silently ignored and every such pull failed on DNS/TLS
# (2026-09-15 DO bring-up). Set it on every table that carries the key.
sed -i "s|config_path = ''|config_path = '/etc/containerd/certs.d'|" /etc/containerd/config.toml
# And let the CRI plugin pull images itself (the classic, certs.d-honouring
# path) instead of delegating to the transfer service: on a node provisioned
# with only the config_path change above, a pull still resolved the original
# registry host by DNS and ignored the hosts.toml mirror (2026-09-15).
sed -i 's/use_local_image_pull = false/use_local_image_pull = true/' /etc/containerd/config.toml
# Concurrent layer downloads: containerd defaults to 3, which becomes the new
# bottleneck the moment the kubelet stops serialising pulls (TuneImagePulls). A
# production profile pulls ~70 images per node, so the queue — not the bandwidth —
# is what makes a bring-up slow.
sed -i 's/max_concurrent_downloads = 3/max_concurrent_downloads = 8/' /etc/containerd/config.toml
mkdir -p /etc/containerd/certs.d
systemctl restart containerd
systemctl enable containerd

# kubeadm / kubelet / kubectl from the pinned minor stream
mkdir -p /etc/apt/keyrings
curl -fsSL https://pkgs.k8s.io/core:/stable:/v%[1]s/deb/Release.key | gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
echo "deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v%[1]s/deb/ /" >/etc/apt/sources.list.d/kubernetes.list
apt-get $APT_WAIT update
apt-get $APT_WAIT install -y kubelet kubeadm kubectl
apt-mark hold kubelet kubeadm kubectl
%[5]s
# Pre-pull the CNI images the platform bootstrap cannot start without. Detached
# and best-effort: node prep returns immediately, the download overlaps the
# kubeadm join and the control plane coming up, and a failure here only means
# the kubelet pulls them later exactly as before. --hosts-dir keeps the certs.d
# mirrors (adhar-controlplane Harbor, any registry mirror) in effect.
nohup sh -c 'for img in %[3]s; do ctr -n k8s.io images pull --hosts-dir /etc/containerd/certs.d "$img" >/dev/null 2>&1 || true; done' >/dev/null 2>&1 &

mkdir -p "$(dirname %[2]s)"
touch %[2]s
`, k8sMinor, KubeadmCloudInitMarker, strings.Join(CriticalPathImages, " "), aptLockWait, nodePrepAuthnConfig(k8sMinor))
}

// nodePrepAuthnConfig is node prep's step that writes the API server's
// issuer-less authentication config, or nothing for a minor whose API server
// cannot read it (authenticationConfigAtInit). KubeadmInitMaster starts the
// API server on this file when it exists, so trusting Keycloak later is a
// rewrite the API server reloads, not a new flag and a restart under a
// platform that is busy syncing (APIServerOIDCScript).
//
// Written on every node, and inert anywhere but a control plane. Never
// replaced once present: by then it may carry Keycloak's issuer.
func nodePrepAuthnConfig(k8sMinor string) string {
	if !authenticationConfigAtInit(k8sMinor) {
		return ""
	}
	return fmt.Sprintf(`
# The API server's authentication config, with no token issuer yet: kubeadm
# init points the API server at it, and the day-2 OIDC step rewrites it once
# Keycloak serves. Never replaced once present (it may carry the issuer).
mkdir -p %[1]s
if [ ! -s %[2]s ]; then
  cat >%[2]s <<'ADHAR_AUTHN_EOF'
%[3]sADHAR_AUTHN_EOF
fi
`, apiServerAuthnDir, apiServerAuthnFile, issuerlessAuthenticationConfigYAML())
}

// ClusterStateDir returns (creating if needed) the local directory holding
// per-cluster state such as the SSH key used to drive kubeadm.
func ClusterStateDir(clusterName string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve home directory: %w", err)
	}
	dir := filepath.Join(home, ".adhar", "clusters", clusterName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("failed to create cluster state dir %s: %w", dir, err)
	}
	return dir, nil
}

// EnsureClusterSSHKey loads the cluster's local ed25519 keypair, generating
// and persisting it on first use. It returns the signer plus the public key
// in authorized_keys format for registration with the cloud provider.
func EnsureClusterSSHKey(clusterName string) (ssh.Signer, string, error) {
	dir, err := ClusterStateDir(clusterName)
	if err != nil {
		return nil, "", err
	}
	keyPath := filepath.Join(dir, "id_ed25519")

	if data, err := os.ReadFile(keyPath); err == nil {
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			return nil, "", fmt.Errorf("failed to parse existing cluster SSH key %s: %w", keyPath, err)
		}
		return signer, string(ssh.MarshalAuthorizedKey(signer.PublicKey())), nil
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate SSH key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "adhar cluster "+clusterName)
	if err != nil {
		return nil, "", fmt.Errorf("failed to marshal SSH private key: %w", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, "", fmt.Errorf("failed to write SSH private key %s: %w", keyPath, err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create SSH signer: %w", err)
	}
	return signer, string(ssh.MarshalAuthorizedKey(signer.PublicKey())), nil
}

// LoadClusterSSHKey loads the cluster's local SSH key, failing when it does
// not exist (the cluster was created from another machine).
func LoadClusterSSHKey(clusterName string) (ssh.Signer, error) {
	dir, err := ClusterStateDir(clusterName)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "id_ed25519"))
	if err != nil {
		return nil, fmt.Errorf("cluster SSH key not found (was the cluster created from this machine?): %w", err)
	}
	return ssh.ParsePrivateKey(data)
}

// RemoveClusterState deletes the cluster's local state directory.
func RemoveClusterState(clusterName string) {
	if dir, err := ClusterStateDir(clusterName); err == nil {
		_ = os.RemoveAll(dir)
	}
}

// SSHRun executes a command on a VM and returns combined output. When user is
// not root the command is wrapped in sudo (cloud images typically disable
// direct root login).
func SSHRun(signer ssh.Signer, user, ip, command string, timeout time.Duration) (string, error) {
	// Refuse before dialling. ssh.PublicKeys(nil) panics inside the handshake,
	// and whether the handshake is reached depends on the ENVIRONMENT: a laptop
	// refuses the dial to an empty address outright, a GitHub runner has sshd on
	// localhost and accepts it — so a caller with no credential passed every
	// local test and crashed CI (2026-10-04).
	if signer == nil {
		return "", fmt.Errorf("ssh %s: no SSH signer — the cluster's private key is not loaded", ip)
	}
	if strings.TrimSpace(ip) == "" {
		return "", fmt.Errorf("ssh: no address for the target node")
	}
	if user != "root" {
		command = "sudo bash -c " + shellQuote(command)
	}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // #nosec G106 -- hosts are freshly provisioned by us
		Timeout:         30 * time.Second,
	}
	client, err := ssh.Dial("tcp", net.JoinHostPort(ip, "22"), cfg)
	if err != nil {
		return "", fmt.Errorf("ssh dial %s: %w", ip, err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("ssh session %s: %w", ip, err)
	}
	defer session.Close()

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := session.CombinedOutput(command)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return string(r.out), fmt.Errorf("ssh %s: %w (output: %s)", ip, r.err, strings.TrimSpace(string(r.out)))
		}
		return string(r.out), nil
	case <-time.After(timeout):
		return "", fmt.Errorf("ssh %s: command timed out after %s", ip, timeout)
	}
}

// shellQuote single-quotes s for safe embedding in a shell command line.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// WaitForNodePrep waits until a VM accepts SSH and its preparation script
// finished (marker file present).
func WaitForNodePrep(ctx context.Context, signer ssh.Signer, user, ip string, deadline time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	for {
		out, err := sshRun(signer, user, ip, "test -f "+KubeadmCloudInitMarker+" && echo ready", 30*time.Second)
		if err == nil && strings.Contains(out, "ready") {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("node %s did not finish preparation in %s (last error: %v)", ip, deadline, err)
		case <-time.After(10 * time.Second):
		}
	}
}

// ApplyAPIServerExtraArgs adds flags to the kube-apiserver static pod manifest.
//
// `kubeadm init` takes arbitrary apiserver flags only through a config file, and
// this bootstrap deliberately drives kubeadm from the command line, so the flags
// are inserted into /etc/kubernetes/manifests/kube-apiserver.yaml afterwards —
// the same technique already used above for --kubelet-preferred-address-types.
// The kubelet notices the manifest change and restarts the static pod.
//
// Idempotent per flag: an arg whose NAME is already present is left alone, so a
// re-run never duplicates it and never fights an operator's manual edit. Keys
// are sorted so a re-run produces a byte-identical manifest.
//
// Safety note for the OIDC case: kube-apiserver does not require the OIDC issuer
// to be reachable at startup (the authenticator fetches and refreshes JWKS
// lazily, with retries), which is what makes it safe to set these during
// bootstrap even though Keycloak is installed later in the same run. A wrong or
// permanently unreachable issuer therefore degrades OIDC logins, and does NOT
// prevent the API server from serving certificate-authenticated clients.
// apiServerFlagCommand builds the idempotent shell one-liner that inserts a
// single flag into the kube-apiserver static pod manifest.
//
// Extracted so it can be unit-tested: the `\n` below must reach sed as
// BACKSLASH-n, which in a double-quoted Go literal has to be written `\\n`.
// Written as `\n` it compiles to a real newline, splitting the sed script over
// two lines, and the node answers
//
//	sed: -e expression #1, char 43: unterminated `s' command
//
// — which aborts `adhar up` only AFTER the droplets have been created, i.e. the
// most expensive possible moment to discover a quoting slip. TestAPIServerFlagCommand
// pins it.
func apiServerFlagCommand(name, value string) string {
	return staticPodFlagCommand("kube-apiserver", name, value)
}

// staticPodFlagCommand is apiServerFlagCommand for any kubeadm control-plane
// component (kube-apiserver, kube-controller-manager, kube-scheduler): each
// static pod manifest starts its command list with `    - <component>`.
func staticPodFlagCommand(component, name, value string) string {
	manifest := "/etc/kubernetes/manifests/" + component + ".yaml"
	flag := fmt.Sprintf("--%s=%s", name, value)
	// grep on the flag NAME (not the whole assignment) so an existing flag with a
	// different value counts as already-configured rather than being added a
	// second time — two copies of one flag is a start-up error.
	return fmt.Sprintf(
		"grep -q -- '--%s=' %s || sed -i 's|    - %s|    - %s\\n    - %s|' %s",
		name, manifest, component, component, flag, manifest)
}

// ControlPlaneLeaseArgs are the leader-election timings for kube-controller-
// manager and kube-scheduler, well above upstream's 15s/10s/2s. Each must renew
// its lease within the renew deadline or EXIT, and an API server at 100% CPU
// answers in seconds: on a loaded AWS control plane both sat in
// CrashLoopBackOff (eight restarts in an hour), so new nodes kept their
// not-ready taint (that is the controller manager's job) and nothing scheduled
// (the scheduler's), long after the node itself was Ready (2026-10-24). A
// longer lease only slows a hand-over between replicas, and kubeadm runs one.
var ControlPlaneLeaseArgs = map[string]string{
	"leader-elect-lease-duration": "60s",
	"leader-elect-renew-deadline": "40s",
	"leader-elect-retry-period":   "5s",
}

// ApplyControlPlaneLeaseArgs sets ControlPlaneLeaseArgs on the controller
// manager and the scheduler. Idempotent, like ApplyAPIServerExtraArgs; the
// kubelet restarts each static pod when its manifest changes.
func ApplyControlPlaneLeaseArgs(signer ssh.Signer, user, publicIP string) error {
	names := make([]string, 0, len(ControlPlaneLeaseArgs))
	for k := range ControlPlaneLeaseArgs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, component := range []string{"kube-controller-manager", "kube-scheduler"} {
		for _, name := range names {
			cmd := staticPodFlagCommand(component, name, ControlPlaneLeaseArgs[name])
			if out, err := sshRun(signer, user, publicIP, cmd, 2*time.Minute); err != nil {
				return fmt.Errorf("failed to set %s flag --%s: %w (output: %s)", component, name, err, LastLines(out, 5))
			}
		}
	}
	return nil
}

func ApplyAPIServerExtraArgs(signer ssh.Signer, user, publicIP string, args map[string]string) error {
	if len(args) == 0 {
		return nil
	}
	names := make([]string, 0, len(args))
	for k := range args {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		// grep on the flag NAME (not the whole assignment) so an existing flag
		// with a different value is treated as already-configured rather than
		// added a second time — two copies of the same apiserver flag is a
		// start-up error.
		if out, err := sshRun(signer, user, publicIP, apiServerFlagCommand(name, args[name]), 2*time.Minute); err != nil {
			return fmt.Errorf("failed to set apiserver flag --%s: %w (output: %s)", name, err, LastLines(out, 5))
		}
	}
	return nil
}

// nodeNameArg returns a trimmed node name from a variadic override, or "".
func nodeNameArg(nodeName ...string) string {
	if len(nodeName) > 0 {
		return strings.TrimSpace(nodeName[0])
	}
	return ""
}

// ResetCNIConfig is the network config a host is given for the length of its
// reset: loopback only, so tearing a pod sandbox down never calls a CNI plugin
// that needs an agent.
const ResetCNIConfig = `{"cniVersion":"1.0.0","name":"adhar-reset","plugins":[{"type":"loopback"}]}`

// KubeadmResetCommand removes Kubernetes from one host. Every `kubeadm reset`
// the platform runs goes through it (TestEveryKubeadmResetGoesThroughTheSafeCommand).
//
// `kubeadm reset` stops every pod sandbox through the CRI, and each stop runs
// the CNI plugin's DEL. The platform's plugin is Cilium's, which needs the
// Cilium agent — a pod on the same host that the reset stops along with the
// rest. Every DEL after that hung until containerd killed it, and on BYO hosts
// (2026-12-15) three of four workers spent their whole ten minutes on it
// (`cilium-cni failed (delete): signal: killed`, 291 times on one host) and were
// never reset. So the kubelet is stopped first (it would restart the agent), the
// agent is stopped, and the host's network config becomes loopback only —
// containerd reloads /etc/cni/net.d when it changes — before the reset runs.
// The pods' network namespaces go with their sandboxes either way. The config
// directory is removed afterwards.
func KubeadmResetCommand() string {
	return strings.Join([]string{
		"systemctl stop kubelet 2>/dev/null || true",
		"for c in $(crictl ps -q --name '^cilium-agent$' 2>/dev/null); do crictl stop --timeout 5 \"$c\" >/dev/null 2>&1 || true; done",
		"mkdir -p /etc/cni/net.d",
		"rm -f /etc/cni/net.d/*",
		"printf '%s\\n' '" + ResetCNIConfig + "' >/etc/cni/net.d/00-adhar-reset.conflist",
		"sleep 3",
		"kubeadm reset -f",
		"rm -rf /etc/cni/net.d",
	}, " && ")
}

// KubeadmInitMaster runs kubeadm init on the control-plane node (idempotent —
// skipped when the node is already initialized) and returns the worker join
// command. kube-proxy is skipped: the platform bootstrap installs Cilium with
// kubeProxyReplacement.
// nodeName is variadic so the providers that do not override the kubelet's
// hostname stay untouched. When one IS given it must be passed to kubeadm as
// well: kubeadm derives the node name from the machine's hostname, so with the
// kubelet registering as an AWS private DNS FQDN and kubeadm still marking the
// short name, `kubeadm init` died at
//
//	error execution phase mark-control-plane: nodes "ip-10-0-1-164" not found
//
// The kubelet had registered ip-10-0-1-164.ap-southeast-1.compute.internal;
// kubeadm was looking for ip-10-0-1-164. Both sides have to agree.
//
// The API server starts with --authentication-config when node prep wrote its
// file (kubeadmInitCommand), so the day-2 OIDC step never has to restart it.
func KubeadmInitMaster(signer ssh.Signer, user, publicIP, privateIP, podCIDR string, apiServerExtraArgs map[string]string, nodeName ...string) (string, error) {
	if podCIDR == "" {
		podCIDR = KubeadmPodCIDR
	}
	initCmd := kubeadmInitCommand(publicIP, privateIP, podCIDR, nodeNameArg(nodeName...), apiServerExtraArgs)
	if out, err := sshRun(signer, user, publicIP, initCmd, 15*time.Minute); err != nil {
		return "", fmt.Errorf("kubeadm init failed: %w (output: %s)", err, LastLines(out, 15))
	}

	// Parallel image pulls (see TuneImagePulls). The control plane pulls the whole
	// platform's control-plane components, so it benefits as much as a worker.
	if err := TuneImagePulls(signer, user, publicIP); err != nil {
		log.Printf("Warning: %v", err)
	}

	// Cloud node hostnames are generally not DNS-resolvable by the API
	// server; prefer node IPs so `kubectl logs/exec` work. Static-pod edit is
	// idempotent (delete + single re-insert).
	if out, err := sshRun(signer, user, publicIP, apiServerAddressPreferenceFix, 2*time.Minute); err != nil {
		return "", fmt.Errorf("failed to set apiserver kubelet address preference: %w (output: %s)", err, LastLines(out, 5))
	}

	if err := ApplyAPIServerExtraArgs(signer, user, publicIP, apiServerExtraArgs); err != nil {
		return "", err
	}
	if err := ApplyControlPlaneLeaseArgs(signer, user, publicIP); err != nil {
		return "", err
	}

	joinCmd, err := sshRun(signer, user, publicIP, "kubeadm token create --print-join-command", 2*time.Minute)
	if err != nil {
		return "", fmt.Errorf("failed to create kubeadm join token: %w", err)
	}
	return strings.TrimSpace(joinCmd), nil
}

// apiServerAddressPreferenceFix makes the API server reach kubelets by node IP:
// cloud node hostnames are generally not DNS-resolvable by the API server, and
// `kubectl logs/exec` go through it. Idempotent (grep guard). Every control
// plane needs it — a joined one's manifest is generated from the cluster's
// ClusterConfiguration, which this edit is not part of.
const apiServerAddressPreferenceFix = `grep -q kubelet-preferred-address-types /etc/kubernetes/manifests/kube-apiserver.yaml || sed -i 's|    - kube-apiserver|    - kube-apiserver\n    - --kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname|' /etc/kubernetes/manifests/kube-apiserver.yaml`

// kubeadmInitConfigPath holds kubeadmInitConfigYAML on the control plane, next
// to node prep's marker. It stays after init as the record of how the node was
// built.
const kubeadmInitConfigPath = "/var/lib/adhar/kubeadm-init.yaml"

// kubeadmInitCommand is the idempotent `kubeadm init` command line.
//
// When node prep wrote the issuer-less authentication config, init runs from
// kubeadmInitConfigYAML, so the API server starts with --authentication-config;
// otherwise it runs from flags, exactly as it did before. The choice is made ON
// THE NODE by that file's presence, so an API server is never pointed at a file
// that is not there: it would not start, and `kubeadm init` would fail with it.
func kubeadmInitCommand(publicIP, privateIP, podCIDR, nodeName string, apiServerExtraArgs map[string]string) string {
	flags := fmt.Sprintf(
		"kubeadm init "+
			"--pod-network-cidr=%s "+
			"--skip-phases=addon/kube-proxy "+
			"--control-plane-endpoint=%s "+
			"--apiserver-cert-extra-sans=%s,%s",
		podCIDR, publicIP, publicIP, privateIP)
	if nodeName != "" {
		flags += " --node-name=" + nodeName
	}
	if apiServerArgsRuleOutAuthnConfig(apiServerExtraArgs) {
		return "test -f /etc/kubernetes/admin.conf || " + flags
	}
	// base64, like the day-2 script: a multi-line YAML document must reach the
	// node's shell through `sudo bash -c '…'` untouched.
	cfg := base64.StdEncoding.EncodeToString([]byte(kubeadmInitConfigYAML(publicIP, privateIP, podCIDR, nodeName)))
	return fmt.Sprintf(
		"if [ -f /etc/kubernetes/admin.conf ]; then :; "+
			"elif [ -s %[1]s ]; then mkdir -p %[2]s && echo %[3]s | base64 -d >%[4]s && kubeadm init --config=%[4]s; "+
			"else %[5]s; fi",
		apiServerAuthnFile, path.Dir(kubeadmInitConfigPath), cfg, kubeadmInitConfigPath, flags)
}

// apiServerArgsRuleOutAuthnConfig reports whether API server flags a caller
// asked for cannot be combined with --authentication-config: the legacy
// --oidc-* flags (the API server refuses to start with both) or an
// --authentication-config of the caller's own.
func apiServerArgsRuleOutAuthnConfig(args map[string]string) bool {
	for name := range args {
		if strings.HasPrefix(name, "oidc-") || name == "authentication-config" {
			return true
		}
	}
	return false
}

// kubeadmInitConfigYAML is the kubeadm configuration for `kubeadm init
// --config`: what the flag form passes, plus the API server's
// --authentication-config and a read-only hostPath mount for it.
//
//   - The mount is the DIRECTORY, not the file. The day-2 step renames a new
//     file into place, and a bind-mounted file keeps showing the container the
//     inode it was mounted with: the API server would never see the issuer.
//   - kubeadm stores this ClusterConfiguration in the cluster, so the flag
//     survives `kubeadm upgrade apply` (KubeadmUpgradeCluster), which
//     regenerates the manifest and drops anything edited into it afterwards.
//   - kubeadm refuses to mix --config with most flags, so everything is here:
//     skipPhases for --skip-phases (kubeadm records proxy.disabled from it, as
//     it does from the flag) and nodeRegistration.name for --node-name.
func kubeadmInitConfigYAML(publicIP, privateIP, podCIDR, nodeName string) string {
	sans := []string{publicIP}
	if privateIP != "" && privateIP != publicIP {
		sans = append(sans, privateIP)
	}
	var b strings.Builder
	b.WriteString("# Written by adhar (platform/providers/kubeadm.go) for `kubeadm init --config`.\n")
	b.WriteString("apiVersion: kubeadm.k8s.io/v1beta4\n")
	b.WriteString("kind: InitConfiguration\n")
	b.WriteString("skipPhases:\n")
	b.WriteString("  - addon/kube-proxy\n")
	if nodeName != "" {
		fmt.Fprintf(&b, "nodeRegistration:\n  name: %q\n", nodeName)
	}
	b.WriteString("---\n")
	b.WriteString("apiVersion: kubeadm.k8s.io/v1beta4\n")
	b.WriteString("kind: ClusterConfiguration\n")
	fmt.Fprintf(&b, "controlPlaneEndpoint: %q\n", publicIP)
	fmt.Fprintf(&b, "networking:\n  podSubnet: %q\n", podCIDR)
	b.WriteString("apiServer:\n")
	b.WriteString("  certSANs:\n")
	for _, san := range sans {
		fmt.Fprintf(&b, "    - %q\n", san)
	}
	b.WriteString("  extraArgs:\n")
	b.WriteString("    - name: authentication-config\n")
	fmt.Fprintf(&b, "      value: %s\n", apiServerAuthnFile)
	b.WriteString("  extraVolumes:\n")
	b.WriteString("    - name: adhar-authn\n")
	fmt.Fprintf(&b, "      hostPath: %s\n", apiServerAuthnDir)
	fmt.Fprintf(&b, "      mountPath: %s\n", apiServerAuthnDir)
	b.WriteString("      readOnly: true\n")
	b.WriteString("      pathType: DirectoryOrCreate\n")
	return b.String()
}

// KubeadmJoinWorker joins a worker node to the cluster (idempotent).
// JoinedNodes lists the nodes already registered with the control plane, by
// node name and by every address, so providers can adopt an existing cluster
// without touching its workers over SSH: a worker that is already joined is
// skipped entirely (no prep wait, no kubeadm join). This keeps re-running
// `adhar up` against a live cluster independent of each node's sshd — the
// only host that must be reachable is the control plane.
type JoinedNodes struct {
	Names     map[string]bool
	Addresses map[string]bool
	// NodeAt maps each address to the name of the node that reports it, so a
	// machine found by address can be drained under its REAL node name — which
	// on a cluster built before simple names is a hostname (GCE's FQDN, EC2's
	// private DNS name), not the instance name.
	NodeAt map[string]string
}

// Has reports whether a worker identified by name and/or addresses is joined.
func (j JoinedNodes) Has(name string, addrs ...string) bool {
	if j.Names[name] {
		return true
	}
	for _, a := range addrs {
		if a != "" && j.Addresses[a] {
			return true
		}
	}
	return false
}

// NodeName returns the registered node name of a machine identified by its
// instance name and/or addresses: the address match first (a node's name may
// be a hostname, or a duplicate), then the name itself, then the name without a
// DNS domain matched against nodes registered under one (`<instance>.<zone>.c.
// <project>.internal`). "" when the machine is not a node.
func (j JoinedNodes) NodeName(name string, addrs ...string) string {
	for _, a := range addrs {
		if a == "" {
			continue
		}
		if n := j.NodeAt[a]; n != "" {
			return n
		}
	}
	if j.Names[name] {
		return name
	}
	short := ShortNodeName(name)
	var found []string
	for n := range j.Names {
		if ShortNodeName(n) == short {
			found = append(found, n)
		}
	}
	if len(found) == 1 {
		return found[0]
	}
	return ""
}

// KubeadmJoinedNodes queries the control plane for the registered nodes. A
// failure yields an empty set (every worker is then processed as before).
func KubeadmJoinedNodes(signer ssh.Signer, user, masterIP string) JoinedNodes {
	out, err := sshRun(signer, user, masterIP,
		`kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes -o jsonpath='{range .items[*]}{.metadata.name}{range .status.addresses[*]} {.address}{end}{"\n"}{end}'`,
		2*time.Minute)
	if err != nil {
		return JoinedNodes{Names: map[string]bool{}, Addresses: map[string]bool{}, NodeAt: map[string]string{}}
	}
	return parseJoinedNodes(out)
}

// parseJoinedNodes reads `<name> <address>…` lines (KubeadmJoinedNodes's
// jsonpath) into a JoinedNodes.
func parseJoinedNodes(out string) JoinedNodes {
	j := JoinedNodes{Names: map[string]bool{}, Addresses: map[string]bool{}, NodeAt: map[string]string{}}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		j.Names[fields[0]] = true
		for _, a := range fields[1:] {
			j.Addresses[a] = true
			j.NodeAt[a] = fields[0]
		}
	}
	return j
}

// imagePullTuning is the KubeletConfiguration the platform appends after kubeadm
// has written /var/lib/kubelet/config.yaml.
//
// WHY THIS IS THE BIGGEST SINGLE WIN IN A BRING-UP. The kubelet defaults to
// serializeImagePulls: true — it pulls ONE image at a time per node, start to
// finish, however much network and disk are idle. A production Adhar profile is ~80
// packages, and a live GCP bring-up measured 362 pulls totalling 4,530 seconds of
// pull time, with individual images waiting up to SEVEN MINUTES in the queue behind
// others. Nothing about that appears as an error: every app simply sits
// Progressing, and the platform looks slow rather than serialised.
//
// maxParallelImagePulls bounds the parallelism so a node does not thrash: five
// concurrent pulls saturate a cloud NIC without starving the kubelet's other work.
// containerd's own max_concurrent_downloads is raised to match in the node-prep
// script — leaving it at the default 3 would just move the queue one layer down.
//
// These are CONFIG fields, not flags: --serialize-image-pulls exists but is
// deprecated, and there is no flag form of maxParallelImagePulls at all. Writing the
// config kubeadm generated is the supported path, and it survives a kubelet upgrade
// that drops the flag.
// kubeletTuning is appended to the kubelet's own config after kubeadm has written
// it. Each key is guarded separately by kubeletTuningCommand, so a node that
// already has some of them gains only what it is missing.
var kubeletTuning = []struct{ Key, Line string }{
	// Parallel image pulls: the kubelet serialises by default, and a production
	// profile fetches ~70 images per node.
	{"serializeImagePulls", "serializeImagePulls: false"},
	{"maxParallelImagePulls", "maxParallelImagePulls: 5"},
	// maxPods: the kubelet's default of 110 is a HARD scheduling ceiling, and the
	// platform's catalogue is several hundred small pods. The Kind provider has
	// raised this to 250 for exactly this reason since it shipped; cloud nodes did
	// not, so every kubeadm cluster was capped at 110 per node however large the
	// machine.
	//
	// Measured on Azure (2026-09-26): of 113 pods that could not run, **96 were
	// blocked by the pod ceiling and only 1 by CPU**. The node had CPU to spare and
	// still could not place anything, and the symptom — FailedScheduling
	// "Too many pods" — reads as a capacity problem that adding CPU does not fix.
	// A platform component that cannot reschedule after a restart for this reason
	// looks like an unrelated outage.
	{"maxPods", "maxPods: 250"},

	// Reserved headroom, and the reason nodes went NotReady under load.
	//
	// A kubeadm node reserves NOTHING by default: measured live on 2026-10-13,
	// every worker reported cpu capacity 8 / allocatable 8 and memory capacity
	// 15.62G / allocatable 15.52G — the 100Mi gap being only the default
	// eviction threshold. So the scheduler was free to place pods on all eight
	// cores and all but 100 MiB of RAM, and the kubelet and containerd compete
	// with the pods they are supposed to manage.
	//
	// What that looks like is NOT a scheduling error. The kubelet misses its
	// sync loop and the node stops heartbeating:
	//
	//	ContainerGCFailed: rpc error: code = DeadlineExceeded
	//	ImageGCFailed: context deadline exceeded
	//	NodeNotReady
	//
	// and because 100Mi is far too thin a margin to evict within, the kernel
	// OOM killer wins the race instead of the kubelet — `SystemOOM` events
	// killing java, prometheus and argocd-application-controller rather than an
	// orderly eviction of the pod actually over its request. Pods then land on
	// the next node and walk the failure around the cluster.
	//
	// `enforceNodeAllocatable` defaults to ["pods"], which caps the kubepods
	// cgroup at Allocatable — so declaring the reserves is what physically
	// protects the system and kubelet slices. No cgroup paths are required.
	//
	// Sized to the managed-provider formulas for these 8 vCPU / 16 GiB nodes,
	// with maxPods: 250 above taken into account — because the first attempt at
	// this reserved only 1.5 GiB and that was measurably not enough.
	//
	// On 2026-10-13 a worker with the 1.5 GiB reserve still wedged. The pods
	// cgroup sat AT its cap and the box had 308 MiB left for everything else:
	//
	//	Mem: total 15991  used 15683  available 308
	//	kubepods.slice/memory.max      15157968896  (14.12 GiB)
	//	kubepods.slice/memory.current  15028252672  (13.99 GiB)
	//
	// and what failed was CONTAINERD, which lives in system.slice outside the
	// pods cgroup: "container runtime is down, PLEG is not healthy", every
	// ContainerStatus call DeadlineExceeded. That is also why pods hang
	// Terminating for hours on a sick node — the kubelet cannot ask containerd
	// to kill anything.
	//
	// So the reserve has to cover containerd under load, not just the kubelet.
	// EKS reserves 255 MiB + 11 MiB per pod, which at maxPods 250 is ~3 GiB;
	// GKE reserves ~2.6 GiB at 16 GiB. 2.5 GiB of reserve plus a 1 GiB eviction
	// margin sits in that range rather than below it.
	{"systemReserved", "systemReserved:\n  cpu: 200m\n  memory: 1Gi"},
	{"kubeReserved", "kubeReserved:\n  cpu: 300m\n  memory: 1536Mi"},
	// 500Mi, not the 100Mi default: the margin has to be wide enough that the
	// kubelet notices and evicts before the kernel starts killing processes.
	{"evictionHard", "evictionHard:\n  memory.available: 1Gi\n  nodefs.available: 10%\n  imagefs.available: 15%"},
}

// TuneImagePulls lets the kubelet pull images in parallel. Idempotent: the grep
// guard means a re-run neither duplicates the keys nor restarts a healthy kubelet.
//
// Called AFTER kubeadm init/join, because kubeadm writes
// /var/lib/kubelet/config.yaml itself and would overwrite anything placed there
// first. A failure is returned but is never fatal to the caller: a node that pulls
// serially is slow, not broken.
func TuneImagePulls(signer ssh.Signer, user, ip string) error {
	if out, err := sshRun(signer, user, ip, imagePullTuningCommand(), 2*time.Minute); err != nil {
		return fmt.Errorf("tuning image pulls on %s: %w (output: %s)", ip, err, LastLines(out, 5))
	}
	return nil
}

// imagePullTuningCommand builds the idempotent one-liner that appends the tuning to
// the kubelet config and restarts the kubelet.
//
// Extracted so it can be unit-tested, like apiServerFlagCommand above and for the
// same reason: the quoting has to survive Go → ssh → sh → printf, and a slip is only
// discovered on a node that has already been paid for. %q renders the constant's real
// newlines as backslash-n inside double quotes, which is exactly what `printf '%b'`
// expands again on the other side — so the command stays a single line while writing
// two real ones.
func imagePullTuningCommand() string {
	const cfg = "/var/lib/kubelet/config.yaml"
	// One guarded append per key, then a single restart if anything changed.
	//
	// Guarding the whole block on one key (it used to test only
	// `serializeImagePulls`) meant a node written by an older release could never
	// gain a key added later: the guard matched, and the append was skipped. Each
	// key now carries its own test, so an existing node picks up exactly what it
	// lacks.
	var b strings.Builder
	b.WriteString("changed=0; ")
	for _, t := range kubeletTuning {
		b.WriteString(fmt.Sprintf(
			"grep -q '^%[1]s:' %[2]s 2>/dev/null || "+
				"{ printf '%%b' %[3]q >> %[2]s; changed=1; }; ",
			t.Key, cfg, t.Line+"\n"))
	}
	b.WriteString("[ \"$changed\" = 1 ] && systemctl restart kubelet || true")
	return b.String()
}

// nodeName, when supplied, is appended to the join command for the same reason
// KubeadmInitMaster takes one: kubeadm names the node from the machine hostname,
// and that must match the name the kubelet registers under (an AWS private DNS
// FQDN when --hostname-override is in use).
func KubeadmJoinWorker(signer ssh.Signer, user, ip, joinCmd string, nodeName ...string) error {
	if name := nodeNameArg(nodeName...); name != "" && !strings.Contains(joinCmd, "--node-name") {
		joinCmd += " --node-name=" + name
	}
	if out, err := sshRun(signer, user, ip, "test -f /etc/kubernetes/kubelet.conf || "+joinCmd, 10*time.Minute); err != nil {
		return fmt.Errorf("kubeadm join failed on %s: %w (output: %s)", ip, err, LastLines(out, 15))
	}
	// Parallel image pulls, now that kubeadm has written the kubelet config. Slow
	// is not broken, so a failure here is logged by the caller rather than aborting
	// a join that otherwise succeeded.
	if err := TuneImagePulls(signer, user, ip); err != nil {
		log.Printf("Warning: %v", err)
	}
	return nil
}

// FetchAdminKubeconfig reads /etc/kubernetes/admin.conf from the control
// plane and rewrites loopback endpoints to the public IP.
func FetchAdminKubeconfig(signer ssh.Signer, user, masterIP string) (string, error) {
	out, err := sshRun(signer, user, masterIP, "cat /etc/kubernetes/admin.conf", 2*time.Minute)
	if err != nil {
		return "", fmt.Errorf("failed to fetch admin kubeconfig: %w", err)
	}
	out = trimToKubeconfig(out)
	return strings.ReplaceAll(out, "https://127.0.0.1:6443", fmt.Sprintf("https://%s:6443", masterIP)), nil
}

// trimToKubeconfig drops anything a remote shell printed before the YAML starts.
//
// Belt as well as braces: node prep now makes the hostname resolvable so sudo
// stops warning, but ANY future warning on a captured command would corrupt the
// kubeconfig exactly the same way, and the resulting error names YAML rather than
// the shell noise that caused it. A kubeconfig always begins with apiVersion.
func trimToKubeconfig(out string) string {
	if i := strings.Index(out, "apiVersion:"); i > 0 {
		return out[i:]
	}
	return out
}

// LastLines returns the trailing n lines of s for error context.
func LastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// aptLockWait makes apt WAIT for the dpkg lock rather than fail on it. See the
// note in the node-prep script: unattended-upgrades holds that lock on a fresh
// Ubuntu machine, and an upgrade runs against nodes that may be running it too.
const aptLockWait = "-o DPkg::Lock::Timeout=600"

// KubeadmUpgradeCluster performs an in-place minor/patch upgrade of a compute
// cluster: the first control plane via `kubeadm upgrade apply`, then
// kubelet/kubectl on it; then every OTHER control plane of a highly available
// cluster (otherControlPlaneIPs) via `kubeadm upgrade node`, one at a time and
// each drained first; then the workers via `kubeadm upgrade node`. The package
// stream is switched to the target minor so apt can see the target version.
// With no otherControlPlaneIPs the steps are exactly the single-control-plane
// ones they always were.
func KubeadmUpgradeCluster(ctx context.Context, signer ssh.Signer, user, masterIP string, workerIPs []string, targetVersion string, otherControlPlaneIPs ...string) error {
	minor := K8sMinorFromVersion(targetVersion)
	repoSwitch := fmt.Sprintf(
		"curl -fsSL https://pkgs.k8s.io/core:/stable:/v%[1]s/deb/Release.key | gpg --dearmor --yes -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg && "+
			"echo 'deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v%[1]s/deb/ /' >/etc/apt/sources.list.d/kubernetes.list && "+
			"apt-get "+aptLockWait+" update", minor)
	kubeadmPkg := "apt-mark unhold kubeadm && apt-get " + aptLockWait + " install -y kubeadm && apt-mark hold kubeadm"
	kubeletPkg := "apt-mark unhold kubelet kubectl && apt-get " + aptLockWait + " install -y kubelet kubectl && apt-mark hold kubelet kubectl && systemctl restart kubelet"

	// A highly available control plane is upgraded one member at a time, each
	// drained first, so the other members keep serving (and etcd keeps its
	// quorum) throughout. A single control plane is upgraded exactly as before:
	// there is nowhere to drain it to.
	ha := len(otherControlPlaneIPs) > 0

	// Control plane: upgrade kubeadm, apply, then kubelet.
	steps := []string{
		repoSwitch,
		kubeadmPkg,
		fmt.Sprintf("kubeadm upgrade apply -y v%s", strings.TrimPrefix(targetVersion, "v")),
		kubeletPkg,
	}
	if ha {
		steps = controlPlaneUpgradeSteps(repoSwitch, kubeadmPkg, fmt.Sprintf("kubeadm upgrade apply -y v%s", strings.TrimPrefix(targetVersion, "v")), kubeletPkg)
	}
	for _, cmd := range steps {
		if out, err := sshRun(signer, user, masterIP, cmd, 20*time.Minute); err != nil {
			return fmt.Errorf("control-plane upgrade step failed: %w (output: %s)", err, LastLines(out, 15))
		}
	}

	// The other control planes: `kubeadm upgrade node`, one at a time, after the
	// first one's `upgrade apply` moved the cluster's configuration.
	for _, ip := range otherControlPlaneIPs {
		for _, cmd := range controlPlaneUpgradeSteps(repoSwitch, kubeadmPkg, "kubeadm upgrade node", kubeletPkg) {
			if out, err := sshRun(signer, user, ip, cmd, 20*time.Minute); err != nil {
				return fmt.Errorf("control plane %s upgrade step failed: %w (output: %s)", ip, err, LastLines(out, 15))
			}
		}
	}

	// Workers: upgrade kubeadm, node config, then kubelet.
	for _, ip := range workerIPs {
		wSteps := []string{
			repoSwitch,
			kubeadmPkg,
			"kubeadm upgrade node",
			kubeletPkg,
		}
		for _, cmd := range wSteps {
			if out, err := sshRun(signer, user, ip, cmd, 20*time.Minute); err != nil {
				return fmt.Errorf("worker %s upgrade step failed: %w (output: %s)", ip, err, LastLines(out, 15))
			}
		}
	}
	return nil
}

// controlPlaneUpgradeSteps are the steps of ONE member of a highly available
// control plane: its kubeadm, then the drain, the upgrade itself, the kubelet,
// and the uncordon — so at most one member is ever out of service.
func controlPlaneUpgradeSteps(repoSwitch, kubeadmPkg, upgrade, kubeletPkg string) []string {
	return []string{repoSwitch, kubeadmPkg, controlPlaneDrainCommand(), upgrade, kubeletPkg, controlPlaneUncordonCommand()}
}

// ─── Self-managed worker lifecycle, shared by every raw-compute provider ────
//
// DigitalOcean grew these first (join with the external cloud-provider flags,
// drain-then-delete on scale-down, a deterministic scale plan) and the other
// providers re-implemented — or stubbed — them. They live here so a fix lands
// once: a scale-down on AWS, Azure, GCP or Civo drains exactly like one on
// DigitalOcean, and the CSI startup taint is spelled in one place.

// ExternalCloudProviderFlag is the kubelet argument that defers node
// initialisation to a cloud-controller-manager.
const ExternalCloudProviderFlag = "--cloud-provider=external"

// kubeletExtraArgs builds the KUBELET_EXTRA_ARGS value, separated from the SSH
// plumbing so the flag set can be asserted without a cluster.
func kubeletExtraArgs(externalCCM, csiStartupTaint bool, privateIP string, node ...NodeIdentity) string {
	return kubeletFlags(externalCCM, csiStartupTaint, privateIP, NodeRegistration{}, node...)
}

// kubeletFlags is kubeletExtraArgs plus what the node declares about itself at
// registration (its node group's labels and taints).
//
// Every taint goes into ONE --register-with-taints and every label into ONE
// --node-labels: the kubelet's taint flag replaces its value on each use rather
// than appending, so a second flag would silently drop the CSI startup taint (or
// the pool's) and the node would take pods before it should.
//
// node, when given, is the name the node registers under (--hostname-override)
// and, for a CCM that resolves nodes by it, its --provider-id (NodeIdentity).
func kubeletFlags(externalCCM, csiStartupTaint bool, privateIP string, reg NodeRegistration, node ...NodeIdentity) string {
	var parts []string
	if externalCCM {
		parts = append(parts, ExternalCloudProviderFlag)
	}
	if privateIP != "" {
		parts = append(parts, "--node-ip="+privateIP)
	}
	if len(node) > 0 {
		if name := strings.TrimSpace(node[0].Name); name != "" {
			parts = append(parts, "--hostname-override="+name)
		}
		if id := strings.TrimSpace(node[0].ProviderID); id != "" {
			parts = append(parts, "--provider-id="+id)
		}
	}
	if len(reg.Labels) > 0 {
		keys := make([]string, 0, len(reg.Labels))
		for k := range reg.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		labels := make([]string, 0, len(keys))
		for _, k := range keys {
			labels = append(labels, k+"="+reg.Labels[k])
		}
		parts = append(parts, "--node-labels="+strings.Join(labels, ","))
	}
	var taints []string
	if csiStartupTaint {
		taints = append(taints, globals.NodeCSIStartupTaint+"=:NoSchedule")
	}
	for _, t := range reg.Taints {
		taints = append(taints, t.Key+"="+t.Value+":"+t.Effect)
	}
	if len(taints) > 0 {
		parts = append(parts, "--register-with-taints="+strings.Join(taints, ","))
	}
	return strings.Join(parts, " ")
}

// NodeRegistration is what a worker declares about itself when its kubelet
// registers: labels and taints that must be on the Node from its first moment,
// before the scheduler can place anything on it. Applying them afterwards would
// leave a window in which general pods land on a pool meant for batch only.
type NodeRegistration struct {
	Labels map[string]string
	Taints []types.TaintSpec
	// DetectGPU makes EnableWorkerKubelet probe the machine for an NVIDIA GPU
	// first and, on finding one, install the driver and container toolkit and
	// register the node with nvidia.com/gpu.present=true (gpu_node.go). Set for
	// the models pool only.
	DetectGPU bool
}

// BatchPoolRegistration is the batch node pool's label and taint (design 0025
// D14): adhar.io/node-pool=batch and adhar.io/batch=true:NoSchedule.
func BatchPoolRegistration() NodeRegistration {
	return NodeRegistration{
		Labels: map[string]string{globals.BatchNodePoolLabel: globals.BatchNodePoolValue},
		Taints: []types.TaintSpec{{Key: globals.BatchNodePoolTaintKey, Value: globals.BatchNodePoolTaintValue, Effect: "NoSchedule"}},
	}
}

// batchPoolMachine matches a machine of the batch node group. Every
// compute-mode provider names a worker `<…>-<group>-<index>` (DigitalOcean and
// Civo `adhar-<cluster>-<group>-<n>`, AWS `<cluster>-<group>-<n>`, GCP and
// Azure `<cluster>-worker-<group>-<n>`), and the group name `batch` is reserved
// for the pool (config validation refuses it in nodeGroups).
var batchPoolMachine = regexp.MustCompile(`(^|-)` + regexp.QuoteMeta(globals.BatchNodeGroupName) + `-[0-9]+$`)

// WorkerRegistration is what a compute-mode worker registers with, read from
// its machine name. The name is the one fact every join path has, the create
// path and the scale path alike (`adhar cluster scale` and the node autoscaler
// know only a group name, never the group's labels), so a pool node joined by
// any of them carries the pool's label and taint.
func WorkerRegistration(machineName string) NodeRegistration {
	if IsBatchPoolMachine(machineName) {
		return BatchPoolRegistration()
	}
	if IsModelPoolMachine(machineName) {
		return ModelPoolRegistration()
	}
	return NodeRegistration{}
}

// IsBatchPoolMachine reports whether a compute-mode machine belongs to the batch
// node pool, by the same `-batch-<n>` name WorkerRegistration reads. A scale path
// that counts its group's members by anything coarser than the group name must
// use it to keep the pool's machines out of the general workers' count and the
// general workers out of the pool's.
func IsBatchPoolMachine(machineName string) bool {
	return batchPoolMachine.MatchString(strings.TrimSpace(machineName))
}

// EnableWorkerKubelet is EnableExternalCloudProvider for a WORKER: the same
// flags, plus the labels and taints its node group registers with (see
// WorkerRegistration).
func EnableWorkerKubelet(signer ssh.Signer, user, ip, privateIP string, externalCCM, csiStartupTaint bool, reg NodeRegistration, node ...NodeIdentity) error {
	// Before the kubelet args: the GPU label must be on the Node from its
	// first registration, and containerd must already run the nvidia runtime
	// when the device plugin's pod starts.
	reg, err := registrationAfterGPUProbe(signer, user, ip, reg)
	if err != nil {
		return err
	}
	return writeKubeletArgs(signer, user, ip, kubeletFlags(externalCCM, csiStartupTaint, privateIP, reg, node...))
}

// EnableExternalCloudProvider writes the kubelet extra args a raw-compute
// node needs BEFORE it joins, then restarts the kubelet:
//
//   - --cloud-provider=external, when the provider installs a CCM: without it
//     the node is never initialised by the CCM;
//   - --node-ip=<privateIP>: without it the kubelet registers no InternalIP
//     until the CCM initialises the node, which deadlocks scheduling (Cilium
//     cannot start without a node IP, the CCM cannot schedule until Cilium
//     clears its taint) and breaks kubectl logs/exec through the API server;
//   - --hostname-override=<name>, when the caller supplies a NodeIdentity: the
//     node's simple name (`<cluster>-cp-0`, `<cluster>-workers-3`, see
//     node_names.go) instead of whatever hostname the cloud image set. It has to
//     be set before the node joins, because the name a node registers under is
//     fixed at join time. A legacy AWS cluster passes the instance's PRIVATE DNS
//     NAME here: without a providerID the AWS CCM resolves a node by that FQDN
//     (ip-10-0-1-80.ap-southeast-1.compute.internal), and a node registered under
//     the short hostname Ubuntu picks (ip-10-0-1-80) stays
//     node.cloudprovider.kubernetes.io/uninitialized:NoSchedule forever, so
//     NOTHING in the cluster can schedule;
//   - --provider-id=<id>, when the NodeIdentity carries one: the AWS CCM resolves
//     a node by spec.providerID FIRST and by name only without one, so it is what
//     lets an EC2 node take a simple name;
//   - --register-with-taints=<globals.NodeCSIStartupTaint>=:NoSchedule on a
//     WORKER whose provider installs a CSI driver: the scheduler enforces the
//     per-node volume attach limit only once the CSI node plugin has published
//     a CSINode, and before that it packs the node past the cloud's ceiling
//     (11 attachments on a 7-volume DigitalOcean droplet, seen twice). The node
//     autoscaler lifts the taint the moment the CSINode appears.
//
// Idempotent: a node whose /etc/default/kubelet already carries the flags is
// left alone, so a re-run of `adhar up` never restarts a healthy kubelet.
// node is variadic: a node of a cluster built before simple names passes none
// and keeps registering exactly as it always has.
//
// An EXISTING node is never renamed by this: writeKubeletArgs leaves a file that
// already carries the flags alone, and the name is fixed at join time anyway.
func EnableExternalCloudProvider(signer ssh.Signer, user, ip, privateIP string, externalCCM, csiStartupTaint bool, node ...NodeIdentity) error {
	return writeKubeletArgs(signer, user, ip, kubeletExtraArgs(externalCCM, csiStartupTaint, privateIP, node...))
}

// writeKubeletArgs appends KUBELET_EXTRA_ARGS to /etc/default/kubelet and
// restarts the kubelet, unless the file already carries them.
func writeKubeletArgs(signer ssh.Signer, user, ip, args string) error {
	if args == "" {
		return nil
	}
	flags := "KUBELET_EXTRA_ARGS=" + args
	marker := strings.Fields(args)[0]
	_, err := sshRun(signer, user, ip,
		"grep -q -- '"+marker+"' /etc/default/kubelet 2>/dev/null || { echo '"+flags+"' >> /etc/default/kubelet && systemctl restart kubelet; }", 2*time.Minute)
	return err
}

// JoinCommand mints a fresh bootstrap token on the control plane and returns
// the `kubeadm join …` line a new worker runs. Tokens expire (24h), so a
// scale-up hours after `adhar up` must not reuse the bootstrap one.
func JoinCommand(signer ssh.Signer, user, masterIP string) (string, error) {
	out, err := sshRun(signer, user, masterIP, "kubeadm token create --print-join-command", 2*time.Minute)
	if err != nil {
		return "", fmt.Errorf("creating a kubeadm join token on %s: %w", masterIP, err)
	}
	return strings.TrimSpace(out), nil
}

// RetireWorker drains a worker and removes its Node object through the
// control plane's admin kubeconfig, so the cloud instance can be deleted
// without stranding pods or leaving a NotReady ghost node behind. A failed
// drain is reported, not fatal: the node is going away regardless, and the
// pods it still holds are rescheduled once the Node object is gone.
//
// Except a node that holds node-local volumes: those pods are NOT rescheduled,
// because their data is that machine's disk. RetireWorker refuses such a node
// (and one whose volumes it cannot read) with a *RetireRefusedError, which
// every caller must return rather than log — see IsRetireRefused.
func RetireWorker(signer ssh.Signer, user, masterIP, nodeName string) error {
	if err := refuseNodeLocalData(signer, user, masterIP, nodeName); err != nil {
		return err
	}
	drain := fmt.Sprintf(
		"kubectl --kubeconfig /etc/kubernetes/admin.conf drain %[1]s --ignore-daemonsets --delete-emptydir-data --timeout=5m || true; "+
			"kubectl --kubeconfig /etc/kubernetes/admin.conf delete node %[1]s --ignore-not-found", nodeName)
	out, err := sshRun(signer, user, masterIP, drain, 10*time.Minute)
	if err != nil {
		return fmt.Errorf("retiring node %s: %w (%s)", nodeName, err, LastLines(out, 5))
	}
	return nil
}

// WorkerScalePlan decides which workers to add or remove to move a node group
// from its current members to a desired count. Names are `<prefix><index>`;
// new workers take the lowest free indices from 1, removals take the
// highest-indexed members first (the youngest, least likely to hold state).
// Pure, so every provider's scale-up/down is exercised by the same unit tests.
// A group whose machines may carry more than one name form plans through
// GroupNaming.Plan instead.
func WorkerScalePlan(prefix string, current []string, desired int) (add, remove []string) {
	return GroupNaming{Prefix: prefix, First: 1}.Plan(current, desired)
}

// ControlPlaneVersion reports the Kubernetes version the control plane is
// actually running, read from the master over SSH.
//
// A node added later must match the running control plane, not a default or a
// remembered value: install the wrong minor and the new kubelet is skewed from
// the API server it joins. The CLI knows the version from its own state file,
// but the adhar-controlplane node autoscaler does not — it has no state file at all —
// and discovery from the cloud cannot see inside the machines. Asking the master
// is the only source that is correct by construction.
//
// Until this existed, a cluster discovered rather than remembered carried a
// hardcoded "v1.29.0", which would have prepared a 1.29 worker for a v1.37
// cluster (2026-10-04).
func ControlPlaneVersion(signer ssh.Signer, user, masterIP string) (string, error) {
	// kubeadm is the component that will install the packages, so its own
	// version is the one to match. `-o short` prints e.g. "v1.37.1".
	out, err := sshRun(signer, user, masterIP, "kubeadm version -o short", 2*time.Minute)
	if err == nil {
		if v := strings.TrimSpace(out); strings.HasPrefix(v, "v") {
			return v, nil
		}
	}
	// Fall back to the kubelet: a control plane can be healthy with kubeadm
	// missing from PATH, and the kubelet version is equally authoritative.
	out, ferr := sshRun(signer, user, masterIP, "kubelet --version", 2*time.Minute)
	if ferr != nil {
		if err != nil {
			return "", fmt.Errorf("reading the control-plane version from %s: %w", masterIP, err)
		}
		return "", fmt.Errorf("reading the control-plane version from %s: %w", masterIP, ferr)
	}
	// "Kubernetes v1.37.1"
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) > 0 {
		if v := fields[len(fields)-1]; strings.HasPrefix(v, "v") {
			return v, nil
		}
	}
	return "", fmt.Errorf("could not parse a Kubernetes version from %q on %s", strings.TrimSpace(out), masterIP)
}

// OrphanGrace is how long a worker VM may exist without being a node before
// it counts as a failed join rather than one still in progress: create, node
// prep (~3 min) and join (~1 min) run within one scale call, and twenty
// minutes is several times that.
const OrphanGrace = 20 * time.Minute

// WorkerVM is one cloud instance of a node group, as a scale decision sees it.
type WorkerVM struct {
	Name string
	// Addrs are the instance's private and public addresses: a node is found
	// by them when its name differs from the instance's (EC2 hostnames).
	Addrs []string
	// Young is true while the VM is inside OrphanGrace — or its age is unknown.
	Young bool
}

// JoinedScalePlan is a scale decision made against the NODES a node group
// has, not its VMs.
type JoinedScalePlan struct {
	// Add are new instance names, at indices no VM (orphan included) uses.
	Add []string
	// Remove are joined members to drain and delete, highest index first.
	Remove []string
	// Discard are VMs that never became nodes and are past OrphanGrace. They
	// have no node to drain — delete the instance only.
	Discard []string
}

// PlanJoinedWorkers is WorkerScalePlan over the workers that actually JOINED.
//
// Planning from the VM list counts a VM whose join failed as capacity, and it
// stays one: on 2026-10-22 a DigitalOcean cluster logged a successful "scale
// to 5" every three minutes for hours while it had four nodes, all at 99% of
// their memory, and every CI build waited for a node that never came. Here a
// member is a VM the control plane lists (by name, or by address for clouds
// whose node names are hostnames); a young non-member is a join in progress
// and counts without being touched; an old one is discarded.
//
// An empty node list means the control plane could not be asked, never that
// every VM is an orphan: the plan then falls back to the VM list.
func PlanJoinedWorkers(prefix string, vms []WorkerVM, joined JoinedNodes, desired int) JoinedScalePlan {
	return PlanJoinedGroup(GroupNaming{Prefix: prefix, First: 1}, vms, joined, desired)
}

// PlanJoinedGroup is PlanJoinedWorkers for a group described by a GroupNaming:
// members are recognised under every prefix the group's machines carry, new
// machines take g.Prefix.
func PlanJoinedGroup(g GroupNaming, vms []WorkerVM, joined JoinedNodes, desired int) JoinedScalePlan {
	var plan JoinedScalePlan
	all := make([]string, 0, len(vms))
	for _, vm := range vms {
		all = append(all, vm.Name)
	}
	if len(joined.Names) == 0 {
		plan.Add, plan.Remove = g.Plan(all, desired)
		return plan
	}
	var members []string
	inFlight := 0
	for _, vm := range vms {
		switch {
		case vmJoined(vm, joined):
			members = append(members, vm.Name)
		case vm.Young:
			inFlight++
		default:
			plan.Discard = append(plan.Discard, vm.Name)
		}
	}
	sort.Strings(plan.Discard)
	if desired < 0 {
		desired = 0
	}
	have := len(members) + inFlight
	switch {
	case desired > have:
		// Every existing name stays reserved, discarded ones included, so a
		// new VM never reuses the name of one being deleted.
		// Distinct indices: WorkerScalePlan counts each index once, and two
		// VMs can carry the same name (an orphan named after a live node).
		distinct := map[string]bool{}
		for _, name := range all {
			if g.IsMember(name) {
				distinct[name] = true
			}
		}
		add, _ := g.Plan(all, len(distinct)+desired-have)
		plan.Add = add
	case desired < have:
		_, remove := g.Plan(members, max(desired-inFlight, 0))
		plan.Remove = remove
	}
	return plan
}

// vmJoined decides membership by ADDRESS whenever the VM's addresses are
// known, and by name only when they are not. Names can collide: the
// DigitalOcean orphan of 2026-10-22 was named after a live node, and a name
// match would have counted it as that node.
func vmJoined(vm WorkerVM, joined JoinedNodes) bool {
	for _, a := range vm.Addrs {
		if a != "" && joined.Addresses[a] {
			return true
		}
	}
	for _, a := range vm.Addrs {
		if a != "" {
			return false
		}
	}
	return joined.Names[vm.Name]
}
