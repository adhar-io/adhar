/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package ai

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/modelcheck"
	"adhar-io/adhar/platform/models"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func plain(s string) string { return ansi.ReplaceAllString(s, "") }

func modelObj(name, ns, engine, ready string, served ...string) unstructured.Unstructured {
	var sv []interface{}
	for _, s := range served {
		sv = append(sv, s)
	}
	o := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Model",
		"metadata": map[string]interface{}{"name": name, "namespace": ns},
		"spec":     map[string]interface{}{"parameters": map[string]interface{}{"servedNames": sv, "engine": "auto"}},
		"status": map[string]interface{}{
			"engine":     engine,
			"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": ready, "message": "weights downloading"}},
		},
	}}
	return o
}

// `adhar ai models list`: served names, engine, node, status, endpoint, and the
// external model when the platform uses one.
func TestModelsListShowsServedEngineStatusEndpointAndExternal(t *testing.T) {
	rows := modelRows([]unstructured.Unstructured{
		modelObj("qwen4", "adhar-system", "vllm", "True", "local/qwen4", "local/default"),
		modelObj("fast", "adhar-system", "llamacpp", "False", "local/fast"),
		modelObj("coder", "shop-dev", "", "True", "local/coder"),
	})
	ext, ok := externalRow(&llmConfig{SecretPresent: true, Posture: true, ExternalEnabled: true, Keyed: true, Provider: "openai", Model: "openai/gpt-4o-mini"})
	if !ok {
		t.Fatal("a keyed, enabled external provider must be listed")
	}
	out := plain(renderModelRows(append(rows, ext), 400))
	for _, want := range []string{
		"local/qwen4, local/default", "vllm", "Ready",
		"local/fast", "llamacpp", "Pending · weights downloading",
		"shop-dev/coder", "http://model-coder.shop-dev:8000/v1",
		"http://model-qwen4.adhar-system:8000/v1",
		"external", "openai/gpt-4o-mini",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the list does not show %q:\n%s", want, out)
		}
	}
	// Engine falls back to the requested one before the composition reports.
	if rows[0].Namespace != "adhar-system" || rows[2].Engine != "auto" {
		t.Errorf("rows %+v", rows)
	}
	// The external model is not listed when configuration disabled it, nor
	// when it is a local name.
	if _, ok := externalRow(&llmConfig{SecretPresent: true, Posture: true, ExternalEnabled: false, Keyed: true, Model: "claude-x"}); ok {
		t.Error("a disabled external provider was listed")
	}
	if _, ok := externalRow(&llmConfig{SecretPresent: true, Posture: true, ExternalEnabled: true, Model: "local/default"}); ok {
		t.Error("a local model was listed as external")
	}
}

type fakeResolver string

func (f fakeResolver) LatestRevision(context.Context, string) (string, error) { return string(f), nil }

const sha = "0123456789abcdef0123456789abcdef01234567"

func TestModelsAddBuildsAPinnedValidModel(t *testing.T) {
	ctx := context.Background()
	// A built-in by name.
	s, err := buildModelSpec(ctx, "fast", addOptions{}, nil)
	if err != nil || s.Name != "fast" {
		t.Fatalf("built-in by name: %+v %v", s, err)
	}
	if _, err := buildModelSpec(ctx, "no-such", addOptions{}, nil); err == nil || !strings.Contains(err.Error(), "--hf") {
		t.Errorf("an unknown name with no source must say how to give one: %v", err)
	}
	// Any model: pinned to the current commit, defaults filled.
	s, err = buildModelSpec(ctx, "coder", addOptions{HF: "Qwen/Coder", GGUF: "c.gguf", GGUFRepo: "unsloth/Coder-GGUF", Task: "chat", Engine: "auto"}, fakeResolver(sha))
	if err != nil {
		t.Fatal(err)
	}
	if s.Source.HuggingFace.Revision != sha || s.Source.GGUF.Revision != sha || s.ServedNames[0] != "local/coder" {
		t.Errorf("spec %+v", s)
	}
	// --gguf alone needs a repository.
	if _, err := buildModelSpec(ctx, "x", addOptions{GGUF: "x.gguf"}, fakeResolver(sha)); err == nil {
		t.Error("--gguf with no repository was accepted")
	}
	// An explicit served name and task.
	s, err = buildModelSpec(ctx, "bge", addOptions{HF: "BAAI/bge-m3", Revision: sha, Task: "embedding", ServedNames: []string{"local/bge"}}, nil)
	if err != nil || s.Task != "embedding" || s.ServedNames[0] != "local/bge" {
		t.Errorf("%+v %v", s, err)
	}
	// Validation runs: a served name outside local/ is refused.
	if _, err := buildModelSpec(ctx, "bad", addOptions{HF: "a/b", Revision: sha, ServedNames: []string{"gpt-x"}}, nil); err == nil {
		t.Error("a served name outside local/ was accepted")
	}

	xr, err := modelXR(s, "adhar-system")
	if err != nil {
		t.Fatal(err)
	}
	params, _, _ := unstructured.NestedMap(xr.Object, "spec", "parameters")
	if _, has := params["name"]; has || params["task"] != "embedding" || xr.GetKind() != "Model" || xr.GetLabels()["adhar.io/model"] != "bge" {
		t.Errorf("XR %+v", xr.Object)
	}
}

func TestModelsRemoveRefusesTheCatalog(t *testing.T) {
	o := modelObj("qwen4", "adhar-system", "", "True")
	o.SetAnnotations(map[string]string{"argocd.argoproj.io/tracking-id": "adhar-models:platform.adhar.io/Model:adhar-system/qwen4"})
	if !catalogOwned(&o) {
		t.Error("a catalog Model (tracked by Argo CD) must not be removable here")
	}
	added := modelObj("coder", "adhar-system", "", "True")
	if catalogOwned(&added) {
		t.Error("a Model added with `adhar ai models add` must be removable")
	}
}

// The CLI names the PRIMARY model by default.
func TestTheCLIDefaultIsThePrimaryModel(t *testing.T) {
	for _, c := range []struct {
		cfg  *llmConfig
		want string
	}{
		{nil, "claude-opus-4-5-20251101"},
		{&llmConfig{Model: "gpt-4o"}, "gpt-4o"},
		{&llmConfig{Model: "claude-x", PrimaryModel: "local/default", ModelsEnabled: true}, "local/default"},
		{&llmConfig{Model: "claude-x", ModelsEnabled: true}, "local/default"},
		{&llmConfig{Model: "claude-x", PrimaryModel: "claude-x"}, "claude-x"},
		// PRIMARY_MODEL wins over every fallback.
		{&llmConfig{Model: "claude-x", PrimaryModel: "local/qwen4", ModelsEnabled: true}, "local/qwen4"},
	} {
		if got := c.cfg.defaultModel(); got != c.want {
			t.Errorf("%+v: default %q, want %q", c.cfg, got, c.want)
		}
	}
}

// `adhar ai key status` explains the contract's table.
func TestKeyStatusExplainsPrimaryAndSecondary(t *testing.T) {
	for _, c := range []struct {
		name               string
		cfg                llmConfig
		primary, secondary string
		why                string
	}{
		{"models on, external keyed", llmConfig{Posture: true, ModelsEnabled: true, ExternalEnabled: true, Keyed: true, Provider: "claude", Model: "claude-x", PrimaryModel: "local/default", SecondaryModel: "claude-x"}, "local/default", "claude-x", "external provider"},
		{"models on, external off", llmConfig{Posture: true, ModelsEnabled: true, PrimaryModel: "local/default", SecondaryModel: "local/fast"}, "local/default", "local/fast", "disabled"},
		{"models off, external keyed", llmConfig{Posture: true, ExternalEnabled: true, Keyed: true, Provider: "openai", Model: "gpt-4o", PrimaryModel: "gpt-4o"}, "gpt-4o", "", "nothing to fall back to"},
		{"models off, unkeyed", llmConfig{Posture: true, ExternalEnabled: true, Model: "claude-x", PrimaryModel: "claude-x"}, "", "", "no key"},
		{"before globalSettings.ai", llmConfig{Keyed: true, Model: "claude-x"}, "claude-x", "", "predates"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := explainPosture(&c.cfg)
			if p.Primary != c.primary || p.Secondary != c.secondary {
				t.Errorf("primary %q secondary %q, want %q / %q", p.Primary, p.Secondary, c.primary, c.secondary)
			}
			if !strings.Contains(p.PrimaryWhy+" "+p.SecondaryWhy, c.why) {
				t.Errorf("the explanation does not say %q: %+v", c.why, p)
			}
		})
	}
}

// `adhar ai status` reports model readiness from the Models.
func TestStatusReportsModelReadiness(t *testing.T) {
	if s, _ := modelReadiness(nil); s != "absent" {
		t.Errorf("no models: %s", s)
	}
	ready := modelRows([]unstructured.Unstructured{modelObj("qwen4", "adhar-system", "vllm", "True", "local/qwen4")})
	if s, d := modelReadiness(ready); s != "ready" || !strings.Contains(d, "1/1") {
		t.Errorf("%s %s", s, d)
	}
	mixed := modelRows([]unstructured.Unstructured{modelObj("qwen4", "adhar-system", "vllm", "True", "local/qwen4"), modelObj("fast", "adhar-system", "", "False", "local/fast")})
	if s, d := modelReadiness(mixed); s != "degraded" || !strings.Contains(d, "fast pending (weights downloading)") {
		t.Errorf("%s %s", s, d)
	}
}

// The capacity `models add` checks against comes from the models-pool nodes.
func TestModelsAddReadsTheModelsPoolCapacity(t *testing.T) {
	node := func(name string, gpus int64, gpuMiB string, mem string) corev1.Node {
		n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"adhar.io/node-pool": "models", "node.kubernetes.io/instance-type": name}}}
		n.Status.Allocatable = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(mem)}
		if gpus > 0 {
			n.Status.Allocatable["nvidia.com/gpu"] = *resource.NewQuantity(gpus, resource.DecimalSI)
			n.Labels["nvidia.com/gpu.memory"] = gpuMiB
		}
		return n
	}
	other := node("worker", 0, "", "512Gi")
	other.Labels["adhar.io/node-pool"] = "workers"
	cpu, gpu := clusterModelCapacity([]corev1.Node{node("r6i.2xlarge", 0, "", "64Gi"), node("g6e.xlarge", 1, "46068", "32Gi"), other})
	if cpu == nil || cpu.MachineType != "r6i.2xlarge" || cpu.MemoryBytes != 64<<30 {
		t.Errorf("cpu %+v", cpu)
	}
	if gpu == nil || gpu.GPUs != 1 || gpu.GPUMemoryBytes != 46068<<20 {
		t.Errorf("gpu %+v", gpu)
	}
}

// The precedence table of PlanLLMSeed.
func TestPlanLLMSeedPrecedence(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	on, off := true, false
	extOn := func(p, m string) *config.AIConfig {
		return &config.AIConfig{External: &config.AIExternalConfig{Enabled: true, Provider: p, Model: m}}
	}
	for _, c := range []struct {
		name                    string
		ai                      *config.AIConfig
		provider                string
		env                     func(string) string
		models, external        bool
		seedProvider, seedModel string // "" = no seed
		seedKeyed               bool
	}{
		{"cloud, nothing", nil, "aws", env(), true, false, "local", "local/default", false},
		{"kind, nothing (today)", nil, "kind", env(), false, true, "", "", false},
		{"kind, env key (today)", nil, "kind", env("ADHAR_AI_LLM_API_KEY", "sk-ant-x"), false, true, "claude", "claude-opus-4-5-20251101", true},
		{"cloud, env key, config silent: secondary", nil, "aws", env("ADHAR_AI_LLM_API_KEY", "sk-or-x"), true, true, "openai", "openai/gpt-4o-mini", true},
		{"config enables external, env key", extOn("openrouter", "openai/gpt-4o"), "gcp", env("ADHAR_AI_LLM_API_KEY", "sk-or-x", "ADHAR_AI_LLM_MODEL", "ignored"), true, true, "openai", "openai/gpt-4o", true},
		{"config provider wins over env provider", extOn("anthropic", ""), "gcp", env("ADHAR_AI_LLM_API_KEY", "k", "ADHAR_AI_LLM_PROVIDER", "openai", "ADHAR_AI_LLM_MODEL", "claude-y"), true, true, "claude", "claude-y", true},
		{"config enables external, no key yet", extOn("anthropic", ""), "aws", env(), true, true, "claude", "claude-opus-4-5-20251101", false},
		{"config disables external, env key ignored", &config.AIConfig{External: &config.AIExternalConfig{Enabled: false}}, "aws", env("ADHAR_AI_LLM_API_KEY", "sk-ant-x"), true, false, "local", "local/default", false},
		{"models off by config, nothing", &config.AIConfig{Models: &config.AIModelsConfig{Enabled: &off}}, "aws", env(), false, true, "", "", false},
		{"models on kind by config", &config.AIConfig{Models: &config.AIModelsConfig{Enabled: &on}}, "kind", env(), true, false, "local", "local/default", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan, err := PlanLLMSeed(c.ai, c.provider, "", c.env)
			if err != nil {
				t.Fatal(err)
			}
			if plan.ModelsEnabled != c.models || plan.ExternalEnabled != c.external {
				t.Errorf("models=%v external=%v, want %v/%v", plan.ModelsEnabled, plan.ExternalEnabled, c.models, c.external)
			}
			switch {
			case c.seedProvider == "" && plan.Seed != nil:
				t.Errorf("staged %+v, want nothing", plan.Seed.Describe())
			case c.seedProvider != "" && plan.Seed == nil:
				t.Errorf("staged nothing, want %s", c.seedProvider)
			case plan.Seed != nil:
				if plan.Seed.Provider != c.seedProvider || plan.Seed.Model != c.seedModel || (plan.Seed.APIKey != "") != c.seedKeyed {
					t.Errorf("staged %s keyed=%v, want provider=%s model=%s keyed=%v", plan.Seed.Describe(), plan.Seed.APIKey != "", c.seedProvider, c.seedModel, c.seedKeyed)
				}
			}
		})
	}
}

var _ = models.TaskChat
var _ modelcheck.RevisionResolver = fakeResolver("")
