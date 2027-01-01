package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Metabase (and the console's Decide pages) showed only its Sample Database.
// metabase-database-sync enrols application databases — and the console's SQL
// Editor runs through Metabase's ADMIN session, so every registered database is
// queryable by every console user. These pin the properties that make that safe.
func TestMetabaseDatabaseSyncIsScopedAndReadOnly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "stack", "packages", "data", "metabase", "manifests", "database-sync.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for what, want := range map[string]string{
		"platform databases (Keycloak, console) are out unless opted in":   `return ns != PLATFORM_NS or labels.get("adhar.io/bi") == "true"`,
		"the role is read-only by construction":                            `"inRoles": ["pg_read_all_data"]`,
		"a team's own managed roles are never overwritten":                 "it declares managed roles of its own",
		"entries are keyed on the connection, not the dropped description": `if det.get("user") != ROLE or not host.endswith(".svc.cluster.local")`,
		"duplicates are cleaned up":                                        `log(f"removed duplicate entry`,
		"the job cannot list Secrets":                                      `verbs: ["get", "create"]`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("database-sync: %s (missing %q)", what, want)
		}
	}
	if strings.Contains(s, `resources: ["secrets"]
    verbs: ["get", "list"`) {
		t.Error("database-sync must not list Secrets cluster-wide")
	}
}

// The lakehouse reaches Metabase through Trino. Three things must agree, and
// each fails silently on its own: the sync registers Trino's iceberg catalog as
// the `metabase` user; Trino makes that user read-only (the console's SQL
// Editor runs as Metabase's admin, so a writable lakehouse would be writable by
// every console user); and Trino accepts the presto-jdbc driver's X-Presto-*
// headers. Checked in values.yaml AND the rendered install.yaml, because the
// rendered file is what Argo CD applies and regenerating it is how a hand-edit
// disappears.
func TestTheLakehouseReachesMetabaseReadOnly(t *testing.T) {
	read := func(parts ...string) string {
		raw, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "stack", "packages", "data"}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	sync := read("metabase", "manifests", "database-sync.yaml")
	for what, want := range map[string]string{
		"registers through the bundled presto-jdbc driver": `"engine": "presto-jdbc"`,
		"points at Trino's iceberg catalog":                `"catalog": "iceberg"`,
		"connects as the read-only Trino user":             `TRINO_USER = "metabase"`,
		"can tell whether Trino is installed":              `resourceNames: ["trino"]`,
	} {
		if !strings.Contains(sync, want) {
			t.Errorf("database-sync: %s (missing %q)", what, want)
		}
	}
	readOnly := `{"user": "metabase", "catalog": ".*", "allow": "read-only"}`
	for _, f := range [][]string{{"trino", "values.yaml"}, {"trino", "manifests", "install.yaml"}} {
		s := read(f...)
		if !strings.Contains(s, "protocol.v1.alternate-header-name=Presto") {
			t.Errorf("%s: Trino must accept presto-jdbc's X-Presto-* headers", filepath.Join(f...))
		}
		// Behind the Gateway and the oauth2-proxy every request carries
		// X-Forwarded-*; without this Trino answers 406 to the whole UI.
		if !strings.Contains(s, "http-server.process-forwarded=true") {
			t.Errorf("%s: Trino must process X-Forwarded-* headers or it rejects every proxied request (406)", filepath.Join(f...))
		}
		if !strings.Contains(strings.ReplaceAll(s, `\"`, `"`), readOnly) {
			t.Errorf("%s: the metabase user must be read-only on every catalog", filepath.Join(f...))
		}
	}
}

// CloudNativePG 1.31 stopped letting PUBLIC connect to a new cluster's
// application database (datacl `=T/app`), and pg_read_all_data carries no
// CONNECT, so Metabase was refused on every cluster created since ("User does
// not have CONNECT privilege") and the sync failed every run. The job grants
// it through a CloudNativePG Database object, never SQL. Runs the real
// sync.py against a fake Kubernetes API and a fake Metabase.
func TestMetabaseDatabaseSyncGrantsConnectBeforeRegistering(t *testing.T) {
	python3, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "stack", "packages", "data", "metabase", "manifests", "database-sync.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var script string
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var cm struct {
			Kind string            `yaml:"kind"`
			Data map[string]string `yaml:"data"`
		}
		if yaml.Unmarshal([]byte(doc), &cm) == nil && cm.Kind == "ConfigMap" && cm.Data["sync.py"] != "" {
			script = cm.Data["sync.py"]
		}
	}
	if script == "" {
		t.Fatal("database-sync.yaml has no ConfigMap with sync.py")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sync.py"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "harness.py"), []byte(metabaseSyncHarness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(python3, "-I", filepath.Join(dir, "harness.py"), filepath.Join(dir, "sync.py")).CombinedOutput()
	if err != nil {
		t.Fatalf("harness: %v\n%s", err, out)
	}
	var res map[string]struct {
		Result  any              `json:"result"`
		Posts   []map[string]any `json:"posts"`
		MBPosts int              `json:"mbPosts"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("harness output: %v\n%s", err, out)
	}

	fresh := res["fresh"]
	if fresh.Result != false || len(fresh.Posts) != 1 {
		t.Fatalf("fresh cluster: result %v, %d Database objects created; want one created and the entry held back", fresh.Result, len(fresh.Posts))
	}
	db := fresh.Posts[0]
	spec, _ := db["spec"].(map[string]any)
	meta, _ := db["metadata"].(map[string]any)
	if dig(spec, "cluster", "name") != "shop-db" || spec["name"] != "shop" || spec["owner"] != "shopper" {
		t.Errorf("the Database object targets %v/%v owned by %v, want cluster shop-db, database shop, owner shopper (the cluster's own, or CloudNativePG would change it)",
			dig(spec, "cluster", "name"), spec["name"], spec["owner"])
	}
	if spec["databaseReclaimPolicy"] != "retain" {
		t.Errorf("databaseReclaimPolicy = %v, want retain: removing the grant must never drop the team's database", spec["databaseReclaimPolicy"])
	}
	if c, _ := dig(spec, "permissions", "connect").([]any); len(c) != 1 || dig(c[0].(map[string]any), "name") != "bi_reader" {
		t.Errorf("permissions.connect = %v, want exactly bi_reader", dig(spec, "permissions", "connect"))
	}
	if refs, _ := meta["ownerReferences"].([]any); len(refs) != 1 || dig(refs[0].(map[string]any), "uid") != "u-1" {
		t.Errorf("ownerReferences = %v, want the Cluster, so the grant goes with it", meta["ownerReferences"])
	}
	for name, want := range map[string]any{"applied": true, "pending": false, "foreign-granted": true} {
		if r := res[name]; r.Result != want || len(r.Posts) != 0 {
			t.Errorf("%s: result %v with %d Database objects created, want %v and none", name, r.Result, len(r.Posts), want)
		}
	}
	if r := res["foreign"]; r.Result != nil || len(r.Posts) != 0 {
		t.Errorf("a database another Database object manages: result %v, %d created; want it skipped and left alone", r.Result, len(r.Posts))
	}
	if r := res["other-db"]; r.Result != false || len(r.Posts) != 1 {
		t.Errorf("a Database object for another database of the cluster: result %v, %d created; want ours created", r.Result, len(r.Posts))
	}
	if r := res["main-pending"]; r.MBPosts != 0 {
		t.Errorf("the job registered the database in Metabase before CONNECT was granted (%d POST /api/database); every run then failed", r.MBPosts)
	}
	if r := res["main-granted"]; r.MBPosts != 1 {
		t.Errorf("with the role and the grant in place the job registered %d databases, want 1", r.MBPosts)
	}
}

const metabaseSyncHarness = `
import json, os, sys
src = open(sys.argv[1]).read()
src = src.replace('TOKEN = open(f"{SA}/token").read().strip()', 'TOKEN = "t"')
src = src.replace('CTX = ssl.create_default_context(cafile=f"{SA}/ca.crt")', 'CTX = None')
src = src.replace("sys.exit(main())", "")
os.environ["MB_URL"] = "http://metabase.test"
os.environ["MB_USER"] = "admin@test"
os.environ["MB_PASSWORD"] = "p"

def cluster(db=None, owner=None):
    initdb = {}
    if db: initdb["database"] = db
    if owner: initdb["owner"] = owner
    return {"metadata": {"namespace": "shop-dev", "name": "shop-db", "uid": "u-1"},
            "spec": {"bootstrap": {"initdb": initdb},
                     "managed": {"roles": [{"name": "bi_reader"}]}},
            "status": {"managedRolesStatus": {"byStatus": {"reconciled": ["bi_reader"]}}}}

def database(name, db, applied, connect=None):
    spec = {"cluster": {"name": "shop-db"}, "name": db, "owner": "shopper"}
    if connect: spec["permissions"] = {"connect": [{"name": n} for n in connect]}
    return {"metadata": {"name": name}, "spec": spec, "status": {"applied": applied}}

def run(items, call="ensure", c=None):
    g = {"__name__": "sync"}
    exec(compile(src, "sync.py", "exec"), g)
    posts, mbposts = [], []
    def k8s(method, path, body=None, ctype=None):
        if method == "GET" and path.endswith("/databases"): return 200, {"items": items}
        if method == "POST" and path.endswith("/databases"): posts.append(body); return 201, {}
        if method == "GET" and path == "/apis/postgresql.cnpg.io/v1/clusters": return 200, {"items": [c]}
        if method == "GET" and "/secrets/" in path: return 200, {"data": {"password": "cA=="}}
        if method == "GET" and path.endswith("/services/trino"): return 404, {}
        return 404, {}
    def mb(method, path, body=None):
        if path == "/api/session": return 200, {"id": "s"}
        if method == "GET" and path == "/api/database": return 200, {"data": []}
        if method == "POST" and path == "/api/database": mbposts.append(body); return 200, {}
        return 200, {}
    g["k8s"], g["mb"], g["log"] = k8s, mb, (lambda *a: None)
    if call == "ensure":
        result = g["ensure_connect"](c or cluster("shop", "shopper"), "shop")
    else:
        result = g["main"]()
    return {"result": result, "posts": posts, "mbPosts": len(mbposts)}

out = {
    "fresh": run([]),
    "applied": run([database("shop-db-bi-reader", "shop", True)]),
    "pending": run([database("shop-db-bi-reader", "shop", False)]),
    "foreign": run([database("team-owned", "shop", True)]),
    "foreign-granted": run([database("team-owned", "shop", True, ["bi_reader"])]),
    "other-db": run([database("team-owned", "reports", True)]),
    "main-pending": run([], "main", cluster("shop", "shopper")),
    "main-granted": run([database("shop-db-bi-reader", "shop", True)], "main", cluster("shop", "shopper")),
}
print(json.dumps(out))
`
