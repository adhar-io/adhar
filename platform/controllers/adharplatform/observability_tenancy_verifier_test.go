package adharplatform

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/yaml"
)

// hack/verify-observability-tenancy.sh proves design 0030 (ADR-0031) at the
// reader on a live cluster. It cannot be run in CI, so these two tests hold it
// to the stack instead:
//
//   - TestTheObservabilityTenancyVerifierMatchesTheStack pins every name, port,
//     header and ConfigMap key in the script's assumptions block to the
//     manifests and the reconciler, so a rename breaks CI and not the live run.
//   - TestTheObservabilityTenancyVerifierProvesIsolation runs the script against
//     a fake kubectl that serves the stack's REAL manifests and the reconciler's
//     REAL output, with an HTTP server answering as Mimir, Loki, Tempo and
//     Grafana would. An isolated platform must pass every check; each kind of
//     leak must make the matching check FAIL and the script exit non-zero.
const (
	obsVerifierScript = "../../../hack/verify-observability-tenancy.sh"
	obsVerifierFake   = "testdata/obs-tenancy-verifier/kubectl.py"
	obsTenantsDir     = "observability/mimir/tenants"
	obsTenancyNetwork = "manifests/tenancy-network.yaml"
)

func obsVerifierAssumptions(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(obsVerifierScript)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	start, end := strings.Index(s, "# >>> assumptions"), strings.Index(s, "# <<< assumptions")
	if start < 0 || end < start {
		t.Fatalf("%s has no `# >>> assumptions` … `# <<< assumptions` block", obsVerifierScript)
	}
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^([A-Z0-9_]+)="([^"]*)"$`).FindAllStringSubmatch(s[start:end], -1) {
		out[m[1]] = m[2]
	}
	if len(out) < 40 {
		t.Fatalf("the assumptions block parsed to %d entries; every line must be NAME=\"value\"", len(out))
	}
	return out
}

// obsReconcilerFacts runs the reconciler's own pure functions for a namespace
// list: what it would publish, and the constants it publishes under.
func obsReconcilerFacts(t *testing.T, namespaces []map[string]any) map[string]any {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	in, _ := json.Marshal(namespaces)
	cmd := exec.Command(py, "-B", "-c", `
import json, sys
sys.path.insert(0, ".")
import reconcile as r
orgs = r.organisations(json.load(sys.stdin))[0]
grafana_orgs = {o: i + 2 for i, o in enumerate(sorted(set(orgs) | {r.PLATFORM}))}
print(json.dumps({
    "orgs": orgs, "grafana_orgs": grafana_orgs, "platform": r.PLATFORM,
    "org_labels": list(r.ORG_LABELS), "grafana_url": r.GRAFANA_URL,
    "grafana_deployment": r.GRAFANA_DEPLOYMENT,
    "datasources_cm": r.DATASOURCES_CONFIGMAP, "org_mapping_cm": r.ORG_MAPPING_CONFIGMAP,
    "services": [r.MIMIR_SERVICE, r.LOKI_SERVICE, r.TEMPO_SERVICE],
    "federated": r.tenant_header("legacy", ["acme"]),
    "datasources": r.render_datasources(orgs, True, True, True, grafana_orgs),
    "mapping": r.org_mapping(grafana_orgs),
}))`)
	cmd.Dir = filepath.Join(stackPackagesDir(t), filepath.FromSlash(obsTenantsDir))
	cmd.Stdin = strings.NewReader(string(in))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("reconcile.py: %v", err)
	}
	var facts map[string]any
	if err := json.Unmarshal(out, &facts); err != nil {
		t.Fatal(err)
	}
	return facts
}

// obsStackDocs is every document of the files the verifier reads objects from.
func obsStackDocs(t *testing.T) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, f := range []string{
		mimirInstall, mimirTenantRouter, observabilityTenants, mimirBatchAlerts,
		"observability/mimir/manifests/sso.yaml", "observability/mimir/" + obsTenancyNetwork,
		lokiInstall, "observability/loki-stack/manifests/sso.yaml", "observability/loki-stack/" + obsTenancyNetwork,
		tempoInstall, "observability/tempo/manifests/sso.yaml", "observability/tempo/" + obsTenancyNetwork,
		kubePromInstall, "observability/kube-prometheus/" + obsTenancyNetwork,
		alloyHubEndpoints,
	} {
		docs = append(docs, obsDocs(t, f)...)
	}
	return docs
}

func obsFind(docs []map[string]any, kind, name string) map[string]any {
	for _, d := range docs {
		if d["kind"] == kind && obsDig(d, "metadata", "name") == name {
			return d
		}
	}
	return nil
}

// obsServiceURL checks that a cluster URL names a Service in a that serves its port.
func obsServiceURL(t *testing.T, docs []map[string]any, ns, raw, wantService string) (*url.URL, map[string]any) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		t.Fatalf("%s is not an http URL", raw)
	}
	svcName, rest, _ := strings.Cut(u.Hostname(), ".")
	if rest != ns+".svc.cluster.local" {
		t.Errorf("%s is not a Service in %s", raw, ns)
	}
	if wantService != "" && svcName != wantService {
		t.Errorf("%s names Service %s, the script's own name for it is %s", raw, svcName, wantService)
	}
	port := 80
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	}
	svc := obsFind(docs, "Service", svcName)
	if svc == nil {
		t.Errorf("%s: no Service %s in the stack", raw, svcName)
		return u, nil
	}
	var ports []string
	for _, p := range obsDig(svc, "spec", "ports").([]any) {
		ports = append(ports, fmt.Sprint(obsDig(p, "port")))
	}
	if !slices.Contains(ports, strconv.Itoa(port)) {
		t.Errorf("%s: Service %s serves ports %v, not %d", raw, svcName, ports, port)
	}
	return u, svc
}

func TestTheObservabilityTenancyVerifierMatchesTheStack(t *testing.T) {
	a := obsVerifierAssumptions(t)
	docs := obsStackDocs(t)
	ns := a["NS"]
	if ns != "adhar-system" {
		t.Errorf("NS = %s, want adhar-system (ADR-0011)", ns)
	}
	if a["PLATFORM_TENANT"] != obsPlatformTenant {
		t.Errorf("PLATFORM_TENANT = %s, want %s", a["PLATFORM_TENANT"], obsPlatformTenant)
	}

	// The reconciler: the names it publishes under, and the URLs its staff
	// datasources read (the verifier reads the same backends).
	facts := obsReconcilerFacts(t, []map[string]any{
		{"metadata": map[string]any{"name": "acme-dev", "labels": map[string]any{"adhar.io/organisation": "acme"}}},
	})
	for key, want := range map[string]string{
		"platform": a["PLATFORM_TENANT"], "datasources_cm": a["DATASOURCES_CONFIGMAP"],
		"org_mapping_cm": a["ORG_MAPPING_CONFIGMAP"], "grafana_url": a["GRAFANA_URL"],
		"grafana_deployment": a["GRAFANA_DEPLOYMENT"],
		"federated":          strings.Join([]string{a["PLATFORM_TENANT"], "legacy", "acme"}, a["FEDERATION_SEPARATOR"]),
	} {
		if got := fmt.Sprint(facts[key]); got != want {
			t.Errorf("reconcile.py %s = %q, the verifier assumes %q", key, got, want)
		}
	}
	if got := strings.Join(toStrings(facts["org_labels"]), " "); got != a["ORG_LABELS"] {
		t.Errorf("reconcile.py ORG_LABELS = %q, the verifier assumes %q (the order decides a namespace's organisation)", got, a["ORG_LABELS"])
	}
	if got := strings.Join(toStrings(facts["services"]), " "); got != strings.Join([]string{a["MIMIR_SERVICE"], a["LOKI_SERVICE"], a["TEMPO_SERVICE"]}, " ") {
		t.Errorf("reconcile.py backend Services = %s", got)
	}
	var rendered struct {
		Datasources []struct {
			UID      string         `json:"uid"`
			URL      string         `json:"url"`
			OrgID    int            `json:"orgId"`
			JSONData map[string]any `json:"jsonData"`
		} `json:"datasources"`
	}
	if err := json.Unmarshal([]byte(fmt.Sprint(facts["datasources"])), &rendered); err != nil {
		t.Fatal(err)
	}
	urls := map[string]string{"mimir": a["MIMIR_URL"], "loki": a["LOKI_URL"], "tempo": a["TEMPO_URL"]}
	var uids []string
	for _, d := range rendered.Datasources {
		if d.OrgID == 0 {
			uids = append(uids, d.UID)
		}
		if d.URL != urls[d.UID] {
			t.Errorf("the reconciler's %s datasource reads %s; the verifier reads %s", d.UID, d.URL, urls[d.UID])
		}
		if h := d.JSONData["httpHeaderName1"]; h != a["TENANT_HEADER"] {
			t.Errorf("the reconciler's %s datasource sends %v, the verifier %s", d.UID, h, a["TENANT_HEADER"])
		}
	}
	if strings.Join(uids, " ") != a["DATASOURCE_UIDS"] {
		t.Errorf("the reconciler renders datasources %v, the verifier expects %s", uids, a["DATASOURCE_UIDS"])
	}
	script := readStackFile(t, observabilityTenantsScript)
	for _, key := range []string{a["DATASOURCES_KEY"] + `": datasources}`, a["ORG_MAPPING_KEY"] + `": mapping}`} {
		if !strings.Contains(script, `"`+key) {
			t.Errorf("reconcile.py does not write ConfigMap key %q", strings.Split(key, `"`)[0])
		}
	}

	// Every URL names a Service that serves its port.
	obsServiceURL(t, docs, ns, a["MIMIR_URL"], a["MIMIR_SERVICE"])
	obsServiceURL(t, docs, ns, a["LOKI_URL"], a["LOKI_SERVICE"])
	obsServiceURL(t, docs, ns, a["TEMPO_URL"], a["TEMPO_SERVICE"])
	obsServiceURL(t, docs, ns, a["GRAFANA_URL"], a["GRAFANA_SERVICE"])
	frontend, _ := obsServiceURL(t, docs, ns, a["MIMIR_FRONTEND_URL"], "")

	// The gateway routes /prometheus to the query-frontend the script calls
	// directly, rules to the ruler, and its push to the tenant router.
	nginx := fmt.Sprint(obsDig(obsFind(docs, "ConfigMap", "mimir-gateway-nginx"), "data", "nginx.conf"))
	mimirURL, _ := url.Parse(a["MIMIR_URL"])
	m := regexp.MustCompile(`location ` + regexp.QuoteMeta(mimirURL.Path) + ` \{\s*set \$query_frontend ([a-z0-9.-]+?)\.?;\s*proxy_pass\s+http://\$query_frontend:(\d+)\$request_uri;`).FindStringSubmatch(nginx)
	if m == nil {
		t.Errorf("mimir-gateway has no `location %s` to the query-frontend", mimirURL.Path)
	} else if m[1] != frontend.Hostname() || m[2] != frontend.Port() || !strings.HasPrefix(frontend.Path, mimirURL.Path) {
		t.Errorf("mimir-gateway sends %s to %s:%s; MIMIR_FRONTEND_URL is %s", mimirURL.Path, m[1], m[2], a["MIMIR_FRONTEND_URL"])
	}
	if !strings.Contains(nginx, "location "+mimirURL.Path+"/api/v1/rules {") {
		t.Errorf("mimir-gateway does not route %s/api/v1/rules to the ruler", mimirURL.Path)
	}
	if !strings.Contains(nginx, "map $http_"+strings.ToLower(strings.ReplaceAll(a["TENANT_HEADER"], "-", "_"))+" ") {
		t.Errorf("mimir-gateway does not read %s", a["TENANT_HEADER"])
	}
	router, _ := obsDig(obsFind(docs, "ConfigMap", "mimir-tenant-router"), "data", "cortex-tenant.yml").(string)
	var ct map[string]any
	_ = yaml.Unmarshal([]byte(router), &ct)
	if obsDig(ct, "tenant", "header") != a["TENANT_HEADER"] {
		t.Errorf("the tenant router pushes %v, the verifier reads %s", obsDig(ct, "tenant", "header"), a["TENANT_HEADER"])
	}

	// The listen ports behind the Services are the backends' own.
	for _, c := range []struct{ cm, key, path, url string }{
		{a["LOKI_CONFIGMAP"], a["LOKI_CONFIG_KEY"], "server.http_listen_port", a["LOKI_URL"]},
		{a["TEMPO_CONFIGMAP"], a["TEMPO_CONFIG_KEY"], "server.http_listen_port", a["TEMPO_URL"]},
	} {
		cm := obsFind(docs, "ConfigMap", c.cm)
		var cfg map[string]any
		if cm == nil || yaml.Unmarshal([]byte(fmt.Sprint(obsDig(cm, "data", c.key))), &cfg) != nil {
			t.Errorf("no ConfigMap %s with %s", c.cm, c.key)
			continue
		}
		u, _ := url.Parse(c.url)
		if got := fmt.Sprint(obsDig(cfg, strings.Split(c.path, ".")...)); got != u.Port() {
			t.Errorf("%s/%s %s = %s, the verifier calls port %s", c.cm, c.key, c.path, got, u.Port())
		}
	}
	for cm, keys := range map[string][]string{
		a["LOKI_CONFIGMAP"]:  {a["LOKI_CONFIG_KEY"], "auth_enabled: true", "multi_tenant_queries_enabled: true"},
		a["TEMPO_CONFIGMAP"]: {a["TEMPO_CONFIG_KEY"], "multitenancy_enabled: true"},
		a["MIMIR_CONFIGMAP"]: {a["MIMIR_CONFIG_KEY"], "tenant_federation:"},
		a["HUB_CONFIGMAP"]:   {a["HUB_CLUSTER_KEY"], ""},
	} {
		v := obsDig(obsFind(docs, "ConfigMap", cm), "data", keys[0])
		if v == nil {
			t.Errorf("no ConfigMap %s with key %s", cm, keys[0])
			continue
		}
		for _, want := range keys[1:] {
			if !strings.Contains(fmt.Sprint(v), want) {
				t.Errorf("ConfigMap %s/%s lacks %q", cm, keys[0], want)
			}
		}
	}
	ini := fmt.Sprint(obsDig(obsFind(docs, "ConfigMap", a["GRAFANA_INI_CONFIGMAP"]), "data", a["GRAFANA_INI_KEY"]))
	for _, line := range []string{"role_attribute_strict = true", "org_attribute_path = groups"} {
		if !regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(line) + `$`).MatchString(ini) {
			t.Errorf("%s/%s has no line %q (the verifier reads it with sed)", a["GRAFANA_INI_CONFIGMAP"], a["GRAFANA_INI_KEY"], line)
		}
	}
	if obsFind(docs, "Prometheus", a["PROMETHEUS_CR"]) == nil {
		t.Errorf("no Prometheus %s", a["PROMETHEUS_CR"])
	}

	// The probe: a Python container in adhar-system that holds Grafana's admin
	// credential, so the script itself never reads a Secret.
	probe := obsFind(docs, "Deployment", a["PROBE_DEPLOYMENT"])
	if probe == nil || obsDig(probe, "metadata", "namespace") != ns {
		t.Fatalf("no Deployment %s in %s", a["PROBE_DEPLOYMENT"], ns)
	}
	var probeOK bool
	for _, c := range obsDig(probe, "spec", "template", "spec", "containers").([]any) {
		if obsDig(c, "name") != a["PROBE_CONTAINER"] {
			continue
		}
		probeOK = strings.Contains(fmt.Sprint(obsDig(c, "image")), "/python:")
		creds := 0
		for _, e := range obsDig(c, "env").([]any) {
			if n := fmt.Sprint(obsDig(e, "name")); (n == "GRAFANA_ADMIN_USER" || n == "GRAFANA_ADMIN_PASSWORD") && obsDig(e, "valueFrom", "secretKeyRef") != nil {
				creds++
			}
		}
		if creds != 2 {
			t.Errorf("%s/%s does not hold GRAFANA_ADMIN_USER and GRAFANA_ADMIN_PASSWORD, which the verifier's Grafana reads use", a["PROBE_DEPLOYMENT"], a["PROBE_CONTAINER"])
		}
	}
	if !probeOK {
		t.Errorf("%s has no python container %s", a["PROBE_DEPLOYMENT"], a["PROBE_CONTAINER"])
	}

	// Labels and attributes the data checks match on.
	alloy := alloyDefaultConfig(t)
	for _, block := range []string{`discovery.relabel "scrape_pods"`, `discovery.relabel "pod_logs"`} {
		if !strings.Contains(strings.Join(alloyRules(alloyBlock(t, alloy, block)), "\n"),
			`source_labels = ["__meta_kubernetes_namespace"] target_label = "`+a["NAMESPACE_LABEL"]+`"`) {
			t.Errorf("%s does not label targets %s = their namespace", block, a["NAMESPACE_LABEL"])
		}
	}
	for _, sink := range []string{`prometheus.remote_write "hub"`, `loki.write "hub"`} {
		if !regexp.MustCompile(`\b` + a["CLUSTER_LABEL"] + `\s*=\s*sys\.env\("` + a["HUB_CLUSTER_KEY"] + `"\)`).MatchString(alloyBlock(t, alloy, sink)) {
			t.Errorf("%s does not stamp %s from %s", sink, a["CLUSTER_LABEL"], a["HUB_CLUSTER_KEY"])
		}
	}
	engine := alloyOTelConfig(t)
	if !slices.Contains(toStrings(obsDig(engine, "processors", "k8s_attributes", "extract", "metadata")), strings.ReplaceAll(a["OTLP_NAMESPACE_LABEL"], "_", ".")) {
		t.Errorf("the OTel engine does not extract %s", strings.ReplaceAll(a["OTLP_NAMESPACE_LABEL"], "_", "."))
	}
	if !slices.Contains(toStrings(obsDig(engine, "exporters", "prometheus_remote_write/mimir", "resource_constant_labels", "included")), "*") {
		t.Errorf("OTLP series do not carry their resource attributes as labels: %s would be missing", a["OTLP_NAMESPACE_LABEL"])
	}
	loader := fmt.Sprint(obsDig(obsFind(docs, "ConfigMap", "observability-tenants-loader"), "data", "config.alloy"))
	for _, src := range []string{loader, script} {
		if !strings.Contains(src, `resource.attributes[\"`+a["SPAN_ORG_ATTRIBUTE"]+`\"]`) && !strings.Contains(src, `resource.attributes[\\"`+a["SPAN_ORG_ATTRIBUTE"]+`\\"]`) {
			t.Errorf("the trace router does not split by resource attribute %s", a["SPAN_ORG_ATTRIBUTE"])
		}
	}
	if !strings.Contains(loader, `coalesce(sys.env("`+a["HUB_CLUSTER_KEY"]+`"), "`+a["LOADER_DEFAULT_CLUSTER"]+`")`) {
		t.Errorf("the rules loader's default cluster is not %s", a["LOADER_DEFAULT_CLUSTER"])
	}
	var prefixes []string
	for _, m := range regexp.MustCompile(`_loader\(\s*f"\w+_\{ident\}", org, "(\w+)"`).FindAllStringSubmatch(script, -1) {
		prefixes = append(prefixes, m[1])
	}
	if strings.Join(prefixes, " ") != a["RULER_PREFIXES"] || !strings.Contains(script, `string.format("adhar-%s-{prefix}"`) {
		t.Errorf("reconcile.py loads organisations under adhar-<cluster>-%v; the verifier expects %s", prefixes, a["RULER_PREFIXES"])
	}
	if !strings.Contains(script, `"`+a["RULER_TENANT_LABEL"]+`" = "{org}"`) {
		t.Errorf("reconcile.py does not force %s on an organisation's rules", a["RULER_TENANT_LABEL"])
	}
	if l := metaLabels(obsFind(docs, "PrometheusRule", "adhar-batch-app")); l[a["RULES_TARGET_LABEL"]] != "mimir" || l[a["RULES_TENANTS_LABEL"]] != "every" {
		t.Errorf("adhar-batch-app (batch-app-alerts.yaml) is not labelled %s=mimir, %s=every: R1's precondition would never hold", a["RULES_TARGET_LABEL"], a["RULES_TENANTS_LABEL"])
	}

	// The push proxies and the network boundary.
	want := strings.Fields(a["PUSH_ALLOWED_GROUPS"])
	for _, name := range strings.Fields(a["PUSH_PROXIES"]) {
		dep := obsFind(docs, "Deployment", name)
		if dep == nil {
			t.Errorf("no Deployment %s", name)
			continue
		}
		var groups []string
		for _, arg := range obsDig(dep, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)["args"].([]any) {
			if v, ok := strings.CutPrefix(fmt.Sprint(arg), "--allowed-group="); ok {
				groups = append(groups, v)
			}
		}
		slices.Sort(groups)
		if !slices.Equal(groups, want) {
			t.Errorf("%s admits %v; the verifier expects %v", name, groups, want)
		}
	}
	var cnps []string
	for _, d := range docs {
		if d["kind"] == "CiliumNetworkPolicy" {
			cnps = append(cnps, fmt.Sprint(obsDig(d, "metadata", "name")))
		}
	}
	var listed []string
	for _, pair := range strings.Fields(a["TENANCY_POLICIES"]) {
		policy, svc, _ := strings.Cut(pair, "=")
		listed = append(listed, policy)
		if obsFind(docs, "Service", svc) == nil {
			t.Errorf("TENANCY_POLICIES: %s is gated on Service %s, which the stack does not ship", policy, svc)
		}
	}
	slices.Sort(cnps)
	slices.Sort(listed)
	if !slices.Equal(cnps, listed) {
		t.Errorf("the tenancy CiliumNetworkPolicies are %v; the verifier checks %v", cnps, listed)
	}

	// Read-only, and never a Secret.
	raw, _ := os.ReadFile(obsVerifierScript)
	body := string(raw)
	for _, re := range []string{`\bk(ubectl)?\b[^\n]*\b(apply|patch|delete|create|replace|edit|scale|label|annotate|run|cp|rollout)\b`, `(?i)\bsecrets?\b[^\n]*-o`, `get\s+secrets?\b`, `admin-password`} {
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if regexp.MustCompile(re).MatchString(line) {
				t.Errorf("the verifier must stay read-only and never read a Secret: %q", strings.TrimSpace(line))
			}
		}
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		if out, err := exec.Command(bash, "-n", obsVerifierScript).CombinedOutput(); err != nil {
			t.Errorf("bash -n %s: %v\n%s", obsVerifierScript, err, out)
		}
	}
}

// ── the hermetic run ────────────────────────────────────────────────────────

type obsTrace struct{ id, org string }

// obsWorld is what the backends hold, per tenant.
type obsWorld struct {
	metrics, logs map[string][]string
	traces        map[string][]obsTrace
	rules         map[string][]map[string]any
	lokiAuth      bool
}

func obsBaselineWorld(cluster string) *obsWorld {
	rule := func(file, tenant string) map[string]any {
		labels := map[string]any{}
		if tenant != "" {
			labels["adhar_ruler_tenant"] = tenant
			labels["organisation"] = tenant
		}
		return map[string]any{"name": "batch", "file": file, "rules": []any{
			map[string]any{"name": "BatchJobFailed", "type": "alerting", "labels": labels}}}
	}
	return &obsWorld{
		metrics: map[string][]string{"adhar": {"adhar-system", "kube-system"}, "acme": {"acme-dev", "acme"}, "initech": {"mixed"}},
		logs:    map[string][]string{"adhar": {"adhar-system", "kube-system"}, "acme": {"acme-dev"}, "initech": {"mixed"}},
		traces: map[string][]obsTrace{
			"adhar": {{"p1", ""}, {"p2", "adhar"}},
			"acme":  {{"a1", "acme"}, {"a2", "acme"}},
		},
		rules: map[string][]map[string]any{
			"adhar": {rule("adhar-"+cluster+"-unowned/adhar-system/adhar-batch-app/51be9e47-b767-4ccb-88fc-c021710ea788", "")},
			"acme":  {rule("adhar-"+cluster+"-every/adhar-system/adhar-batch-app/51be9e47-b767-4ccb-88fc-c021710ea788", "acme")},
		},
		lokiAuth: true,
	}
}

type obsBackend struct {
	mu          sync.Mutex
	world       *obsWorld
	grafanaOrgs map[string]int
	datasources []map[string]any // the reconciler's rendered datasources
	upstreams   map[string]string
}

func (b *obsBackend) json(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (b *obsBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.serve(w, r, r.Header.Get("X-Fake-Upstream"), r.Header.Get("X-Scope-OrgID"), r.URL.Path, r.URL.Query())
}

func (b *obsBackend) serve(w http.ResponseWriter, r *http.Request, upstream, tenant, path string, q url.Values) {
	world := b.world
	tenants := strings.Split(tenant, "|")
	noOrgID := func() { http.Error(w, "no org id", http.StatusUnauthorized) }
	switch upstream {
	case b.upstreams["mimir"], b.upstreams["frontend"]:
		if upstream == b.upstreams["frontend"] && tenant == "" {
			noOrgID()
			return
		}
		if tenant == "" { // the gateway's nginx map
			tenants = []string{"adhar"}
		}
		switch {
		case path == "/":
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(path, "/api/v1/query"):
			var result []any
			for _, tn := range tenants {
				for _, ns := range world.metrics[tn] {
					metric := map[string]any{"namespace": ns}
					if len(tenants) > 1 { // federation labels each series with its tenant
						metric["__tenant_id__"] = tn
					}
					result = append(result, map[string]any{"metric": metric, "value": []any{1, "1"}})
				}
			}
			b.json(w, map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
		case strings.HasSuffix(path, "/api/v1/rules"):
			groups := []any{}
			for _, g := range world.rules[tenants[0]] {
				groups = append(groups, g)
			}
			b.json(w, map[string]any{"status": "success", "data": map[string]any{"groups": groups}})
		default:
			http.NotFound(w, r)
		}
	case b.upstreams["loki"]:
		switch {
		case path == "/config":
			fmt.Fprintf(w, "auth_enabled: %v\nquerier:\n  multi_tenant_queries_enabled: true\n", world.lokiAuth)
		case path == "/loki/api/v1/query":
			if tenant == "" {
				noOrgID()
				return
			}
			var result []any
			for _, tn := range tenants {
				for _, ns := range world.logs[tn] {
					metric := map[string]any{"namespace": ns}
					if len(tenants) > 1 {
						metric["__tenant_id__"] = tn
					}
					result = append(result, map[string]any{"metric": metric, "value": []any{1, "3"}})
				}
			}
			b.json(w, map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
		case strings.HasPrefix(path, "/loki/api/v1/label/namespace/values"):
			if tenant == "" {
				if world.lokiAuth {
					noOrgID()
					return
				}
				tenants = []string{"adhar", "acme", "initech"}
			}
			seen := []string{}
			for _, tn := range tenants {
				for _, ns := range world.logs[tn] {
					if !slices.Contains(seen, ns) {
						seen = append(seen, ns)
					}
				}
			}
			b.json(w, map[string]any{"status": "success", "data": seen})
		default:
			http.NotFound(w, r)
		}
	case b.upstreams["tempo"]:
		switch {
		case path == "/status/config":
			fmt.Fprintln(w, "multitenancy_enabled: true")
		case path == "/api/search":
			if tenant == "" {
				noOrgID()
				return
			}
			m := regexp.MustCompile(`resource\.adhar\.organisation (=|!=) "([^"]+)"`).FindStringSubmatch(q.Get("q"))
			traces := []any{}
			for _, tn := range tenants {
				for _, tr := range world.traces[tn] {
					if m == nil || (m[1] == "=" && tr.org == m[2]) || (m[1] == "!=" && tr.org != "" && tr.org != m[2]) {
						traces = append(traces, map[string]any{"traceID": tr.id})
					}
				}
			}
			b.json(w, map[string]any{"traces": traces})
		default:
			http.NotFound(w, r)
		}
	case b.upstreams["grafana"]:
		if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("fake-admin:fake-password")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		orgID, _ := strconv.Atoi(r.Header.Get("X-Grafana-Org-Id"))
		if orgID == 0 {
			orgID = 1
		}
		inOrg := func() []map[string]any {
			var out []map[string]any
			for _, d := range b.datasources {
				id := 1
				if v, ok := d["orgId"].(float64); ok {
					id = int(v)
				}
				if id == orgID {
					out = append(out, d)
				}
			}
			return out
		}
		switch {
		case strings.HasPrefix(path, "/api/orgs/name/"):
			id, ok := b.grafanaOrgs[strings.TrimPrefix(path, "/api/orgs/name/")]
			if !ok {
				http.Error(w, `{"message":"Organization not found"}`, http.StatusNotFound)
				return
			}
			b.json(w, map[string]any{"id": id, "name": strings.TrimPrefix(path, "/api/orgs/name/")})
		case path == "/api/datasources":
			var list []any
			for _, d := range inOrg() {
				list = append(list, map[string]any{"uid": d["uid"], "name": d["name"], "type": d["type"], "jsonData": d["jsonData"]})
			}
			b.json(w, list)
		case strings.HasPrefix(path, "/api/datasources/uid/"):
			for _, d := range inOrg() {
				if d["uid"] == strings.TrimPrefix(path, "/api/datasources/uid/") {
					b.json(w, map[string]any{"uid": d["uid"], "jsonData": d["jsonData"],
						"secureJsonFields": map[string]any{"httpHeaderValue1": obsDig(d, "secureJsonData", "httpHeaderValue1") != nil}})
					return
				}
			}
			http.NotFound(w, r)
		case strings.HasPrefix(path, "/api/datasources/proxy/uid/"):
			uid, rest, _ := strings.Cut(strings.TrimPrefix(path, "/api/datasources/proxy/uid/"), "/")
			for _, d := range inOrg() {
				if d["uid"] != uid {
					continue
				}
				u, _ := url.Parse(fmt.Sprint(d["url"]))
				port := u.Port()
				if port == "" {
					port = "80"
				}
				b.serve(w, r, u.Hostname()+":"+port, fmt.Sprint(obsDig(d, "secureJsonData", "httpHeaderValue1")), u.Path+"/"+rest, q)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	default:
		http.Error(w, "unknown upstream "+upstream, http.StatusBadGateway)
	}
}

type obsScenario struct {
	name     string
	mutate   func(w *obsWorld, objects []map[string]any, namespaces *[]map[string]any) []map[string]any
	wantExit int
	wantFail []string
	wantSkip []string
}

func TestTheObservabilityTenancyVerifierProvesIsolation(t *testing.T) {
	for _, tool := range []string{"bash", "jq", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH", tool)
		}
	}
	a := obsVerifierAssumptions(t)
	docs := obsStackDocs(t)

	// The stack's objects as the cluster would serve them. ConfigMaps are only
	// the ones the verifier names (kube-prometheus ships MBs of dashboards).
	wantCMs := []string{a["LOKI_CONFIGMAP"], a["TEMPO_CONFIGMAP"], a["MIMIR_CONFIGMAP"], a["GRAFANA_INI_CONFIGMAP"],
		a["HUB_CONFIGMAP"], a["DATASOURCES_CONFIGMAP"], a["ORG_MAPPING_CONFIGMAP"]}
	var base []map[string]any
	for _, d := range docs {
		kind := fmt.Sprint(d["kind"])
		switch kind {
		case "Deployment", "Service", "Prometheus", "PrometheusRule", "CiliumNetworkPolicy":
		case "ConfigMap":
			if !slices.Contains(wantCMs, fmt.Sprint(obsDig(d, "metadata", "name"))) {
				continue
			}
		default:
			continue
		}
		if obsDig(d, "metadata", "namespace") == nil {
			d["metadata"].(map[string]any)["namespace"] = a["NS"]
		}
		base = append(base, d)
	}
	cluster := fmt.Sprint(obsDig(obsFind(docs, "ConfigMap", a["HUB_CONFIGMAP"]), "data", a["HUB_CLUSTER_KEY"]))

	nsObj := func(name string, labels map[string]any) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name, "labels": labels}}
	}
	baseNamespaces := func() []map[string]any {
		return []map[string]any{
			nsObj("adhar-system", nil), nsObj("kube-system", nil),
			nsObj("acme", map[string]any{"adhar.io/org": "acme"}),
			nsObj("acme-dev", map[string]any{"adhar.io/organisation": "acme"}),
			nsObj("globex-dev", map[string]any{"adhar.io/organisation": "globex"}),
			// adhar.io/org wins (the console's orgOfLabels): initech's, not acme's.
			nsObj("mixed", map[string]any{"adhar.io/org": "initech", "adhar.io/organisation": "acme"}),
		}
	}

	setDatasourceHeader := func(objects []map[string]any, match func(ds map[string]any) bool, value string) {
		for _, o := range objects {
			if o["kind"] != "ConfigMap" || obsDig(o, "metadata", "name") != a["DATASOURCES_CONFIGMAP"] {
				continue
			}
			data := o["data"].(map[string]any)
			var doc map[string]any
			_ = json.Unmarshal([]byte(fmt.Sprint(data[a["DATASOURCES_KEY"]])), &doc)
			for _, ds := range doc["datasources"].([]any) {
				if match(ds.(map[string]any)) {
					ds.(map[string]any)["secureJsonData"] = map[string]any{"httpHeaderValue1": value}
				}
			}
			out, _ := json.Marshal(doc)
			data[a["DATASOURCES_KEY"]] = string(out)
		}
	}
	orgDS := func(uid string) func(map[string]any) bool {
		return func(ds map[string]any) bool {
			return ds["uid"] == uid && ds["orgId"] != nil && obsDig(ds, "secureJsonData", "httpHeaderValue1") == "acme"
		}
	}

	scenarios := []obsScenario{
		{name: "an isolated platform passes every check"},
		{name: "the platform tenant holds an organisation's series",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.metrics["adhar"] = append(w.metrics["adhar"], "acme-dev")
				return o
			}, wantExit: 1, wantFail: []string{"M2", "M3", "M4"}},
		{name: "an organisation's tenant holds platform series",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.metrics["acme"] = append(w.metrics["acme"], "adhar-system")
				return o
			}, wantExit: 1, wantFail: []string{"M1", "G3"}},
		{name: "a namespace the console labelled for another organisation is not this one's",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				// "mixed" carries adhar.io/org=initech AND adhar.io/organisation=acme:
				// it is initech's (adhar.io/org wins), so in acme's tenant it is a leak.
				w.metrics["acme"] = append(w.metrics["acme"], "mixed")
				return o
			}, wantExit: 1, wantFail: []string{"M1"}},
		{name: "an organisation's tenant holds another organisation's streams",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.logs["acme"] = append(w.logs["acme"], "globex-dev")
				return o
			}, wantExit: 1, wantFail: []string{"L1", "G3"}},
		{name: "the platform tenant holds an organisation's streams",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.logs["adhar"] = append(w.logs["adhar"], "acme")
				return o
			}, wantExit: 1, wantFail: []string{"L2", "L4"}},
		{name: "Loki answers a read that names no tenant",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.lokiAuth = false
				return o
			}, wantExit: 1, wantFail: []string{"L3", "C1"}},
		{name: "unattributed spans land in an organisation's tenant",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.traces["acme"] = append(w.traces["acme"], obsTrace{"x", ""})
				return o
			}, wantExit: 1, wantFail: []string{"T1"}},
		{name: "the platform tenant holds an organisation's spans",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.traces["adhar"] = append(w.traces["adhar"], obsTrace{"y", "acme"})
				return o
			}, wantExit: 1, wantFail: []string{"T2"}},
		{name: "an organisation's rule does not carry its ruler tenant",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				w.rules["acme"][0]["rules"] = []any{map[string]any{"name": "Spoof", "labels": map[string]any{"adhar_ruler_tenant": "globex"}}}
				return o
			}, wantExit: 1, wantFail: []string{"R1"}},
		{name: "an organisation's tenant holds a group the platform's unowned loader wrote",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				g := map[string]any{"name": "leak", "file": strings.Replace(w.rules["acme"][0]["file"].(string), "-every/", "-unowned/", 1), "rules": w.rules["acme"][0]["rules"]}
				w.rules["acme"] = append(w.rules["acme"], g)
				return o
			}, wantExit: 1, wantFail: []string{"R1"}},
		{name: "an organisation's tenant holds a group under a look-alike prefix",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				g := map[string]any{"name": "leak", "file": strings.Replace(w.rules["acme"][0]["file"].(string), "-every/", "-everything/", 1), "rules": w.rules["acme"][0]["rules"]}
				w.rules["acme"] = append(w.rules["acme"], g)
				return o
			}, wantExit: 1, wantFail: []string{"R1"}},
		{name: "an organisation's tenant holds a group that only embeds its loader's prefix",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				g := map[string]any{"name": "leak", "file": "team-x/" + w.rules["acme"][0]["file"].(string), "rules": w.rules["acme"][0]["rules"]}
				w.rules["acme"] = append(w.rules["acme"], g)
				return o
			}, wantExit: 1, wantFail: []string{"R1"}},
		{name: "an organisation's Grafana datasource reads the platform too",
			mutate: func(_ *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				setDatasourceHeader(o, orgDS("mimir"), "adhar|acme")
				return o
			}, wantExit: 1, wantFail: []string{"G2", "G3"}},
		{name: "the staff datasources do not federate the organisation",
			mutate: func(_ *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				setDatasourceHeader(o, func(ds map[string]any) bool { return ds["orgId"] == nil }, "adhar|anonymous")
				return o
			}, wantExit: 1, wantFail: []string{"TL1"}},
		{name: "a push proxy admits every realm user",
			mutate: func(_ *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				for _, d := range o {
					if d["kind"] == "Deployment" && obsDig(d, "metadata", "name") == "mimir-oauth2-proxy" {
						c := obsDig(d, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
						var args []any
						for _, arg := range c["args"].([]any) {
							if !strings.HasPrefix(fmt.Sprint(arg), "--allowed-group=") {
								args = append(args, arg)
							}
						}
						c["args"] = args
					}
				}
				return o
			}, wantExit: 1, wantFail: []string{"C5"}},
		{name: "the network boundary is missing",
			mutate: func(_ *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				return slices.DeleteFunc(o, func(d map[string]any) bool {
					return d["kind"] == "CiliumNetworkPolicy" && obsDig(d, "metadata", "name") == "tenancy-loki"
				})
			}, wantExit: 1, wantFail: []string{"C6"}},
		{name: "an organisation with no metrics is a precondition, not a failure",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				delete(w.metrics, "acme")
				return o
			}, wantSkip: []string{"M1", "M4"}},
		{name: "an organisation with a scraped pod but no metrics fails",
			mutate: func(w *obsWorld, o []map[string]any, _ *[]map[string]any) []map[string]any {
				delete(w.metrics, "acme")
				return append(o, map[string]any{"apiVersion": "v1", "kind": "Pod",
					"metadata": map[string]any{"name": "web-0", "namespace": "acme-dev",
						"annotations": map[string]any{"prometheus.io/scrape": "true"}},
					"status": map[string]any{"phase": "Running"}})
			}, wantExit: 1, wantFail: []string{"M1"}},
		{name: "an organisation that does not exist is refused",
			mutate: func(_ *obsWorld, o []map[string]any, ns *[]map[string]any) []map[string]any {
				*ns = slices.DeleteFunc(*ns, func(n map[string]any) bool {
					l, _ := obsDig(n, "metadata", "labels").(map[string]any)
					return l["adhar.io/org"] == "acme" || l["adhar.io/organisation"] == "acme"
				})
				return o
			}, wantExit: 1, wantFail: []string{"P0"}},
	}

	fake, err := os.ReadFile(obsVerifierFake)
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "kubectl"), fake, 0o755); err != nil {
				t.Fatal(err)
			}

			world := obsBaselineWorld(cluster)
			namespaces := baseNamespaces()
			// A deep copy: scenarios run in parallel and mutate objects.
			var objects []map[string]any
			raw, _ := json.Marshal(base)
			_ = json.Unmarshal(raw, &objects)
			facts := obsReconcilerFacts(t, namespaces)
			for _, o := range objects {
				if o["kind"] != "ConfigMap" {
					continue
				}
				switch obsDig(o, "metadata", "name") {
				case a["DATASOURCES_CONFIGMAP"]:
					o["data"] = map[string]any{a["DATASOURCES_KEY"]: facts["datasources"]}
				case a["ORG_MAPPING_CONFIGMAP"]:
					o["data"] = map[string]any{a["ORG_MAPPING_KEY"]: facts["mapping"]}
				}
			}
			if sc.mutate != nil {
				objects = sc.mutate(world, objects, &namespaces)
			}
			for _, n := range namespaces {
				objects = append(objects, n)
			}

			var ds struct {
				Datasources []map[string]any `json:"datasources"`
			}
			for _, o := range objects {
				if o["kind"] == "ConfigMap" && obsDig(o, "metadata", "name") == a["DATASOURCES_CONFIGMAP"] {
					_ = json.Unmarshal([]byte(fmt.Sprint(obsDig(o, "data", a["DATASOURCES_KEY"]))), &ds)
				}
			}
			grafanaOrgs := map[string]int{}
			for org, id := range facts["grafana_orgs"].(map[string]any) {
				grafanaOrgs[org] = int(id.(float64))
			}
			hostPort := func(raw string) string {
				u, _ := url.Parse(raw)
				if u.Port() == "" {
					return u.Hostname() + ":80"
				}
				return u.Host
			}
			backend := &obsBackend{world: world, grafanaOrgs: grafanaOrgs, datasources: ds.Datasources, upstreams: map[string]string{
				"mimir": hostPort(a["MIMIR_URL"]), "frontend": hostPort(a["MIMIR_FRONTEND_URL"]),
				"loki": hostPort(a["LOKI_URL"]), "tempo": hostPort(a["TEMPO_URL"]), "grafana": hostPort(a["GRAFANA_URL"]),
			}}
			srv := httptest.NewServer(backend)
			defer srv.Close()

			out, _ := json.Marshal(objects)
			if err := os.WriteFile(filepath.Join(dir, "objects.json"), out, 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", obsVerifierScript, "--org", "acme")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_KUBE_DIR="+dir, "FAKE_HTTP="+srv.URL, "TMPDIR="+dir)
			stdout, err := cmd.CombinedOutput()
			exit := 0
			if ee, ok := err.(*exec.ExitError); ok {
				exit = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}

			status := map[string]string{}
			for _, m := range regexp.MustCompile(`(?m)^(PASS|FAIL|SKIP)\s+(\S+)\s`).FindAllStringSubmatch(string(stdout), -1) {
				status[m[2]] = m[1]
			}
			if exit != sc.wantExit {
				t.Errorf("exit %d, want %d", exit, sc.wantExit)
			}
			for _, id := range sc.wantFail {
				if status[id] != "FAIL" {
					t.Errorf("%s is %q, want FAIL", id, status[id])
				}
			}
			for _, id := range sc.wantSkip {
				if status[id] != "SKIP" {
					t.Errorf("%s is %q, want SKIP", id, status[id])
				}
			}
			if sc.mutate == nil {
				all := []string{"P0", "P1", "M1", "M2", "M3", "M4", "R1", "R2", "L1", "L2", "L3", "L4",
					"T1", "T2", "T3", "T4", "TL1", "TL2", "G1", "G2", "G3", "C1", "C2", "C3", "C4", "C5", "C6", "C7"}
				for _, id := range all {
					if status[id] != "PASS" {
						t.Errorf("%s is %q on an isolated platform, want PASS", id, status[id])
					}
				}
				if len(status) != len(all) {
					t.Errorf("the verifier reported %d checks, want %d", len(status), len(all))
				}
			} else if sc.wantExit == 0 {
				for id, s := range status {
					if s == "FAIL" {
						t.Errorf("%s FAILs", id)
					}
				}
			}

			// Read-only: only get/exec/config, and never a Secret.
			calls, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
			for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				var argv []string
				_ = json.Unmarshal([]byte(line), &argv)
				verb := ""
				for i := 0; i < len(argv); i++ {
					if argv[i] == "--context" || argv[i] == "-n" {
						i++
						continue
					}
					verb = argv[i]
					break
				}
				if verb != "get" && verb != "exec" && verb != "config" {
					t.Errorf("the verifier ran `kubectl %s`", strings.Join(argv, " "))
				}
				if verb == "get" && len(argv) > 1 && strings.Contains(strings.ToLower(strings.Join(argv, " ")), "secret") {
					t.Errorf("the verifier read a Secret: kubectl %s", strings.Join(argv, " "))
				}
			}
			if strings.Contains(string(stdout), "fake-password") {
				t.Error("the verifier printed Grafana's admin credential")
			}
			if t.Failed() {
				t.Logf("verifier output:\n%s", stdout)
			}
		})
	}
}
