package adharplatform

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A pushed commit that never became an app-ci run is built anyway.
//
// app-ci starts from ONE Gitea delivery per push: Gitea does not retry, and
// el-app-ci answers 202 before it runs its triggers, so a delivery that dies
// at the interceptor is recorded as a success. On GCP (2026-12-04) three of
// four scaffolded Applications were never built that way, and nothing noticed.
// application/adhar-supply-chain/manifests/76-app-ci-catchup.yaml re-delivers
// such a HEAD through the listener; these tests drive its script against a
// fake Gitea, a fake listener and a stub kubectl, and pin the manifest.

const (
	catchupManifest = "application/adhar-supply-chain/manifests/76-app-ci-catchup.yaml"
	appCIManifest   = "application/adhar-supply-chain/manifests/70-app-ci.yaml"
	catchupLedger   = "app-ci-catchup-ledger"
	catchupUser     = "gitea_admin"
	catchupPass     = "not-a-real-password"
	catchupNow      = "2026-12-04T19:30:00Z"
)

var catchupNowT, _ = time.Parse(time.RFC3339, catchupNow)

func catchupDocs(t *testing.T) []k8sDoc { t.Helper(); return docsOf(t, catchupManifest) }

func catchupConfigMap(t *testing.T) k8sDoc {
	t.Helper()
	var found []k8sDoc
	for _, d := range catchupDocs(t) {
		if d["kind"] == "ConfigMap" {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: want exactly one ConfigMap (the script), found %d", catchupManifest, len(found))
	}
	return found[0]
}

func catchupScript(t *testing.T) string {
	t.Helper()
	s, _ := sgDig(catchupConfigMap(t), "data", "catchup.py").(string)
	if s == "" {
		t.Fatal("the catch-up ConfigMap carries no catchup.py")
	}
	// docsOf splits on "\n---", which takes the block scalar's final newline
	// with it; the API server stores the script with it.
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s
}

// num reads a YAML number whichever Go type the decoder chose.
func num(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// ── the world the script sees ──────────────────────────────────────────────

type catchupRepo struct {
	org, name, sha, message string
	committed, updated      time.Duration // ago
	empty, noMain           bool
	parents                 []string
}

type catchupHook struct {
	url      string // "" = the listener
	active   bool
	events   []string
	branches string
}

type catchupWorld struct {
	orgs  []string
	hooks map[string][]catchupHook
	repos []catchupRepo
	runs  []obj
}

func appHook() catchupHook {
	return catchupHook{active: true, events: []string{"push", "pull_request"}}
}

// lost is a HEAD pushed ago and committed just before, in org adhar.
func lost(name string, ago time.Duration) catchupRepo {
	return catchupRepo{org: "adhar", name: name, sha: shaOf(name), message: "feat: " + name,
		committed: ago + 10*time.Second, updated: ago, parents: []string{shaOf(name + "^")}}
}

func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:20])
}

func appCIRun(repo, revision, reason string, labels map[string]string) obj {
	l := obj{"tekton.dev/pipeline": "app-ci", "adhar.io/app": repo}
	for k, v := range labels {
		l[k] = v
	}
	status := obj{"conditions": []obj{{"type": "Succeeded", "status": map[string]string{
		"Succeeded": "True", "Failed": "False", "Running": "Unknown"}[reason], "reason": reason}}}
	return obj{
		"metadata": obj{"name": "app-ci-" + repo + "-x", "namespace": "adhar-system", "labels": l},
		"spec": obj{"params": []obj{
			{"name": "repo-name", "value": repo}, {"name": "revision", "value": revision}}},
		"status": status,
	}
}

func defaultCatchupWorld(repos ...catchupRepo) *catchupWorld {
	return &catchupWorld{
		orgs:  []string{"adhar"},
		hooks: map[string][]catchupHook{"adhar": {appHook()}},
		repos: repos,
	}
}

type catchupPost struct {
	Header http.Header
	Body   []byte
}

func (p catchupPost) payload(t *testing.T) obj {
	t.Helper()
	var m obj
	if err := json.Unmarshal(p.Body, &m); err != nil {
		t.Fatalf("the re-fire is not JSON: %v\n%s", err, p.Body)
	}
	return m
}

func (p catchupPost) after(t *testing.T) string { return fmt.Sprint(p.payload(t)["after"]) }

// catchupFakeGitea serves the Gitea API the script reads, as Gitea pages it:
// never more than two items a page, whatever `limit` asks for.
func catchupFakeGitea(t *testing.T, w *catchupWorld, now time.Time, listener string) *httptest.Server {
	t.Helper()
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(catchupUser+":"+catchupPass))
	ts := func(ago time.Duration) string { return now.Add(-ago).UTC().Format(time.RFC3339) }
	page := func(r *http.Request, items []obj) []obj {
		p, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if p < 1 {
			p = 1
		}
		lim := 2
		start := (p - 1) * lim
		if start >= len(items) {
			return []obj{}
		}
		end := start + lim
		if end > len(items) {
			end = len(items)
		}
		return items[start:end]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			http.Error(rw, "unauthorized", http.StatusUnauthorized)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
		reply := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
		switch {
		case len(parts) == 2 && parts[0] == "admin" && parts[1] == "orgs":
			var items []obj
			for _, o := range w.orgs {
				items = append(items, obj{"username": o})
			}
			reply(page(r, items))
		case len(parts) == 3 && parts[0] == "orgs" && parts[2] == "hooks":
			var items []obj
			for i, h := range w.hooks[parts[1]] {
				url := h.url
				if url == "" {
					url = listener
				}
				items = append(items, obj{"id": i + 1, "type": "gitea", "active": h.active, "events": h.events,
					"branch_filter": h.branches, "config": obj{"url": url, "content_type": "json"}})
			}
			reply(page(r, items))
		case len(parts) == 3 && parts[0] == "orgs" && parts[2] == "repos":
			var items []obj
			for _, rp := range w.repos {
				if rp.org == parts[1] {
					items = append(items, obj{"name": rp.name, "full_name": rp.org + "/" + rp.name,
						"empty": rp.empty, "default_branch": "main", "updated_at": ts(rp.updated)})
				}
			}
			reply(page(r, items))
		case len(parts) == 5 && parts[0] == "repos" && parts[3] == "branches":
			for _, rp := range w.repos {
				if rp.org == parts[1] && rp.name == parts[2] && parts[4] == "main" && !rp.noMain && !rp.empty {
					reply(obj{"name": "main", "commit": obj{"id": rp.sha, "message": rp.message,
						"timestamp": ts(rp.committed)}})
					return
				}
			}
			http.NotFound(rw, r)
		case len(parts) == 6 && parts[0] == "repos" && parts[3] == "git" && parts[4] == "commits":
			for _, rp := range w.repos {
				if rp.org == parts[1] && rp.name == parts[2] && rp.sha == parts[5] {
					var ps []obj
					for _, p := range rp.parents {
						ps = append(ps, obj{"sha": p})
					}
					reply(obj{"sha": rp.sha, "parents": ps})
					return
				}
			}
			http.NotFound(rw, r)
		default:
			t.Errorf("unexpected Gitea call %s %s", r.Method, r.URL)
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type catchupListener struct {
	srv   *httptest.Server
	mu    sync.Mutex
	posts []catchupPost
}

func newCatchupListener(t *testing.T) *catchupListener {
	t.Helper()
	l := &catchupListener{}
	l.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Errorf("listener got %s %s", r.Method, r.URL)
		}
		l.mu.Lock()
		l.posts = append(l.posts, catchupPost{Header: r.Header.Clone(), Body: b})
		n := len(l.posts)
		l.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(rw, `{"eventListener":"app-ci","namespace":"adhar-system","eventID":"ev-%d"}`, n)
	}))
	t.Cleanup(l.srv.Close)
	return l
}

func (l *catchupListener) take() []catchupPost {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.posts
	l.posts = nil
	return out
}

// catchupStubKubectl serves app-ci PipelineRuns (filtered by the label
// selector as the API server would) and the ledger ConfigMap, which it keeps
// between runs like the API server, resourceVersion included. Anything else
// is refused.
const catchupStubKubectl = `import json, os, sys
d = os.environ["FIXTURES"]
args = sys.argv[1:]
stdin = sys.stdin.read() if "-f" in args else ""
with open(os.path.join(d, "calls.jsonl"), "a") as f:
    f.write(json.dumps({"args": args, "stdin": stdin}) + "\n")
while args and args[0].startswith("-"):
    args = args[2:] if args[0] in ("-n", "--namespace") else args[1:]
fail = os.environ.get("STUB_FAIL", "")
if fail and " ".join(args).startswith(fail):
    sys.stderr.write("Error from server (Forbidden): refused\n")
    sys.exit(1)
def unexpected():
    sys.stderr.write("unexpected kubectl call: %r\n" % (args,))
    sys.exit(2)
cm_path = os.path.join(d, "ledger-cm.json")
def selected(labels, selector):
    for term in selector.split(","):
        if "!=" in term:
            k, v = term.split("!=", 1)
            if labels.get(k) == v:
                return False
        else:
            k, v = term.split("=", 1)
            if labels.get(k) != v:
                return False
    return True
if args[:2] == ["get", "pipelineruns"]:
    if "-l" not in args or args[-2:] != ["-o", "json"]:
        unexpected()
    sel = args[args.index("-l") + 1]
    items = json.load(open(os.path.join(d, "runs.json")))
    items = [r for r in items if selected(r["metadata"].get("labels") or {}, sel)]
    sys.stdout.write(json.dumps({"kind": "List", "items": items}))
elif args[:3] == ["get", "configmap", "app-ci-catchup-ledger"]:
    if not os.path.exists(cm_path):
        sys.stderr.write('Error from server (NotFound): configmaps "app-ci-catchup-ledger" not found\n')
        sys.exit(1)
    sys.stdout.write(open(cm_path).read())
elif args[0] in ("create", "replace") and args[1:] == ["-f", "-"]:
    cm = json.loads(stdin)
    if cm.get("kind") != "ConfigMap" or cm["metadata"]["name"] != "app-ci-catchup-ledger":
        unexpected()
    exists = os.path.exists(cm_path)
    if args[0] == "create" and exists:
        sys.stderr.write("Error from server (AlreadyExists)\n"); sys.exit(1)
    rv = 0
    if args[0] == "replace":
        if not exists:
            sys.stderr.write("Error from server (NotFound)\n"); sys.exit(1)
        rv = int(json.load(open(cm_path))["metadata"]["resourceVersion"])
        if cm["metadata"].get("resourceVersion") != str(rv):
            sys.stderr.write("Error from server (Conflict)\n"); sys.exit(1)
    cm["metadata"]["resourceVersion"] = str(rv + 1)
    json.dump(cm, open(cm_path, "w"))
else:
    unexpected()
`

type catchupRun struct {
	posts []catchupPost
	calls []relCall
	out   string
	ok    bool
}

// catchupEnv is one persistent cluster: the ledger survives between runs.
type catchupEnv struct {
	t        *testing.T
	dir      string
	world    *catchupWorld
	listener *catchupListener
}

func newCatchupEnv(t *testing.T, w *catchupWorld) *catchupEnv {
	t.Helper()
	py := relPython(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte("#!"+py+" -IS\n"+catchupStubKubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "catchup.py"), []byte(catchupScript(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	return &catchupEnv{t: t, dir: dir, world: w, listener: newCatchupListener(t)}
}

// run runs the shipped script once, `later` after catchupNow.
func (e *catchupEnv) run(later time.Duration, env ...string) catchupRun {
	t := e.t
	t.Helper()
	now := catchupNowT.Add(later)
	runs := e.world.runs
	if runs == nil {
		runs = []obj{}
	}
	b, _ := json.Marshal(runs)
	if err := os.WriteFile(filepath.Join(e.dir, "runs.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(e.dir, "calls.jsonl"))
	listener := e.listener.srv.URL
	gitea := catchupFakeGitea(t, e.world, catchupNowT, listener)
	cmd := exec.Command(relPython(t), "-I", "-S", filepath.Join(e.dir, "catchup.py"))
	cmd.Env = append([]string{
		"PATH=" + filepath.Join(e.dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FIXTURES=" + e.dir, "NOW=" + now.Format(time.RFC3339),
		"GITEA_API=" + gitea.URL + "/api/v1", "LISTENER_URL=" + listener,
		"GITEA_USER=" + catchupUser, "GITEA_PASSWORD=" + catchupPass,
	}, append(catchupCronJobTunables(t), env...)...)
	out, err := cmd.CombinedOutput()
	gitea.Close()
	r := catchupRun{posts: e.listener.take(), out: string(out), ok: err == nil}
	if err != nil {
		if _, isExit := err.(*exec.ExitError); !isExit {
			t.Fatalf("catch-up did not run: %v\n%s", err, out)
		}
	}
	if strings.Contains(string(out), "Traceback") {
		t.Fatalf("catch-up crashed:\n%s", out)
	}
	if f, err := os.Open(filepath.Join(e.dir, "calls.jsonl")); err == nil {
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 1<<20), 1<<20)
		for s.Scan() {
			var c relCall
			if err := json.Unmarshal(s.Bytes(), &c); err != nil {
				t.Fatal(err)
			}
			r.calls = append(r.calls, c)
		}
		f.Close()
	}
	return r
}

func (e *catchupEnv) ledger() map[string]obj {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, "ledger-cm.json"))
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		e.t.Fatal(err)
	}
	var cm obj
	if err := json.Unmarshal(b, &cm); err != nil {
		e.t.Fatal(err)
	}
	var l map[string]obj
	if err := json.Unmarshal([]byte(fmt.Sprint(sgDig(cm, "data", "ledger.json"))), &l); err != nil {
		e.t.Fatal(err)
	}
	return l
}

// catchupCronJobTunables are the CronJob's own settings, so the tests run the
// script as it is deployed.
func catchupCronJobTunables(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, e := range catchupContainerEnv(t) {
		name, _ := e["name"].(string)
		v, literal := e["value"].(string)
		if literal && (strings.HasSuffix(name, "_SECONDS") || name == "MAX_PER_RUN" || name == "MAX_ATTEMPTS") {
			out = append(out, name+"="+v)
		}
	}
	if len(out) != 5 {
		t.Fatalf("the CronJob should set MIN_AGE_SECONDS, MAX_AGE_SECONDS, MAX_PER_RUN, RETRY_AFTER_SECONDS and MAX_ATTEMPTS, got %v", out)
	}
	return out
}

func catchupCronJob(t *testing.T) k8sDoc {
	t.Helper()
	return findDoc(t, catchupDocs(t), "CronJob", "app-ci-catchup")
}

func catchupPod(t *testing.T) map[string]any {
	t.Helper()
	p, _ := sgDig(catchupCronJob(t), "spec", "jobTemplate", "spec", "template", "spec").(map[string]any)
	if p == nil {
		t.Fatal("CronJob app-ci-catchup has no pod spec")
	}
	return p
}

func catchupContainerEnv(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, e := range sgDig(catchupPod(t), "containers", 0, "env").([]any) {
		out = append(out, e.(map[string]any))
	}
	return out
}

func catchupEnvValue(t *testing.T, name string) string {
	t.Helper()
	for _, e := range catchupContainerEnv(t) {
		if e["name"] == name {
			return fmt.Sprint(e["value"])
		}
	}
	t.Fatalf("the catch-up container sets no %s", name)
	return ""
}

func shas(t *testing.T, posts []catchupPost) []string {
	t.Helper()
	var out []string
	for _, p := range posts {
		out = append(out, p.after(t))
	}
	return out
}

func wantFired(t *testing.T, r catchupRun, want ...catchupRepo) {
	t.Helper()
	var w []string
	for _, rp := range want {
		w = append(w, rp.sha)
	}
	got := shas(t, r.posts)
	if strings.Join(got, ",") != strings.Join(w, ",") {
		name := map[string]string{}
		for _, rp := range want {
			name[rp.sha] = rp.name
		}
		t.Fatalf("re-fired %v, want %v (%v)\noutput:\n%s", got, w, name, r.out)
	}
}

// ── the manifest ───────────────────────────────────────────────────────────

func TestAppCICatchupIsACronJobWithLeastPrivilege(t *testing.T) {
	cj := catchupCronJob(t)
	if sgDig(cj, "spec", "concurrencyPolicy") != "Forbid" {
		t.Error("two catch-ups at once would both re-fire the same HEAD: concurrencyPolicy must be Forbid")
	}
	if s := sgDig(cj, "spec", "schedule"); s != "*/5 * * * *" {
		t.Errorf("schedule %v; the deadline below is sized for every five minutes", s)
	}
	deadline, _ := num(sgDig(cj, "spec", "jobTemplate", "spec", "activeDeadlineSeconds"))
	if deadline <= 0 || deadline >= 300 {
		t.Errorf("activeDeadlineSeconds %v: under Forbid a hung run must end before the next tick", deadline)
	}
	pod := catchupPod(t)
	if pod["serviceAccountName"] != "app-ci-catchup" {
		t.Errorf("runs as %v; it must have its own identity", pod["serviceAccountName"])
	}
	c := sgDig(pod, "containers", 0).(map[string]any)
	if img := fmt.Sprint(c["image"]); img != "docker.io/alpine/k8s:1.31.0" {
		t.Errorf("image %s: use the pinned alpine/k8s the platform's other kubectl+python jobs use", img)
	}
	if fmt.Sprint(c["command"]) != "[python3 -I /scripts/catchup.py]" {
		t.Errorf("command %v", c["command"])
	}
	if sgDig(c, "securityContext", "readOnlyRootFilesystem") != true || sgDig(pod, "securityContext", "runAsNonRoot") != true {
		t.Error("the catch-up must run non-root on a read-only root filesystem")
	}
	if sgDig(pod, "volumes", 0, "configMap", "name") != sgDig(catchupConfigMap(t), "metadata", "name") {
		t.Errorf("the CronJob mounts %v, not the script ConfigMap %v",
			sgDig(pod, "volumes", 0, "configMap", "name"), sgDig(catchupConfigMap(t), "metadata", "name"))
	}
	for _, e := range catchupContainerEnv(t) {
		if e["name"] == "GITEA_USER" || e["name"] == "GITEA_PASSWORD" {
			if sgDig(e, "valueFrom", "secretKeyRef", "name") != "gitea-credential" {
				t.Errorf("%s must come from Secret gitea-credential, injected by the kubelet", e["name"])
			}
		}
	}

	// RBAC: list app-ci runs; create, read and update its own ledger. No
	// Secrets, no PipelineRun writes, nothing cluster-scoped.
	type rule struct{ group, resource, verbs, names string }
	var got []string
	for _, d := range catchupDocs(t) {
		switch d["kind"] {
		case "ClusterRole", "ClusterRoleBinding":
			t.Errorf("%s/%v: the catch-up needs nothing cluster-scoped", d["kind"], sgDig(d, "metadata", "name"))
		case "Role":
			for _, raw := range d["rules"].([]any) {
				r := raw.(map[string]any)
				join := func(k string) string {
					var s []string
					for _, v := range toSlice(r[k]) {
						s = append(s, fmt.Sprint(v))
					}
					sort.Strings(s)
					return strings.Join(s, ",")
				}
				got = append(got, fmt.Sprint(rule{join("apiGroups"), join("resources"), join("verbs"), join("resourceNames")}))
			}
		case "RoleBinding":
			if sgDig(d, "roleRef", "name") != "app-ci-catchup" || sgDig(d, "subjects", 0, "name") != "app-ci-catchup" {
				t.Errorf("RoleBinding %v must bind Role app-ci-catchup to ServiceAccount app-ci-catchup", sgDig(d, "metadata", "name"))
			}
		}
	}
	sort.Strings(got)
	want := []string{
		fmt.Sprint(rule{"", "configmaps", "create", ""}),
		fmt.Sprint(rule{"", "configmaps", "get,update", catchupLedger}),
		fmt.Sprint(rule{"tekton.dev", "pipelineruns", "list", ""}),
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Role app-ci-catchup grants\n  %s\nwant exactly\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if !strings.Contains(catchupScript(t), `"LEDGER_CONFIGMAP", "`+catchupLedger+`"`) {
		t.Errorf("the script's ledger is not ConfigMap/%s, the one name the Role lets it read and write", catchupLedger)
	}
}

// The script lives in a ConfigMap named by its content, so changing it changes
// the CronJob as well.
func TestAppCICatchupScriptIsNamedByItsHash(t *testing.T) {
	sum := sha256.Sum256([]byte(catchupScript(t)))
	want := "app-ci-catchup-" + hex.EncodeToString(sum[:])[:8]
	if got := sgDig(catchupConfigMap(t), "metadata", "name"); got != want {
		t.Errorf("the script ConfigMap is %v; its content hashes to %s — rename it (and the CronJob's volume) to that", got, want)
	}
}

// The catch-up selects the organisations whose hooks deliver to app-ci by the
// listener's address, so it must be the address those hooks are registered
// with — by the supply-chain package on `adhar` and by every Repository.
func TestAppCICatchupWatchesTheListenerTheHooksDeliverTo(t *testing.T) {
	url := catchupEnvValue(t, "LISTENER_URL")
	reg := readStackFile(t, appCIManifest)
	if !strings.Contains(reg, "EL="+url+"\n") {
		t.Errorf("register-app-ci-webhook does not register %s", url)
	}
	comp, err := os.ReadFile(filepath.Join(stackRoot(t), "..", "controlplane", "configuration", "compositions", "repository", "local.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(comp), `$ciListener := "`+url+`"`) {
		t.Errorf("the Repository composition registers its app-ci hook somewhere other than %s", url)
	}
}

// ── what a re-fire is ──────────────────────────────────────────────────────

func TestAppCICatchupRefiresOnlyThroughTheEventListener(t *testing.T) {
	nodeFunc := lost("node-func", 20*time.Minute)
	e := newCatchupEnv(t, defaultCatchupWorld(nodeFunc))
	r := e.run(0)
	if !r.ok {
		t.Fatalf("run failed:\n%s", r.out)
	}
	wantFired(t, r, nodeFunc)
	p := r.posts[0]
	for k, v := range map[string]string{"X-Gitea-Event": "push", "X-Gitea-Event-Type": "push", "Content-Type": "application/json"} {
		if p.Header.Get(k) != v {
			t.Errorf("header %s = %q, want %q (a Gitea push delivery)", k, p.Header.Get(k), v)
		}
	}
	if p.Header.Get("X-Gitea-Delivery") == "" {
		t.Error("no X-Gitea-Delivery")
	}
	// No secret on the hook: Gitea sends an empty signature, and so does this.
	if v, ok := p.Header["X-Gitea-Signature"]; !ok || v[0] != "" {
		t.Errorf("X-Gitea-Signature %v, want present and empty when no secret is configured", v)
	}
	if want := "re-fired app-ci for adhar/node-func@" + nodeFunc.sha; !strings.Contains(r.out, want) {
		t.Errorf("the re-fire is not logged as %q:\n%s", want, r.out)
	}
	// Never a PipelineRun of its own: the only writes are its ledger.
	for _, c := range r.calls {
		verb := c.Args[3]
		if verb == "get" {
			continue
		}
		if (verb != "create" && verb != "replace") || !strings.Contains(c.Stdin, `"name": "`+catchupLedger+`"`) {
			t.Errorf("kubectl %v: the catch-up writes nothing but its ledger; a build is started by the listener", c.Args)
		}
	}
	if regexp.MustCompile(`(?i)kind"?\s*[:=]\s*"?PipelineRun`).MatchString(catchupScript(t)) {
		t.Error("the script composes a PipelineRun: re-fires must go through the EventListener so its filter and TriggerTemplate apply")
	}

	// Signed with the hook's secret when there is one, as Gitea signs.
	e2 := newCatchupEnv(t, defaultCatchupWorld(nodeFunc))
	r2 := e2.run(0, "WEBHOOK_SECRET=s3cret")
	if len(r2.posts) != 1 {
		t.Fatalf("want one re-fire, got %d:\n%s", len(r2.posts), r2.out)
	}
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(r2.posts[0].Body)
	if got, want := r2.posts[0].Header.Get("X-Gitea-Signature"), hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Errorf("X-Gitea-Signature %q, want HMAC-SHA256 of the body %q", got, want)
	}
	if strings.Contains(r2.out, "s3cret") || strings.Contains(r2.out, catchupPass) {
		t.Error("the catch-up printed a secret")
	}
}

// bodyPaths are the `body.<path>` the listener reads, from a CEL expression or
// a TriggerBinding's $(body.<path>).
var bodyPathRe = regexp.MustCompile(`body\.([a-z_]+(?:\.[a-z_]+)*)(\()?`)

// bodyPaths drops a trailing CEL method (`message.contains(` reads `message`).
func bodyPaths(expr string) []string {
	var out []string
	for _, m := range bodyPathRe.FindAllStringSubmatch(expr, -1) {
		p := m[1]
		if m[2] == "(" {
			if i := strings.LastIndex(p, "."); i > 0 {
				p = p[:i]
			}
		}
		out = append(out, p)
	}
	return out
}

func appPushTrigger(t *testing.T) (filter, binding string) {
	t.Helper()
	el := findDoc(t, docsOf(t, appCIManifest), "EventListener", "app-ci")
	for _, raw := range sgDig(el, "spec", "triggers").([]any) {
		tr := raw.(map[string]any)
		if tr["name"] != "app-push" {
			continue
		}
		return fmt.Sprint(sgDig(tr, "interceptors", 0, "params", 0, "value")), fmt.Sprint(sgDig(tr, "bindings", 0, "ref"))
	}
	t.Fatal("EventListener app-ci has no app-push trigger")
	return "", ""
}

// The re-fire carries every field the app-push trigger reads — the CEL filter
// and the TriggerBinding — and nothing else.
func TestAppCICatchupSendsWhatTheTriggerReads(t *testing.T) {
	filter, bindingName := appPushTrigger(t)
	var binding k8sDoc
	for _, rel := range []string{appCIManifest, "application/adhar-libraries/manifests/triggers.yaml"} {
		for _, d := range docsOf(t, rel) {
			if d["kind"] == "TriggerBinding" && sgDig(d, "metadata", "name") == bindingName {
				binding = d
			}
		}
	}
	if binding == nil {
		t.Fatalf("TriggerBinding %s not found", bindingName)
	}
	read := map[string]bool{}
	for _, p := range bodyPaths(filter) {
		read[p] = true
	}
	for _, raw := range sgDig(binding, "spec", "params").([]any) {
		for _, p := range bodyPaths(fmt.Sprint(raw.(map[string]any)["value"])) {
			read[p] = true
		}
	}
	if len(read) < 4 {
		t.Fatalf("found only %v read from the body; this guard is not reading the trigger", read)
	}

	rp := lost("reactapp", 20*time.Minute)
	r := newCatchupEnv(t, defaultCatchupWorld(rp)).run(0)
	wantFired(t, r, rp)
	payload := r.posts[0].payload(t)
	sent := map[string]bool{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		if m, ok := v.(map[string]any); ok && len(m) > 0 {
			for k, c := range m {
				p := k
				if prefix != "" {
					p = prefix + "." + k
				}
				walk(p, c)
			}
			return
		}
		sent[prefix] = true
	}
	walk("", payload)
	for p := range read {
		ok := sent[p]
		for s := range sent {
			ok = ok || strings.HasPrefix(s, p+".")
		}
		if !ok {
			t.Errorf("the trigger reads body.%s, which the re-fire does not send", p)
		}
	}
	for p := range sent {
		if !read[p] {
			t.Errorf("the re-fire sends body.%s, which no part of the trigger reads", p)
		}
	}
	if payload["ref"] != "refs/heads/main" || payload["after"] != rp.sha ||
		sgDig(payload, "repository", "name") != "reactapp" || sgDig(payload, "head_commit", "message") != rp.message {
		t.Errorf("payload %v does not describe reactapp@%s", payload, rp.sha)
	}
}

// The script keeps a copy of the app-push filter so it does not re-fire, every
// five minutes, a HEAD the listener always drops (after a successful flat-repo
// build HEAD IS app-ci's "[skip ci]" writeback). The copy must stay the filter.
func TestAppCICatchupMirrorsTheListenerFilter(t *testing.T) {
	filter, _ := appPushTrigger(t)
	clauses := strings.Split(filter, "&&")
	if len(clauses) != 3 {
		t.Fatalf("the app-push filter has %d clauses, the catch-up mirrors 3 — mirror the new one in its listener-filter block:\n%s", len(clauses), filter)
	}
	branch := regexp.MustCompile(`^\s*body\.ref == 'refs/heads/([^']+)'\s*$`).FindStringSubmatch(clauses[0])
	repos := regexp.MustCompile(`^\s*!\(body\.repository\.name in \[([^\]]*)\]\)\s*$`).FindStringSubmatch(clauses[1])
	marker := regexp.MustCompile(`^\s*\(!has\(body\.head_commit\) \|\| !body\.head_commit\.message\.contains\('([^']+)'\)\)\s*$`).FindStringSubmatch(clauses[2])
	if branch == nil || repos == nil || marker == nil {
		t.Fatalf("the app-push filter no longer has the shape the catch-up mirrors:\n%s", filter)
	}
	celRepos := regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(repos[1], -1)

	script := catchupScript(t)
	block := regexp.MustCompile(`(?s)# >>> listener-filter.*?# <<< listener-filter`).FindString(script)
	if block == "" {
		t.Fatal("the script has no listener-filter block")
	}
	pyBranch := regexp.MustCompile(`BRANCH = "([^"]+)"`).FindStringSubmatch(block)
	pyMarker := regexp.MustCompile(`SKIP_MARKER = "([^"]+)"`).FindStringSubmatch(block)
	pyRepos := regexp.MustCompile(`(?s)EXCLUDED_REPOS = frozenset\(\{(.*?)\}\)`).FindStringSubmatch(block)
	if pyBranch == nil || pyMarker == nil || pyRepos == nil {
		t.Fatalf("the listener-filter block lost BRANCH, SKIP_MARKER or EXCLUDED_REPOS:\n%s", block)
	}
	if pyBranch[1] != branch[1] {
		t.Errorf("script BRANCH %q, the listener builds refs/heads/%s", pyBranch[1], branch[1])
	}
	if pyMarker[1] != marker[1] {
		t.Errorf("script SKIP_MARKER %q, the listener drops %q", pyMarker[1], marker[1])
	}
	var a, b []string
	for _, m := range celRepos {
		a = append(a, m[1])
	}
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(pyRepos[1], -1) {
		b = append(b, m[1])
	}
	sort.Strings(a)
	sort.Strings(b)
	if strings.Join(a, ",") != strings.Join(b, ",") {
		t.Errorf("script EXCLUDED_REPOS %v, the listener excludes %v", b, a)
	}

	// And it behaves like the filter: none of these is re-fired.
	skip := lost("transaction-service", 20*time.Minute)
	skip.message = "ci: deploy abc [skip ci]"
	platform := lost("packages", 20*time.Minute)
	noMain := lost("legacy", 20*time.Minute)
	noMain.noMain = true
	empty := lost("fresh", 20*time.Minute)
	empty.empty = true
	keep := lost("batch-job", 20*time.Minute)
	r := newCatchupEnv(t, defaultCatchupWorld(skip, platform, noMain, empty, keep)).run(0)
	wantFired(t, r, keep)
}

// ── which HEADs ────────────────────────────────────────────────────────────

func TestAppCICatchupSkipsRevisionsThatHadARun(t *testing.T) {
	succeeded := lost("svc-ok", 40*time.Minute)
	failed := lost("svc-failed", 39*time.Minute)
	running := lost("svc-running", 38*time.Minute)
	previewOnly := lost("svc-preview", 37*time.Minute)
	stale := lost("svc-older-run", 36*time.Minute)
	pruned := lost("svc-pruned", 35*time.Minute)
	w := defaultCatchupWorld(succeeded, failed, running, previewOnly, stale, pruned)
	w.runs = []obj{
		appCIRun("svc-ok", succeeded.sha, "Succeeded", nil),
		appCIRun("svc-failed", failed.sha, "Failed", nil),
		appCIRun("svc-running", running.sha, "Running", nil),
		// A PR build of the same commit is not main's build.
		appCIRun("svc-preview", previewOnly.sha, "Succeeded", map[string]string{"adhar.io/preview": "true"}),
		// A run of an EARLIER commit is not a run of HEAD.
		appCIRun("svc-older-run", shaOf("svc-older-run~1"), "Succeeded", nil),
		appCIRun("svc-pruned", pruned.sha, "Failed", nil),
		// Another pipeline's run of the same commit is not app-ci's.
		{"metadata": obj{"name": "release-x", "labels": obj{"tekton.dev/pipeline": "release-adhar-kit", "adhar.io/app": "svc-older-run"}},
			"spec": obj{"params": []obj{{"name": "revision", "value": stale.sha}}}},
	}
	e := newCatchupEnv(t, w)
	r := e.run(0, "MAX_PER_RUN=10")
	wantFired(t, r, previewOnly, stale)

	// The pruner deletes runs within the hour; the ledger remembers them, so a
	// failed build is never rebuilt once its run is gone.
	w.runs = nil
	r = e.run(5*time.Minute, "MAX_PER_RUN=10")
	wantFired(t, r)
	for _, rp := range []catchupRepo{succeeded, failed, running, pruned} {
		if st := sgDig(e.ledger()["adhar/"+rp.name+"@"+rp.sha], "state"); st != "run" {
			t.Errorf("ledger keeps %s as %v, want run", rp.name, st)
		}
	}
}

func TestAppCICatchupHonoursTheAgeWindowAndTheCap(t *testing.T) {
	stale := lost("stale", 25*time.Hour)
	// Pushed recently, but the commit is older than the window.
	oldCommit := lost("old-commit", 20*time.Minute)
	oldCommit.committed = 30 * time.Hour
	a := lost("a", 50*time.Minute)
	b := lost("b", 40*time.Minute)
	c := lost("c", 30*time.Minute)
	d := lost("d", 20*time.Minute)
	f := lost("f", 10*time.Minute)
	e := newCatchupEnv(t, defaultCatchupWorld(f, d, c, b, stale, oldCommit, a))

	// Cap 3 a run, oldest first; the rest wait for the next run.
	r := e.run(0)
	wantFired(t, r, a, b, c)
	if !strings.Contains(r.out, "2 deferred") {
		t.Errorf("the run does not report what the cap deferred:\n%s", r.out)
	}
	wantFired(t, e.run(5*time.Minute), d, f)
	// Accepted re-fires are not repeated while their runs may still appear,
	// and nothing outside the window is ever due.
	wantFired(t, e.run(10*time.Minute))

	// In flight: a HEAD pushed a minute ago, and an OLD commit pushed a minute
	// ago (age measured from the push, not the commit), wait until three
	// minutes have passed since the push.
	young := lost("young", time.Minute)
	oldCommitJustPushed := lost("just-pushed", time.Minute)
	oldCommitJustPushed.committed = 3 * time.Hour
	e2 := newCatchupEnv(t, defaultCatchupWorld(young, oldCommitJustPushed))
	wantFired(t, e2.run(0))
	wantFired(t, e2.run(time.Minute+50*time.Second))
	wantFired(t, e2.run(2*time.Minute+10*time.Second), oldCommitJustPushed, young)
}

// The listener answers 202 before it runs the trigger — the GCP losses were
// all accepted deliveries — so an accepted re-fire is checked again and
// repeated, a bounded number of times.
func TestAppCICatchupRetriesAnAcceptedRefireThatMadeNoRunThenGivesUp(t *testing.T) {
	rp := lost("batch-job", 20*time.Minute)
	e := newCatchupEnv(t, defaultCatchupWorld(rp))
	wantFired(t, e.run(0), rp)
	wantFired(t, e.run(5*time.Minute))
	wantFired(t, e.run(16*time.Minute), rp)
	wantFired(t, e.run(32*time.Minute), rp)
	r := e.run(48 * time.Minute)
	wantFired(t, r)
	if !strings.Contains(r.out, "GAVE UP on adhar/batch-job@"+rp.sha) {
		t.Errorf("giving up is not logged:\n%s", r.out)
	}
	if st := sgDig(e.ledger()["adhar/batch-job@"+rp.sha], "state"); st != "gave-up" {
		t.Errorf("ledger state %v, want gave-up", st)
	}
	wantFired(t, e.run(64*time.Minute))

	// A run appearing after a re-fire settles it for good.
	rp2 := lost("node-func", 20*time.Minute)
	w := defaultCatchupWorld(rp2)
	e2 := newCatchupEnv(t, w)
	wantFired(t, e2.run(0), rp2)
	w.runs = []obj{appCIRun("node-func", rp2.sha, "Failed", nil)}
	wantFired(t, e2.run(5*time.Minute))
	w.runs = nil
	wantFired(t, e2.run(20*time.Minute))
}

// A re-fire the listener did not take is not an attempt: it is repeated on the
// next run, and the run stops firing at the first refusal.
func TestAppCICatchupDoesNotCountARefireTheListenerRefused(t *testing.T) {
	a, b := lost("a", 30*time.Minute), lost("b", 20*time.Minute)
	e := newCatchupEnv(t, defaultCatchupWorld(a, b))
	up := e.listener
	down := newCatchupListener(t)
	down.srv.Close()
	// The hooks name whatever address the listener has; nothing answers there.
	e.listener = down
	r := e.run(0)
	if r.ok {
		t.Errorf("a refused re-fire must fail the run (it is what the Job history shows):\n%s", r.out)
	}
	if n := strings.Count(r.out, "could not re-fire"); n != 1 {
		t.Errorf("tried %d re-fires against a refusing listener, want 1 (stop at the first):\n%s", n, r.out)
	}
	for k, v := range e.ledger() {
		if v["state"] == "fired" {
			t.Errorf("ledger counts %s as fired though the listener refused it", k)
		}
	}
	e.listener = up
	wantFired(t, e.run(5*time.Minute), a, b)
	if at := sgDig(e.ledger()["adhar/a@"+a.sha], "attempts"); fmt.Sprint(at) != "1" {
		t.Errorf("attempts %v after one accepted re-fire, want 1", at)
	}
}

func TestAppCICatchupFiresNothingBlind(t *testing.T) {
	rp := lost("node-func", 20*time.Minute)
	for _, fail := range []string{"get pipelineruns", "get configmap"} {
		e := newCatchupEnv(t, defaultCatchupWorld(rp))
		r := e.run(0, "STUB_FAIL="+fail)
		if r.ok || len(r.posts) != 0 {
			t.Errorf("with `kubectl %s` refused the run fired %d and ok=%v; it must fire nothing and fail:\n%s", fail, len(r.posts), r.ok, r.out)
		}
	}
}

// The scope is what Gitea itself delivers to app-ci: organisations with an
// active org hook to the listener that subscribes to push.
func TestAppCICatchupCoversExactlyTheOrganisationsThatDeliverToAppCI(t *testing.T) {
	var repos []catchupRepo
	repo := func(org string) catchupRepo {
		r := lost(org+"-svc", 20*time.Minute)
		r.org = org
		repos = append(repos, r)
		return r
	}
	adhar, acme, beta := repo("adhar"), repo("acme"), repo("beta")
	repo("nohook")
	repo("inactive")
	repo("libraries")
	repo("pronly")
	repo("devonly")
	w := &catchupWorld{
		// Paged two at a time by the fake: the script must read every page.
		orgs: []string{"adhar", "nohook", "acme", "inactive", "libraries", "pronly", "devonly", "beta"},
		hooks: map[string][]catchupHook{
			"adhar":    {appHook()},
			"acme":     {{url: "http://el-adhar-ci.adhar-system.svc.cluster.local:8080", active: true, events: []string{"push"}}, appHook()},
			"beta":     {{active: true, events: []string{"push"}, branches: "{main,release/*}"}},
			"inactive": {{active: false, events: []string{"push"}}},
			// The library-release listener, not app-ci.
			"libraries": {{url: "http://el-adhar-ci.adhar-system.svc.cluster.local:8080", active: true, events: []string{"push"}}},
			"pronly":    {{active: true, events: []string{"pull_request"}}},
			"devonly":   {{active: true, events: []string{"push"}, branches: "develop"}},
		},
		repos: repos,
	}
	r := newCatchupEnv(t, w).run(0, "MAX_PER_RUN=10")
	got := shas(t, r.posts)
	sort.Strings(got)
	want := []string{adhar.sha, acme.sha, beta.sha}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("re-fired %v, want the adhar, acme and beta HEADs %v\n%s", got, want, r.out)
	}
	if !strings.Contains(r.out, "re-fired app-ci for acme/acme-svc@"+acme.sha) {
		t.Errorf("a tenant re-fire must name its organisation:\n%s", r.out)
	}
}

// Gitea's auto_init commit is created without a push, so no webhook ever
// announced it; a repository holding only that has no build to catch up.
func TestAppCICatchupLeavesGiteasAutoInitCommitAlone(t *testing.T) {
	init := lost("bare", 20*time.Minute)
	init.message, init.parents = "Initial commit", nil
	pushedInit := lost("pushed", 20*time.Minute)
	pushedInit.message = "Initial commit"
	e := newCatchupEnv(t, defaultCatchupWorld(init, pushedInit))
	wantFired(t, e.run(0), pushedInit)
	if st := sgDig(e.ledger()["adhar/bare@"+init.sha], "state"); st != "not-a-push" {
		t.Errorf("ledger keeps the auto_init HEAD as %v, want not-a-push (so it is not looked up every run)", st)
	}
	wantFired(t, e.run(10*time.Minute))
}

// ── the listener and its interceptors spread across nodes ──────────────────

// Every app-ci trigger calls the core interceptors. Both they and el-app-ci
// run ONE pod, like every platform workload (TestNoPackageWorkloadShipsMoreThanOneReplica),
// and so carry no PodDisruptionBudget (on one replica it blocks every drain);
// what they do carry is a pod anti-affinity across nodes, so the pods spread
// the moment a cluster runs more. The interceptors' comes from
// generate-manifests.sh, so this reads its OUTPUT. The lost pushes themselves
// are app-ci-catchup's to recover.
func TestTriggersInterceptorsAndAppCIListenerSpreadAcrossNodes(t *testing.T) {
	type workload struct {
		file, name string
		replicas   any
		affinity   any
		podLabels  map[string]any
	}
	install := docsOf(t, "application/tekton/manifests/install.yaml")
	dep := findDoc(t, install, "Deployment", "tekton-triggers-core-interceptors")
	el := findDoc(t, docsOf(t, appCIManifest), "EventListener", "app-ci")
	kr := sgDig(el, "spec", "resources", "kubernetesResource")
	cases := []workload{
		{"tekton install.yaml", "tekton-triggers-core-interceptors", sgDig(dep, "spec", "replicas"),
			sgDig(dep, "spec", "template", "spec", "affinity"),
			sgDig(dep, "spec", "template", "metadata", "labels").(map[string]any)},
		// Triggers labels an EventListener's pods eventlistener=<name>
		// (pkg/reconciler/eventlistener/resources/meta.go GenerateLabels).
		{"70-app-ci.yaml", "el-app-ci", sgDig(kr, "replicas"),
			sgDig(kr, "spec", "template", "spec", "affinity"), map[string]any{"eventlistener": "app-ci"}},
	}
	selects := func(sel any, labels map[string]any) bool {
		m, _ := sel.(map[string]any)
		if len(m) == 0 {
			return false
		}
		for k, v := range m {
			if labels[k] != v {
				return false
			}
		}
		return true
	}
	for _, c := range cases {
		if n, ok := num(c.replicas); ok && n > 1 {
			t.Errorf("%s (%s): replicas %v; one copy by default, HA is the cluster's choice", c.name, c.file, n)
		}
		spread := false
		terms, _ := sgDig(c.affinity, "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution").([]any)
		for _, raw := range terms {
			term := sgDig(raw, "podAffinityTerm")
			if sgDig(term, "topologyKey") == "kubernetes.io/hostname" && selects(sgDig(term, "labelSelector", "matchLabels"), c.podLabels) {
				spread = true
			}
		}
		if !spread {
			t.Errorf("%s (%s): no PREFERRED pod anti-affinity on kubernetes.io/hostname selecting its own pods "+
				"(preferred: a required rule leaves a second pod Pending on single-node Kind)", c.name, c.file)
		}
	}
	for _, d := range append(install, docsOf(t, appCIManifest)...) {
		if d["kind"] != "PodDisruptionBudget" {
			continue
		}
		if n := fmt.Sprint(sgDig(d, "metadata", "name")); n == "tekton-triggers-core-interceptors" || n == "el-app-ci" {
			t.Errorf("PodDisruptionBudget %s on a one-replica workload blocks every node drain", n)
		}
	}
}
