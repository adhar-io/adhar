package up

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
	pfactory "adhar-io/adhar/platform/providers"
)

var skippedPlan = pfactory.ModelPoolPlan{Skipped: true, Summary: pfactory.SkippedForQuota,
	Short: []string{"GPU: no GPU quota — a2-ultragpu-1g: NVIDIA_A100_80GB_GPUS: 0 of 0 available",
		"CPU node n2-highmem-8 with the cluster: CPUS_ALL_REGIONS: need 20 vCPU, 12 available of 12 limit"}}

// A pool skipped for quota turns models OFF for the rest of `adhar up`: the AI
// plan the bootstrap records has no models (no adhar-models element, no
// local/* served), and the external provider becomes primary.
func TestASkippedPoolTurnsModelsOffInTheRecordedAIPlan(t *testing.T) {
	on := true
	cfg := &config.Config{GlobalSettings: config.GlobalSettingsConfig{AI: &config.AIConfig{
		Models:   &config.AIModelsConfig{Enabled: &on},
		External: &config.AIExternalConfig{Enabled: true, Provider: "anthropic"}}}}
	env := &config.ResolvedEnvironmentConfig{Name: "prod", ResolvedProvider: "gcp",
		GlobalSettings: &config.GlobalSettings{AI: cfg.GlobalSettings.AI}}

	_, before, _, err := planAI(context.Background(), aiSettings(cfg, env), "gcp", "compute", nil, offlineHub{}, envOf("ADHAR_AI_LLM_API_KEY", "k"))
	if err != nil || !before.AIModelsEnabled {
		t.Fatalf("before the skip models must be on: %+v %v", before, err)
	}
	pfactory.TurnModelsOffForBringUp(env)
	_, spec, _, err := planAI(context.Background(), aiSettings(cfg, env), "gcp", "compute", nil, offlineHub{}, envOf("ADHAR_AI_LLM_API_KEY", "k"))
	if err != nil {
		t.Fatal(err)
	}
	if spec.AIModelsEnabled || spec.AIExternalDisabled || len(spec.AIServedModels) != 0 || spec.AIModelCatalog != "" {
		t.Errorf("after the skip the recorded AI spec = %+v; want models off, external on", spec)
	}
	// And with no ai block at all, models off still means external primary.
	bare := &config.ResolvedEnvironmentConfig{Name: "prod", ResolvedProvider: "aws"}
	pfactory.TurnModelsOffForBringUp(bare)
	if _, spec, _, _ := planAI(context.Background(), aiSettings(&config.Config{}, bare), "aws", "compute", nil, offlineHub{}, envOf()); spec.AIModelsEnabled {
		t.Errorf("bare environment after skip: %+v", spec)
	}
}

// Under placement auto the catalog preflight checks capacity only against
// machine types the configuration NAMES (a too-small named type is a config
// error); with none named, sizing — and a skip — is the pool planner's.
func TestTheCatalogPreflightLeavesDefaultCapacityToTheAutoPlanner(t *testing.T) {
	env := &config.ResolvedEnvironmentConfig{ResolvedProvider: "gcp"}
	unnamed := &config.AIConfig{Models: &config.AIModelsConfig{Placement: "auto"}}
	if cpu, gpu := modelNodeCapacities(env, unnamed); cpu != nil || gpu != nil {
		t.Errorf("placement auto with no type named checked capacity: cpu=%+v gpu=%+v", cpu, gpu)
	}
}

func TestASkipIsWarnedThroughTheLoggerAndShownOnTheStage(t *testing.T) {
	var buf bytes.Buffer
	prev := logger.Output()
	logger.SetOutput(&buf)
	defer logger.SetOutput(prev)
	prevFile := configFile
	configFile = "config.gcp.yaml"
	defer func() { configFile = prevFile }()

	env := &config.ResolvedEnvironmentConfig{ResolvedProvider: "gcp"}
	pfactory.TurnModelsOffForBringUp(env)
	trackModelPool(nil, env)(skippedPlan)
	out := buf.String()
	for _, want := range []string{"Self-hosted models are OFF", "CPUS_ALL_REGIONS: need 20 vCPU, 12 available",
		"adhar up -f config.gcp.yaml", "unkeyed until `adhar ai key set`"} {
		if !strings.Contains(out, want) {
			t.Errorf("warning lacks %q:\n%s", want, out)
		}
	}
	if got := modelPoolStageDetail(skippedPlan); got != pfactory.SkippedForQuota {
		t.Errorf("stage detail = %q", got)
	}
	// The autoscaler is never handed a skipped pool.
	if modelPoolSpecFromPlan(skippedPlan) != nil {
		t.Error("a skipped pool reached the autoscaler's spec")
	}
	if modelPoolMachineType(skippedPlan) != "" {
		t.Error("a skipped pool's type was recorded for the scale path")
	}
}

func TestExternalKeyedDecidesTheUnkeyedNote(t *testing.T) {
	env := &config.ResolvedEnvironmentConfig{ResolvedProvider: "aws", GlobalSettings: &config.GlobalSettings{AI: &config.AIConfig{
		External: &config.AIExternalConfig{Enabled: true, Provider: "anthropic"}}}}
	pfactory.TurnModelsOffForBringUp(env)
	t.Setenv("ADHAR_AI_LLM_API_KEY", "k")
	if !externalAIKeyed(env) {
		t.Error("external on with a key reads as unkeyed")
	}
	t.Setenv("ADHAR_AI_LLM_API_KEY", "")
	if externalAIKeyed(env) {
		t.Error("external with no key reads as keyed")
	}
}
