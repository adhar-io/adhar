package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The image-scan gate excuses two finding classes, both in layers a
// buildpack wrote, and each must stay narrow, justified and time-boxed.
//
// (1) RETIRED 2026-12-17: Go stdlib CVEs excused by purl (`pkg:golang/stdlib`)
// in the buildpack helpers. The purl matched the application's own Go binary
// too — for a Go service, exactly where a net/http CVE IS reachable — so no
// entry may be scoped by purl any more.
//
// (2) A CVE in a buildpack's LAUNCH-layer Go binary — an exec.d entry, or the
// libpak helper/helper it links to — which the CNB launcher runs at every
// container start and so cannot be stripped, and which no published buildpack
// release fixes: GHSA-8r27-mm5g-38ww in npm-install's 0-setup-symlinks (no fix
// at all, 2026-12-06) and the six Go 1.27.5 CVEs in the ca-certificates,
// bellsoft-liberica and npm-install helpers (2026-12-17). Scoped by exact PATH
// to that binary, so the same module anywhere the application put it is still
// gated; TestTheLaunchBinaryException…, below, pins that. Until 2026-12-06 this
// class held the npm CLI next to node; npm, corepack and pip are now whited out
// of the image (buildpacks-build `strip`), so no entry may reach them.
//
// Class (3), build-tool packages reported from an SBOM inside a launch layer,
// is not in ignore.yaml at all (no path to scope by): it is runtime-layers.yaml,
// applied by trivy-scan's evaluate step, and empty since pip is stripped.
// Classes (2) and (3) are the runtime-layer exceptions, held to a 30-day box by
// scan_runtime_layer_exceptions_test.go.
func TestTheScanGateExcusesOnlyUnreachableBuildpackCVEs(t *testing.T) {
	path := filepath.Join(stackRoot(t), "packages", "application", "adhar-supply-chain",
		"manifests", "30-scan-verify-pipeline.yaml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	raw := string(b)

	// The gate itself must not be weakened. Since scan governance the image
	// task MEASURES (one JSON report, every severity) and its evaluate step
	// JUDGES; standalone — every pipeline but app-ci — it must still fail on
	// HIGH/CRITICAL with nothing but the buildpack exceptions applied.
	for _, forbidden := range []string{"--exit-code 0", "--severity CRITICAL\""} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("the scan gate uses %q; the exception must be a narrow allow-list, never a "+
				"blanket downgrade of what the gate reports", forbidden)
		}
	}
	// --ignore-unfixed is a project POLICY now, off unless a reviewer turns it
	// on — never a hardcoded flag on the scan.
	if strings.Count(raw, "--ignore-unfixed") != 1 ||
		!strings.Contains(raw, `[ "${PARAM_IGNORE_UNFIXED}" = "true" ] && UNFIXED="--ignore-unfixed"`) ||
		!strings.Contains(raw, `{name: ignoreUnfixed, type: string, default: "false"}`) {
		t.Error("--ignore-unfixed must only come from the ignoreUnfixed param, which defaults to false")
	}
	for _, want := range []string{
		`{name: severity, type: string, default: "HIGH,CRITICAL"}`,
		`{name: blocking, type: string, default: "true"}`,
		`if [ "$VERDICT" = fail ] && [ "${PARAM_BLOCKING}" = "true" ]; then`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("the scan no longer fails the pipeline by default (missing %q); a gate that only "+
				"reports is a dashboard", want)
		}
	}
	if !strings.Contains(raw, "IGNORE=/etc/trivy/ignore.yaml") || !strings.Contains(raw, `--ignorefile "$IGNORE"`) {
		t.Fatal("the scan does not read the exception file, so the buildpack CVEs still fail every " +
			"buildpack-built image and nobody can clear them")
	}

	// Parse the exception list out of the ConfigMap.
	type entry struct {
		ID        string   `yaml:"id"`
		PURLs     []string `yaml:"purls"`
		Paths     []string `yaml:"paths"`
		Statement string   `yaml:"statement"`
		ExpiredAt string   `yaml:"expired_at"`
	}
	var found bool
	for _, doc := range strings.Split(raw, "\n---\n") {
		var cm struct {
			Kind     string                `yaml:"kind"`
			Metadata struct{ Name string } `yaml:"metadata"`
			Data     map[string]string     `yaml:"data"`
		}
		if yaml.Unmarshal([]byte(doc), &cm) != nil || cm.Kind != "ConfigMap" {
			continue
		}
		if cm.Metadata.Name != "trivy-buildpack-exceptions" {
			continue
		}
		found = true
		var ign struct {
			Vulnerabilities []entry `yaml:"vulnerabilities"`
		}
		if err := yaml.Unmarshal([]byte(cm.Data["ignore.yaml"]), &ign); err != nil {
			t.Fatalf("the exception file is not valid YAML (%v); trivy would ignore it silently and "+
				"the gate would keep failing with no clue why", err)
		}
		if len(ign.Vulnerabilities) == 0 {
			t.Fatal("the exception file lists nothing; this guard is checking nothing")
		}
		for _, v := range ign.Vulnerabilities {
			// Scoped by PATH: never a bare CVE id, which would excuse it
			// everywhere, and never a purl — `pkg:golang/stdlib` excused the
			// application's own Go binary too (class 1, retired 2026-12-17).
			if len(v.Paths) == 0 {
				t.Errorf("%s is excused with no path scope, so it is suppressed anywhere it appears, "+
					"including in application code", v.ID)
			}
			if len(v.PURLs) > 0 {
				t.Errorf("%s is scoped by purl %v; a purl excuses the same package in the application's "+
					"own binaries too — name the buildpack binary's exact path instead", v.ID, v.PURLs)
			}
			// A path scope may only name one launch-layer exec.d binary (class
			// 2), exactly: Trivy matches `paths` as doublestar globs, so a `*`
			// or `**` could reach the application's own files.
			for _, p := range v.Paths {
				if !launchExecDBinary.MatchString(p) || strings.ContainsAny(p, "*?[]{}\\") || strings.Contains(p, "..") {
					t.Errorf("%s is scoped to path %q; a path exception may only name one buildpack's "+
						"launch-layer exec.d binary — which runs at start and cannot be stripped — "+
						"exactly, with no glob", v.ID, p)
				}
				if strings.HasPrefix(p, "layers/paketo-buildpacks_node-engine/node/lib/node_modules/") ||
					strings.Contains(p, "/site-packages/pip") {
					t.Errorf("%s is scoped to %q, inside a build tool buildpacks-build strips; the finding "+
						"is gone from the image, and an exception there would only hide a broken strip", v.ID, p)
				}
			}
			// Justified, so a reader knows why it was accepted.
			if len(strings.TrimSpace(v.Statement)) < 40 {
				t.Errorf("%s has no real justification (%q); an unexplained exception is "+
					"indistinguishable from someone silencing a finding", v.ID, v.Statement)
			}
			// Time-boxed, and the box must not already be open-ended.
			if v.ExpiredAt == "" {
				t.Errorf("%s never expires; the upstream fix is days away and an exception with no "+
					"end date outlives the reason it was granted", v.ID)
				continue
			}
			exp, perr := time.Parse("2006-01-02", v.ExpiredAt)
			if perr != nil {
				t.Errorf("%s has an unparseable expired_at %q; trivy drops a malformed entry and the "+
					"suppression silently stops working", v.ID, v.ExpiredAt)
				continue
			}
			if exp.After(time.Now().AddDate(0, 6, 0)) {
				t.Errorf("%s is excused until %s, more than six months out; that is not a time-box",
					v.ID, v.ExpiredAt)
			}
		}
	}
	if !found {
		t.Fatal("no trivy-buildpack-exceptions ConfigMap; the scan mounts one, so the task would fail " +
			"to start")
	}
}

// npmBundledInNodeEngine is where paketo's node-engine puts the npm CLI it ships
// with node, inside the Node.js launch layer of every Node image — and which
// buildpacks-build's strip now whites out (build_tool_strip_test.go).
const npmBundledInNodeEngine = "layers/paketo-buildpacks_node-engine/node/lib/node_modules/npm/node_modules/"

// The launch-binary exception (class 2) excuses that binary and nothing else.
//
// Trivy 0.58.1 (pkg/result/ignore.go) excuses a finding when an entry's id is
// the finding's AND one of its `paths` matches — as a doublestar glob — either
// the result's target or the finding's PkgPath; for a Go binary both are the
// binary's path. Checked against Trivy itself on 2026-12-06 on node-func: the
// stripped image went from 1 HIGH to 0 with the entry, the unstripped one kept
// its 26 npm findings, and a copy of npm's tar and undici placed in the
// application's launch-modules still failed.
func TestTheLaunchBinaryExceptionCannotExcuseAnythingElse(t *testing.T) {
	ex := loadRuntimeLayerExceptions(t)
	if len(ex.npm) == 0 {
		return // nothing excused by path, nothing to leak
	}
	for _, v := range ex.npm {
		for _, p := range v.Paths {
			if !trivyIgnores(ex.npm, v.ID, p, p, ex.reviewed) {
				t.Errorf("%s at %s is not excused by its own entry; the scope does not match the target Trivy "+
					"reports for a Go binary (its path), so the exception does nothing", v.ID, p)
			}
			dir, name := filepath.Split(p)
			for _, other := range []string{
				"workspace/source/" + name,
				dir + name + ".bak",
				strings.Replace(dir, "launch-modules", "build-modules", 1) + name,
				"layers/paketo-buildpacks_node-engine/node/exec.d/0-optimize-memory",
				"layers/paketo-buildpacks_adhar-unlisted/helper/helper",
				"cnb/lifecycle/launcher",
			} {
				if other == p {
					continue // the launch-modules → build-modules swap leaves a helper/helper path as it is
				}
				if trivyIgnores(ex.npm, v.ID, other, other, ex.reviewed) {
					t.Errorf("%s at %s is excused; only %s may be", v.ID, other, p)
				}
			}
		}
	}
}
