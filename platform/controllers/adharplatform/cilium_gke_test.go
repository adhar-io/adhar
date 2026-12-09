package adharplatform

import (
	"strings"
	"testing"
)

// On GKE containerd searches only /home/kubernetes/bin for CNI plugins, so
// Cilium must install cilium-cni there, in all three places the chart names
// the directory. Anywhere else the chart default stays.
func TestCiliumInstallsItsCNIPluginWhereGKEsContainerdLooks(t *testing.T) {
	for _, tc := range []struct{ provider, mode, want string }{
		{"gcp", "managed", "/home/kubernetes/bin"},
		{"gke", "managed", "/home/kubernetes/bin"},
		{"gcp", "compute", ""},
		{"gcp", "", ""},
		{"gcp", "provided", ""},
		{"aws", "managed", ""},
		{"kind", "", ""},
	} {
		if got := cniBinDirFor(tc.provider, tc.mode); got != tc.want {
			t.Errorf("cniBinDirFor(%q, %q) = %q, want %q", tc.provider, tc.mode, got, tc.want)
		}
	}

	install := ciliumRepoFile(t, ciliumInstallRel)
	out, ok := withCiliumCNIBinDir([]byte(install), gkeCNIBinDir)
	if !ok {
		t.Fatal("the embedded Cilium manifest no longer carries the cni-path hostPath and both BIN_PATH envs; " +
			"a GKE bring-up would refuse to install Cilium")
	}
	got := string(out)
	if strings.Contains(got, "/opt/cni/bin\n") {
		t.Error("a host-side path still names /opt/cni/bin after moving the plugins to /home/kubernetes/bin")
	}
	if n := strings.Count(got, "value: /home/kubernetes/bin\n"); n != 2 {
		t.Errorf("%d BIN_PATH envs point at /home/kubernetes/bin, want 2 (mount-cgroup, apply-sysctl-overwrites)", n)
	}
	if !strings.Contains(got, "path:  /home/kubernetes/bin\n") {
		t.Error("the cni-path hostPath does not point at /home/kubernetes/bin")
	}
	// The container side of the mount is the install script's, not the host's.
	if !strings.Contains(got, "mountPath: /host/opt/cni/bin") {
		t.Error("the in-container mount path changed; the install-cni script copies to /host/opt/cni/bin")
	}

	if _, ok := withCiliumCNIBinDir([]byte(strings.Replace(install, "value: /opt/cni/bin", "value: /usr/lib/cni", 1)), gkeCNIBinDir); ok {
		t.Error("a manifest missing one BIN_PATH anchor must be refused, not half-moved")
	}
}
