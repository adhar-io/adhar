package adharplatform

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/yaml"

	"adhar-io/adhar/api/v1alpha1"
)

// Placement-aware routing (2026-12-07). A model on a CPU node reads a prompt
// at ~12 tokens/s, so on GCP the console's 3-4k-token prompts waited minutes
// for a first token and the console's run ended `aborted`, while the keyed
// external model answered in a second. On a CPU pool the INTERACTIVE requests
// (the console's and the runtime's PRIMARY_MODEL, the runtime's FAST_MODEL for
// rewrite and rerank) therefore take the external model whenever one is keyed,
// local/default becomes their fallback, and the BACKGROUND requests
// (embeddings, the knowledge reindex, k8sgpt) stay local. These tests render
// the ExternalSecret exactly as staging does, then evaluate ESO's template
// against what the backend holds — every cell of GPU/CPU × keyed/unkeyed ×
// globalSettings.ai.models.serve.

func routingSpec(onGPU bool, serve string) v1alpha1.BuildCustomizationSpec {
	return v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true, AIModelsOnGPU: onGPU, AIModelsServe: serve}
}

func TestPlacementAwareRoutingEveryCell(t *testing.T) {
	const ext = "openai/gpt-4o-mini"
	keyed := backendEntry("openai", ext, "", "k")
	unkeyed := backendEntry("local", "local/default", "", "")
	// An entry that names an external model but holds no key is NOT keyed:
	// sending the console to a model the gateway cannot authenticate is the
	// outage this routing exists to avoid.
	namedNoKey := backendEntry("openai", ext, "", "")
	// A key with a local model name is not an external model either.
	keyedLocal := backendEntry("openai", "local/default", "", "k")

	local := [3]string{"local/default", "local/fast", "local/fast"}
	external := [3]string{ext, "local/default", ext}
	gpuKeyed := [3]string{"local/default", ext, "local/fast"}

	for _, c := range []struct {
		name  string
		gpu   bool
		serve string
		entry map[string]string
		want  [3]string // PRIMARY, SECONDARY, FAST
	}{
		// GPU pool: everything local; the external model is the secondary.
		{"gpu auto keyed", true, "", keyed, gpuKeyed},
		{"gpu auto(explicit) keyed", true, "auto", keyed, gpuKeyed},
		{"gpu auto unkeyed", true, "", unkeyed, local},
		{"gpu interactive keyed", true, "interactive", keyed, gpuKeyed},
		{"gpu interactive unkeyed", true, "interactive", unkeyed, local},
		// serve: background forces interactive requests external even on GPU.
		{"gpu background keyed", true, "background", keyed, external},
		{"gpu background unkeyed", true, "background", unkeyed, local},
		// CPU pool: interactive requests external when keyed, local/default the fallback.
		{"cpu auto keyed", false, "", keyed, external},
		{"cpu auto(explicit) keyed", false, "auto", keyed, external},
		{"cpu auto unkeyed", false, "", unkeyed, local},
		{"cpu auto model named but no key", false, "", namedNoKey, local},
		{"cpu auto keyed but local model", false, "", keyedLocal, local},
		{"cpu background keyed", false, "background", keyed, external},
		{"cpu background unkeyed", false, "background", unkeyed, local},
		// serve: interactive keeps everything local even on CPU.
		{"cpu interactive keyed", false, "interactive", keyed, gpuKeyed},
		{"cpu interactive unkeyed", false, "interactive", unkeyed, local},
		// An unknown recorded value is auto.
		{"cpu unknown serve keyed", false, "sometimes", keyed, external},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := llmSecretTemplate(t, routingSpec(c.gpu, c.serve))
			for i, k := range []string{"PRIMARY_MODEL", "SECONDARY_MODEL", "FAST_MODEL"} {
				if got := esoEval(t, data[k], c.entry); got != c.want[i] {
					t.Errorf("%s = %q, want %q", k, got, c.want[i])
				}
			}
			// Background work never leaves the platform's models.
			if got := esoEval(t, data["EMBEDDING_MODEL"], c.entry); got != "local/embedding" {
				t.Errorf("EMBEDDING_MODEL = %q, want local/embedding (background stays local)", got)
			}
			// The key the external model is for is unchanged by routing.
			if got := esoEval(t, data["MODEL"], c.entry); got != c.entry["model"] {
				t.Errorf("MODEL = %q, want %q", got, c.entry["model"])
			}
		})
	}
}

// With the external provider disabled there is nowhere else to send a request:
// every cell is local, whatever the pool and serve say and whatever the
// backend holds.
func TestRoutingWithTheExternalProviderOffIsAllLocal(t *testing.T) {
	keyed := backendEntry("openai", "openai/gpt-4o-mini", "", "k")
	for _, gpu := range []bool{true, false} {
		for _, serve := range []string{"", "interactive", "background"} {
			spec := routingSpec(gpu, serve)
			spec.AIExternalDisabled = true
			data := llmSecretTemplate(t, spec)
			for k, want := range map[string]string{"PRIMARY_MODEL": "local/default", "SECONDARY_MODEL": "local/fast", "FAST_MODEL": "local/fast", "EMBEDDING_MODEL": "local/embedding"} {
				if got := esoEval(t, data[k], keyed); got != want {
					t.Errorf("gpu=%v serve=%q external off: %s = %q, want %q", gpu, serve, k, got, want)
				}
			}
		}
	}
}

// A CPU-pool catalog with no fast model: the unkeyed fast model is the primary
// ("" — the runtime then uses its primary) and the keyed one still external.
func TestCPURoutingWithoutAFastModel(t *testing.T) {
	spec := routingSpec(false, "")
	spec.AIServedModels = []string{"local/default", "local/qwen4", "local/embedding"}
	data := llmSecretTemplate(t, spec)
	keyed := backendEntry("openai", "openai/gpt-4o-mini", "", "k")
	unkeyed := backendEntry("local", "local/default", "", "")
	for _, c := range []struct {
		entry                    map[string]string
		primary, secondary, fast string
	}{
		{keyed, "openai/gpt-4o-mini", "local/default", "openai/gpt-4o-mini"},
		{unkeyed, "local/default", "", ""},
	} {
		got := [3]string{esoEval(t, data["PRIMARY_MODEL"], c.entry), esoEval(t, data["SECONDARY_MODEL"], c.entry), esoEval(t, data["FAST_MODEL"], c.entry)}
		if got != [3]string{c.primary, c.secondary, c.fast} {
			t.Errorf("got %v, want [%s %s %s]", got, c.primary, c.secondary, c.fast)
		}
	}
}

// The CPU, external-on render is EXACTLY the form applied live on the GCP
// cluster on 2026-12-07 (the coordinator's fix to the rendered file in Gitea),
// so the next `adhar upgrade` re-renders what is running rather than undoing it.
func TestCPURoutingRendersTheLiveFix(t *testing.T) {
	const keyed = `and (or .apiKey .anthropicApiKey .openaiApiKey) .model (not (hasPrefix "local/" .model))`
	want := map[string]string{
		"PRIMARY_MODEL":    `{{ if ` + keyed + ` }}{{ .model }}{{ else }}local/default{{ end }}`,
		"FAST_MODEL":       `{{ if ` + keyed + ` }}{{ .model }}{{ else }}local/fast{{ end }}`,
		"SECONDARY_MODEL":  `{{ if ` + keyed + ` }}local/default{{ else }}local/fast{{ end }}`,
		"EMBEDDING_MODEL":  `local/embedding`,
		"MODEL":            `{{ .model | default "local/default" }}`,
		"PROVIDER":         `{{ .provider | default "local" }}`,
		"MODELS_ENABLED":   `true`,
		"EXTERNAL_ENABLED": `true`,
	}
	// What the live spec reads as: models on, external on, no aiModelsOnGPU.
	live := v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true, AIModelCatalog: `["qwen4","fast","embedding"]`, AIModelDefault: "qwen4",
		AIServedModels: []string{"local/default", "local/embedding", "local/fast", "local/qwen4"}}
	data := llmSecretTemplate(t, live)
	for k, v := range want {
		if data[k] != v {
			t.Errorf("%s renders\n  %s\nwant (live)\n  %s", k, data[k], v)
		}
	}
}

// The Secret says where the models run and what they serve, for the CLI.
func TestTheLLMSecretPublishesPlacementAndServe(t *testing.T) {
	for _, c := range []struct {
		spec             v1alpha1.BuildCustomizationSpec
		placement, serve string
	}{
		{routingSpec(true, ""), "gpu", "auto"},
		{routingSpec(false, ""), "cpu", "auto"},
		{routingSpec(false, "interactive"), "cpu", "interactive"},
		{routingSpec(true, "background"), "gpu", "background"},
		{aiModelsOffExtOn, "", "auto"},
	} {
		data := llmSecretTemplate(t, c.spec)
		if data["MODELS_PLACEMENT"] != c.placement || data["MODELS_SERVE"] != c.serve {
			t.Errorf("%+v: MODELS_PLACEMENT=%q MODELS_SERVE=%q, want %q %q", c.spec, data["MODELS_PLACEMENT"], data["MODELS_SERVE"], c.placement, c.serve)
		}
	}
}

// k8sgpt is background work: it stays on the platform's fast model on a CPU
// pool with an external key, where the interactive requests left.
func TestK8sGPTStaysLocalOnACPUPool(t *testing.T) {
	for _, spec := range []v1alpha1.BuildCustomizationSpec{routingSpec(false, ""), routingSpec(false, "background"), routingSpec(true, "background")} {
		docs := renderedStackDocs(t, "ai/k8sgpt/manifests/k8sgpt.yaml.tmpl", spec)
		if m := checkK8sGPTDocs(t, docs); m != "local/fast" {
			t.Errorf("gpu=%v serve=%q: k8sgpt asks for %q, want local/fast", spec.AIModelsOnGPU, spec.AIModelsServe, m)
		}
	}
}

// What `adhar upgrade` renders comes from the AdharPlatform spec it reads back
// from the cluster: the recorded GPU flag and serve setting survive the JSON
// round trip, the CRD declares both (an undeclared field is PRUNED by the API
// server, and the platform would silently read as CPU), and a spec written
// before the field existed reads as a CPU pool.
func TestRoutingSurvivesTheSpecRoundTrip(t *testing.T) {
	for _, c := range []struct {
		raw     string
		primary string // keyed
	}{
		{`{"aiConfigured":true,"aiModelsEnabled":true,"aiModelsOnGPU":true}`, "local/default"},
		{`{"aiConfigured":true,"aiModelsEnabled":true,"aiModelsOnGPU":true,"aiModelsServe":"background"}`, "openai/gpt-4o-mini"},
		{`{"aiConfigured":true,"aiModelsEnabled":true,"aiModelsServe":"interactive"}`, "local/default"},
		{`{"aiConfigured":true,"aiModelsEnabled":true}`, "openai/gpt-4o-mini"}, // before the field: CPU
	} {
		var spec v1alpha1.BuildCustomizationSpec
		if err := json.Unmarshal([]byte(c.raw), &spec); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		var again v1alpha1.BuildCustomizationSpec
		if err := json.Unmarshal(out, &again); err != nil {
			t.Fatal(err)
		}
		if again.AIModelsOnGPU != spec.AIModelsOnGPU || again.AIModelsServe != spec.AIModelsServe {
			t.Errorf("%s did not survive a round trip: %s", c.raw, out)
		}
		data := llmSecretTemplate(t, again)
		if got := esoEval(t, data["PRIMARY_MODEL"], backendEntry("openai", "openai/gpt-4o-mini", "", "k")); got != c.primary {
			t.Errorf("%s: keyed PRIMARY_MODEL = %q, want %q", c.raw, got, c.primary)
		}
	}

	raw, err := os.ReadFile(filepath.Join("..", "resources", "platform.adhar.io_adharplatforms.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]interface{}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	versions := dig(crd, "spec", "versions").([]interface{})
	props := dig(versions[0].(map[string]interface{}), "schema", "openAPIV3Schema", "properties", "spec", "properties", "buildCustomization", "properties").(map[string]interface{})
	for field, typ := range map[string]string{"aiModelsOnGPU": "boolean", "aiModelsServe": "string"} {
		p, ok := props[field].(map[string]interface{})
		if !ok || p["type"] != typ {
			t.Errorf("the AdharPlatform CRD does not declare buildCustomization.%s (%s); the API server would prune it — run `make manifests`", field, typ)
		}
	}
}
