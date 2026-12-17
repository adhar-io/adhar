package adharplatform

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Design 0030: one observability tenant per ORGANISATION. Every guard below is a
// place where one organisation could read another's telemetry or file an alert
// into another's notifications, and each is silent when it breaks — data simply
// lands in the wrong tenant, or an alert in the wrong inbox.
const (
	observabilityTenants       = "observability/mimir/manifests/observability-tenants.yaml"
	observabilityTenantsScript = "observability/mimir/tenants/reconcile.py"
	mimirTenantRouter          = "observability/mimir/manifests/tenant-router.yaml"
	lokiValues                 = "observability/loki-stack/values.yaml"
	lokiInstall                = "observability/loki-stack/manifests/install.yaml"
	tempoInstall               = "observability/tempo/manifests/install.yaml"
	kubePromValues             = "observability/kube-prometheus/values.yaml"
	extraDatasources           = "observability/kube-prometheus/manifests/extra-datasources.yaml"

	obsPlatformTenant = "adhar"
	obsOrgLabel       = "adhar_organisation"
)

func alloyDefaultConfig(t *testing.T) string {
	t.Helper()
	cm := obsDocNamed(t, obsDocs(t, alloyInstall), "ConfigMap", "alloy")
	config, _ := obsDig(cm, "data", "config.alloy").(string)
	if config == "" {
		t.Fatal("the alloy ConfigMap has no config.alloy")
	}
	return config
}

func alloyOTelConfig(t *testing.T) map[string]any {
	t.Helper()
	cm := obsDocNamed(t, obsDocs(t, alloyInstall), "ConfigMap", "alloy-otel-engine")
	raw, _ := obsDig(cm, "data", "config.yaml").(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("alloy-otel-engine config.yaml: %v", err)
	}
	return cfg
}

// alloyRules returns the `rule { … }` bodies of a discovery.relabel block, in order.
func alloyRules(block string) []string {
	var rules []string
	for {
		i := strings.Index(block, "rule {")
		if i < 0 {
			return rules
		}
		end := strings.Index(block[i:], "}")
		rules = append(rules, regexp.MustCompile(`\s+`).ReplaceAllString(block[i+len("rule {"):i+end], " "))
		block = block[i+end+1:]
	}
}

// Metrics and pod logs: the organisation is the NAMESPACE's (control-plane
// written), the platform's when it has none, and the default is stamped too —
// otherwise a scraped metric that carries its own adhar_organisation keeps it
// (no target label to collide with) and picks its tenant.
func TestAlloyLabelsEveryTargetWithItsNamespacesOrganisation(t *testing.T) {
	config := alloyDefaultConfig(t)
	want := []string{
		`target_label = "` + obsOrgLabel + `" replacement = "` + obsPlatformTenant + `"`,
		`source_labels = ["__meta_kubernetes_namespace_label_adhar_io_organisation"] regex = "(.+)" target_label = "` + obsOrgLabel + `"`,
		`source_labels = ["__meta_kubernetes_namespace_label_adhar_io_org"] regex = "(.+)" target_label = "` + obsOrgLabel + `"`,
	}
	for _, relabel := range []string{`discovery.relabel "scrape_pods"`, `discovery.relabel "pod_logs"`} {
		var got []string
		for _, r := range alloyRules(alloyBlock(t, config, relabel)) {
			if strings.Contains(r, `"`+obsOrgLabel+`"`) {
				got = append(got, strings.TrimSpace(r))
			}
		}
		// In this order: the default, the control plane's label, the console's
		// label last so it wins (the console's orgOfLabels).
		if !slices.Equal(got, want) {
			t.Errorf("%s sets %s by\n  %q\nwant\n  %q", relabel, obsOrgLabel, got, want)
		}
		if strings.Contains(alloyBlock(t, config, relabel), "__meta_kubernetes_pod_label_adhar_io_org") {
			t.Errorf("%s reads an organisation from a POD label, which the workload writes", relabel)
		}
	}
	if regexp.MustCompile(`honor_labels\s*=\s*true`).MatchString(alloyBlock(t, config, `prometheus.scrape "annotated_pods"`)) {
		t.Error(`prometheus.scrape "annotated_pods" honours the target's labels: a pod's own adhar_organisation would pick its tenant`)
	}
}

// The same relabels, run (dashboard_app_logs_test.go's Prometheus-semantics
// simulator): what a target's organisation actually comes out as.
func TestATargetsOrganisationIsItsNamespacesAndNothingElse(t *testing.T) {
	config := alloyDefaultConfig(t)
	cases := []struct {
		name string
		in   map[string]string
		want string
	}{
		{"a namespace of no organisation is the platform's", map[string]string{}, obsPlatformTenant},
		{"the control plane's label", map[string]string{"__meta_kubernetes_namespace_label_adhar_io_organisation": "acme"}, "acme"},
		{"the console provisioner's label wins, as in orgOfLabels", map[string]string{
			"__meta_kubernetes_namespace_label_adhar_io_organisation": "acme",
			"__meta_kubernetes_namespace_label_adhar_io_org":          "globex"}, "globex"},
		{"a pod cannot name its organisation", map[string]string{
			"__meta_kubernetes_namespace_label_adhar_io_organisation": "acme",
			"__meta_kubernetes_pod_label_adhar_io_organisation":       "globex",
			"__meta_kubernetes_pod_label_adhar_organisation":          "globex"}, "acme"},
		{"nor can a pod in a platform namespace", map[string]string{
			"__meta_kubernetes_pod_label_adhar_io_organisation": "globex"}, obsPlatformTenant},
	}
	for _, relabelBlock := range []string{`discovery.relabel "scrape_pods"`, `discovery.relabel "pod_logs"`} {
		rules := parseRelabelRules(t, alloyBlock(t, config, relabelBlock))
		for _, c := range cases {
			in := map[string]string{"__meta_kubernetes_namespace": "ns", "__meta_kubernetes_pod_name": "p",
				"__meta_kubernetes_pod_annotation_prometheus_io_scrape": "true"}
			for k, v := range c.in {
				in[k] = v
			}
			if got := relabel(t, rules, in)[obsOrgLabel]; got != c.want {
				t.Errorf("%s, %s: %s = %q, want %q", relabelBlock, c.name, obsOrgLabel, got, c.want)
			}
		}
	}
}

// Logs: every stream reaches loki.write through loki.process "tenant", which
// defaults to the platform, takes the stream's adhar_organisation, and drops it.
func TestEveryLogStreamIsTenantedBeforeItIsWritten(t *testing.T) {
	config := alloyDefaultConfig(t)
	flat := regexp.MustCompile(`\s+`).ReplaceAllString(alloyBlock(t, config, `loki.process "tenant"`), " ")
	want := `forward_to = [loki.write.hub.receiver] stage.tenant { value = "` + obsPlatformTenant + `" } stage.tenant { label = "` + obsOrgLabel + `" } stage.label_drop { values = ["` + obsOrgLabel + `"] }`
	if strings.TrimSpace(flat) != want {
		t.Errorf("loki.process \"tenant\" =\n  %s\nwant\n  %s", strings.TrimSpace(flat), want)
	}
	if n := strings.Count(config, "loki.write.hub.receiver"); n != 1 {
		t.Errorf("loki.write.hub is fed from %d places; only loki.process \"tenant\" may feed it", n)
	}
	for _, src := range []string{`loki.source.kubernetes "pods"`, `otelcol.exporter.loki "otel_engine_logs"`} {
		if !strings.Contains(alloyBlock(t, config, src), "forward_to = [loki.process.tenant.receiver]") {
			t.Errorf("%s does not forward to loki.process.tenant", src)
		}
	}
}

// The OTLP door: a sender's own claim is deleted, then the organisation is set
// from the sending pod's namespace, found by the CONNECTION — all before batch,
// which loses the connection.
func TestTheOTelEngineDecidesTheOrganisationByConnection(t *testing.T) {
	cfg := alloyOTelConfig(t)
	procs, _ := cfg["processors"].(map[string]any)
	k8s, _ := procs["k8s_attributes"].(map[string]any)
	assoc, _ := k8s["pod_association"].([]any)
	if len(assoc) != 1 || fmt.Sprint(obsDig(assoc[0], "sources")) != "[map[from:connection]]" {
		t.Errorf("k8s_attributes pod_association = %v, want only `from: connection` (a resource's k8s.pod.ip is the sender's claim)", assoc)
	}
	labels, _ := obsDig(k8s, "extract", "labels").([]any)
	gotLabels := map[string]string{}
	for _, l := range labels {
		if obsDig(l, "from") == "namespace" {
			gotLabels[fmt.Sprint(obsDig(l, "key"))] = fmt.Sprint(obsDig(l, "tag_name"))
		}
	}
	if gotLabels["adhar.io/organisation"] != "adhar.organisation" || gotLabels["adhar.io/org"] != "adhar.org" {
		t.Errorf("k8s_attributes extracts %v from the namespace; want adhar.io/organisation→adhar.organisation and adhar.io/org→adhar.org", gotLabels)
	}

	untrusted, _ := procs["transform/untrusted"].(map[string]any)
	stmts := fmt.Sprint(untrusted)
	del := regexp.MustCompile(`delete_matching_keys\((resource|datapoint|log)\.attributes, "([^"]+)"\)`)
	scopes := map[string]string{}
	for _, m := range del.FindAllStringSubmatch(stmts, -1) {
		if strings.HasPrefix(m[2], "^adhar") {
			scopes[m[1]] = m[2]
		}
	}
	for _, scope := range []string{"resource", "datapoint", "log"} {
		re, ok := scopes[scope]
		if !ok {
			t.Errorf("transform/untrusted does not delete a sender's organisation from %s attributes", scope)
			continue
		}
		pattern := regexp.MustCompile(strings.ReplaceAll(re, `\\`, `\`))
		// Every spelling remote write turns into adhar_organisation, and the
		// console label's, must go; nothing else.
		for _, key := range []string{"adhar.organisation", "adhar_organisation", "adhar-organisation", "adhar/org", "adhar..organisation", "adhar.org"} {
			if !pattern.MatchString(key) {
				t.Errorf("transform/untrusted (%s) keeps a sender's %q", scope, key)
			}
		}
		for _, key := range []string{"adhar.application", "adhar.organisation.name", "my.adhar.organisation"} {
			if pattern.MatchString(key) {
				t.Errorf("transform/untrusted (%s) deletes %q, which is not an organisation", scope, key)
			}
		}
	}
	if !strings.Contains(stmts, `delete_matching_keys(resource.attributes, "^loki\\.")`) ||
		!strings.Contains(stmts, `delete_matching_keys(log.attributes, "^loki\\.")`) {
		t.Error("transform/untrusted keeps a sender's loki.* hints (loki.tenant would name its own tenant)")
	}
	hint := fmt.Sprint(obsDig(procs, "resource/loki-hints", "attributes"))
	if !strings.Contains(hint, "key:loki.resource.labels") || !strings.Contains(hint, "value:adhar.organisation") || !strings.Contains(hint, "action:upsert") {
		t.Errorf("resource/loki-hints = %s; want loki.resource.labels upserted to adhar.organisation", hint)
	}

	for signal, extra := range map[string][]string{"traces": nil, "metrics": nil, "logs": {"resource/loki-hints"}} {
		got := []string{}
		for _, p := range obsDig(cfg, "service", "pipelines", signal, "processors").([]any) {
			got = append(got, fmt.Sprint(p))
		}
		order := append([]string{"transform/untrusted", "k8s_attributes", "transform/organisation"}, extra...)
		order = append(order, "batch")
		last := -1
		for _, p := range order {
			i := slices.Index(got, p)
			if i < 0 || i < last {
				t.Errorf("%s pipeline %v: want %v in that order (k8s_attributes needs the connection, which batch drops)", signal, got, order)
				break
			}
			last = i
		}
	}
}

// Every Mimir push is split by organisation, whatever URL it was sent to.
func TestMimirPushesGoThroughTheTenantRouter(t *testing.T) {
	// Parsed the way Argo CD reads the file: the checksum is the sha256 of the
	// config the API server stores, final newline included (obsDocs splits on
	// "\n---" and so clips a block scalar that ends right before the next doc).
	docs := obsDocsAsApplied(t, mimirInstall)
	nginx, _ := obsDig(obsDocNamed(t, docs, "ConfigMap", "mimir-gateway-nginx"), "data", "nginx.conf").(string)
	push := regexp.MustCompile(`location = /api/v1/push \{\s*set \$router mimir-tenant-router\.adhar-system\.svc\.cluster\.local\.;\s*proxy_pass\s+http://\$router:8080/push;\s*\}`)
	if !push.MatchString(nginx) {
		t.Error("mimir-gateway's /api/v1/push does not go to mimir-tenant-router: every organisation's series land in one tenant")
	}
	if !strings.Contains(nginx, `"" "`+obsPlatformTenant+`";`) || strings.Contains(nginx, `"" "anonymous";`) {
		t.Error("a request with no X-Scope-OrgID is not the platform organisation's: header-less readers get the legacy tenant that holds every organisation's history")
	}
	sum := sha256.Sum256([]byte(nginx))
	gw := obsDocNamed(t, docs, "Deployment", "mimir-gateway")
	if got := obsDig(gw, "spec", "template", "metadata", "annotations", "checksum/config"); got != hex.EncodeToString(sum[:]) {
		t.Errorf("mimir-gateway's checksum/config %v is not the sha256 of its nginx.conf: the gateway would keep serving the old routes", got)
	}

	router := obsDocs(t, mimirTenantRouter)
	raw, _ := obsDig(obsDocNamed(t, router, "ConfigMap", "mimir-tenant-router"), "data", "cortex-tenant.yml").(string)
	var ct map[string]any
	if err := yaml.Unmarshal([]byte(raw), &ct); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]any{
		"tenant.label": obsOrgLabel, "tenant.label_remove": true, "tenant.default": obsPlatformTenant,
		"tenant.header": "X-Scope-OrgID", "tenant.prefix_prefer_source": false, "tenant.accept_all": false,
		"tenant.prefix": "", "metadata": false,
		"target": "http://mimir-distributor-headless.adhar-system.svc.cluster.local:8080/api/v1/push",
	} {
		if got := obsDig(ct, strings.Split(path, ".")...); got != want {
			t.Errorf("cortex-tenant.yml %s = %v, want %v", path, got, want)
		}
	}
	if tenant, _ := obsDig(ct, "tenant").(map[string]any); tenant["label_list"] != nil {
		t.Error("cortex-tenant.yml sets tenant.label_list, which overrides tenant.label")
	}
	image := fmt.Sprint(obsDig(obsDocNamed(t, router, "Deployment", "mimir-tenant-router"), "spec", "template", "spec", "containers").([]any)[0].(map[string]any)["image"])
	if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Errorf("mimir-tenant-router image %s is not pinned by digest: it decides every series' tenant", image)
	}
}

// Queriers federate (staff read every tenant); the ruler never does, or a
// rule's monitoring.grafana.com/source_tenants annotation reads anyone's data.
func TestMimirFederatesQueriesButNeverRules(t *testing.T) {
	cm := obsDocNamed(t, obsDocs(t, mimirInstall), "ConfigMap", "mimir-config")
	raw, _ := obsDig(cm, "data", "mimir.yaml").(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if obsDig(cfg, "tenant_federation", "enabled") != true {
		t.Error("mimir tenant_federation.enabled is not true: staff cannot read across organisations")
	}
	if got := obsDig(cfg, "ruler", "tenant_federation", "enabled"); got != false {
		t.Errorf("mimir ruler.tenant_federation.enabled = %v, want an explicit false", got)
	}
}

// The rules loader: one tenant per organisation, its labels forced, nothing in
// the DaemonSet, the reconciler's tests green and its embedded copy current.
func TestTheMimirRulesLoaderIsPerOrganisation(t *testing.T) {
	docs := obsDocs(t, observabilityTenants)
	script := readStackFile(t, observabilityTenantsScript)
	embedded, _ := obsDig(obsDocNamed(t, docs, "ConfigMap", "observability-tenants-script"), "data", "reconcile.py").(string)
	if embedded != script {
		t.Errorf("%s embeds a different reconcile.py than %s: run tenants/render.sh", observabilityTenants, observabilityTenantsScript)
	}
	sum := sha256.Sum256([]byte(script))
	dep := obsDocNamed(t, docs, "Deployment", "observability-tenants")
	if got := obsDig(dep, "spec", "template", "metadata", "annotations", "checksum/reconcile.py"); got != hex.EncodeToString(sum[:]) {
		t.Errorf("the pod's checksum/reconcile.py %v is stale: a changed reconciler would not roll", got)
	}
	if fmt.Sprint(obsDig(dep, "spec", "replicas")) != "1" || obsDig(dep, "spec", "strategy", "type") != "Recreate" {
		t.Error("observability-tenants must be one replica, Recreate: two loaders delete each other's rule groups")
	}

	loader, _ := obsDig(obsDocNamed(t, docs, "ConfigMap", "observability-tenants-loader"), "data", "config.alloy").(string)
	unowned := regexp.MustCompile(`\s+`).ReplaceAllString(obsAlloyBlock(loader, `mimir.rules.kubernetes "platform_unowned"`), " ")
	for _, want := range []string{
		`tenant_id = "` + obsPlatformTenant + `"`,
		`match_expression { key = "adhar.io/organisation" operator = "DoesNotExist" }`,
		`match_expression { key = "adhar.io/org" operator = "DoesNotExist" }`,
	} {
		if !strings.Contains(unowned, want) {
			t.Errorf("the platform loader lacks %q: it would load an organisation's rules into the platform's tenant", want)
		}
	}
	if strings.Count(loader, "mimir.rules.kubernetes") != 1 {
		t.Error("the loader's static config declares more than the platform's loader; organisations come from the module")
	}

	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH: tenants_test.py not run")
	}
	cmd := exec.Command(py, "-B", "-m", "unittest", "-v", "tenants_test")
	cmd.Dir = filepath.Join(stackPackagesDir(t), "observability", "mimir", "tenants")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("tenants_test.py: %v\n%s", err, out)
	}
}

// The platform's cluster-wide batch rules are copied into every organisation's
// tenant, where its run pods' meters are.
func TestTheBatchAppAlertsAreEvaluatedInEveryTenant(t *testing.T) {
	doc, _ := obsLoadPromRule(t, mimirBatchAlerts)
	if metaLabels(doc)["adhar.io/rules-tenants"] != "every" {
		t.Errorf("%s is not labelled adhar.io/rules-tenants: every: a team's batch alerts would be evaluated against the platform's series only", mimirBatchAlerts)
	}
}

// Prometheus: a tenant's objects are pinned to their namespace; the platform's
// (adhar-system) are not; and only the Mimir path may name a ruler tenant.
func TestPrometheusEnforcesTheNamespaceOfTenantObjects(t *testing.T) {
	prom := obsDocNamed(t, obsDocs(t, kubePromInstall), "Prometheus", "prometheus-kube-prometheus-prometheus")
	if got := obsDig(prom, "spec", "enforcedNamespaceLabel"); got != "namespace" {
		t.Fatalf("Prometheus enforcedNamespaceLabel = %v, want namespace", got)
	}
	excluded := map[string]bool{}
	for _, e := range obsDig(prom, "spec", "excludedFromEnforcement").([]any) {
		ns := fmt.Sprint(obsDig(e, "namespace"))
		if ns != "adhar-system" {
			t.Errorf("excludedFromEnforcement exempts %v outside adhar-system: a tenant's object could steer alerts", e)
		}
		if obsDig(e, "name") == nil {
			excluded[fmt.Sprint(obsDig(e, "resource"))] = true
		}
	}
	for _, r := range []string{"prometheusrules", "servicemonitors", "podmonitors", "probes", "scrapeconfigs"} {
		if !excluded[r] {
			t.Errorf("the platform's %s in adhar-system are enforced too: kube-state-metrics' namespace labels would all read adhar-system", r)
		}
	}
	if obsDig(prom, "spec", "ignoreNamespaceSelectors") == true {
		t.Error("ignoreNamespaceSelectors breaks the platform's kubelet/apiserver monitors (they select kube-system)")
	}
}

func TestPrometheusDropsTheRulerTenantLabel(t *testing.T) {
	docs := obsDocs(t, kubePromInstall)
	prom := obsDocNamed(t, docs, "Prometheus", "prometheus-kube-prometheus-prometheus")
	ref, _ := obsDig(prom, "spec", "additionalAlertRelabelConfigs").(map[string]any)
	if ref == nil {
		t.Fatal("Prometheus has no additionalAlertRelabelConfigs: a tenant rule could set adhar_ruler_tenant and pick its organisation")
	}
	secret := obsDocNamed(t, docs, "Secret", fmt.Sprint(ref["name"]))
	raw, err := base64.StdEncoding.DecodeString(fmt.Sprint(obsDig(secret, "data", fmt.Sprint(ref["key"]))))
	if err != nil {
		t.Fatal(err)
	}
	var relabels []map[string]any
	if err := yaml.Unmarshal(raw, &relabels); err != nil {
		t.Fatal(err)
	}
	for _, r := range relabels {
		if r["action"] == "labeldrop" && regexp.MustCompile(`^(?:`+fmt.Sprint(r["regex"])+`)$`).MatchString("adhar_ruler_tenant") {
			return
		}
	}
	t.Errorf("no alert relabel drops adhar_ruler_tenant: %v", relabels)
}

// evalRoleChain evaluates the one JMESPath shape Grafana's role path is held to:
// `contains(groups[*], 'g') && 'Role' || … || ”`.
func evalRoleChain(t *testing.T, path string, groups []string) string {
	t.Helper()
	term := regexp.MustCompile(`^contains\(groups\[\*\], '([^']+)'\) && '([A-Za-z]+)'$`)
	parts := strings.Split(path, " || ")
	if parts[len(parts)-1] != "''" {
		t.Fatalf("role_attribute_path %q does not end in '' (no role): anyone else would land with a role", path)
	}
	for _, p := range parts[:len(parts)-1] {
		m := term.FindStringSubmatch(p)
		if m == nil {
			t.Fatalf("role_attribute_path term %q is not `contains(groups[*], 'g') && 'Role'`", p)
		}
		if slices.Contains(groups, m[1]) {
			return m[2]
		}
	}
	return ""
}

// Grafana OSS cannot scope a datasource to a user: everyone who signs in reads
// every organisation through it. Only the platform team signs in.
func TestGrafanaSignInIsForThePlatformTeamOnly(t *testing.T) {
	var values map[string]any
	if err := yaml.Unmarshal([]byte(readStackFile(t, kubePromValues)), &values); err != nil {
		t.Fatal(err)
	}
	oauth := obsDig(values, "grafana", "grafana.ini", "auth.generic_oauth")
	if obsDig(oauth, "role_attribute_strict") != true {
		t.Error("grafana role_attribute_strict is not true: a user with no role signs in as Viewer of every organisation")
	}
	path := fmt.Sprint(obsDig(oauth, "role_attribute_path"))
	for groups, want := range map[string]string{
		"platform-admin": "Admin", "super-admin": "Admin", "platform-engineer": "Editor",
		"platform-developer": "Editor", "platform-viewer": "Viewer",
		"org-acme-admin": "", "org-acme": "", "ws-team-acme.web": "", "base-user": "", "": "",
	} {
		if got := evalRoleChain(t, path, strings.Fields(groups)); got != want {
			t.Errorf("groups [%s] sign in to Grafana as %q, want %q", groups, got, want)
		}
	}
}

// Grafana's mimir/loki read every tenant, so the reconciler writes them; a
// static copy would bring back "whichever file loads last wins".
func TestTheStaffDatasourcesAreWrittenByTheReconciler(t *testing.T) {
	raw := readStackFile(t, extraDatasources)
	if regexp.MustCompile(`(?m)^\s+uid: (mimir|loki|tempo)\s*$`).MatchString(raw) {
		t.Errorf("%s declares a mimir, loki or tempo datasource; the observability-tenants reconciler owns those", extraDatasources)
	}
	cm := obsDocNamed(t, obsDocs(t, observabilityTenants), "ConfigMap", "grafana-datasources-tenants")
	if metaLabels(cm)["grafana_datasource"] != "1" {
		t.Error("grafana-datasources-tenants is not labelled grafana_datasource=1: the Grafana sidecar ignores it")
	}
	if _, has := cm["data"]; has {
		t.Error("grafana-datasources-tenants ships data: Argo CD and the reconciler would overwrite each other")
	}
	// The reconciler runs in the mimir package; Loki's datasource comes with it.
	for _, appset := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		on := map[string]bool{}
		for _, el := range loadAppSetElements(t, appset) {
			on[el.ManifestPath] = el.Enabled == "true"
		}
		for _, needs := range []string{"observability/loki-stack/manifests", "observability/tempo/manifests"} {
			if on[needs] && !on["observability/mimir/manifests"] {
				t.Errorf("%s enables %s without mimir: no staff datasource, and for Tempo no trace router", appset, needs)
			}
		}
	}
}

// The backends trust X-Scope-OrgID, adhar_organisation and alert labels from
// whoever reaches them; only the platform namespace may.
func TestObservabilityBackendsAdmitOnlyThePlatformNamespace(t *testing.T) {
	type workload struct{ file, kind, name string }
	guarded := map[string][]workload{
		"observability/kube-prometheus/manifests/tenancy-network.yaml": nil,
		"observability/mimir/manifests/tenancy-network.yaml": {
			{mimirInstall, "Deployment", "mimir-gateway"}, {mimirInstall, "Deployment", "mimir-distributor"},
			{mimirInstall, "Deployment", "mimir-querier"}, {mimirInstall, "Deployment", "mimir-query-frontend"},
			{mimirInstall, "Deployment", "mimir-ruler"}, {mimirInstall, "StatefulSet", "mimir-ingester"},
			{mimirTenantRouter, "Deployment", "mimir-tenant-router"},
			{observabilityTenants, "Deployment", "observability-tenants"},
		},
		"observability/loki-stack/manifests/tenancy-network.yaml": {{lokiInstall, "StatefulSet", "loki"}},
		"observability/tempo/manifests/tenancy-network.yaml":      {{tempoInstall, "StatefulSet", "tempo"}},
	}
	for file, workloads := range guarded {
		var policies []map[string]any
		for _, d := range obsDocs(t, file) {
			if d["kind"] != "CiliumNetworkPolicy" {
				t.Errorf("%s: unexpected %v", file, d["kind"])
				continue
			}
			policies = append(policies, d)
			for _, rule := range obsDig(d, "spec", "ingress").([]any) {
				r := rule.(map[string]any)
				for k, v := range r {
					switch k {
					case "fromEndpoints":
						for _, ep := range v.([]any) {
							if fmt.Sprint(obsDig(ep, "matchLabels")) != "map[k8s:io.kubernetes.pod.namespace:adhar-system]" {
								t.Errorf("%s admits endpoints %v: only adhar-system", file, ep)
							}
						}
					case "fromEntities":
						name := obsDig(d, "metadata", "name")
						for _, e := range v.([]any) {
							// remote-node only where the API server's proxy
							// must reach across nodes (`adhar cost` → Prometheus).
							if e != "kube-apiserver" && e != "host" && (e != "remote-node" || name != "tenancy-prometheus") {
								t.Errorf("%s: %v admits entity %v", file, name, e)
							}
						}
					default:
						t.Errorf("%s ingress rule uses %s", file, k)
					}
				}
			}
			if obsDig(d, "spec", "egress") != nil || obsDig(d, "spec", "ingressDeny") != nil {
				t.Errorf("%s: %v carries more than the ingress allow-list", file, obsDig(d, "metadata", "name"))
			}
		}
		selected := func(podLabels map[string]any) bool {
			for _, p := range policies {
				ok := true
				for k, v := range obsDig(p, "spec", "endpointSelector", "matchLabels").(map[string]any) {
					if podLabels[k] != v {
						ok = false
					}
				}
				if ok {
					return true
				}
			}
			return false
		}
		for _, w := range workloads {
			pod, _ := obsDig(obsDocNamed(t, obsDocs(t, w.file), w.kind, w.name), "spec", "template", "metadata", "labels").(map[string]any)
			if !selected(pod) {
				t.Errorf("%s %s is not selected by any policy in %s", w.kind, w.name, file)
			}
		}
	}
	// Prometheus and Alertmanager are operator-managed: the operator labels
	// their pods with the CR's name (prometheus-operator's statefulset builders).
	want := map[string]string{
		"operator.prometheus.io/name": "prometheus-kube-prometheus-prometheus",
		"alertmanager":                "prometheus-kube-prometheus-alertmanager",
	}
	for _, d := range obsDocs(t, "observability/kube-prometheus/manifests/tenancy-network.yaml") {
		for k, v := range obsDig(d, "spec", "endpointSelector", "matchLabels").(map[string]any) {
			if want[k] == v {
				delete(want, k)
			}
		}
	}
	if len(want) > 0 {
		t.Errorf("Prometheus/Alertmanager not covered: %v", want)
	}
}

// The Loki ratchet (design 0030 §6). Loki ignores X-Scope-OrgID until
// auth_enabled is true, then refuses a request without one. So it flips exactly
// when the last client names a tenant: this lists every file in the stack that
// talks to the shared Loki, and fails on whichever side of the flip is wrong.
func TestLokiAuthFlipsWhenEveryClientNamesATenant(t *testing.T) {
	// How each client names its tenant.
	tenanted := map[string]string{
		"observability/alloy/values.yaml":                                `stage.tenant`,
		"observability/alloy/manifests/install.yaml":                     `stage.tenant`,
		"observability/alloy/manifests/hub-endpoints.yaml":               ``, // the URL Alloy's loki.write uses
		"observability/faro/values.yaml":                                 `tenant_id = "adhar"`,
		"observability/faro/manifests/install.yaml":                      `tenant_id = "adhar"`,
		"observability/kube-prometheus/manifests/extra-datasources.yaml": ``, // a comment only
		// The console sets X-Scope-OrgID per caller (adhar-console proxy.ts,
		// tool-scope.ts observabilityTenant); its server-side readers send the
		// registry's static LOKI_TENANT, which defaults to adhar.
		"core/adhar-console/manifests/install.yaml": ``,
		// falcosidekick's LOKI_TENANT (rendered base64 into its Secret).
		"security/falco/values.yaml": `tenant: adhar`,
		// The observability MCP server: the caller's organisation(s), from the
		// bearer agentgateway validated (adhar-ai clients/tenancy.py).
		"ai/adhar-ai/manifests/mcp-servers.yaml": `name: ADHAR_AI_TELEMETRY_TENANT
              value: "caller"`,
	}
	// Clients that still send no tenant. An entry here holds Loki's auth off;
	// the flip follows when this is empty.
	pending := map[string]string{}
	lokiURL := regexp.MustCompile(`loki\.adhar-system(\.svc(\.cluster\.local)?)?:3100`)
	root := stackPackagesDir(t)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "observability/loki-stack/") || strings.HasPrefix(rel, "observability/mimir/") {
			return nil // Loki itself; the reconciler's datasource carries the header
		}
		raw, err := os.ReadFile(path)
		if err != nil || !lokiURL.Match(raw) {
			return nil
		}
		if marker, ok := tenanted[rel]; ok {
			if marker != "" && !strings.Contains(string(raw), marker) {
				t.Errorf("%s talks to Loki and no longer names a tenant (%s)", rel, marker)
			}
			return nil
		}
		if _, ok := pending[rel]; ok {
			return nil
		}
		t.Errorf("%s talks to Loki and is not known to name a tenant: send X-Scope-OrgID and list it here", rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal([]byte(readStackFile(t, lokiValues)), &values); err != nil {
		t.Fatal(err)
	}
	auth := obsDig(values, "loki", "auth_enabled")
	if len(pending) > 0 && auth != false {
		t.Errorf("loki auth_enabled = %v while %d client(s) send no tenant (%v): their logs would be refused", auth, len(pending), sortedStrings(pending))
	}
	if len(pending) == 0 && auth != true {
		t.Error("every Loki client names a tenant: set loki.auth_enabled: true (design 0030 §6)")
	}
	if obsDig(values, "loki", "querier", "multi_tenant_queries_enabled") != true {
		t.Error("loki querier.multi_tenant_queries_enabled is not true: staff cannot read across organisations")
	}
}

func sortedStrings(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// The public push routes (mimir/loki/tempo.<host>) take any X-Scope-OrgID or
// adhar_organisation a writer sends, so only the platform team and the
// data-plane service accounts (Keycloak group platform-telemetry-writer) may pass
// the proxy; Mimir's goes to the gateway, whose push path is the tenant router.
// The proxies are generated (hack/gen-sso.sh): the regeneration command recorded
// in each file must carry the same flags, or the next regeneration drops them.
func TestTheTelemetryPushRoutesAdmitOnlyThePlatformTeamAndItsWriters(t *testing.T) {
	want := []string{"platform-admin", "platform-engineer", "platform-telemetry-writer"}
	for pkg, upstream := range map[string]string{
		"observability/mimir":      "http://mimir-gateway.adhar-system.svc.cluster.local:8080",
		"observability/loki-stack": "http://loki.adhar-system.svc.cluster.local:3100",
		// Spokes' traces are split by organisation like the hub's (design 0030 §10).
		"observability/tempo": "http://tempo-tenant-router.adhar-system.svc.cluster.local:4318",
	} {
		rel := pkg + "/manifests/sso.yaml"
		dep := obsDocNamed(t, obsDocs(t, rel), "Deployment", strings.TrimSuffix(filepath.Base(pkg), "-stack")+"-oauth2-proxy")
		var groups []string
		var upstreams []string
		for _, a := range obsDig(dep, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)["args"].([]any) {
			s := fmt.Sprint(a)
			if v, ok := strings.CutPrefix(s, "--allowed-group="); ok {
				groups = append(groups, v)
			}
			if v, ok := strings.CutPrefix(s, "--upstream="); ok {
				upstreams = append(upstreams, v)
			}
		}
		if !slices.Equal(groups, want) {
			t.Errorf("%s admits groups %v, want %v: any realm user could push into any organisation's tenant", rel, groups, want)
		}
		if !slices.Equal(upstreams, []string{upstream}) {
			t.Errorf("%s forwards to %v, want [%s]", rel, upstreams, upstream)
		}
		regen := regexp.MustCompile(`(?m)^#\s+SSO_BEARER=1 hack/gen-sso\.sh (.+)$`).FindStringSubmatch(readStackFile(t, rel))
		if regen == nil || !strings.Contains(regen[1], "--allowed-group=platform-admin --allowed-group=platform-engineer --allowed-group=platform-telemetry-writer") {
			t.Errorf("%s: its recorded regeneration command does not carry the allowed groups; the next regeneration drops them", rel)
		}
	}
}

// The observability MCP server picks each query's tenant from the caller's
// bearer. agentgateway removes the token after validating it, so it must hand it
// through to that target — and to no other, which never needs it.
func TestTheObservabilityMCPServerReadsAsTheCaller(t *testing.T) {
	be := obsDocNamed(t, obsDocs(t, "ai/agentgateway/manifests/mcp-federation.yaml"), "AgentgatewayBackend", "adhar-mcp")
	for _, tgt := range obsDig(be, "spec", "mcp", "targets").([]any) {
		name := fmt.Sprint(obsDig(tgt, "name"))
		pass := obsDig(tgt, "static", "policies", "auth", "passthrough") != nil
		if name == "observability" && !pass {
			t.Error("the observability MCP target does not pass the caller's token through: every telemetry query would have no organisation")
		}
		if name != "observability" && pass {
			t.Errorf("MCP target %s receives the caller's token; only observability needs it", name)
		}
	}
	var found bool
	for _, d := range obsDocs(t, "ai/adhar-ai/manifests/mcp-servers.yaml") {
		if d["kind"] != "Deployment" || obsDig(d, "metadata", "name") != "adhar-ai-mcp-observability" {
			continue
		}
		for _, c := range obsDig(d, "spec", "template", "spec", "containers").([]any) {
			for _, e := range obsDig(c, "env").([]any) {
				if obsDig(e, "name") == "ADHAR_AI_TELEMETRY_TENANT" && obsDig(e, "value") == "caller" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Error("adhar-ai-mcp-observability does not run ADHAR_AI_TELEMETRY_TENANT=caller: its Loki/Mimir reads carry no organisation")
	}
}

// Tempo keeps one tenant per organisation (design 0030 §10). A push carries one
// tenant, so mixed senders go through tempo-tenant-router, which files each span
// under the adhar.organisation the DaemonSet's engine set from the sender's
// namespace; platform-only senders name `adhar` themselves.
func TestTempoIsSplitByOrganisation(t *testing.T) {
	cm := obsDocNamed(t, obsDocs(t, tempoInstall), "ConfigMap", "tempo")
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(fmt.Sprint(obsDig(cm, "data", "tempo.yaml"))), &cfg); err != nil {
		t.Fatal(err)
	}
	if obsDig(cfg, "multitenancy_enabled") != true {
		t.Error("tempo multitenancy_enabled is not true: every organisation's traces share one tenant")
	}
	rw := fmt.Sprint(obsDig(cfg, "metrics_generator", "storage", "remote_write"))
	if !strings.Contains(rw, "http://mimir-distributor-headless.adhar-system.svc.cluster.local:8080/api/v1/push") {
		t.Errorf("tempo's metrics-generator writes to %s; it must reach the distributor, which honours its per-tenant X-Scope-OrgID (the gateway's router would file every span metric under adhar)", rw)
	}

	hub := obsDocNamed(t, obsDocs(t, alloyHubEndpoints), "ConfigMap", "observability-hub")
	if u := obsDig(hub, "data", "HUB_TEMPO_URL"); u != "http://tempo-tenant-router.adhar-system.svc.cluster.local:4318" {
		t.Errorf("HUB_TEMPO_URL = %v: the engine's mixed spans must go through tempo-tenant-router", u)
	}
	engine := alloyOTelConfig(t)
	if e := obsDig(engine, "exporters", "otlp_http/tempo", "endpoint"); e != "${env:HUB_TEMPO_URL}" {
		t.Errorf("the engine's traces go to %v, not HUB_TEMPO_URL", e)
	}

	docs := obsDocs(t, observabilityTenants)
	loader, _ := obsDig(obsDocNamed(t, docs, "ConfigMap", "observability-tenants-loader"), "data", "config.alloy").(string)
	flat := regexp.MustCompile(`\s+`).ReplaceAllString(loader, " ")
	for what, want := range map[string]string{
		"every span reaches the platform pipeline and each organisation's": `traces = array.concat([otelcol.processor.filter.platform_traces.input], organisations.organisations.all.traces)`,
		"the platform pipeline keeps only unattributed and adhar spans":    `span = ["resource.attributes[\"adhar.organisation\"] != nil and resource.attributes[\"adhar.organisation\"] != \"adhar\""]`,
		"the platform pipeline pushes as adhar":                            `headers = { "X-Scope-OrgID" = "adhar" }`,
		"the organisations' pipelines push to Tempo":                       `tempo = "http://tempo.adhar-system.svc.cluster.local:4318"`,
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("the trace router lacks %s: want %q", what, want)
		}
	}
	svc := obsDocNamed(t, docs, "Service", "tempo-tenant-router")
	if fmt.Sprint(obsDig(svc, "spec", "selector")) != "map[app.kubernetes.io/name:observability-tenants]" {
		t.Errorf("tempo-tenant-router selects %v", obsDig(svc, "spec", "selector"))
	}

	tracing := obsDocNamed(t, obsDocs(t, "ai/agentgateway/manifests/tracing.yaml"), "AgentgatewayPolicy", "agentgateway-tracing")
	// Through Alloy since 2026-12-05 (the GenAI fan-out to Langfuse):
	// its traces pipeline exports to HUB_TEMPO_URL, the router, asserted above.
	if n := obsDig(tracing, "spec", "frontend", "tracing", "backendRef", "name"); n != "alloy" {
		t.Errorf("agentgateway traces to %v: it cannot set X-Scope-OrgID, so it must go through Alloy, whose traces pipeline reaches tempo-tenant-router", n)
	}
	if !strings.Contains(readStackFile(t, "observability/faro/manifests/install.yaml"), `headers  = { "X-Scope-OrgID" = "adhar" }`) {
		t.Error("Faro pushes browser traces to Tempo without naming the platform's tenant")
	}
}

// One Grafana org per organisation (design 0030 §10): Grafana reads the
// reconciler's org mapping from env, finds the groups in the token, and the
// reconciler may touch exactly the objects it needs — never a Role broad enough
// to rewrite another Deployment or ConfigMap.
func TestGrafanaGivesEachOrganisationItsOwnOrg(t *testing.T) {
	var values map[string]any
	if err := yaml.Unmarshal([]byte(readStackFile(t, kubePromValues)), &values); err != nil {
		t.Fatal(err)
	}
	if got := obsDig(values, "grafana", "grafana.ini", "auth.generic_oauth", "org_attribute_path"); got != "groups" {
		t.Errorf("grafana org_attribute_path = %v, want groups: org_mapping would match nothing", got)
	}
	found := false
	for _, e := range obsDig(values, "grafana", "envFromConfigMaps").([]any) {
		if obsDig(e, "name") == "grafana-org-mapping" && obsDig(e, "optional") == true {
			found = true
		}
	}
	if !found {
		t.Error("grafana does not read GF_AUTH_GENERIC_OAUTH_ORG_MAPPING from ConfigMap grafana-org-mapping (optional)")
	}

	docs := obsDocs(t, observabilityTenants)
	if _, has := obsDocNamed(t, docs, "ConfigMap", "grafana-org-mapping")["data"]; has {
		t.Error("grafana-org-mapping ships data: Argo CD and the reconciler would overwrite each other")
	}
	role := obsDocNamed(t, docs, "Role", "observability-tenants")
	for _, r := range obsDig(role, "rules").([]any) {
		names, _ := obsDig(r, "resourceNames").([]any)
		if len(names) == 0 {
			t.Errorf("observability-tenants Role rule %v names no resources: it would reach every one", r)
		}
		for _, v := range obsDig(r, "verbs").([]any) {
			if v == "create" || v == "delete" || v == "update" || v == "*" {
				t.Errorf("observability-tenants Role grants %v on %v", v, obsDig(r, "resources"))
			}
		}
		if fmt.Sprint(obsDig(r, "resources")) == "[deployments]" && fmt.Sprint(names) != "[prometheus-grafana]" {
			t.Errorf("observability-tenants may patch deployments %v; only Grafana's", names)
		}
	}
	dep := obsDocNamed(t, docs, "Deployment", "observability-tenants")
	var creds int
	for _, c := range obsDig(dep, "spec", "template", "spec", "containers").([]any) {
		env, _ := obsDig(c, "env").([]any)
		for _, e := range env {
			if obsDig(e, "valueFrom", "secretKeyRef", "name") == "prometheus-grafana" {
				creds++
			}
		}
	}
	if creds != 2 {
		t.Errorf("the reconciler reads %d Grafana admin credential keys from prometheus-grafana, want 2", creds)
	}
}

// `adhar cost` queries Prometheus through the API server's service proxy. On
// a kubeadm cluster the API server runs on the control-plane node's host
// network, so the proxy reaches a Prometheus on a worker as remote-node; a
// policy admitting only kube-apiserver and host made `adhar cost` time out on
// every compute-mode cluster (Civo, 2026-12-14).
func TestTheAPIServerProxyReachesPrometheusFromAnotherNode(t *testing.T) {
	for _, d := range obsDocs(t, "observability/kube-prometheus/manifests/tenancy-network.yaml") {
		if obsDig(d, "metadata", "name") != "tenancy-prometheus" {
			continue
		}
		for _, rule := range obsDig(d, "spec", "ingress").([]any) {
			for _, e := range asAnySlice(rule.(map[string]any)["fromEntities"]) {
				if e == "remote-node" {
					return
				}
			}
		}
		t.Fatal("tenancy-prometheus does not admit remote-node: the API server's proxy cannot reach a Prometheus on a worker")
	}
	t.Fatal("no tenancy-prometheus policy")
}

func asAnySlice(v any) []any {
	s, _ := v.([]any)
	return s
}
