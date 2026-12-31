// Package envtest holds the tests of hack/envtest/assets.sh, the script
// `make test` resolves KUBEBUILDER_ASSETS with.
package envtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSetupEnvtest writes a setup-envtest stand-in that serves only the
// given minors and logs every version it was asked for.
func fakeSetupEnvtest(t *testing.T, served ...string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "asked")
	script := "#!/bin/sh\n" +
		"echo \"$2\" >> " + log + "\n" +
		"case \"$2\" in\n"
	for _, v := range served {
		script += "  " + v + ") echo /assets/k8s/" + v + "; exit 0 ;;\n"
	}
	script += "esac\necho 'no such version' >&2\nexit 1\n"
	bin = filepath.Join(dir, "setup-envtest")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func runAssets(t *testing.T, bin, want string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command("./assets.sh", bin, t.TempDir(), want)
	var o, e strings.Builder
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return strings.TrimSpace(o.String()), e.String(), err
}

// The wanted minor is used when it is published.
func TestAssetsUseTheWantedMinorWhenPublished(t *testing.T) {
	bin, _ := fakeSetupEnvtest(t, "1.37", "1.38")
	out, _, err := runAssets(t, bin, "1.38")
	if err != nil || out != "/assets/k8s/1.38" {
		t.Fatalf("got %q, %v; want the 1.38 assets", out, err)
	}
}

// Strict: the suite runs on k8s.io/api's minor or not at all. Until
// 2026-12-31 an unpublished minor fell back to the one below it, and `make
// test` ran on v1.37 while the platform ran v1.38.
func TestAssetsNeverFallBackToAnOlderMinor(t *testing.T) {
	bin, log := fakeSetupEnvtest(t, "1.36", "1.37")
	out, stderr, err := runAssets(t, bin, "1.38")
	if err == nil || out != "" {
		t.Fatalf("got %q, %v; want a failure, not the 1.37 assets", out, err)
	}
	if !strings.Contains(stderr, "no assets for Kubernetes 1.38") {
		t.Errorf("the refusal does not say which minor is missing: %q", stderr)
	}
	asked, _ := os.ReadFile(log)
	if got := strings.Fields(string(asked)); len(got) != 1 || got[0] != "1.38" {
		t.Errorf("asked for %v; want 1.38 only", got)
	}
}

// Nothing published within reach is an error, not an empty KUBEBUILDER_ASSETS.
func TestAssetsFailWhenNothingIsPublished(t *testing.T) {
	bin, _ := fakeSetupEnvtest(t, "1.20")
	out, _, err := runAssets(t, bin, "1.38")
	if err == nil || out != "" {
		t.Fatalf("got %q, %v; want a failure with no path", out, err)
	}
}
