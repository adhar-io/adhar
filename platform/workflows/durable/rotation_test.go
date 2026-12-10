/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// T6-13: the interpreter client-secret rotation
// (security/adhar-credential-rotation/manifests/temporal-client-rotation.yaml)
// writes next/previous first and clientSecret second — the order client.go's
// candidates rely on — and only to the Secrets it is granted, which the
// TemporalNamespace composition grants one by one.

const rotationManifest = "../../stack/packages/security/adhar-credential-rotation/manifests/temporal-client-rotation.yaml"

func rotationScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(rotationManifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Split(string(b), "\n---") {
		var m struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		}
		if yaml.Unmarshal([]byte(d), &m) == nil && m.Kind == "ConfigMap" && m.Metadata.Name == "temporal-client-rotation" {
			return m.Data["rotate.sh"]
		}
	}
	t.Fatal("no temporal-client-rotation ConfigMap")
	return ""
}

func interpSecretName(ns string) string {
	h := sha256.Sum256([]byte(ns))
	return "temporal-w-" + hex.EncodeToString(h[:])[:10] + "-interp"
}

// kubectlStub serves temporalnamespaces from tns.json and Secrets from
// secrets.json ({name: {data: {...}}}), refusing Secrets listed in forbidden,
// and records every patch in patches.log.
const kubectlStub = `#!/bin/bash
D="$(dirname "$0")/.."
args="$*"
case "$args" in
  *"get temporalnamespaces"*)
    [ -n "${STUB_LIST_ERR:-}" ] && { echo "$STUB_LIST_ERR" >&2; exit 1; }
    cat "$D/tns.json" ;;
  *"get secret "*)
    name=$(echo "$args" | sed -E 's/.*get secret ([^ ]+).*/\1/')
    key=$(echo "$args" | sed -E 's/.*\{\.data\.([A-Za-z]+)\}.*/\1/')
    grep -qx "$name" "$D/forbidden" 2>/dev/null && { echo "Error from server (Forbidden): secrets \"$name\" is forbidden" >&2; exit 1; }
    jq -e --arg n "$name" 'has($n)' "$D/secrets.json" >/dev/null || { echo "Error from server (NotFound): secrets \"$name\" not found" >&2; exit 1; }
    if [ "$key" = clientSecretNext ] && [ -n "${STUB_RACE:-}" ]; then printf 'raced'; exit 0; fi
    jq -j --arg n "$name" --arg k "$key" '.[$n].data[$k] // ""' "$D/secrets.json" ;;
  *"patch secret "*)
    name=$(echo "$args" | sed -E 's/.*patch secret ([^ ]+).*/\1/')
    [ -n "${STUB_PATCH_ERR:-}" ] && { echo "patch refused" >&2; exit 1; }
    p=$(echo "$args" | sed -E 's/.* -p (.*)$/\1/')
    echo "$name $p" >>"$D/patches.log"
    jq --arg n "$name" --argjson p "$p" '.[$n].data += $p.data' "$D/secrets.json" >"$D/s.tmp" && mv "$D/s.tmp" "$D/secrets.json" ;;
  *) echo "unexpected kubectl $args" >&2; exit 9 ;;
esac
`

type rotationRun struct {
	code    int
	out     string
	secrets map[string]struct{ Data map[string]string }
	patches []string
}

func runRotation(t *testing.T, tns string, secrets map[string]map[string]string, forbidden []string, env ...string) rotationRun {
	t.Helper()
	for _, bin := range []string{"jq", "bash", "sha256sum"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	dir := t.TempDir()
	write := func(p string, b []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, p), b, mode); err != nil {
			t.Fatal(err)
		}
	}
	write("rotate.sh", []byte(rotationScript(t)), 0o755)
	write("tns.json", []byte(tns), 0o644)
	store := map[string]map[string]map[string]string{}
	for n, d := range secrets {
		enc := map[string]string{}
		for k, v := range d {
			enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
		}
		store[n] = map[string]map[string]string{"data": enc}
	}
	sb, _ := json.Marshal(store)
	write("secrets.json", sb, 0o644)
	write("forbidden", []byte(strings.Join(forbidden, "\n")+"\n"), 0o644)
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("bin/kubectl", []byte(kubectlStub), 0o755)
	cmd := exec.Command("bash", filepath.Join(dir, "rotate.sh"))
	cmd.Env = append(append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"), "TMPDIR="+dir, "PROPAGATION_SECONDS=0"), env...)
	out, err := cmd.CombinedOutput()
	r := rotationRun{out: string(out)}
	if ee, ok := err.(*exec.ExitError); ok {
		r.code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &r.secrets); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	if lb, err := os.ReadFile(filepath.Join(dir, "patches.log")); err == nil {
		r.patches = strings.Split(strings.TrimSpace(string(lb)), "\n")
	}
	return r
}

func dec(t *testing.T, s string) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return string(b)
}

const rotationTNS = `{"items":[
 {"spec":{"parameters":{"namespace":"shop-dev"}}},
 {"spec":{"parameters":{"namespace":"shop-prod"}}},
 {"spec":{"parameters":{"namespace":"billing-dev"}}},
 {"spec":{"parameters":{"namespace":"fresh-dev"}}}
]}`

func TestRotationWritesNextAndPreviousBeforeTheSecret(t *testing.T) {
	dev, prod, billing, fresh := interpSecretName("shop-dev"), interpSecretName("shop-prod"), interpSecretName("billing-dev"), interpSecretName("fresh-dev")
	r := runRotation(t, rotationTNS, map[string]map[string]string{
		dev:     {"clientId": "temporal-w-shop-dev-interpreter", "clientSecret": "old-dev-secret"},
		prod:    {"clientId": "temporal-w-shop-prod-interpreter", "clientSecret": "old-prod-secret"},
		billing: {"clientSecret": "billing-secret"},
		fresh:   {"clientId": "temporal-w-fresh-dev-interpreter"},
	}, []string{billing})
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	alnum40 := regexp.MustCompile(`^[A-Za-z0-9]{40}$`)
	seen := map[string]bool{}
	for ns, w := range map[string]struct{ name, old string }{"shop-dev": {dev, "old-dev-secret"}, "shop-prod": {prod, "old-prod-secret"}} {
		d := r.secrets[w.name].Data
		cur, next, prev := dec(t, d["clientSecret"]), dec(t, d["clientSecretNext"]), dec(t, d["clientSecretPrevious"])
		if !alnum40.MatchString(cur) || next != cur || prev != w.old {
			t.Errorf("%s: clientSecret %q next %q previous %q (want a new 40-character secret, next = it, previous = %q)", ns, cur, next, prev, w.old)
		}
		if seen[cur] {
			t.Errorf("two namespaces were given the same secret")
		}
		seen[cur] = true
		if strings.Contains(r.out, cur) || strings.Contains(r.out, prev) {
			t.Errorf("the log prints a secret value:\n%s", r.out)
		}
		if dec(t, d["clientId"]) == "" {
			t.Errorf("%s: clientId lost", ns)
		}
	}
	// Order: every Secret's step 1 (next+previous, no clientSecret) is written
	// before any step 2 (clientSecret only).
	firstStep2 := -1
	for i, p := range r.patches {
		hasCur, hasNext := strings.Contains(p, `"clientSecret"`), strings.Contains(p, "clientSecretNext")
		switch {
		case hasNext && !hasCur:
			if firstStep2 >= 0 {
				t.Errorf("step 1 after a step 2: %v", r.patches)
			}
		case hasCur && !hasNext:
			if firstStep2 < 0 {
				firstStep2 = i
			}
		default:
			t.Errorf("a patch must be exactly step 1 or step 2: %s", p)
		}
	}
	if firstStep2 != 2 || len(r.patches) != 4 {
		t.Errorf("want two step-1 patches then two step-2 patches, got %v", r.patches)
	}
	if _, touched := r.secrets[billing].Data["clientSecretNext"]; touched || dec(t, r.secrets[billing].Data["clientSecret"]) != "billing-secret" {
		t.Error("a Secret the rotation is not granted was changed")
	}
	if _, touched := r.secrets[fresh].Data["clientSecretNext"]; touched {
		t.Error("a Secret with no clientSecret yet was rotated")
	}
}

func TestRotationFailsLoudlyAndSkipsStepTwoWhenUnsure(t *testing.T) {
	dev := interpSecretName("shop-dev")
	one := `{"items":[{"spec":{"parameters":{"namespace":"shop-dev"}}}]}`
	base := map[string]map[string]string{dev: {"clientSecret": "old"}}

	if r := runRotation(t, one, base, nil, "STUB_LIST_ERR=error: the server doesn't have a resource type \"temporalnamespaces\""); r.code != 0 || !strings.Contains(r.out, "nothing to rotate") {
		t.Fatalf("Temporal not installed must be a no-op: exit %d\n%s", r.code, r.out)
	}
	if r := runRotation(t, one, base, nil, "STUB_LIST_ERR=Unable to connect to the server"); r.code != 1 {
		t.Fatalf("an unreadable list must fail the Job: exit %d\n%s", r.code, r.out)
	}
	if r := runRotation(t, one, base, nil, "STUB_PATCH_ERR=1"); r.code != 1 || len(r.patches) != 0 {
		t.Fatalf("a refused step 1 must fail and write nothing more: exit %d patches %v", r.code, r.patches)
	}
	r := runRotation(t, one, base, nil, "STUB_RACE=1")
	if r.code != 1 || dec(t, r.secrets[dev].Data["clientSecret"]) != "old" {
		t.Fatalf("a clientSecretNext changed under the run must skip step 2: exit %d secret %q\n%s", r.code, dec(t, r.secrets[dev].Data["clientSecret"]), r.out)
	}
}

// The composition grants the rotation exactly the interpreter's Secret, to the
// ServiceAccount the CronJob runs as, with the two verbs the script uses.
func TestTheRotationIsGrantedOnlyTheInterpreterSecret(t *testing.T) {
	comp, err := os.ReadFile("../../controlplane/configuration/compositions/temporalnamespace/local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c := string(comp)
	i := strings.Index(c, "composition-resource-name: interp-secret-rotation-role")
	j := strings.Index(c, "composition-resource-name: interp-secret-rotation-binding")
	k := strings.Index(c, "composition-resource-name: interp-deployment")
	if i < 0 || j < i || k < j {
		t.Fatal("the composition does not grant the rotation (role, binding before the deployment)")
	}
	role, binding := c[i:j], c[j:k]
	if !strings.Contains(role, "resourceNames: [{{ $clientSecret | quote }}]") || !strings.Contains(role, "verbs: [get, patch]") || strings.Count(role, "resources:") != 1 {
		t.Errorf("the rotation role must be get/patch on the interpreter Secret only:\n%s", role)
	}
	if !strings.Contains(binding, "name: temporal-client-rotation, namespace: adhar-system") {
		t.Errorf("the binding must name the rotation's ServiceAccount:\n%s", binding)
	}
	if !strings.Contains(c, "secret: { secretName: {{ $clientSecret | quote }} }") {
		t.Error("the interpreter must mount the whole Secret, or clientSecretNext/Previous never reach it")
	}
	m, err := os.ReadFile(rotationManifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(m), "serviceAccountName: temporal-client-rotation") {
		t.Error("the CronJob does not run as temporal-client-rotation")
	}
	for _, k := range rotationKeys {
		if !strings.Contains(rotationScript(t), k) {
			t.Errorf("the script does not write %s, which the interpreter reads", k)
		}
	}
}
