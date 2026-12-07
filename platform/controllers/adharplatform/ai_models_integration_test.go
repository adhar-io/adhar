package adharplatform

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/models"
)

// Model hosting (globalSettings.ai): the platform's own models are PRIMARY when
// they are on, the external provider SECONDARY. These tests hold every AI
// consumer to the contract's table, rendered exactly as staging renders it.

var (
	aiModelsOn         = v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true}
	aiModelsOnGPU      = v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true, AIModelsOnGPU: true}
	aiModelsOnExtOff   = v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true, AIExternalDisabled: true}
	aiModelsOffExtOn   = v1alpha1.BuildCustomizationSpec{AIConfigured: true}
	aiModelsOffExtOff  = v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIExternalDisabled: true}
	aiSpecBeforeModels = v1alpha1.BuildCustomizationSpec{}
)

// llmSecretTemplate renders llm-secret-external.yaml.tmpl for spec and returns
// the adhar-ai-llm ExternalSecret's target template data (ESO templates).
func llmSecretTemplate(t *testing.T, spec v1alpha1.BuildCustomizationSpec) map[string]string {
	t.Helper()
	for _, d := range renderedStackDocs(t, "ai/adhar-ai/manifests/llm-secret-external.yaml.tmpl", spec) {
		if d["kind"] != "ExternalSecret" || dig(d, "metadata", "name") != "adhar-ai-llm" {
			continue
		}
		out := map[string]string{}
		for k, v := range dig(d, "spec", "target", "template", "data").(map[string]interface{}) {
			out[k] = v.(string)
		}
		return out
	}
	t.Fatal("no adhar-ai-llm ExternalSecret")
	return nil
}

// esoEval evaluates one ESO template value against the backend entry, the way
// ESO's v2 engine does (Go text/template + sprig).
func esoEval(t *testing.T, tmpl string, entry map[string]string) string {
	t.Helper()
	tp, err := template.New("v").Funcs(sprig.TxtFuncMap()).Parse(tmpl)
	if err != nil {
		t.Fatalf("ESO template %q does not parse: %v", tmpl, err)
	}
	var b bytes.Buffer
	if err := tp.Execute(&b, entry); err != nil {
		t.Fatalf("ESO template %q: %v", tmpl, err)
	}
	return b.String()
}

// The entry `adhar up` stages, with all properties present (the ExternalSecret
// reads every one).
func backendEntry(provider, model, anthropicKey, openaiKey string) map[string]string {
	return map[string]string{
		"provider": provider, "model": model, "endpoint": "",
		"apiKey": anthropicKey, "anthropicApiKey": anthropicKey, "openaiApiKey": openaiKey,
		"budgetPerUserDailyTokens": "2000000", "budgetPerOpMaxToolCalls": "40",
	}
}

// The contract's primary/secondary table, evaluated end to end: seed-time
// render, then ESO's own template against what the backend holds. The
// "models on" rows are a GPU pool; a CPU pool's routing is held by
// ai_routing_test.go.
func TestPrimaryAndSecondaryModelFollowTheContract(t *testing.T) {
	keyed := backendEntry("claude", "claude-opus-4-5-20251101", "k", "")
	localSeed := backendEntry("local", "local/default", "", "")
	for _, c := range []struct {
		name                 string
		spec                 v1alpha1.BuildCustomizationSpec
		entry                map[string]string
		primary, secondary   string
		fast, embedding      string
		modelsOn, externalOn string
	}{
		{"models on, external keyed", aiModelsOnGPU, keyed, "local/default", "claude-opus-4-5-20251101", "local/fast", "local/embedding", "true", "true"},
		{"models on, external on but unkeyed", aiModelsOnGPU, localSeed, "local/default", "local/fast", "local/fast", "local/embedding", "true", "true"},
		{"models on, external off", aiModelsOnExtOff, keyed, "local/default", "local/fast", "local/fast", "local/embedding", "true", "false"},
		{"models on, no fast model served", v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true, AIExternalDisabled: true, AIServedModels: []string{"local/default", "local/qwen4"}}, localSeed, "local/default", "", "", "", "true", "false"},
		{"models off, external keyed (today)", aiModelsOffExtOn, keyed, "claude-opus-4-5-20251101", "", "", "", "false", "true"},
		{"models off, external off", aiModelsOffExtOff, keyed, "claude-opus-4-5-20251101", "", "", "", "false", "false"},
		{"spec before globalSettings.ai", aiSpecBeforeModels, keyed, "claude-opus-4-5-20251101", "", "", "", "false", "true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := llmSecretTemplate(t, c.spec)
			got := func(k string) string {
				v, ok := data[k]
				if !ok {
					t.Fatalf("the adhar-ai-llm Secret has no %s key", k)
				}
				return esoEval(t, v, c.entry)
			}
			if p := got("PRIMARY_MODEL"); p != c.primary {
				t.Errorf("PRIMARY_MODEL = %q, want %q", p, c.primary)
			}
			if s := got("SECONDARY_MODEL"); s != c.secondary {
				t.Errorf("SECONDARY_MODEL = %q, want %q", s, c.secondary)
			}
			if f := got("FAST_MODEL"); f != c.fast {
				t.Errorf("FAST_MODEL = %q, want %q", f, c.fast)
			}
			if e := got("EMBEDDING_MODEL"); e != c.embedding {
				t.Errorf("EMBEDDING_MODEL = %q, want %q", e, c.embedding)
			}
			if m := got("MODELS_ENABLED"); m != c.modelsOn {
				t.Errorf("MODELS_ENABLED = %q, want %q", m, c.modelsOn)
			}
			if x := got("EXTERNAL_ENABLED"); x != c.externalOn {
				t.Errorf("EXTERNAL_ENABLED = %q, want %q", x, c.externalOn)
			}
			// With models on the posture must never default to Claude.
			if c.spec.AIModelsEnabled {
				empty := backendEntry("", "", "", "")
				if m := esoEval(t, data["MODEL"], empty); strings.Contains(m, "claude") {
					t.Errorf("MODEL defaults to %q with models on", m)
				}
				if p := esoEval(t, data["PROVIDER"], empty); p == "claude" {
					t.Errorf("PROVIDER defaults to claude with models on")
				}
			}
		})
	}
}

// Every adhar-ai-llm key a consumer reads is one the ExternalSecret writes, and
// the runtime, the reindex Job and the console read the PRIMARY model (not the
// key's MODEL, which with models on is the secondary).
func TestAIConsumersReadThePrimaryAndSecondaryKeys(t *testing.T) {
	keys := llmSecretTemplate(t, aiModelsOn)
	runtime := envWithSecretRefs(workloadContainer(t, "ai/adhar-ai/manifests/agent-runtime.yaml", "Deployment", "runtime"))
	want := map[string]string{
		"ADHAR_AI_LLM_MODEL":           "secret:adhar-ai-llm/PRIMARY_MODEL",
		"ADHAR_AI_LLM_SECONDARY_MODEL": "secret:adhar-ai-llm/SECONDARY_MODEL",
		"ADHAR_AI_FAST_MODEL":          "secret:adhar-ai-llm/FAST_MODEL",
		"ADHAR_AI_EMBEDDING_MODEL":     "secret:adhar-ai-llm/EMBEDDING_MODEL",
		"ADHAR_AI_MODELS_ENABLED":      "secret:adhar-ai-llm/MODELS_ENABLED",
	}
	for env, ref := range want {
		if runtime[env] != ref {
			t.Errorf("adhar-ai runtime %s = %q, want %q", env, runtime[env], ref)
		}
	}
	reindex := envWithSecretRefs(workloadContainer(t, "ai/adhar-ai/manifests/knowledge-reindex.yaml", "CronJob", "reindex"))
	if reindex["ADHAR_AI_EMBEDDING_MODEL"] != runtime["ADHAR_AI_EMBEDDING_MODEL"] {
		t.Errorf("the reindex Job embeds with %q but the runtime searches with %q", reindex["ADHAR_AI_EMBEDDING_MODEL"], runtime["ADHAR_AI_EMBEDDING_MODEL"])
	}
	console := readStackFile(t, "core/adhar-console/manifests/install.yaml")
	if !regexp.MustCompile(`- name: AI_MODEL\n\s+valueFrom:\n\s+secretKeyRef:\n\s+name: adhar-ai-llm\n\s+key: PRIMARY_MODEL`).MatchString(console) {
		t.Error("the console's AI_MODEL must read adhar-ai-llm/PRIMARY_MODEL")
	}
	for env, ref := range runtime {
		if k, ok := strings.CutPrefix(ref, "secret:adhar-ai-llm/"); ok {
			if _, ok := keys[k]; !ok {
				t.Errorf("runtime %s reads adhar-ai-llm/%s, which the ExternalSecret does not write", env, k)
			}
		}
	}
}

// PR-Agent asks for exactly the model its grant admits, in both postures, and
// a change of model rolls its pod.
func TestPRAgentAsksForTheModelItIsGranted(t *testing.T) {
	for _, c := range []struct {
		name string
		spec v1alpha1.BuildCustomizationSpec
		want string
	}{
		{"models on", aiModelsOn, "local/default"},
		{"models off", aiModelsOffExtOn, "openai/gpt-4o-mini"},
		{"spec before globalSettings.ai", aiSpecBeforeModels, "openai/gpt-4o-mini"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var toml string
			for _, d := range renderedStackDocs(t, "ai/pr-agent/manifests/config.yaml.tmpl", c.spec) {
				if s, ok := dig(d, "data", "configuration.toml").(string); ok {
					toml = s
				}
			}
			m := regexp.MustCompile(`(?m)^\s*model = "openai/([^"]+)"`).FindStringSubmatch(toml)
			if m == nil {
				t.Fatal("pr-agent's configuration names no `openai/`-prefixed model")
			}
			onWire := m[1] // LiteLLM strips the protocol prefix
			if onWire != c.want {
				t.Errorf("pr-agent sends %q, want %q", onWire, c.want)
			}
			var rule string
			for _, d := range renderedStackDocs(t, "ai/pr-agent/manifests/gateway-grant.yaml.tmpl", c.spec) {
				if exprs, ok := dig(d, "spec", "traffic", "authorization", "policy", "matchExpressions").([]interface{}); ok {
					if len(exprs) != 1 {
						t.Fatalf("the grant has %d expressions; the gateway OR's them", len(exprs))
					}
					rule = exprs[0].(string)
				}
			}
			if !strings.Contains(rule, `== "`+onWire+`"`) {
				t.Errorf("pr-agent sends %q but its grant admits %q", onWire, rule)
			}
			var ann string
			for _, d := range renderedStackDocs(t, "ai/pr-agent/manifests/server.yaml.tmpl", c.spec) {
				if d["kind"] == "Deployment" {
					ann, _ = dig(d, "spec", "template", "metadata", "annotations", "adhar.io/model").(string)
				}
			}
			if ann != onWire {
				t.Errorf("the pod's adhar.io/model annotation is %q, not the model %q, so a change of model would not roll it", ann, onWire)
			}
		})
	}
}

// The runtime may read the platform's Model XRs, read-only.
func TestAdharAIMayReadModels(t *testing.T) {
	for _, d := range readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "ai/adhar-ai/manifests/namespace-and-rbac.yaml")) {
		if d["kind"] != "ClusterRole" || dig(d, "metadata", "name") != "adhar-ai-readonly" {
			continue
		}
		for _, r := range d["rules"].([]interface{}) {
			rule := r.(map[string]interface{})
			if !anyListHas(rule["apiGroups"], "platform.adhar.io") || !anyListHas(rule["resources"], "models") {
				continue
			}
			for _, v := range rule["verbs"].([]interface{}) {
				if v != "get" && v != "list" && v != "watch" {
					t.Errorf("adhar-ai-readonly grants %v on models; read-only means get/list/watch", v)
				}
			}
			if len(rule["verbs"].([]interface{})) != 3 {
				t.Errorf("adhar-ai-readonly must grant get, list and watch on models: %v", rule["verbs"])
			}
			return
		}
	}
	t.Error("adhar-ai-readonly grants nothing on models.platform.adhar.io")
}

func anyListHas(list interface{}, want string) bool {
	l, _ := list.([]interface{})
	for _, v := range l {
		if v == want {
			return true
		}
	}
	return false
}

// The runtime's own identity may call any model on /v1/ — local/* included —
// because it names the primary, the secondary, the fast and the embedding model.
func TestAdharAIGrantAdmitsLocalModels(t *testing.T) {
	docs := readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "ai/adhar-ai/manifests/gateway-grant.yaml"))
	for _, d := range docs {
		exprs, _ := dig(d, "spec", "traffic", "authorization", "policy", "matchExpressions").([]interface{})
		for _, e := range exprs {
			s := e.(string)
			if strings.Contains(s, `"adhar-ai"`) {
				if strings.Contains(s, "x-model") {
					t.Errorf("the adhar-ai grant pins a model (%s); it must admit local/* and the external model alike", s)
				}
				return
			}
		}
	}
	t.Error("no gateway grant for the adhar-ai identity")
}

// Staging writes the configured catalog over models.yaml and sets the
// adhar-models element from ai.models.enabled; a spec that predates
// globalSettings.ai leaves both as the stack ships them.
func TestStagingWritesTheConfiguredModels(t *testing.T) {
	src := t.TempDir()
	pkg := filepath.Join(src, "ai", "adhar-models", "manifests")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	shipped := []byte("# shipped\n")
	if err := os.WriteFile(filepath.Join(pkg, "models.yaml"), shipped, 0o644); err != nil {
		t.Fatal(err)
	}
	stage := func(spec v1alpha1.BuildCustomizationSpec) string {
		t.Helper()
		out, cleanup, err := stageStack(src, spec, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		b, err := os.ReadFile(filepath.Join(out, "ai", "adhar-models", "manifests", "models.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	if got := stage(aiSpecBeforeModels); got != string(shipped) {
		t.Errorf("a spec before globalSettings.ai rewrote models.yaml:\n%s", got)
	}
	if got := stage(aiModelsOffExtOn); got != string(shipped) {
		t.Errorf("models off rewrote models.yaml:\n%s", got)
	}
	// Default configuration = the built-in catalog.
	want, err := models.RenderXRs(models.Builtin(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := stage(aiModelsOn); got != string(want) {
		t.Errorf("a default configuration did not stage the built-in catalog")
	}
	// A configured catalog: one built-in, one override, default named.
	custom := aiModelsOn
	custom.AIModelCatalog = `["embedding",{"name":"fast","contextLength":16384}]`
	custom.AIModelDefault = "fast"
	got := stage(custom)
	if !strings.Contains(got, "name: fast") || !strings.Contains(got, "contextLength: 16384") || !strings.Contains(got, "name: embedding") || strings.Contains(got, "name: qwen4") {
		t.Errorf("the configured catalog was not staged:\n%s", got)
	}
	if !regexp.MustCompile(`(?s)name: fast.*servedNames:\n(\s+- .*\n)*\s+- local/default`).MatchString(got) {
		t.Errorf("the configured default (fast) does not answer local/default:\n%s", got)
	}
}

func TestAIDecidesTheAdharModelsElement(t *testing.T) {
	appset := []byte("spec:\n  generators:\n    - list:\n        elements:\n          - name: \"adhar-models\"\n            enabled: \"true\"\n          - name: \"other\"\n            enabled: \"true\"\n")
	flags := func(spec v1alpha1.BuildCustomizationSpec) map[string]bool {
		return appSetEnabledFlags(withAppSetToggles(appset, AIAppSetToggles(spec)))
	}
	if f := flags(aiModelsOffExtOn); f["adhar-models"] || !f["other"] {
		t.Errorf("models disabled must set adhar-models enabled \"false\" and nothing else: %v", f)
	}
	if f := flags(aiModelsOn); !f["adhar-models"] {
		t.Errorf("models enabled must keep adhar-models on: %v", f)
	}
	if f := flags(aiSpecBeforeModels); !f["adhar-models"] {
		t.Errorf("a spec before globalSettings.ai must leave the profile's flag: %v", f)
	}
	// Through the real injection (the push AND `adhar upgrade`'s diff).
	stack := t.TempDir()
	if err := os.WriteFile(filepath.Join(stack, "adhar-appset-production.yaml"), append([]byte("metadata:\n  name: x\n"), appset...), 0o644); err != nil {
		t.Fatal(err)
	}
	staged := t.TempDir()
	if _, err := InjectMergedPlatformAppSet(staged, stack, v1alpha1.EnvironmentProvider("aws"), nil, nil, AIAppSetToggles(aiModelsOffExtOn)); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(staged, PlatformAppSetRepoFile))
	if err != nil {
		t.Fatal(err)
	}
	if f := appSetEnabledFlags(b); f[AdharModelsAppSetElement] || !f["other"] {
		t.Errorf("the packages repo's ApplicationSet must disable adhar-models (only) on a platform configured without models: %v", f)
	}
}

// The Hugging Face token travels like the LLM key: staged Secret → OpenBao
// secret/huggingface (seed-once, on stdin) → ExternalSecret adhar-hf-token, and
// developers and viewers cannot read it in OpenBao.
func TestTheHuggingFaceTokenPath(t *testing.T) {
	boot := readStackFile(t, "security/openbao/manifests/bootstrap.yaml")
	for _, want := range []string{
		"secretName: adhar-hf-token-seed",
		"mountPath: /etc/adhar-hf-seed",
		`if bao kv get secret/huggingface >/dev/null 2>&1; then`,
		`| bao kv put secret/huggingface - `,
		`path "secret/data/huggingface" { capabilities = ["deny"] }`,
	} {
		if !strings.Contains(boot, want) {
			t.Errorf("openbao bootstrap lacks %q", want)
		}
	}
	var found bool
	for _, d := range readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "ai/adhar-models/manifests/hf-token.yaml")) {
		if d["kind"] == "ExternalSecret" && dig(d, "spec", "target", "name") == models.HFTokenSecret {
			data := d["spec"].(map[string]interface{})["data"].([]interface{})[0].(map[string]interface{})
			if data["secretKey"] == models.HFTokenKey && dig(data, "remoteRef", "key") == "huggingface" && dig(data, "remoteRef", "property") == models.HFTokenKey {
				found = true
			}
		}
	}
	if !found {
		t.Error("no ExternalSecret projects secret/huggingface HF_TOKEN into adhar-hf-token")
	}
}

// The runtime exports its GenAI spans to the same OTLP door agentgateway uses
// (Alloy, which fans out to Tempo and Langfuse).
func TestAdharAITracesGoWhereTheGatewaysGo(t *testing.T) {
	runtime := envWithSecretRefs(workloadContainer(t, "ai/adhar-ai/manifests/agent-runtime.yaml", "Deployment", "runtime"))
	var name, ns string
	var port float64
	for _, d := range readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "ai/agentgateway/manifests/tracing.yaml")) {
		if ref, ok := dig(d, "spec", "frontend", "tracing", "backendRef").(map[string]interface{}); ok {
			name, _ = ref["name"].(string)
			ns, _ = ref["namespace"].(string)
			port, _ = ref["port"].(float64)
		}
	}
	want := "http://" + name + "." + ns + ".svc.cluster.local:" + strconv.Itoa(int(port))
	if name == "" || runtime["OTEL_EXPORTER_OTLP_ENDPOINT"] != want {
		t.Errorf("runtime exports to %q, the gateway to %q", runtime["OTEL_EXPORTER_OTLP_ENDPOINT"], want)
	}
	if runtime["OTEL_EXPORTER_OTLP_PROTOCOL"] != "grpc" {
		t.Errorf("Alloy's 4317 is gRPC; runtime protocol %q", runtime["OTEL_EXPORTER_OTLP_PROTOCOL"])
	}
}
