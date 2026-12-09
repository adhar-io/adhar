package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Strapi scaffolds itself on first boot with `npx create-strapi`. npx keeps that
// install under $npm_config_cache/_npx on the /tmp emptyDir, which survives a
// container restart; a scaffold killed mid-install (GKE, 2026-12-09, a node
// drain) left the package without its bin link and every restart then failed
// with `create-strapi: not found` until the pod was replaced. This runs the
// shipped scaffold step against an npx that behaves that way and requires the
// retry to succeed.
func TestAnInterruptedStrapiScaffoldIsRetriedFromScratch(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	install := readStackFile(t, "application/strapi/manifests/install.yaml")
	start := strings.Index(install, "# ── 1. Scaffold, once per volume ──")
	end := strings.Index(install, "# ── 1b.")
	if start < 0 || end < start {
		t.Fatal("strapi install.yaml no longer has the `1. Scaffold` / `1b.` sections this test runs")
	}
	step := install[start:end]
	if !strings.Contains(step, "cd /srv\n") || !strings.Contains(step, `npx -y create-strapi@"$STRAPI_VERSION"`) {
		t.Fatal("the scaffold step no longer cds to /srv and runs npx create-strapi; update this test")
	}
	dir := t.TempDir()
	srv, cache, bin := filepath.Join(dir, "srv"), filepath.Join(dir, "npm-cache"), filepath.Join(dir, "bin")
	for _, d := range []string{srv, bin, filepath.Join(cache, "_npx", "8f2d", "node_modules", "create-strapi")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// npx as the pod saw it: an existing _npx entry is reused as installed, and
	// one without a bin link fails with exit 127.
	fakeNpx := `#!/bin/bash
if [ -d "$npm_config_cache/_npx" ] && [ -n "$(ls -A "$npm_config_cache/_npx")" ]; then
  echo "sh: 1: create-strapi: not found" >&2; exit 127
fi
mkdir -p app && echo '{"name":"app"}' > app/package.json
`
	if err := os.WriteFile(filepath.Join(bin, "npx"), []byte(fakeNpx), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -e\n" + strings.Replace(step, "cd /srv\n", "cd \"$SRV\"\n", 1)
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SRV="+srv, "APP="+filepath.Join(srv, "app"),
		"npm_config_cache="+cache, "STRAPI_VERSION=5.57.0",
		"DATABASE_HOST=h", "DATABASE_PORT=5432", "DATABASE_NAME=n", "DATABASE_USERNAME=u", "DATABASE_PASSWORD=p")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a scaffold retried after an interrupted npx install fails: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(srv, "app", "package.json")); err != nil {
		t.Fatalf("the retried scaffold wrote no project: %v\n%s", err, out)
	}
}
