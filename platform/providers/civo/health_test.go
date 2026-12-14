package civo

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/civo/civogo"

	"adhar-io/adhar/platform/types"
)

func healthFake(t *testing.T, endpoint string) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/kubernetes/clusters/"+liveClusterID {
			_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar","status":"ACTIVE","ready":true,
			  "kubernetes_version":"1.35.0-k3s1","api_endpoint":"https://`+endpoint+`",
			  "conditions":[{"type":"ControlPlaneReady","status":"True"},{"type":"ControlPlaneConnectivity","status":"True"}],
			  "pools":[{"id":"p1","count":2,"size":"g4c.kube.small","instances":[{"status":"ACTIVE"},{"status":"ACTIVE"}]}]}`)
			return
		}
		http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	return &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "managed"}}
}

// Civo said ACTIVE with every condition True while the k3s API answered no
// one (mum1, 2026-12-13). Health must probe the endpoint itself.
func TestHealthProbesTheAPIEvenWhenCivoSaysAllIsWell(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up := ln.Addr().String()
	p := healthFake(t, up)
	h, err := p.GetClusterHealth(context.Background(), liveClusterID)
	if err != nil {
		t.Fatal(err)
	}
	if h.Status != "healthy" || h.Components["kubernetes-api"].Status != "healthy" {
		t.Errorf("a listening endpoint: %+v", h)
	}
	_ = ln.Close()

	old := civoAPIProbeTimeout
	civoAPIProbeTimeout = 500 * time.Millisecond
	defer func() { civoAPIProbeTimeout = old }()
	h, err = healthFake(t, up).GetClusterHealth(context.Background(), liveClusterID)
	if err != nil {
		t.Fatal(err)
	}
	if h.Status != "unhealthy" || h.Components["kubernetes-api"].Status != "unhealthy" {
		t.Errorf("an endpoint that accepts nothing must make the cluster unhealthy whatever Civo says: %+v", h)
	}
}

func TestCivoClusterHealthReadsConditionsAndPools(t *testing.T) {
	c := &civogo.KubernetesCluster{Status: "ACTIVE", Ready: true,
		Conditions: []civogo.Condition{{Type: "ControlPlaneConnectivity", Status: "False"}},
		Pools:      []civogo.KubernetesPool{{ID: "p", Count: 1, Instances: []civogo.KubernetesInstance{{Status: "ACTIVE"}}}}}
	if got := civoClusterHealth(c, map[string]types.ComponentHealth{}); got != "degraded" {
		t.Errorf("a False condition: %s, want degraded", got)
	}
	c.Conditions = nil
	c.Pools[0].Count = 2
	if got := civoClusterHealth(c, map[string]types.ComponentHealth{}); got != "degraded" {
		t.Errorf("a pool short of instances: %s, want degraded", got)
	}
	c.Pools[0].Count = 1
	if got := civoClusterHealth(c, map[string]types.ComponentHealth{}); got != "healthy" {
		t.Errorf("all well: %s", got)
	}
}

func TestCivoCapacityCountsEveryNode(t *testing.T) {
	sizes := []civogo.InstanceSize{{Name: "g4c.kube.small", CPUCores: 8, RAMMegabytes: 16384, DiskGigabytes: 60}}
	cpu, ram, disk := civoCapacity(sizes, map[string]int{"g4c.kube.small": 3, "unknown": 2})
	if cpu != 24 || ram != 49152 || disk != 180 {
		t.Errorf("capacity %d/%d/%d", cpu, ram, disk)
	}
}
