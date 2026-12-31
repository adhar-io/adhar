package adharplatform

// The APISIX package (application/apisix, 2026-12-31): the platform's API
// gateway for team APIs, beside the Cilium edge. Each guard pins one decision
// whose failure is silent or destructive:
//
//   - the Gateway API CRDs belong to the bootstrap: a second copy from the APISIX
//     chart would move them under Cilium's Gateway;
//   - no chart-rendered Secret or admission webhook: helm template re-rolls a
//     generated admin key on every regeneration (breaking every client at once)
//     and a webhook certificate would commit its private key into Git;
//   - the admin key the gateway, the controller's GatewayProxy and the admin-UI
//     proxy use is one ESO-minted Secret, never an inline value;
//   - the Admin API is reachable from adhar-system only, and the admin UI only
//     through the SSO proxy;
//   - routes refer to the OIDC client secret by $env://, so it is never stored
//     in etcd;
//   - production runs it, the local profile wires it but leaves it off.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

const apisixDir = "application/apisix/"

func apisixInstall(t *testing.T) []map[string]any {
	t.Helper()
	return obsDocs(t, apisixDir+"manifests/install.yaml")
}

func TestAPISIXShipsNoGatewayAPICRDs(t *testing.T) {
	var apisixCRDs int
	for _, d := range apisixInstall(t) {
		if d["kind"] != "CustomResourceDefinition" {
			continue
		}
		group := fmt.Sprint(obsDig(d, "spec", "group"))
		switch group {
		case "gateway.networking.k8s.io":
			t.Errorf("apisix install.yaml ships the Gateway API CRD %v: those belong to the bootstrap, on the version "+
				"Cilium is built against (ingress-controller.crds.gatewayAPI.enabled must stay false)", obsDig(d, "metadata", "name"))
		case "apisix.apache.org":
			apisixCRDs++
		default:
			t.Errorf("apisix install.yaml ships an unexpected CRD in group %s", group)
		}
	}
	if apisixCRDs == 0 {
		t.Error("apisix install.yaml ships no apisix.apache.org CRDs: ApisixRoute/ApisixPluginConfig and the controller's " +
			"GatewayProxy would never be served (render with --include-crds)")
	}
	gen := readStackFile(t, apisixDir+"generate-manifests.sh")
	if !regexp.MustCompile(`(?m)^[^#\n]*--include-crds`).MatchString(gen) {
		t.Error("generate-manifests.sh no longer renders with --include-crds")
	}
	// The platform runs Kubernetes 1.38: the chart's capability checks must
	// render against it, not helm's built-in default version.
	if !regexp.MustCompile(`(?m)^[^#\n]*helm template[^\n]*--kube-version 1\.38\.0`).MatchString(gen) {
		t.Error("generate-manifests.sh must render with --kube-version 1.38.0")
	}
}

func TestAPISIXRendersNoSecretAndNoAdmissionWebhook(t *testing.T) {
	for _, d := range apisixInstall(t) {
		switch d["kind"] {
		case "Secret":
			t.Errorf("apisix install.yaml ships Secret/%v: a chart-generated credential is re-rolled on every "+
				"regeneration; the admin keys come from manifests/admin-credentials.yaml", obsDig(d, "metadata", "name"))
		case "ValidatingWebhookConfiguration", "MutatingWebhookConfiguration":
			t.Errorf("apisix install.yaml ships %v/%v: the webhook's render-time certificate commits a private key into Git",
				d["kind"], obsDig(d, "metadata", "name"))
		case "StatefulSet":
			t.Errorf("apisix install.yaml ships StatefulSet/%v: the chart's Bitnami etcd must stay off (manifests/etcd.yaml)",
				obsDig(d, "metadata", "name"))
		}
	}
	values := readStackFile(t, apisixDir+"values.yaml")
	if strings.Contains(values, "BEGIN") && strings.Contains(values, "PRIVATE KEY") {
		t.Error("apisix values.yaml carries a private key")
	}
}

// adminKeyRef returns the secretKeyRef an env var (or GatewayProxy adminKey) reads.
func secretRefOf(v any) (name, key string) {
	ref, _ := obsDig(v, "valueFrom", "secretKeyRef").(map[string]any)
	if ref == nil {
		return "", ""
	}
	return fmt.Sprint(ref["name"]), fmt.Sprint(ref["key"])
}

func TestAPISIXAdminKeyIsOneESOMintedSecret(t *testing.T) {
	const secret = "apisix-admin-credentials"
	docs := apisixInstall(t)

	gw := obsDocNamed(t, docs, "Deployment", "apisix")
	var adminEnv map[string]any
	for _, c := range modelPodContainers(gw) {
		if c["name"] != "apisix" {
			continue
		}
		envs, _ := c["env"].([]any)
		for _, e := range envs {
			if m, _ := e.(map[string]any); m["name"] == "APISIX_ADMIN_KEY" {
				adminEnv = m
			}
		}
	}
	if adminEnv == nil {
		t.Fatal("the apisix container has no APISIX_ADMIN_KEY env var")
	}
	if _, inline := adminEnv["value"]; inline {
		t.Error("APISIX_ADMIN_KEY is an inline value: the gateway's whole control would sit in Git")
	}
	if n, k := secretRefOf(adminEnv); n != secret || k != "admin" {
		t.Errorf("APISIX_ADMIN_KEY reads %s/%s, want %s/admin", n, k, secret)
	}

	gp := obsDocNamed(t, docs, "GatewayProxy", "apisix-config")
	adminKey := obsDig(gp, "spec", "provider", "controlPlane", "auth", "adminKey")
	if _, inline := adminKey.(map[string]any)["value"]; inline {
		t.Error("the GatewayProxy carries the admin key inline")
	}
	if n, k := secretRefOf(adminKey); n != secret || k != "admin" {
		t.Errorf("the ingress controller's GatewayProxy reads %s/%s, want %s/admin", n, k, secret)
	}

	es := obsDocNamed(t, obsDocs(t, apisixDir+"manifests/admin-credentials.yaml"), "ExternalSecret", secret)
	if obsDig(es, "spec", "refreshPolicy") != "CreatedOnce" {
		t.Error("apisix-admin-credentials must be CreatedOnce: a rolled admin key breaks every registered client at once")
	}
	if !strings.Contains(fmt.Sprint(obsDig(es, "metadata", "annotations")), "Prune=false") {
		t.Error("apisix-admin-credentials must not be pruned: it would roll the key on a re-enable")
	}

	ui := obsDocNamed(t, obsDocs(t, apisixDir+"manifests/admin-ui.yaml"), "Deployment", "apisix-admin-ui")
	found := false
	for _, c := range modelPodContainers(ui) {
		envs, _ := c["env"].([]any)
		for _, e := range envs {
			if n, k := secretRefOf(e); n == secret && k == "admin" {
				found = true
			}
		}
	}
	if !found {
		t.Error("the admin-UI proxy no longer injects the admin key from apisix-admin-credentials: the UI would ask " +
			"each person to paste the gateway's key")
	}
}

func TestAPISIXAdminAPIIsFencedToThePlatformNamespace(t *testing.T) {
	cnp := obsDocNamed(t, obsDocs(t, apisixDir+"manifests/network-policy.yaml"), "CiliumNetworkPolicy", "apisix-gateway")
	rules, _ := obsDig(cnp, "spec", "ingress").([]any)
	admitted := false
	for _, r := range rules {
		ports := fmt.Sprint(obsDig(r, "toPorts"))
		if !strings.Contains(ports, "9180") {
			continue
		}
		if ents := obsDig(r, "fromEntities"); ents != nil {
			t.Errorf("the Admin API port is admitted from entities %v: anything that reaches it controls every route", ents)
		}
		peers, _ := obsDig(r, "fromEndpoints").([]any)
		for _, p := range peers {
			labels, _ := obsDig(p, "matchLabels").(map[string]any)
			if labels["k8s:io.kubernetes.pod.namespace"] != "adhar-system" {
				t.Errorf("the Admin API port admits endpoints outside adhar-system (%v)", labels)
			} else {
				admitted = true
			}
		}
	}
	if !admitted {
		t.Error("no rule admits the Admin API (9180) from adhar-system: the ingress controller cannot apply routes")
	}

	ui := obsDocNamed(t, obsDocs(t, apisixDir+"manifests/admin-ui.yaml"), "CiliumNetworkPolicy", "apisix-admin-ui")
	for _, r := range obsDig(ui, "spec", "ingress").([]any) {
		peers, _ := obsDig(r, "fromEndpoints").([]any)
		for _, p := range peers {
			if fmt.Sprint(obsDig(p, "matchLabels", "app")) != "apisix-oauth2-proxy" {
				t.Errorf("the key-injecting admin-UI proxy admits %v: anything reaching it acts as the gateway's administrator",
					obsDig(p, "matchLabels"))
			}
		}
	}

	route := readStackFile(t, apisixDir+"manifests/httproute.yaml.tmpl")
	if strings.Contains(route, "apisix-admin\n") || strings.Contains(route, "name: apisix-admin-ui") {
		t.Error("an HTTPRoute sends the edge straight to the Admin API or the key-injecting proxy, past the SSO gate")
	}
	if !strings.Contains(route, "name: apisix-oauth2-proxy") {
		t.Error("apisix.<host> no longer goes through apisix-oauth2-proxy")
	}
}

func TestAPISIXRoutesNeverCarryTheOIDCClientSecret(t *testing.T) {
	pc := obsDocNamed(t, obsDocs(t, apisixDir+"manifests/plugin-config.yaml"), "ApisixPluginConfig", "keycloak-jwt")
	plugins, _ := obsDig(pc, "spec", "plugins").([]any)
	var oidc map[string]any
	for _, p := range plugins {
		if m, _ := p.(map[string]any); m["name"] == "openid-connect" {
			oidc, _ = m["config"].(map[string]any)
		}
	}
	if oidc == nil {
		t.Fatal("keycloak-jwt has no openid-connect plugin")
	}
	if got := fmt.Sprint(oidc["client_secret"]); got != "$env://APISIX_OIDC_CLIENT_SECRET" {
		t.Errorf("keycloak-jwt client_secret = %q: a literal secret is written into etcd and readable through the Admin API", got)
	}
	values := readStackFile(t, apisixDir+"values.yaml")
	if !strings.Contains(values, "- APISIX_OIDC_CLIENT_SECRET") {
		t.Error("values.yaml no longer lists APISIX_OIDC_CLIENT_SECRET in apisix.nginx.envs: $env:// cannot see it")
	}
	gw := obsDocNamed(t, apisixInstall(t), "Deployment", "apisix")
	found := false
	for _, c := range modelPodContainers(gw) {
		envs, _ := c["env"].([]any)
		for _, e := range envs {
			m, _ := e.(map[string]any)
			if m["name"] == "APISIX_OIDC_CLIENT_SECRET" {
				if n, k := secretRefOf(m); n == "apisix-oidc" && k == "clientSecret" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Error("the apisix container does not read APISIX_OIDC_CLIENT_SECRET from apisix-oidc/clientSecret")
	}
}

func TestAPISIXIsOnInProductionAndWiredLocally(t *testing.T) {
	want := map[string]string{
		"adhar-appset-production.yaml": "true",
		"adhar-appset-local.yaml":      "false",
	}
	for file, enabled := range want {
		var el *appSetElement
		for _, e := range loadAppSetElements(t, file) {
			if e.Name == "apisix" {
				e := e
				el = &e
			}
		}
		if el == nil {
			t.Errorf("%s has no apisix element", file)
			continue
		}
		if el.Enabled != enabled {
			t.Errorf("%s: apisix enabled = %q, want %q", file, el.Enabled, enabled)
		}
		if el.ManifestPath != apisixDir+"manifests" || el.Namespace != "adhar-system" {
			t.Errorf("%s: apisix element = %+v", file, *el)
		}
	}
}

// --- Observability (2026-12-31) ---------------------------------------------------------
//
// apisixExportedSeries is every series the APISIX dashboards and alerts may read, each
// checked against its source: APISIX 3.21.0 apisix/plugins/prometheus/exporter.lua (counters
// carry no _total suffix there; apisix_http_requests_total is a GAUGE of that name),
// apisix-ingress-controller 2.2.0 pkg/metrics/metrics.go, kube-state-metrics and cAdvisor.
// A panel or alert on a name outside it reads "No data" or never fires, and looks healthy.
var apisixExportedSeries = map[string]bool{
	"apisix_http_status":                              true,
	"apisix_http_latency_bucket":                      true,
	"apisix_http_latency_sum":                         true,
	"apisix_http_latency_count":                       true,
	"apisix_bandwidth":                                true,
	"apisix_nginx_http_current_connections":           true,
	"apisix_http_requests_total":                      true,
	"apisix_etcd_reachable":                           true,
	"apisix_node_info":                                true,
	"apisix_etcd_modify_indexes":                      true,
	"apisix_upstream_status":                          true,
	"apisix_shared_dict_capacity_bytes":               true,
	"apisix_shared_dict_free_space_bytes":             true,
	"apisix_ingress_adc_sync_total":                   true,
	"apisix_ingress_adc_sync_duration_seconds_bucket": true,
	"apisix_ingress_adc_execution_errors_total":       true,
	"apisix_ingress_status_update_queue_length":       true,
	"kube_deployment_status_replicas_available":       true,
	"kube_statefulset_status_replicas_ready":          true,
	"container_cpu_usage_seconds_total":               true,
	"container_memory_working_set_bytes":              true,
	"up":                                              true,
}

var apisixSeriesRef = regexp.MustCompile(`\b((?:apisix|kube|container)_[a-zA-Z0-9_]+|up)\s*[{\[)]`)

// apisixSeriesIn returns the series names a PromQL expression reads.
func apisixSeriesIn(expr string) []string {
	var out []string
	for _, m := range apisixSeriesRef.FindAllStringSubmatch(expr, -1) {
		out = append(out, m[1])
	}
	return out
}

func TestAPISIXIsScrapedAndTraced(t *testing.T) {
	docs := apisixInstall(t)

	sm := obsDocNamed(t, docs, "ServiceMonitor", "apisix")
	if obsDig(sm, "metadata", "namespace") != "adhar-system" {
		t.Error("the APISIX ServiceMonitor is not in adhar-system")
	}
	eps, _ := obsDig(sm, "spec", "endpoints").([]any)
	if len(eps) != 1 || fmt.Sprint(obsDig(eps[0], "path")) != "/apisix/prometheus/metrics" ||
		fmt.Sprint(obsDig(eps[0], "targetPort")) != "prometheus" {
		t.Errorf("the APISIX ServiceMonitor endpoints = %v, want targetPort prometheus at /apisix/prometheus/metrics", eps)
	}
	ctl := obsDocNamed(t, docs, "ServiceMonitor", "apisix-ingress-controller")
	if obsDig(ctl, "metadata", "namespace") != "adhar-system" {
		t.Errorf("the controller's ServiceMonitor is in %v: the chart default `monitoring` namespace does not exist here",
			obsDig(ctl, "metadata", "namespace"))
	}

	gp := obsDocNamed(t, docs, "GatewayProxy", "apisix-config")
	global := map[string]bool{}
	for _, p := range obsDig(gp, "spec", "plugins").([]any) {
		if obsDig(p, "enabled") == true {
			global[fmt.Sprint(obsDig(p, "name"))] = true
		}
	}
	for _, want := range []string{"prometheus", "opentelemetry", "request-id"} {
		if !global[want] {
			t.Errorf("the GatewayProxy does not enable %s globally: routes without their own %s publish nothing", want, want)
		}
	}
	// APISIX 3.21's opentelemetry reads its collector from PLUGIN METADATA (opentelemetry.lua
	// _M.rewrite); configured only as a plugin attribute it is accepted and ignored.
	addr := fmt.Sprint(obsDig(gp, "spec", "pluginMetadata", "opentelemetry", "collector", "address"))
	if addr != "alloy.adhar-system.svc.cluster.local:4318" {
		t.Errorf("opentelemetry plugin metadata collector = %q, want the platform's Alloy OTLP/HTTP endpoint", addr)
	}
	if obsDig(gp, "spec", "pluginMetadata", "opentelemetry", "set_ngx_var") != true {
		t.Error("opentelemetry set_ngx_var is off: access-log lines carry no trace_id and cannot open their trace")
	}

	cm := obsDocNamed(t, docs, "ConfigMap", "apisix")
	conf := fmt.Sprint(obsDig(cm, "data", "config.yaml"))
	for _, v := range []string{"$opentelemetry_trace_id", "$http_x_request_id", "access_log_format_escape: json"} {
		if !strings.Contains(conf, v) {
			t.Errorf("the APISIX access log format lacks %s: logs in Loki would not link to traces", v)
		}
	}
}

func TestAPISIXDashboardsReadOnlyExportedSeries(t *testing.T) {
	want := map[string]string{"dashboard-gateway.yaml": "apisix-gateway", "dashboard-routes.yaml": "apisix-routes"}
	for file, uid := range want {
		cm := obsDocs(t, apisixDir+"manifests/"+file)[0]
		if obsDig(cm, "metadata", "annotations", "grafana_folder") != "Networking" {
			t.Errorf("%s is not filed under Networking", file)
		}
		data, _ := obsDig(cm, "data").(map[string]any)
		if len(data) != 1 {
			t.Fatalf("%s carries %d dashboards, want 1", file, len(data))
		}
		var dash struct {
			UID        string `json:"uid"`
			Templating struct {
				List []struct {
					Name string `json:"name"`
				} `json:"list"`
			} `json:"templating"`
			Panels []struct {
				Type    string `json:"type"`
				Targets []struct {
					Expr string `json:"expr"`
				} `json:"targets"`
			} `json:"panels"`
		}
		for _, raw := range data {
			if err := json.Unmarshal([]byte(fmt.Sprint(raw)), &dash); err != nil {
				t.Fatalf("%s is not valid JSON: %v", file, err)
			}
		}
		if dash.UID != uid {
			t.Errorf("%s uid = %q, want %q", file, dash.UID, uid)
		}
		vars := map[string]bool{}
		for _, v := range dash.Templating.List {
			vars[v.Name] = true
		}
		for _, v := range []string{"datasource", "route", "service", "consumer"} {
			if !vars[v] {
				t.Errorf("%s has no $%s variable", file, v)
			}
		}
		series := 0
		for _, p := range dash.Panels {
			for _, tg := range p.Targets {
				names := apisixSeriesIn(tg.Expr)
				if len(names) == 0 {
					t.Errorf("%s: no known series in %q", file, tg.Expr)
				}
				for _, n := range names {
					series++
					if !apisixExportedSeries[n] {
						t.Errorf("%s reads %s, which nothing on the platform exports (expr %q)", file, n, tg.Expr)
					}
				}
			}
		}
		if series < 10 {
			t.Errorf("%s reads only %d series; this guard is not reading its panels", file, series)
		}
	}
	gen := readStackFile(t, apisixDir+"dashboards.py")
	if !strings.Contains(gen, "dashboard-gateway.yaml") || !strings.Contains(gen, "dashboard-routes.yaml") {
		t.Error("dashboards.py no longer writes both dashboards")
	}
}

func TestAPISIXAlerts(t *testing.T) {
	rule := obsDocNamed(t, obsDocs(t, apisixDir+"manifests/alerts.yaml"), "PrometheusRule", "apisix")
	if obsDig(rule, "metadata", "labels", rulesTargetLabel) != nil {
		t.Errorf("the APISIX rules are labelled %s: they would be evaluated by the Mimir ruler, not Prometheus, which scrapes APISIX",
			rulesTargetLabel)
	}
	got := map[string]bool{}
	for _, g := range obsDig(rule, "spec", "groups").([]any) {
		for _, r := range obsDig(g, "rules").([]any) {
			name := fmt.Sprint(obsDig(r, "alert"))
			got[name] = true
			sev := fmt.Sprint(obsDig(r, "labels", "severity"))
			if sev != "warning" && sev != "critical" {
				t.Errorf("%s severity = %q, want warning or critical (the Alertmanager routes on it)", name, sev)
			}
			if obsDig(r, "labels", "source") != "apisix" {
				t.Errorf("%s has no source: apisix label", name)
			}
			if obsDig(r, "annotations", "summary") == nil || obsDig(r, "annotations", "description") == nil {
				t.Errorf("%s lacks a summary or description", name)
			}
			expr := fmt.Sprint(obsDig(r, "expr"))
			names := apisixSeriesIn(expr)
			if len(names) == 0 {
				t.Errorf("%s reads no known series: %q", name, expr)
			}
			for _, n := range names {
				if !apisixExportedSeries[n] {
					t.Errorf("%s reads %s, which nothing exports: it can never fire", name, n)
				}
			}
		}
	}
	for _, want := range []string{
		"ApisixGatewayUnavailable", "ApisixIngressControllerUnavailable", "ApisixEtcdUnavailable",
		"ApisixEtcdUnreachable", "ApisixRouteHigh5xxRatio", "ApisixRouteHighP99Latency", "ApisixUpstreamUnhealthy",
	} {
		if !got[want] {
			t.Errorf("alert %s is missing", want)
		}
	}
	// Availability must come from kube-state-metrics: a dead pod publishes no apisix_* series.
	for _, g := range obsDig(rule, "spec", "groups").([]any) {
		for _, r := range obsDig(g, "rules").([]any) {
			name := fmt.Sprint(obsDig(r, "alert"))
			if strings.HasSuffix(name, "Unavailable") && !strings.Contains(fmt.Sprint(obsDig(r, "expr")), "kube_") {
				t.Errorf("%s does not read kube-state-metrics: it goes silent exactly when the component is down", name)
			}
		}
	}
}

// One APISIX serves every team, and anyone who can edit a namespace can program
// it (adhar-apisix-route-publisher is aggregated into admin/edit). The policy
// adhar-tenant-api-routes is what keeps a team to its own paths, keeps code out
// of the gateway (a pod in adhar-system) and keeps the gateway from proxying
// into the cluster. Its behaviour is proven by policy-tests/tenant-api-routes
// (make policy-test); this pins what those fixtures cannot see: that it stays an
// enforced, background-scanned policy over every kind that programs the gateway,
// that Kyverno may read those kinds (a background policy is never Ready
// otherwise), that it lands after the CRDs, and that nobody widens the plugin
// allow-list with a plugin that runs code or picks its own upstream.
func TestAPISIXTenantAPIsAreConfinedToTheirNamespace(t *testing.T) {
	docs := obsDocs(t, apisixDir+"manifests/tenant-api-routes.yaml")
	policy := obsDocNamed(t, docs, "ValidatingPolicy", "adhar-tenant-api-routes")
	spec, _ := policy["spec"].(map[string]any)
	if spec["failurePolicy"] != "Ignore" {
		t.Errorf("failurePolicy = %v; platform policies are fail-open (DEC-4)", spec["failurePolicy"])
	}
	if got := toStrings(spec["validationActions"]); len(got) != 1 || got[0] != "Deny" {
		t.Errorf("validationActions = %v, want [Deny]", got)
	}
	eval, _ := spec["evaluation"].(map[string]any)
	bg, _ := eval["background"].(map[string]any)
	if bg["enabled"] != true {
		t.Error("background scanning is off: objects admitted while Kyverno was away would never be reported")
	}

	// Every kind that programs the gateway from a team namespace is matched.
	matched := map[string]bool{}
	mc, _ := spec["matchConstraints"].(map[string]any)
	for _, r := range toSlice(mc["resourceRules"]) {
		rm, _ := r.(map[string]any)
		for _, g := range toStrings(rm["apiGroups"]) {
			for _, res := range toStrings(rm["resources"]) {
				matched[g+"/"+res] = true
			}
		}
	}
	apisixKinds := []string{"apisixroutes", "apisixpluginconfigs", "apisixconsumers", "apisixupstreams"}
	for _, res := range apisixKinds {
		if !matched["apisix.apache.org/"+res] {
			t.Errorf("the policy does not match apisix.apache.org/%s", res)
		}
	}
	if !matched["networking.k8s.io/ingresses"] {
		t.Error("the policy does not match Ingresses: one of class apisix programs the gateway too")
	}
	// ...and the publisher role grants nothing the policy does not judge.
	for _, d := range obsDocs(t, apisixDir+"manifests/route-publisher-rbac.yaml") {
		if meta, _ := d["metadata"].(map[string]any); meta["name"] != "adhar-apisix-route-publisher" {
			continue
		}
		for _, r := range toSlice(d["rules"]) {
			rm, _ := r.(map[string]any)
			for _, res := range toStrings(rm["resources"]) {
				if !strings.Contains(res, "/") && !matched["apisix.apache.org/"+res] {
					t.Errorf("adhar-apisix-route-publisher lets teams write %s, which adhar-tenant-api-routes does not judge", res)
				}
			}
		}
	}

	// The reports controller may read every apisix kind the policy matches.
	rbac := obsDocNamed(t, obsDocs(t, apisixDir+"manifests/tenant-api-routes-reports-rbac.yaml"), "ClusterRole", "adhar-tenant-api-routes-reports")
	meta, _ := rbac["metadata"].(map[string]any)
	if labels, _ := meta["labels"].(map[string]any); labels["rbac.kyverno.io/aggregate-to-reports-controller"] != "true" {
		t.Error("the reports RBAC is not aggregated into Kyverno's reports controller")
	}
	granted := map[string]bool{}
	for _, g := range kyvernoGrantsOf(rbac) {
		for _, res := range g.resources {
			if g.allows("apisix.apache.org", res, "get") && g.allows("apisix.apache.org", res, "list") && g.allows("apisix.apache.org", res, "watch") {
				granted[res] = true
			}
		}
	}
	for _, res := range apisixKinds {
		if !granted[res] {
			t.Errorf("Kyverno's reports controller may not get/list/watch %s: the background policy never goes Ready", res)
		}
	}

	// Waves: CRDs, then the RBAC, then the policy.
	crdWave, crds := 0, 0
	for _, d := range apisixInstall(t) {
		if d["kind"] == "CustomResourceDefinition" {
			w, _ := syncWave(d, "argocd.argoproj.io/sync-wave")
			if crds == 0 || w > crdWave {
				crdWave = w
			}
			crds++
		}
	}
	if crds == 0 {
		t.Fatal("no CRDs in the APISIX render")
	}
	rbacWave, _ := syncWave(rbac, "argocd.argoproj.io/sync-wave")
	policyWave, _ := syncWave(policy, "argocd.argoproj.io/sync-wave")
	if !(crdWave < policyWave && rbacWave < policyWave) {
		t.Errorf("waves: CRDs %d, reports RBAC %d, policy %d; the policy must come after both", crdWave, rbacWave, policyWave)
	}

	// The plugin allow-list.
	var allowExpr string
	for _, v := range toSlice(spec["variables"]) {
		if vm, _ := v.(map[string]any); vm["name"] == "allowedPlugins" {
			allowExpr, _ = vm["expression"].(string)
		}
	}
	allowed := regexp.MustCompile(`'([a-z0-9-]+)'`).FindAllStringSubmatch(allowExpr, -1)
	if len(allowed) == 0 {
		t.Fatal("no allowedPlugins variable in the policy")
	}
	never := regexp.MustCompile(`^(serverless-.*|ext-plugin-.*|body-transformer|traffic-split|proxy-mirror|forward-auth|.*-logger|ai-.*|workflow|batch-requests|public-api|node-status|inspect|openwhisk|openfunction|aws-lambda|azure-functions|opa|wolf-rbac|cas-auth|ldap-auth|dubbo-proxy|kafka-proxy|http-dubbo|chaitin-waf|attach-consumer-label)$`)
	for _, m := range allowed {
		if never.MatchString(m[1]) {
			t.Errorf("plugin %q is on the tenant allow-list: it runs code in the gateway or sends requests to an address of the route's choosing", m[1])
		}
	}
}

// The README's example is what teams copy: it must be a route the policy admits.
func TestAPISIXReadmeExamplePublishesUnderItsNamespace(t *testing.T) {
	readme := readStackFile(t, apisixDir+"README.md")
	block := regexp.MustCompile("(?s)```yaml\n(apiVersion: apisix.apache.org/v2\nkind: ApisixRoute\n.*?)```").FindStringSubmatch(readme)
	if block == nil {
		t.Fatal("no ApisixRoute example in the README")
	}
	ns := regexp.MustCompile(`(?m)^  namespace: (\S+)`).FindStringSubmatch(block[1])
	paths := regexp.MustCompile(`(?m)^\s+paths: \[([^\]]+)\]`).FindStringSubmatch(block[1])
	if ns == nil || paths == nil {
		t.Fatal("the README example names no namespace or paths")
	}
	for _, p := range strings.Split(paths[1], ",") {
		if p = strings.TrimSpace(p); p != "/"+ns[1] && !strings.HasPrefix(p, "/"+ns[1]+"/") {
			t.Errorf("README example path %q is outside /%s/: adhar-tenant-api-routes refuses it", p, ns[1])
		}
	}
}
