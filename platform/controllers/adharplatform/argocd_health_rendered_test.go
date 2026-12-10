package adharplatform

import (
	"sort"
	"strings"
	"testing"
)

const argocdHealthPrefix = "resource.customizations.health."

// healthKeys returns the health checks one argocd-cm source defines.
func healthKeys(cm map[string]string) []string {
	var keys []string
	for k := range cm {
		if strings.HasPrefix(k, argocdHealthPrefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// Every health check the generator values define must run, and run the same in
// both renderings.
//
// The values reach a cluster only through hack/argocd/generate-manifests.sh, and
// what a cluster actually gets is one of the two embedded manifests, picked by
// enableHAMode. On 2026-12-10 both had drifted: the rendered manifests lacked
// the TemporalNamespace, DurableWorker and Model checks the values had carried
// for days (so Argo CD called those kinds Healthy the instant they existed and
// gated no wave on them), and the HA values had never had the HTTPRoute, Gateway
// or External Secrets generator checks at all — the very HTTPRoute check whose
// absence held Keycloak's wave, and with it the platform's SSO, Degraded on
// Azure (TestArgoCDCanAssessEveryCustomKindTheStackSyncs reads the non-HA
// manifest only, so it could not see that).
func TestEveryArgoCDHealthCheckReachesBothRenderings(t *testing.T) {
	pairs := []struct{ values, manifest string }{
		{"../../../hack/argocd/values.yaml", "resources/argocd/install.yaml"},
		{"../../../hack/argocd/values-ha.yaml", "resources/argocd/install-ha.yaml"},
	}
	union := map[string]string{} // key → the first file that defines it
	perFile := map[string]map[string]string{}
	for _, p := range pairs {
		for _, f := range []string{p.values, p.manifest} {
			perFile[f] = argocdCM(t, f)
			for _, k := range healthKeys(perFile[f]) {
				if _, seen := union[k]; !seen {
					union[k] = f
				}
			}
		}
	}
	if len(union) < 10 {
		t.Fatalf("found only %d health checks across the four files; this guard is reading the wrong thing", len(union))
	}

	// 1. A rendered manifest is its values file, regenerated: same checks, same bodies.
	for _, p := range pairs {
		values, manifest := perFile[p.values], perFile[p.manifest]
		for _, k := range healthKeys(values) {
			body, ok := manifest[k]
			switch {
			case !ok:
				t.Errorf("%s defines %s but %s does not carry it: the manifest was not regenerated. "+
					"Run hack/argocd/generate-manifests.sh — until then Argo CD calls the kind Healthy "+
					"the moment it exists and no sync wave waits for it", p.values, k, p.manifest)
			case normaliseLua(body) != normaliseLua(values[k]):
				t.Errorf("%s %s differs from %s's: the manifest was hand-edited or not regenerated, "+
					"and the next regeneration replaces whatever it runs now", p.manifest, k, p.values)
			}
		}
		for _, k := range healthKeys(manifest) {
			if _, ok := values[k]; !ok {
				t.Errorf("%s carries %s, which %s does not define: a hand-edit the next regeneration drops. "+
					"Move it into the values", p.manifest, k, p.values)
			}
		}
	}

	// 2. enableHAMode must not change what Argo CD can assess.
	for k, where := range union {
		for _, p := range pairs {
			for _, f := range []string{p.values, p.manifest} {
				if _, ok := perFile[f][k]; !ok {
					t.Errorf("%s has no %s (%s has it): turning enableHAMode on or off silently changes "+
						"which kinds a sync wave can wait for", f, k, where)
				}
			}
		}
	}
}

// A GameDay XR is judged by its plan, not only by its composed resources.
//
// A plan that validation BLOCKS composes no WorkflowTemplate, so every composed
// resource can be ready and the composite read Ready=True — while PlanValid=False
// says the game day can never run (compositions/gameday/argo.yaml). Without the
// PlanValid branch that plan is Healthy in Argo CD and in the console's app
// views; with the Database body alone it would have no check at all, and an
// unknown kind is Healthy the moment it is created.
func TestArgoCDJudgesAGameDayByItsPlan(t *testing.T) {
	lua := ruleTool(t, "TestEveryArgoCDHealthCheckReachesBothRenderings still pins the check in all four files",
		"lua", "lua5.1", "lua5.4", "luajit")
	const key = argocdHealthPrefix + "platform.adhar.io_GameDay"
	cases := []luaHealthCase{
		{name: "bare", obj: `{}`, want: "Progressing"},
		{name: "no conditions", obj: `{"status":{}}`, want: "Progressing"},
		{name: "composing", obj: `{"status":{"conditions":[{"type":"Synced","status":"True"},{"type":"Ready","status":"False","reason":"Creating"}]}}`, want: "Progressing"},
		{name: "rendered and ready", obj: `{"status":{"conditions":[{"type":"Synced","status":"True"},{"type":"Ready","status":"True"},{"type":"PlanValid","status":"True","reason":"Rendered","message":"WorkflowTemplate gd targets shop-dev (nonprod), estimated 15m"}]}}`, want: "Healthy"},
		{name: "blocked but ready", obj: `{"status":{"conditions":[{"type":"Synced","status":"True"},{"type":"Ready","status":"True"},{"type":"PlanValid","status":"False","reason":"Blocked","message":"production game days need an approval"}]}}`, want: "Degraded"},
		{name: "blocked while composing", obj: `{"status":{"conditions":[{"type":"Ready","status":"False"},{"type":"PlanValid","status":"False","reason":"Blocked"}]}}`, want: "Degraded"},
		{name: "composition failed", obj: `{"status":{"conditions":[{"type":"Synced","status":"False","reason":"ReconcileError","message":"cannot render"},{"type":"Ready","status":"True"}]}}`, want: "Degraded"},
	}
	for _, file := range argocdCMFiles {
		body, ok := argocdCM(t, file)[key]
		if !ok {
			t.Errorf("%s has no %s: Argo CD calls every GameDay Healthy the moment it exists", file, key)
			continue
		}
		got := runLuaHealth(t, lua, body, cases)
		for _, c := range cases {
			g, ok := got[c.name]
			switch {
			case !ok:
				t.Errorf("%s: the GameDay check returned nothing for %q", file, c.name)
			case g[0] != c.want:
				t.Errorf("%s: a GameDay %s is %s, want %s", file, c.name, g[0], c.want)
			case g[1] == "" || g[1] == "nil":
				t.Errorf("%s: a GameDay %s carries no message", file, c.name)
			}
		}
		if g := got["blocked but ready"]; g[1] != "production game days need an approval" {
			t.Errorf("%s: a blocked GameDay reads %q; it must carry the blocking reason, which is all "+
				"the person looking at Argo CD has to go on", file, g[1])
		}
	}
}
