/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// R-6, T6-11: the token-size check (temporal manifests/platform/token-size.yaml)
// rebuilds every person's `permissions` claim from the TemporalNamespace XRs and
// keycloak-directory with the mapping the keycloak package's temporal-tenancy
// reconciler applies, and fails its Job when a token is estimated over the limit.

const tokenSizeManifest = "../../stack/packages/application/temporal/manifests/platform/token-size.yaml"

func tokenSizeScripts(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(tokenSizeManifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Split(string(b), "\n---") {
		var m struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		}
		if yaml.Unmarshal([]byte(d), &m) == nil && m.Kind == "ConfigMap" && m.Metadata.Name == "temporal-token-size" {
			return m.Data
		}
	}
	t.Fatal("no temporal-token-size ConfigMap")
	return nil
}

const tokenSizeTNS = `{"items":[
 {"spec":{"parameters":{"namespace":"shop","organisation":"acme","team":"shop"}}},
 {"spec":{"parameters":{"namespace":"shop-dev","organisation":"acme","team":"shop"}}},
 {"spec":{"parameters":{"namespace":"shop-prod","organisation":"acme","team":"shop"}}},
 {"spec":{"parameters":{"namespace":"billing-dev","organisation":"acme","team":"billing"}}},
 {"spec":{"parameters":{"namespace":"x-dev","organisation":"foo","team":"y"}}}
]}`

const tokenSizeUsers = `[
 {"id":"1","username":"alice","groups":["ws-team-acme.shop","platform-developer"]},
 {"id":"2","username":"bob","groups":["org-acme-admin","org-acme"]},
 {"id":"3","username":"carol","groups":["platform-viewer"]},
 {"id":"4","username":"dave","groups":["ws-team-foo.y","org-acme","ws-team-acme"]},
 {"id":"5","username":"erin","groups":[]}
]`

func TestTokenClaimsMirrorTheTenancyMapping(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claims.jq"), []byte(tokenSizeScripts(t)["claims.jq"]), 0o644); err != nil {
		t.Fatal(err)
	}
	// Expose the computed sets: the program's own output carries counts only.
	probe := strings.Replace(tokenSizeScripts(t)["claims.jq"],
		`{username: (.username // .id // "?"), entries: ($p | length),`,
		`{username: (.username // .id // "?"), perms: $p, entries: ($p | length),`, 1)
	if probe == tokenSizeScripts(t)["claims.jq"] {
		t.Fatal("claims.jq no longer builds its row the way this test expects; update the probe")
	}
	if err := os.WriteFile(filepath.Join(dir, "probe.jq"), []byte(probe), 0o644); err != nil {
		t.Fatal(err)
	}
	in := `{"tns":` + mustItems(t, tokenSizeTNS) + `,"users":` + tokenSizeUsers + `}`
	if err := os.WriteFile(filepath.Join(dir, "in.json"), []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("jq", "-c", "-f", filepath.Join(dir, "probe.jq"), "--argjson", "other", "1200", "--argjson", "sig", "420", filepath.Join(dir, "in.json")).CombinedOutput()
	if err != nil {
		t.Fatalf("claims.jq: %v\n%s", err, out)
	}
	var rows []struct {
		Username   string   `json:"username"`
		Perms      []string `json:"perms"`
		Entries    int      `json:"entries"`
		ClaimBytes int      `json:"claimBytes"`
		TokenBytes int      `json:"tokenBytes"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got := map[string][]string{}
	for _, r := range rows {
		got[r.Username] = r.Perms
		claim, _ := json.Marshal(map[string][]string{"permissions": r.Perms})
		if r.ClaimBytes != len(claim) || r.Entries != len(r.Perms) {
			t.Errorf("%s: claimBytes %d entries %d, want %d %d", r.Username, r.ClaimBytes, r.Entries, len(claim), len(r.Perms))
		}
	}
	reads := func(ns ...string) []string {
		var o []string
		for _, n := range ns {
			o = append(o, n+":read", n+".adhar:read")
		}
		return o
	}
	want := map[string][]string{
		// A team member reads every namespace of THAT team, nothing of another team.
		"alice": append([]string{"team.acme.shop"}, reads("shop", "shop-dev", "shop-prod")...),
		// An org admin reads every namespace of the organisation; a plain org member nothing.
		"bob":   append([]string{"orgadmin.acme"}, reads("shop", "shop-dev", "shop-prod", "billing-dev")...),
		"carol": {"temporal-system:read"},
		// A malformed team group (no organisation) maps to nothing.
		"dave": append([]string{"team.foo.y"}, reads("x-dev")...),
		"erin": {},
	}
	for u, w := range want {
		sort.Strings(w)
		g := append([]string{}, got[u]...)
		sort.Strings(g)
		if len(w) == 0 && len(g) == 0 {
			continue
		}
		if !reflect.DeepEqual(g, w) {
			t.Errorf("%s: permissions %v, want %v", u, g, w)
		}
	}
	if rows[0].Username != "bob" {
		t.Errorf("rows must come largest first, got %s first", rows[0].Username)
	}
	// base64url of (claim + groups + other) plus the signature.
	for _, r := range rows {
		if r.Username == "carol" {
			groups, _ := json.Marshal(map[string][]string{"groups": {"platform-viewer"}})
			n := r.ClaimBytes + len(groups) + 1200
			if want := (n+2)/3*4 + 420; r.TokenBytes != want {
				t.Errorf("carol's token estimate %d, want %d", r.TokenBytes, want)
			}
		}
	}
}

func mustItems(t *testing.T, list string) string {
	t.Helper()
	var m struct {
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(list), &m); err != nil {
		t.Fatal(err)
	}
	return string(m.Items)
}

// The Job's verdict is its exit code: 0 under the limit, 1 over it (naming the
// people), 2 when it could not read its inputs — never 0 for "could not ask".
func TestTokenSizeCheckFailsOverTheLimitAndWhenItCannotAsk(t *testing.T) {
	for _, bin := range []string{"jq", "bash"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	run := func(t *testing.T, max string, directory bool) (int, string) {
		t.Helper()
		dir := t.TempDir()
		for k, v := range tokenSizeScripts(t) {
			if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "tns.json"), []byte(tokenSizeTNS), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "users.json"), []byte(tokenSizeUsers), 0o644); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(dir, "bin")
		if err := os.Mkdir(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		dirOK := "true"
		if !directory {
			dirOK = "false"
		}
		stub := `#!/bin/bash
case "$*" in
  *temporalnamespaces*) cat "` + dir + `/tns.json" ;;
  *keycloak-directory*) ` + dirOK + ` || { echo 'configmaps "keycloak-directory" not found' >&2; exit 1; }; cat "` + dir + `/users.json" ;;
  *) echo "unexpected kubectl $*" >&2; exit 9 ;;
esac
`
		if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", filepath.Join(dir, "check.sh"))
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+dir, "MAX_TOKEN_BYTES="+max)
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, string(out)
	}
	if code, out := run(t, "8192", true); code != 0 || !strings.Contains(out, "largest: bob 9 entries") {
		t.Fatalf("under the limit: exit %d\n%s", code, out)
	}
	// alice's and bob's tokens are the two largest; a limit between theirs and
	// carol's names exactly those two.
	code, out := run(t, "2200", true)
	if code != 1 || !strings.Contains(out, "OVER: bob: 9 permissions entries") || !strings.Contains(out, "OVER: alice: 7 permissions entries") || strings.Contains(out, "OVER: carol") {
		t.Fatalf("over the limit: exit %d\n%s", code, out)
	}
	if code, out := run(t, "8192", false); code != 2 || !strings.Contains(out, "keycloak-directory") {
		t.Fatalf("no directory: exit %d (want 2)\n%s", code, out)
	}
}

// TemporalTokenSizeCheckFailing reads the CronJob the manifest declares, and
// both arms (stale success, never succeeded) name it.
func TestTheTokenSizeAlertWatchesItsCronJob(t *testing.T) {
	b, err := os.ReadFile("../../stack/packages/application/temporal/manifests/platform/rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var rule struct {
		Spec struct {
			Groups []struct {
				Rules []struct {
					Alert string `json:"alert"`
					Expr  string `json:"expr"`
				} `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &rule); err != nil {
		t.Fatal(err)
	}
	var expr string
	for _, g := range rule.Spec.Groups {
		for _, r := range g.Rules {
			if r.Alert == "TemporalTokenSizeCheckFailing" {
				expr = r.Expr
			}
		}
	}
	if expr == "" {
		t.Fatal("no TemporalTokenSizeCheckFailing alert")
	}
	if strings.Count(expr, `cronjob="temporal-token-size"`) != 3 || !strings.Contains(expr, "kube_cronjob_status_last_successful_time") || !strings.Contains(expr, "kube_cronjob_created") {
		t.Fatalf("the alert must watch the temporal-token-size CronJob's last success and creation: %s", expr)
	}
	k, err := os.ReadFile("../../stack/packages/application/temporal/manifests/platform/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(k), "- token-size.yaml") {
		t.Fatal("token-size.yaml is not in the package's kustomization: the check never deploys")
	}
}
