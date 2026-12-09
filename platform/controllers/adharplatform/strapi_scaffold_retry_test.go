package adharplatform

import (
	"encoding/json"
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

// Strapi's plugins take @strapi/admin as a `^5` peer, so a fresh install hoisted
// the newest admin (5.66.0) beside the pinned 5.57.0 framework and the admin
// build failed on a module only the newer design system has (AKS, 2026-12-09).
// The shipped step must pin the lockstep packages to STRAPI_VERSION, reinstall
// once, and on the next boot change nothing.
func TestStrapiHoldsItsLockstepPackagesAtTheScaffoldedVersion(t *testing.T) {
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("npm not available")
	}
	install := readStackFile(t, "application/strapi/manifests/install.yaml")
	start := strings.Index(install, "# ── 1d.")
	end := strings.Index(install, "# ── 2. Teach the project")
	if start < 0 || end < start {
		t.Fatal("strapi install.yaml no longer has the `1d.` step this test runs")
	}
	dir := t.TempDir()
	app, bin, srv := filepath.Join(dir, "app"), filepath.Join(dir, "bin"), filepath.Join(dir, "srv")
	for _, d := range []string{app, bin, srv} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "package.json"), []byte(`{"name":"app","dependencies":{"@strapi/strapi":"5.57.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// npm as the pod has it, except that `install` only records itself.
	wrapper := "#!/bin/bash\nif [ \"$1\" = install ]; then echo install >> \"$LOG\"; exit 0; fi\nexec " + npm + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "installs")
	step := strings.ReplaceAll(install[start:end], "/srv/.admin-built", filepath.Join(srv, ".admin-built"))
	run := func() string {
		cmd := exec.Command("bash", "-c", "set -eu\n"+step)
		cmd.Dir = app
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "LOG="+log, "STRAPI_VERSION=5.57.0",
			"npm_config_cache="+filepath.Join(dir, "cache"), "npm_config_update_notifier=false")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("the pin step failed: %v\n%s", err, out)
		}
		b, _ := os.ReadFile(log)
		return string(b)
	}
	if err := os.WriteFile(filepath.Join(srv, ".admin-built"), []byte("5.57.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A tree and lockfile resolved BEFORE the pins: npm applies new overrides
	// over them badly, so they must go.
	if err := os.MkdirAll(filepath.Join(app, "node_modules", "@strapi", "admin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "package-lock.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run(); strings.Count(got, "install") != 1 {
		t.Fatalf("first boot ran npm install %d times, want once", strings.Count(got, "install"))
	}
	for _, stale := range []string{"node_modules/@strapi/admin", "package-lock.json"} {
		if _, err := os.Stat(filepath.Join(app, stale)); err == nil {
			t.Errorf("%s resolved before the pins survived the reinstall", stale)
		}
	}
	if _, err := os.Stat(filepath.Join(srv, ".admin-built")); err == nil {
		t.Fatal("the admin build marker survived a change of the installed packages")
	}
	pkg, err := os.ReadFile(filepath.Join(app, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Overrides map[string]string `json:"overrides"`
	}
	if err := json.Unmarshal(pkg, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"admin", "content-manager", "upload", "i18n"} {
		if manifest.Overrides["@strapi/"+p] != "5.57.0" {
			t.Errorf("package.json does not hold @strapi/%s at 5.57.0:\n%s", p, pkg)
		}
	}
	if _, ok := manifest.Overrides["@strapi/core"]; ok {
		t.Error("@strapi/core is overridden; step 1c deletes that override and every boot would reinstall")
	}
	if got := run(); strings.Count(got, "install") != 1 {
		t.Fatal("a second boot with the pins in place reinstalled")
	}
}
