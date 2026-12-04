package provider

import (
	"context"
	"strings"
	"testing"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/types"
)

// fitsBy answers the cluster-quota question per machine type; a type it does
// not list fits.
func fitsBy(answers map[string]GPUQuota) (PoolFits, *[]string) {
	var asked []string
	return func(_ context.Context, p ModelPoolPlan) GPUQuota {
		asked = append(asked, p.Machine.Type)
		if q, ok := answers[p.Machine.Type]; ok {
			return q
		}
		return GPUQuota{Status: GPUQuotaAvailable}
	}, &asked
}

var cpusAllRegionsShort = GPUQuota{Status: GPUQuotaUnavailable, Quota: "CPUS_ALL_REGIONS",
	Detail: "CPUS_ALL_REGIONS: need 20 vCPU (1 x e2-standard-4 + 2 x e2-standard-4 + 1 x n2-highmem-8), 12 available of 12 limit"}

// The user's decision (2026-12-05): `placement: auto` SKIPS the pool when
// the account cannot hold it, instead of failing `adhar up`.
func TestAutoSkipsWhenTheCPUNodeDoesNotFitTheAccountQuota(t *testing.T) {
	fits, _ := fitsBy(map[string]GPUQuota{"n2-highmem-8": cpusAllRegionsShort})
	p := PlanModelPoolWithin(context.Background(), req("gcp", "auto", qwen), &fakeProbe{}, fits)
	if p.Build || !p.Skipped || p.Check.Failed() || p.Summary != SkippedForQuota {
		t.Fatalf("auto, no GPU quota, CPU node over CPUS_ALL_REGIONS: %+v", p)
	}
	short := strings.Join(p.Short, "; ")
	for _, want := range []string{"NVIDIA_A100_80GB_GPUS", "CPUS_ALL_REGIONS", "need 20", "12 available"} {
		if !strings.Contains(short, want) {
			t.Errorf("the skip does not say %q: %s", want, short)
		}
	}
	// No AddModelPool for a skipped plan.
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2}}}
	AddModelPool(spec, p)
	if len(spec.NodeGroups) != 1 {
		t.Errorf("a skipped pool reached the cluster spec: %+v", spec.NodeGroups)
	}
}

func TestAutoFallsBackFromAGPUTheClusterQuotaCannotHold(t *testing.T) {
	probe := &fakeProbe{answers: map[string]GPUQuotaStatus{"a2-ultragpu-1g": GPUQuotaAvailable}}
	fits, asked := fitsBy(map[string]GPUQuota{"a2-ultragpu-1g": cpusAllRegionsShort})
	p := PlanModelPoolWithin(context.Background(), req("gcp", "auto", qwen), probe, fits)
	if !p.Build || p.GPU || p.Machine.Type != "n2-highmem-8" {
		t.Fatalf("GPU over the cluster quota, CPU fits: %+v (asked %v)", p, *asked)
	}
	// Both over: skip.
	fits, _ = fitsBy(map[string]GPUQuota{"a2-ultragpu-1g": cpusAllRegionsShort, "n2-highmem-8": cpusAllRegionsShort})
	if p := PlanModelPoolWithin(context.Background(), req("gcp", "auto", qwen), probe, fits); !p.Skipped {
		t.Errorf("neither node fits, yet %+v", p)
	}
	// GPU fits: taken, CPU never asked.
	fits, asked = fitsBy(nil)
	if p := PlanModelPoolWithin(context.Background(), req("gcp", "auto", qwen), probe, fits); !p.GPU || len(*asked) != 1 {
		t.Errorf("GPU fits: %+v (asked %v)", p, *asked)
	}
}

// A quota that cannot be READ is not a reason to turn models off: the pool is
// built and the create-time check has the last word.
func TestAnUnreadableAccountQuotaDoesNotSkip(t *testing.T) {
	fits, _ := fitsBy(map[string]GPUQuota{"n2-highmem-8": {Status: GPUQuotaUnknown, Detail: "could not read the quotas of region us-central1"}})
	p := PlanModelPoolWithin(context.Background(), req("gcp", "auto", qwen), &fakeProbe{}, fits)
	if !p.Build || p.Skipped || !strings.Contains(p.Summary, "not verified") {
		t.Errorf("unknown quota: %+v", p)
	}
}

// Explicit placements never skip: their shortfall fails the preflight.
func TestExplicitPlacementsAreNeverSkipped(t *testing.T) {
	fits, asked := fitsBy(map[string]GPUQuota{"n2-highmem-8": cpusAllRegionsShort, "a2-ultragpu-1g": cpusAllRegionsShort})
	if p := PlanModelPoolWithin(context.Background(), req("gcp", "cpu", qwen), nil, fits); !p.Build || p.Skipped {
		t.Errorf("placement cpu skipped: %+v", p)
	}
	if p := PlanModelPoolWithin(context.Background(), req("gcp", "gpu", qwen), &fakeProbe{}, fits); p.Skipped || !p.Check.Failed() ||
		!strings.Contains(p.Check.Fix, "NVIDIA_A100_80GB_GPUS") {
		t.Errorf("placement gpu without quota: %+v", p)
	}
	if len(*asked) != 0 {
		t.Errorf("an explicit placement asked the auto-only fit question: %v", *asked)
	}
}

func TestTheSkipWarningNamesTheQuotaAndTheWayBack(t *testing.T) {
	fits, _ := fitsBy(map[string]GPUQuota{"n2-highmem-8": cpusAllRegionsShort})
	p := PlanModelPoolWithin(context.Background(), req("gcp", "auto", qwen), &fakeProbe{}, fits)
	w := ModelPoolSkipWarning(p, "config.gcp.yaml", true)
	for _, want := range []string{"Self-hosted models are OFF", "CPUS_ALL_REGIONS", "need 20", "12 available",
		"placement: cpu", "gpuMachineType", "adhar up -f config.gcp.yaml"} {
		if !strings.Contains(w, want) {
			t.Errorf("warning lacks %q: %s", want, w)
		}
	}
	if strings.Contains(w, "adhar ai key set") {
		t.Errorf("a keyed external provider was called unkeyed: %s", w)
	}
	if w := ModelPoolSkipWarning(p, "config.aws.yaml", false); !strings.Contains(w, "unkeyed until `adhar ai key set`") {
		t.Errorf("no external provider, yet no unkeyed note: %s", w)
	}
	if ModelPoolSkipWarning(ModelPoolPlan{Build: true}, "x", false) != "" {
		t.Error("a built pool produced a skip warning")
	}
}

func TestTurningModelsOffTouchesOnlyThisEnvironment(t *testing.T) {
	on := true
	shared := &config.AIConfig{Models: &config.AIModelsConfig{Enabled: &on, Placement: "auto"}, External: &config.AIExternalConfig{Enabled: true}}
	env := &config.ResolvedEnvironmentConfig{ResolvedProvider: "gcp", GlobalSettings: &config.GlobalSettings{AI: shared}}
	other := &config.ResolvedEnvironmentConfig{ResolvedProvider: "gcp", GlobalSettings: &config.GlobalSettings{AI: shared}}
	TurnModelsOffForBringUp(env)
	if env.GlobalSettings.AI.ModelsEnabled("gcp", ClusterModeCompute) {
		t.Error("models still on for the skipped environment")
	}
	if !env.GlobalSettings.AI.ExternalEnabled() || env.GlobalSettings.AI.Models.Placement != "auto" {
		t.Errorf("turning models off lost the rest of ai: %+v", env.GlobalSettings.AI)
	}
	if !*shared.Models.Enabled || !other.GlobalSettings.AI.ModelsEnabled("gcp", ClusterModeCompute) {
		t.Error("the shared globalSettings.ai (another environment's) was changed")
	}
	// No ai block at all (models on by default on a cloud).
	bare := &config.ResolvedEnvironmentConfig{ResolvedProvider: "gcp"}
	TurnModelsOffForBringUp(bare)
	if bare.GlobalSettings.AI.ModelsEnabled("gcp", ClusterModeCompute) {
		t.Error("models still on for an environment with no ai block")
	}
}

// skippingCloud: a GCP-named cloud with no GPU quota whose account cannot hold
// the cluster once a models node is in it.
type skippingCloud struct {
	recordingProvider
	created *types.ClusterSpec
}

func (s *skippingCloud) ProbeGPUQuota(context.Context, ModelMachine, int) GPUQuota {
	return GPUQuota{Status: GPUQuotaUnavailable, Quota: "NVIDIA_A100_80GB_GPUS", Detail: "NVIDIA_A100_80GB_GPUS: 0 of 0 available"}
}

func (s *skippingCloud) ProbeClusterQuota(_ context.Context, spec *types.ClusterSpec) GPUQuota {
	for _, g := range spec.NodeGroups {
		if g.Name == globals.ModelNodeGroupName {
			return cpusAllRegionsShort
		}
	}
	return GPUQuota{Status: GPUQuotaAvailable}
}

func (s *skippingCloud) CreateCluster(ctx context.Context, spec *types.ClusterSpec) (*types.Cluster, error) {
	s.created = spec
	return s.recordingProvider.CreateCluster(ctx, spec)
}

// End to end through ProvisionEnvironment: the skip does not fail the
// bring-up, the cluster is created without a models group, and the
// environment the rest of `adhar up` reads has models OFF.
func TestProvisioningSkipsTheModelsPoolAndTurnsModelsOff(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cloud := &skippingCloud{recordingProvider: recordingProvider{region: "us-central1"}}
	f := NewFactory()
	f.RegisterProvider("gcp", func(map[string]interface{}) (Provider, error) { return cloud, nil })
	on := true
	shared := &config.AIConfig{Models: &config.AIModelsConfig{Enabled: &on}}
	env := &config.ResolvedEnvironmentConfig{Name: "prod", ResolvedProvider: "gcp", ResolvedRegion: "us-central1",
		GlobalSettings: &config.GlobalSettings{AI: shared}}
	var seen ModelPoolPlan
	res, err := NewProviderManager(f).ProvisionEnvironment(context.Background(), env,
		ProvisionOptions{ClusterName: "adhar", OnModelPool: func(p ModelPoolPlan) { seen = p }})
	if err != nil {
		t.Fatalf("a quota skip failed the bring-up: %v", err)
	}
	if !res.ModelPool.Skipped || !seen.Skipped {
		t.Fatalf("plan = %+v, callback saw %+v", res.ModelPool, seen)
	}
	for _, g := range cloud.created.NodeGroups {
		if g.Name == globals.ModelNodeGroupName {
			t.Errorf("the skipped pool was created: %+v", g)
		}
	}
	if env.GlobalSettings.AI.ModelsEnabled("gcp", ClusterModeCompute) {
		t.Error("models still on for the rest of this bring-up")
	}
	if !*shared.Models.Enabled {
		t.Error("the configuration file's own ai block was changed")
	}
	if got := ModelPoolConfiguredType(env); got != "" {
		t.Errorf("the scale path would still build a models node of %q", got)
	}
}

func TestQuotaAnswersFromPreflightChecks(t *testing.T) {
	if q := QuotaAnswerFromCheck(QuotaCheck("vCPU quota (Total Regional vCPUs)", 10, 32, "vCPU", "raise")); q.Status != GPUQuotaUnavailable ||
		!strings.Contains(q.Detail, "Total Regional vCPUs") || !strings.Contains(q.Detail, "needs 32") {
		t.Errorf("fail: %+v", q)
	}
	if q := QuotaAnswerFromCheck(QuotaCheck("vCPU quota", 0, 32, "vCPU", "raise")); q.Status != GPUQuotaUnknown {
		t.Errorf("unread limit must be unknown, not short: %+v", q)
	}
	if q := QuotaAnswerFromCheck(QuotaCheck("vCPU quota", 64, 32, "vCPU", "raise")); q.Status != GPUQuotaAvailable {
		t.Errorf("fits: %+v", q)
	}
}
