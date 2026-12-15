package civo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/civo/civogo"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The mum1 account of 2026-12-12: 70 cores, 164512 MB.
func fakeQuotaCivo(t *testing.T, mode string) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/instances":
			_, _ = io.WriteString(w, `{"page":1,"per_page":1,"pages":1,"items":[]}`)
		case "/v2/quota":
			_, _ = io.WriteString(w, `{"cpu_core_limit":70,"cpu_core_usage":0,"ram_mb_limit":164512,"ram_mb_usage":0,"disk_gb_limit":1000,"disk_gb_usage":0}`)
		case "/v2/regions":
			_, _ = io.WriteString(w, `[{"code":"mum1","features":{"kubernetes":true,"iaas":true}}]`)
		case "/v2/sizes":
			_, _ = io.WriteString(w, `[{"name":"g4c.kube.small","type":"Kubernetes","selectable":true},
			  {"name":"g4m.kube.large","type":"Kubernetes","selectable":true},
			  {"name":"g4c.kube.large","type":"Kubernetes","selectable":true},
			  {"name":"g3.2xlarge","type":"Instance","selectable":true,"disk_gb":200},
			  {"name":"g4c.small","type":"Instance","selectable":true}]`)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	return &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: mode, WorkerSize: "g4c.kube.small"}}
}

func civoSpec(maxWorkers int, modelSize string) *types.ClusterSpec {
	return &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 3, InstanceType: "g4c.kube.small",
			AutoScaling: types.AutoScalingSpec{MinReplicas: 2, MaxReplicas: maxWorkers}},
		{Name: "models", Replicas: 1, InstanceType: modelSize,
			Labels: map[string]string{globals.BatchNodePoolLabel: globals.ModelNodePoolValue}},
	}}
}

func checkNamed(t *testing.T, checks []provider.Check, name string) provider.Check {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no %q check in %+v", name, checks)
	return provider.Check{}
}

// The live failure: maxWorkers 10 on a 70-core account. At full size that is the
// models node + 10 workers (Civo hosts the control plane: no server node). The preflight must stop
// it before anything is built and name the maxWorkers that fits.
func TestCivoPreflightSizesTheManagedClusterAtMaxWorkers(t *testing.T) {
	p := fakeQuotaCivo(t, "managed")
	checks := p.Preflight(context.Background(), civoSpec(10, "g4m.kube.large"))
	if !provider.AnyFailed(checks) {
		t.Fatalf("maxWorkers 10 on a 70-core / 160 GiB account passed: %+v", checks)
	}
	cores := checkNamed(t, checks, "Civo core quota")
	// 8 (models) + 10 × 8 = 88 > 70; (70-8)/8 = 7 workers fit.
	if !cores.Failed() || !strings.Contains(cores.Detail, "needs 88") || !strings.Contains(cores.Fix, "maxWorkers: 7") {
		t.Errorf("core check %+v, want a failure at 88 naming maxWorkers: 7", cores)
	}
	ram := checkNamed(t, checks, "Civo RAM quota")
	// 64 (models) + 10 × 16 = 224 > 160.7; (160.7-64)/16 = 6.
	if !ram.Failed() || !strings.Contains(ram.Detail, "needs 224") || !strings.Contains(ram.Fix, "maxWorkers: 6") {
		t.Errorf("RAM check %+v, want a failure at 224 naming maxWorkers: 6", ram)
	}

	// What the hint names fits, models node included.
	// (The managed control-plane refusal is its own check; only the quota is
	// asked about here.)
	fits := p.Preflight(context.Background(), civoSpec(6, "g4m.kube.large"))
	if checkNamed(t, fits, "Civo core quota").Failed() || checkNamed(t, fits, "Civo RAM quota").Failed() {
		t.Errorf("maxWorkers 6 fits the account (56 cores, 160 GiB) but failed: %+v", fits)
	}
	// The 32-core models node it replaced does not leave room for the same five.
	if checks := p.Preflight(context.Background(), civoSpec(5, "g4c.kube.large")); !checkNamed(t, checks, "Civo core quota").Failed() {
		t.Errorf("g4c.kube.large models + 5 workers is 80 cores, over 70, yet passed: %+v", checks)
	}
}

func TestCivoPreflightCountsTheComputeControlPlane(t *testing.T) {
	p := fakeQuotaCivo(t, "compute")
	spec := &types.ClusterSpec{
		ControlPlane: types.ControlPlaneSpec{InstanceType: "g3.2xlarge", Replicas: 1},
		NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2, InstanceType: "g3.2xlarge",
			AutoScaling: types.AutoScalingSpec{MaxReplicas: 8}}},
	}
	// 8 (control plane) + 8 × 8 = 72 > 70; (70-8)/8 = 7.
	cores := checkNamed(t, p.Preflight(context.Background(), spec), "Civo core quota")
	if !cores.Failed() || !strings.Contains(cores.Detail, "needs 72") || !strings.Contains(cores.Fix, "maxWorkers: 7") {
		t.Errorf("compute core check %+v, want a failure at 72 naming maxWorkers: 7", cores)
	}
}

// The region and size checks run as part of Preflight, before anything bills.
func TestPreflightRefusesASizeOfTheWrongFamily(t *testing.T) {
	p := fakeQuotaCivo(t, "compute")
	checks := p.Preflight(context.Background(), civoSpec(3, "g4m.kube.large"))
	if c := checkNamed(t, checks, "Civo region"); c.Status != provider.CheckPass {
		t.Errorf("region: %+v", c)
	}
	if c := checkNamed(t, checks, "Civo machine sizes"); c.Status != provider.CheckFail || !strings.Contains(c.Fix, "g4c.small") {
		t.Errorf("compute with kube sizes must fail preflight naming the instance size: %+v", c)
	}
	managed := fakeQuotaCivo(t, "managed")
	if c := checkNamed(t, managed.Preflight(context.Background(), civoSpec(3, "g4m.kube.large")), "Civo machine sizes"); c.Status != provider.CheckPass {
		t.Errorf("managed with kube sizes: %+v", c)
	}
}

// Every node's root disk counts against the account's disk quota (mum1:
// 1000 GB), and a g3.2xlarge is 200 GB of it. On a compute cluster that is the
// first limit reached — a control plane, two models nodes and 5 workers is
// 1600 GB — so the preflight must count it at maxWorkers, per NODE, and name
// the count that fits, or the autoscaler finds out when Civo refuses its node.
func TestCivoPreflightCountsEveryNodesDiskAtMaxWorkers(t *testing.T) {
	p := fakeQuotaCivo(t, "compute")
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2, InstanceType: "g3.2xlarge",
			AutoScaling: types.AutoScalingSpec{MinReplicas: 2, MaxReplicas: 5}},
		{Name: "models", Replicas: 2, InstanceType: "g3.2xlarge",
			Labels: map[string]string{globals.BatchNodePoolLabel: globals.ModelNodePoolValue}},
	}}
	disk := checkNamed(t, p.Preflight(context.Background(), spec), "Civo disk quota")
	// 200 (control plane) + 2 × 200 (models) + 5 × 200 = 1600 > 1000; (1000-600)/200 = 2.
	if !disk.Failed() || !strings.Contains(disk.Detail, "needs 1600") || !strings.Contains(disk.Fix, "maxWorkers: 2") {
		t.Errorf("disk check %+v, want a failure at 1600 naming maxWorkers: 2", disk)
	}
	spec.NodeGroups[0].AutoScaling.MaxReplicas = 2
	if disk := checkNamed(t, p.Preflight(context.Background(), spec), "Civo disk quota"); disk.Failed() {
		t.Errorf("maxWorkers 2 is 1000 GB and fits: %+v", disk)
	}
}
