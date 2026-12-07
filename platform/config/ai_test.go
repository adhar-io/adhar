package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"adhar-io/adhar/platform/models"
)

func boolPtr(b bool) *bool { return &b }

// Models are on by default on every cloud and off on Kind; an explicit value
// wins either way.
func TestModelsEnabledDefaultsPerProvider(t *testing.T) {
	for _, p := range []string{"aws", "azure", "gcp", "digitalocean", "civo", "custom", "AWS"} {
		if !(*AIConfig)(nil).ModelsEnabled(p, "") || !(&AIConfig{}).ModelsEnabled(p, "") || !(&AIConfig{Models: &AIModelsConfig{}}).ModelsEnabled(p, "") {
			t.Errorf("models must default ON for %s", p)
		}
	}
	for _, p := range []string{"kind", " Kind "} {
		if (*AIConfig)(nil).ModelsEnabled(p, "") || (&AIConfig{Models: &AIModelsConfig{}}).ModelsEnabled(p, "") {
			t.Errorf("models must default OFF for %q", p)
		}
	}
	if (&AIConfig{Models: &AIModelsConfig{Enabled: boolPtr(false)}}).ModelsEnabled("aws", "") {
		t.Error("enabled: false must turn models off on a cloud")
	}
	if !(&AIConfig{Models: &AIModelsConfig{Enabled: boolPtr(true)}}).ModelsEnabled("kind", "") {
		t.Error("enabled: true must turn models on on kind")
	}
	// A provided cluster's nodes are not the platform's: no models pool is
	// built there, so models default OFF on every cloud — and an explicit
	// `enabled: true` (the operator labelled a node) still wins.
	for _, p := range []string{"aws", "gcp", "custom"} {
		for _, mode := range []string{"provided", " Provided "} {
			if (*AIConfig)(nil).ModelsEnabled(p, mode) || (&AIConfig{Models: &AIModelsConfig{}}).ModelsEnabled(p, mode) {
				t.Errorf("models must default OFF on a provided %s cluster (mode %q)", p, mode)
			}
		}
		for _, mode := range []string{"compute", "managed"} {
			if !(*AIConfig)(nil).ModelsEnabled(p, mode) {
				t.Errorf("models must default ON for %s in %s mode", p, mode)
			}
		}
	}
	if !(&AIConfig{Models: &AIModelsConfig{Enabled: boolPtr(true)}}).ModelsEnabled("aws", "provided") {
		t.Error("enabled: true must turn models on on a provided cluster")
	}
}

func TestAIResolverDefaults(t *testing.T) {
	var none *AIConfig
	if none.ResolvedPlacement() != AIPlacementAuto || none.ResolvedNodes() != 1 {
		t.Errorf("unset: placement %q nodes %d", none.ResolvedPlacement(), none.ResolvedNodes())
	}
	for in, want := range map[string]string{"": "auto", "auto": "auto", "GPU": "gpu", " cpu ": "cpu", "bogus": "auto"} {
		if got := (&AIConfig{Models: &AIModelsConfig{Placement: in}}).ResolvedPlacement(); got != want {
			t.Errorf("placement %q resolved to %q, want %q", in, got, want)
		}
	}
	if n := (&AIConfig{Models: &AIModelsConfig{Nodes: 3}}).ResolvedNodes(); n != 3 {
		t.Errorf("nodes 3 resolved to %d", n)
	}
	specs, err := none.ResolvedCatalog()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range specs {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "qwen4,fast,embedding" {
		t.Errorf("the default catalog is %v", names)
	}
	if none.ExternalEnabled() || (&AIConfig{External: &AIExternalConfig{}}).ExternalEnabled() {
		t.Error("external must be off unless enabled")
	}
}

func TestValidateAIConfigRefusesWhatCannotBeServed(t *testing.T) {
	cases := []struct {
		name  string
		ai    *AIConfig
		field string // "" = valid
	}{
		{"nil", nil, ""},
		{"defaults", &AIConfig{Models: &AIModelsConfig{}}, ""},
		{"bad placement", &AIConfig{Models: &AIModelsConfig{Placement: "tpu"}}, "globalSettings.ai.models.placement"},
		{"negative nodes", &AIConfig{Models: &AIModelsConfig{Nodes: -1}}, "globalSettings.ai.models.nodes"},
		{"unknown bare name", &AIConfig{Models: &AIModelsConfig{Catalog: []models.Entry{models.NameEntry("not-a-model")}}}, "globalSettings.ai.models.catalog"},
		{"default not in catalog", &AIConfig{Models: &AIModelsConfig{Catalog: []models.Entry{models.NameEntry("fast")}, Default: "qwen4"}}, "globalSettings.ai.models.catalog"},
		// A disabled catalog deploys nothing; it is not validated.
		{"disabled, unknown name", &AIConfig{Models: &AIModelsConfig{Enabled: boolPtr(false), Catalog: []models.Entry{models.NameEntry("not-a-model")}}}, ""},
		{"bad external provider", &AIConfig{External: &AIExternalConfig{Enabled: true, Provider: "bedrock"}}, "globalSettings.ai.external.provider"},
		{"openai-compatible without endpoint", &AIConfig{External: &AIExternalConfig{Enabled: true, Provider: "openai-compatible"}}, "globalSettings.ai.external.endpoint"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			errs := ValidateAIConfig(c.ai)
			if c.field == "" {
				if len(errs) > 0 {
					t.Errorf("refused: %+v", errs)
				}
				return
			}
			for _, e := range errs {
				if e.field == c.field {
					return
				}
			}
			t.Errorf("want an error on %s, got %+v", c.field, errs)
		})
	}
}

// Every platform example config carries the full ai block, it LOADS (through
// LoadConfig's mapstructure path, where a catalog item may be a name or an
// object) and its catalog resolves.
func TestEveryExampleConfigCarriesAResolvableAIBlock(t *testing.T) {
	root := repoRoot(t)
	for _, f := range []string{"config.yaml", "aws-config.yaml", "azure-config.yaml", "gcp-config.yaml", "digitalocean-config.yaml", "civo-config.yaml", "provided-config.yaml"} {
		t.Run(f, func(t *testing.T) {
			path := filepath.Join(root, "examples", f)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// A provided cluster's example turns models OFF (no pool is built on
			// nodes the platform does not own) and the external provider ON, so
			// it still has an AI; every other example is the reverse.
			provided := f == "provided-config.yaml"
			for _, want := range []string{"\n  ai:\n", "\n    models:\n", "      catalog:\n", "        - qwen4", "        - fast", "        - embedding", "\n    external:\n", "      serve: auto\n", "# - llama", "# - deepseek", "# - kimi", "ADHAR_HF_TOKEN"} {
				if !strings.Contains(string(raw), want) {
					t.Errorf("%s does not carry %q", f, want)
				}
			}
			ai := loadAI(t, path)
			if ai == nil || ai.Models == nil || ai.Models.Enabled == nil || *ai.Models.Enabled == provided || ai.External == nil || ai.External.Enabled != provided {
				t.Fatalf("%s: ai block not loaded as written: %+v", f, ai)
			}
			if ai.Models.Serve != AIServeAuto {
				t.Errorf("%s: serve loaded as %q, want auto (written out, so the routing is self-documenting)", f, ai.Models.Serve)
			}
			specs, err := ai.ResolvedCatalog()
			if err != nil {
				t.Fatalf("%s: catalog does not resolve: %v", f, err)
			}
			if len(specs) != 3 {
				t.Errorf("%s: catalog resolved to %d models", f, len(specs))
			}
		})
	}
}

// loadAI reads globalSettings.ai through LoadConfig when the file validates,
// else through the same viper+decode-hook path on the ai subtree alone (an
// example's placeholders may not pass full validation).
func loadAI(t *testing.T, path string) *AIConfig {
	t.Helper()
	if cfg, err := LoadConfig(path); err == nil {
		return cfg.GlobalSettings.AI
	}
	cfg, err := decodeConfigFile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return cfg.GlobalSettings.AI
}

// A catalog item written as an object loads as one.
func TestCatalogObjectEntriesLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(`globalSettings:
  adharContext: c
  defaultHost: h
  ai:
    models:
      default: fast
      catalog:
        - embedding
        - name: fast
          contextLength: 16384
    external: {enabled: true, provider: openrouter, model: openai/gpt-4o-mini}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := decodeConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ai := cfg.GlobalSettings.AI
	if ai == nil || len(ai.Models.Catalog) != 2 || ai.Models.Catalog[0].Ref != "embedding" || ai.Models.Catalog[1].Spec == nil || ai.Models.Catalog[1].Spec.ContextLength != 16384 {
		t.Fatalf("catalog not loaded: %+v", ai)
	}
	if !ai.ExternalEnabled() || ai.External.Provider != "openrouter" {
		t.Errorf("external not loaded: %+v", ai.External)
	}
	specs, err := ai.ResolvedCatalog()
	if err != nil || len(specs) != 2 {
		t.Fatalf("resolve: %v %v", specs, err)
	}
}

// The JSON schema describes exactly the Go structs: every field of the ai
// structs and of a model (platform/models.Spec) is in the schema, and the
// schema names nothing the structs would drop.
func TestAISchemaMatchesTheStructs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "config.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	get := func(m any, path ...string) map[string]any {
		cur := m
		for _, p := range path {
			cur = cur.(map[string]any)[p]
		}
		return cur.(map[string]any)
	}
	aiSchema := get(schema, "properties", "globalSettings", "properties", "ai")
	check := func(what string, typ reflect.Type, props map[string]any) {
		t.Helper()
		want := jsonFields(typ)
		var got []string
		for k := range props {
			got = append(got, k)
		}
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: schema has %v, struct has %v", what, got, want)
		}
	}
	check("ai", reflect.TypeOf(AIConfig{}), get(aiSchema, "properties"))
	check("ai.models", reflect.TypeOf(AIModelsConfig{}), get(aiSchema, "properties", "models", "properties"))
	check("ai.external", reflect.TypeOf(AIExternalConfig{}), get(aiSchema, "properties", "external", "properties"))
	model := get(schema, "definitions", "aiModel")
	check("aiModel", reflect.TypeOf(models.Spec{}), get(model, "properties"))
	check("aiModel.source", reflect.TypeOf(models.Source{}), get(model, "properties", "source", "properties"))
	check("aiModel.source.huggingface", reflect.TypeOf(models.HuggingFaceSource{}), get(model, "properties", "source", "properties", "huggingface", "properties"))
	check("aiModel.source.gguf", reflect.TypeOf(models.GGUFSource{}), get(model, "properties", "source", "properties", "gguf", "properties"))
	check("aiModel.resources", reflect.TypeOf(models.Resources{}), get(model, "properties", "resources", "properties"))
	check("aiModel.images", reflect.TypeOf(models.Images{}), get(model, "properties", "images", "properties"))
	check("aiModel.engineArgs", reflect.TypeOf(models.EngineArgs{}), get(model, "properties", "engineArgs", "properties"))
	// An item is a name OR an object.
	entry := get(schema, "definitions", "aiModelEntry")
	if one, _ := entry["oneOf"].([]any); len(one) != 2 {
		t.Error("aiModelEntry must be a string or an object")
	}
}

func jsonFields(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		tag := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if tag != "" && tag != "-" {
			out = append(out, tag)
		}
	}
	sort.Strings(out)
	return out
}

// decodeConfigFile is LoadConfig's read and decode, without validation.
func decodeConfigFile(path string) (*Config, error) {
	v := viper.New()
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		return nil, err
	}
	var cfg Config
	if err := v.Unmarshal(&cfg, configDecodeHooks()); err != nil {
		return nil, err
	}
	return &cfg, nil
}
