package adharplatform

// Guards for the Temporal platform package (docs/design/0029 §15.1, T0 rows).
// Each one pins a decision whose failure is silent on a live cluster: a probe on
// the kubelet's 1 s default, an authorizer that quietly is not on, a port that
// grants admin without authorisation, a shard count that can never change again.
// Every guard was mutation-tested when it was written (revert the fix, watch it
// fail, restore).

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func temporalDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(stackRoot(t), "packages", "application", "temporal")
}

// temporalDocs: every document the package ships, keyed "Kind/name".
func temporalDocs(t *testing.T) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, f := range []string{"manifests/base/install.yaml"} {
		for _, d := range yamlDocs(t, filepath.Join(temporalDir(t), f)) {
			out[fmt.Sprintf("%v/%v", d["kind"], dig(d, "metadata", "name"))] = d
		}
	}
	files, err := filepath.Glob(filepath.Join(temporalDir(t), "manifests", "platform", "*.yaml"))
	if err != nil || len(files) < 10 {
		t.Fatalf("expected the platform overlay, found %d files (%v)", len(files), err)
	}
	for _, f := range files {
		for _, d := range yamlDocs(t, f) {
			out[fmt.Sprintf("%v/%v", d["kind"], dig(d, "metadata", "name"))] = d
		}
	}
	return out
}

func temporalDoc(t *testing.T, key string) map[string]any {
	t.Helper()
	d, ok := temporalDocs(t)[key]
	if !ok {
		t.Fatalf("the temporal package ships no %s", key)
	}
	return d
}

var temporalTemplateExpr = regexp.MustCompile(`\{\{.*?\}\}`)

// temporalServerConfig is the RENDERED server config (the chart's
// config_template.yaml with its Go template expressions blanked), not values.yaml:
// what the server will actually read.
func temporalServerConfig(t *testing.T) map[string]any {
	t.Helper()
	raw, _ := dig(temporalDoc(t, "ConfigMap/temporal-config"), "data", "config_template.yaml").(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(temporalTemplateExpr.ReplaceAllString(raw, "TEMPLATED")), &cfg); err != nil || cfg == nil {
		t.Fatalf("temporal-config does not parse: %v", err)
	}
	return cfg
}

func temporalDynamicConfig(t *testing.T) map[string]any {
	t.Helper()
	raw, _ := dig(temporalDoc(t, "ConfigMap/temporal-dynamic-config"), "data", "dynamic_config.yaml").(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("temporal-dynamic-config does not parse: %v", err)
	}
	return cfg
}

func generatorVar(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(temporalDir(t), "generate-manifests.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^` + name + `="([^"]+)"`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatalf("generate-manifests.sh sets no %s", name)
	}
	return m[1]
}

func semverOf(t *testing.T, v string) [3]int {
	t.Helper()
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		t.Fatalf("%q is not MAJOR.MINOR.PATCH", v)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			t.Fatalf("%q is not MAJOR.MINOR.PATCH", v)
		}
		out[i] = n
	}
	return out
}

func semverLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// podSpecs: every pod template the package ships, by "Kind/name".
func temporalPodSpecs(t *testing.T) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for key, d := range temporalDocs(t) {
		switch d["kind"] {
		case "Deployment", "StatefulSet", "DaemonSet", "Job":
			if spec, ok := dig(d, "spec", "template", "spec").(map[string]any); ok {
				out[key] = spec
			}
		case "CronJob":
			if spec, ok := dig(d, "spec", "jobTemplate", "spec", "template", "spec").(map[string]any); ok {
				out[key] = spec
			}
		}
	}
	if len(out) < 8 {
		t.Fatalf("expected the server, UI, proxy and Job pod specs, found %d", len(out))
	}
	return out
}

func temporalContainers(spec map[string]any) []map[string]any {
	var out []map[string]any
	for _, group := range []string{"initContainers", "containers"} {
		list, _ := spec[group].([]any)
		for _, c := range list {
			if m, ok := c.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// INV-T14: never below the CVE-2026-87858 floor, one version everywhere, the UI
// at or above the CVE-2026-37236 fix, and every image pinned to exactly that.
func TestTemporalIsPinnedToAPatchedRelease(t *testing.T) {
	app, floor := generatorVar(t, "APP_VERSION"), generatorVar(t, "MIN_VERSION")
	ui, uiFloor := generatorVar(t, "UI_VERSION"), generatorVar(t, "UI_MIN_VERSION")
	if semverLess(semverOf(t, floor), [3]int{1, 32, 0}) {
		t.Errorf("MIN_VERSION %s is below 1.32.0, the CVE-2026-87858 fix", floor)
	}
	if semverLess(semverOf(t, app), semverOf(t, floor)) {
		t.Errorf("APP_VERSION %s is below MIN_VERSION %s", app, floor)
	}
	if semverLess(semverOf(t, uiFloor), [3]int{2, 58, 1}) || semverLess(semverOf(t, ui), semverOf(t, uiFloor)) {
		t.Errorf("UI %s (floor %s) is below 2.58.1, the CVE-2026-37236 fix", ui, uiFloor)
	}
	raw, err := os.ReadFile(filepath.Join(temporalDir(t), "manifests", "base", "install.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`(?m)^# Temporal server (\S+)`).FindStringSubmatch(string(raw)); m == nil || m[1] != app {
		t.Errorf("install.yaml header names server %v, generator %s — regenerate", m, app)
	}
	var contract struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	b, err := os.ReadFile(filepath.Join(temporalDir(t), "adhar-package.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, &contract); err != nil {
		t.Fatal(err)
	}
	if contract.Version != app || contract.AppVersion != app {
		t.Errorf("adhar-package.yaml version %q/%q != generator %s", contract.Version, contract.AppVersion, app)
	}
	if desc, _ := dig(temporalDoc(t, "ConfigMap/adhar-temporal"), "data", "version").(string); desc != app {
		t.Errorf("descriptor version %q != generator %s", desc, app)
	}
	want := map[string]bool{"temporalio/server:" + app: true, "temporalio/ui:" + ui: true, "temporalio/admin-tools:" + app: true}
	for key, spec := range temporalPodSpecs(t) {
		for _, c := range temporalContainers(spec) {
			img, _ := c["image"].(string)
			if strings.HasPrefix(img, "temporalio/") && !want[img] {
				t.Errorf("%s container %v runs %s, not a pinned %s/%s image", key, c["name"], img, app, ui)
			}
		}
	}
	// F-20: the generator refuses a minor skip; it must still say so.
	gen, _ := os.ReadFile(filepath.Join(temporalDir(t), "generate-manifests.sh"))
	if !strings.Contains(string(gen), "nmin - pmin > 1") {
		t.Error("generate-manifests.sh no longer refuses a minor-version skip (F-20)")
	}
}

// The kubelet's default probe timeout is ONE second; a missing timeoutSeconds is
// that. Scoped to this package (T0-8); the stack-wide sweep is T6-14.
func TestTemporalProbesHaveTimeouts(t *testing.T) {
	probes := 0
	for key, spec := range temporalPodSpecs(t) {
		for _, c := range temporalContainers(spec) {
			for _, p := range []string{"readinessProbe", "livenessProbe", "startupProbe"} {
				probe, ok := c[p].(map[string]any)
				if !ok {
					continue
				}
				probes++
				n, _ := probe["timeoutSeconds"].(int)
				if n <= 1 {
					t.Errorf("%s container %v %s has timeoutSeconds %v (missing means the kubelet's 1 s)", key, c["name"], p, probe["timeoutSeconds"])
				}
			}
		}
	}
	// 6 server-side Deployments × 2 + the SSO gate's 2.
	if probes < 14 {
		t.Errorf("found %d probes; every Deployment's container should carry readiness and liveness", probes)
	}
}

// D-13: no admin-tools Deployment (a shell with the internal-frontend's
// authorisation-free admin path), and no `helm test` Pod.
func TestTemporalShipsNoAdminTools(t *testing.T) {
	for key, d := range temporalDocs(t) {
		name, _ := dig(d, "metadata", "name").(string)
		comp, _ := dig(d, "metadata", "labels", "app.kubernetes.io/component").(string)
		if strings.Contains(name, "admintools") || comp == "admintools" {
			t.Errorf("%s: the package ships admin-tools", key)
		}
	}
	for key, spec := range temporalPodSpecs(t) {
		if strings.HasPrefix(key, "Job/") {
			continue // the schema Job runs temporal-sql-tool from the admin-tools image and exits
		}
		for _, c := range temporalContainers(spec) {
			if img, _ := c["image"].(string); strings.Contains(img, "admin-tools") {
				t.Errorf("%s runs the admin-tools image as a long-lived workload", key)
			}
		}
	}
}

func TestTemporalShipsNoHelmTestPod(t *testing.T) {
	for key, d := range temporalDocs(t) {
		if d["kind"] == "Pod" {
			t.Errorf("%s: the package ships a bare Pod (the chart's helm test)", key)
		}
		if hook, _ := dig(d, "metadata", "annotations", "helm.sh/hook").(string); hook != "" {
			t.Errorf("%s still carries helm.sh/hook %q — Argo CD would run it as a hook", key, hook)
		}
	}
}

// §5.1 step 4 (V-24), on the committed output: the rendered config says what
// the design decided. A key the chart silently ignored would show here as absent.
func TestTemporalRenderedConfigIsHonoured(t *testing.T) {
	cfg := temporalServerConfig(t)
	shards := generatorVar(t, "SHARDS")
	if got := fmt.Sprint(dig(cfg, "persistence", "numHistoryShards")); got != shards {
		t.Errorf("rendered numHistoryShards %s != generator SHARDS %s (IMMUTABLE after the first install)", got, shards)
	}
	if got, _ := dig(temporalDoc(t, "ConfigMap/adhar-temporal"), "data", "numHistoryShards").(string); got != shards {
		t.Errorf("descriptor numHistoryShards %q != %s", got, shards)
	}
	for _, section := range []string{"internode", "frontend"} {
		if sn, _ := dig(cfg, "global", "tls", section, "client", "serverName").(string); sn == "" {
			t.Errorf("global.tls.%s.client.serverName is not rendered (host verification would have nothing to verify)", section)
		}
	}
	if got := fmt.Sprint(dig(cfg, "global", "tls", "internode", "server", "requireClientAuth")); got != "true" {
		t.Errorf("internode TLS is not mutual (requireClientAuth %s)", got)
	}
	// V-13: without it the server keeps serving a rotated-out certificate.
	if got := fmt.Sprint(dig(cfg, "global", "tls", "refreshInterval")); got == "<nil>" || got == "0" || got == "" {
		t.Error("global.tls.refreshInterval is not rendered: rotated certificates are never picked up (T0 V-13)")
	}
	for _, store := range []string{"default", "visibility"} {
		sql, _ := dig(cfg, "persistence", "datastores", store, "sql").(map[string]any)
		if dig(sql, "tls", "enabled") != true || dig(sql, "tls", "enableHostVerification") != true ||
			dig(sql, "tls", "caFile") != "/etc/temporal/db-ca/ca.crt" || dig(sql, "tls", "serverName") == nil {
			t.Errorf("store %s: SQL TLS must be on with the CNPG CA, host verification and a serverName (without a CA the server skips verification, F-12): %v", store, dig(sql, "tls"))
		}
		if sql["pluginName"] != "postgres12_pgx" {
			t.Errorf("store %s: plugin %v", store, sql["pluginName"])
		}
	}
	if _, ok := dig(cfg, "services", "internal-frontend").(map[string]any); !ok {
		t.Error("the internal-frontend is not rendered (F-5: the system worker needs it once authorisation is on)")
	}
	for _, kind := range []string{"history", "visibility"} {
		if dig(cfg, "archival", kind, "state") != "enabled" || dig(cfg, "archival", kind, "enableRead") != true {
			t.Errorf("archival.%s is not enabled with reads (T0 V-4 decided it on)", kind)
		}
		if dig(cfg, "namespaceDefaults", "archival", kind, "URI") != "s3://temporal-archive" {
			t.Errorf("namespaceDefaults.archival.%s.URI is not s3://temporal-archive (F-10: fixed at namespace creation)", kind)
		}
	}
	if dig(cfg, "log", "level") != "info" {
		t.Errorf("log level %v (the chart default is debug,info)", dig(cfg, "log", "level"))
	}
}

// D-10: the stock authorizer and claim mapper, the audience, and a permissions
// regex that admits exactly temporal-system, a DNS-1123 name, and that name with
// `.adhar` — with read/write/admin.
func TestTemporalAuthorizationIsOn(t *testing.T) {
	authz, _ := dig(temporalServerConfig(t), "global", "authorization").(map[string]any)
	if authz["authorizer"] != "default" || authz["claimMapper"] != "default" {
		t.Fatalf("authorizer %v / claimMapper %v: without both the frontend admits every call", authz["authorizer"], authz["claimMapper"])
	}
	if authz["audience"] != "temporal" {
		t.Errorf("audience %v: the default mapper checks aud only when one is set (F-2)", authz["audience"])
	}
	if authz["permissionsClaimName"] != "permissions" {
		t.Errorf("permissionsClaimName %v", authz["permissionsClaimName"])
	}
	expr, _ := authz["permissionsRegex"].(string)
	re, err := regexp.Compile(expr)
	if err != nil {
		t.Fatalf("permissionsRegex %q: %v", expr, err)
	}
	for s, want := range map[string]bool{
		"temporal-system:read": true, "temporal-system:admin": true, "shop-dev:write": true,
		"shop-dev.adhar:read": true, "a:read": true,
		"team.acme.shop": false, "orgadmin.acme": false, "shop.dev:read": false, "shop-dev.adhar.x:read": false,
		"Shop:read": false, "shop-:read": false, "shop-dev:superuser": false, "*:admin": false,
		"shop-dev:read ": false, " shop-dev:read": false, "x:read:write": false,
	} {
		if got := re.MatchString(s); got != want {
			t.Errorf("permissionsRegex %s %q: matched %v, want %v", expr, s, got, want)
		}
	}
}

// F-2: the default mapper never checks `iss`, so the JWKS is the only trust
// anchor — the in-cluster realm and nothing else. Fetched over HTTPS on
// Keycloak's in-cluster listener since T6-8 (R-12), so the trust anchor cannot
// be substituted on the wire; temporal_identity_hardening_test.go guards the
// CA that makes that connection verifiable.
func TestTemporalTrustsOnlyThePlatformRealm(t *testing.T) {
	uris, _ := dig(temporalServerConfig(t), "global", "authorization", "jwtKeyProvider", "keySourceURIs").([]any)
	want := "https://keycloak.adhar-system.svc.cluster.local:8443/realms/adhar/protocol/openid-connect/certs"
	if len(uris) != 1 || uris[0] != want {
		t.Errorf("keySourceURIs %v, want exactly [%s]", uris, want)
	}
}

func dynamicValue(t *testing.T, key string) any {
	t.Helper()
	entries, _ := temporalDynamicConfig(t)[key].([]any)
	if len(entries) != 1 {
		t.Fatalf("dynamic config %s: want ONE unconstrained entry, got %v", key, entries)
	}
	e, _ := entries[0].(map[string]any)
	if _, constrained := e["constraints"]; constrained {
		t.Fatalf("dynamic config %s is constrained: %v", key, e)
	}
	return e["value"]
}

// F-1 (CVE-2026-87858): the callback allow-list stays EMPTY.
func TestTemporalCallbackAllowListIsEmpty(t *testing.T) {
	if v, ok := dynamicValue(t, "callback.allowedAddresses").([]any); !ok || len(v) != 0 {
		t.Errorf("callback.allowedAddresses = %v, want []", dynamicValue(t, "callback.allowedAddresses"))
	}
}

func TestCrossNamespaceCommandsStayOff(t *testing.T) {
	if v := dynamicValue(t, "system.enableCrossNamespaceCommands"); v != false {
		t.Errorf("system.enableCrossNamespaceCommands = %v, want false (D-13)", v)
	}
}

// F-6/D-25, V-30: history events carry the authenticated principal.
func TestPrincipalPropagationIsOn(t *testing.T) {
	if v := dynamicValue(t, "frontend.enablePrincipalPropagation"); v != true {
		t.Errorf("frontend.enablePrincipalPropagation = %v, want true", v)
	}
	if v := dynamicValue(t, "frontend.exposeAuthorizerErrors"); v != false {
		t.Errorf("frontend.exposeAuthorizerErrors = %v, want false", v)
	}
}

type cnpRule struct {
	policy  string
	from    []any
	ents    []any
	ports   []string
	allEnds bool
}

func temporalCNPs(t *testing.T) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for key, d := range temporalDocs(t) {
		if d["kind"] == "CiliumNetworkPolicy" {
			out[strings.TrimPrefix(key, "CiliumNetworkPolicy/")] = d
		}
	}
	return out
}

func cnpIngress(t *testing.T, name string, d map[string]any) []cnpRule {
	t.Helper()
	var out []cnpRule
	rules, _ := dig(d, "spec", "ingress").([]any)
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		rule := cnpRule{policy: name}
		rule.from, _ = rm["fromEndpoints"].([]any)
		rule.ents, _ = rm["fromEntities"].([]any)
		tps, _ := rm["toPorts"].([]any)
		if len(tps) == 0 {
			rule.allEnds = true
		}
		for _, tp := range tps {
			ports, _ := dig(tp.(map[string]any), "ports").([]any)
			for _, p := range ports {
				rule.ports = append(rule.ports, fmt.Sprint(dig(p.(map[string]any), "port")))
			}
		}
		out = append(out, rule)
	}
	return out
}

// selectsOnlyServerPods: every fromEndpoints selector names Temporal's own
// server pods (instance temporal, a server component) — not the web UI.
func selectsOnlyServerPods(from []any) bool {
	if len(from) == 0 {
		return false
	}
	server := []string{"frontend", "internal-frontend", "history", "matching", "worker"}
	for _, sel := range from {
		exprs, _ := dig(sel.(map[string]any), "matchExpressions").([]any)
		okInstance, okComponent := false, false
		for _, e := range exprs {
			em := e.(map[string]any)
			vals := fmt.Sprint(em["values"])
			switch em["key"] {
			case "app.kubernetes.io/instance":
				okInstance = em["operator"] == "In" && vals == "[temporal]"
			case "app.kubernetes.io/component":
				got := []string{}
				for _, v := range em["values"].([]any) {
					got = append(got, fmt.Sprint(v))
				}
				sort.Strings(got)
				want := append([]string(nil), server...)
				sort.Strings(want)
				okComponent = em["operator"] == "In" && strings.Join(got, ",") == strings.Join(want, ",")
			}
		}
		if !okInstance || !okComponent {
			return false
		}
	}
	return true
}

// INV-T7: history 7234, matching 7235, internal-frontend gRPC 7236, worker 7239
// and membership 693x answer only Temporal's server pods (and the kubelet on
// probe ports); metrics only Prometheus; and every server component is selected
// by an ingress policy, so what no rule admits is refused.
func TestTemporalInternalPortsAreFenced(t *testing.T) {
	cnps := temporalCNPs(t)
	selected := map[string]bool{}
	for _, d := range cnps {
		if dig(d, "spec", "ingress") == nil {
			continue
		}
		comp, _ := dig(d, "spec", "endpointSelector", "matchLabels", "app.kubernetes.io/component").(string)
		if comp != "" {
			selected[comp] = true
		}
		exprs, _ := dig(d, "spec", "endpointSelector", "matchExpressions").([]any)
		for _, e := range exprs {
			if em := e.(map[string]any); em["key"] == "app.kubernetes.io/component" {
				for _, v := range em["values"].([]any) {
					selected[fmt.Sprint(v)] = true
				}
			}
		}
	}
	for _, c := range []string{"frontend", "internal-frontend", "history", "matching", "worker", "web"} {
		if !selected[c] {
			t.Errorf("no ingress CiliumNetworkPolicy selects the %s pods, so every port of theirs is open", c)
		}
	}
	internal := map[string]bool{"7234": true, "7235": true, "7236": true, "7239": true,
		"6933": true, "6934": true, "6935": true, "6936": true, "6939": true}
	for name, d := range cnps {
		for _, r := range cnpIngress(t, name, d) {
			if r.allEnds {
				t.Errorf("%s: an ingress rule with no toPorts opens every port", name)
			}
			for _, e := range r.ents {
				if s := fmt.Sprint(e); s == "all" || s == "world" || s == "cluster" || s == "remote-node" && name != "temporal-ui-oauth2-proxy" {
					t.Errorf("%s: admits entity %s", name, s)
				}
			}
			for _, p := range r.ports {
				if p == "9090" && !(len(r.from) == 1 && dig(r.from[0].(map[string]any), "matchLabels", "app.kubernetes.io/name") == "prometheus") {
					t.Errorf("%s: metrics 9090 admitted to something other than Prometheus", name)
				}
				if internal[p] && len(r.ents) == 0 && !selectsOnlyServerPods(r.from) {
					t.Errorf("%s: internal port %s admitted to %v — Temporal's server pods only (INV-T7)", name, p, r.from)
				}
			}
		}
	}
}

// F-1/F-5: the internal-frontend's HTTP port grants admin WITHOUT the
// authorizer, and pprof is the process's internals; NO rule admits either, to
// anyone — Temporal's own pods and the kubelet included.
func TestInternalFrontendHTTPIsUnreachable(t *testing.T) {
	for name, d := range temporalCNPs(t) {
		for _, r := range cnpIngress(t, name, d) {
			for _, p := range r.ports {
				if p == "7246" || p == "7936" {
					t.Errorf("%s admits port %s (from %v %v); nothing may reach it", name, p, r.from, r.ents)
				}
			}
		}
	}
	// …and the internal-frontend IS selected by an ingress policy, or the port
	// would be open by default.
	d := temporalCNPs(t)["temporal-internal"]
	if !strings.Contains(fmt.Sprint(dig(d, "spec", "endpointSelector")), "internal-frontend") {
		t.Error("the temporal-internal policy does not select the internal-frontend")
	}
}

// The schema Job is a Helm pre-install hook upstream, which Argo CD runs as
// PreSync — before the wave -5 Database exists. It must be a Sync hook that runs
// after the Database and before the server pods, and must not delete itself.
func TestTemporalSchemaRunsAfterItsDatabase(t *testing.T) {
	job := temporalDoc(t, "Job/temporal-schema")
	ann := metaAnnotations(job)
	if ann["argocd.argoproj.io/hook"] != "Sync" {
		t.Errorf("schema Job hook %v, want Sync", ann["argocd.argoproj.io/hook"])
	}
	wave := func(d map[string]any) int {
		n, err := strconv.Atoi(fmt.Sprint(metaAnnotations(d)["argocd.argoproj.io/sync-wave"]))
		if err != nil {
			t.Fatalf("%v/%v has no sync wave", d["kind"], dig(d, "metadata", "name"))
		}
		return n
	}
	db := wave(temporalDoc(t, "Database/temporal-db"))
	schema := wave(job)
	if !(db < schema) {
		t.Errorf("schema Job wave %d does not come after the Database's %d", schema, db)
	}
	for _, svc := range []string{"frontend", "internal-frontend", "history", "matching", "worker", "web"} {
		if w := wave(temporalDoc(t, "Deployment/temporal-"+svc)); !(schema < w) {
			t.Errorf("temporal-%s wave %d is not after the schema Job's %d (newer binaries on an older schema are unsupported)", svc, w, schema)
		}
	}
	if _, ok := dig(job, "spec", "ttlSecondsAfterFinished").(int); ok {
		t.Error("the schema Job deletes itself (ttlSecondsAfterFinished): it then reads OutOfSync")
	}
}

// INV-T11: disabling the package never destroys histories, the credentials that
// open them, the archive, or the descriptor that keeps tenant wiring sticky.
func TestTemporalSurvivesDisable(t *testing.T) {
	for _, key := range []string{
		"Database/temporal-db", "ExternalSecret/temporal-db-credentials",
		"Bucket/temporal-archive", "ExternalSecret/temporal-archive-s3",
		"ConfigMap/adhar-temporal",
	} {
		opts, _ := metaAnnotations(temporalDoc(t, key))["argocd.argoproj.io/sync-options"].(string)
		if !strings.Contains(opts, "Delete=false") || !strings.Contains(opts, "Prune=false") {
			t.Errorf("%s sync-options %q: needs Delete=false,Prune=false (INV-T11)", key, opts)
		}
	}
	if p := dig(temporalDoc(t, "Bucket/temporal-archive"), "spec", "parameters", "deletionPolicy"); p != "Orphan" {
		t.Errorf("Bucket temporal-archive deletionPolicy %v, want Orphan", p)
	}
}

// T-14: the provisioner holds temporal-system:admin; its secret is a Secret of
// its own, minted by the package, never a key of keycloak-clients (which a dozen
// ExternalSecrets read) and never a labelled client ConfigMap (which exports
// there).
func TestProvisionerSecretIsNotInKeycloakClients(t *testing.T) {
	es := temporalDoc(t, "ExternalSecret/temporal-provisioner")
	if dig(es, "spec", "secretStoreRef") != nil || !strings.Contains(fmt.Sprint(dig(es, "spec", "dataFrom")), "Password") {
		t.Error("temporal-provisioner must be minted by a Password generator, not copied from a store")
	}
	for key, d := range temporalDocs(t) {
		if cj, _ := dig(d, "data", "client.json").(string); strings.Contains(cj, "temporal-provisioner") {
			t.Errorf("%s registers temporal-provisioner through the generic client path, which exports it to keycloak-clients", key)
		}
	}
	block := temporalKeycloakBlock(t)
	for _, line := range strings.Split(block, "\n") {
		if code := strings.TrimSpace(line); !strings.HasPrefix(code, "#") && strings.Contains(code, "keycloak-clients") {
			t.Errorf("the keycloak `temporal` block touches keycloak-clients: %s", code)
		}
	}
	if !strings.Contains(block, "get secret temporal-provisioner") {
		t.Error("the keycloak `temporal` block no longer registers the provisioner from Secret/temporal-provisioner")
	}
}

func temporalKeycloakBlock(t *testing.T) string {
	t.Helper()
	s := keycloakConfigureScript(t)
	start, end := strings.Index(s, "# >>> temporal"), strings.Index(s, "# <<< temporal")
	if start < 0 || end < start {
		t.Fatal("configure.sh has no `# >>> temporal` … `# <<< temporal` block")
	}
	if n := len(regexp.MustCompile(`(?m)^\s*reconcile_temporal_identity\s*$`).FindAllString(s, -1)); n != 2 {
		t.Error("configure.sh must call reconcile_temporal_identity in BOTH the clients-only and the full mode")
	}
	return s[start:end]
}

// The keycloak block, run under bash against a stubbed Keycloak: which groups and
// identities end up with which Temporal roles. No human group may get write,
// admin or anything system-wide but read, and platform-developer gets nothing
// (Q-3); only the provisioner's service account gets temporal-system:admin.
func TestNoHumanRoleIsTemporalWrite(t *testing.T) {
	log, out := runTemporalKeycloakBlock(t)
	grants := regexp.MustCompile(`kc -X POST --data (\[.*?\]) http://kc/admin/realms/adhar/groups/g-([a-z-]+)/role-mappings/clients/id-temporal`).FindAllStringSubmatch(log, -1)
	got := map[string]string{}
	for _, g := range grants {
		got[g[2]] = g[1]
	}
	for _, g := range []string{"platform-admin", "platform-engineer", "platform-viewer"} {
		if !strings.Contains(got[g], `"temporal-system:read"`) {
			t.Errorf("group %s was not granted temporal-system:read (got %q)", g, got[g])
		}
	}
	for g, roles := range got {
		if g != "platform-admin" && g != "platform-engineer" && g != "platform-viewer" {
			t.Errorf("group %s was granted %s", g, roles)
		}
		if strings.Contains(roles, ":write") || strings.Contains(roles, ":admin") {
			t.Errorf("group %s was granted %s — no human holds Temporal write or admin (INV-T2)", g, roles)
		}
	}
	if !regexp.MustCompile(`kc -X DELETE --data \[[^]]*temporal-system:read[^]]*\] http://kc/admin/realms/adhar/groups/g-platform-developer/role-mappings/clients/id-temporal`).MatchString(log) {
		t.Error("a temporal-system:* grant found on platform-developer was not taken away (Q-3)")
	}
	sa := regexp.MustCompile(`kc -X POST --data (\[.*?\]) http://kc/admin/realms/adhar/users/sa-1/role-mappings/clients/id-temporal`).FindStringSubmatch(log)
	if sa == nil || !strings.Contains(sa[1], `"temporal-system:admin"`) || strings.Contains(sa[1], "read") {
		t.Errorf("the provisioner's service account should hold temporal-system:admin only, got %v", sa)
	}
	if strings.Contains(log+out, "s3cr3t-provisioner-value") {
		t.Error("the provisioner's secret reached a command line or the log")
	}
}

// INV-T2, the other half: the tenant-facing scope carries roles of client
// `temporal` only, and the console gets it as an OPTIONAL scope (its ordinary
// sign-in tokens never carry `permissions`).
func TestNoTenantRoleIsTemporalSystem(t *testing.T) {
	log, _ := runTemporalKeycloakBlock(t)
	if !strings.Contains(log, `"usermodel.clientRoleMapping.clientId":"temporal"`) {
		t.Error("the permissions mapper no longer reads client `temporal`'s roles")
	}
	if !strings.Contains(log, "clients/id-adhar-console/optional-client-scopes/scope-1") {
		t.Error("`temporal` must be an OPTIONAL scope of adhar-console")
	}
	if strings.Contains(log, "clients/id-adhar-console/default-client-scopes/scope-1") {
		t.Error("`temporal` is a DEFAULT scope of adhar-console: every console session token would carry permissions")
	}
	if !strings.Contains(log, "clients/id-temporal-ui/default-client-scopes/scope-1") {
		t.Error("temporal-ui must get the `temporal` scope by default")
	}
	// V-3: the UI server rejects a bearer whose aud lacks its own client id.
	if !strings.Contains(log, `"included.client.audience":"temporal-ui"`) {
		t.Error("temporal-ui's tokens must carry its own audience (T0 V-3: 401 invalid token otherwise)")
	}
}

const temporalKeycloakHarness = `
set -u
REALM_URL=http://kc/admin/realms/adhar
KEYCLOAK_URL=http://kc
: > "$DIR/log"
kubectl() {
  case "$*" in
    *"get configmap adhar-temporal"*) [ -n "${NO_DESCRIPTOR:-}" ] && return 1; return 0 ;;
    *"get secret temporal-provisioner"*) printf '%s' "$(printf 's3cr3t-provisioner-value' | base64)" ;;
    *) echo "kubectl $*" >> "$DIR/log" ;;
  esac
}
client_uuid() { echo "id-$1"; }
kc() {
  local args="$*"
  echo "kc ${args}" >> "$DIR/log"
  case "${args}" in
    *"-X "*) return 0 ;;
  esac
  case "${args}" in
    *"/clients/id-temporal/roles") echo '[{"id":"r1","name":"temporal-system:read"},{"id":"r2","name":"temporal-system:admin"}]' ;;
    *"/client-scopes") echo '[{"id":"scope-1","name":"temporal"}]' ;;
    *"/protocol-mappers/models") echo '[]' ;;
    *"groups?search="*) g="${args##*search=}"; g="${g%%&*}"; echo "[{\"id\":\"g-${g}\",\"name\":\"${g}\"}]" ;;
    *"/groups/g-platform-developer/role-mappings/clients/id-temporal") echo '[{"id":"r1","name":"temporal-system:read"}]' ;;
    *"/role-mappings/clients/id-temporal") echo '[]' ;;
    *"/service-account-user") echo '{"id":"sa-1"}' ;;
    *"/clients/id-adhar-console") echo '{"clientId":"adhar-console","attributes":{}}' ;;
    *) echo '{}' ;;
  esac
}
`

func runTemporalKeycloakBlock(t *testing.T) (log, out string) {
	t.Helper()
	for _, bin := range []string{"bash", "jq", "base64"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	dir := t.TempDir()
	script := temporalKeycloakHarness + "\n" + temporalKeycloakBlock(t) + "\nreconcile_temporal_identity\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the temporal block failed: %v\n%s", err, b)
	}
	l, _ := os.ReadFile(filepath.Join(dir, "log"))
	return string(l), string(b)
}

// The block is a no-op while the package is not installed.
func TestTemporalKeycloakBlockWaitsForThePackage(t *testing.T) {
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	dir := t.TempDir()
	cmd := exec.Command("bash", "-c", temporalKeycloakHarness+"\n"+temporalKeycloakBlock(t)+"\nreconcile_temporal_identity\n")
	cmd.Env = append(os.Environ(), "DIR="+dir, "NO_DESCRIPTOR=1")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if l, _ := os.ReadFile(filepath.Join(dir, "log")); strings.Contains(string(l), "kc ") {
		t.Errorf("the block changed Keycloak with no temporal package installed:\n%s", l)
	}
}

// F-13: Temporal's `namespace` is the TEMPORAL namespace; scraped, it becomes
// `exported_namespace` and dashboards silently show Kubernetes namespaces.
func TestTemporalMetricsAreRelabelled(t *testing.T) {
	monitors := 0
	for key, d := range temporalDocs(t) {
		if d["kind"] != "ServiceMonitor" && d["kind"] != "PodMonitor" {
			continue
		}
		monitors++
		eps, _ := dig(d, "spec", "endpoints").([]any)
		if d["kind"] == "PodMonitor" {
			eps, _ = dig(d, "spec", "podMetricsEndpoints").([]any)
		}
		for _, ep := range eps {
			rl := fmt.Sprint(dig(ep.(map[string]any), "metricRelabelings"))
			if !strings.Contains(rl, "sourceLabels:[exported_namespace]") || !strings.Contains(rl, "targetLabel:temporal_namespace") ||
				!strings.Contains(rl, "action:labeldrop") {
				t.Errorf("%s: an endpoint does not move exported_namespace to temporal_namespace and drop it: %s", key, rl)
			}
		}
	}
	if monitors == 0 {
		t.Error("the package ships no monitor for the server")
	}
}

// Resources on every container, and no Service-link env vars (ADR-0011: one
// namespace, hundreds of Services; CONFLICTS.md).
func TestTemporalContainersAreSizedAndHaveNoServiceLinks(t *testing.T) {
	for key, spec := range temporalPodSpecs(t) {
		if spec["enableServiceLinks"] != false {
			t.Errorf("%s: enableServiceLinks is not false", key)
		}
		for _, c := range temporalContainers(spec) {
			if dig(c, "resources", "requests", "cpu") == nil || dig(c, "resources", "requests", "memory") == nil ||
				dig(c, "resources", "limits", "memory") == nil {
				t.Errorf("%s container %v: needs cpu and memory requests and a memory limit", key, c["name"])
			}
		}
	}
}

// D-24/R-10, V-4/V-14: the archive credential is the SCOPED RustFS user, in the
// four services that touch the bucket (history and worker write, frontend reads,
// both frontends validate the URIs on a namespace update), and RustFS root never
// enters a Temporal pod.
func TestTemporalArchiveCredentialIsScoped(t *testing.T) {
	want := map[string]bool{"frontend": true, "internal-frontend": true, "history": true, "worker": true, "matching": false, "web": false}
	for svc, needs := range want {
		spec, _ := dig(temporalDoc(t, "Deployment/temporal-"+svc), "spec", "template", "spec").(map[string]any)
		has := false
		for _, c := range temporalContainers(spec) {
			envs, _ := c["env"].([]any)
			for _, e := range envs {
				em := e.(map[string]any)
				ref := fmt.Sprint(dig(em, "valueFrom", "secretKeyRef", "name"))
				if ref == "root-creds" {
					t.Errorf("temporal-%s reads RustFS's ROOT credential", svc)
				}
				if em["name"] == "AWS_ACCESS_KEY_ID" && ref == "temporal-archive-s3" {
					has = true
				}
			}
		}
		if has != needs {
			t.Errorf("temporal-%s carries the archive credential: %v, want %v", svc, has, needs)
		}
	}
}

// §5.6/D-12: the UI is read-only, click-free behind the Keycloak session, and
// behind a gate that admits platform staff only and injects nothing.
func TestTemporalUIIsStaffOnlyAndReadOnly(t *testing.T) {
	spec, _ := dig(temporalDoc(t, "Deployment/temporal-web"), "spec", "template", "spec").(map[string]any)
	env := map[string]string{}
	for _, c := range temporalContainers(spec) {
		envs, _ := c["env"].([]any)
		for _, e := range envs {
			em := e.(map[string]any)
			env[fmt.Sprint(em["name"])] = fmt.Sprint(em["value"])
		}
	}
	for k, v := range map[string]string{"TEMPORAL_AUTH_ENABLED": "true", "TEMPORAL_DISABLE_WRITE_ACTIONS": "true", "TEMPORAL_AUTH_REDIRECT_TO_PROVIDER": "true"} {
		if env[k] != v {
			t.Errorf("temporal-web %s = %q, want %q", k, env[k], v)
		}
	}
	if !strings.Contains(env["TEMPORAL_AUTH_SCOPES"], "temporal") {
		t.Errorf("temporal-web scopes %q do not request `temporal` (no permissions claim)", env["TEMPORAL_AUTH_SCOPES"])
	}
	proxy, _ := dig(temporalDoc(t, "Deployment/temporal-ui-oauth2-proxy"), "spec", "template", "spec").(map[string]any)
	args := fmt.Sprint(dig(temporalContainers(proxy)[0], "args"))
	groups := regexp.MustCompile(`--allowed-group=(\S+)`).FindAllStringSubmatch(args, -1)
	var gs []string
	for _, g := range groups {
		gs = append(gs, strings.TrimSuffix(g[1], "]"))
	}
	sort.Strings(gs)
	if strings.Join(gs, ",") != "platform-admin,platform-engineer,platform-viewer" {
		t.Errorf("the UI gate admits %v; platform staff only (Q-3: not platform-developer)", gs)
	}
	for _, flag := range []string{"--pass-user-headers=false", "--pass-access-token=false", "--pass-authorization-header=false", "--set-authorization-header=false"} {
		if !strings.Contains(args, flag) {
			t.Errorf("the UI gate must inject nothing upstream: %s missing", flag)
		}
	}
	// The route goes to the gate, never to the UI or the frontend directly.
	route := temporalDoc(t, "HTTPRoute/temporal")
	if b := fmt.Sprint(dig(route, "spec", "rules")); !strings.Contains(b, "temporal-ui-oauth2-proxy") || strings.Contains(b, "temporal-web") || strings.Contains(b, "temporal-frontend") {
		t.Errorf("HTTPRoute temporal routes to %s", b)
	}
}

// The lead's follow-up to the Kyverno 1.20 migration: an ignoreDifferences rule
// for a kind nothing ships is dead config that reads like protection. Every rule
// in both ApplicationSets must name a group/kind some stack package ships (the
// two kyverno.io ClusterPolicy/Policy rules matched nothing once 1.20 removed the
// legacy engine).
func TestAppSetIgnoreDifferencesNameShippedKinds(t *testing.T) {
	shipped := map[string]bool{}
	root := filepath.Join(stackRoot(t), "packages")
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yaml.tmpl")) {
			return err
		}
		for _, d := range yamlDocs(t, path) {
			api, _ := d["apiVersion"].(string)
			kind, _ := d["kind"].(string)
			if kind == "" {
				continue
			}
			group := ""
			if i := strings.LastIndex(api, "/"); i > 0 {
				group = api[:i]
			}
			shipped[group+"/"+kind] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		raw, err := os.ReadFile(filepath.Join(stackRoot(t), f))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Spec struct {
				Template struct {
					Spec struct {
						IgnoreDifferences []struct {
							Group string `yaml:"group"`
							Kind  string `yaml:"kind"`
						} `yaml:"ignoreDifferences"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		rules := doc.Spec.Template.Spec.IgnoreDifferences
		if len(rules) < 4 {
			t.Fatalf("%s: expected the ApplicationSet's ignoreDifferences, found %d", f, len(rules))
		}
		for _, r := range rules {
			if !shipped[r.Group+"/"+r.Kind] {
				t.Errorf("%s: ignoreDifferences names %s/%s, which no stack package ships — the rule matches nothing", f, r.Group, r.Kind)
			}
		}
	}
}

// numHistoryShards is immutable, and the shard-ownership alert compares against
// it: the two must move together (or the alert fires forever, or never).
func TestTemporalRulesMatchTheShardCount(t *testing.T) {
	shards := generatorVar(t, "SHARDS")
	rules := fmt.Sprint(dig(temporalDoc(t, "PrometheusRule/temporal"), "spec"))
	if !strings.Contains(rules, "numshards_gauge") || !strings.Contains(rules, "< "+shards) {
		t.Errorf("TemporalHistoryShardsUnowned does not compare numshards_gauge with %s", shards)
	}
}

// P5 and P6 fail CLOSED (on the DEC-4 list). That is only acceptable while each
// webhook matches nothing but its own kinds: a Kyverno outage may then block
// starting, approving or acting on a durable run and declaring a
// TemporalNamespace — never a Pod, a Deployment or anything else.
func TestTemporalFailClosedPoliciesMatchOnlyTheirKinds(t *testing.T) {
	want := map[string]struct {
		group     string
		resources string
		ops       string
	}{
		"adhar-durable-request-actor":   {"workflows.adhar.io", "durableapprovals,durablerunactions,durableruns", "CREATE"},
		"adhar-temporal-tenancy-origin": {"platform.adhar.io", "temporalnamespaces", "CREATE,UPDATE"},
	}
	for name, w := range want {
		d := temporalDoc(t, "ValidatingPolicy/"+name)
		if dig(d, "spec", "failurePolicy") != "Fail" {
			t.Errorf("%s failurePolicy %v, want Fail (design 0029 T-21)", name, dig(d, "spec", "failurePolicy"))
		}
		if dig(d, "spec", "matchConstraints", "namespaceSelector") != nil || dig(d, "spec", "matchConstraints", "objectSelector") != nil {
			t.Errorf("%s: selectors would not narrow a fail-closed webhook's resources; drop them", name)
		}
		rules, _ := dig(d, "spec", "matchConstraints", "resourceRules").([]any)
		if len(rules) != 1 {
			t.Fatalf("%s: want exactly one resourceRule, got %v", name, rules)
		}
		r := rules[0].(map[string]any)
		strs := func(k string) string {
			var out []string
			for _, v := range r[k].([]any) {
				out = append(out, fmt.Sprint(v))
			}
			sort.Strings(out)
			return strings.Join(out, ",")
		}
		if g := strs("apiGroups"); g != w.group {
			t.Errorf("%s matches apiGroups %s, want only %s", name, g, w.group)
		}
		if res := strs("resources"); res != w.resources {
			t.Errorf("%s matches resources %s, want only %s", name, res, w.resources)
		}
		if ops := strs("operations"); ops != w.ops {
			t.Errorf("%s matches operations %s, want only %s", name, ops, w.ops)
		}
	}
}
