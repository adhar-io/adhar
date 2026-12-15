package provider

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// BYO hosts, 2026-12-15: a bare `kubeadm reset -f` stopped the Cilium agent
// with every other pod, then hung on each sandbox's CNI DEL until it timed out.
// Every reset the platform runs must go through KubeadmResetCommand.
func TestEveryKubeadmResetGoesThroughTheSafeCommand(t *testing.T) {
	bare := regexp.MustCompile("[\"`]kubeadm reset -f")
	var offenders []string
	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, loc := range bare.FindAllIndex(src, -1) {
				if filepath.Base(path) == "kubeadm.go" && inFunc(string(src), loc[0], "func KubeadmResetCommand(") {
					continue
				}
				offenders = append(offenders, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(offenders) > 0 {
		t.Errorf("a bare `kubeadm reset -f` runs outside KubeadmResetCommand, and hangs on a Cilium node: %v", offenders)
	}
}

// inFunc reports whether offset lies inside the body of the function whose
// declaration starts with decl.
func inFunc(src string, offset int, decl string) bool {
	start := strings.Index(src, decl)
	if start < 0 || offset < start {
		return false
	}
	end := strings.Index(src[start:], "\n}\n")
	return end >= 0 && offset < start+end
}

func TestTheSafeResetNeverWaitsOnTheCiliumAgent(t *testing.T) {
	cmd := KubeadmResetCommand()
	order := []string{
		"systemctl stop kubelet",
		"crictl stop",
		"rm -f /etc/cni/net.d/*",
		"/etc/cni/net.d/00-adhar-reset.conflist",
		"kubeadm reset -f",
		"rm -rf /etc/cni/net.d",
	}
	last := -1
	for _, step := range order {
		i := strings.Index(cmd, step)
		if i < 0 {
			t.Fatalf("the reset lacks %q:\n%s", step, cmd)
		}
		if i < last {
			t.Errorf("%q runs out of order:\n%s", step, cmd)
		}
		last = i
	}
	if strings.Count(cmd, "kubeadm reset") != 1 {
		t.Error("kubeadm reset runs more than once")
	}
	if !strings.Contains(cmd, "'^cilium-agent$'") {
		t.Error("the agent stopped is not exactly cilium-agent")
	}
}
