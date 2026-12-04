package models

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestEntryIsANameOrAnObject(t *testing.T) {
	src := `
- qwen4
- name: fast
  contextLength: 16384
- name: coder
  servedNames: [local/coder]
  source:
    gguf: {repo: a/b-GGUF, file: m.gguf, revision: 0123456789abcdef0123456789abcdef01234567}
`
	var fromYAML []Entry
	if err := yaml.Unmarshal([]byte(src), &fromYAML); err != nil {
		t.Fatal(err)
	}
	var fromJSON []Entry
	if err := json.Unmarshal([]byte(`["qwen4",{"name":"fast","contextLength":16384},{"name":"coder","servedNames":["local/coder"],"source":{"gguf":{"repo":"a/b-GGUF","file":"m.gguf","revision":"0123456789abcdef0123456789abcdef01234567"}}}]`), &fromJSON); err != nil {
		t.Fatal(err)
	}
	// viper hands mapstructure lower-cased keys in map[string]any.
	var fromHook []Entry
	for _, raw := range []any{
		"qwen4",
		map[string]any{"name": "fast", "contextlength": 16384},
		map[string]any{"name": "coder", "servednames": []any{"local/coder"}, "source": map[string]any{"gguf": map[string]any{"repo": "a/b-GGUF", "file": "m.gguf", "revision": "0123456789abcdef0123456789abcdef01234567"}}},
	} {
		v, err := EntryDecodeHook(reflect.TypeOf(raw), reflect.TypeOf(Entry{}), raw)
		if err != nil {
			t.Fatal(err)
		}
		fromHook = append(fromHook, v.(Entry))
	}
	for name, got := range map[string][]Entry{"yaml": fromYAML, "json": fromJSON, "mapstructure": fromHook} {
		if len(got) != 3 || got[0].Ref != "qwen4" || got[0].Spec != nil {
			t.Fatalf("%s: a bare name did not decode as a name: %+v", name, got)
		}
		if got[1].Spec == nil || got[1].Spec.ContextLength != 16384 || got[2].Spec == nil || got[2].Spec.Source.GGUF == nil {
			t.Fatalf("%s: an object did not decode as a spec: %+v %+v", name, got[1].Spec, got[2].Spec)
		}
	}
	if _, err := EntryDecodeHook(reflect.TypeOf(map[string]any{}), reflect.TypeOf(Entry{}), map[string]any{"name": "x", "bogus": 1}); err == nil {
		t.Error("an unknown field in a catalog entry was accepted (a typo would silently do nothing)")
	}
}

func TestResolve(t *testing.T) {
	specs, err := Resolve(nil, "")
	if err != nil || len(specs) != 3 || specs[0].Name != "qwen4" {
		t.Fatalf("no catalog must mean the built-in catalog: %v %v", specs, err)
	}
	specs, err = Resolve([]Entry{NameEntry("qwen4"), SpecEntry(Spec{Name: "fast", ContextLength: 16384}), NameEntry("kimi")}, "qwen4")
	if err != nil {
		t.Fatal(err)
	}
	if specs[1].ContextLength != 16384 || specs[1].Source.GGUF == nil || specs[1].ServedNames[0] != "local/fast" {
		t.Errorf("an override must change only what it names: %+v", specs[1])
	}
	if specs[2].Name != "kimi" || !specs[2].TrustRemoteCode {
		t.Errorf("a preset by bare name must be the preset: %+v", specs[2])
	}
	ok := Spec{Name: "coder", Source: Source{GGUF: &GGUFSource{Repo: "a/b", File: "m.gguf", Revision: strings.Repeat("a", 40)}}}
	if specs, err := Resolve([]Entry{NameEntry("qwen4"), SpecEntry(ok)}, ""); err != nil || specs[1].Engine != EngineAuto || specs[1].ServedNames[0] != "local/coder" || specs[1].Task != TaskChat {
		t.Errorf("a new model gets engine auto, task chat and local/<name>: %+v %v", specs, err)
	}
	for name, c := range map[string]struct {
		entries []Entry
		def     string
		want    string
	}{
		"unknown bare name":     {[]Entry{NameEntry("qwen9")}, "", "not a built-in"},
		"listed twice":          {[]Entry{NameEntry("fast"), NameEntry("fast")}, "", "listed twice"},
		"unknown default":       {[]Entry{NameEntry("fast")}, "qwen4", "not in the catalog"},
		"embedding default":     {[]Entry{NameEntry("fast"), NameEntry("embedding")}, "embedding", "must be a chat model"},
		"no chat model":         {[]Entry{NameEntry("embedding")}, "", "no chat model"},
		"duplicate served name": {[]Entry{NameEntry("fast"), SpecEntry(Spec{Name: "fast2", ServedNames: []string{"local/fast"}, Source: ok.Source})}, "", "claimed by both"},
		"local/default listed":  {[]Entry{SpecEntry(Spec{Name: "x", ServedNames: []string{"local/default"}, Source: ok.Source})}, "", "given to the default model"},
		"missing source":        {[]Entry{SpecEntry(Spec{Name: "x"})}, "", "source needs"},
		"unpinned revision":     {[]Entry{SpecEntry(Spec{Name: "x", Source: Source{GGUF: &GGUFSource{Repo: "a/b", File: "m.gguf", Revision: "main"}}})}, "", "commit SHA"},
		"not local/":            {[]Entry{SpecEntry(Spec{Name: "x", ServedNames: []string{"gpt-4o"}, Source: ok.Source})}, "", "must start with local/"},
		"vllm without hf":       {[]Entry{SpecEntry(Spec{Name: "x", Engine: EngineVLLM, Source: ok.Source})}, "", "engine vllm needs"},
		"path traversal":        {[]Entry{SpecEntry(Spec{Name: "x", Source: Source{GGUF: &GGUFSource{Repo: "a/b", File: "../m.gguf", Revision: strings.Repeat("a", 40)}}})}, "", "relative path"},
		"engine arg denied":     {[]Entry{SpecEntry(Spec{Name: "fast", EngineArgs: &EngineArgs{LlamaCpp: []string{"--port=1"}}})}, "", "cannot be overridden"},
	} {
		if _, err := Resolve(c.entries, c.def); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want an error containing %q, got %v", name, c.want, err)
		}
	}
}

// engineArgs is an escape hatch, never a way round the platform's own flags.
// Mutation-tested: dropping any entry from deniedEngineFlags, or the
// metacharacter check, fails this.
func TestEngineArgsDenylist(t *testing.T) {
	for _, flag := range deniedEngineFlags {
		for _, form := range []string{flag, flag + "=x"} {
			if err := ValidateEngineArgs([]string{form}); err == nil {
				t.Errorf("engineArgs %q was accepted", form)
			}
		}
	}
	for _, must := range []string{"--host", "--port", "--api-key", "--served-model-name", "--alias", "--trust-remote-code", "--tensor-parallel-size", "--model"} {
		if !slices.Contains(deniedEngineFlags, must) {
			t.Errorf("%s is not denied", must)
		}
	}
	for _, bad := range []string{"--x;id", "--x=`id`", "--x=$(id)", "--x|id", "--x&", "--x>f", "--x<f", "a\nb", `a\b`} {
		if err := ValidateEngineArgs([]string{bad}); err == nil {
			t.Errorf("engineArgs %q with a shell metacharacter was accepted", bad)
		}
	}
	for _, good := range []string{`--speculative-config={"method":"mtp","num_speculative_tokens":3}`, "--enable-prefix-caching", "--cache-reuse", "256", "--hostname-like-but-not-host"} {
		if err := ValidateEngineArgs([]string{good}); err != nil {
			t.Errorf("engineArgs %q was refused: %v", good, err)
		}
	}
}

// trustRemoteCode runs code from the model repository: it must be off unless a
// model says otherwise, and only the presets that REQUIRE it may say so.
// Mutation-tested (merge OR-ing it on, a preset gaining it, Resolve defaulting
// it for new models).
func TestTrustRemoteCodeIsOffUnlessRequired(t *testing.T) {
	requires := map[string]bool{"kimi": true}
	for _, s := range append(Builtin(), Presets()...) {
		if s.TrustRemoteCode != requires[s.Name] {
			t.Errorf("%s trustRemoteCode = %v", s.Name, s.TrustRemoteCode)
		}
	}
	src := Source{GGUF: &GGUFSource{Repo: "a/b", File: "m.gguf", Revision: strings.Repeat("a", 40)}}
	specs, err := Resolve([]Entry{SpecEntry(Spec{Name: "custom", Source: src}), SpecEntry(Spec{Name: "kimi", ContextLength: 8192}), SpecEntry(Spec{Name: "fast", ContextLength: 8192})}, "custom")
	if err != nil {
		t.Fatal(err)
	}
	if specs[0].TrustRemoteCode || !specs[1].TrustRemoteCode || specs[2].TrustRemoteCode {
		t.Errorf("trustRemoteCode after resolve: custom=%v kimi=%v fast=%v", specs[0].TrustRemoteCode, specs[1].TrustRemoteCode, specs[2].TrustRemoteCode)
	}
	out, _ := RenderXRs(specs[:1], "custom")
	if strings.Contains(string(out), "trustRemoteCode") {
		t.Error("a model that does not trust remote code renders the field anyway")
	}
}

// measured is what the pinned weights weigh (Hugging Face API, 2026-12-05):
// safetensors (one format) for vLLM, the GGUF (all shards) for llama.cpp.
var measured = map[string]struct{ hf, gguf int64 }{
	"qwen4":      {60_170_000_000, 32_900_000_000},
	"fast":       {9_320_000_000, 3_030_000_000},
	"embedding":  {1_190_000_000, 640_000_000},
	"llama":      {16_060_556_376, 4_920_739_200},
	"deepseek":   {16_381_516_796, 5_027_785_216},
	"deepseek-v": {166_886_535_336, 155_095_241_120},
	"kimi":       {595_177_988_208, 583_710_875_520},
	"mistral":    {15_726_730_568, 8_239_067_840},
	"gemma":      {51_612_009_916, 14_618_145_824},
	"gpt-oss":    {13_761_316_904, 12_109_566_624},
	"phi":        {29_319_042_992, 8_890_306_112},
}

// need is platform/modelcheck's rule: weights × 1.2 + 1 GiB + 1 GiB per 32k
// tokens of context.
func need(weights int64, ctx int) int64 {
	return int64(math.Ceil(float64(weights)*1.2)) + 1<<30 + int64(math.Ceil(float64(ctx)/32768))<<30
}

// A model whose declared floor is below its weights is placed on a node it
// cannot load on (the pool is sized from these numbers) and dies at load.
// Mutation-tested: qwen4 back at minGPUMemory 48Gi fails this.
func TestMemoryFloorsCoverTheWeights(t *testing.T) {
	for _, s := range append(Builtin(), Presets()...) {
		m, ok := measured[s.Name]
		if !ok {
			t.Errorf("%s has no measured weights here; add them (HF API) with the pin", s.Name)
			continue
		}
		for _, c := range []struct {
			field, q string
			bytes    int64
		}{{"minMemory", s.MinMemory, m.gguf}, {"minGPUMemory", s.MinGPUMemory, m.hf}} {
			q, err := resource.ParseQuantity(c.q)
			if err != nil {
				t.Errorf("%s %s %q: %v", s.Name, c.field, c.q, err)
				continue
			}
			if want := need(c.bytes, s.ContextLength); q.Value() < want {
				t.Errorf("%s %s = %s, below weights × 1.2 + KV = %.1f GiB", s.Name, c.field, c.q, float64(want)/(1<<30))
			}
		}
	}
}

func TestEveryKnownModelValidates(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range append(Builtin(), Presets()...) {
		if seen[s.Name] {
			t.Errorf("%s is defined twice", s.Name)
		}
		seen[s.Name] = true
		if err := s.Validate(); err != nil {
			t.Error(err)
		}
		if s.License == "" || s.Source.GGUF == nil {
			t.Errorf("%s needs a license and a GGUF source", s.Name)
		}
	}
	for _, n := range DefaultCatalogNames {
		if _, ok := Lookup(n); !ok {
			t.Errorf("default catalog names %s, which is not built in", n)
		}
	}
}

func TestRenderGivesTheDefaultLocalDefault(t *testing.T) {
	out, err := RenderXRs(Builtin(), "fast")
	if err != nil {
		t.Fatal(err)
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var d map[string]any
		if dec.Decode(&d) != nil {
			break
		}
		docs = append(docs, d)
	}
	if len(docs) != 3 {
		t.Fatalf("rendered %d documents", len(docs))
	}
	for _, d := range docs {
		meta := d["metadata"].(map[string]any)
		params := d["spec"].(map[string]any)["parameters"].(map[string]any)
		served := params["servedNames"].([]any)
		hasDefault := slices.Contains(served, any(DefaultServedName))
		if hasDefault != (meta["name"] == "fast") {
			t.Errorf("%s servedNames %v", meta["name"], served)
		}
		if _, ok := params["name"]; ok {
			t.Errorf("%s: name leaked into spec.parameters", meta["name"])
		}
		if meta["namespace"] != Namespace {
			t.Errorf("%s namespace %v", meta["name"], meta["namespace"])
		}
	}
}
