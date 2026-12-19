package adharplatform

// Who gets a cloud environment and what it reaches (coder/manifests/access.yaml).
// Until 2026-12-19 Coder made an account for anybody who signed in — and anybody
// may register in Keycloak — while an environment is a shell in adhar-system with
// no network limit: every platform service past its sign-in proxy, and every
// organisation's databases. These run the REAL run.sh against a fake Coder; the
// same script was run against coder v2.40.2 and a Cilium 1.20.5 API server.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
)

const coderAccessManifest = "application/coder/manifests/access.yaml"

func coderAccessDoc(t *testing.T, kind, name string) map[string]any {
	t.Helper()
	for _, d := range manifestDocs(readStackFile(t, coderAccessManifest)) {
		if d["kind"] == kind && toString(metaName(d)) == name {
			return d
		}
	}
	t.Fatalf("%s: no %s %s", coderAccessManifest, kind, name)
	return nil
}

type coderAccount struct {
	ID, Username, Email, Status, LoginType string
	Owner                                  bool
}

type coderAccessRun struct {
	t          *testing.T
	mu         sync.Mutex
	dir, bash  string
	url        string
	Users      []*coderAccount
	Workspaces []map[string]any // id, owner_id, transition
	Calls      []string
	FailLedger bool
	Orgs       map[string]string // name -> CredentialsReady
	OrgsErr    string
	People     map[string][]string // email -> groups
	Out        string
	Err        error
}

func (r *coderAccessRun) user(id string) *coderAccount {
	for _, u := range r.Users {
		if u.ID == id || u.Email == id {
			return u
		}
	}
	return nil
}

func (r *coderAccessRun) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	reply := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	var body map[string]any
	_ = json.NewDecoder(q.Body).Decode(&body)
	if q.URL.Path == "/api/v2/users/login" {
		reply(201, map[string]any{"session_token": "tok-secret"})
		return
	}
	if q.Header.Get("Coder-Session-Token") != "tok-secret" {
		reply(401, map[string]any{})
		return
	}
	offset := 0
	_, _ = fmt.Sscan(q.URL.Query().Get("offset"), &offset)
	page := func(all []any) []any { return all[min(offset, len(all)):min(offset+100, len(all))] }
	part := strings.Split(strings.TrimPrefix(q.URL.Path, "/api/v2/"), "/")
	switch {
	case q.Method == "GET" && q.URL.Path == "/api/v2/users/me":
		reply(200, map[string]any{"organization_ids": []string{"o1"}})
	case q.Method == "GET" && q.URL.Path == "/api/v2/users":
		out := []any{}
		for _, u := range r.Users {
			roles := []any{}
			if u.Owner {
				roles = append(roles, map[string]any{"name": "owner"})
			}
			out = append(out, map[string]any{"id": u.ID, "username": u.Username, "email": u.Email, "status": u.Status, "login_type": u.LoginType, "roles": roles})
		}
		reply(200, map[string]any{"users": page(out)})
	case q.Method == "GET" && q.URL.Path == "/api/v2/workspaces":
		out := []any{}
		for _, ws := range r.Workspaces {
			out = append(out, map[string]any{"id": ws["id"], "owner_id": ws["owner_id"], "name": "w", "latest_build": map[string]any{"transition": ws["transition"]}})
		}
		reply(200, map[string]any{"workspaces": page(out)})
	case q.Method == "POST" && q.URL.Path == "/api/v2/users":
		name := toString(body["username"])
		r.Calls = append(r.Calls, "create "+name)
		if !regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`).MatchString(name) || len(name) > 32 {
			reply(400, map[string]any{"message": "Validation failed."})
			return
		}
		for _, u := range r.Users {
			if u.Username == name {
				reply(409, map[string]any{"message": "User already exists."})
				return
			}
		}
		status := toString(body["user_status"])
		if status == "" {
			status = "dormant"
		}
		r.Users = append(r.Users, &coderAccount{ID: "id-" + name, Username: name, Email: toString(body["email"]), Status: status, LoginType: toString(body["login_type"])})
		reply(201, map[string]any{})
	case q.Method == "PUT" && len(part) == 4 && part[0] == "users" && part[2] == "status":
		r.Calls = append(r.Calls, part[3]+" "+r.user(part[1]).Username)
		r.user(part[1]).Status = map[string]string{"suspend": "suspended", "activate": "active"}[part[3]]
		reply(200, map[string]any{})
	case q.Method == "POST" && len(part) == 3 && part[0] == "workspaces" && part[2] == "builds":
		for _, ws := range r.Workspaces {
			if ws["id"] == part[1] {
				r.Calls = append(r.Calls, "build "+part[1]+" "+toString(body["transition"]))
				ws["transition"] = body["transition"]
			}
		}
		reply(201, map[string]any{})
	default:
		reply(200, map[string]any{})
	}
}

func newCoderAccessRun(t *testing.T) *coderAccessRun {
	t.Helper()
	needTools(t, "jq", "curl", "base64", "sha256sum")
	r := &coderAccessRun{t: t, dir: t.TempDir(), bash: modernBash(t)}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	r.url = srv.URL
	for _, d := range []string{"bin", "tmp", "cnp"} {
		_ = os.MkdirAll(filepath.Join(r.dir, d), 0o755)
	}
	for k, v := range nestedMap(coderAccessDoc(t, "ConfigMap", "coder-access"), "data") {
		_ = os.WriteFile(filepath.Join(r.dir, k), []byte(strings.ReplaceAll(toString(v), "/tmp/", filepath.Join(r.dir, "tmp")+"/")), 0o600)
	}
	stub := `#!` + r.bash + `
set -euo pipefail
D="` + r.dir + `"; args="$*"
case "$args" in
  *"get configmap keycloak-directory"*) cat "$D/users.json" ;;
  *"get organisations.platform.adhar.io"*) if [ -s "$D/orgs.err" ]; then cat "$D/orgs.err" >&2; exit 1; fi; cat "$D/orgs.json" ;;
  *"get configmap coder-access-suspended"*) if [ -f "$D/ledger.err" ]; then echo "connection refused" >&2; exit 1; fi; cat "$D/ledger" 2>/dev/null || true ;;
  *"create configmap coder-access-suspended"*) f="${args##*--from-file=ids=}"; jq -n --rawfile i "${f%% *}" '{ids: $i}' ;;
  *"get ciliumnetworkpolicies"*) for f in "$D"/cnp/*; do [ -f "$f" ] && echo "ciliumnetworkpolicy.cilium.io/$(basename "$f")"; done; true ;;
  *"delete ciliumnetworkpolicy.cilium.io/"*) rm "$D/cnp/${args##*/}" ;;
  *"apply"*"-f -") jq -j .ids > "$D/ledger" ;;
  *"apply"*"-f "*) jq -c '.items[]' "${args##*-f }" | while read -r p; do echo "$p" > "$D/cnp/$(jq -r .metadata.name <<<"$p")"; done ;;
  *) echo "unexpected kubectl $args" >&2; exit 1 ;;
esac
`
	_ = os.WriteFile(filepath.Join(r.dir, "bin", "kubectl"), []byte(stub), 0o755)
	return r
}

func (r *coderAccessRun) run() {
	r.t.Helper()
	write := func(name string, v any) {
		b, _ := json.Marshal(v)
		_ = os.WriteFile(filepath.Join(r.dir, name), b, 0o600)
	}
	items := []any{}
	for name, ready := range r.Orgs {
		md := map[string]any{"name": name}
		if ready == "deleting" {
			md["deletionTimestamp"] = "2026-12-19T00:00:00Z"
			ready = "True"
		}
		items = append(items, map[string]any{"metadata": md, "spec": map[string]any{"parameters": map[string]any{"name": name}},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "CredentialsReady", "status": ready}}}})
	}
	write("orgs.json", map[string]any{"items": items})
	users := []any{}
	emails := []string{}
	for e := range r.People {
		emails = append(emails, e)
	}
	sort.Strings(emails)
	for _, e := range emails {
		users = append(users, map[string]any{"id": "kc", "username": e, "email": e, "groups": r.People[e]})
	}
	write("users.json", users)
	_ = os.WriteFile(filepath.Join(r.dir, "orgs.err"), []byte(r.OrgsErr), 0o600)
	_ = os.Remove(filepath.Join(r.dir, "ledger.err"))
	if r.FailLedger {
		write("ledger.err", 1)
	}
	r.Calls = nil
	cmd := exec.Command(r.bash, filepath.Join(r.dir, "run.sh"))
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(r.dir, "bin")+":"+os.Getenv("PATH"), "SCRIPTS="+r.dir, "CODER_URL="+r.url, "ADMIN_EMAIL=admin@x.io", "ADMIN_PASSWORD=pw-secret")
	out, err := cmd.CombinedOutput()
	r.Out, r.Err = string(out), err
	if strings.Contains(r.Out, "tok-secret") || strings.Contains(r.Out, "pw-secret") {
		r.t.Error("a credential is in the log")
	}
}

func (r *coderAccessRun) policy(name string) map[string]any {
	b, err := os.ReadFile(filepath.Join(r.dir, "cnp", name))
	if err != nil {
		return nil
	}
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	return p
}

// selected: the values the policy's endpoint selectors match, by label.
func (r *coderAccessRun) selected(name string) string {
	var out []string
	for _, s := range sliceOfMaps(r.policy(name)["specs"]) {
		sel := nestedMap(s, "endpointSelector")
		if nestedMap(sel, "matchLabels")["app.kubernetes.io/name"] != "coder-workspace" {
			r.t.Errorf("%s selects pods that are no workspace", name)
		}
		for _, e := range sliceOfMaps(sel["matchExpressions"]) {
			out = append(out, fmt.Sprintf("%v %v %s", e["key"], e["operator"], strings.Join(toStrings(e["values"]), ",")))
		}
	}
	return strings.Join(out, "; ")
}

func coderScenario(t *testing.T) *coderAccessRun {
	r := newCoderAccessRun(t)
	r.Orgs = map[string]string{"acme": "True", "acme-corp": "True", "globex": "True", "squat": "False"}
	r.Users = []*coderAccount{
		{ID: "u-admin", Username: "admin", Email: "admin@x.io", Status: "active", LoginType: "password", Owner: true},
		{ID: "u-str", Username: "stranger", Email: "stranger@x.io", Status: "active", LoginType: "oidc"},
		{ID: "u-own", Username: "own", Email: "own@x.io", Status: "active", LoginType: "oidc", Owner: true},
		{ID: "u-hand", Username: "hand", Email: "hand@acme.io", Status: "suspended", LoginType: "oidc"},
		{ID: "u-squat", Username: "squat", Email: "Squat@x.io", Status: "active", LoginType: "oidc"},
	}
	r.Workspaces = []map[string]any{{"id": "ws-str", "owner_id": "u-str", "transition": "start"}, {"id": "ws-old", "owner_id": "u-str", "transition": "stop"}}
	r.People = map[string][]string{
		"root@x.io": {"/platform-admin"}, "dev@x.io": {"platform-developer"}, "view@x.io": {"platform-viewer"},
		"User1@acme.io": {"org-acme"}, "user1@globex.io": {"org-globex-admin"}, "a._b__c@x.io": {"ws-team-globex.core", "/org-acme"},
		"hand@acme.io": {"org-acme"}, "stranger@x.io": {"base-user"}, "corp@corp.io": {"ws-team-acme-corp.web"}, "nobody@x.io": {}, "squat@x.io": {"org-squat"}, "new@squat.io": {"org-squat"}, "own@x.io": {},
	}
	r.run()
	if r.Err != nil {
		t.Fatalf("run.sh failed: %v\n%s", r.Err, r.Out)
	}
	return r
}

func TestOnlyMembersGetACoderAccount(t *testing.T) {
	r := coderScenario(t)
	for email, want := range map[string]string{
		"root@x.io": "active", "dev@x.io": "active", "view@x.io": "active", "user1@acme.io": "active", "user1@globex.io": "active", "a._b__c@x.io": "active",
		"nobody@x.io": "", "new@squat.io": "", // an organisation that is refused opens nothing
		"squat@x.io":    "active",    // but what somebody has is not taken while it exists
		"stranger@x.io": "suspended", // registered, and in nothing
		"hand@acme.io":  "suspended", // by a person; theirs to undo
		"own@x.io":      "active",    // an owner is a deliberate grant
		"admin@x.io":    "active",
	} {
		got := ""
		for _, u := range r.Users {
			if strings.EqualFold(u.Email, email) {
				got = u.Status
			}
		}
		if got != want {
			t.Errorf("%s is %q, want %q", email, got, want)
		}
	}
	names := map[string]string{"user1@acme.io": "user1", "user1@globex.io": fmt.Sprintf("user1-%.3x", sha256.Sum256([]byte("user1@globex.io"))), "a._b__c@x.io": "a-b-c"}
	for email, want := range names {
		if u := r.user(email); u == nil || u.Username != want || u.LoginType != "oidc" {
			t.Errorf("%s got account %+v, want an OIDC account %s (the console's coderUsernames gives the same)", email, u, want)
		}
	}
	calls := strings.Join(r.Calls, "\n")
	if stop, susp := strings.Index(calls, "build ws-str stop"), strings.Index(calls, "suspend stranger"); stop < 0 || susp < stop || strings.Contains(calls, "ws-old") {
		t.Errorf("a suspended person's running environments must be stopped first, and only those:\n%s", calls)
	}
	r.run()
	if r.Err != nil || len(r.Calls) != 0 {
		t.Errorf("a second run with nothing changed did %v (%v)", r.Calls, r.Err)
	}
}

func TestCoderAccessFollowsMembershipAndUndoesOnlyItsOwn(t *testing.T) {
	r := coderScenario(t)
	status := func(e string) string { return r.user(e).Status }
	again := func() { r.run(); t.Log(r.Out) }

	// A member again: restored. A hand-made suspension of a member: never.
	r.People["stranger@x.io"] = []string{"ws-team-acme.web"}
	r.Orgs["squat"] = "True"
	again()
	if status("stranger@x.io") != "active" || status("hand@acme.io") != "suspended" || r.user("new@squat.io") == nil {
		t.Errorf("stranger %s, hand %s", status("stranger@x.io"), status("hand@acme.io"))
	}
	// Restored, then suspended by a person: no longer ours to undo.
	r.user("stranger@x.io").Status = "suspended"
	again()
	if status("stranger@x.io") != "suspended" {
		t.Error("an account a person suspended was restored because this job had once suspended it")
	}

	// The same when a person had undone this job's suspension first.
	r.People["stranger@x.io"] = nil
	r.user("stranger@x.io").Status = "active"
	again()
	r.user("stranger@x.io").Status = "active"
	r.People["stranger@x.io"] = []string{"org-acme"}
	again()
	r.user("stranger@x.io").Status = "suspended"
	again()
	if status("stranger@x.io") != "suspended" {
		t.Error("a person restored the account and then suspended it; that is theirs to undo")
	}

	// Nothing is closed on an answer that is not one.
	acme := func() bool { return status("user1@acme.io") == "active" && r.policy("coder-workspaces-acme") != nil }
	r.Orgs["acme"] = "False" // its setup job is running again
	again()
	if status("user1@acme.io") != "active" {
		t.Error("an organisation that is briefly not ready suspended its people")
	}
	r.Orgs["acme"] = "True"
	again()
	r.OrgsErr = "Error from server (Forbidden): organisations.platform.adhar.io is forbidden"
	again()
	if r.Err == nil || !acme() {
		t.Error("organisations that could not be listed must fail the run and change nothing")
	}
	r.OrgsErr = `error: the server doesn't have a resource type "organisations"`
	again()
	if r.Err != nil || !acme() {
		t.Error("a cluster without the Organisation kind (or discovery missing it once) closed somebody's access")
	}
	r.OrgsErr = ""
	admin := r.People["root@x.io"]
	delete(r.People, "root@x.io")
	delete(r.People, "user1@acme.io")
	delete(r.People, "User1@acme.io")
	again()
	if r.Err != nil || !acme() {
		t.Error("a directory naming no platform-admin is not whole; it must change nothing")
	}
	r.People["root@x.io"] = admin
	r.FailLedger = true
	again()
	if r.Err == nil || !acme() {
		t.Error("with the record unreadable, a suspension would erase who this job suspended")
	}
	r.FailLedger = false

	// Left Keycloak; and an organisation deleted.
	r.Orgs["globex"] = "deleting"
	again()
	if r.Err != nil || status("user1@acme.io") != "suspended" || status("user1@globex.io") != "suspended" || status("a._b__c@x.io") != "active" {
		t.Error("leaving Keycloak, or the organisation's deletion, must suspend whoever is in nothing else")
	}
	if r.policy("coder-workspaces-globex") != nil {
		t.Error("a deleted organisation's policy stays")
	}
	r.Orgs["globex"] = "True"
	again()
	if status("user1@globex.io") != "active" || status("user1@acme.io") != "suspended" {
		t.Error("the organisation is back and its admin is not")
	}
}

func TestACoderWorkspaceReachesItsOwnersOrganisations(t *testing.T) {
	r := coderScenario(t)
	r.Workspaces = append(r.Workspaces, map[string]any{"id": "ws-abc", "owner_id": "id-a-b-c", "transition": "start"})
	r.run()
	globex := "id-a-b-c,id-user1-" + fmt.Sprintf("%.3x", sha256.Sum256([]byte("user1@globex.io")))
	for name, want := range map[string]string{
		"coder-workspaces-acme":      "com.coder.user.id In id-a-b-c,id-user1,u-hand; com.coder.workspace.id In ws-abc",
		"coder-workspaces-globex":    "com.coder.user.id In " + globex + "; com.coder.workspace.id In ws-abc",
		"coder-workspaces-acme-corp": "com.coder.user.id In id-corp", // not acme's: a team group ends its organisation with a dot
		"coder-workspaces-adhar":     "com.coder.user.id In id-dev",
		"coder-staff-workspaces":     "com.coder.user.id In id-root",
	} {
		if got := r.selected(name); got != want {
			t.Errorf("%s selects\n%s\nwant\n%s", name, got, want)
		}
	}
	if r.policy("coder-workspaces-squat") != nil {
		t.Error("an organisation that is not ready (its name may have been another's) opened namespaces")
	}
	for _, s := range sliceOfMaps(r.policy("coder-workspaces-acme")["specs"]) {
		b, _ := json.Marshal(s["egress"])
		want := `[{"toEndpoints":[{"matchExpressions":[` +
			`{"key":"k8s:io.cilium.k8s.namespace.labels.adhar.io/tier","operator":"NotIn","values":["prod"]},` +
			`{"key":"k8s:io.cilium.k8s.namespace.labels.adhar.io/environment","operator":"NotIn","values":["prod"]}],` +
			`"matchLabels":{"k8s:io.cilium.k8s.namespace.labels.adhar.io/organisation":"acme","k8s:io.cilium.k8s.namespace.labels.adhar.io/plane":"workload"}}]}]`
		if string(b) != want {
			t.Errorf("acme's environments reach\n%s\nwant its own workload namespaces, production excepted:\n%s", b, want)
		}
	}
	if got := toString(nestedMap(r.policy("coder-workspaces-acme"), "metadata", "labels")["adhar.io/managed-by"]); got != "coder-access" {
		t.Errorf("managed-by %q: a policy without the label is never cleaned up", got)
	}
}

// The fence every environment is in, whoever owns it.
func TestCoderWorkspacesAreFenced(t *testing.T) {
	cnp := coderAccessDoc(t, "CiliumNetworkPolicy", "coder-workspaces")
	spec := nestedMap(cnp, "spec")
	if got := nestedMap(spec, "endpointSelector", "matchLabels"); len(got) != 1 || got["app.kubernetes.io/name"] != "coder-workspace" {
		t.Errorf("the fence selects %v", got)
	}
	if nestedMap(cnp, "metadata", "labels")["adhar.io/managed-by"] != nil {
		t.Error("the job deletes policies with its managed-by label; this one is Argo CD's")
	}
	in := sliceOfMaps(spec["ingress"])
	if len(in) != 1 || nestedMap(sliceOfMaps(in[0]["fromEndpoints"])[0], "matchLabels")["app.kubernetes.io/name"] != "coder" {
		t.Error("only Coder itself may connect to an environment")
	}
	var got []string
	for _, e := range sliceOfMaps(spec["egress"]) {
		if ents := toStrings(e["toEntities"]); len(ents) > 0 {
			got = append(got, strings.Join(ents, ","))
			continue
		}
		if cidrs := sliceOfMaps(e["toCIDRSet"]); len(cidrs) > 0 {
			got = append(got, fmt.Sprintf("%v except %s", cidrs[0]["cidr"], strings.Join(toStrings(cidrs[0]["except"]), " ")))
			continue
		}
		var ports, ends []string
		for _, p := range sliceOfMaps(e["toPorts"]) {
			for _, q := range sliceOfMaps(p["ports"]) {
				ports = append(ports, toString(q["port"]))
			}
		}
		for _, ep := range sliceOfMaps(e["toEndpoints"]) {
			l := nestedMap(ep, "matchLabels")
			if l["k8s:io.kubernetes.pod.namespace"] == nil {
				t.Errorf("%v names no namespace", l)
			}
			n := l["app.kubernetes.io/name"]
			for _, k := range []string{"app", "k8s-app", "gateway.networking.k8s.io/gateway-name"} {
				if n == nil {
					n = l[k]
				}
			}
			ends = append(ends, toString(n))
		}
		if len(ports) == 0 || len(ends) == 0 {
			t.Errorf("an egress rule without ports or endpoints opens everything: %v", e)
		}
		got = append(got, strings.Join(ends, "+")+" "+strings.Join(ports, ","))
	}
	want := []string{"kube-dns 53,53", "coder 8080", "gitea 3000,2222", "nexus 8081", "harbor+harbor 8443,8080", "keycloak 8080", "rustfs 9000", "kafka 9094", "rabbitmq 5672", "adhar-ai-gateway 8080",
		"kube-apiserver", "0.0.0.0/0 except 10.0.0.0/8 100.64.0.0/10 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("every environment reaches\n%s\nwant\n%s\nA service added here is open to every organisation's people: it must ask them who they are", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// What the templates stamp and mount.
	for _, f := range []string{"devcontainer-template.yaml", "templates-seed.yaml"} {
		s := readStackFile(t, "application/coder/manifests/"+f)
		for _, needle := range []string{`com.coder.user.id" `, `"app.kubernetes.io/name" `, `"coder-workspace"`, `nexus-login-${substr(sha256(lower(data.coder_workspace_owner.me.email)), 0, 20)}`, "NPM_CONFIG_GLOBALCONFIG"} {
			if !strings.Contains(s, needle) {
				t.Errorf("%s lacks %s", f, needle)
			}
		}
	}
	for _, f := range []string{"application/coder/values.yaml", "application/coder/manifests/install.yaml"} {
		if !regexp.MustCompile(`name: CODER_OIDC_ALLOW_SIGNUPS\n\s+value: "false"`).MatchString(readStackFile(t, f)) {
			t.Errorf("%s: anybody may register in Keycloak; signing in must not make a Coder account", f)
		}
	}
}

func TestCoderAccessJobMayTouchOnlyWhatItManages(t *testing.T) {
	var got []string
	for _, rule := range sliceOfMaps(coderAccessDoc(t, "Role", "coder-access")["rules"]) {
		got = append(got, strings.Join(toStrings(rule["resources"]), ",")+" "+strings.Join(toStrings(rule["resourceNames"]), ",")+" "+strings.Join(toStrings(rule["verbs"]), ","))
	}
	want := []string{"configmaps keycloak-directory get", "organisations  list", "ciliumnetworkpolicies  get,list,create,patch,delete", "configmaps coder-access-suspended get,patch", "configmaps  create"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Role coder-access grants\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if coderAccessDoc(t, "CronJob", "coder-access")["spec"].(map[string]any)["concurrencyPolicy"] != "Forbid" {
		t.Error("two overlapping runs would write over each other's record of suspensions")
	}
	if regexp.MustCompile(`(?m)^\s*set -[a-z]*x`).MatchString(toString(nestedMap(coderAccessDoc(t, "ConfigMap", "coder-access"), "data")["run.sh"])) {
		t.Error("run.sh must never trace: the owner's session token passes through it")
	}
}
