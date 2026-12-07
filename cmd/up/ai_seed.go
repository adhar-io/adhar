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
	"fmt"
	"os"
	"slices"
	"strings"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/cmd/ai"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
	"adhar-io/adhar/platform/modelcheck"
	"adhar-io/adhar/platform/models"
	pfactory "adhar-io/adhar/platform/providers"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// aiSettings is globalSettings.ai for one environment: the environment's
// resolved copy when it has one, else the file's.
func aiSettings(cfg *config.Config, envConfig *config.ResolvedEnvironmentConfig) *config.AIConfig {
	if envConfig != nil && envConfig.GlobalSettings != nil && envConfig.GlobalSettings.AI != nil {
		return envConfig.GlobalSettings.AI
	}
	if cfg != nil {
		return cfg.GlobalSettings.AI
	}
	return nil
}

// planAI decides this platform's AI posture (ai.PlanLLMSeed) and, when it
// serves models, resolves and checks the catalog against Hugging Face
// (modelcheck). A refusal is an error: a gated repository with no token, a
// repository or revision that does not exist, a model no models-pool node can
// hold — each would otherwise fail an hour later inside the cluster.
func planAI(ctx context.Context, aiCfg *config.AIConfig, providerType, clusterMode string, capacity func() (cpu, gpu *modelcheck.NodeCapacity), hub modelcheck.Hub, getenv func(string) string) (ai.SeedPlan, *v1alpha1.BuildCustomizationSpec, []string, error) {
	plan, err := ai.PlanLLMSeed(aiCfg, providerType, clusterMode, getenv)
	var warnings []string
	if err != nil {
		// A malformed external provider (a provider named with no key) is not
		// fatal: the platform comes up with that provider unkeyed, and — when
		// it serves models — answering from them.
		warnings = append(warnings, fmt.Sprintf("the external provider's credential was not staged: %v (run `adhar ai key set` later)", err))
		plan.Seed = nil
		if plan.ModelsEnabled {
			plan.Seed = &ai.LLMSeed{Provider: "local", Model: models.DefaultServedName}
		}
	}
	spec := &v1alpha1.BuildCustomizationSpec{
		AIConfigured:       true,
		AIModelsEnabled:    plan.ModelsEnabled,
		AIExternalDisabled: !plan.ExternalEnabled,
	}
	if plan.ModelsEnabled {
		spec.AIModelsServe = aiCfg.ResolvedServe()
	}
	warnings = append(warnings, plan.Notes...)
	if !plan.ModelsEnabled {
		return plan, spec, warnings, nil
	}

	entries, def := aiCfg.CatalogEntries()
	specs, err := models.Resolve(entries, def)
	if err != nil {
		return plan, nil, warnings, catalogError{fmt.Errorf("globalSettings.ai.models.catalog: %w", err)}
	}
	opt := modelcheck.Options{HFTokenPresent: strings.TrimSpace(getenv(modelcheck.HFTokenEnv)) != ""}
	if capacity != nil {
		opt.CPUNode, opt.GPUNode = capacity()
	}
	res, err := modelcheck.Check(ctx, hub, specs, opt)
	warnings = append(warnings, res.Warnings...)
	if err != nil {
		return plan, nil, warnings, catalogError{fmt.Errorf("globalSettings.ai.models.catalog: %w", err)}
	}

	// Record what the check computed for a model the catalog described itself
	// (a built-in name keeps following the binary's own measured values).
	entries = withComputedMemory(entries, res)
	if len(entries) > 0 {
		b, err := json.Marshal(entries)
		if err != nil {
			return plan, nil, warnings, err
		}
		spec.AIModelCatalog = string(b)
	}
	spec.AIModelDefault = def
	spec.AIServedModels = servedNames(res.Specs, def)
	return plan, spec, warnings, nil
}

// catalogError is a refused model catalog: fatal to `adhar up`, unlike a
// problem with the external provider's credential.
type catalogError struct{ error }

func (e catalogError) Unwrap() error { return e.error }

// withComputedMemory copies memory needs modelcheck computed into the object
// entries that left them empty.
func withComputedMemory(entries []models.Entry, res modelcheck.Result) []models.Entry {
	byName := map[string]models.Spec{}
	for _, s := range res.Specs {
		byName[s.Name] = s
	}
	out := make([]models.Entry, len(entries))
	for i, e := range entries {
		out[i] = e
		if e.Spec == nil || !res.Computed[e.Name()] {
			continue
		}
		s := *e.Spec
		checked := byName[e.Name()]
		if s.MinMemory == "" {
			s.MinMemory = checked.MinMemory
		}
		if s.MinGPUMemory == "" {
			s.MinGPUMemory = checked.MinGPUMemory
		}
		out[i] = models.SpecEntry(s)
	}
	return out
}

// servedNames is every name the catalog answers, local/default included.
func servedNames(specs []models.Spec, def string) []string {
	var out []string
	for _, s := range specs {
		out = append(out, s.ServedNames...)
	}
	if len(specs) > 0 && !slices.Contains(out, models.DefaultServedName) {
		out = append(out, models.DefaultServedName)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// withAISettings records the plan on the template data the stack is seeded
// with (and the AdharPlatform spec, so `adhar upgrade` renders the same).
func withAISettings(templateData *v1alpha1.BuildCustomizationSpec, s *v1alpha1.BuildCustomizationSpec) {
	if s == nil {
		return
	}
	templateData.AIConfigured = s.AIConfigured
	templateData.AIModelsEnabled = s.AIModelsEnabled
	templateData.AIExternalDisabled = s.AIExternalDisabled
	templateData.AIModelCatalog = s.AIModelCatalog
	templateData.AIModelDefault = s.AIModelDefault
	templateData.AIServedModels = s.AIServedModels
	templateData.AIModelsOnGPU = s.AIModelsOnGPU
	templateData.AIModelsServe = s.AIModelsServe
}

// modelsOnGPU is whether the platform's models run on GPU nodes, as the spec
// records it (AIModelsOnGPU): an explicit `placement: gpu` or `cpu` says so;
// `auto` is whatever the pool planner BUILT (pfactory.PlanModelPool) — a GPU
// pool only when it found GPU quota. With no pool built (Kind, `clusterMode:
// provided`, a skipped pool) auto is CPU: the platform cannot tell, and
// guessing GPU would send the console to a model that takes minutes a prompt.
func modelsOnGPU(aiCfg *config.AIConfig, pool pfactory.ModelPoolPlan) bool {
	switch aiCfg.ResolvedPlacement() {
	case config.AIPlacementGPU:
		return true
	case config.AIPlacementCPU:
		return false
	}
	return pool.Build && pool.GPU
}

// aiRoutingNote is what an operator is told about where interactive requests
// go when the platform's models run on CPU: nothing when they are on GPU (or
// serve: interactive was chosen, which says the operator knows), a line naming
// the external model otherwise, and a warning when there is no key to send
// them to — the console will then wait minutes for every answer.
func aiRoutingNote(spec *v1alpha1.BuildCustomizationSpec, plan ai.SeedPlan) string {
	if spec == nil || !spec.AIModelsEnabled || spec.AIModelsOnGPU || spec.AIModelsServeMode() == v1alpha1.AIServeInteractive {
		return ""
	}
	keyed := plan.Seed != nil && plan.Seed.APIKey != "" && plan.Seed.Provider != "local"
	switch {
	case spec.AIInteractiveExternalWhenKeyed() && keyed:
		return ""
	case spec.AIInteractiveExternalWhenKeyed():
		return "the models run on a CPU node and this `adhar up` was given no external key (ADHAR_AI_LLM_API_KEY): until one is set the console and the agents answer from local/default, " +
			"which takes minutes to read a long prompt on CPU — `adhar ai key set` moves them to the external model, with local/default as the fallback"
	}
	return "the models run on a CPU node and the external provider is disabled (globalSettings.ai.external.enabled: false): " +
		"the console and the agents answer from local/default, which takes minutes to read a long prompt on CPU"
}

// modelNodeCapacities are the models-pool node shapes the capacity check
// compares against: the machine types the configuration NAMES
// (globalSettings.ai.models.machineType / gpuMachineType), read from the
// providers' models-pool tables (providers.ModelNodeCapacity). With no type
// named, the pool's own planner (providers.PlanModelPool) sizes the node to the
// catalog and fails the preflight itself when nothing fits, so the check here
// leaves that side alone rather than second-guessing it.
//
// Under `placement: auto` this still refuses a catalog the NAMED types cannot
// hold: naming a machine that is too small is a configuration error, not a
// quota shortfall. A catalog the platform's DEFAULT CPU node cannot hold, with
// no GPU quota, is the pool planner's to decide — it SKIPS the pool (models off
// for the bring-up) rather than fail (providers.PlanModelPoolWithin).
func modelNodeCapacities(envConfig *config.ResolvedEnvironmentConfig, aiCfg *config.AIConfig) (cpu, gpu *modelcheck.NodeCapacity) {
	if envConfig == nil || aiCfg == nil || aiCfg.Models == nil {
		return nil, nil
	}
	prov := envConfig.ResolvedProvider
	shape := func(machine string) *modelcheck.NodeCapacity {
		machine = strings.TrimSpace(machine)
		if machine == "" {
			return nil
		}
		mem, gpus, gpuMem := pfactory.ModelNodeCapacity(prov, machine)
		if mem == 0 && gpus == 0 {
			return nil // unknown type: no check rather than a guess
		}
		return &modelcheck.NodeCapacity{MachineType: machine, MemoryBytes: int64(mem) << 30, GPUs: gpus, GPUMemoryBytes: int64(gpuMem) << 30}
	}
	cpu = shape(aiCfg.Models.MachineType)
	if cpu != nil && cpu.GPUs > 0 {
		cpu = nil
	}
	gpu = shape(aiCfg.Models.GPUMachineType)
	if gpu != nil && gpu.GPUs == 0 {
		gpu = nil
	}
	return cpu, gpu
}

// preflightedAI remembers the environments whose catalog preflightAIModels
// already checked against Hugging Face, so the bootstrap does not ask twice.
var preflightedAI = map[*config.ResolvedEnvironmentConfig]bool{}

// preflightAIModels checks the environment's model catalog BEFORE anything is
// provisioned: a gated model with no token, a repository or revision that does
// not exist, or a model no models-pool node can hold stops `adhar up` with
// nothing built. Memory needs it computes for a model the configuration
// describes itself are written back into that entry, so the node pool's
// planner sizes the pool for them and the bootstrap records them.
func preflightAIModels(ctx context.Context, cfg *config.Config, envConfig *config.ResolvedEnvironmentConfig) error {
	token := strings.TrimSpace(os.Getenv(modelcheck.HFTokenEnv))
	return preflightAIModelsWith(ctx, cfg, envConfig, modelcheck.NewHTTPHub(token), os.Getenv)
}

func preflightAIModelsWith(ctx context.Context, cfg *config.Config, envConfig *config.ResolvedEnvironmentConfig, hub modelcheck.Hub, getenv func(string) string) error {
	aiCfg := aiSettings(cfg, envConfig)
	prov := ""
	if envConfig != nil {
		prov = envConfig.ResolvedProvider
	}
	mode, _ := pfactory.EnvironmentClusterMode(envConfig)
	if !aiCfg.ModelsEnabled(prov, mode) {
		return nil
	}
	entries, def := aiCfg.CatalogEntries()
	specs, err := models.Resolve(entries, def)
	if err != nil {
		return fmt.Errorf("globalSettings.ai.models.catalog: %w", err)
	}
	cpu, gpu := modelNodeCapacities(envConfig, aiCfg)
	res, err := modelcheck.Check(ctx, hub, specs,
		modelcheck.Options{HFTokenPresent: strings.TrimSpace(getenv(modelcheck.HFTokenEnv)) != "", CPUNode: cpu, GPUNode: gpu})
	for _, w := range res.Warnings {
		logger.Warnf("Adhar AI: %s", w)
	}
	if err != nil {
		return fmt.Errorf("globalSettings.ai.models.catalog: %w", err)
	}
	if aiCfg != nil && aiCfg.Models != nil && len(aiCfg.Models.Catalog) > 0 {
		aiCfg.Models.Catalog = withComputedMemory(aiCfg.Models.Catalog, res)
	}
	preflightedAI[envConfig] = true
	return nil
}

// ensureAILLMSeedSecret stages the LLM credential for the OpenBao bootstrap Job.
//
// WHY THIS IS A SECRET AND NOT A DIRECT WRITE. OpenBao is a stack package; at this
// point in the bring-up it does not exist yet, so there is nowhere to write the value
// to. The staged Secret is picked up by the OpenBao bootstrap Job
// (security/openbao/manifests/bootstrap.yaml), which re-runs on every sync and
// imports it into secret/adhar-ai/llm — after which the adhar-ai-llm ExternalSecret
// projects it and agentgateway is keyed. The end result is that
//
//	ADHAR_AI_LLM_API_KEY=… adhar up -f config.yaml --env production
//
// produces a fully AI-enabled platform with no follow-up command, which is what the
// operator expected the first time.
//
// With models on, an entry is staged even with no key (a keyless `local` one,
// see ai.PlanLLMSeed): the ExternalSecret that carries PRIMARY_MODEL reads a
// path that only exists once something writes it.
//
// The value never reaches Git: it goes from the operator's environment into one
// Secret in one cluster. It is not logged, and the Secret carries a label marking it
// as platform-managed so it is visible to whoever audits the namespace.
func ensureAILLMSeedSecret(ctx context.Context, kubeClient client.Client, plan ai.SeedPlan) error {
	if plan.Seed == nil {
		// Nothing to stage. The AI stack installs unkeyed and the platform is
		// unaffected, so this is a normal outcome and not worth a warning.
		return nil
	}
	if err := upsertSeedSecret(ctx, kubeClient, ai.SeedSecretName, plan.Seed.Fields(),
		"staged LLM credential; imported into OpenBao by the openbao-bootstrap Job"); err != nil {
		return err
	}
	// Not at INFO. It reports the KV SLOT rather than the provider the operator
	// named — an OpenRouter key stages as "provider=openai", because OpenRouter is
	// the OpenAI-compatible slot — which reads like the wrong provider was picked.
	// `adhar ai key status` answers the question properly, on demand.
	logger.Debugf("Adhar AI credential staged: %s (imported into OpenBao once it initialises)", plan.Seed.Describe())
	return nil
}

// HFSeedSecretName is the cluster-only Secret `adhar up` stages the Hugging
// Face token in; the OpenBao bootstrap Job imports it into secret/huggingface,
// and the ExternalSecret adhar-hf-token projects it for model downloads.
const HFSeedSecretName = "adhar-hf-token-seed"

// ensureHFTokenSeedSecret stages ADHAR_HF_TOKEN when the platform serves
// models. An EMPTY token is staged too: the adhar-hf-token ExternalSecret
// reads a path that must exist, and the model pods mount the key optional, so
// an empty token is exactly "no token" to every downloader.
func ensureHFTokenSeedSecret(ctx context.Context, kubeClient client.Client, modelsEnabled bool, getenv func(string) string) error {
	if !modelsEnabled {
		return nil
	}
	token := strings.TrimSpace(getenv(modelcheck.HFTokenEnv))
	return upsertSeedSecret(ctx, kubeClient, HFSeedSecretName, map[string]string{models.HFTokenKey: token},
		"staged Hugging Face token; imported into OpenBao secret/huggingface by the openbao-bootstrap Job")
}

func upsertSeedSecret(ctx context.Context, kubeClient client.Client, name string, fields map[string]string, purpose string) error {
	data := map[string][]byte{}
	for k, v := range fields {
		data[k] = []byte(v)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: globals.AdharSystemNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "adhar-cli",
				"adhar.io/component":           "ai",
			},
			Annotations: map[string]string{"adhar.io/purpose": purpose},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	existing := &corev1.Secret{}
	err := kubeClient.Get(ctx, client.ObjectKeyFromObject(secret), existing)
	switch {
	case err == nil:
		existing.Data = secret.Data
		existing.Labels = secret.ObjectMeta.Labels
		existing.Annotations = secret.ObjectMeta.Annotations
		if uerr := kubeClient.Update(ctx, existing); uerr != nil {
			return fmt.Errorf("updating %s: %w", name, uerr)
		}
	default:
		if cerr := kubeClient.Create(ctx, secret); cerr != nil {
			return fmt.Errorf("creating %s: %w", name, cerr)
		}
	}
	return nil
}

// stageAI is the bootstrap's AI step: plan, record on the template data, stage
// the credentials. A malformed external provider is not fatal (the AI stack
// installs unkeyed); a refused model catalog IS, because it is a statement
// about what this platform will run and it would not run.
func stageAI(ctx context.Context, kubeClient client.Client, cfg *config.Config, envConfig *config.ResolvedEnvironmentConfig, providerType string, pool pfactory.ModelPoolPlan, templateData *v1alpha1.BuildCustomizationSpec) error {
	aiCfg := aiSettings(cfg, envConfig)
	getenv := os.Getenv
	capacity := func() (*modelcheck.NodeCapacity, *modelcheck.NodeCapacity) {
		return modelNodeCapacities(envConfig, aiCfg)
	}
	// The catalog was checked against Hugging Face before provisioning
	// (preflightAIModels); asking again would only repeat its warnings.
	var hub modelcheck.Hub = modelcheck.NewHTTPHub(strings.TrimSpace(getenv(modelcheck.HFTokenEnv)))
	if preflightedAI[envConfig] {
		hub = nil
	}
	clusterMode, _ := pfactory.EnvironmentClusterMode(envConfig)
	plan, spec, warnings, err := planAI(ctx, aiCfg, providerType, clusterMode, capacity, hub, getenv)
	for _, w := range warnings {
		logger.Warnf("Adhar AI: %s", w)
	}
	if err != nil {
		var ce catalogError
		if errors.As(err, &ce) {
			return err
		}
		logger.Warnf("Adhar AI credential not staged: %v (the AI stack installs unkeyed; run `adhar ai key set` later)", err)
		return nil
	}
	if spec != nil && spec.AIModelsEnabled {
		spec.AIModelsOnGPU = modelsOnGPU(aiCfg, pool)
	}
	if note := aiRoutingNote(spec, plan); note != "" {
		logger.Warnf("Adhar AI: %s", note)
	}
	withAISettings(templateData, spec)
	if err := ensureAILLMSeedSecret(ctx, kubeClient, plan); err != nil {
		logger.Warnf("Adhar AI credential not staged: %v (run `adhar ai key set` later)", err)
	}
	if err := ensureHFTokenSeedSecret(ctx, kubeClient, plan.ModelsEnabled, getenv); err != nil {
		logger.Warnf("Hugging Face token not staged: %v (run `adhar ai key set --provider huggingface` later)", err)
	}
	return nil
}
