/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package ai

import (
	"fmt"
	"os"
	"strings"

	"adhar-io/adhar/platform/config"
)

// Seeding the LLM credential at bring-up time.
//
// `adhar ai key set` writes straight into OpenBao, which only works once OpenBao is
// running — i.e. well after `adhar up` returns. That left a gap the operator had to
// close by hand on every fresh cluster, and forgetting it is indistinguishable from
// a broken AI stack: the packages come up, the ExternalSecret reports Degraded, and
// nothing says why.
//
// So `adhar up` stages the credential as a cluster-only Secret and the OpenBao
// bootstrap Job — which re-runs on every sync, is idempotent, and already holds the
// root token — imports it into the KV store the moment OpenBao is initialised.
// Nothing about this path touches Git: the value goes from the operator's
// environment into one Secret in one cluster.
//
// The KEY is read from the environment only. Not a flag (argv is world-readable in
// `ps` and lands in shell history), not a config field (that is Git), and not a
// file.

// SeedSecretName is the cluster-only Secret `adhar up` writes and the OpenBao
// bootstrap Job imports. It is namespaced to the platform namespace.
const SeedSecretName = "adhar-ai-llm-seed"

// LLMSeed is the non-secret shape of a staged credential, plus the key itself.
type LLMSeed struct {
	// Provider is the KV `PROVIDER` value the gateway keys off ("claude",
	// "openai", "openai-compatible", "local").
	Provider string
	Model    string
	Endpoint string
	// APIKey is empty for `local`, which needs no credential.
	APIKey string
	// Which slots the key belongs in. A provider fills one or the other; the
	// gateway reads a different Secret key per backend, so putting it in the wrong
	// slot leaves the backend unkeyed and 401ing.
	SetAnthropic bool
	SetOpenAI    bool
}

// Fields renders the seed as the Secret data the OpenBao bootstrap Job imports.
// The layout mirrors what hack/seed-adhar-ai-llm.sh and `adhar ai key set` write,
// so all three paths produce the same KV entry.
func (s LLMSeed) Fields() map[string]string {
	out := map[string]string{
		"PROVIDER": s.Provider,
		"MODEL":    s.Model,
		"ENDPOINT": s.Endpoint,
	}
	// Every property the ExternalSecret lists must EXIST, even empty: an absent
	// property fails the whole ExternalSecret rather than one key.
	out["API_KEY"] = ""
	out["ANTHROPIC_API_KEY"] = ""
	out["OPENAI_API_KEY"] = ""
	if s.SetAnthropic {
		out["API_KEY"] = s.APIKey
		out["ANTHROPIC_API_KEY"] = s.APIKey
	}
	if s.SetOpenAI {
		out["OPENAI_API_KEY"] = s.APIKey
	}
	out["BUDGET_PER_USER_DAILY_TOKENS"] = "2000000"
	out["BUDGET_PER_OP_MAX_TOOL_CALLS"] = "40"
	return out
}

// LLMSeedFromEnvironment builds a seed from the environment, or returns nil when the
// operator supplied nothing — which is a supported, silent outcome: the AI stack
// installs unkeyed and the platform is unaffected.
//
//	ADHAR_AI_LLM_API_KEY   the provider key (required unless the provider is `local`)
//	ADHAR_AI_LLM_PROVIDER  anthropic | openai | openrouter | openai-compatible | local
//	ADHAR_AI_LLM_MODEL     model id; a per-provider default is used when absent
//	ADHAR_AI_LLM_ENDPOINT  base URL, for openai-compatible / self-hosted
func LLMSeedFromEnvironment() (*LLMSeed, error) {
	return seedFrom(llmEnv(os.Getenv), false)
}

// llmEnvironment is the four ADHAR_AI_LLM_* variables, trimmed.
type llmEnvironment struct{ key, provider, model, endpoint string }

func llmEnv(getenv func(string) string) llmEnvironment {
	return llmEnvironment{
		key:      strings.TrimSpace(getenv("ADHAR_AI_LLM_API_KEY")),
		provider: strings.TrimSpace(getenv("ADHAR_AI_LLM_PROVIDER")),
		model:    strings.TrimSpace(getenv("ADHAR_AI_LLM_MODEL")),
		endpoint: strings.TrimSpace(getenv("ADHAR_AI_LLM_ENDPOINT")),
	}
}

// seedFrom builds a seed from resolved values. keyMayFollow is true when the
// configuration enabled the provider: a missing key is then not an error —
// the provider and model are staged and `adhar ai key set` adds the key —
// whereas a provider named only in the environment with no key is a mistake.
func seedFrom(e llmEnvironment, keyMayFollow bool) (*LLMSeed, error) {
	key, provider, model, endpoint := e.key, e.provider, e.model, e.endpoint

	// "Nothing supplied" means exactly that: no key AND no provider. If the
	// operator named a provider, they meant to key the platform, and a missing key
	// is a mistake worth reporting — silently installing unkeyed is how someone
	// ends up staring at a Degraded ExternalSecret wondering what they did wrong.
	if key == "" && provider == "" {
		return nil, nil
	}
	if provider == "" {
		// A key with no provider named: infer from the key's own prefix rather than
		// defaulting to anthropic and 401ing against the wrong backend. OpenRouter
		// and Anthropic keys are unambiguous; anything else is OpenAI-shaped.
		switch {
		case strings.HasPrefix(key, "sk-or-"):
			provider = "openrouter"
		case strings.HasPrefix(key, "sk-ant-"):
			provider = "anthropic"
		default:
			provider = "openai"
		}
	}

	prof, err := profileFor(provider, model, endpoint)
	if err != nil {
		return nil, err
	}
	if prof.needsKey && key == "" && !keyMayFollow {
		return nil, fmt.Errorf("ADHAR_AI_LLM_PROVIDER=%s needs ADHAR_AI_LLM_API_KEY", provider)
	}
	return &LLMSeed{
		Provider:     prof.kvProvider,
		Model:        prof.model,
		Endpoint:     prof.endpoint,
		APIKey:       key,
		SetAnthropic: prof.setAnthropic,
		SetOpenAI:    prof.setOpenAI,
	}, nil
}

// Describe reports what was staged, without the key. Used in bring-up output, so it
// must never be able to print a credential.
func (s LLMSeed) Describe() string {
	slots := []string{}
	if s.SetAnthropic {
		slots = append(slots, "anthropic")
	}
	if s.SetOpenAI {
		slots = append(slots, "openai")
	}
	if len(slots) == 0 {
		slots = append(slots, "none (adhar-controlplane inference)")
	}
	return fmt.Sprintf("provider=%s model=%s slots=[%s]", s.Provider, s.Model, strings.Join(slots, ", "))
}

// SeedPlan is what `adhar up` does about AI for one platform: whether it serves
// its own models, whether the external provider is on, and what (if anything)
// it stages for the OpenBao bootstrap Job to import.
type SeedPlan struct {
	// Seed is the staged entry; nil stages nothing.
	Seed *LLMSeed
	// ModelsEnabled and ExternalEnabled are recorded on the platform spec and
	// rendered into the AI packages at seed time.
	ModelsEnabled   bool
	ExternalEnabled bool
	// Notes are for the bring-up output. They never contain the key.
	Notes []string
}

// PlanLLMSeed decides the AI posture of a platform from globalSettings.ai and the
// ADHAR_AI_LLM_* environment. providerType is the environment's provider
// ("kind", "aws", …).
//
// WHETHER THE EXTERNAL PROVIDER IS ON:
//
//	globalSettings.ai.external present    → its `enabled`, whatever the environment says
//	absent, ADHAR_AI_LLM_API_KEY/_PROVIDER → on (how every platform was keyed before
//	                                          globalSettings.ai existed; nothing to migrate)
//	absent, nothing in the environment     → on when models are OFF (today's behaviour:
//	                                          unkeyed until `adhar ai key set`), off when
//	                                          models are on (the platform's own models
//	                                          answer; unknown model names route to
//	                                          local/default)
//
// PROVIDER, MODEL AND ENDPOINT: the configuration wins over ADHAR_AI_LLM_*, field
// by field. The configuration is the reviewed, declared intent of this platform;
// an environment variable is whatever the operator's shell last exported. A
// field the configuration leaves empty falls back to the environment, then to
// the provider's default. The KEY is never configuration: environment only.
//
// WHAT IS STAGED: with the external provider on and a provider known, that
// provider (with the key when one is given — `adhar ai key set` adds it later
// otherwise). With models on and nothing external, a keyless `local` entry: the
// adhar-ai-llm ExternalSecret reads a path that only exists once something
// writes it, and without it no Secret carries PRIMARY_MODEL.
func PlanLLMSeed(aiCfg *config.AIConfig, providerType, clusterMode string, getenv func(string) string) (SeedPlan, error) {
	e := llmEnv(getenv)
	envSupplied := e.key != "" || e.provider != ""
	plan := SeedPlan{ModelsEnabled: aiCfg.ModelsEnabled(providerType, clusterMode)}
	explicit := aiCfg != nil && aiCfg.External != nil

	switch {
	case explicit:
		plan.ExternalEnabled = aiCfg.External.Enabled
	case envSupplied:
		plan.ExternalEnabled = true
		if plan.ModelsEnabled {
			plan.Notes = append(plan.Notes, "ADHAR_AI_LLM_API_KEY keys the external provider: the SECONDARY model when the models run on GPU, the console's and the agents' model (with local/default as the fallback) when they run on CPU — see globalSettings.ai.models.serve (declare globalSettings.ai.external to state this in configuration)")
		}
	default:
		plan.ExternalEnabled = !plan.ModelsEnabled
	}

	localSeed := func() *LLMSeed {
		return &LLMSeed{Provider: "local", Model: "local/default"}
	}

	if !plan.ExternalEnabled {
		if envSupplied {
			plan.Notes = append(plan.Notes, "ADHAR_AI_LLM_* is set but globalSettings.ai.external.enabled is false: the key is NOT staged")
		}
		if plan.ModelsEnabled {
			plan.Seed = localSeed()
		}
		return plan, nil
	}

	resolved := e
	keyMayFollow := false
	if explicit {
		x := aiCfg.External
		resolved.provider = firstNonBlank(x.Provider, e.provider)
		resolved.model = firstNonBlank(x.Model, e.model)
		resolved.endpoint = firstNonBlank(x.Endpoint, e.endpoint)
		keyMayFollow = true
	}
	seed, err := seedFrom(resolved, keyMayFollow)
	if err != nil {
		return plan, err
	}
	if seed != nil && seed.APIKey == "" && seed.Provider != "local" {
		plan.Notes = append(plan.Notes, fmt.Sprintf("the external provider (%s) is enabled but ADHAR_AI_LLM_API_KEY is not set: run `adhar ai key set --provider %s` once the platform is up", seed.Provider, resolved.provider))
	}
	if seed == nil {
		if explicit {
			plan.Notes = append(plan.Notes, "globalSettings.ai.external.enabled is true but names no provider and no key is set: run `adhar ai key set` once the platform is up")
		}
		if plan.ModelsEnabled {
			seed = localSeed()
		}
	}
	plan.Seed = seed
	return plan, nil
}

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
