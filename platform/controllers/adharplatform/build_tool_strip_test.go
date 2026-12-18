package adharplatform

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Build tools out of the runtime image (buildpacks-build, step `strip`).
//
// paketo's node-engine puts npm and corepack in the SAME launch layer as node,
// and the prebuilt CPython carries pip in its site-packages. Their bundled
// dependencies refused every Node and Python image at the scan gate —
// node-func: 26 of 27 HIGH findings inside npm (GCP, 2026-12-06) — and the
// runtime-layer waivers that excused them had expired. The permanent fix is to
// ship images without them: after the lifecycle exports, the strip step
// appends ONE layer of OCI whiteouts for exactly the tool paths that exist in
// a launch layer, unless a launch process runs the tool, moves the tags and
// reports the new digest, which every later app-ci stage pins.
//
// These tests RUN the step's shell against the real config, manifest and layer
// listings of node-func, the python-web-service template and transaction-service
// (testdata/build-tool-strip, captured 2026-12-06), with a fake crane that
// keeps a registry in a directory — so they pin what the step does, not how it
// is spelled. Verified end to end the same day with the real crane 0.21.9,
// Trivy 0.58.1 and docker: node-func 27 HIGH → 1, the Python image 5 → 0, both
// images start and serve with the tool gone, and the application's own tar,
// undici and urllib3 are still found.

const (
	stripImage     = "harbor-core.adhar-system.svc.cluster.local/library/app"
	nodeEngineDir  = "layers/paketo-buildpacks_node-engine/node"
	cpythonDir     = "layers/paketo-buildpacks_cpython/cpython"
	stripFixtureFS = "testdata/build-tool-strip"
)

// fakeCrane is the subset of crane the strip step calls, over a registry kept
// in $FAKE_REGISTRY: images/<digest>/{config,manifest}.json, tags/<tag>,
// blobs/<digest>. FAKE_TAMPER makes `append` change the image config too;
// FAKE_NO_TAG makes it push without tagging.
const fakeCrane = `#!/usr/bin/env bash
set -euo pipefail
R="$FAKE_REGISTRY"
echo "$*" >> "$R/calls.log"
h() { if command -v sha256sum >/dev/null 2>&1; then sha256sum | cut -d' ' -f1; else shasum -a 256 | cut -d' ' -f1; fi; }
resolve() { case "$1" in *@sha256:*) echo "${1##*@}" ;; *) cat "$R/tags/${1##*:}" ;; esac; }
cmd=$1; shift
case "$cmd" in
  digest) resolve "$1" ;;
  config) cat "$R/images/$(resolve "$1")/config.json" ;;
  manifest) cat "$R/images/$(resolve "$1")/manifest.json" ;;
  blob) cat "$R/blobs/${1##*@}" ;;
  append)
    while [ $# -gt 0 ]; do case "$1" in -b) base=$2; shift 2 ;; -f) layer=$2; shift 2 ;; -t) target=$2; shift 2 ;; *) shift ;; esac; done
    bd=$(resolve "$base"); cp "$layer" "$R/appended.tar"
    ld="sha256:$(h < "$layer")"
    jq -c --arg ld "$ld" --arg tamper "${FAKE_TAMPER:-}" '.rootfs.diff_ids += [$ld] | .history = ((.history // []) + [{}])
      | if $tamper != "" then .config.Labels.tampered = "yes" else . end' "$R/images/$bd/config.json" > "$R/new.json"
    nd="sha256:$(h < "$R/new.json")"
    mkdir -p "$R/images/$nd"; mv "$R/new.json" "$R/images/$nd/config.json"
    jq -c --arg ld "$ld" '.layers += [{mediaType: "application/vnd.docker.image.rootfs.diff.tar.gzip", digest: $ld, size: 1}]' \
      "$R/images/$bd/manifest.json" > "$R/images/$nd/manifest.json"
    [ -n "${FAKE_NO_TAG:-}" ] || echo "$nd" > "$R/tags/${target##*:}"
    echo "${target%:*}@$nd" ;;
  tag) resolve "$1" > "$R/tags.tmp"; mv "$R/tags.tmp" "$R/tags/$2" ;;
  *) echo "fake crane: unsupported $cmd" >&2; exit 2 ;;
esac
`

type stripFixture struct {
	name        string            // testdata prefix
	layers      map[string]string // CNB layer key -> listing file in testdata
	appFiles    map[string]string // files in the APP layer (path -> body)
	processes   []map[string]any  // replaces the launch processes when set
	keep        string            // ADHAR_KEEP_BUILD_TOOLS
	tagLatest   string
	tamper      bool
	noTag       bool
	extraTag    string
	rulesSource string            // rules.json; default: the shipped ConfigMap
	buildOnly   string            // CNB layer key the label marks launch = false
	extra       map[string]string // CNB layer key -> synthetic entries added to its listing
}

type stripRun struct {
	exitErr      error
	log          string
	digest       string
	stripped     string
	original     string
	whiteouts    []string // entries of the appended layer, "" when nothing was appended
	appendedHdrs []*tar.Header
	tags         map[string]string
	calls        string
}

func shippedStripRules(t *testing.T) string {
	t.Helper()
	cm := findDoc(t, docsOf(t, supplyChain+"60-build-pipelines.yaml"), "ConfigMap", "adhar-build-tool-strip")
	rules, _ := sgDig(cm, "data", "rules.json").(string)
	if strings.TrimSpace(rules) == "" {
		t.Fatal("ConfigMap adhar-build-tool-strip has no rules.json")
	}
	return rules
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func tgz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(entries[n])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(entries[n])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := zw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func runStrip(t *testing.T, fx stripFixture) stripRun {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	bash := modernBash(t)
	dir := t.TempDir()
	reg := filepath.Join(dir, "registry")
	for _, d := range []string{"images", "tags", "blobs"} {
		if err := os.MkdirAll(filepath.Join(reg, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(stripFixtureFS, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var config, manifest map[string]any
	if err := json.Unmarshal(read(fx.name+".config.json"), &config); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(read(fx.name+".manifest.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	labels := sgDig(config, "config", "Labels").(map[string]any)
	if fx.processes != nil {
		var bm map[string]any
		_ = json.Unmarshal([]byte(labels["io.buildpacks.build.metadata"].(string)), &bm)
		bm["processes"] = fx.processes
		b, _ := json.Marshal(bm)
		labels["io.buildpacks.build.metadata"] = string(b)
	}
	if fx.buildOnly != "" {
		var raw map[string]any
		_ = json.Unmarshal([]byte(labels["io.buildpacks.lifecycle.metadata"].(string)), &raw)
		for _, bp := range raw["buildpacks"].([]any) {
			key := sgDig(bp, "key").(string)
			for name, l := range sgDig(bp, "layers").(map[string]any) {
				if key+"/"+name == fx.buildOnly {
					l.(map[string]any)["launch"] = false
				}
			}
		}
		b, _ := json.Marshal(raw)
		labels["io.buildpacks.lifecycle.metadata"] = string(b)
	}
	var lm struct {
		Buildpacks []struct {
			Key    string `json:"key"`
			Layers map[string]struct {
				SHA string `json:"sha"`
			} `json:"layers"`
		} `json:"buildpacks"`
		App []struct {
			SHA string `json:"sha"`
		} `json:"app"`
	}
	if err := json.Unmarshal([]byte(labels["io.buildpacks.lifecycle.metadata"].(string)), &lm); err != nil {
		t.Fatal(err)
	}
	blobFor := map[string][]byte{} // diffID -> blob
	for _, bp := range lm.Buildpacks {
		for name, l := range bp.Layers {
			listing, ok := fx.layers[bp.Key+"/"+name]
			if !ok {
				continue
			}
			entries := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(string(read(listing))), "\n") {
				entries[line] = ""
			}
			if e := fx.extra[bp.Key+"/"+name]; e != "" {
				entries[e] = ""
			}
			blobFor[l.SHA] = tgz(t, entries)
		}
	}
	if len(lm.App) > 0 && fx.appFiles != nil {
		blobFor[lm.App[0].SHA] = tgz(t, fx.appFiles)
	}
	diffs := strList(sgDig(config, "rootfs", "diff_ids"))
	for i, raw := range sgDig(manifest, "layers").([]any) {
		digest := sgDig(raw, "digest").(string)
		b := blobFor[diffs[i]]
		if b == nil {
			b = tgz(t, map[string]string{})
		}
		if err := os.WriteFile(filepath.Join(reg, "blobs", digest), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, _ := json.Marshal(config)
	man, _ := json.Marshal(manifest)
	original := sha(cfg)
	writeFiles(t, filepath.Join(reg, "images", original), map[string]string{"config.json": string(cfg), "manifest.json": string(man)})
	extra := fx.extraTag
	if extra == "" {
		extra = "e86e63fd147a0ded8dcc4cb049cacca6286f3b30"
	}
	tagLatest := fx.tagLatest
	if tagLatest == "" {
		tagLatest = "true"
	}
	writeFiles(t, filepath.Join(reg, "tags"), map[string]string{extra: original, "latest": original})

	rules := fx.rulesSource
	if rules == "" {
		rules = shippedStripRules(t)
	}
	report := "[image]\n  tags = [\"" + stripImage + ":" + extra + "\"]\n  digest = \"" + original + "\"\n  manifest-size = 1\n"
	files := map[string]string{
		"tools/crane":        fakeCrane,
		"rules/rules.json":   rules,
		"report/report.toml": report,
	}
	if fx.keep != "" {
		files["platform/env/ADHAR_KEEP_BUILD_TOOLS"] = fx.keep
	}
	writeFiles(t, dir, files)
	if err := os.Chmod(filepath.Join(dir, "tools/crane"), 0o755); err != nil {
		t.Fatal(err)
	}
	results := filepath.Join(dir, "results")
	if err := os.MkdirAll(results, 0o755); err != nil {
		t.Fatal(err)
	}

	script := supplyChainTask(t, "60-build-pipelines.yaml", "buildpacks-build").step(t, "strip").Script
	script = tektonResultRef.ReplaceAllString(script, results+"/$1")
	for from, to := range map[string]string{
		"/tools/crane":                filepath.Join(dir, "tools/crane"),
		"/etc/adhar-strip/rules.json": filepath.Join(dir, "rules/rules.json"),
		"/build-report/report.toml":   filepath.Join(dir, "report/report.toml"),
		"/platform/env/":              filepath.Join(dir, "platform/env") + "/",
	} {
		if !strings.Contains(script, from) {
			t.Fatalf("the strip script no longer reads %s; update this harness with it", from)
		}
		script = strings.ReplaceAll(script, from, to)
	}
	cmd := exec.Command(bash, "-c", script)
	cmd.Env = append(os.Environ(),
		"FAKE_REGISTRY="+reg,
		"PARAM_IMAGE="+stripImage,
		"PARAM_EXTRA_TAG="+extra,
		"PARAM_TAG_LATEST="+tagLatest,
		"PATH="+filepath.Dir(bash)+":"+os.Getenv("PATH"),
		// macOS's bsdtar would add AppleDouble entries for extended
		// attributes; the step's busybox tar has none to add.
		"COPYFILE_DISABLE=1",
	)
	if fx.tamper {
		cmd.Env = append(cmd.Env, "FAKE_TAMPER=1")
	}
	if fx.noTag {
		cmd.Env = append(cmd.Env, "FAKE_NO_TAG=1")
	}
	out, err := cmd.CombinedOutput()
	run := stripRun{exitErr: err, log: string(out), original: original, tags: map[string]string{}}
	rd := func(p string) string { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) }
	run.digest = rd(filepath.Join(results, "digest"))
	run.stripped = rd(filepath.Join(results, "stripped"))
	run.calls = rd(filepath.Join(reg, "calls.log"))
	for _, tg := range []string{extra, "latest"} {
		run.tags[tg] = rd(filepath.Join(reg, "tags", tg))
	}
	if b, err := os.ReadFile(filepath.Join(reg, "appended.tar")); err == nil {
		tr := tar.NewReader(bytes.NewReader(b))
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			run.appendedHdrs = append(run.appendedHdrs, h)
			run.whiteouts = append(run.whiteouts, strings.TrimPrefix(h.Name, "./"))
		}
		sort.Strings(run.whiteouts)
	}
	return run
}

func nodeFixture() stripFixture {
	return stripFixture{
		name:   "node-func",
		layers: map[string]string{"paketo-buildpacks/node-engine/node": "node-engine-node.layer.txt"},
		// npm-start's start.sh, exactly as node-func ships it.
		appFiles: map[string]string{
			"/workspace/source/start.sh": "trap 'kill -TERM $CPID' TERM\ntrap 'kill -INT $CPID' INT\n" +
				"( node --enable-source-maps dist/server.js $@ ) &\nCPID=\"$!\"\nwait $CPID\ntrap - TERM INT\nwait $CPID\n",
			"/workspace/source/package.json": `{"scripts":{"prebuild":"npm run clean","start":"node --enable-source-maps dist/server.js"}}`,
		},
	}
}

func pythonFixture() stripFixture {
	return stripFixture{
		name:   "python-web-service",
		layers: map[string]string{"paketo-buildpacks/cpython/cpython": "cpython-cpython.layer.txt"},
	}
}

func wantWhiteouts(dir string, names ...string) []string {
	var out []string
	for _, n := range names {
		out = append(out, dir+"/"+filepath.Dir(n)+"/.wh."+filepath.Base(n))
	}
	sort.Strings(out)
	return out
}

// whitedOut: is path hidden by one of the whiteouts (the entry itself or
// anything under it)?
func whitedOut(whiteouts []string, path string) bool {
	for _, w := range whiteouts {
		hidden := filepath.Dir(w) + "/" + strings.TrimPrefix(filepath.Base(w), ".wh.")
		if path == hidden || strings.HasPrefix(path, hidden+"/") {
			return true
		}
	}
	return false
}

func assertStrippedTo(t *testing.T, run stripRun, want []string, stripped string) {
	t.Helper()
	if run.exitErr != nil {
		t.Fatalf("strip failed: %v\n%s", run.exitErr, run.log)
	}
	if !slices.Equal(run.whiteouts, want) {
		t.Errorf("whiteout layer holds %v, want exactly %v\n%s", run.whiteouts, want, run.log)
	}
	for _, h := range run.appendedHdrs {
		if h.Typeflag != tar.TypeReg || h.Size != 0 || !strings.HasPrefix(filepath.Base(h.Name), ".wh.") {
			t.Errorf("the strip layer carries %q (type %c, %d bytes); it may hold only empty whiteout files — a "+
				"directory entry would re-own the buildpack's directory, content would add a file", h.Name, h.Typeflag, h.Size)
		}
	}
	if run.stripped != stripped {
		t.Errorf("stripped result = %q, want %q", run.stripped, stripped)
	}
	if run.digest == "" || run.digest == run.original {
		t.Fatalf("digest result = %q: the stripped image's digest must replace the lifecycle's (%s)\n%s", run.digest, run.original, run.log)
	}
	for tag, d := range run.tags {
		if d != run.digest {
			t.Errorf(":%s still names %s, not the stripped %s; a tag reader would get the pre-strip image", tag, d, run.digest)
		}
	}
}

// node-func: npm and corepack go — the five paths the real image has — and
// nothing else in the Node.js layer. Every npm path the expired class-2
// waivers excused is now hidden, and node, its exec.d helpers and the
// application's own modules are not.
func TestTheStripRemovesNpmAndCorepackFromANodeImage(t *testing.T) {
	run := runStrip(t, nodeFixture())
	assertStrippedTo(t, run, wantWhiteouts(nodeEngineDir,
		"bin/npm", "bin/npx", "bin/corepack", "lib/node_modules/npm", "lib/node_modules/corepack"), "npm,corepack")
	for _, gone := range []string{
		npmBundledInNodeEngine + "tar/package.json",
		npmBundledInNodeEngine + "undici/package.json",
		npmBundledInNodeEngine + "brace-expansion/package.json",
		npmBundledInNodeEngine + "tinyglobby/node_modules/picomatch/package.json",
		nodeEngineDir + "/lib/node_modules/corepack/package.json",
	} {
		if !whitedOut(run.whiteouts, gone) {
			t.Errorf("%s is still in the image: the findings it carried would be back at the gate", gone)
		}
	}
	for _, kept := range []string{
		nodeEngineDir + "/bin/node",
		nodeEngineDir + "/exec.d/0-optimize-memory",
		"layers/paketo-buildpacks_npm-install/launch-modules/node_modules/undici/package.json",
		"layers/paketo-buildpacks_npm-install/launch-modules/exec.d/0-setup-symlinks",
		"workspace/source/node_modules",
	} {
		if whitedOut(run.whiteouts, kept) {
			t.Errorf("%s is whited out; the image needs it to run (or it is the application's own)", kept)
		}
	}
	if !strings.Contains(run.calls, "append -b "+stripImage+"@"+run.original) {
		t.Errorf("the whiteout layer was not appended to the digest the lifecycle reported (%s):\n%s", run.original, run.calls)
	}
}

// The Python template image: pip, its entry points and its dist-info go;
// CPython, setuptools and ensurepip stay. pip's own SBOM — the source of the
// class-3 findings — goes with it.
func TestTheStripRemovesPipFromAPythonImage(t *testing.T) {
	f := pythonFixture()
	// A `*` matches within ONE path segment: a pip nested deeper (here under
	// setuptools' vendored tree) is not CPython's pip and stays.
	nested := "/" + cpythonDir + "/lib/python3.11/site-packages/setuptools/_vendor/x/site-packages/pip"
	f.extra = map[string]string{"paketo-buildpacks/cpython/cpython": nested}
	run := runStrip(t, f)
	sp := "lib/python3.11/site-packages/"
	assertStrippedTo(t, run, wantWhiteouts(cpythonDir,
		"bin/pip", "bin/pip3", "bin/pip3.11", sp+"pip", sp+"pip-26.2.2.dist-info"), "pip")
	if !whitedOut(run.whiteouts, cpythonDir+"/"+sp+"pip/_vendor/bom.cdx.json") {
		t.Error("pip's vendored SBOM is still in the image; Trivy reports urllib3/msgpack/setuptools from it")
	}
	for _, kept := range []string{"bin/python3.11", "bin/python", sp + "setuptools", "lib/python3.11/ensurepip",
		"lib/python3.11/os.py", sp + "_distutils_hack"} {
		if whitedOut(run.whiteouts, cpythonDir+"/"+kept) {
			t.Errorf("%s is whited out; it is the runtime, not pip", kept)
		}
	}
}

// A JVM image has no tool rule's layer: nothing is pushed, and the digest the
// lifecycle reported is the digest every later stage uses.
func TestTheStripLeavesAnImageWithoutBuildToolsUntouched(t *testing.T) {
	run := runStrip(t, stripFixture{name: "transaction-service"})
	if run.exitErr != nil {
		t.Fatalf("strip failed: %v\n%s", run.exitErr, run.log)
	}
	if run.whiteouts != nil || strings.Contains(run.calls, "append") || strings.Contains(run.calls, "tag ") {
		t.Errorf("an image with no build tool in a launch layer was rewritten:\n%s", run.calls)
	}
	if run.digest != run.original || run.stripped != "none" {
		t.Errorf("digest=%q stripped=%q, want the lifecycle's %s and none", run.digest, run.stripped, run.original)
	}
}

// A tool a launch process runs stays — whether the process names it, or the
// script it runs does — and so does one the repository asks to keep.
func TestTheStripKeepsAToolTheLaunchProcessRuns(t *testing.T) {
	proc := func(cmd []string, args []string) []map[string]any {
		return []map[string]any{{"type": "web", "command": cmd, "args": args, "direct": true}}
	}
	keepsNpm := map[string]stripFixture{}
	f := nodeFixture()
	f.processes = proc([]string{"npm"}, []string{"start"})
	keepsNpm["a Procfile running npm start"] = f
	f = nodeFixture()
	f.appFiles = map[string]string{"/workspace/source/start.sh": "( npx serve -s build $@ ) &\nwait\n"}
	keepsNpm["a start.sh running npx"] = f
	f = nodeFixture()
	f.keep = "npm"
	keepsNpm["ADHAR_KEEP_BUILD_TOOLS=npm"] = f
	for why, fx := range keepsNpm {
		run := runStrip(t, fx)
		assertStrippedTo(t, run, wantWhiteouts(nodeEngineDir, "bin/corepack", "lib/node_modules/corepack"), "corepack")
		if whitedOut(run.whiteouts, nodeEngineDir+"/lib/node_modules/npm/bin/npm-cli.js") {
			t.Errorf("%s: npm was stripped although the image needs it", why)
		}
	}

	f = nodeFixture()
	f.processes = proc([]string{"bash", "-c"}, []string{"pnpm start"})
	run := runStrip(t, f)
	assertStrippedTo(t, run, wantWhiteouts(nodeEngineDir, "bin/npm", "bin/npx", "lib/node_modules/npm"), "npm")

	f = pythonFixture()
	f.processes = proc([]string{"python -m pip install -r extra.txt && gunicorn app:app"}, nil)
	if run := runStrip(t, f); run.whiteouts != nil || run.stripped != "none" || run.exitErr != nil {
		t.Errorf("a process running `python -m pip` lost pip: stripped=%q whiteouts=%v err=%v", run.stripped, run.whiteouts, run.exitErr)
	}

	f = nodeFixture()
	f.keep = "all"
	if run := runStrip(t, f); run.whiteouts != nil || run.digest != run.original {
		t.Errorf("ADHAR_KEEP_BUILD_TOOLS=all still rewrote the image: %v", run.whiteouts)
	}

	// The tool's NAME inside another path is not the tool: npm-install's layer,
	// a node_modules/.bin binary.
	f = nodeFixture()
	f.processes = proc([]string{"/layers/paketo-buildpacks_npm-install/launch-modules/node_modules/.bin/next"}, []string{"start"})
	run = runStrip(t, f)
	assertStrippedTo(t, run, wantWhiteouts(nodeEngineDir,
		"bin/npm", "bin/npx", "bin/corepack", "lib/node_modules/npm", "lib/node_modules/corepack"), "npm,corepack")
}

// A layer the label does not mark launch = true never reaches the running
// image as a layer of its own, so no rule applies to it.
func TestTheStripOnlyTouchesLaunchLayers(t *testing.T) {
	f := nodeFixture()
	f.buildOnly = "paketo-buildpacks/node-engine/node"
	run := runStrip(t, f)
	if run.exitErr != nil || run.whiteouts != nil || run.digest != run.original {
		t.Errorf("a build-only node layer was stripped: whiteouts=%v digest=%s err=%v\n%s", run.whiteouts, run.digest, run.exitErr, run.log)
	}
}

// A pull request's build moves only its own tag, never :latest.
func TestTheStripMovesOnlyTheTagsTheBuildPushed(t *testing.T) {
	f := nodeFixture()
	f.tagLatest = "false"
	run := runStrip(t, f)
	if run.exitErr != nil {
		t.Fatalf("strip failed: %v\n%s", run.exitErr, run.log)
	}
	if run.tags["e86e63fd147a0ded8dcc4cb049cacca6286f3b30"] != run.digest || run.tags["latest"] != run.original {
		t.Errorf("tag-latest=false: tags %v; want only the commit tag on the stripped %s and :latest untouched", run.tags, run.digest)
	}
}

// The step proves its own work: an image that differs from the lifecycle's by
// more than the one layer, or a tag left on another digest, fails the build.
func TestTheStripFailsWhenItCannotProveTheResult(t *testing.T) {
	for why, fx := range map[string]stripFixture{
		"the config changed":   func() stripFixture { f := nodeFixture(); f.tamper = true; return f }(),
		"the tag did not move": func() stripFixture { f := nodeFixture(); f.noTag = true; return f }(),
	} {
		if run := runStrip(t, fx); run.exitErr == nil {
			t.Errorf("%s, and the strip step still succeeded:\n%s", why, run.log)
		}
	}
}

// The rules name launch layers of the two runtimes and relative paths inside
// them, never anything the application owns.
func TestTheStripRulesOnlyNameRuntimeBuildTools(t *testing.T) {
	var rules struct {
		Version int `json:"version"`
		Rules   []struct {
			Name  string   `json:"name"`
			Layer string   `json:"layer"`
			Paths []string `json:"paths"`
			Tools string   `json:"tools"`
		} `json:"rules"`
	}
	if err := json.Unmarshal([]byte(shippedStripRules(t)), &rules); err != nil {
		t.Fatalf("rules.json does not parse: %v", err)
	}
	allowed := map[string]string{
		"npm":      "paketo-buildpacks/node-engine/node",
		"corepack": "paketo-buildpacks/node-engine/node",
		"pip":      "paketo-buildpacks/cpython/cpython",
	}
	seen := map[string]bool{}
	segment := regexp.MustCompile(`^[A-Za-z0-9._*+-]+$`)
	for _, r := range rules.Rules {
		seen[r.Name] = true
		if allowed[r.Name] == "" || r.Layer != allowed[r.Name] {
			t.Errorf("rule %q strips from %q; only %v may be stripped, each from its runtime's own layer", r.Name, r.Layer, allowed)
		}
		if _, err := regexp.Compile(r.Tools); err != nil || r.Tools == "" {
			t.Errorf("rule %q: tools %q is not a regex that can recognise the tool in a launch process", r.Name, r.Tools)
		}
		for _, p := range r.Paths {
			for _, seg := range strings.Split(p, "/") {
				if seg == ".." || seg == "" || !segment.MatchString(seg) || seg == "*" {
					t.Errorf("rule %q path %q: relative, one segment per name, `*` only inside a segment", r.Name, p)
				}
			}
		}
	}
	for name := range allowed {
		if !seen[name] {
			t.Errorf("no %q rule: its findings would be back at the gate", name)
		}
	}
}

// buildpacks-build ends with the strip, declares the digest it pushed, and
// app-ci pins that digest in every stage that reads the image.
func TestEveryLaterStageJudgesTheStrippedDigest(t *testing.T) {
	task := supplyChainTask(t, "60-build-pipelines.yaml", "buildpacks-build")
	steps := task.Spec.Steps
	if n := len(steps); n < 3 || steps[n-1].Name != "strip" || steps[n-2].Name != "strip-tools" || steps[n-3].Name != "build" {
		t.Fatal("strip-tools and strip must be the last steps of buildpacks-build, right after the lifecycle: nothing " +
			"may leave the task with the pre-strip image")
	}
	if img := task.step(t, "strip-tools").Image; !regexp.MustCompile(`:[0-9][0-9.]*@sha256:[0-9a-f]{64}$`).MatchString(img) {
		t.Errorf("strip-tools image %q is not pinned to a version AND digest", img)
	}
	doc := findDoc(t, docsOf(t, supplyChain+"60-build-pipelines.yaml"), "Task", "buildpacks-build")
	var results []string
	for _, r := range sgDig(doc, "spec", "results").([]any) {
		results = append(results, sgDig(r, "name").(string))
	}
	if !sgHas(results, "digest") || !sgHas(results, "stripped") {
		t.Errorf("buildpacks-build results %v lack digest/stripped", results)
	}
	var build string
	for _, s := range sgDig(doc, "spec", "steps").([]any) {
		if sgDig(s, "name") == "build" {
			build, _ = sgDig(s, "args", 0).(string)
		}
	}
	if !strings.Contains(build, `"-report=/build-report/report.toml"`) {
		t.Error("the lifecycle no longer writes its report where the strip reads the digest it pushed")
	}

	pipeline := findDoc(t, docsOf(t, supplyChain+"70-app-ci.yaml"), "Pipeline", "app-ci")
	tasks := pipelineTasks(t, pipeline, "tasks")
	pinned := regexp.MustCompile(`^harbor-core\.adhar-system\.svc\.cluster\.local/\$\(params\.image-project\)/\$\(params\.repo-name\):ci-\$\(params\.revision\)@\$\(tasks\.build\.results\.digest\)$`)
	for name, param := range map[string]string{
		"scan": "image", "scan-attest": "image-ref", "sbom": "image", "attest": "image-ref", "verify": "image-ref",
	} {
		if got := taskParams(tasks[name])[param]; !pinned.MatchString(got) {
			t.Errorf("app-ci %s reads %s=%q; it must name <repo>:ci-<revision>@$(tasks.build.results.digest), or it can "+
				"judge an image other than the one the build left", name, param, got)
		}
	}
	sp := taskParams(tasks["sign"])
	if sp["image"] != "harbor-core.adhar-system.svc.cluster.local/$(params.image-project)/$(params.repo-name)" ||
		sp["tag"] != "ci-$(params.revision)@$(tasks.build.results.digest)" {
		t.Errorf("sign signs %s:%s; it must sign the build's digest", sp["image"], sp["tag"])
	}
	// No other reference to the image by a bare tag after the build.
	raw := readStackFile(t, supplyChain+"70-app-ci.yaml")
	if strings.Contains(raw, `/$(params.repo-name):$(params.revision)"`) ||
		strings.Contains(raw, `/$(params.repo-name):ci-$(params.revision)"`) {
		t.Error("app-ci still names the image by its tag alone somewhere")
	}
}
