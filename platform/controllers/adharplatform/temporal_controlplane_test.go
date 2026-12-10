package adharplatform

// The Temporal control plane (docs/design/0029 §6, T1): the TemporalNamespace and
// DurableWorker compositions, the Project's Temporal gate, the keycloak package's
// tenancy reconciler, the provisioner script and the tenancy sweeper. Every guard
// here was mutation-tested (the fix reverted, the test seen failing, restored).

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const (
	tnProjectUID = "1f0e5a2b-1111-4222-8333-444455556666"
	tnCA         = "-----BEGIN CERTIFICATE-----\nfixture\n-----END CERTIFICATE-----\n"
)

/* ───────────────────────── TemporalNamespace rendering ───────────────────────── */

type tnSpec struct {
	ns, project, uid, org, team, env, tier, xrns, mode string
	approvers                                          []any
	owner                                              string // owner Project name ("" = no ownerReference)
	ownerUID                                           string
}

func tnDefault() tnSpec {
	return tnSpec{ns: "shop-dev", project: "shop", uid: tnProjectUID, org: "acme", team: "web", env: "dev", tier: "dev",
		xrns: "adhar-system", mode: "auto", owner: "shop", ownerUID: tnProjectUID}
}

func (s tnSpec) xr() map[string]any {
	md := map[string]any{"name": s.project + "-temporal-" + s.env, "namespace": s.xrns}
	if s.owner != "" {
		md["ownerReferences"] = []any{map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Project",
			"name": s.owner, "uid": s.ownerUID, "controller": true}}
	}
	return map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "TemporalNamespace", "metadata": md,
		"spec": map[string]any{"parameters": map[string]any{"namespace": s.ns, "project": s.project, "projectUID": s.uid,
			"organisation": s.org, "team": s.team, "environment": s.env, "tier": s.tier, "access": "admin",
			"approverGroups": s.approvers, "interpreter": s.mode}}}
}

func tnProject(name, uid, org, team string) map[string]any {
	return map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Project",
		"metadata": map[string]any{"name": name, "namespace": "adhar-system", "uid": uid},
		"spec":     map[string]any{"parameters": map[string]any{"name": name, "organisation": org, "team": team}}}
}

func tnNamespaceLabels(s tnSpec) map[string]any {
	return map[string]any{"adhar.io/organisation": s.org, "adhar.io/team": s.team, "adhar.io/project": s.project,
		"adhar.io/project-uid": s.uid, "adhar.io/temporal-namespace": s.ns}
}

// tnCluster is what the composition reads on its second call, with one
// DurableWorkflow in the namespace (so the interpreter is wanted).
func tnCluster(s tnSpec) map[string][]map[string]any {
	return map[string][]map[string]any{
		"ownerProject":    {tnProject(s.owner, s.ownerUID, s.org, s.team)},
		"targetNamespace": {nsObj(s.ns, tnNamespaceLabels(s))},
		"descriptor": {{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "adhar-temporal", "namespace": "adhar-system"},
			"data": map[string]any{"archivalAvailable": "true", "archivalURI": "s3://temporal-archive"}}},
		"caSecret": {{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "temporal-frontend-ca", "namespace": "adhar-system"},
			"data": map[string]any{"ca.crt": base64.StdEncoding.EncodeToString([]byte(tnCA))}}},
		"platformImage": {{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "adhar-controller-manager", "namespace": "adhar-system"},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "manager", "image": "ghcr.io/adhar-io/adhar:0.1.75"}}}}}}},
		"durableWorkflowsCRD": {{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": map[string]any{"name": "durableworkflows.workflows.adhar.io"}}},
		"durableWorkflows":    {{"apiVersion": "workflows.adhar.io/v1alpha1", "kind": "DurableWorkflow", "metadata": map[string]any{"name": "release-check", "namespace": s.ns}}},
		"durableWorkers":      nil,
		"kedaCRD":             nil,
	}
}

func tnRender(t *testing.T, s tnSpec, cluster map[string][]map[string]any, observed map[string]any) ([]map[string]any, error) {
	t.Helper()
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": s.xr()}}}
	if observed != nil {
		req["observed"].(map[string]any)["resources"] = observed
	}
	if cluster != nil {
		req = withExtras(req, cluster)
	}
	return tryRenderGoTemplate(t, req, "compositions", "temporalnamespace", "local.yaml")
}

func tnMustRender(t *testing.T, s tnSpec, cluster map[string][]map[string]any, observed map[string]any) []map[string]any {
	t.Helper()
	docs, err := tnRender(t, s, cluster, observed)
	if err != nil {
		t.Fatalf("TemporalNamespace %s refused: %v", s.ns, err)
	}
	return docs
}

// tnRequest returns the composed Keycloak request's request.json.
func tnRequest(t *testing.T, docs []map[string]any, name string) map[string]any {
	t.Helper()
	cm := composedManifest(docs, "ConfigMap", name)
	if cm == nil {
		t.Fatalf("no composed request ConfigMap %s", name)
	}
	if dig(cm, "metadata", "labels", "adhar.io/temporal-tenancy-request") != "true" || dig(cm, "metadata", "namespace") != "adhar-system" {
		t.Errorf("request %s is not a labelled ConfigMap in adhar-system: %v", name, cm["metadata"])
	}
	var r map[string]any
	if err := json.Unmarshal([]byte(toString(dig(cm, "data", "request.json"))), &r); err != nil {
		t.Fatalf("request %s: %v", name, err)
	}
	return r
}

func tnHash(ns string) string {
	out, _ := exec.Command("sh", "-c", "printf '%s' \"$0\" | shasum -a 256 | cut -c1-10", ns).Output()
	return strings.TrimSpace(string(out))
}

/* ───────────────────────── the keycloak tenancy reconciler, under a fake Keycloak ───────────────────────── */

func temporalTenancyScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(platformStackDir(t), "packages", "security", "keycloak", "manifests", "temporal-tenancy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Split(string(b), "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(d), &m) == nil && m["kind"] == "ConfigMap" && dig(m, "metadata", "name") == "keycloak-temporal-tenancy" {
			return toString(dig(m, "data", "tenancy.sh"))
		}
	}
	t.Fatal("no ConfigMap keycloak-temporal-tenancy")
	return ""
}

func platformStackDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.Abs(filepath.Join("..", "..", "stack"))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A Keycloak with state on disk: client `temporal` (id-temporal), its roles,
// composites per container role, clients, groups ws-team-acme.web and
// org-acme-admin. Every call is logged WITHOUT --data payloads read from files.
const kcTenancyHarness = `
set -u
REALM_URL=http://kc/admin/realms/adhar
mkdir -p "$DIR/comp" "$DIR/mappers"
[ -f "$DIR/roles" ] || printf '%s\n' "temporal-system:read" "temporal-system:admin" > "$DIR/roles"
touch "$DIR/clients" "$DIR/state"
kubectl() {
  echo "kubectl $*" >> "$DIR/log"
  case "$*" in
    *"get configmaps -l adhar.io/temporal-tenancy-request=true"*) [ -n "${LIST_FAILS:-}" ] && return 1; cat "$DIR/requests.json" ;;
    *"get secret "*) printf '%s' "s3cr3t-worker-value" | base64 ;;
    *"get configmap keycloak-temporal-tenancy-state"*) cat "$DIR/state" ;;
    *"create configmap keycloak-temporal-tenancy-state"*) for a in "$@"; do case "$a" in --from-literal=absent.json=*) printf '%s' "${a#--from-literal=absent.json=}" ;; esac; done ;;
    *"apply -f -"*) cat > "$DIR/state" ;;
  esac
}
client_uuid() { grep -qx "$1" "$DIR/clients" && echo "cid-$1"; return 0; }
kc() {
  local method=GET data="" url=""
  while [ $# -gt 0 ]; do case "$1" in -X) method="$2"; shift 2 ;; --data) data="$2"; shift 2 ;; *) url="$1"; shift ;; esac; done
  echo "kc ${method} ${url} ${data}" >> "$DIR/log"
  case "${data}" in @*) data=$(cat "${data#@}") ;; esac
  local path="${url#http://kc/admin/realms/adhar}"
  case "${method} ${path}" in
    "GET /clients/id-temporal/roles") jq -R . "$DIR/roles" | jq -cs 'map({name: ., id: ("r-" + .)})' ;;
    "POST /clients/id-temporal/roles") echo "${data}" | jq -r .name >> "$DIR/roles" ;;
    "GET /clients/id-temporal/roles/"*"/composites") c="${path#/clients/id-temporal/roles/}"; c="${c%/composites}"; [ -f "$DIR/comp/$c" ] && jq -R . "$DIR/comp/$c" | jq -cs 'map({name: .})' || echo '[]' ;;
    "POST /clients/id-temporal/roles/"*"/composites") c="${path#/clients/id-temporal/roles/}"; c="${c%/composites}"; echo "${data}" | jq -r '.[].name' >> "$DIR/comp/$c"; echo "COMPOSITE $c += $(echo "${data}" | jq -c '[.[].name]')" >> "$DIR/effects" ;;
    "DELETE /clients/id-temporal/roles/"*"/composites") c="${path#/clients/id-temporal/roles/}"; c="${c%/composites}"; for r in $(echo "${data}" | jq -r '.[].name'); do grep -vx "$r" "$DIR/comp/$c" > "$DIR/comp/$c.n"; mv "$DIR/comp/$c.n" "$DIR/comp/$c"; done; echo "COMPOSITE $c -= $(echo "${data}" | jq -c '[.[].name]')" >> "$DIR/effects" ;;
    "DELETE /clients/id-temporal/roles/"*) r="${path#/clients/id-temporal/roles/}"; grep -vx "$r" "$DIR/roles" > "$DIR/roles.n"; mv "$DIR/roles.n" "$DIR/roles"; for f in "$DIR"/comp/*; do [ -f "$f" ] && { grep -vx "$r" "$f" > "$f.n"; mv "$f.n" "$f"; }; done; echo "DELETED-ROLE $r" >> "$DIR/effects" ;;
    "GET /groups?search="*) g="${path#/groups?search=}"; g="${g%%&*}"; case "$g" in ws-team-acme.web|org-acme-admin|ws-team-globex.ops|org-globex-admin) echo "[{\"id\":\"g-$g\",\"name\":\"$g\"}]" ;; *) echo '[]' ;; esac ;;
    "POST /groups/"*"/role-mappings/clients/id-temporal") g="${path#/groups/g-}"; g="${g%%/*}"; echo "GROUP $g <- $(echo "${data}" | jq -c '[.[].name]')" >> "$DIR/effects" ;;
    "POST /clients") id=$(echo "${data}" | jq -r .clientId); echo "$id" >> "$DIR/clients"; echo "${data}" > "$DIR/client-$id.json"; echo "CLIENT $id" >> "$DIR/effects" ;;
    "GET /clients/cid-"*"/protocol-mappers/models") id="${path#/clients/cid-}"; id="${id%/protocol-mappers/models}"; [ -f "$DIR/mappers/$id" ] && jq -cs . "$DIR/mappers/$id" || echo '[]' ;;
    "POST /clients/cid-"*"/protocol-mappers/models") id="${path#/clients/cid-}"; id="${id%/protocol-mappers/models}"; echo "${data}" | jq -c '. + {id: (.name)}' >> "$DIR/mappers/$id" ;;
    "PUT /clients/cid-"*"/protocol-mappers/models/"*) : ;;
    "PUT /clients/cid-"*) id="${path#/clients/cid-}"; echo "${data}" > "$DIR/client-$id.json" ;;
    "DELETE /clients/cid-"*) id="${path#/clients/cid-}"; grep -vx "$id" "$DIR/clients" > "$DIR/clients.n"; mv "$DIR/clients.n" "$DIR/clients"; echo "DELETED-CLIENT $id" >> "$DIR/effects" ;;
    "GET /clients?clientId=temporal-w-&search=true"*) jq -R . "$DIR/clients" | jq -cs 'map({clientId: ., id: ("cid-" + .)})' ;;
    *) echo '[]' ;;
  esac
}
`

type kcRun struct {
	dir string
	out string
}

func (r kcRun) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.dir, name))
	return string(b)
}

// effects is what the reconciler did to Keycloak in this and earlier runs.
func (r kcRun) effects() string { return r.read("effects") }

// permissions returns the hard-coded `permissions` claim of a client, sorted.
func (r kcRun) permissions(t *testing.T, clientID string) []string {
	t.Helper()
	var perms []string
	for _, line := range strings.Split(strings.TrimSpace(r.read("mappers/"+clientID)), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil || m["protocolMapper"] != "oidc-hardcoded-claim-mapper" {
			continue
		}
		if dig(m, "config", "claim.name") != "permissions" || dig(m, "config", "jsonType.label") != "JSON" {
			t.Errorf("client %s carries a hard-coded mapper that is not a JSON `permissions` claim: %v", clientID, m)
		}
		if err := json.Unmarshal([]byte(toString(dig(m, "config", "claim.value"))), &perms); err != nil {
			t.Errorf("client %s: permissions claim is not a JSON array: %v", clientID, err)
		}
	}
	sort.Strings(perms)
	return perms
}

func (r kcRun) composites(container string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(r.read("comp/"+container)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

func kcRequests(reqs ...map[string]any) string {
	var items []any
	for i, r := range reqs {
		b, _ := json.Marshal(r)
		items = append(items, map[string]any{"metadata": map[string]any{"name": fmt.Sprintf("temporal-req-%d", i)}, "data": map[string]any{"request.json": string(b)}})
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return string(b)
}

// runTenancy runs the reconciler once against dir's fake Keycloak (state persists
// across calls with the same dir).
func runTenancy(t *testing.T, dir, requests string, env ...string) kcRun {
	t.Helper()
	for _, bin := range []string{"bash", "jq", "base64"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "requests.json"), []byte(requests), 0o600); err != nil {
		t.Fatal(err)
	}
	// sha256sum is GNU; on macOS the reconciler's `sha256sum | cut` needs a shim.
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	if _, err := exec.LookPath("sha256sum"); err != nil {
		_ = os.WriteFile(filepath.Join(bin, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755)
	}
	script := kcTenancyHarness + "\n" + temporalTenancyScript(t) + "\nreconcile_temporal_tenancy id-temporal\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(append(os.Environ(), "DIR="+dir, "TMPDIR="+dir, "PATH="+bin+":"+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the tenancy reconciler failed: %v\n%s", err, out)
	}
	return kcRun{dir: dir, out: string(out)}
}

func nsRequest(ns, org, team string, interpreter bool) map[string]any {
	return map[string]any{"kind": "namespace", "namespace": ns, "organisation": org, "team": team, "project": "shop",
		"projectUID": tnProjectUID, "interpreter": interpreter, "interpreterSecret": "temporal-w-" + tnHash(ns) + "-interp"}
}

func workerRequest(ns, worker string) map[string]any {
	return map[string]any{"kind": "worker", "namespace": ns, "worker": worker, "secretName": "temporal-w-" + worker}
}

/* ───────────────────────── the guards ───────────────────────── */

// INV-T3: a namespace's Temporal `read` mirrors Kubernetes view+ on it, and a
// person gets NOTHING more. End to end: the Project composes one
// TemporalNamespace per namespace it owns; each composes a request; the keycloak
// reconciler turns the requests into `<ns>:read` and `<ns>.adhar:read` as
// composites of the team's and the org admins' container roles — never write,
// never temporal-system — mapped onto exactly the two groups the namespace's
// RoleBindings name.
func TestTemporalRolesMirrorNamespaceAccess(t *testing.T) {
	docs, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web"), map[string][]map[string]any{
		"temporalDescriptor": {{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "adhar-temporal", "namespace": "adhar-system"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var reqs []map[string]any
	namespaces := map[string]string{} // ns -> access
	for _, d := range docs {
		if d["kind"] != "TemporalNamespace" {
			continue
		}
		p := dig(d, "spec", "parameters").(map[string]any)
		ns := toString(p["namespace"])
		namespaces[ns] = toString(p["access"])
		s := tnDefault()
		s.ns, s.env, s.tier = ns, toString(p["environment"]), toString(p["tier"])
		rendered := tnMustRender(t, s, tnCluster(s), nil)
		reqs = append(reqs, tnRequest(t, rendered, "temporal-req-"+tnHash(ns)))
	}
	want := map[string]string{"shop": "admin", "shop-dev": "admin", "shop-test": "admin", "shop-prod": "view"}
	for ns, acc := range want {
		if namespaces[ns] != acc {
			t.Errorf("TemporalNamespace for %s: access %q, want %q (the environment's own)", ns, namespaces[ns], acc)
		}
	}
	if len(namespaces) != len(want) {
		t.Errorf("composed TemporalNamespaces for %v, want exactly %v", namespaces, want)
	}
	// The Kubernetes side: who has view+ on each environment namespace is the
	// team group and the org admins (Environment composition) — the same two
	// groups the container roles are mapped to.
	run := runTenancy(t, t.TempDir(), kcRequests(toAnyMaps(reqs)...))
	var wantRoles []string
	for ns := range want {
		wantRoles = append(wantRoles, ns+":read", ns+".adhar:read")
	}
	sort.Strings(wantRoles)
	for _, c := range []string{"team.acme.web", "orgadmin.acme"} {
		if got := run.composites(c); strings.Join(got, ",") != strings.Join(wantRoles, ",") {
			t.Errorf("container role %s holds %v, want exactly %v", c, got, wantRoles)
		}
	}
	groups := regexp.MustCompile(`(?m)^GROUP (\S+) <- (.*)$`).FindAllStringSubmatch(run.effects(), -1)
	got := map[string]string{}
	for _, g := range groups {
		got[g[1]] = g[2]
	}
	if got["ws-team-acme.web"] != `["team.acme.web"]` || got["org-acme-admin"] != `["orgadmin.acme"]` || len(got) != 2 {
		t.Errorf("group mappings %v; want ws-team-acme.web <- team.acme.web and org-acme-admin <- orgadmin.acme only", got)
	}
	for _, l := range strings.Split(run.read("roles"), "\n") {
		if strings.HasSuffix(l, ":write") || strings.HasSuffix(l, ":admin") && l != "temporal-system:admin" {
			t.Errorf("the reconciler created role %s; people get read only (INV-T2)", l)
		}
	}
}

func toAnyMaps(in []map[string]any) []map[string]any { return in }

// INV-T4 / D-36: in <ns>.adhar the interpreter's client is the only writer. A
// worker's client gets <ns>:write ONLY, and no role a person can hold names write.
func TestOnlyTheInterpreterWritesItsNamespace(t *testing.T) {
	dir := t.TempDir()
	run := runTenancy(t, dir, kcRequests(nsRequest("shop-dev", "acme", "web", true), workerRequest("shop-dev", "orders-worker")))
	if got := run.permissions(t, "temporal-w-shop-dev-interpreter"); strings.Join(got, ",") != "shop-dev.adhar:write,shop-dev:write" {
		t.Errorf("interpreter client permissions %v, want [shop-dev.adhar:write shop-dev:write]", got)
	}
	if got := run.permissions(t, "temporal-w-shop-dev-orders-worker"); strings.Join(got, ",") != "shop-dev:write" {
		t.Errorf("worker client permissions %v, want [shop-dev:write] only (never shop-dev.adhar)", got)
	}
	// Every client that holds .adhar:write is the interpreter's.
	entries, _ := os.ReadDir(filepath.Join(dir, "mappers"))
	for _, e := range entries {
		for _, p := range run.permissions(t, e.Name()) {
			if strings.HasSuffix(p, ".adhar:write") && !strings.HasSuffix(e.Name(), "-interpreter") {
				t.Errorf("client %s holds %s", e.Name(), p)
			}
		}
	}
	for _, c := range []string{"temporal-w-shop-dev-interpreter", "temporal-w-shop-dev-orders-worker"} {
		var cl map[string]any
		_ = json.Unmarshal([]byte(run.read("client-"+c+".json")), &cl)
		if cl["fullScopeAllowed"] != false || cl["directAccessGrantsEnabled"] != false || cl["standardFlowEnabled"] != false ||
			dig(cl, "attributes", "access.token.lifespan") != "300" {
			t.Errorf("client %s: want no full scope, no browser or password flow, 300 s tokens; got %v", c, cl)
		}
	}
	if strings.Contains(run.read("log"), "s3cr3t-worker-value") || strings.Contains(run.out, "s3cr3t-worker-value") {
		t.Error("a client secret reached a command line or the log")
	}
	// The interpreter's secret must be the one its TemporalNamespace minted.
	bad := nsRequest("shop-test", "acme", "web", true)
	bad["interpreterSecret"] = "keycloak-clients"
	run = runTenancy(t, t.TempDir(), kcRequests(bad))
	if strings.Contains(run.effects(), "CLIENT temporal-w-shop-test-interpreter") {
		t.Error("an interpreter client was registered from a Secret that is not its own temporal-w-<h>-interp")
	}
}

// §6.5: a DurableWorker composes nothing that reaches <ns>.adhar, its request
// names no permissions (the reconciler decides them), and a worker request for
// a dotted namespace is refused.
func TestDurableWorkerNeverGrantsTheCanvasNamespace(t *testing.T) {
	docs := dwMustRender(t, "orders-worker", "shop-dev", nil)
	for _, d := range docs {
		b, _ := json.Marshal(d)
		rest := strings.NewReplacer(".adhar-system", "", ".adhar.io", "").Replace(string(b))
		if strings.Contains(rest, ".adhar") {
			t.Errorf("a DurableWorker composed something naming a canvas namespace: %s", b)
		}
	}
	req := dwRequest(t, docs)
	if _, ok := req["permissions"]; ok || req["kind"] != "worker" || req["namespace"] != "shop-dev" {
		t.Errorf("worker request %v: want kind worker for its own namespace and no permissions", req)
	}
	run := runTenancy(t, t.TempDir(), kcRequests(nsRequest("shop-dev", "acme", "web", false), workerRequest("shop-dev.adhar", "x"), workerRequest("shop-dev", "interpreter")))
	if strings.Contains(run.effects(), "CLIENT ") {
		t.Errorf("a worker request for a canvas namespace or named interpreter registered a client:\n%s", run.effects())
	}
	// No worker client where the namespace has no Temporal namespaces.
	run = runTenancy(t, t.TempDir(), kcRequests(workerRequest("other-dev", "w")))
	if strings.Contains(run.effects(), "CLIENT ") {
		t.Error("a worker client was registered for a namespace with no Temporal namespaces")
	}
	// The composition refuses the reserved name and an unwired namespace.
	if _, err := dwRender(t, "interpreter", "shop-dev", nil); err == nil {
		t.Error("a DurableWorker named interpreter rendered")
	}
	if _, err := dwRender(t, "orders-worker", "shop-dev", map[string]any{"adhar.io/organisation": "acme"}); err == nil {
		t.Error("a DurableWorker in a namespace with no adhar.io/temporal-namespace rendered")
	}
}

func dwRender(t *testing.T, name, ns string, labels map[string]any) ([]map[string]any, error) {
	t.Helper()
	if labels == nil {
		labels = map[string]any{"adhar.io/organisation": "acme", "adhar.io/temporal-namespace": ns}
	}
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "DurableWorker",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"parameters": map[string]any{"application": "orders", "workflowTypes": []any{map[string]any{"name": "OrderSaga"}}}},
	}}}}
	return tryRenderGoTemplate(t, withExtras(req, map[string][]map[string]any{"workerNamespace": {nsObj(ns, labels)}}), "compositions", "durableworker", "local.yaml")
}

func dwMustRender(t *testing.T, name, ns string, labels map[string]any) []map[string]any {
	t.Helper()
	docs, err := dwRender(t, name, ns, labels)
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

func dwRequest(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, d := range docs {
		if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && m["kind"] == "ConfigMap" {
			var r map[string]any
			_ = json.Unmarshal([]byte(toString(dig(m, "data", "request.json"))), &r)
			return r
		}
	}
	t.Fatal("the DurableWorker composed no keycloak request")
	return nil
}

// §6.1: the Project composes TemporalNamespaces once the descriptor exists and
// KEEPS composing them after it disappears (INV-T11), never outside adhar-system.
func TestTemporalGateIsSticky(t *testing.T) {
	count := func(docs []map[string]any) int {
		n := 0
		for _, d := range docs {
			if d["kind"] == "TemporalNamespace" {
				n++
			}
		}
		return n
	}
	desc := []map[string]any{{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "adhar-temporal", "namespace": "adhar-system"}}}
	render := func(xrns string, extras map[string][]map[string]any, observed map[string]any) []map[string]any {
		req := tenancyRequest("Project", "shop", projectParams("shop", "acme", "web"))
		req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["namespace"] = xrns
		if observed != nil {
			req["observed"].(map[string]any)["resources"] = observed
		}
		if extras == nil {
			extras = map[string][]map[string]any{}
		}
		extras["applications"] = nil
		docs, err := tryRenderGoTemplate(t, withExtras(req, extras), "compositions", "project", "local.yaml")
		if err != nil {
			t.Fatal(err)
		}
		return docs
	}
	if n := count(render("adhar-system", nil, nil)); n != 0 {
		t.Errorf("descriptor absent and never composed: %d TemporalNamespaces, want 0", n)
	}
	if n := count(render("adhar-system", map[string][]map[string]any{"temporalDescriptor": desc}, nil)); n != 4 {
		t.Errorf("descriptor present: %d TemporalNamespaces, want 4 (home + dev, test, prod)", n)
	}
	observed := map[string]any{"temporal-ns-dev": map[string]any{"resource": map[string]any{"kind": "TemporalNamespace"}}}
	if n := count(render("adhar-system", nil, observed)); n != 4 {
		t.Errorf("descriptor removed after composition: %d TemporalNamespaces, want the same 4 (sticky)", n)
	}
	// The harness hands in whatever it is given; Crossplane only what was asked
	// for. A Project outside adhar-system must ASK for the descriptor, or the
	// condition below never renders on a cluster.
	asked := false
	for _, d := range render("acme", nil, nil) {
		if d["kind"] == "ExtraResources" {
			if _, ok := dig(d, "requirements", "temporalDescriptor").(map[string]any); ok {
				asked = true
			}
		}
	}
	if !asked {
		t.Error("a Project outside adhar-system does not ask for the Temporal descriptor, so it can never say why it has no Temporal namespaces")
	}
	docs := render("acme", map[string][]map[string]any{"temporalDescriptor": desc}, nil)
	if n := count(docs); n != 0 {
		t.Errorf("a Project outside adhar-system composed %d TemporalNamespaces; P6 would refuse them", n)
	}
	found := false
	for _, d := range docs {
		for _, c := range asList(d["conditions"]) {
			if m, _ := c.(map[string]any); m["type"] == "TemporalReady" && m["status"] == "False" {
				found = true
			}
		}
	}
	if !found {
		t.Error("a Project outside adhar-system does not say why it has no Temporal namespaces (TemporalReady=False)")
	}
	// The namespaces the TemporalNamespace composition verifies carry the uid.
	req := tenancyRequest("Project", "shop", projectParams("shop", "acme", "web"))
	req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["uid"] = tnProjectUID
	docs, err := tryRenderGoTemplate(t, withExtras(req, map[string][]map[string]any{"applications": nil, "temporalDescriptor": desc}), "compositions", "project", "local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if d["kind"] == "Environment" {
			if dig(d, "spec", "parameters", "labels", "adhar.io/project-uid") != tnProjectUID ||
				dig(d, "spec", "parameters", "labels", "adhar.io/temporal-namespace") != dig(d, "spec", "parameters", "name") {
				t.Errorf("Environment %v does not label its namespace with the project uid and adhar.io/temporal-namespace", dig(d, "metadata", "name"))
			}
		}
		if d["kind"] == "TemporalNamespace" && dig(d, "spec", "parameters", "tier") == "prod" {
			if g := fmt.Sprint(dig(d, "spec", "parameters", "approverGroups")); g != "[org-acme-admin]" {
				t.Errorf("prod with no approverGroups gets %s; Q-12 says the organisation's admins", g)
			}
		}
	}
	if ns := composedManifest(docs, "Namespace", "shop"); dig(ns, "metadata", "labels", "adhar.io/project-uid") != tnProjectUID {
		t.Error("the home namespace does not carry adhar.io/project-uid")
	}
}

// T-18 / Appendix A #1, the composition half (P6 is the admission half): a
// TemporalNamespace is honoured only as its owning Project composed it.
func TestTenantCannotDeclareATemporalNamespace(t *testing.T) {
	good := tnDefault()
	if _, err := tnRender(t, good, tnCluster(good), nil); err != nil {
		t.Fatalf("the Project's own TemporalNamespace is refused: %v", err)
	}
	cases := map[string]func() (tnSpec, map[string][]map[string]any){
		"in a tenant namespace": func() (tnSpec, map[string][]map[string]any) { s := good; s.xrns = "shop-dev"; return s, tnCluster(s) },
		"no owning Project":     func() (tnSpec, map[string][]map[string]any) { s := good; s.owner = ""; return s, nil },
		"owner uid differs":     func() (tnSpec, map[string][]map[string]any) { s := good; s.ownerUID = "other-uid"; return s, nil },
		"Project missing": func() (tnSpec, map[string][]map[string]any) {
			c := tnCluster(good)
			c["ownerProject"] = nil
			return good, c
		},
		"Project of another organisation": func() (tnSpec, map[string][]map[string]any) {
			c := tnCluster(good)
			c["ownerProject"] = []map[string]any{tnProject("shop", tnProjectUID, "globex", "web")}
			return good, c
		},
		"namespace of another organisation": func() (tnSpec, map[string][]map[string]any) {
			c := tnCluster(good)
			l := tnNamespaceLabels(good)
			l["adhar.io/organisation"] = "globex"
			c["targetNamespace"] = []map[string]any{nsObj(good.ns, l)}
			return good, c
		},
		"namespace of another project": func() (tnSpec, map[string][]map[string]any) {
			c := tnCluster(good)
			l := tnNamespaceLabels(good)
			l["adhar.io/project"] = "billing"
			c["targetNamespace"] = []map[string]any{nsObj(good.ns, l)}
			return good, c
		},
		"namespace of a recreated project (uid)": func() (tnSpec, map[string][]map[string]any) {
			c := tnCluster(good)
			l := tnNamespaceLabels(good)
			l["adhar.io/project-uid"] = "older-uid"
			c["targetNamespace"] = []map[string]any{nsObj(good.ns, l)}
			return good, c
		},
		"namespace with no project label": func() (tnSpec, map[string][]map[string]any) {
			c := tnCluster(good)
			c["targetNamespace"] = []map[string]any{nsObj(good.ns, map[string]any{"adhar.io/organisation": "acme"})}
			return good, c
		},
	}
	for what, mk := range cases {
		s, c := mk()
		docs, err := tnRender(t, s, c, nil)
		if err == nil {
			t.Errorf("%s: rendered (%d documents); it must be refused", what, len(docs))
		}
	}
	// The home namespace of a project named after its organisation carries the
	// organisation's labels only, and is accepted.
	s := good
	s.ns, s.project, s.org, s.env, s.owner = "acme", "acme", "acme", "", "acme"
	c := tnCluster(s)
	c["targetNamespace"] = []map[string]any{nsObj("acme", map[string]any{"adhar.io/organisation": "acme"})}
	if _, err := tnRender(t, s, c, nil); err != nil {
		t.Errorf("the organisation-named project's home namespace is refused: %v", err)
	}
	// Until the namespace and the Project are read, nothing targets the namespace.
	docs := tnMustRender(t, good, nil, nil)
	for _, d := range docs {
		if dig(d, "spec", "forProvider") != nil {
			t.Errorf("composed %v before its owner and namespace were verified", dig(d, "spec", "forProvider", "manifest", "kind"))
		}
	}
}

// INV-T16: reserved names never become Temporal namespaces or roles — in the
// composition, in the provisioner script (before any call) and in the reconciler.
func TestReservedTemporalNamespaceNamesAreRefused(t *testing.T) {
	for _, ns := range []string{"default", "adhar-system", "temporal-system", "temporal-anything", "kube-public", "Shop", "a.b"} {
		s := tnDefault()
		s.ns = ns
		if _, err := tnRender(t, s, tnCluster(s), nil); err == nil {
			t.Errorf("TemporalNamespace for %q rendered", ns)
		}
		run := runTenancy(t, t.TempDir(), kcRequests(nsRequest(ns, "acme", "web", true)))
		if strings.Contains(run.effects(), ":read") || strings.Contains(run.effects(), "CLIENT ") || strings.TrimSpace(run.read("roles")) != "temporal-system:read\ntemporal-system:admin" {
			t.Errorf("the reconciler acted on a request for %q:\n%s", ns, run.effects())
		}
	}
	for _, ns := range []string{"temporal-system", "default", "kube-system", "adhar-system"} {
		calls, code, _ := runProvisioner(t, ns, nil)
		if code != 2 || strings.Contains(calls, "temporal ") || strings.Contains(calls, "wget") {
			t.Errorf("the provisioner for %q exited %d after calls %q; want 2 before any call", ns, code, calls)
		}
	}
}

/* ───────────────────────── the provisioner script, with a fake CLI ───────────────────────── */

// runProvisioner runs the rendered provisioner Job's script with fake `temporal`
// and `wget`. existing maps a Temporal namespace to the uid in its data ("" = no
// uid; absent = not found; "ERR" = the describe call fails).
func runProvisioner(t *testing.T, ns string, existing map[string]string) (calls string, code int, out string) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	s := tnDefault()
	var job map[string]any
	if ns != "" && regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`).MatchString(ns) && !strings.HasPrefix(ns, "kube-") && !strings.HasPrefix(ns, "temporal-") && ns != "default" && ns != "adhar-system" {
		s.ns = ns
	}
	docs := tnMustRender(t, s, tnCluster(s), nil)
	for _, d := range docs {
		if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && m["kind"] == "Job" && strings.HasPrefix(toString(dig(m, "metadata", "name")), "tns-") {
			job = m
		}
	}
	if job == nil {
		t.Fatal("no provisioner Job")
	}
	c := asList(dig(job, "spec", "template", "spec", "containers"))[0].(map[string]any)
	script := toString(asList(c["args"])[0])
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	cred := filepath.Join(dir, "cred")
	_ = os.MkdirAll(cred, 0o755)
	_ = os.WriteFile(filepath.Join(cred, "clientId"), []byte("temporal-provisioner"), 0o600)
	_ = os.WriteFile(filepath.Join(cred, "clientSecret"), []byte("s3cr3t-prov"), 0o600)
	state, _ := json.Marshal(existing)
	_ = os.WriteFile(filepath.Join(dir, "state.json"), state, 0o600)
	_ = os.WriteFile(filepath.Join(bin, "wget"), []byte(`#!/bin/sh
echo "wget $*" >> "$DIR/calls"
while [ $# -gt 0 ]; do case "$1" in -O) out="$2"; shift 2 ;; *) shift ;; esac; done
printf '{"access_token":"tok-123","expires_in":300}' > "$out"
`), 0o755)
	_ = os.WriteFile(filepath.Join(bin, "temporal"), []byte(`#!/bin/sh
echo "temporal $*" >> "$DIR/calls"
[ "$TEMPORAL_API_KEY" = tok-123 ] || { echo "no token" >&2; exit 9; }
case "$1 $2 $3" in
  "operator namespace describe")
    ns="$5"
    v=$(jq -r --arg n "$ns" 'if has($n) then .[$n] else "@absent" end' "$DIR/state.json")
    case "$v" in
      "@absent") echo "Error: Namespace $ns is not found." >&2; exit 1 ;;
      ERR) echo "Error: context deadline exceeded" >&2; exit 1 ;;
      "") printf '{"namespaceInfo":{"name":"%s","data":{}}}\n' "$ns" ;;
      *) printf '{\n  "namespaceInfo": {\n    "name": "%s",\n    "data": {\n      "adhar.io/project-uid": "\\"%s\\""\n    }\n  }\n}\n' "$ns" "$v" ;;
    esac ;;
  "operator namespace create") ns="$5"; jq --arg n "$ns" --arg u "$PROJECT_UID" '.[$n] = $u' "$DIR/state.json" > "$DIR/s.n" && mv "$DIR/s.n" "$DIR/state.json" ;;
esac
exit 0
`), 0o755)
	cmd := exec.Command("sh", "-c", script)
	env := append(os.Environ(), "DIR="+dir, "TMPDIR="+dir, "CRED_DIR="+cred, "PATH="+bin+":"+os.Getenv("PATH"))
	for _, e := range asList(c["env"]) {
		m := e.(map[string]any)
		v := toString(m["value"])
		if m["name"] == "NS" {
			v = ns
		}
		env = append(env, toString(m["name"])+"="+v)
	}
	cmd.Env = env
	b, err := cmd.CombinedOutput()
	code = 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	cb, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(cb), "s3cr3t-prov") || strings.Contains(string(b), "s3cr3t-prov") {
		t.Error("the provisioner's secret reached a command line or the log")
	}
	return string(cb), code, string(b)
}

// T-11: a Temporal namespace that exists without this project's uid — another
// project's, or one with no owner recorded — is refused BEFORE anything changes,
// and "could not describe" is never read as "absent".
func TestProvisionerRefusesANamespaceOwnedByAnotherProject(t *testing.T) {
	for what, existing := range map[string]map[string]string{
		"owned by another project":     {"shop-dev.adhar": "9999-other"},
		"exists with no uid":           {"shop-dev": ""},
		"describe fails (not absence)": {"shop-dev": "ERR"},
	} {
		calls, code, out := runProvisioner(t, "shop-dev", existing)
		if code == 0 || strings.Contains(calls, "namespace create") || strings.Contains(calls, "namespace update") || strings.Contains(calls, "search-attribute") {
			t.Errorf("%s: exit %d, calls:\n%s\n%s", what, code, calls, out)
		}
	}
	calls, code, out := runProvisioner(t, "shop-dev", map[string]string{"shop-dev": tnProjectUID})
	if code != 0 {
		t.Fatalf("its own namespace refused: %d\n%s\n%s", code, calls, out)
	}
	if strings.Count(calls, "namespace create") != 1 || !strings.Contains(calls, "--namespace shop-dev.adhar --retention 72h") ||
		!strings.Contains(calls, `--data adhar.io/project-uid="`+tnProjectUID+`"`) {
		t.Errorf("want exactly shop-dev.adhar created with the uid as JSON text, got:\n%s", calls)
	}
	if strings.Count(calls, "search-attribute create") != 10 {
		t.Errorf("want 7 + 3 search attributes, got:\n%s", calls)
	}
}

/* ───────────────────────── revocation: sweeper and reconciler ───────────────────────── */

func sweeperScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(platformStackDir(t), "packages", "application", "temporal", "manifests", "platform", "sweeper.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Split(string(b), "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(d), &m) == nil && m["kind"] == "ConfigMap" {
			return toString(dig(m, "data", "sweep.sh"))
		}
	}
	t.Fatal("no sweep.sh")
	return ""
}

// runSweep runs sweep.sh once with fake kubectl, temporal and curl. xrs is the
// declared namespaces (nil = the list fails).
func runSweep(t *testing.T, dir string, xrs []string, temporalNamespaces map[string]string) (int, string) {
	t.Helper()
	for _, b := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("no %s", b)
		}
	}
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	cred := filepath.Join(dir, "cred")
	_ = os.MkdirAll(cred, 0o755)
	_ = os.WriteFile(filepath.Join(cred, "clientId"), []byte("temporal-provisioner"), 0o600)
	_ = os.WriteFile(filepath.Join(cred, "clientSecret"), []byte("s3cr3t-prov"), 0o600)
	var items []any
	for _, ns := range xrs {
		items = append(items, map[string]any{"spec": map[string]any{"parameters": map[string]any{"namespace": ns}}})
	}
	xb, _ := json.Marshal(map[string]any{"items": items})
	_ = os.WriteFile(filepath.Join(dir, "xrs.json"), xb, 0o600)
	fail := ""
	if xrs == nil {
		fail = "1"
	}
	var list []any
	for name, uid := range temporalNamespaces {
		data := map[string]any{}
		if uid != "" {
			data["adhar.io/project-uid"] = `"` + uid + `"`
		}
		list = append(list, map[string]any{"namespaceInfo": map[string]any{"name": name, "state": "NAMESPACE_STATE_REGISTERED", "data": data}})
	}
	lb, _ := json.Marshal(map[string]any{"namespaces": list, "nextPageToken": ""})
	_ = os.WriteFile(filepath.Join(dir, "tlist.json"), lb, 0o600)
	_ = os.WriteFile(filepath.Join(bin, "kubectl"), []byte(`#!/bin/bash
case "$*" in
  *"get temporalnamespaces"*) [ -n "$XR_FAIL" ] && exit 1; cat "$DIR/xrs.json" ;;
  *"get configmap temporal-tenancy-sweeper-state"*) cat "$DIR/state" 2>/dev/null ;;
  *"create configmap"*) for a in "$@"; do case "$a" in --from-literal=absent.json=*) printf '%s' "${a#--from-literal=absent.json=}" ;; esac; done ;;
  *"apply -f -"*) cat > "$DIR/state" ;;
esac
`), 0o755)
	_ = os.WriteFile(filepath.Join(bin, "curl"), []byte(`#!/bin/bash
echo "curl $*" >> "$DIR/curl"
for a in "$@"; do case "$a" in
  */update) echo "UPDATE $a" >> "$DIR/effects"; echo 200; exit 0 ;;
  */api/v1/namespaces\?*) [ -n "$TLIST_FAIL" ] && exit 22; cat "$DIR/tlist.json"; exit 0 ;;
esac; done
echo '{"access_token":"tok-123"}'
`), 0o755)
	cmd := exec.Command("bash", "-c", sweeperScript(t))
	cmd.Env = append(os.Environ(), "DIR="+dir, "TMPDIR="+dir, "CRED_DIR="+cred, "XR_FAIL="+fail,
		"PATH="+bin+":"+os.Getenv("PATH"), "HTTP_API=https://fe:7243", "TEMPORAL_TLS_CA_PATH=/ca", "TOKEN_URL=http://kc/token")
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "s3cr3t-prov") {
		t.Error("the provisioner secret reached the sweeper's log")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "curl"))
	if strings.Contains(string(b), "s3cr3t-prov") {
		t.Error("the provisioner secret reached curl's command line")
	}
	return code, string(out)
}

// T-20 / D-23 / D-39: a deleted project's Temporal namespaces are deprecated and
// its roles and clients removed within TWO runs — never on one, never when the
// list could not be read, never on an empty list while owned objects exist.
func TestDeletingAProjectRevokesItsTemporalRoles(t *testing.T) {
	owned := map[string]string{"shop-dev": tnProjectUID, "shop-dev.adhar": tnProjectUID, "keep-dev": "u2", "keep-dev.adhar": "u2", "airbyte": ""}
	effects := func(dir string) string { b, _ := os.ReadFile(filepath.Join(dir, "effects")); return string(b) }

	dir := t.TempDir()
	if code, out := runSweep(t, dir, []string{"keep-dev"}, owned); code != 0 || effects(dir) != "" {
		t.Fatalf("first sweep without shop-dev's XR deprecated something (exit %d):\n%s\n%s", code, effects(dir), out)
	}
	if code, out := runSweep(t, dir, []string{"keep-dev"}, owned); code != 0 {
		t.Fatalf("second sweep failed: %d\n%s", code, out)
	}
	got := effects(dir)
	for _, ns := range []string{"shop-dev", "shop-dev.adhar"} {
		if !strings.Contains(got, "/api/v1/namespaces/"+ns+"/update") {
			t.Errorf("after two sweeps %s was not deprecated:\n%s", ns, got)
		}
	}
	if strings.Contains(got, "keep-dev") || strings.Contains(got, "airbyte") {
		t.Errorf("the sweeper deprecated a namespace that is still declared, or one it does not own:\n%s", got)
	}
	// Could not ask, or asked and got nothing while owned namespaces exist: refuse.
	for what, xrs := range map[string][]string{"the XR list fails": nil, "the XR list is empty": {}} {
		d := t.TempDir()
		runSweep(t, d, xrs, owned)
		code, out := runSweep(t, d, xrs, owned)
		if code == 0 || effects(d) != "" || !strings.Contains(out, "TemporalSweeperRefused") {
			t.Errorf("%s: exit %d, deprecated:\n%s\n%s", what, code, effects(d), out)
		}
	}

	// Keycloak: the requests for shop-dev disappear with the XR.
	kd := t.TempDir()
	runTenancy(t, kd, kcRequests(nsRequest("shop-dev", "acme", "web", true), nsRequest("keep-dev", "acme", "web", false), workerRequest("shop-dev", "orders-worker")))
	only := kcRequests(nsRequest("keep-dev", "acme", "web", false))
	run := runTenancy(t, kd, only)
	if strings.Contains(run.effects(), "DELETED") {
		t.Fatalf("one run without a request already removed something:\n%s", run.effects())
	}
	run = runTenancy(t, kd, only)
	for _, want := range []string{"DELETED-ROLE shop-dev:read", "DELETED-ROLE shop-dev.adhar:read", "DELETED-CLIENT temporal-w-shop-dev-interpreter", "DELETED-CLIENT temporal-w-shop-dev-orders-worker"} {
		if !strings.Contains(run.effects(), want) {
			t.Errorf("after two runs: missing %q in\n%s", want, run.effects())
		}
	}
	if strings.Contains(run.effects(), "DELETED-ROLE keep-dev") || strings.Contains(run.effects(), "DELETED-ROLE temporal-system") {
		t.Errorf("removed a role still requested, or a static one:\n%s", run.effects())
	}
	// An empty or unreadable request list never removes anything.
	for what, env := range map[string][]string{"empty list": nil, "list fails": {"LIST_FAILS=1"}} {
		d := t.TempDir()
		runTenancy(t, d, kcRequests(nsRequest("keep-dev", "acme", "web", true)))
		runTenancy(t, d, kcRequests(), env...)
		r := runTenancy(t, d, kcRequests(), env...)
		if strings.Contains(r.effects(), "DELETED") {
			t.Errorf("%s: the reconciler removed roles or clients:\n%s", what, r.effects())
		}
	}
}

/* ───────────────────────── credentials ───────────────────────── */

// INV-T6 / F-15: Temporal credentials never travel through the organisation's
// store. The interpreter's lives in adhar-system, a worker's in its own
// namespace; both are minted by a generator.
func TestTemporalWorkerCredentialsAreNamespaceLocal(t *testing.T) {
	s := tnDefault()
	docs := tnMustRender(t, s, tnCluster(s), nil)
	es := composedManifest(docs, "ExternalSecret", "temporal-w-"+tnHash(s.ns)+"-interp")
	if es == nil || dig(es, "metadata", "namespace") != "adhar-system" || dig(es, "spec", "secretStoreRef") != nil ||
		!strings.Contains(fmt.Sprint(dig(es, "spec", "dataFrom")), "Password") {
		t.Errorf("the interpreter's secret must be generated in adhar-system, from no store: %v", es)
	}
	if dep := composedManifest(docs, "Deployment", "interp-"+tnHash(s.ns)); dep == nil || dig(dep, "metadata", "namespace") != "adhar-system" {
		t.Error("the interpreter does not run in adhar-system (D-37)")
	}
	// The interpreter's Role in the tenant namespace grants no Secret access.
	role := composedManifest(docs, "Role", "adhar-interpreter")
	if role == nil || strings.Contains(fmt.Sprint(role["rules"]), "secrets") {
		t.Errorf("the interpreter's Role in %s: %v (it must exist and grant no secrets)", s.ns, role)
	}
	dw := dwMustRender(t, "orders-worker", "shop-dev", nil)
	for _, d := range append(docs, dw...) {
		b, _ := json.Marshal(d)
		if strings.Contains(string(b), "tenant-acme") || strings.Contains(string(b), `"tenant-`) {
			t.Errorf("a Temporal credential references the organisation's store: %s", b)
		}
	}
	for _, d := range dw {
		if d["kind"] == "ExternalSecret" {
			if dig(d, "metadata", "namespace") != "shop-dev" || dig(d, "spec", "secretStoreRef") != nil {
				t.Errorf("the worker's secret must be generated in its own namespace: %v", d)
			}
		}
		if d["kind"] == "Role" {
			rules := fmt.Sprint(d["rules"])
			if !strings.Contains(rules, "resourceNames:[temporal-w-orders-worker]") || !strings.Contains(rules, "verbs:[get]") {
				t.Errorf("the keycloak reconciler's read grant must be `get` on exactly the worker's Secret: %v", rules)
			}
		}
	}
}

/* ───────────────────────── admission and Argo CD ───────────────────────── */

// The tenancy-request policy fails CLOSED, so it may match nothing but request
// ConfigMaps: an objectSelector on the label, ConfigMaps only.
func TestTemporalTenancyRequestPolicyMatchesOnlyRequests(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(platformStackDir(t), "packages", "security", "keycloak", "manifests", "temporal-tenancy-policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	for _, d := range strings.Split(string(b), "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(d), &m) == nil && m["kind"] == "ValidatingPolicy" {
			p = m
		}
	}
	if p == nil {
		t.Fatal("no ValidatingPolicy in temporal-tenancy-policy.yaml")
	}
	if dig(p, "spec", "failurePolicy") != "Fail" {
		t.Error("the tenancy-request policy must fail closed")
	}
	if sel := fmt.Sprint(dig(p, "spec", "matchConstraints", "objectSelector")); sel != "map[matchLabels:map[adhar.io/temporal-tenancy-request:true]]" {
		t.Errorf("objectSelector %s: without it a Kyverno outage would refuse every ConfigMap write in the cluster", sel)
	}
	rules := asList(dig(p, "spec", "matchConstraints", "resourceRules"))
	if len(rules) != 1 || fmt.Sprint(dig(rules[0].(map[string]any), "resources")) != "[configmaps]" ||
		fmt.Sprint(dig(rules[0].(map[string]any), "apiGroups")) != "[]" {
		t.Errorf("resourceRules %v: want ConfigMaps only", rules)
	}
	if !strings.Contains(fmt.Sprint(p["spec"]), "system:serviceaccount:adhar-system:provider-kubernetes") {
		t.Error("the policy does not admit provider-kubernetes, the only legitimate writer")
	}
	if !failClosedPolicies["adhar-temporal-tenancy-request-origin"] {
		t.Error("adhar-temporal-tenancy-request-origin is not on the DEC-4 fail-closed list")
	}
}

// §5.11: Argo CD calls an unknown kind Healthy the moment it exists, so both
// composite kinds need a health check in BOTH values files (the generated
// install manifests follow on regeneration). The Lua is run, not just grepped.
func TestTemporalKindsHaveArgoCDHealthChecks(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	lua, _ := exec.LookPath("lua")
	for _, f := range []string{"hack/argocd/values.yaml", "hack/argocd/values-ha.yaml"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"TemporalNamespace", "DurableWorker"} {
			key := "resource.customizations.health.platform.adhar.io_" + kind + ": |"
			i := strings.Index(string(b), key)
			if i < 0 {
				t.Errorf("%s declares no Argo CD health check for %s", f, kind)
				continue
			}
			body := luaBlock(string(b)[i+len(key):])
			if lua == "" {
				continue
			}
			for _, c := range []struct{ conds, want string }{
				{`{ {type="Ready", status="True"}, {type="Synced", status="True"} }`, "Healthy"},
				{`{ {type="Ready", status="False", reason="Creating"} }`, "Progressing"},
				{`{ {type="Synced", status="False", reason="ReconcileError", message="refused"} }`, "Degraded"},
			} {
				prog := "local obj = {status = {conditions = " + c.conds + "}}\nlocal function hc()\n" + body + "\nend\nprint(hc().status)\n"
				out, err := exec.Command(lua, "-e", prog).CombinedOutput()
				if err != nil || strings.TrimSpace(string(out)) != c.want {
					t.Errorf("%s %s with %s: got %q (%v), want %s", f, kind, c.conds, out, err, c.want)
				}
			}
		}
	}
	// The generated manifests only change when the generator runs (hack/argocd,
	// with the user's approval); until then this says what is pending.
	for _, f := range []string{"platform/controllers/adharplatform/resources/argocd/install.yaml", "platform/controllers/adharplatform/resources/argocd/install-ha.yaml"} {
		b, _ := os.ReadFile(filepath.Join(root, f))
		if !bytes.Contains(b, []byte("platform.adhar.io_TemporalNamespace")) {
			t.Logf("PENDING: %s has no TemporalNamespace/DurableWorker health check until hack/argocd is regenerated", f)
		}
	}
}

// luaBlock returns the indented block scalar that follows a `key: |` line.
func luaBlock(rest string) string {
	var lines []string
	for i, l := range strings.Split(rest, "\n") {
		if i == 0 {
			continue
		}
		if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "      ") {
			break
		}
		lines = append(lines, l)
	}
	return strings.Join(lines, "\n")
}

/* ───────────────────────── the real function containers ───────────────────────── */

// The checked-in fixtures render through `crossplane render` exactly as the
// in-process template engine renders them.
func TestTemporalCompositionsRenderWithCrossplane(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping `crossplane render`")
	}
	bin, err := exec.LookPath("crossplane")
	if err != nil {
		t.Skip("the crossplane CLI is not installed")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("Docker is not available")
	}
	for _, c := range []struct{ fixture, composition string }{
		{"temporalnamespace", "compositions/temporalnamespace/local.yaml"},
		{"durableworker", "compositions/durableworker/local.yaml"},
	} {
		fx := filepath.Join("testdata", c.fixture)
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(bin, "render", filepath.Join(fx, "xr.yaml"), filepath.Join(controlPlaneDir(t), c.composition),
			filepath.Join(bjFixtureDir, "functions.yaml"), "--required-resources="+filepath.Join(fx, "required-resources.yaml"))
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := runRender(cmd); err != nil {
			t.Fatalf("%s: crossplane render: %v\n%s", c.fixture, err, stderr.String())
		}
		names := map[string]bool{}
		for _, d := range strings.Split(stdout.String(), "\n---") {
			var m map[string]any
			if yaml.Unmarshal([]byte(d), &m) == nil {
				if n, _ := dig(m, "metadata", "annotations", "crossplane.io/composition-resource-name").(string); n != "" {
					names[n] = true
				}
			}
		}
		want := map[string][]string{
			"temporalnamespace": {"provisioner", "keycloak-request", "sa-step", "sa-resource", "ca", "request-quota", "interp-role", "interp-rolebinding", "interp-sa", "interp-secret", "interp-deployment", "interp-podmonitor", "interp-egress"},
			"durableworker":     {"secret", "secret-generator", "env", "keycloak-read", "keycloak-read-binding", "podmonitor", "rules", "egress", "keycloak-request"},
		}[c.fixture]
		for _, w := range want {
			if !names[w] {
				t.Errorf("%s: crossplane render composed no %s (composed %v)", c.fixture, w, names)
			}
		}
	}
}
