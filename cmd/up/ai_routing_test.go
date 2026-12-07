/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package up

import (
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/cmd/ai"
	"adhar-io/adhar/platform/config"
	pfactory "adhar-io/adhar/platform/providers"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Placement-aware routing: `adhar up` records on the AdharPlatform spec
// whether the models pool it built is GPU (AIModelsOnGPU) and what
// globalSettings.ai.models.serve asked for (AIModelsServe), so the stack —
// and every later `adhar upgrade`, which renders from that spec — sends
// interactive requests to the external model on a CPU pool.

func aiWith(placement, serve string, external *config.AIExternalConfig) *config.AIConfig {
	return &config.AIConfig{Models: &config.AIModelsConfig{Placement: placement, Serve: serve}, External: external}
}

func TestModelsOnGPUFollowsThePlacementAndThePlan(t *testing.T) {
	gpuPool := pfactory.ModelPoolPlan{Build: true, GPU: true}
	cpuPool := pfactory.ModelPoolPlan{Build: true}
	noPool := pfactory.ModelPoolPlan{}
	for _, c := range []struct {
		placement string
		pool      pfactory.ModelPoolPlan
		want      bool
	}{
		{"gpu", gpuPool, true},
		{"gpu", noPool, true}, // a provided cluster told it has GPUs
		{"cpu", cpuPool, false},
		{"cpu", gpuPool, false}, // explicit wins
		{"auto", gpuPool, true},
		{"", gpuPool, true},
		{"auto", cpuPool, false},
		{"", cpuPool, false},
		{"auto", noPool, false}, // Kind / provided / skipped: unknown = CPU
		{"auto", pfactory.ModelPoolPlan{Build: false, GPU: true}, false}, // a GPU plan never built is not a GPU pool
	} {
		if got := modelsOnGPU(aiWith(c.placement, "", nil), c.pool); got != c.want {
			t.Errorf("placement %q, pool %+v: onGPU = %v, want %v", c.placement, c.pool, got, c.want)
		}
	}
	if modelsOnGPU(nil, cpuPool) || !modelsOnGPU(nil, gpuPool) {
		t.Error("no ai block is placement auto")
	}
}

// stageAI records both on the template data the stack is seeded with, end to
// end from the environment's configuration and the pool plan.
func TestStageAIRecordsThePoolAndServe(t *testing.T) {
	t.Setenv("ADHAR_AI_LLM_API_KEY", "")
	t.Setenv("ADHAR_AI_LLM_PROVIDER", "")
	t.Setenv("ADHAR_HF_TOKEN", "")
	for _, c := range []struct {
		name      string
		placement string
		serve     string
		pool      pfactory.ModelPoolPlan
		models    bool
		wantGPU   bool
		wantServe string
	}{
		{"auto on a GPU pool", "auto", "", pfactory.ModelPoolPlan{Build: true, GPU: true}, true, true, "auto"},
		{"auto on a CPU pool", "auto", "", pfactory.ModelPoolPlan{Build: true}, true, false, "auto"},
		{"explicit gpu, serve background", "gpu", "background", pfactory.ModelPoolPlan{Build: true, GPU: true}, true, true, "background"},
		{"cpu, serve interactive", "cpu", "Interactive", pfactory.ModelPoolPlan{Build: true}, true, false, "interactive"},
		{"models off records nothing", "gpu", "background", pfactory.ModelPoolPlan{}, false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			enabled := c.models
			aiCfg := &config.AIConfig{Models: &config.AIModelsConfig{Enabled: &enabled, Placement: c.placement, Serve: c.serve},
				External: &config.AIExternalConfig{Enabled: true, Provider: "openrouter", Model: "openai/gpt-4o-mini"}}
			env := &config.ResolvedEnvironmentConfig{Name: "prod", ResolvedProvider: "gcp", GlobalSettings: &config.GlobalSettings{AI: aiCfg}}
			preflightedAI[env] = true // offline: the catalog was "already checked"
			defer delete(preflightedAI, env)
			var data v1alpha1.BuildCustomizationSpec
			if err := stageAI(context.Background(), fake.NewClientBuilder().Build(), nil, env, "gcp", c.pool, &data); err != nil {
				t.Fatal(err)
			}
			if data.AIModelsEnabled != c.models || data.AIModelsOnGPU != c.wantGPU || data.AIModelsServe != c.wantServe {
				t.Errorf("recorded models=%v onGPU=%v serve=%q, want %v %v %q", data.AIModelsEnabled, data.AIModelsOnGPU, data.AIModelsServe, c.models, c.wantGPU, c.wantServe)
			}
		})
	}
}

// withAISettings carries every AI field onto the template data — a field it
// drops is a field `adhar upgrade` never sees.
func TestWithAISettingsCarriesTheRouting(t *testing.T) {
	var data v1alpha1.BuildCustomizationSpec
	withAISettings(&data, &v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true, AIModelsOnGPU: true, AIModelsServe: "background"})
	if !data.AIModelsOnGPU || data.AIModelsServe != "background" {
		t.Errorf("not carried: %+v", data)
	}
}

// The operator hears about a CPU pool exactly when it matters: no key to send
// interactive requests to, or the external provider off. Silent on GPU, when
// keyed, and with serve: interactive (a choice made knowingly).
func TestTheRoutingNoteSpeaksOnlyWhenTheConsoleWillBeSlow(t *testing.T) {
	cpu := &v1alpha1.BuildCustomizationSpec{AIModelsEnabled: true}
	gpu := &v1alpha1.BuildCustomizationSpec{AIModelsEnabled: true, AIModelsOnGPU: true}
	cpuExtOff := &v1alpha1.BuildCustomizationSpec{AIModelsEnabled: true, AIExternalDisabled: true}
	cpuInteractive := &v1alpha1.BuildCustomizationSpec{AIModelsEnabled: true, AIModelsServe: "interactive"}
	keyed := ai.SeedPlan{Seed: &ai.LLMSeed{Provider: "openai", Model: "openai/gpt-4o-mini", APIKey: "k"}}
	unkeyed := ai.SeedPlan{Seed: &ai.LLMSeed{Provider: "local", Model: "local/default"}}
	for _, c := range []struct {
		name string
		spec *v1alpha1.BuildCustomizationSpec
		plan ai.SeedPlan
		want string // "" = silent
	}{
		{"gpu", gpu, unkeyed, ""},
		{"cpu keyed", cpu, keyed, ""},
		{"cpu interactive", cpuInteractive, unkeyed, ""},
		{"models off", &v1alpha1.BuildCustomizationSpec{}, unkeyed, ""},
		{"cpu unkeyed", cpu, unkeyed, "adhar ai key set"},
		{"cpu external off", cpuExtOff, keyed, "external.enabled: false"},
	} {
		got := aiRoutingNote(c.spec, c.plan)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: note %q, want one containing %q", c.name, got, c.want)
		}
	}
}

// The spec and the configuration spell serve the same way.
func TestServeValuesMatchTheConfig(t *testing.T) {
	if v1alpha1.AIServeAuto != config.AIServeAuto || v1alpha1.AIServeInteractive != config.AIServeInteractive || v1alpha1.AIServeBackground != config.AIServeBackground {
		t.Error("v1alpha1.AIServe* and config.AIServe* disagree")
	}
}
