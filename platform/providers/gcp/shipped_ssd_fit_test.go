package gcp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
	provider "adhar-io/adhar/platform/providers"
)

// noGPUQuota answers every GPU probe "unavailable": a project with no GPU quota,
// the common case, where `placement: auto` builds the CPU models node.
type noGPUQuota struct{}

func (noGPUQuota) ProbeGPUQuota(context.Context, provider.ModelMachine, int) provider.GPUQuota {
	return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: "NVIDIA_A100_80GB_GPUS"}
}

// gpuQuota answers every GPU probe "available": the project an operator who
// sets `placement: gpu` has (the preflight refuses the run otherwise).
type gpuQuota struct{}

func (gpuQuota) ProbeGPUQuota(context.Context, provider.ModelMachine, int) provider.GPUQuota {
	return provider.GPUQuota{Status: provider.GPUQuotaAvailable, Quota: "NVIDIA_A100_80GB_GPUS"}
}

// The shipped GCP configs put EVERY boot disk on pd-balanced inside a 500 GB
// SSD_TOTAL_GB (the operator's asia-southeast1 project, 2026-12-06), with no
// warning at `adhar up`, through the same code `adhar up` runs: the cluster spec
// from the file, the models pool from the real planner, then `disk_type: auto`'s
// decision and its logging. Before this the file built four 300 GB workers and
// a 200 GB models disk, and every `adhar up` printed "SSD_TOTAL_GB … has 500 GB
// available of 500, and pd-balanced workers need 1400 GB … the boot disks stay
// pd-standard" — and they did, at ~36 MB/s.
func TestTheShippedGCPConfigsBootOnSSDWithoutAWarning(t *testing.T) {
	for _, file := range []string{"config.gcp.yaml", "examples/gcp-config.yaml"} {
		t.Run(file, func(t *testing.T) {
			spec, m := shippedEnv(t, file, "prod")
			cfg, err := parseProviderConfig(m)
			if err != nil {
				t.Fatal(err)
			}
			// The models pool exactly as `adhar up` plans it, forced on so the
			// example (models off by default) is checked with it too.
			env := shippedResolvedEnv(t, file, "prod")
			req := provider.ModelPoolRequestFor(env, provider.ClusterModeCompute)
			req.Enabled = true
			// A file that asks for a GPU is planned the way it will run: in a
			// project WITH GPU quota (without it the preflight refuses it).
			var probe provider.GPUQuotaProber = noGPUQuota{}
			if req.Placement == "gpu" {
				probe = gpuQuota{}
			}
			plan := provider.PlanModelPool(context.Background(), req, probe)
			if !plan.Build || plan.GPU != (req.Placement == "gpu") || plan.DiskType != "pd-balanced" || plan.Check.Status != provider.CheckPass {
				t.Fatalf("models pool: %+v", plan)
			}
			t.Logf("models pool: gpu=%v %s, %d GB %s", plan.GPU, plan.Machine.Type, plan.DiskGB, plan.DiskType)
			provider.AddModelPool(spec, plan)

			// The operator's project: SSD_TOTAL_GB 500, DISKS_TOTAL_GB 4096, nothing in use.
			// A GPU models node carries a 200 GB pd-balanced disk (weights + the
			// vLLM image), which no longer fits 500 GB beside SSD boot disks: a
			// file that asks for a GPU states the SSD quota it needs (1000 GB,
			// config.gcp.yaml), and is checked against that.
			ssd := 500.0
			if req.Placement == "gpu" {
				ssd = 1000
			}
			limits := map[string]float64{"SSD_TOTAL_GB": ssd, "DISKS_TOTAL_GB": 4096}
			p := &Provider{config: cfg}
			d := resolveAutoDiskTypes(spec, p.diskSizeGB(), p.controlPlaneDiskSizeGB(), limits, map[string]float64{}, true, "asia-southeast1")
			if d.controlPlane != diskPdBalanced || d.workers != diskPdBalanced {
				t.Errorf("boot disks: control plane %s, workers %s; want both pd-balanced (%s)", d.controlPlane, d.workers, d.warning)
			}
			if d.warning != "" {
				t.Errorf("`adhar up` would warn: %s", d.warning)
			}
			// And the create-time quota check passes with what auto chose.
			cfg.resolvedCPDiskType, cfg.resolvedWorkerDiskType = d.controlPlane, d.workers
			if probs := cfg.quotaProblems(spec, limits, map[string]float64{}); hasDiskProblem(probs) {
				t.Errorf("the quota preflight refuses the disks auto chose: %v", probs)
			}

			// Nothing at warning or info level reaches the operator.
			var buf bytes.Buffer
			prevOut, prevLevel := logger.Output(), logger.GetLogger().Level
			logger.SetOutput(&buf)
			logger.SetLevel(logger.INFO)
			defer func() { logger.SetOutput(prevOut); logger.SetLevel(prevLevel) }()
			logAutoDiskDecision(d)
			if out := strings.TrimSpace(buf.String()); out != "" {
				t.Errorf("`adhar up` prints about the boot disks: %s", out)
			}
		})
	}
}

func hasDiskProblem(problems []string) bool {
	for _, p := range problems {
		if strings.HasPrefix(p, "SSD_TOTAL_GB") || strings.HasPrefix(p, "DISKS_TOTAL_GB") {
			return true
		}
	}
	return false
}

// A real fallback IS still a warning at the default level: the guard above
// must not pass because logging went quiet altogether.
func TestABootDiskFallbackStillWarnsAtTheDefaultLevel(t *testing.T) {
	var buf bytes.Buffer
	prevOut, prevLevel := logger.Output(), logger.GetLogger().Level
	logger.SetOutput(&buf)
	logger.SetLevel(logger.INFO)
	defer func() { logger.SetOutput(prevOut); logger.SetLevel(prevLevel) }()
	logAutoDiskDecision(autoDiskDecision{controlPlane: diskPdStandard, workers: diskPdStandard, warning: "disk_type auto: SSD_TOTAL_GB short"})
	if !strings.Contains(buf.String(), "SSD_TOTAL_GB short") {
		t.Errorf("a pd-standard fallback was not warned about: %q", buf.String())
	}
}

func shippedResolvedEnv(t *testing.T, file, env string) *config.ResolvedEnvironmentConfig {
	t.Helper()
	path := filepath.Join("..", "..", "..", file)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Skipf("%s is not present (the live configs are gitignored)", file)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveEnvironments(); err != nil {
		t.Fatal(err)
	}
	return cfg.ResolvedEnvironments[env]
}
