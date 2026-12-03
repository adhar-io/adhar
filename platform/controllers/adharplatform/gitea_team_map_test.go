package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A tenant's people reach their Gitea organisation through Gitea's Keycloak
// group -> team map, which gitea-oauth-config.yaml sets for the platform's own
// groups only. gitea-team-map.yaml completes it from the Organisation and Team
// XRs (2026-12-02). These tests run its `# >>> team-map` block under bash with
// the XRs as fixtures, and pin its wiring.

func giteaTeamMapDocs(t *testing.T) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "security/keycloak/manifests/gitea-team-map.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var docs []map[string]any
	for _, d := range strings.Split(string(b), "\n---\n") {
		var m map[string]any
		if yaml.Unmarshal([]byte(d), &m) == nil && m != nil {
			docs = append(docs, m)
		}
	}
	return docs
}

func giteaTeamMapScript(t *testing.T) string {
	t.Helper()
	for _, d := range giteaTeamMapDocs(t) {
		if d["kind"] == "ConfigMap" {
			if s, ok := dig(d, "data", "sync.sh").(string); ok {
				return s
			}
		}
	}
	t.Fatal("gitea-team-map.yaml has no ConfigMap carrying sync.sh")
	return ""
}

func runTeamMap(t *testing.T, orgs, teams string) map[string]map[string][]string {
	t.Helper()
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	s := giteaTeamMapScript(t)
	start, end := strings.Index(s, "# >>> team-map"), strings.Index(s, "# <<< team-map")
	if start < 0 || end < start {
		t.Fatal("sync.sh has no `# >>> team-map` … `# <<< team-map` block")
	}
	pm := regexp.MustCompile(`(?m)^PLATFORM_MAP='([^']*)'$`).FindStringSubmatch(s)
	if pm == nil {
		t.Fatal("sync.sh sets no PLATFORM_MAP")
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "o.json"), []byte(orgs), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "t.json"), []byte(teams), 0o600)
	script := "PLATFORM_MAP='" + pm[1] + "'\n" + s[start:end] + "\nteam_map \"$DIR/o.json\" \"$DIR/t.json\"\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("team_map failed: %v\n%s", err, out)
	}
	var m map[string]map[string][]string
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("team_map printed no JSON map: %v\n%s", err, out)
	}
	return m
}

func TestTenantGroupsMapOntoTheirOwnGiteaTeams(t *testing.T) {
	orgs := `{"items":[
	  {"metadata":{"name":"adhar"},"spec":{"parameters":{"name":"adhar"}}},
	  {"metadata":{"name":"acme"},"spec":{"parameters":{"name":"acme"}}},
	  {"metadata":{"name":"nogit"},"spec":{"parameters":{"name":"nogit","createGiteaOrganisation":false}}}]}`
	teams := `{"items":[
	  {"metadata":{"name":"platform"},"spec":{"parameters":{"name":"platform","organisation":"adhar"}}},
	  {"metadata":{"name":"acme-payments"},"spec":{"parameters":{"name":"payments","organisation":"acme"}}},
	  {"metadata":{"name":"acme-delivery"},"spec":{"parameters":{"name":"delivery","organisation":"acme"}}},
	  {"metadata":{"name":"acme-owners"},"spec":{"parameters":{"name":"owners","organisation":"acme"}}},
	  {"metadata":{"name":"acme-members"},"spec":{"parameters":{"name":"members","organisation":"acme"}}},
	  {"metadata":{"name":"ghost-x"},"spec":{"parameters":{"name":"x","organisation":"ghost"}}},
	  {"metadata":{"name":"nogit-y"},"spec":{"parameters":{"name":"y","organisation":"nogit"}}}]}`
	m := runTeamMap(t, orgs, teams)

	want := map[string]map[string][]string{
		"org-acme-admin":         {"acme": {"Owners"}},
		"org-acme":               {"acme": {"members"}},
		"ws-team-acme.payments":  {"acme": {"payments"}},
		"ws-team-adhar.platform": {"adhar": {"platform"}},
	}
	for g, w := range want {
		if !reflect.DeepEqual(m[g], w) {
			t.Errorf("group %s maps to %v, want %v", g, m[g], w)
		}
	}
	for _, g := range []string{
		"org-nogit",             // no Gitea organisation
		"ws-team-acme.members",  // members is reached through org-<org> only
		"org-adhar-admin",       // the platform organisation's mapping is the platform's
		"org-nogit-admin",       // no Gitea organisation
		"ws-team-acme.delivery", // the delivery bot's team holds no people
		"ws-team-acme.owners",   // Owners is reached through org-<org>-admin only
		"ws-team-ghost.x",       // a team of an organisation that does not exist
		"ws-team-nogit.y",
	} {
		if v, ok := m[g]; ok {
			t.Errorf("group %s must not be mapped, maps to %v", g, v)
		}
	}
	// The platform's own mapping survives, exactly as gitea-oauth-config writes it.
	for _, g := range []string{"platform-admin", "platform-developer", "platform-viewer"} {
		if _, ok := m[g]; !ok {
			t.Errorf("the platform's own group %s dropped out of the map; its people would lose the adhar organisation", g)
		}
	}
}

// The platform part is the SAME map the Sync hook writes: if the two drift, every
// run here and every keycloak sync rewrite each other's platform mapping.
func TestTheTeamMapKeepsThePlatformMappingOfTheHook(t *testing.T) {
	s := giteaTeamMapScript(t)
	pm := regexp.MustCompile(`(?m)^PLATFORM_MAP='([^']*)'$`).FindStringSubmatch(s)
	b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "security/keycloak/manifests/gitea-oauth-config.yaml"))
	if err != nil || pm == nil {
		t.Fatal("cannot read both maps")
	}
	var hookArgs string
	for _, d := range strings.Split(string(b), "\n---\n") {
		var m map[string]any
		if yaml.Unmarshal([]byte(d), &m) == nil && m["kind"] == "Job" {
			for _, c := range dig(m, "spec", "template", "spec", "containers").([]any) {
				for _, a := range dig(c.(map[string]any), "args").([]any) {
					hookArgs += a.(string)
				}
			}
		}
	}
	hm := regexp.MustCompile(`--group-team-map '([^']*)'`).FindAllStringSubmatch(strings.ReplaceAll(hookArgs, `\"`, `"`), -1)
	if len(hm) == 0 {
		t.Fatal("the gitea-oauth-config hook sets no --group-team-map")
	}
	var want, got map[string]any
	_ = json.Unmarshal([]byte(pm[1]), &got)
	for _, h := range hm {
		if err := json.Unmarshal([]byte(h[1]), &want); err != nil {
			t.Fatalf("the hook's map is not JSON: %v (%s)", err, h[1])
		}
		if !reflect.DeepEqual(want, got) {
			t.Errorf("PLATFORM_MAP %s differs from the hook's %s", pm[1], h[1])
		}
	}
}

// Wiring: the existing gitea-oauth-config identity (no second holder of
// pods/exec), a Role that adds only `list` on the two kinds read, and an
// update that writes the map with removal on.
func TestTheTeamMapRunsWithTheExistingIdentityAndNarrowRights(t *testing.T) {
	var role, cron map[string]any
	for _, d := range giteaTeamMapDocs(t) {
		switch d["kind"] {
		case "Role":
			role = d
		case "CronJob":
			cron = d
		case "ServiceAccount", "ClusterRole", "ClusterRoleBinding":
			t.Errorf("gitea-team-map.yaml must not create a %s", d["kind"])
		}
	}
	if cron == nil || role == nil {
		t.Fatal("gitea-team-map.yaml needs its Role and CronJob")
	}
	if sa := dig(cron, "spec", "jobTemplate", "spec", "template", "spec", "serviceAccountName"); sa != "gitea-oauth-config" {
		t.Errorf("the CronJob runs as %v; it must reuse gitea-oauth-config rather than add a second identity that may exec into pods", sa)
	}
	rules, _ := role["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("the Role has %d rules, want exactly one (list organisations/teams)", len(rules))
	}
	r := rules[0].(map[string]any)
	if !reflect.DeepEqual(r["verbs"], []any{"list"}) || !reflect.DeepEqual(r["apiGroups"], []any{"platform.adhar.io"}) {
		t.Errorf("the Role grants %v on %v; only list on platform.adhar.io", r["verbs"], r["apiGroups"])
	}
	s := giteaTeamMapScript(t)
	if !strings.Contains(s, "gitea admin auth update-oauth --id ${ID} --group-team-map '${MAP}' --group-team-map-removal") {
		t.Error("sync.sh does not update the keycloak auth source's map (with removal) through `gitea admin auth update-oauth`")
	}
	if strings.Contains(s, "set -x") {
		t.Error("sync.sh turns on xtrace")
	}
}
