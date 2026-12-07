package config

import (
	"fmt"
	"strings"

	"adhar-io/adhar/platform/models"
)

// Model hosting (globalSettings.ai). The platform serves its own models on a
// cloud — on a dedicated `models` node pool, GPU when the account has GPU
// quota, else a high-memory CPU node — and an external provider stays
// available as a SECONDARY option that configuration turns on. The external
// API KEY is never configuration (that is Git): it comes from
// ADHAR_AI_LLM_API_KEY or `adhar ai key set`. What a model IS (its fields,
// the built-in catalog, the presets, the validation) belongs to
// platform/models; this file only resolves the configuration onto it.

// Model placements.
const (
	AIPlacementAuto = "auto"
	AIPlacementGPU  = "gpu"
	AIPlacementCPU  = "cpu"
)

// What the platform's own models serve (globalSettings.ai.models.serve) when
// an external model is keyed. A model on a CPU node reads a prompt at tens of
// tokens a second, so a console or agent prompt of a few thousand tokens waits
// minutes for its first token (GCP n2-highmem-8, 2026-12-07); the background
// work — k8sgpt, embeddings, the knowledge reindex — does not mind.
//
//	auto         GPU pool: every request local; CPU pool: interactive requests
//	             (console, agent runtime, query rewrite and rerank) go to the
//	             keyed external model, local/default is their fallback, and
//	             background requests stay local.
//	interactive  every request local, even on a CPU pool.
//	background   interactive requests go to the keyed external model, even on
//	             a GPU pool.
//
// With no external model keyed (or the external provider disabled) every
// request is local whatever this says: there is nowhere else to send it.
const (
	AIServeAuto        = "auto"
	AIServeInteractive = "interactive"
	AIServeBackground  = "background"
)

// ResolvedServe is globalSettings.ai.models.serve: auto (the default),
// interactive or background. An unknown value resolves to auto here;
// ValidateAIConfig refuses it.
func (a *AIConfig) ResolvedServe() string {
	if a == nil || a.Models == nil {
		return AIServeAuto
	}
	switch s := strings.ToLower(strings.TrimSpace(a.Models.Serve)); s {
	case AIServeInteractive, AIServeBackground:
		return s
	default:
		return AIServeAuto
	}
}

// DefaultAIModelNodes is the models pool size when globalSettings.ai.models.nodes
// is unset.
const DefaultAIModelNodes = 1

// External providers globalSettings.ai.external.provider accepts.
var aiExternalProviders = map[string]bool{"anthropic": true, "openai": true, "openrouter": true, "openai-compatible": true}

// ModelsEnabled reports whether the platform serves its own models on a
// cluster of the given provider type and cluster mode. Unset means ON
// everywhere except two places: Kind, where a laptop has no room for a 35B
// model and the external key (when one is given) is the AI, as it always was;
// and `clusterMode: provided`, where the nodes are not the platform's — it
// builds no models pool there, so serving would need the operator to label
// and taint a node first, and a default that only works after a manual step
// is not a default. An explicit `enabled` wins either way. A nil receiver is
// the unset case.
func (a *AIConfig) ModelsEnabled(provider, clusterMode string) bool {
	if a != nil && a.Models != nil && a.Models.Enabled != nil {
		return *a.Models.Enabled
	}
	if strings.EqualFold(strings.TrimSpace(clusterMode), clusterModeProvided) {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(provider), "kind")
}

// ResolvedPlacement is the models pool's placement: auto (the default), gpu or
// cpu. An unknown value resolves to auto here; ValidateAIConfig refuses it.
func (a *AIConfig) ResolvedPlacement() string {
	if a == nil || a.Models == nil {
		return AIPlacementAuto
	}
	switch p := strings.ToLower(strings.TrimSpace(a.Models.Placement)); p {
	case AIPlacementGPU, AIPlacementCPU:
		return p
	default:
		return AIPlacementAuto
	}
}

// ResolvedNodes is the models pool size, DefaultAIModelNodes when unset.
func (a *AIConfig) ResolvedNodes() int {
	if a == nil || a.Models == nil || a.Models.Nodes <= 0 {
		return DefaultAIModelNodes
	}
	return a.Models.Nodes
}

// CatalogEntries is the configured catalog (nil = the built-in one) and the
// configured default ("" = models.DefaultModel when listed, else the first
// chat model).
func (a *AIConfig) CatalogEntries() ([]models.Entry, string) {
	if a == nil || a.Models == nil {
		return nil, ""
	}
	return a.Models.Catalog, strings.TrimSpace(a.Models.Default)
}

// ResolvedCatalog is the catalog as validated model specs: every bare name
// resolved to its built-in entry or preset, every override merged, every new
// model checked (platform/models.Resolve). No catalog means the built-in one.
func (a *AIConfig) ResolvedCatalog() ([]models.Spec, error) {
	entries, def := a.CatalogEntries()
	return models.Resolve(entries, def)
}

// ExternalEnabled reports whether configuration turns the external provider on.
func (a *AIConfig) ExternalEnabled() bool {
	return a != nil && a.External != nil && a.External.Enabled
}

// ValidateAIConfig checks globalSettings.ai. Nil is valid (every default). The
// catalog is checked only when models are not explicitly disabled: a disabled
// catalog deploys nothing, so an entry that would not resolve harms nobody.
func ValidateAIConfig(a *AIConfig) []batchSettingError {
	if a == nil {
		return nil
	}
	var out []batchSettingError
	if m := a.Models; m != nil {
		switch p := strings.ToLower(strings.TrimSpace(m.Placement)); p {
		case "", AIPlacementAuto, AIPlacementGPU, AIPlacementCPU:
		default:
			out = append(out, batchSettingError{"globalSettings.ai.models.placement", m.Placement,
				fmt.Sprintf("placement must be %s, %s or %s", AIPlacementAuto, AIPlacementGPU, AIPlacementCPU)})
		}
		switch s := strings.ToLower(strings.TrimSpace(m.Serve)); s {
		case "", AIServeAuto, AIServeInteractive:
		case AIServeBackground:
			// Sending interactive requests to an external model the
			// configuration itself turned off is a contradiction, not a
			// preference: say so rather than silently serving everything
			// locally. (No external block at all is fine — a key given by
			// ADHAR_AI_LLM_API_KEY turns the provider on.)
			if a.External != nil && !a.External.Enabled {
				out = append(out, batchSettingError{"globalSettings.ai.models.serve", m.Serve,
					"serve: background sends the console and the agents to the external model, but globalSettings.ai.external.enabled is false — enable it, or use serve: auto"})
			}
		default:
			out = append(out, batchSettingError{"globalSettings.ai.models.serve", m.Serve,
				fmt.Sprintf("serve must be %s, %s or %s", AIServeAuto, AIServeInteractive, AIServeBackground)})
		}
		if m.Nodes < 0 {
			out = append(out, batchSettingError{"globalSettings.ai.models.nodes", m.Nodes, "nodes must be 1 or more (0 or unset = 1)"})
		}
		if m.Enabled == nil || *m.Enabled {
			if _, err := a.ResolvedCatalog(); err != nil {
				out = append(out, batchSettingError{"globalSettings.ai.models.catalog", len(m.Catalog), err.Error()})
			}
		}
	}
	if e := a.External; e != nil {
		if p := strings.ToLower(strings.TrimSpace(e.Provider)); p != "" && !aiExternalProviders[p] {
			out = append(out, batchSettingError{"globalSettings.ai.external.provider", e.Provider,
				"provider must be anthropic, openai, openrouter or openai-compatible"})
		}
		if strings.EqualFold(strings.TrimSpace(e.Provider), "openai-compatible") && e.Enabled && strings.TrimSpace(e.Endpoint) == "" {
			out = append(out, batchSettingError{"globalSettings.ai.external.endpoint", e.Endpoint,
				"an openai-compatible provider needs an endpoint"})
		}
	}
	return out
}
