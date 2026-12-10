/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package adharplatform

// Pinned Worker Versioning for the interpreter (docs/design/0029 D-20, T6-4):
// the TemporalNamespace composition names each interpreter build, keeps a
// previous build's Deployment for the runs pinned to it, and removes it only
// once Temporal reports that version drained. Every guard here was
// mutation-tested.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const (
	tvImageA = "ghcr.io/adhar-io/adhar:0.1.75"
	tvImageB = "ghcr.io/adhar-io/adhar:0.1.76"
	tvBuildA = "adhar-0.1.75"
	tvBuildB = "adhar-0.1.76"
)

func tvB8(build string) string {
	s := sha256.Sum256([]byte(build))
	return hex.EncodeToString(s[:])[:8]
}

// tvCluster is tnCluster with the platform image of the release under test.
func tvCluster(s tnSpec, image string) map[string][]map[string]any {
	c := tnCluster(s)
	c["platformImage"][0]["spec"] = map[string]any{"template": map[string]any{"spec": map[string]any{
		"containers": []any{map[string]any{"name": "manager", "image": image}}}}}
	return c
}

// tvObserved is what Crossplane observes after it applied docs: each composed
// resource by its composition-resource-name — a copy, so a test that edits an
// observed status does not edit the render it came from.
func tvObserved(docs []map[string]any) map[string]any {
	obs := map[string]any{}
	for _, d := range docs {
		if n, _ := dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name").(string); n != "" {
			b, _ := json.Marshal(d)
			var c map[string]any
			_ = json.Unmarshal(b, &c)
			obs[n] = map[string]any{"resource": c}
		}
	}
	return obs
}

func tvEnv(dep map[string]any) map[string]string {
	env := map[string]string{}
	for _, c := range asList(dig(dep, "spec", "template", "spec", "containers")) {
		cm, _ := c.(map[string]any)
		if cm["name"] != "interpreter" {
			continue
		}
		env["image"] = toString(cm["image"])
		for _, e := range asList(cm["env"]) {
			em, _ := e.(map[string]any)
			env[toString(em["name"])] = toString(em["value"])
		}
	}
	return env
}

func tvSelects(selector, labels any) bool {
	sel, _ := selector.(map[string]any)
	lab, _ := labels.(map[string]any)
	if len(sel) == 0 {
		return false
	}
	for k, v := range sel {
		if lab[k] != v {
			return false
		}
	}
	return true
}

func TestTheInterpreterRegistersItsBuildAndPinsRuns(t *testing.T) {
	s := tnDefault()
	h := tnHash(s.ns)
	docs := tnMustRender(t, s, tvCluster(s, tvImageA), nil)
	dep := composedManifest(docs, "Deployment", "interp-"+h)
	if dep == nil {
		t.Fatal("no interpreter Deployment")
	}
	env := tvEnv(dep)
	for k, want := range map[string]string{
		"ADHAR_TEMPORAL_DEPLOYMENT_NAME": "adhar-interpreter",
		"ADHAR_TEMPORAL_BUILD_ID":        tvBuildA,
		"ADHAR_INTERPRETER_ROLE":         "current",
		"ADHAR_PLATFORM_IMAGE":           tvImageA,
		"image":                          tvImageA,
	} {
		if env[k] != want {
			t.Errorf("interpreter %s = %q, want %q", k, env[k], want)
		}
	}
	// The selector of a Deployment is immutable: the current one keeps the
	// selector every interpreter composed before T6-4 has.
	want := map[string]any{"app.kubernetes.io/name": "adhar-interpreter", "adhar.io/temporal-namespace": s.ns}
	if got, _ := dig(dep, "spec", "selector", "matchLabels").(map[string]any); len(got) != len(want) || !tvSelects(want, got) {
		t.Errorf("the current interpreter's selector changed to %v; it is immutable on existing Deployments", got)
	}
	for _, d := range docs {
		if n, _ := dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name").(string); strings.HasPrefix(n, "interp-prev-") || strings.HasPrefix(n, "interp-drained-") {
			t.Errorf("a first deployment composed %s; there is no previous build", n)
		}
	}
	// A digest-pinned image is a build id too (no ':' or '@' reaches the server).
	c := tvCluster(s, "ghcr.io/adhar-io/adhar@sha256:0123456789abcdef")
	if b := tvEnv(composedManifest(tnMustRender(t, s, c, nil), "Deployment", "interp-"+h))["ADHAR_TEMPORAL_BUILD_ID"]; b != "adhar-sha256-0123456789abcdef" {
		t.Errorf("build id of a digest image = %q", b)
	}
}

func TestAPreviousInterpreterBuildDrainsBeforeItGoes(t *testing.T) {
	s := tnDefault()
	h := tnHash(s.ns)
	prevName := "interp-" + h + "-" + tvB8(tvBuildA)
	jobName := "tns-" + h + "-drained-" + tvB8(tvBuildA)

	onA := tnMustRender(t, s, tvCluster(s, tvImageA), nil)
	onB := tnMustRender(t, s, tvCluster(s, tvImageB), tvObserved(onA))

	cur := composedManifest(onB, "Deployment", "interp-"+h)
	if e := tvEnv(cur); e["ADHAR_TEMPORAL_BUILD_ID"] != tvBuildB || e["ADHAR_INTERPRETER_ROLE"] != "current" || e["image"] != tvImageB {
		t.Errorf("after the upgrade the current interpreter runs %v", e)
	}
	prev := composedManifest(onB, "Deployment", prevName)
	if prev == nil {
		t.Fatalf("the upgrade dropped build %s while runs may be pinned to it (no Deployment %s)", tvBuildA, prevName)
	}
	pe := tvEnv(prev)
	for k, want := range map[string]string{
		"ADHAR_TEMPORAL_BUILD_ID": tvBuildA, "ADHAR_INTERPRETER_ROLE": "draining",
		"image": tvImageA, "ADHAR_PLATFORM_IMAGE": tvImageA,
		"ADHAR_TEMPORAL_OIDC_CLIENT_ID": "temporal-w-" + s.ns + "-interpreter",
	} {
		if pe[k] != want {
			t.Errorf("draining build %s = %q, want %q", k, pe[k], want)
		}
	}
	if dig(prev, "spec", "replicas") != float64(1) {
		t.Errorf("a draining build runs %v replicas, want 1", dig(prev, "spec", "replicas"))
	}
	// No two Deployments may select each other's pods.
	curPods := dig(cur, "spec", "template", "metadata", "labels")
	prevPods := dig(prev, "spec", "template", "metadata", "labels")
	if tvSelects(dig(cur, "spec", "selector", "matchLabels"), prevPods) || tvSelects(dig(prev, "spec", "selector", "matchLabels"), curPods) {
		t.Error("the current and the draining Deployments' selectors overlap")
	}
	// Both builds talk to the frontend and are scraped.
	for _, kind := range []string{"CiliumNetworkPolicy", "PodMonitor"} {
		pol := composedManifest(onB, kind, "interp-"+h)
		sel := dig(pol, "spec", "endpointSelector", "matchLabels")
		if kind == "PodMonitor" {
			sel = dig(pol, "spec", "selector", "matchLabels")
		}
		if !tvSelects(sel, curPods) || !tvSelects(sel, prevPods) {
			t.Errorf("%s does not select both the current and the draining interpreter pods (selector %v)", kind, sel)
		}
	}
	job := composedManifest(onB, "Job", jobName)
	if job == nil {
		t.Fatalf("no drain check %s for build %s", jobName, tvBuildA)
	}
	je := map[string]string{}
	for _, e := range asList(tvFirstContainer(job)["env"]) {
		em, _ := e.(map[string]any)
		je[toString(em["name"])] = toString(em["value"])
	}
	for k, want := range map[string]string{"BUILD_ID": tvBuildA, "DEPLOYMENT_NAME": "adhar-interpreter",
		"CLIENT_ID": "temporal-w-" + s.ns + "-interpreter", "TEMPORAL_NAMESPACE": s.ns + ".adhar"} {
		if je[k] != want {
			t.Errorf("drain check %s = %q, want %q", k, je[k], want)
		}
	}
	// It reads with the interpreter's own client, never the provisioner's admin.
	vols := toString(tvYAML(t, dig(job, "spec", "template", "spec", "volumes")))
	if !strings.Contains(vols, "temporal-w-"+h+"-interp") || strings.Contains(vols, "temporal-provisioner") {
		t.Errorf("drain check mounts %s; want the interpreter's own client secret only", vols)
	}

	// Still draining: both stay, however often Crossplane reconciles.
	again := tnMustRender(t, s, tvCluster(s, tvImageB), tvObserved(onB))
	if composedManifest(again, "Deployment", prevName) == nil || composedManifest(again, "Job", jobName) == nil {
		t.Fatal("a draining build was dropped on the next reconcile before its drain check succeeded")
	}

	// Drained: the Job succeeded, so the build and its check go.
	obs := tvObserved(again)
	drained := obs["interp-drained-"+tvB8(tvBuildA)].(map[string]any)["resource"].(map[string]any)
	drained["status"] = map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": map[string]any{"succeeded": 1}}}}
	done := tnMustRender(t, s, tvCluster(s, tvImageB), obs)
	if composedManifest(done, "Deployment", prevName) != nil || composedManifest(done, "Job", jobName) != nil {
		t.Error("build " + tvBuildA + " is still composed after Temporal reported it drained")
	}

	// Rolled back to A while A drains: A is current again (one Deployment for
	// it, not two) and B drains instead.
	back := tnMustRender(t, s, tvCluster(s, tvImageA), tvObserved(again))
	if composedManifest(back, "Deployment", prevName) != nil {
		t.Error("the rolled-back build runs as both current and draining")
	}
	if e := tvEnv(composedManifest(back, "Deployment", "interp-"+h)); e["ADHAR_TEMPORAL_BUILD_ID"] != tvBuildA {
		t.Errorf("after a rollback the current interpreter runs %s", e["ADHAR_TEMPORAL_BUILD_ID"])
	}
	if composedManifest(back, "Deployment", "interp-"+h+"-"+tvB8(tvBuildB)) == nil {
		t.Error("after a rollback build " + tvBuildB + " (which new runs were pinned to) is not kept draining")
	}

	// An interpreter composed before versioning has no build id: its runs are
	// unversioned and follow the Current Version, so nothing is kept for them.
	pre := tvObserved(onA)
	for _, c := range asList(dig(pre["interp-deployment"].(map[string]any), "resource", "spec", "forProvider", "manifest", "spec", "template", "spec", "containers")) {
		cm := c.(map[string]any)
		var keep []any
		for _, e := range asList(cm["env"]) {
			if !strings.HasPrefix(toString(e.(map[string]any)["name"]), "ADHAR_TEMPORAL_BUILD_ID") {
				keep = append(keep, e)
			}
		}
		cm["env"] = keep
	}
	if composedManifest(tnMustRender(t, s, tvCluster(s, tvImageB), pre), "Deployment", prevName) != nil {
		t.Error("an unversioned (pre-T6-4) interpreter was kept as a draining build")
	}
}

func tvFirstContainer(m map[string]any) map[string]any {
	cs := asList(dig(m, "spec", "template", "spec", "containers"))
	if len(cs) == 0 {
		return map[string]any{}
	}
	c, _ := cs[0].(map[string]any)
	return c
}

func tvYAML(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The drain check, run against a fake CLI and Keycloak: it succeeds ONLY when
// the server says nothing can be pinned to the build, and waits on everything
// else — an error is never read as drained.
func TestTheDrainCheckSucceedsOnlyWhenNothingIsPinned(t *testing.T) {
	for _, bin := range []string{"sh", "tr", "sed"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	s := tnDefault()
	h := tnHash(s.ns)
	onA := tnMustRender(t, s, tvCluster(s, tvImageA), nil)
	onB := tnMustRender(t, s, tvCluster(s, tvImageB), tvObserved(onA))
	job := composedManifest(onB, "Job", "tns-"+h+"-drained-"+tvB8(tvBuildA))
	if job == nil {
		t.Fatal("no drain check")
	}
	script := toString(asList(tvFirstContainer(job)["args"])[0])
	env := []string{}
	for _, e := range asList(tvFirstContainer(job)["env"]) {
		em := e.(map[string]any)
		env = append(env, toString(em["name"])+"="+toString(em["value"]))
	}

	describe := func(status, drainage string) string {
		return `{"deploymentName":"adhar-interpreter","BuildID":"` + tvBuildA + `","status":"` + status + `",` +
			`"createTime":"2026-12-10T00:00:00Z","rampPercentage":0` +
			map[bool]string{true: `,"drainageInfo":{"drainageStatus":"` + drainage + `"}`, false: ""}[drainage != ""] + `,"taskQueuesInfos":[]}`
	}
	cases := []struct {
		name        string
		out         string
		rc          int
		goodSecret  string
		wantDone    bool
		wantMessage string
	}{
		{"drained", describe("drained", "drained"), 0, "s1", true, "is drained"},
		{"drainage drained, status lagging", describe("draining", "drained"), 0, "s1", true, "is drained"},
		{"never current", describe("inactive", ""), 0, "s1", true, "never current"},
		{"unknown version", "error describing worker deployment version: Worker Deployment Version not found", 1, "s1", true, "unknown to the server"},
		{"still draining", describe("draining", "draining"), 0, "s1", false, "not drained yet"},
		{"still current", describe("current", ""), 0, "s1", false, "not drained yet"},
		{"server error", "error describing worker deployment version: context deadline exceeded", 1, "s1", false, "could not describe"},
		{"namespace not found", "error describing worker deployment version: Namespace shop-dev.adhar is not found", 1, "s1", false, "could not describe"},
		{"keycloak refuses every secret", describe("drained", "drained"), 0, "nope", false, "no interpreter token"},
		{"rotation: only the next secret works", describe("drained", "drained"), 0, "s2", true, "is drained"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			creds := filepath.Join(dir, "creds")
			for _, d := range []string{bin, creds} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			_ = os.WriteFile(filepath.Join(creds, "clientSecret"), []byte("s1"), 0o600)
			_ = os.WriteFile(filepath.Join(creds, "clientSecretNext"), []byte("s2"), 0o600)
			_ = os.WriteFile(filepath.Join(dir, "out"), []byte(c.out), 0o600)
			fakes := map[string]string{
				// wget -q -O FILE --post-file=REQ URL: a token only for GOOD_SECRET.
				"wget": `#!/bin/sh
o=""; p=""
for a in "$@"; do case "$prev" in -O) o="$a" ;; esac; case "$a" in --post-file=*) p="${a#--post-file=}" ;; esac; prev="$a"; done
grep -q "client_secret=${GOOD_SECRET}\$" "$p" || exit 8
grep -q "client_id=${CLIENT_ID}&" "$p" || exit 8
printf '{"access_token":"tok-%s","expires_in":300}' "$GOOD_SECRET" > "$o"
`,
				"temporal": `#!/bin/sh
[ "$TEMPORAL_API_KEY" = "tok-${GOOD_SECRET}" ] || { echo "unauthorized"; exit 1; }
[ "$1 $2 $3" = "worker deployment describe-version" ] || { echo "unexpected: $*"; exit 1; }
echo "$*" > "$FAKE_DIR/args"
cat "$FAKE_DIR/out"; exit "$FAKE_RC"
`,
				// The first wait ends the run: a check that would loop again is
				// stopped here and leaves a marker.
				"sleep": "#!/bin/sh\ntouch \"$FAKE_DIR/slept\"\nkill -TERM $PPID\nexit 0\n",
			}
			for n, body := range fakes {
				if err := os.WriteFile(filepath.Join(bin, n), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(append(os.Environ(), env...), "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+dir, "CRED_DIR="+creds,
				"FAKE_DIR="+dir, "GOOD_SECRET="+c.goodSecret, "FAKE_RC="+map[bool]string{true: "1", false: "0"}[c.rc != 0])
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			err := cmd.Run()
			_, statErr := os.Stat(filepath.Join(dir, "slept"))
			waited := statErr == nil
			if done := err == nil && !waited; done != c.wantDone || waited == c.wantDone {
				t.Fatalf("err %v, waited %v (want done=%v)\n%s", err, waited, c.wantDone, out.String())
			}
			if !strings.Contains(out.String(), c.wantMessage) {
				t.Errorf("output %q does not say %q", out.String(), c.wantMessage)
			}
			if c.goodSecret != "nope" {
				args, _ := os.ReadFile(filepath.Join(dir, "args"))
				if !strings.Contains(string(args), "--deployment-name adhar-interpreter --build-id "+tvBuildA) {
					t.Errorf("the check described %q, not build %s", args, tvBuildA)
				}
			}
			for _, leak := range []string{"token-request", "token"} {
				if _, err := os.Stat(filepath.Join(dir, leak)); err == nil {
					t.Errorf("the check left %s on disk", leak)
				}
			}
		})
	}
}

// The upgrade, rendered by the real function-go-templating through `crossplane
// render`: the release under test (0.1.76) observes an interpreter of 0.1.75 and
// keeps it draining beside the new one, with its drain check.
func TestTheInterpreterUpgradeRendersWithCrossplane(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping `crossplane render`")
	}
	bin, err := exec.LookPath("crossplane")
	if err != nil {
		t.Skip("the crossplane CLI is not installed")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("Docker is not available")
	}
	fx := filepath.Join("testdata", "temporalnamespace-upgrade")
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, "render", filepath.Join(fx, "xr.yaml"),
		filepath.Join(controlPlaneDir(t), "compositions/temporalnamespace/local.yaml"),
		filepath.Join(bjFixtureDir, "functions.yaml"),
		"--required-resources="+filepath.Join(fx, "required-resources.yaml"),
		"--observed-resources="+filepath.Join(fx, "observed.yaml"))
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := runRender(cmd); err != nil {
		t.Fatalf("crossplane render: %v\n%s", err, stderr.String())
	}
	h := tnHash("shop-dev")
	b8 := tvB8(tvBuildA)
	builds := map[string]string{}
	names := map[string]bool{}
	for _, d := range strings.Split(stdout.String(), "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(d), &m) != nil {
			continue
		}
		if n, _ := dig(m, "metadata", "annotations", "crossplane.io/composition-resource-name").(string); n != "" {
			names[n] = true
		}
		if mf, _ := dig(m, "spec", "forProvider", "manifest").(map[string]any); mf != nil && mf["kind"] == "Deployment" {
			e := tvEnv(mf)
			builds[toString(dig(mf, "metadata", "name"))] = e["ADHAR_TEMPORAL_BUILD_ID"] + "/" + e["ADHAR_INTERPRETER_ROLE"]
		}
	}
	for _, want := range []string{"interp-deployment", "interp-prev-" + b8, "interp-drained-" + b8} {
		if !names[want] {
			t.Errorf("crossplane render composed no %s (composed %v)", want, names)
		}
	}
	if builds["interp-"+h] != tvBuildB+"/current" || builds["interp-"+h+"-"+b8] != tvBuildA+"/draining" {
		t.Errorf("rendered interpreter Deployments: %v", builds)
	}
}
