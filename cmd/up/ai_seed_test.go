/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package up

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"adhar-io/adhar/cmd/ai"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/modelcheck"
	"adhar-io/adhar/platform/models"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type offlineHub struct{}

func (offlineHub) Repo(context.Context, string, string) (modelcheck.RepoInfo, error) {
	return modelcheck.RepoInfo{}, errors.New("no route to host")
}

type gatedHub struct{}

func (gatedHub) Repo(context.Context, string, string) (modelcheck.RepoInfo, error) {
	return modelcheck.RepoInfo{Gated: true, Files: map[string]int64{"model.safetensors": 16 << 30}}, nil
}

func envOf(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

const pin = "0123456789abcdef0123456789abcdef01234567"

func llamaLike() models.Entry {
	return models.SpecEntry(models.Spec{
		// Not a preset name: an object with a preset's name would MERGE onto it.
		Name: "gated-custom", Task: models.TaskChat, ServedNames: []string{"local/gated-custom"},
		Source: models.Source{HuggingFace: &models.HuggingFaceSource{Repo: "meta/llama", Revision: pin}},
	})
}

// `adhar up` records the AI posture on the platform spec the stack is seeded
// with: a cloud with nothing configured serves the built-in catalog, offline
// included (a built-in catalog never fails for want of a network).
func TestPlanAIRecordsTheCatalog(t *testing.T) {
	ctx := context.Background()
	plan, spec, warnings, err := planAI(ctx, nil, "aws", "", nil, offlineHub{}, envOf())
	if err != nil {
		t.Fatalf("offline built-in catalog refused: %v", err)
	}
	if !spec.AIConfigured || !spec.AIModelsEnabled || !spec.AIExternalDisabled || spec.AIModelCatalog != "" {
		t.Errorf("spec %+v", spec)
	}
	if len(warnings) == 0 {
		t.Error("offline must warn")
	}
	if plan.Seed == nil || plan.Seed.Provider != "local" {
		t.Error("models on must stage a keyless local entry")
	}
	for _, want := range []string{"local/default", "local/fast", "local/embedding", "local/qwen4"} {
		if !strings.Contains(strings.Join(spec.AIServedModels, ","), want) {
			t.Errorf("served %v lacks %s", spec.AIServedModels, want)
		}
	}
	// Kind: nothing recorded beyond "models off, external on" (today).
	_, spec, _, err = planAI(ctx, nil, "kind", "", nil, offlineHub{}, envOf())
	if err != nil || spec.AIModelsEnabled || spec.AIExternalDisabled {
		t.Errorf("kind: %+v %v", spec, err)
	}
	// A provided cluster records models OFF, so the stack does not deploy
	// Model XRs whose pods would wait forever for a models node.
	_, spec, _, err = planAI(ctx, nil, "aws", "provided", nil, offlineHub{}, envOf())
	if err != nil || spec.AIModelsEnabled {
		t.Errorf("provided: models must be recorded off: %+v %v", spec, err)
	}
}

// A gated model with no token is FATAL to `adhar up`, naming ADHAR_HF_TOKEN;
// with the token it is recorded, its computed memory with it.
func TestPlanAIRefusesAGatedModelWithoutAToken(t *testing.T) {
	ctx := context.Background()
	aiCfg := &config.AIConfig{Models: &config.AIModelsConfig{Catalog: []models.Entry{llamaLike()}}}
	_, _, _, err := planAI(ctx, aiCfg, "gcp", "", nil, gatedHub{}, envOf())
	var ce catalogError
	if err == nil || !errors.As(err, &ce) || !strings.Contains(err.Error(), "ADHAR_HF_TOKEN") {
		t.Fatalf("want a fatal catalog refusal naming ADHAR_HF_TOKEN, got %v", err)
	}
	_, spec, _, err := planAI(ctx, aiCfg, "gcp", "", nil, gatedHub{}, envOf("ADHAR_HF_TOKEN", "hf_x"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []models.Entry
	if err := json.Unmarshal([]byte(spec.AIModelCatalog), &entries); err != nil || len(entries) != 1 || entries[0].Spec.MinGPUMemory != "21Gi" {
		t.Errorf("recorded catalog %s (%v)", spec.AIModelCatalog, err)
	}
	if strings.Contains(spec.AIModelCatalog, "hf_x") {
		t.Fatal("the token reached the recorded catalog")
	}
}

// A model too big for the models pool is fatal, naming gpuMachineType.
func TestPlanAIRefusesAModelTooBigForThePool(t *testing.T) {
	big := models.Spec{Name: "kimi", Task: models.TaskChat, ServedNames: []string{"local/kimi"}, MinGPUMemory: "600Gi",
		Source: models.Source{HuggingFace: &models.HuggingFaceSource{Repo: "moonshot/kimi", Revision: pin}}}
	aiCfg := &config.AIConfig{Models: &config.AIModelsConfig{Catalog: []models.Entry{models.SpecEntry(big)}}}
	capacity := func() (*modelcheck.NodeCapacity, *modelcheck.NodeCapacity) {
		return nil, &modelcheck.NodeCapacity{MachineType: "g6e.xlarge", GPUs: 1, GPUMemoryBytes: 48 << 30}
	}
	_, _, _, err := planAI(context.Background(), aiCfg, "aws", "", capacity, offlineHub{}, envOf())
	var ce catalogError
	if err == nil || !errors.As(err, &ce) || !strings.Contains(err.Error(), "gpuMachineType") {
		t.Fatalf("want a fatal capacity refusal naming gpuMachineType, got %v", err)
	}
}

// A malformed external provider is NOT fatal and does not cost the platform
// its models.
func TestPlanAIKeepsModelsWhenTheExternalSeedFails(t *testing.T) {
	plan, spec, warnings, err := planAI(context.Background(), nil, "aws", "", nil, offlineHub{}, envOf("ADHAR_AI_LLM_PROVIDER", "anthropic"))
	if err != nil {
		t.Fatalf("a provider with no key must not fail adhar up: %v", err)
	}
	if spec == nil || !spec.AIModelsEnabled || plan.Seed == nil || plan.Seed.Provider != "local" {
		t.Errorf("models lost: %+v %+v", spec, plan.Seed)
	}
	if !strings.Contains(strings.Join(warnings, " "), "not staged") {
		t.Errorf("no warning: %v", warnings)
	}
}

// The Hugging Face token is staged (possibly empty) only on a platform that
// serves models, and the LLM seed carries what the plan says.
func TestStagingTheAICredentials(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	if err := ensureHFTokenSeedSecret(ctx, c, false, envOf("ADHAR_HF_TOKEN", "hf_x")); err != nil {
		t.Fatal(err)
	}
	s := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: globals.AdharSystemNamespace, Name: HFSeedSecretName}, s); err == nil {
		t.Error("staged an HF token on a platform without models")
	}
	if err := ensureHFTokenSeedSecret(ctx, c, true, envOf()); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: globals.AdharSystemNamespace, Name: HFSeedSecretName}, s); err != nil {
		t.Fatalf("models on must stage the (empty) token so the ExternalSecret has a path: %v", err)
	}
	if v, ok := s.Data[models.HFTokenKey]; !ok || len(v) != 0 {
		t.Errorf("token %q", v)
	}
	if err := ensureAILLMSeedSecret(ctx, c, ai.SeedPlan{Seed: &ai.LLMSeed{Provider: "local", Model: "local/default"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: globals.AdharSystemNamespace, Name: ai.SeedSecretName}, s); err != nil || string(s.Data["MODEL"]) != "local/default" {
		t.Errorf("seed %v %v", s.Data["MODEL"], err)
	}
}

// Before anything is provisioned: a gated model with no token stops `adhar up`
// (naming ADHAR_HF_TOKEN); a model larger than the NAMED gpuMachineType stops
// it (naming the setting); and memory the check computes is written back into
// the configuration the pool planner reads.
func TestPreflightAIModelsRunsBeforeProvisioning(t *testing.T) {
	ctx := context.Background()
	env := func(ai *config.AIConfig) *config.ResolvedEnvironmentConfig {
		return &config.ResolvedEnvironmentConfig{ResolvedProvider: "aws", GlobalSettings: &config.GlobalSettings{AI: ai}}
	}
	gated := env(&config.AIConfig{Models: &config.AIModelsConfig{Catalog: []models.Entry{llamaLike()}}})
	if err := preflightAIModelsWith(ctx, nil, gated, gatedHub{}, envOf()); err == nil || !strings.Contains(err.Error(), "ADHAR_HF_TOKEN") {
		t.Fatalf("a gated model without a token must stop adhar up: %v", err)
	}
	if err := preflightAIModelsWith(ctx, nil, gated, gatedHub{}, envOf("ADHAR_HF_TOKEN", "hf_x")); err != nil {
		t.Fatal(err)
	}
	if got := gated.GlobalSettings.AI.Models.Catalog[0].Spec.MinGPUMemory; got != "21Gi" {
		t.Errorf("computed memory not written back for the pool planner: %q", got)
	}
	if !preflightedAI[gated] {
		t.Error("the bootstrap would ask Hugging Face again")
	}

	big := models.Spec{Name: "kimi", Task: models.TaskChat, ServedNames: []string{"local/kimi"}, MinGPUMemory: "600Gi",
		Source: models.Source{HuggingFace: &models.HuggingFaceSource{Repo: "moonshot/kimi", Revision: pin}}}
	one := env(&config.AIConfig{Models: &config.AIModelsConfig{GPUMachineType: "p5.4xlarge", Catalog: []models.Entry{models.SpecEntry(big)}}})
	if err := preflightAIModelsWith(ctx, nil, one, offlineHub{}, envOf()); err == nil || !strings.Contains(err.Error(), "gpuMachineType") || !strings.Contains(err.Error(), "p5.4xlarge") {
		t.Fatalf("600Gi on one H100 must be refused naming gpuMachineType: %v", err)
	}
	eight := env(&config.AIConfig{Models: &config.AIModelsConfig{GPUMachineType: "p5.48xlarge", Catalog: []models.Entry{models.SpecEntry(big)}}})
	if err := preflightAIModelsWith(ctx, nil, eight, offlineHub{}, envOf()); err != nil {
		t.Errorf("600Gi fits 8 x 80Gi: %v", err)
	}
	// Models off: nothing is checked.
	off := false
	if err := preflightAIModelsWith(ctx, nil, env(&config.AIConfig{Models: &config.AIModelsConfig{Enabled: &off, Catalog: []models.Entry{llamaLike()}}}), gatedHub{}, envOf()); err != nil {
		t.Errorf("models off: %v", err)
	}
}
