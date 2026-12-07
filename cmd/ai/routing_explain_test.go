/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package ai

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// Placement-aware routing, explained: `adhar ai key status`, `adhar ai status`
// and `adhar ai models list` say where an interactive request goes and WHY —
// on a CPU models pool the console and the agents use the keyed external
// model, local/default is their fallback, and background work stays local.

const ext = "openai/gpt-4o-mini"

func TestTheCLIReadsWhereTheModelsRun(t *testing.T) {
	t.Parallel()
	p := &platform{ns: "adhar-system", clients: fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: llmSecret, Namespace: "adhar-system"},
		Data: map[string][]byte{
			"MODEL": []byte(ext), "PRIMARY_MODEL": []byte(ext), "SECONDARY_MODEL": []byte("local/default"),
			"FAST_MODEL": []byte(ext), "EMBEDDING_MODEL": []byte("local/embedding"),
			"MODELS_ENABLED": []byte("true"), "EXTERNAL_ENABLED": []byte("true"),
			"MODELS_PLACEMENT": []byte("cpu"), "MODELS_SERVE": []byte("auto"),
			"OPENAI_API_KEY": []byte("sk-not-read-back"),
		},
	})}
	cfg, err := p.readLLMConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Placement != "cpu" || cfg.Serve != "auto" || cfg.FastModel != ext {
		t.Fatalf("not read: %+v", cfg)
	}
}

func TestTheCLIExplainsTheRouting(t *testing.T) {
	t.Parallel()
	keyedCPU := llmConfig{Posture: true, ModelsEnabled: true, ExternalEnabled: true, Keyed: true, Provider: "openai", Model: ext,
		PrimaryModel: ext, SecondaryModel: "local/default", FastModel: ext, EmbeddingModel: "local/embedding", Placement: "cpu", Serve: "auto"}
	keyedGPU := llmConfig{Posture: true, ModelsEnabled: true, ExternalEnabled: true, Keyed: true, Provider: "openai", Model: ext,
		PrimaryModel: "local/default", SecondaryModel: ext, FastModel: "local/fast", EmbeddingModel: "local/embedding", Placement: "gpu", Serve: "auto"}
	unkeyedCPU := llmConfig{Posture: true, ModelsEnabled: true, ExternalEnabled: true, Provider: "local", Model: "local/default",
		PrimaryModel: "local/default", SecondaryModel: "local/fast", FastModel: "local/fast", EmbeddingModel: "local/embedding", Placement: "cpu", Serve: "auto"}
	extOffCPU := unkeyedCPU
	extOffCPU.ExternalEnabled = false
	interactiveCPU := keyedGPU
	interactiveCPU.Placement, interactiveCPU.Serve = "cpu", "interactive"
	backgroundGPU := keyedCPU
	backgroundGPU.Placement, backgroundGPU.Serve = "gpu", "background"
	legacy := keyedGPU
	legacy.Placement, legacy.Serve = "", ""

	for _, c := range []struct {
		name                     string
		cfg                      llmConfig
		primary, secondary, fast string
		why, routing             string
	}{
		{"CPU keyed (the GCP cluster)", keyedCPU, ext, "local/default", ext, "CPU node",
			"CPU models pool · interactive → openai/gpt-4o-mini (fallback local/default) · background → local"},
		{"GPU keyed", keyedGPU, "local/default", ext, "local/fast", "GPU nodes",
			"GPU models pool · interactive → local/default (fallback openai/gpt-4o-mini) · background → local"},
		{"CPU, external enabled, no key", unkeyedCPU, "local/default", "local/fast", "local/fast", "adhar ai key set", "CPU models pool"},
		{"CPU, external disabled", extOffCPU, "local/default", "local/fast", "local/fast", "external provider is disabled", "CPU models pool"},
		{"CPU, serve: interactive", interactiveCPU, "local/default", ext, "local/fast", "serve: interactive", "CPU models pool · interactive → local/default"},
		{"GPU, serve: background", backgroundGPU, ext, "local/default", ext, "serve: background", "GPU models pool · interactive → openai/gpt-4o-mini"},
		{"rendered before placement-aware routing", legacy, "local/default", ext, "local/fast", "serves its own models", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := explainPosture(&c.cfg)
			if p.Primary != c.primary || p.Secondary != c.secondary || p.Fast != c.fast {
				t.Errorf("primary %q secondary %q fast %q, want %q / %q / %q", p.Primary, p.Secondary, p.Fast, c.primary, c.secondary, c.fast)
			}
			if !strings.Contains(p.PrimaryWhy, c.why) {
				t.Errorf("the primary's reason %q does not say %q", p.PrimaryWhy, c.why)
			}
			if (c.routing == "") != (p.Routing == "") || !strings.HasPrefix(p.Routing, c.routing) {
				t.Errorf("routing %q, want %q", p.Routing, c.routing)
			}
			if p.Background != "local/embedding" || !strings.Contains(p.BackgroundWhy, "k8sgpt") {
				t.Errorf("background %q (%s): background work must be named as local", p.Background, p.BackgroundWhy)
			}
		})
	}
	// When the external model is primary, the secondary is explained as the
	// platform's own model — not as "the external provider".
	p := explainPosture(&keyedCPU)
	if !strings.Contains(p.SecondaryWhy, "platform's own default model") || !strings.Contains(p.FastWhy, "external model") {
		t.Errorf("secondary %q / fast %q", p.SecondaryWhy, p.FastWhy)
	}
}
