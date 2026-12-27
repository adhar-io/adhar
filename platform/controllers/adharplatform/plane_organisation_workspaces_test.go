package adharplatform

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The console opens Plane's workspace `<organisation slug>`, and only `adhar`
// was ever created: with any other organisation selected every Plane page read
// "Plane rejected the console's API key" (Civo, 2026-12-19, organisation
// `anvita`), because Plane answers a missing workspace and a bad key alike with
// 403. And the other way round, every tenant user was put in `adhar`.
//
// The REAL reconcile.py runs here, over a small in-memory stand-in for the
// Plane models it uses and a fake API server listing the organisations.
// Proven against plane-backend 1.4.2-4 itself on the same day: its API went
// from 403 to 200 for a new organisation, and the members matched these.
func TestEveryOrganisationHasItsOwnPlaneWorkspace(t *testing.T) {
	out := runPlaneReconcile(t, planeScenario{
		Organisations: []planeOrganisation{
			{"adhar", "Adhar", "True"}, {"acme", "Acme Corp", "True"}, {"beta", "Beta", "True"}, {"gamma", "Gamma", "False"},
		},
		Directory: map[string][]string{
			"pa@x.io": {"platform-admin"}, "dev@x.io": {"platform-developer"}, "view@x.io": {"platform-viewer"},
			"alice@x.io": {"/org-acme", "/org-acme-admin"}, "tina@x.io": {"org-acme"}, "bob@x.io": {"ws-team-acme.web"},
			"beth@x.io": {"org-beta", "org-acmex", "ws-team-acmex.web"}, "nobody@x.io": {"base-user"}, "squat@x.io": {"base-user"},
			"bridge@x.io": {"org-acmex"},
		},
		Workspaces: map[string]planeWorkspace{
			// tina and nobody were auto-joined at sign-in; left@ is gone from the realm.
			"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20, "tina@x.io": 15, "nobody@x.io": 15, "left@x.io": 15, "bridge@x.io": 15, "break-glass@adhar.local": 20}},
			// Made by somebody before there was an organisation of that name.
			"beta": {Owner: "squat@x.io", Members: map[string]int{"squat@x.io": 20, "local@x.io": 20}},
		},
		// bridge@ is a person of the realm who last signed in to Plane another way.
		Local: []string{"break-glass@adhar.local", "local@x.io", "bridge@x.io"},
	})
	if out.Failed != "" {
		t.Fatalf("the run failed: %s\n%s", out.Failed, out.Log)
	}
	want := map[string]planeWorkspace{
		// The retired break-glass account is a local account like any other now: it leaves.
		"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20, "dev@x.io": 15, "view@x.io": 5}},
		"acme":  {Owner: "pa@x.io", Name: "Acme Corp", Members: map[string]int{"pa@x.io": 20, "alice@x.io": 20, "tina@x.io": 15, "bob@x.io": 15}},
		"beta":  {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20, "beth@x.io": 15}},
	}
	if !reflect.DeepEqual(out.Workspaces, want) {
		t.Errorf("workspaces:\n got %v\nwant %v\n%s", out.Workspaces, want, out.Log)
	}
	if n := strings.Count(out.Log, `{"workspace": "adhar"`); n != 1 {
		t.Errorf("the platform's workspace was reconciled %d times, want once:\n%s", n, out.Log)
	}
	if !strings.Contains(out.Log, "verify workspace acme: the console's key reads it -> 200") {
		t.Errorf("a new workspace is not read back through the console's key:\n%s", out.Log)
	}
}

// Somebody who leaves an organisation leaves its workspace; a directory that
// names no admin is a publish that went wrong and removes nobody.
func TestPlaneWorkspaceMembersLeaveWithTheOrganisation(t *testing.T) {
	s := planeScenario{
		Organisations: []planeOrganisation{{"acme", "Acme Corp", "True"}},
		Directory:     map[string][]string{"pa@x.io": {"platform-admin"}, "alice@x.io": {"org-acme"}, "bob@x.io": {}},
		Workspaces: map[string]planeWorkspace{
			"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}},
			"acme":  {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20, "alice@x.io": 20, "bob@x.io": 15}},
		},
	}
	if got, want := runPlaneReconcile(t, s).Workspaces["acme"].Members, (map[string]int{"pa@x.io": 20, "alice@x.io": 15}); !reflect.DeepEqual(got, want) {
		t.Errorf("acme: got %v, want %v", got, want)
	}
	s.Directory = map[string][]string{"alice@x.io": {"org-acme"}, "bob@x.io": {}}
	if got := runPlaneReconcile(t, s).Workspaces["acme"].Members["bob@x.io"]; got != 15 {
		t.Error("a directory that names no admin removed a member")
	}
}

// The organisations may be unreadable (an API server restart): the platform's
// own workspace is still reconciled, and the run says what it did not do.
func TestPlanePlatformWorkspaceSurvivesAnUnreadableOrganisationList(t *testing.T) {
	s := planeScenario{
		ListStatus: http.StatusForbidden,
		Directory:  map[string][]string{"pa@x.io": {"platform-admin"}, "dev@x.io": {"platform-developer"}},
		Workspaces: map[string]planeWorkspace{"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}}},
	}
	out := runPlaneReconcile(t, s)
	if out.Workspaces["adhar"].Members["dev@x.io"] != 15 || !strings.Contains(out.Failed, "could not list the organisations") {
		t.Errorf("members %v, failure %q", out.Workspaces["adhar"].Members, out.Failed)
	}
	// No Organisation kind at all (a cluster without the control plane) is not a failure.
	s.ListStatus = http.StatusNotFound
	if out := runPlaneReconcile(t, s); out.Failed != "" {
		t.Errorf("no Organisation kind: the run failed with %q", out.Failed)
	}
}

// A platform project is a project in its organisation's Plane workspace
// (2026-12-19): creating one left Plane without it. Proven the same day against
// plane-backend 1.4.2-4 itself, whose refusals the stand-in repeats.
func TestEveryPlatformProjectIsAPlaneProject(t *testing.T) {
	s := planeScenario{
		Organisations: []planeOrganisation{{"acme", "Acme Corp", "True"}, {"gamma", "Gamma", "False"}},
		Directory: map[string][]string{
			"pa@x.io": {"platform-admin"}, "alice@x.io": {"org-acme", "org-acme-admin"},
			"wes@x.io": {"ws-team-acme.web"}, "pia@x.io": {"ws-team-acme.pay"}, "out@x.io": {"ws-team-acme.web"}, "fox@x.io": {"ws-team-beta.web"},
		},
		Projects: []planePlatformProject{
			{Name: "adhar", Team: "platform"}, // names no organisation: the platform's
			{Name: "acme-shop-front", Organisation: "acme", Team: "web"},
			{Name: "shopping", Organisation: "acme", Team: "web"},
			{Name: "acme-pay", Organisation: "acme", Team: "pay", DisplayName: "Payments (v2) & co"},
			{Name: "acme-made-by-hand", Organisation: "acme", Team: "web"},
			{Name: "acme-dropped", Organisation: "acme", Team: "web"},
			{Name: "acme-linked", Organisation: "acme", Team: "web"},
			{Name: "acme-going", Organisation: "acme", Team: "web", Deleting: true},
			{Name: "gamma-x", Organisation: "gamma", Team: "web"},
		},
		Workspaces: map[string]planeWorkspace{
			"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}},
			"acme": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20, "wes@x.io": 15, "out@x.io": 15}, Projects: []planeProject{
				{Name: "Made by hand", Identifier: "HAND"},
				{Name: "Dropped", Identifier: "DROP", ExternalID: "acme-dropped", ExternalSource: "adhar", Deleted: true},
				// Renamed in Plane; out@ was taken out of it there.
				{Name: "Our plan", Identifier: "PLAN", ExternalID: "acme-linked", ExternalSource: "adhar", Members: map[string]int{"out@x.io": -15}},
			}},
		},
	}
	out := runPlaneReconcile(t, s)
	if out.Failed != "" {
		t.Fatalf("the run failed: %s\n%s", out.Failed, out.Log)
	}
	admins := func(team ...string) map[string]int {
		m := map[string]int{"pa@x.io": 20, "alice@x.io": 20}
		for _, mail := range team {
			m[mail] = 15
		}
		return m
	}
	want := map[string]planeProject{
		// Projects the platform creates have intake on; ones it only adopts keep theirs.
		"acme-shop-front":   {Name: "Shop Front", Identifier: "SHOPF", IntakeView: true, Members: admins("wes@x.io", "out@x.io")},
		"shopping":          {Name: "Shopping", Identifier: "SHOPP", IntakeView: true, Members: admins("wes@x.io", "out@x.io")},
		"acme-pay":          {Name: "Payments v2 co", Identifier: "PAYME", IntakeView: true, Members: admins("pia@x.io")},
		"acme-made-by-hand": {Name: "Made by hand", Identifier: "HAND", Members: admins("wes@x.io", "out@x.io")},
		"acme-dropped":      {Name: "Dropped", Identifier: "DROP", Deleted: true, Members: map[string]int{}},
		"acme-linked":       {Name: "Our plan", Identifier: "PLAN", Members: admins("wes@x.io")},
	}
	got := map[string]planeProject{}
	for _, p := range out.Workspaces["acme"].Projects {
		id := p.ExternalID
		p.ExternalID = ""
		if _, twice := got[id]; twice {
			t.Errorf("platform project %q has two Plane projects", id)
		}
		got[id] = p
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("projects:\n got %+v\nwant %+v\n%s", got, want, out.Log)
	}
	if p := out.Workspaces["adhar"].Projects; len(p) != 1 || p[0].ExternalID != "adhar" || !p[0].IntakeView {
		t.Errorf("the platform's own project: %+v", p)
	}
	if _, ok := out.Workspaces["gamma"]; ok {
		t.Error("a project brought up the workspace of an organisation that is not ready")
	}
}

func TestPlaneProjectsDoNotTakeEachOthersNames(t *testing.T) {
	s := planeScenario{
		Organisations: []planeOrganisation{{"acme", "Acme Corp", "True"}},
		Directory:     map[string][]string{"pa@x.io": {"platform-admin"}},
		Projects: []planePlatformProject{
			{Name: "acme-shop", Organisation: "acme", Team: "web"}, {Name: "shop", Organisation: "acme", Team: "web"}, {Name: "acme-shopfloor", Organisation: "acme", Team: "web"},
			{Name: "acme-taken", Organisation: "acme", Team: "web"},
		},
		Workspaces: map[string]planeWorkspace{"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}},
			"acme": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}, Projects: []planeProject{
				{Name: "Taken", Identifier: "SHOPF", ExternalSource: "jira", ExternalID: "7"}, // imported: not ours to claim
			}}},
	}
	out := runPlaneReconcile(t, s)
	got := map[string]string{}
	for _, p := range out.Workspaces["acme"].Projects {
		got[p.ExternalID] = p.Name + "/" + p.Identifier
	}
	want := map[string]string{"7": "Taken/SHOPF", "acme-shop": "Shop/SHOP", "shop": "Shop 2/SHOP2", "acme-shopfloor": "Shopfloor/SHOPF2", "acme-taken": "Acme Taken/ACMET"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v\n%s", got, want, out.Log)
	}
	if out.Failed != "" {
		t.Errorf("the run failed: %s", out.Failed)
	}
}

// The console makes the same project at the moment somebody creates it there.
func TestAPlaneProjectTheConsoleJustMadeIsNotAFailure(t *testing.T) {
	out := runPlaneReconcile(t, planeScenario{
		Organisations: []planeOrganisation{{"acme", "Acme Corp", "True"}},
		Directory:     map[string][]string{"pa@x.io": {"platform-admin"}},
		Projects:      []planePlatformProject{{Name: "acme-shop", Organisation: "acme", Team: "web"}},
		Workspaces: map[string]planeWorkspace{"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}},
			"acme": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}}},
		Raced: []string{"acme-shop"},
	})
	if n := len(out.Workspaces["acme"].Projects); n != 1 || out.Failed != "" {
		t.Errorf("%d projects, failure %q\n%s", n, out.Failed, out.Log)
	}
}

// Plane's rate limit on the key is shared with everybody at the console.
func TestPlaneProjectsAreCreatedAFewAtATime(t *testing.T) {
	s := planeScenario{
		Organisations: []planeOrganisation{{"acme", "Acme Corp", "True"}},
		Directory:     map[string][]string{"pa@x.io": {"platform-admin"}},
		Workspaces: map[string]planeWorkspace{"adhar": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}},
			"acme": {Owner: "pa@x.io", Members: map[string]int{"pa@x.io": 20}}},
	}
	for i := range 25 {
		s.Projects = append(s.Projects, planePlatformProject{Name: fmt.Sprintf("acme-p%02d", i), Organisation: "acme", Team: "web"})
	}
	out := runPlaneReconcile(t, s)
	if n := len(out.Workspaces["acme"].Projects); n != 20 || out.Failed != "" {
		t.Errorf("%d projects in one run, want 20 (failure %q)", n, out.Failed)
	}
}

// Its identity may list organisations and projects, and nothing else.
func TestPlaneProjectAccessMayOnlyListOrganisationsAndProjects(t *testing.T) {
	var rules, subject, role, runsAs any
	for _, doc := range strings.Split(readStackFile(t, "application/plane/manifests/project-access.yaml"), "\n---\n") {
		var obj map[string]any
		if yaml.Unmarshal([]byte(doc), &obj) != nil {
			continue
		}
		switch obj["kind"] {
		case "Role":
			rules = obj["rules"]
		case "RoleBinding":
			subject, role = obj["subjects"].([]any)[0].(map[string]any)["name"], dig(obj, "roleRef", "name")
		case "ClusterRole", "ClusterRoleBinding":
			t.Errorf("plane-project-access must not hold cluster-wide rights: %v", obj["kind"])
		case "CronJob":
			runsAs = dig(obj, "spec", "jobTemplate", "spec", "template", "spec", "serviceAccountName")
		}
	}
	want := []any{map[string]any{"apiGroups": []any{"platform.adhar.io"}, "resources": []any{"organisations", "projects"}, "verbs": []any{"list"}}}
	if !reflect.DeepEqual(rules, want) {
		t.Errorf("rules = %v, want %v", rules, want)
	}
	if subject != runsAs || role != "plane-project-access" || runsAs != "plane-project-access" {
		t.Errorf("the CronJob runs as %v; the RoleBinding gives role %v to %v", runsAs, role, subject)
	}
}

type planeOrganisation struct{ Slug, Name, Ready string }

type planeWorkspace struct {
	Owner    string         `json:"owner"`
	Name     string         `json:"name,omitempty"`
	Members  map[string]int `json:"members"`
	Projects []planeProject `json:"projects,omitempty"`
}

type planeProject struct {
	Name           string         `json:"name"`
	Identifier     string         `json:"identifier"`
	ExternalSource string         `json:"external_source,omitempty"`
	ExternalID     string         `json:"external_id,omitempty"`
	Deleted        bool           `json:"deleted"`
	IntakeView     bool           `json:"intake_view,omitempty"`
	Members        map[string]int `json:"members,omitempty"` // below zero: was a member, removed in Plane
}

type planePlatformProject struct {
	Name, Organisation, Team, DisplayName string
	Deleting                              bool
}

type planeScenario struct {
	Organisations []planeOrganisation       `json:"-"`
	ListStatus    int                       `json:"-"`
	Directory     map[string][]string       `json:"-"`
	Projects      []planePlatformProject    `json:"-"`
	Workspaces    map[string]planeWorkspace `json:"workspaces"`
	Local         []string                  `json:"local"` // last signed in without Keycloak
	Raced         []string                  `json:"raced"` // made by the console while the run was on its way
}

type planeResult struct {
	Workspaces map[string]planeWorkspace `json:"workspaces"`
	Failed     string                    `json:"failed"`
	Log        string                    `json:"log"`
}

func runPlaneReconcile(t *testing.T, s planeScenario) planeResult {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	var script string
	for _, doc := range strings.Split(readStackFile(t, "application/plane/manifests/project-access.yaml"), "\n---\n") {
		var cm struct {
			Kind string            `json:"kind"`
			Data map[string]string `json:"data"`
		}
		if yaml.Unmarshal([]byte(doc), &cm) == nil && cm.Kind == "ConfigMap" {
			script = cm.Data["reconcile.py"]
		}
	}
	if script == "" {
		t.Fatal("project-access.yaml has no reconcile.py")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/apis/platform.adhar.io/v1alpha1/namespaces/adhar-system/organisations", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if s.ListStatus != 0 {
			w.WriteHeader(s.ListStatus)
			return
		}
		items := []map[string]any{}
		for _, o := range s.Organisations {
			items = append(items, map[string]any{
				"metadata": map[string]any{"name": o.Slug},
				"spec":     map[string]any{"parameters": map[string]any{"name": o.Slug, "displayName": o.Name}},
				"status":   map[string]any{"conditions": []map[string]any{{"type": "Ready", "status": "True"}, {"type": "CredentialsReady", "status": o.Ready}}},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})
	mux.HandleFunc("/apis/platform.adhar.io/v1alpha1/namespaces/adhar-system/projects", func(w http.ResponseWriter, r *http.Request) {
		if s.ListStatus != 0 {
			w.WriteHeader(s.ListStatus)
			return
		}
		items := []map[string]any{}
		for _, p := range s.Projects {
			meta, params := map[string]any{"name": p.Name}, map[string]any{"name": p.Name, "team": p.Team}
			if p.Organisation != "" {
				params["organisation"] = p.Organisation
			}
			if p.DisplayName != "" {
				meta["annotations"] = map[string]any{"adhar.io/display-name": p.DisplayName}
			}
			if p.Deleting {
				meta["deletionTimestamp"] = "2026-12-19T00:00:00Z"
			}
			items = append(items, map[string]any{"metadata": meta, "spec": map[string]any{"parameters": params}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})
	mux.HandleFunc("/api/v1/workspaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "console-key" {
			w.WriteHeader(http.StatusForbidden)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	write := func(name string, v any) string {
		raw, ok := v.(string)
		if !ok {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			raw = string(b)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	people := []map[string]any{}
	for mail, groups := range s.Directory {
		people = append(people, map[string]any{"email": mail, "groups": groups})
	}
	// The token path is fixed inside a pod; point it at the test's.
	const sa = `"/var/run/secrets/kubernetes.io/serviceaccount"`
	if strings.Count(script, sa) != 1 {
		t.Fatalf("reconcile.py no longer reads its token from %s", sa)
	}
	write("token", "test-token")
	cmd := exec.Command("python3", filepath.Join("testdata", "plane", "fake_plane.py"),
		write("reconcile.py", strings.Replace(script, sa, fmt.Sprintf("%q", dir), 1)), write("state.json", s))
	env, _ := containerEnv(t, readStackFile(t, "application/plane/manifests/project-access.yaml"), "CronJob", "reconcile")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, "PATH="+os.Getenv("PATH"), "NAMESPACE=adhar-system", "KUBE_API_URL="+srv.URL,
		"PLANE_API_URL="+srv.URL, "KEYCLOAK_DIRECTORY_FILE="+write("users.json", people))
	raw, err := cmd.Output()
	if err != nil {
		stderr := ""
		if e, ok := err.(*exec.ExitError); ok {
			stderr = string(e.Stderr)
		}
		t.Fatalf("reconcile.py: %v\n%s", err, stderr)
	}
	var out planeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return out
}
