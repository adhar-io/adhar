package adharplatform

import (
	"encoding/json"
	"fmt"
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
	return runTeamMapWithProjects(t, orgs, teams, "")
}

// runTeamMapWithProjects runs team_map with a third, projects, argument (none
// when projects is empty: the two-argument call the map started with).
func runTeamMapWithProjects(t *testing.T, orgs, teams, projects string) map[string]map[string][]string {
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
	call := "\nteam_map \"$DIR/o.json\" \"$DIR/t.json\"\n"
	if projects != "" {
		_ = os.WriteFile(filepath.Join(dir, "p.json"), []byte(projects), 0o600)
		call = "\nteam_map \"$DIR/o.json\" \"$DIR/t.json\" \"$DIR/p.json\"\n"
	}
	script := "PLATFORM_MAP='" + pm[1] + "'\n" + s[start:end] + call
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
		"org-acme-admin": {"acme": {"Owners"}},
		// Platform admins own every organisation's Gitea organisation, and only
		// those that have one: an Organisation declared on the cluster has nobody
		// in its own groups, so its private Gitea org was in no one's dashboard.
		"platform-admin":         {"adhar": {"Owners"}, "acme": {"Owners"}},
		"platform-developer":     {"adhar": {"developers"}},
		"platform-viewer":        {"adhar": {"viewers"}},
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
}

// The sync stage itself, against a Gitea that answers from files: the new
// organisation's Owners gains the platform admin, keeps its own admin (the two
// groups name ONE team, so neither may evict the other) and the local
// gitea_admin, and loses whoever left both groups.
func TestPlatformAdminsJoinTheOwnersOfEveryOrganisation(t *testing.T) {
	m := runTeamMap(t, `{"items":[{"metadata":{"name":"acme"},"spec":{"parameters":{"name":"acme"}}}]}`, `{"items":[]}`)
	mapJSON, _ := json.Marshal(m)
	s := giteaTeamMapScript(t)
	start, end := strings.Index(s, "# >>> accounts"), strings.Index(s, "# <<< accounts")
	if start < 0 || end < start {
		t.Fatal("sync.sh has no `# >>> accounts` … `# <<< accounts` block")
	}
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("users.json", `[
	  {"id":"kc-pat","groups":["base-user","platform-admin"]},
	  {"id":"kc-alice","groups":["org-acme","org-acme-admin"]},
	  {"id":"kc-bob","groups":["org-acme"]},
	  {"id":"kc-left","groups":[]}]`)
	write("gusers.jsonl", `{"login":"pat","source_id":7,"login_name":"kc-pat"}
{"login":"alice","source_id":7,"login_name":"kc-alice"}
{"login":"bob","source_id":7,"login_name":"kc-bob"}
{"login":"left","source_id":7,"login_name":"kc-left"}
{"login":"gitea_admin","source_id":0,"login_name":""}
`)
	write("map.json", string(mapJSON))
	write("acme-Owners", `[{"login":"gitea_admin"},{"login":"alice"},{"login":"left"}]`)
	script := strings.ReplaceAll(s[start:end], "/tmp/", "$DIR/") + `
gitea_api() {
  case "$1 $2" in
    "GET /orgs/acme/teams/search?q=Owners&"*) echo '{"data":[{"id":"acme-Owners","name":"Owners"}]}' > "$DIR/api.out"; echo 200 ;;
    "GET /orgs/"*) echo '{"data":[]}' > "$DIR/api.out"; echo 200 ;;
    "GET /teams/"*"/members"*) t="${2#/teams/}"; cp "$DIR/${t%%/*}" "$DIR/api.out"; echo 200 ;;
    *) echo "$1 $2" >> "$DIR/writes"; echo 204 ;;
  esac
}
touch "$DIR/writes"
sync_teams "$DIR/users.json" 7 "$(cat "$DIR/map.json")"
echo "== writes"; cat "$DIR/writes"
`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sync_teams failed: %v\n%s", err, out)
	}
	_, writes, _ := strings.Cut(string(out), "== writes\n")
	want := "PUT /teams/acme-Owners/members/pat\nDELETE /teams/acme-Owners/members/left\n"
	if writes != want {
		t.Errorf("the Owners of acme were changed by:\n%s\nwant:\n%s\nfull output:\n%s", writes, want, out)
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

// ── A project's own Gitea organisation ──
//
// Since 2026-12-31 a new project has a Gitea organisation named after it,
// holding its repository and its applications'. Nobody would be in it without
// the map: Gitea applies the map at sign-in, and the project Job creates the
// teams but adds only the delivery bot.
func TestAProjectsGiteaOrganisationTakesItsOrganisationsPeople(t *testing.T) {
	orgs := `{"items":[{"metadata":{"name":"acme"},"spec":{"parameters":{"name":"acme"}}},{"metadata":{"name":"globex"},"spec":{"parameters":{"name":"globex"}}}]}`
	teams := `{"items":[{"metadata":{"name":"acme-payments"},"spec":{"parameters":{"name":"payments","organisation":"acme"}}}]}`
	project := func(name, org, team, owner string) string {
		st := ""
		if owner != "" {
			st = `,"status":{"giteaOrganisation":"` + owner + `"}`
		}
		return `{"metadata":{"name":"` + name + `"},"spec":{"parameters":{"name":"` + name + `","organisation":"` + org + `","team":"` + team + `"}}` + st + `}`
	}
	projects := `{"items":[` + strings.Join([]string{
		project("acme-shop", "acme", "payments", "acme-shop"), // a new project: its own Gitea organisation
		project("acme-legacy", "acme", "payments", "acme"),    // an existing one: still the organisation's
		project("acme-pending", "acme", "payments", ""),       // not composed yet
		project("tools", "adhar", "platform", "tools"),        // a platform project
		project("acme-grab", "acme", "payments", "globex"),    // claims another organisation's Gitea organisation
		project("acme-twin", "acme", "payments", "twin"),      // claimed by two organisations
		project("globex-twin", "globex", "ops", "twin"),
		project("acme-owners", "acme", "owners", "acme-owners"), // a team name the map never maps
	}, ",") + `]}`
	m := runTeamMapWithProjects(t, orgs, teams, projects)

	want := map[string]map[string][]string{
		"platform-admin":         {"acme-shop": {"Owners"}, "tools": {"Owners"}},
		"org-acme-admin":         {"acme-shop": {"Owners"}},
		"org-acme":               {"acme-shop": {"members"}},
		"ws-team-acme.payments":  {"acme-shop": {"payments"}},
		"platform-developer":     {"tools": {"members"}},
		"platform-viewer":        {"tools": {"members"}},
		"ws-team-adhar.platform": {"tools": {"platform"}},
	}
	for group, owners := range want {
		for owner, teams := range owners {
			if got := m[group][owner]; !reflect.DeepEqual(got, teams) {
				t.Errorf("%s in Gitea organisation %s: %v; want %v", group, owner, got, teams)
			}
		}
	}
	// The organisation's own mapping is kept beside the project's, not replaced.
	if got := m["org-acme"]["acme"]; !reflect.DeepEqual(got, []string{"members"}) {
		t.Errorf("org-acme in acme: %v; the project's entry replaced the organisation's", got)
	}
	if got := m["ws-team-acme.payments"]["acme"]; !reflect.DeepEqual(got, []string{"payments"}) {
		t.Errorf("ws-team-acme.payments in acme: %v; the project's entry replaced the team's", got)
	}
	if got := m["platform-admin"]["acme"]; !reflect.DeepEqual(got, []string{"Owners"}) {
		t.Errorf("platform-admin in acme: %v", got)
	}
	if got := m["platform-developer"]["adhar"]; !reflect.DeepEqual(got, []string{"developers"}) {
		t.Errorf("platform-developer in adhar: %v; the platform mapping was replaced", got)
	}
	// Refusals: nobody gains another organisation's Gitea organisation, an
	// ambiguous one, or one that is no project's.
	for group, owners := range m {
		for owner, teams := range owners {
			switch {
			case owner == "globex" && group != "platform-admin" && !strings.HasPrefix(group, "org-globex") && !strings.HasPrefix(group, "ws-team-globex."):
				t.Errorf("%s gained %v in globex, another organisation's Gitea organisation", group, teams)
			case owner == "twin":
				t.Errorf("%s gained %v in twin, which two organisations' projects claim", group, teams)
			case owner == "acme-legacy" || owner == "acme-pending":
				t.Errorf("%s gained %v in %s, which no project owns", group, teams, owner)
			case owner == "acme-owners" && group == "ws-team-acme.owners":
				t.Errorf("the reserved team name owners was mapped in %s", owner)
			}
		}
	}
	// Without the third argument the map is what it was.
	if !reflect.DeepEqual(runTeamMap(t, orgs, teams), runTeamMapWithProjects(t, orgs, teams, `{"items":[]}`)) {
		t.Error("an empty project list changes the map")
	}
	// The script reads Projects, and the Role lets it.
	s := giteaTeamMapScript(t)
	if !strings.Contains(s, "get projects.platform.adhar.io -o json > /tmp/projects.json") || !strings.Contains(s, "team_map /tmp/orgs.json /tmp/teams.json /tmp/projects.json") {
		t.Error("sync.sh does not hand the Projects to team_map")
	}
	for _, d := range giteaTeamMapDocs(t) {
		if d["kind"] == "Role" {
			r := d["rules"].([]any)[0].(map[string]any)
			if !strings.Contains(fmt.Sprint(r["resources"]), "projects") {
				t.Errorf("the Role lists %v; it cannot list projects", r["resources"])
			}
		}
	}
}
