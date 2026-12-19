package adharplatform

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// Nexus Community keeps every repository in one list, and until 2026-12-19 every
// Keycloak user — anybody who registered — could read and OVERWRITE all of them.
// bootstrap.sh now gives each organisation repositories and accounts of its own.
// These tests run the REAL script against a small stand-in for the Nexus REST API
// and judge the result by what each account may do, not by the roles' spelling.
// The same script was run against sonatype/nexus3:3.86.5 the day it was written,
// with npm, Maven and pip as clients.

type fakeNexus struct {
	mu     sync.Mutex
	Users  map[string]map[string]any
	Pass   map[string]string
	Roles  map[string]map[string]any
	Repos  map[string]map[string]any // name -> {name, format, type, group}
	Caps   map[string]string         // capability id -> header
	Writes []string
	next   int
}

func newFakeNexus() *fakeNexus {
	n := &fakeNexus{Users: map[string]map[string]any{}, Pass: map[string]string{}, Roles: map[string]map[string]any{}, Repos: map[string]map[string]any{}, Caps: map[string]string{}}
	user := func(id, pass string, roles ...any) {
		n.Users[id] = map[string]any{"userId": id, "firstName": id, "lastName": id, "emailAddress": id + "@x", "status": "active", "roles": roles}
		n.Pass[id] = pass
	}
	user("admin", "admin123", "nx-admin")
	user("anonymous", "", "nx-anonymous")
	for _, r := range [][3]string{{"maven-public", "maven2", "group"}, {"maven-central", "maven2", "proxy"}, {"maven-releases", "maven2", "hosted"}, {"nuget.org-proxy", "nuget", "proxy"}, {"nuget-hosted", "nuget", "hosted"}} {
		n.Repos[r[0]] = map[string]any{"name": r[0], "format": r[1], "type": r[2]}
	}
	// What every cluster before this change trusted.
	n.Caps["old"] = "X-Forwarded-Preferred-Username"
	return n
}

func (n *fakeNexus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	var j map[string]any
	_ = json.Unmarshal(body, &j)
	reply := func(code int, v any) {
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	user, pass, sent := r.BasicAuth()
	authed := sent && n.Users[user] != nil && n.Users[user]["status"] == "active" && n.Pass[user] == pass
	if sent && !authed {
		reply(401, nil)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/service/rest/v1")
	if p == "/status/writable" {
		reply(200, nil)
		return
	}
	if p == "/repositories" && r.Method == http.MethodGet {
		out := []any{}
		for _, v := range n.Repos {
			out = append(out, v)
		}
		reply(200, out)
		return
	}
	if !authed || !n.admin(user) {
		reply(403, nil)
		return
	}
	if r.Method != http.MethodGet && !strings.Contains(string(body), `"method":"read"`) {
		n.Writes = append(n.Writes, r.Method+" "+p)
	}
	seg := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/service/extdirect":
		data, _ := j["data"].([]any)
		switch j["method"] {
		case "read":
			out := []any{}
			for id, h := range n.Caps {
				out = append(out, map[string]any{"id": id, "typeId": "rutauth", "properties": map[string]any{"httpHeader": h}})
			}
			reply(200, map[string]any{"result": map[string]any{"success": true, "data": out}})
		case "remove":
			delete(n.Caps, fmt.Sprint(data[0]))
			reply(200, map[string]any{"result": map[string]any{"success": true}})
		case "create":
			n.next++
			n.Caps[fmt.Sprint("cap", n.next)] = fmt.Sprint(dig(data[0].(map[string]any), "properties", "httpHeader"))
			reply(200, map[string]any{"result": map[string]any{"success": true}})
		}
	case p == "/system/eula":
		reply(200, map[string]any{"accepted": true})
	case p == "/security/users" && r.Method == http.MethodGet:
		out := []any{}
		for id, u := range n.Users {
			if want := r.URL.Query().Get("userId"); want == "" || strings.HasPrefix(id, want) {
				out = append(out, u)
			}
		}
		reply(200, out)
	case p == "/security/users":
		id := fmt.Sprint(j["userId"])
		if n.Users[id] != nil {
			reply(400, nil)
			return
		}
		n.Pass[id] = fmt.Sprint(j["password"])
		delete(j, "password")
		n.Users[id] = j
		reply(200, j)
	case len(seg) == 4 && seg[3] == "change-password":
		n.Pass[seg[2]] = string(body)
		reply(204, nil)
	case len(seg) == 3 && seg[0] == "security" && seg[1] == "users":
		if n.Users[seg[2]] == nil {
			reply(404, nil)
			return
		}
		n.Users[seg[2]] = j
		reply(204, nil)
	case p == "/security/roles":
		n.Roles[fmt.Sprint(j["id"])] = j
		reply(200, j)
	case len(seg) == 3 && seg[0] == "security" && seg[1] == "roles":
		if n.Roles[seg[2]] == nil {
			reply(404, nil)
			return
		}
		if r.Method == http.MethodPut {
			n.Roles[seg[2]] = j
			reply(204, nil)
			return
		}
		reply(200, n.Roles[seg[2]])
	case len(seg) == 3 && seg[0] == "repositories" && r.Method == http.MethodPost:
		name := fmt.Sprint(j["name"])
		if n.Repos[name] != nil {
			reply(400, nil)
			return
		}
		format := seg[1]
		if format == "maven" {
			format = "maven2"
		}
		j["format"], j["type"] = format, seg[2]
		n.Repos[name] = j
		reply(201, nil)
	case len(seg) == 4 && seg[0] == "repositories":
		cur := n.Repos[seg[3]]
		if cur == nil {
			reply(404, nil)
			return
		}
		if r.Method == http.MethodPut {
			j["format"], j["type"] = cur["format"], cur["type"]
			n.Repos[seg[3]] = j
			reply(204, nil)
			return
		}
		reply(200, cur)
	case len(seg) == 2 && seg[0] == "repositories":
		if n.Repos[seg[1]] == nil {
			reply(404, nil)
			return
		}
		reply(200, n.Repos[seg[1]])
	default:
		reply(200, map[string]any{})
	}
}

func (n *fakeNexus) roleSet(user string) map[string]bool {
	seen := map[string]bool{}
	var walk func(ids []any)
	walk = func(ids []any) {
		for _, raw := range ids {
			id := fmt.Sprint(raw)
			if seen[id] {
				continue
			}
			seen[id] = true
			if r := n.Roles[id]; r != nil {
				sub, _ := r["roles"].([]any)
				walk(sub)
			}
		}
	}
	if u := n.Users[user]; u != nil && u["status"] == "active" {
		ids, _ := u["roles"].([]any)
		walk(ids)
	}
	return seen
}

func (n *fakeNexus) admin(user string) bool { return n.roleSet(user)["nx-admin"] }

// may reports whether user holds action on repository name, as Nexus evaluates it.
func (n *fakeNexus) may(user, action, name string) bool {
	roles := n.roleSet(user)
	if roles["nx-admin"] {
		return true
	}
	if roles["nx-anonymous"] && (action == "read" || action == "browse") {
		return true // the built-in role reads every repository
	}
	want := fmt.Sprintf("nx-repository-view-%s-%s-%s", n.Repos[name]["format"], name, action)
	for id := range roles {
		if r := n.Roles[id]; r != nil {
			for _, p := range toStrings(r["privileges"]) {
				if p == want {
					return true
				}
			}
		}
	}
	return false
}

type nexusRun struct {
	t       *testing.T
	nx      *fakeNexus
	url     string
	dir     string
	script  string
	bash    string
	Out     string
	Err     error
	Orgs    map[string]string // name -> CredentialsReady
	OrgsErr string
	People  map[string][]string
	Header  string
}

func newNexusRun(t *testing.T) *nexusRun {
	t.Helper()
	for _, tool := range []string{"jq", "curl", "base64"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on PATH; bootstrap.sh needs it", tool)
		}
	}
	r := &nexusRun{t: t, nx: newFakeNexus(), dir: t.TempDir(), bash: modernBash(t), Header: "X-Adhar-Sso-Abc123"}
	srv := httptest.NewServer(r.nx)
	t.Cleanup(srv.Close)
	r.url = srv.URL
	for _, d := range []string{"bin", "tmp", "secrets"} {
		if err := os.MkdirAll(filepath.Join(r.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var cm map[string]any
	for _, d := range nexusConfigDocs(t) {
		if dig(d, "metadata", "name") == "nexus-bootstrap-script" {
			cm = d
		}
	}
	r.script = filepath.Join(r.dir, "bootstrap.sh")
	body := strings.ReplaceAll(nexusBootstrapScript(t, cm), "/tmp/", filepath.Join(r.dir, "tmp")+"/")
	if err := os.WriteFile(r.script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// `create secret generic` keeps its arguments as a JSON object, files read in.
	stub := `#!` + r.bash + `
set -euo pipefail
D="` + r.dir + `"; args="$*"
case "$args" in
  *"get secret "*) n=$(sed 's/.*get secret \([^ ]*\).*/\1/' <<<"$args"); k=$(sed 's/.*{.data.\([^}]*\)}.*/\1/' <<<"$args")
    [ -f "$D/secrets/$n.json" ] || exit 1; jq -r --arg k "$k" '.data[$k]//empty' "$D/secrets/$n.json" ;;
  *"get secrets -l adhar.io/nexus-login=true -o name"*)
    for f in "$D"/secrets/*.json; do jq -r 'select(.metadata.labels["adhar.io/nexus-login"]=="true")|"secret/"+.metadata.name' "$f"; done ;;
  *"delete secret/"*) n="${args##*delete secret/}"; rm "$D/secrets/${n%% *}.json" ;;
  *"get organisations.platform.adhar.io"*) if [ -s "$D/orgs.err" ]; then cat "$D/orgs.err" >&2; exit 1; fi; cat "$D/orgs.json" ;;
  *"get configmap keycloak-directory"*) cat "$D/users.json" ;;
  "create secret generic "*) data='{}'
    for a in "$@"; do case "$a" in
      --from-literal=*) kv="${a#--from-literal=}"; data=$(jq -c --arg k "${kv%%=*}" --arg v "${kv#*=}" '.[$k]=($v|@base64)' <<<"$data") ;;
      --from-file=*=*) kv="${a#--from-file=}"; data=$(jq -c --arg k "${kv%%=*}" --rawfile v "${kv#*=}" '.[$k]=($v|@base64)' <<<"$data") ;;
      --from-file=*) for f in "${a#--from-file=}"/*; do data=$(jq -c --arg k "$(basename "$f")" --rawfile v "$f" '.[$k]=($v|@base64)' <<<"$data"); done ;;
    esac; done
    jq -nc --arg n "$4" --argjson d "$data" '{metadata:{name:$n},data:$d}' ;;
  *"apply -f -") cat > "$D/in"; cp "$D/in" "$D/secrets/$(jq -r .metadata.name "$D/in").json" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(r.dir, "bin", "kubectl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *nexusRun) run() {
	r.t.Helper()
	write := func(name string, v any) {
		b, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(r.dir, name), b, 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	items := []any{}
	for name, ready := range r.Orgs {
		items = append(items, map[string]any{"metadata": map[string]any{"name": name}, "spec": map[string]any{"parameters": map[string]any{"name": name}},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "CredentialsReady", "status": ready}}}})
	}
	write("orgs.json", map[string]any{"items": items})
	users := []any{}
	for name, groups := range r.People {
		users = append(users, map[string]any{"id": "id-" + name, "username": name, "email": name, "firstName": "F", "lastName": "L", "groups": groups})
	}
	write("users.json", users)
	_ = os.WriteFile(filepath.Join(r.dir, "orgs.err"), []byte(r.OrgsErr), 0o600)
	header := filepath.Join("secrets", "nexus-sso-header.json")
	if r.Header == "" {
		_ = os.Remove(filepath.Join(r.dir, header))
	} else {
		write(header, map[string]any{"data": map[string]any{"header": base64.StdEncoding.EncodeToString([]byte(r.Header))}})
	}
	r.nx.mu.Lock()
	r.nx.Writes = nil
	r.nx.mu.Unlock()
	cmd := exec.Command(r.bash, r.script)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(r.dir, "bin")+":"+os.Getenv("PATH"), "NEXUS="+r.url, "NAMESPACE=adhar-system", "NEXUS_ADMIN_PASSWORD=", "NEXUS_SECRET_KEY_ID=")
	out, err := cmd.CombinedOutput()
	r.Out, r.Err = string(out), err
	// The header's name is what opens Nexus as anybody, and logs go to Loki.
	if r.Header != "" && strings.Contains(r.Out, r.Header) {
		r.t.Error("the SSO header's name is in the log")
	}
}

func (r *nexusRun) secret(name, key string) string {
	b, err := os.ReadFile(filepath.Join(r.dir, "secrets", name+".json"))
	if err != nil {
		return ""
	}
	var s map[string]any
	_ = json.Unmarshal(b, &s)
	v, _ := base64.StdEncoding.DecodeString(toString(dig(s, "data", key)))
	return string(v)
}

func nexusScenario(t *testing.T) *nexusRun {
	r := newNexusRun(t)
	r.Orgs = map[string]string{"adhar": "True", "acme": "True", "acme-corp": "True", "squat": "False"}
	r.People = map[string][]string{
		"pa@x.io": {"platform-admin"}, "dev@x.io": {"platform-developer"}, "view@x.io": {"platform-viewer", "org-adhar"}, "own@x.io": {"ws-team-adhar.platform"},
		"boss@acme.io": {"/org-acme-admin"}, "eng@acme.io": {"org-acme", "ws-team-acme.web"}, "read@acme.io": {"org-acme"},
		"corp@corp.io": {"org-acme-corp", "ws-team-acme-corp.web"}, "nobody@x.io": {}, "squat@x.io": {"org-squat-admin"},
	}
	r.run()
	if r.Err != nil {
		t.Fatalf("bootstrap.sh failed: %v\n%s", r.Err, r.Out)
	}
	return r
}

func TestEachOrganisationSeesOnlyItsOwnPackages(t *testing.T) {
	r := nexusScenario(t)
	n := r.nx
	// Per account: what it may do in acme's hosted repository and in the shared one.
	for _, c := range []struct{ user, acme, shared string }{
		{"pa@x.io", "read add delete", "read add delete"},
		{"dev@x.io", "", "read add"},
		{"own@x.io", "", "read add"},
		{"view@x.io", "", "read"},
		{"boss@acme.io", "read add delete", "read"},
		{"eng@acme.io", "read add", "read"},
		{"read@acme.io", "read", "read"},
		{"corp@corp.io", "", "read"},
		{"nobody@x.io", "", "read"},
		{"squat@x.io", "", "read"},
		{"anonymous", "", "read"},
		{"ci-acme", "read", "read"},
		{"publish-acme", "read add", "read"},
		{"ci-acme-corp", "", "read"},
		{"publish-acme-corp", "", "read"},
	} {
		if n.Users[c.user] == nil {
			t.Errorf("no account %s", c.user)
			continue
		}
		for repo, want := range map[string]string{"acme.maven-hosted": c.acme, "maven-hosted": c.shared} {
			var got []string
			for _, a := range []string{"read", "add", "delete"} {
				if n.may(c.user, a, repo) {
					got = append(got, a)
				}
			}
			if strings.Join(got, " ") != want {
				t.Errorf("%s may %v in %s, want %q", c.user, got, repo, want)
			}
		}
	}
	if !n.may("anonymous", "read", "nuget.org-proxy") || !n.may("anonymous", "read", "maven-public") {
		t.Error("the shared repositories are every build's, Nexus's own nuget.org-proxy (the one shared name with a dot) included")
	}
	for repo := range n.Repos {
		if strings.HasPrefix(repo, "squat.") || strings.HasPrefix(repo, "adhar.") {
			t.Errorf("repository %s exists: squat is refused (its name was another organisation's), and the platform's are the shared ones", repo)
		}
	}
	for org, want := range map[string]map[string]string{"acme": {
		"maven": "acme.maven-hosted maven-public", "npm": "acme.npm-hosted npm-hosted npm-registry", "pypi": "acme.pypi-hosted pypi-hosted pypi-proxy"}} {
		for f, members := range want {
			if got := strings.Join(toStrings(dig(n.Repos[org+"."+f+"-public"], "group", "memberNames")), " "); got != members {
				t.Errorf("%s.%s-public serves %q, want %q", org, f, got, members)
			}
		}
	}
	// What a build mounts: the reader's own files, pointing at the group.
	for file, wants := range map[string][]string{
		"npmrc":        {"@acme:registry=" + r.url + "/repository/acme.npm-public/\n", "/repository/acme.npm-public/:_auth="},
		"settings.xml": {"<username>ci-acme</username>", "<mirrorOf>*</mirrorOf><url>" + r.url + "/repository/acme.maven-public/</url>", "maven-default-http-blocker"},
		"pip.conf":     {"/repository/acme.pypi-public/simple/", "trusted-host = " + strings.TrimPrefix(r.url, "http://")},
	} {
		got := r.secret("app-ci-acme-nexus", file)
		for _, w := range wants {
			if !strings.Contains(got, w) {
				t.Errorf("app-ci-acme-nexus/%s lacks %q:\n%s", file, w, got)
			}
		}
	}
	if r.secret("app-ci-acme-nexus", "username") != "ci-acme" || r.secret("tenant-acme-packages", "username") != "publish-acme" {
		t.Error("a build must get the reader (a pull request's scripts are unreviewed) and only the organisation's store the publisher")
	}
	for _, u := range []string{"ci-acme", "publish-acme"} {
		if strings.Contains(r.Out, n.Pass[u]) {
			t.Errorf("%s's password is in the log", u)
		}
	}
}

// A member's cloud environment mounts a login of their own (Secret
// nexus-login-<sha>), so `@<org>/…` resolves in a terminal as it does in CI.
func TestAMemberGetsTheirOwnNexusLoginForTheirEnvironments(t *testing.T) {
	r := nexusScenario(t)
	name := func(email string) string { return fmt.Sprintf("nexus-login-%.10x", sha256.Sum256([]byte(email))) }
	for _, u := range []string{"pa@x.io", "dev@x.io", "view@x.io", "own@x.io", "nobody@x.io", "squat@x.io"} {
		if r.secret(name(u), "password") != "" {
			t.Errorf("%s has a login in the cluster: only a tenant organisation's members need one, and an administrator's must never reach a workspace", u)
		}
	}
	login := name("eng@acme.io")
	pw := r.secret(login, "password")
	if pw == "" || pw != r.nx.Pass["eng@acme.io"] || r.secret(login, "username") != "eng@acme.io" {
		t.Fatalf("Secret %s does not open eng@acme.io's account", login)
	}
	if strings.Contains(r.Out, pw) {
		t.Error("a person's password is in the log")
	}
	for file, wants := range map[string][]string{
		"npmrc":        {"@acme:registry=" + r.url + "/repository/acme.npm-public/\n"},
		"settings.xml": {"<mirrorOf>*,!acme</mirrorOf>", "<id>acme</id><url>" + r.url + "/repository/acme.maven-hosted/</url>", "<username>eng@acme.io</username>", "adhar-platform-managed"},
		"pip.conf":     {"index-url = http://eng%40acme.io:" + pw + "@", "/repository/acme.pypi-public/simple/", "adhar-platform-managed"},
	} {
		for _, w := range wants {
			if !strings.Contains(r.secret(login, file), w) {
				t.Errorf("%s lacks %q:\n%s", file, w, r.secret(login, file))
			}
		}
	}

	r.People["eng@acme.io"] = []string{"org-acme", "org-acme-corp"}
	delete(r.People, "read@acme.io")
	r.People["corp@corp.io"] = nil
	r.run()
	if r.Err != nil {
		t.Fatal(r.Err, r.Out)
	}
	if got := r.secret(login, "npmrc"); !strings.Contains(got, "@acme:registry") || !strings.Contains(got, "@acme-corp:registry") || r.secret(login, "password") != pw {
		t.Errorf("a second organisation must be added to the same login:\n%s", got)
	}
	if got := r.secret(login, "pip.conf"); strings.Count(got, "\nindex-url") != 1 || !strings.Contains(got, "\nextra-index-url") {
		t.Errorf("pip reads one index-url and extra ones:\n%s", got)
	}
	for _, u := range []string{"read@acme.io", "corp@corp.io"} {
		if r.secret(name(u), "password") != "" {
			t.Errorf("%s is no member any more and keeps a login Secret", u)
		}
	}
}

func TestARepeatedNexusRunWritesNothing(t *testing.T) {
	r := nexusScenario(t)
	r.run()
	if r.Err != nil {
		t.Fatal(r.Err, r.Out)
	}
	// Nexus restarts a repository and drops its permission cache on every write, and
	// this runs every ten minutes. These four were always repeated (they answer
	// "exists" or store one account's own roles).
	var writes []string
	for _, w := range r.nx.Writes {
		if strings.HasPrefix(w, "POST /repositories/") || w == "PUT /security/realms/active" || w == "PUT /security/users/adhar-automation" {
			continue
		}
		writes = append(writes, w)
	}
	if len(writes) > 0 {
		sort.Strings(writes)
		t.Errorf("a second run with nothing changed wrote %v", writes)
	}
	// A Repository object's own package repository joins the group on the next run.
	r.nx.Repos["acme.shop-npm"] = map[string]any{"name": "acme.shop-npm", "format": "npm", "type": "hosted"}
	r.run()
	if got := strings.Join(toStrings(dig(r.nx.Repos["acme.npm-public"], "group", "memberNames")), " "); got != "acme.npm-hosted acme.shop-npm npm-hosted npm-registry" {
		t.Errorf("acme.npm-public serves %q", got)
	}
	if !r.nx.may("eng@acme.io", "add", "acme.shop-npm") || r.nx.may("corp@corp.io", "read", "acme.shop-npm") || r.nx.may("dev@x.io", "read", "acme.shop-npm") {
		t.Error("a new repository of the organisation's is not its members' alone")
	}
}

func TestNexusAccessEndsWithTheMembershipAndTheOrganisation(t *testing.T) {
	r := nexusScenario(t)
	r.nx.Users["manual"] = map[string]any{"userId": "manual", "firstName": "m", "lastName": "m", "emailAddress": "m@x", "status": "active", "roles": []any{"nx-admin"}}
	status := func(u string) string { return fmt.Sprint(r.nx.Users[u]["status"]) }

	// Not knowing the organisations is not "there are none".
	r.OrgsErr = `Error from server (Forbidden): organisations.platform.adhar.io is forbidden`
	r.run()
	if r.Err == nil || !r.nx.may("eng@acme.io", "add", "acme.maven-hosted") {
		t.Errorf("with the organisations unreadable the run must fail (%v) and take nobody's access", r.Err)
	}
	// Discovery missing the kind once reads like a cluster with no control plane.
	r.OrgsErr = `error: the server doesn't have a resource type "organisations"`
	r.run()
	if r.Err == nil || status("ci-acme") != "active" || !r.nx.may("eng@acme.io", "add", "acme.maven-hosted") {
		t.Errorf("the Organisation kind missing for a moment must fail the run (%v) and close nobody", r.Err)
	}
	r.OrgsErr = ""

	// A directory that names no platform admin is not whole; it closes no account.
	admins := r.People["pa@x.io"]
	delete(r.People, "pa@x.io")
	delete(r.People, "read@acme.io")
	r.run()
	if r.Err != nil || status("read@acme.io") != "active" {
		t.Errorf("a partial directory closed an account (%v)", r.Err)
	}
	r.People["pa@x.io"] = admins
	r.People["eng@acme.io"] = []string{"org-acme"}
	delete(r.Orgs, "acme-corp")
	r.run()
	if r.Err != nil {
		t.Fatal(r.Err, r.Out)
	}
	if status("read@acme.io") != "disabled" {
		t.Error("somebody who left Keycloak keeps a working account; an API key they made would still open it")
	}
	if status("manual") != "active" || status("admin") != "active" || status("adhar-automation") != "active" {
		t.Error("an account this script does not manage was closed")
	}
	if r.nx.may("eng@acme.io", "add", "acme.maven-hosted") || !r.nx.may("eng@acme.io", "read", "acme.maven-hosted") {
		t.Error("leaving the team did not take the right to publish, and only that")
	}
	for _, u := range []string{"ci-acme-corp", "publish-acme-corp"} {
		if status(u) != "disabled" {
			t.Errorf("%s still works after its organisation was deleted", u)
		}
	}
	if r.nx.may("corp@corp.io", "read", "acme-corp.maven-hosted") || r.nx.Repos["acme-corp.maven-hosted"] == nil {
		t.Error("a deleted organisation's packages must stay, closed to its former members")
	}

	// A password that opens nothing any more (a restored volume, a hand edit).
	for _, u := range []string{"ci-acme", "eng@acme.io"} {
		r.nx.Pass[u] = "changed-behind-our-back"
	}
	r.run()
	if pw := r.secret("app-ci-acme-nexus", "password"); pw == "" || pw != r.nx.Pass["ci-acme"] {
		t.Error("the builds' Secret does not open ci-acme: every build of the organisation fails for good")
	}
	if pw := r.secret(fmt.Sprintf("nexus-login-%.10x", sha256.Sum256([]byte("eng@acme.io"))), "password"); pw == "" || pw != r.nx.Pass["eng@acme.io"] {
		t.Error("a person's login Secret does not open their account")
	}

	// The same organisation back: its Secrets work again.
	r.Orgs["acme-corp"] = "True"
	r.run()
	if pw := r.secret("tenant-acme-corp-packages", "password"); pw == "" || pw != r.nx.Pass["publish-acme-corp"] || status("publish-acme-corp") != "active" {
		t.Error("Secret tenant-acme-corp-packages does not open publish-acme-corp")
	}
}

// Nexus believes the header, whoever sends it, and its port is open to every build.
func TestNexusTrustsOnlyTheClustersOwnHeader(t *testing.T) {
	r := nexusScenario(t)
	headers := func() []string {
		out := []string{}
		for _, h := range r.nx.Caps {
			out = append(out, h)
		}
		return out
	}
	if got := headers(); len(got) != 1 || got[0] != r.Header {
		t.Errorf("Nexus trusts %v; only this cluster's own header may name a user", got)
	}
	if strings.Contains(r.Out, r.Header) {
		t.Error("the header's name is in the log; it is as good as the admin password")
	}
	r.Header = ""
	r.run()
	if got := headers(); len(got) != 0 {
		t.Errorf("with the header unknown Nexus still trusts %v", got)
	}

	// The proxy's half.
	sso := readStackFile(t, "application/nexus/manifests/dashboard-sso.yaml")
	docs := docsOf(t, "application/nexus/manifests/dashboard-sso.yaml")
	pod := dig(findDoc(t, docs, "Deployment", "nexus-oauth2-proxy"), "spec", "template", "spec").(map[string]any)
	byName := map[string]map[string]any{}
	for _, raw := range toSlice(pod["containers"]) {
		c := raw.(map[string]any)
		byName[toString(c["name"])] = c
	}
	args := strings.Join(toStrings(byName["oauth2-proxy"]["args"]), "\n")
	if !strings.Contains(args, "--upstream=http://127.0.0.1:8082") || strings.Count(args, "--upstream") != 1 {
		t.Error("oauth2-proxy does not go through the identity container, so Nexus never learns who signed in")
	}
	if strings.Contains(args, "skip-auth") {
		t.Error("a path past the sign-in would let a browser name its own user")
	}
	conf := toString(dig(findDoc(t, docs, "ConfigMap", "nexus-sso-identity"), "data", "default.conf.template"))
	for _, w := range []string{"listen 127.0.0.1:8082;", `proxy_set_header X-Forwarded-Preferred-Username "";`, "proxy_set_header ${NEXUS_SSO_HEADER} $http_x_forwarded_preferred_username;"} {
		if !strings.Contains(conf, w) {
			t.Errorf("the identity container lacks %q", w)
		}
	}
	if strings.Count(conf, "listen ") != 1 {
		t.Error("the identity container listens elsewhere too; whoever reaches it is believed")
	}
	env := toSlice(byName["identity"]["env"])[0].(map[string]any)
	if dig(env, "valueFrom", "secretKeyRef", "name") != "nexus-sso-header" || dig(env, "valueFrom", "secretKeyRef", "optional") != nil {
		t.Error("the identity container must not start without the header's name")
	}
	if strings.Contains(sso, "X-Adhar-Sso-") {
		t.Error("the header's name is written in the manifest")
	}
	es := findDoc(t, docsOf(t, "application/nexus/manifests/sso-header.yaml"), "ExternalSecret", "nexus-sso-header")
	if dig(es, "spec", "refreshPolicy") != "CreatedOnce" {
		t.Error("a header that changes on refresh locks everybody out until both sides restart")
	}
	if l := fmt.Sprint(dig(findDoc(t, docsOf(t, "application/nexus/manifests/sso-header.yaml"), "Password", "nexus-sso-header"), "spec", "length")); l != "40" {
		t.Errorf("the header's name has %s random characters, want 40", l)
	}
}

// build, test and e2e resolve an organisation's packages from the files its Secret
// carries, and a repository of the platform's gets none of them.
func TestATenantsBuildResolvesItsOwnPackages(t *testing.T) {
	bash := modernBash(t)
	task := supplyChainTask(t, "60-build-pipelines.yaml", "buildpacks-build")
	script := task.step(t, "prepare").Script
	defaults := map[string]string{}
	for _, p := range task.Spec.Params {
		defaults["params."+p.Name] = fmt.Sprint(p.Default)
	}
	if d := task.paramDefault("nexus-client-secret"); d != "app-ci-no-nexus-client" {
		t.Errorf("the client files default to Secret %q; a name that exists would be mounted beside the platform's builds", d)
	}
	for _, tenant := range []bool{true, false} {
		src, platform, client := t.TempDir(), t.TempDir(), t.TempDir()
		writeFiles(t, src, map[string]string{"package.json": "{}", "pom.xml": "<project/>", "requirements.txt": "six\n"})
		if tenant {
			writeFiles(t, client, map[string]string{"npmrc": "@acme:registry=http://n/acme.npm-public/\n", "settings.xml": "<settings>acme</settings>", "pip.conf": "[global]\n"})
		}
		vars := map[string]string{"workspaces.source.path": src}
		for k, v := range defaults {
			vars[k] = v
		}
		s := substitute(script, vars, t.TempDir(), platform, "/nonexistent-cnb")
		s = strings.ReplaceAll(strings.ReplaceAll(s, "/nexus-client", client), "chown ", ": chown ")
		cmd := exec.Command(bash, "-c", "export NEXUS_NPM=http://n/npm-hosted/ NEXUS_MAVEN_PUBLIC=http://n/maven-public/ NEXUS_USER=ci-acme NEXUS_PASS=p\nsed() { if [ \"$1\" = -i ]; then shift; command sed -i.bak \"$@\"; else command sed \"$@\"; fi; }\n"+s)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("prepare failed: %v\n%s", err, out)
		}
		read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
		npmrc, mvn, pip := read(platform+"/npmrc"), read(platform+".build-app/settings-adhar.xml"), read(platform+"/env/PIP_CONFIG_FILE")
		if !strings.Contains(npmrc, "n/npm-hosted/:_auth=") || read(platform+"/env/NPM_CONFIG_USERCONFIG") == "" {
			t.Errorf("tenant=%v: the shared npm registry's login is gone:\n%s", tenant, npmrc)
		}
		if strings.Contains(npmrc, "@acme:registry=") != tenant || (mvn == "<settings>acme</settings>") != tenant || (pip != "") != tenant {
			t.Errorf("tenant=%v: npmrc %q, settings %q, pip %q", tenant, npmrc, mvn, pip)
		}
		if strings.Contains(read(platform+".build-app/.npmrc"), "_auth") {
			t.Error("a login was written into the source tree, and from there into an image layer")
		}
	}
	// test and e2e use the same files, from the same parameter.
	for _, name := range []string{"test-auto", "e2e-playwright"} {
		spec := sgDig(findDoc(t, docsOf(t, supplyChain+"72-app-ci-stages.yaml"), "Task", name), "spec")
		b, _ := json.Marshal(spec)
		for _, w := range []string{`"secretName":"$(params.nexus-client-secret)"`, `"optional":true`, `"mountPath":"/nexus-client"`, `{"name":"NPM_CONFIG_USERCONFIG","value":"/nexus-client/npmrc"}`} {
			if !strings.Contains(string(b), w) {
				t.Errorf("Task %s lacks %s", name, w)
			}
		}
	}
	tests := supplyChainTask(t, "72-app-ci-stages.yaml", "test-auto").step(t, "maven").Script
	if !strings.Contains(tests, `[ ! -f /nexus-client/settings.xml ] || S="-s /nexus-client/settings.xml"`) {
		t.Error("a tenant's Maven tests do not use its settings.xml")
	}
	pipeline := findDoc(t, docsOf(t, supplyChain+"70-app-ci.yaml"), "Pipeline", "app-ci")
	passed := 0
	for _, raw := range sgList(sgDig(pipeline, "spec", "tasks")) {
		if taskParams(raw.(map[string]any))["nexus-client-secret"] == "$(params.nexus-client-secret)" {
			passed++
		}
	}
	if passed != 3 {
		t.Errorf("the Pipeline hands the client files to %d tasks, want build, test and e2e", passed)
	}
}

func TestARepositorysPackagesCarryTheOrganisationsName(t *testing.T) {
	render := func(params string) (script string, env map[string]string, docs []map[string]any) {
		docs = renderRepository(t, params, nil)
		_, job := repositoryJobObject(t, docs)
		c := firstContainer(t, job)
		return strings.Join(toStrings(c["args"]), "\n"), envOf(c), docs
	}
	script, env, docs := render("    organisation: acme\n    packages: {enabled: true, formats: [npm, maven2, docker]}\n")
	if env["PACKAGES"] != "acme.payments-api" {
		t.Errorf("PACKAGES=%q; without the organisation's prefix everybody reads the repository", env["PACKAGES"])
	}
	for _, w := range []string{"/repositories/maven/hosted", `"maven":{"versionPolicy"`, "/repositories/docker/hosted", `"docker":{"v1Enabled"`} {
		if !strings.Contains(script, w) {
			t.Errorf("the script lacks %q: Nexus 3.86.5 answers 404 to /repositories/maven2/hosted and 400 to a maven or docker repository without its section", w)
		}
	}
	if strings.Contains(script, "201|400)") {
		t.Error("a refused repository counts as created")
	}
	if got := strings.Join(toStrings(dig(docOfKind(docs, "Repository"), "status", "packageRepositories")), " "); !strings.Contains(got, "/repository/acme.payments-api-npm/") {
		t.Errorf("status.packageRepositories = %q", got)
	}
	var creds map[string]any
	for _, d := range docs {
		if d["kind"] == "ExternalSecret" && dig(d, "metadata", "name") == "payments-api-repository-packages" {
			creds = d
		}
	}
	if creds == nil || dig(creds, "spec", "secretStoreRef", "name") != "tenant-acme" || sgDig(creds, "spec", "dataFrom", 0, "extract", "key") != "tenant-acme-packages" {
		t.Errorf("the team cannot publish to the repository it asked for: %v", creds)
	}
	if _, env, docs := render("    organisation: adhar\n    name: my.app\n    packages: {enabled: true, formats: [npm]}\n"); env["PACKAGES"] != "my-app" {
		t.Errorf("the platform's repository is named %q; a dot would hide it from everybody (%d docs)", env["PACKAGES"], len(docs))
	}
}
