package adharplatform

// Model monitoring (2026-12-05): Langfuse for the platform's own AI traffic,
// Alloy sending agentgateway's GenAI spans to it, and the
// model-serving dashboard and fleet alerts.
//
// Each guard below holds one setting whose failure would be SILENT: a bundled
// database nobody backs up, a sign-up form open to anyone who registers in
// Keycloak, a public default password, a span pipeline that quietly drops Tempo's
// copy, a panel reading a metric no engine exports. None of those fails a sync.

import (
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

const (
	langfuseDir       = "observability/langfuse/"
	langfuseAppImage  = "4.88.0"
	clickhouseImage   = "docker.io/clickhouse/clickhouse-server:26.8.36.3"
	modelDashboard    = "observability/kube-prometheus/manifests/dashboard-ai-models.yaml"
	modelFleetAlerts  = "observability/kube-prometheus/manifests/model-serving-alerts.yaml"
	agentgatewayTrace = "ai/agentgateway/manifests/tracing.yaml"
)

// podContainers returns the containers (init included) of a workload document.
func modelPodContainers(doc map[string]any) []map[string]any {
	var out []map[string]any
	for _, key := range []string{"initContainers", "containers"} {
		list, _ := obsDig(doc, "spec", "template", "spec", key).([]any)
		for _, c := range list {
			if m, ok := c.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// envOf maps env name -> literal value ("" for valueFrom) of one container.
func modelEnvOf(c map[string]any) map[string]string {
	out := map[string]string{}
	list, _ := c["env"].([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		out[fmt.Sprint(m["name"])] = ""
		if v, ok := m["value"]; ok {
			out[fmt.Sprint(m["name"])] = fmt.Sprint(v)
		}
	}
	return out
}

// Langfuse keeps everything on the platform's stores: a CNPG Database, its own
// Valkey Cache (with a password), a RustFS Bucket — never the chart's bundled
// Postgres, Valkey or SeaweedFS (which nothing backs up, monitors or patches).
func TestLangfuseUsesOnlyPlatformStores(t *testing.T) {
	var values map[string]any
	if err := yaml.Unmarshal([]byte(readStackFile(t, langfuseDir+"values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	for _, store := range []string{"postgresql", "redis", "clickhouse", "s3"} {
		if d := obsDig(values, store, "deploy"); d != false {
			t.Errorf("langfuse values.yaml %s.deploy = %v: the chart would bundle its own store", store, d)
		}
	}
	for _, d := range obsDocs(t, langfuseDir+"manifests/install.yaml") {
		name := fmt.Sprint(obsDig(d, "metadata", "name"))
		switch d["kind"] {
		case "StatefulSet", "Secret", "PersistentVolumeClaim", "ClickHouseCluster", "KeeperCluster":
			t.Errorf("langfuse install.yaml renders %v/%s: a bundled store or a chart-generated credential", d["kind"], name)
		}
		for _, c := range modelPodContainers(d) {
			if regexp.MustCompile(`postgres|valkey|redis|seaweedfs|minio`).MatchString(fmt.Sprint(c["image"])) {
				t.Errorf("langfuse %s runs %v, a bundled store", name, c["image"])
			}
		}
	}
	db := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/database.yaml"), "Database", "langfuse-db")
	if obsDig(db, "spec", "parameters", "credentialsSecret") != "langfuse-db-credentials" {
		t.Error("the langfuse Database is not bootstrapped from langfuse-db-credentials, the Secret the pods read")
	}
	cache := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/cache.yaml"), "Cache", "langfuse-cache")
	if obsDig(cache, "spec", "parameters", "password") != true {
		t.Error("langfuse-cache has no password: the ingestion queues would be readable and writable by every pod")
	}
	obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/storage.yaml"), "Bucket", "langfuse")

	// valkey-operator runs every Valkey in cluster mode, where BullMQ's multi-key
	// scripts need hash-tagged prefixes: Langfuse must know it is a cluster.
	web := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/install.yaml"), "Deployment", "langfuse-web")
	env := modelEnvOf(modelPodContainers(web)[0])
	for k, want := range map[string]string{
		"REDIS_CLUSTER_ENABLED":      "true",
		"REDIS_CLUSTER_NODES":        "langfuse-cache.adhar-system.svc.cluster.local:6379",
		"CLICKHOUSE_CLUSTER_ENABLED": "false",
		"CLICKHOUSE_URL":             "http://langfuse-clickhouse.adhar-system.svc.cluster.local:8123",
		"DATABASE_HOST":              "langfuse-db-rw.adhar-system.svc.cluster.local",
	} {
		if env[k] != want {
			t.Errorf("langfuse-web %s = %q, want %q", k, env[k], want)
		}
	}
}

// Keycloak is Langfuse's only sign-in, and only platform staff reach it.
// AUTH_DISABLE_SIGNUP stays FALSE: it also refuses the account a first Keycloak
// sign-in creates, which would lock out everyone. Open sign-up is closed by
// turning password login off and putting the edge proxy's group gate in front
// of every path except the key-authenticated public API.
func TestLangfuseSignInIsKeycloakOnlyAndGated(t *testing.T) {
	web := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/install.yaml"), "Deployment", "langfuse-web")
	c := modelPodContainers(web)[0]
	env := modelEnvOf(c)
	if env["AUTH_DISABLE_USERNAME_PASSWORD"] != "true" {
		t.Error("langfuse-web offers email/password sign-in and its sign-up form")
	}
	if env["AUTH_DISABLE_SIGNUP"] != "false" {
		t.Error("langfuse-web runs AUTH_DISABLE_SIGNUP=true, which also refuses every first Keycloak sign-in")
	}
	if !strings.Contains(fmt.Sprint(c["envFrom"]), "langfuse-oidc") {
		t.Error("langfuse-web does not read the langfuse-oidc Secret: no Keycloak provider")
	}
	es := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/keycloak-client.yaml"), "ExternalSecret", "langfuse-oidc")
	data, _ := obsDig(es, "spec", "target", "template", "data").(map[string]any)
	for _, k := range []string{"AUTH_KEYCLOAK_CLIENT_ID", "AUTH_KEYCLOAK_CLIENT_SECRET", "AUTH_KEYCLOAK_ISSUER"} {
		if data[k] == nil || data[k] == "" {
			t.Errorf("langfuse-oidc does not render %s", k)
		}
	}
	proxy := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/sso.yaml"), "Deployment", "langfuse-oauth2-proxy")
	args := fmt.Sprint(modelPodContainers(proxy)[0]["args"])
	if !strings.Contains(args, "--allowed-group=platform-admin") || !strings.Contains(args, "--allowed-group=platform-engineer") {
		t.Errorf("langfuse-oauth2-proxy admits anyone with a Keycloak account (no --allowed-group): %s", args)
	}
	// Only /api/public/ (project keys) may bypass the proxy; the NextAuth
	// callback under /api/auth/ must stay behind it.
	route := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/httproute.yaml.tmpl"), "HTTPRoute", "langfuse")
	rules, _ := obsDig(route, "spec", "rules").([]any)
	for _, r := range rules {
		backend := fmt.Sprint(obsDig(r.(map[string]any)["backendRefs"].([]any)[0], "name"))
		for _, m := range r.(map[string]any)["matches"].([]any) {
			path := fmt.Sprint(obsDig(m, "path", "value"))
			if backend != "langfuse-oauth2-proxy" && path != "/api/public/" {
				t.Errorf("langfuse route sends %s straight to %s, around the group gate", path, backend)
			}
		}
	}
}

// The ClickHouse application user is granted its own database and the few
// system tables Langfuse reads — never every database, the query log or user
// management — and its password never sits in the ConfigMap.
func TestAIClickHouseUsersAreConfined(t *testing.T) {
	cm := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/clickhouse.yaml"), "ConfigMap", "langfuse-clickhouse")
	users := fmt.Sprint(obsDig(cm, "data", "users.xml"))
	if n := strings.Count(users, "<password "); n != 1 {
		t.Fatalf("users.xml defines %d application users, want only langfuse", n)
	}
	grants := regexp.MustCompile(`(?s)<(langfuse)>.*?</langfuse>`).FindAllStringSubmatch(users, -1)
	if len(grants) != 1 {
		t.Fatal("users.xml does not define the langfuse user")
	}
	for _, g := range grants {
		user, body := g[1], g[0]
		if !strings.Contains(body, fmt.Sprintf("GRANT ALL ON %s.*", user)) {
			t.Errorf("%s is not granted its own database", user)
		}
		for _, bad := range []string{"*.*", "query_log", "allow_databases", "<access_management>1"} {
			if strings.Contains(body, bad) {
				t.Errorf("ClickHouse user %s reaches %q", user, bad)
			}
		}
		if !strings.Contains(body, `from_env=`) {
			t.Errorf("ClickHouse user %s has a password written into the ConfigMap", user)
		}
	}
}

// Exact versions everywhere, and the generator, values and contract agree.
func TestModelMonitoringImagesArePinned(t *testing.T) {
	gen := readStackFile(t, langfuseDir+"generate-manifests.sh")
	if !strings.Contains(gen, `APP_VERSION="`+langfuseAppImage+`"`) || !regexp.MustCompile(`CHART_SHA256="[0-9a-f]{64}"`).MatchString(gen) {
		t.Error("langfuse generate-manifests.sh does not pin the app version and the chart checksum")
	}
	want := map[string]bool{
		"docker.io/langfuse/langfuse:" + langfuseAppImage:        false,
		"docker.io/langfuse/langfuse-worker:" + langfuseAppImage: false,
		clickhouseImage: false,
	}
	for _, f := range []string{langfuseDir + "manifests/install.yaml", langfuseDir + "manifests/clickhouse.yaml"} {
		for _, d := range obsDocs(t, f) {
			for _, c := range modelPodContainers(d) {
				img := fmt.Sprint(c["image"])
				if _, ok := want[img]; ok {
					want[img] = true
				}
				if strings.HasSuffix(img, ":latest") || !strings.Contains(img[strings.LastIndex(img, "/")+1:], ":") {
					t.Errorf("%s runs an unpinned image %s", f, img)
				}
			}
		}
	}
	for img, seen := range want {
		if !seen {
			t.Errorf("no workload runs the pinned %s", img)
		}
	}
}

// agentgateway's spans reach Tempo exactly as before AND, for LLM calls of the
// platform organisation only, Langfuse.
func TestGenAISpansFanOutWithoutLosingTempo(t *testing.T) {
	tracing := obsDocNamed(t, obsDocs(t, agentgatewayTrace), "AgentgatewayPolicy", "agentgateway-tracing")
	ref := obsDig(tracing, "spec", "frontend", "tracing", "backendRef")
	if obsDig(ref, "name") != "alloy" || fmt.Sprint(obsDig(ref, "port")) != "4317" {
		t.Errorf("agentgateway traces to %v: the fan-out is Alloy's OTLP door alloy:4317", ref)
	}
	cfg := alloyOTelConfig(t)
	pipes, _ := obsDig(cfg, "service", "pipelines").(map[string]any)
	list := func(p, key string) []string {
		var out []string
		raw, _ := obsDig(pipes, p, key).([]any)
		for _, v := range raw {
			out = append(out, fmt.Sprint(v))
		}
		return out
	}
	if !slices.Contains(list("traces", "exporters"), "otlp_http/tempo") || slices.Contains(list("traces", "processors"), "filter/genai") {
		t.Error("the traces pipeline no longer sends EVERY span to Tempo")
	}
	genai := list("traces/genai", "processors")
	for _, p := range []string{"transform/untrusted", "k8s_attributes", "filter/genai"} {
		if !slices.Contains(genai, p) {
			t.Errorf("traces/genai lacks %s", p)
		}
	}
	if slices.Index(genai, "k8s_attributes") > slices.Index(genai, "filter/genai") {
		t.Error("traces/genai filters before k8s_attributes has decided the organisation")
	}
	// Exactly Langfuse: an exporter to a tool the platform does not run drops
	// every span it is handed and logs an error per batch, forever.
	if got := list("traces/genai", "exporters"); !slices.Equal(got, []string{"otlp_http/langfuse"}) {
		t.Errorf("traces/genai exports to %v, want exactly [otlp_http/langfuse]", got)
	}
	conds := fmt.Sprint(obsDig(cfg, "processors", "filter/genai", "traces", "span"))
	for _, want := range []string{`resource.attributes["adhar.organisation"] != nil and resource.attributes["adhar.organisation"] != "adhar"`,
		`attributes["gen_ai.request.model"] == ""`} {
		if !strings.Contains(conds, want) {
			t.Errorf("filter/genai does not drop %s", want)
		}
	}
	if !strings.HasSuffix(fmt.Sprint(obsDig(cfg, "exporters", "otlp_http/langfuse", "endpoint")), ":3000/api/public/otel") {
		t.Error("otlp_http/langfuse does not point at Langfuse's OTLP endpoint")
	}
	if obsDig(cfg, "exporters", "otlp_http/langfuse", "auth", "authenticator") != "bearertokenauth/langfuse" ||
		obsDig(cfg, "extensions", "bearertokenauth/langfuse", "scheme") != "Basic" ||
		obsDig(cfg, "extensions", "bearertokenauth/langfuse", "retry_on_failure", "enabled") != true {
		t.Error("Langfuse's exporter does not send the project key as Basic auth read from a retried file")
	}
	file := fmt.Sprint(obsDig(cfg, "extensions", "bearertokenauth/langfuse", "filename"))
	ds := obsDocNamed(t, obsDocs(t, alloyInstall), "DaemonSet", "alloy")
	vols := fmt.Sprint(obsDig(ds, "spec", "template", "spec", "volumes"))
	if !strings.HasPrefix(file, "/etc/langfuse-otlp/") || !strings.Contains(vols, "langfuse-project-keys") || !strings.Contains(vols, "optional:true") {
		t.Errorf("the token file %s is not the optional langfuse-project-keys volume", file)
	}
	if !strings.Contains(readStackFile(t, langfuseDir+"manifests/secrets.yaml"), "otlp-basic-token:") {
		t.Error("langfuse-project-keys does not publish otlp-basic-token")
	}
}

// Metric names verified against the exporters' source at the pinned versions:
// vLLM v0.34.0 vllm/v1/metrics/loggers.py (prometheus_client appends _total to
// counters and _bucket to histograms) and llama.cpp v1.1.1
// tools/server/server-task.cpp to_metrics() (served only with --metrics). A
// panel or alert on any other name reads "No data" or never fires, which looks
// exactly like a healthy model.
var exportedModelMetrics = map[string]bool{
	// vLLM v0.34.0
	"vllm:num_requests_running": true, "vllm:num_requests_waiting": true, "vllm:kv_cache_usage_perc": true,
	"vllm:prompt_tokens_total": true, "vllm:generation_tokens_total": true, "vllm:request_success_total": true,
	"vllm:num_preemptions_total": true, "vllm:prefix_cache_hits_total": true, "vllm:prefix_cache_queries_total": true,
	"vllm:time_to_first_token_seconds_bucket": true, "vllm:e2e_request_latency_seconds_bucket": true,
	"vllm:inter_token_latency_seconds_bucket": true, "vllm:request_queue_time_seconds_bucket": true,
	// llama.cpp v1.1.1 (counters, then gauges)
	"llamacpp:prompt_tokens_total": true, "llamacpp:prompt_tokens_cached_total": true, "llamacpp:prompt_seconds_total": true,
	"llamacpp:tokens_predicted_total": true, "llamacpp:tokens_predicted_seconds_total": true, "llamacpp:n_decode_total": true,
	"llamacpp:n_tokens_max": true, "llamacpp:prompt_tokens_seconds": true, "llamacpp:predicted_tokens_seconds": true,
	"llamacpp:requests_processing": true, "llamacpp:requests_deferred": true, "llamacpp:n_busy_slots_per_decode": true,
}

func TestModelServingQueriesOnlyExportedMetrics(t *testing.T) {
	metric := regexp.MustCompile(`\b(?:vllm|llamacpp):[a-z0-9_:]+`)
	for _, f := range []string{modelDashboard, modelFleetAlerts} {
		raw := readStackFile(t, f)
		names := metric.FindAllString(raw, -1)
		if f == modelDashboard && len(names) < 20 {
			t.Fatalf("%s queries %d engine metrics; this guard is not looking at the model dashboard", f, len(names))
		}
		for _, n := range names {
			if !exportedModelMetrics[n] {
				t.Errorf("%s queries %s, which neither vLLM v0.34.0 nor llama.cpp v1.1.1 exports", f, n)
			}
		}
	}
	// The serving targets and the gateway's per-model series: the dashboard and
	// the alerts key on the job the Model composition's ServiceMonitor gets.
	for _, f := range []string{modelDashboard, modelFleetAlerts} {
		if !strings.Contains(readStackFile(t, f), `job=~\"model-.+\"`) && !strings.Contains(readStackFile(t, f), `job=~"model-.+"`) {
			t.Errorf("%s does not select the model serving jobs (job=~\"model-.+\")", f)
		}
	}
}

// Kubernetes reads manifests as YAML 1.2, where an unquoted `1e+09` is a float:
// the chart rendered LANGFUSE_S3_MEDIA_UPLOAD_MAX_CONTENT_LENGTH that way and the
// API server refused both Deployments ("expected string"), found by a
// server-side dry-run. The generator quotes such strings; this holds it.
func TestLangfuseEnvValuesAreStrings(t *testing.T) {
	for _, d := range obsDocs(t, langfuseDir+"manifests/install.yaml") {
		for _, c := range modelPodContainers(d) {
			list, _ := c["env"].([]any)
			for _, e := range list {
				m, _ := e.(map[string]any)
				if v, ok := m["value"]; ok {
					if _, isString := v.(string); !isString {
						t.Errorf("%v %v env %v = %v (%T): Kubernetes rejects a non-string env value", obsDig(d, "metadata", "name"), c["name"], m["name"], v, v)
					}
				}
			}
		}
	}
}

// The fleet alerts, evaluated: promtool runs testdata/model-serving-alerts/tests.yaml
// against the PrometheusRule's groups. Skipped where promtool is not installed;
// the same check without it:
//
//	docker run --rm --entrypoint promtool -v "$DIR":/w -w /w quay.io/prometheus/prometheus:v3.5.0 test rules tests.yaml
func TestModelServingFleetAlertsPassTheirRuleTests(t *testing.T) {
	promtool := ruleTool(t, "see the comment above for the container equivalent", "promtool")
	doc := obsDocNamed(t, obsDocs(t, modelFleetAlerts), "PrometheusRule", "adhar-model-serving-fleet")
	spec, _ := yaml.Marshal(doc["spec"])
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rules.yaml"), spec, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tests.yaml"), mustReadTestdata(t, "testdata/model-serving-alerts/tests.yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"check", "rules", "rules.yaml"}, {"test", "rules", "tests.yaml"}} {
		cmd := exec.Command(promtool, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("promtool %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}
