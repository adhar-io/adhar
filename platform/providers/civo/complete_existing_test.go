package civo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/civo/civogo"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

var _ provider.ExistingClusterCompleter = (*Provider)(nil)

// A managed cluster found still BUILDING must be waited for, not reused as is:
// GetKubeconfig failed with "kubeconfig not yet available".
func TestCompletingAManagedClusterWaitsUntilItIsReady(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := civoReadyPollInterval
	civoReadyPollInterval = time.Millisecond
	defer func() { civoReadyPollInterval = old }()
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/clusters/"+liveClusterID {
			if polls.Add(1) < 3 {
				_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar","status":"BUILDING","ready":false}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar","status":"ACTIVE","ready":true,"kubeconfig":"apiVersion: v1\nkind: Config\n"}`)
			return
		}
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
	}))
	defer srv.Close()
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "managed"}, clusters: map[string]*types.Cluster{}}
	err = p.CompleteExistingCluster(context.Background(), &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "adhar"}}, &types.Cluster{ID: liveClusterID, Name: "adhar"})
	if err != nil {
		t.Fatal(err)
	}
	if polls.Load() < 3 {
		t.Errorf("returned after %d reads, before the cluster was ready", polls.Load())
	}
}

// A compute cluster is finished by the same adopting build, without the quota
// check: the cluster's own instances are already usage and would fail it.
func TestCompletingAComputeClusterReentersTheBuildWithoutTheQuotaCheck(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var quotaRead atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/quota" {
			quotaRead.Store(true)
		}
		http.Error(w, `{"code":"stop_here"}`, http.StatusTeapot)
	}))
	defer srv.Close()
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "compute"}, clusters: map[string]*types.Cluster{}}
	err = p.CompleteExistingCluster(context.Background(), &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "adhar"}}, &types.Cluster{Name: "adhar"})
	if err == nil {
		t.Fatal("the fake answers nothing; the build must have failed somewhere")
	}
	if quotaRead.Load() || strings.Contains(strings.ToLower(err.Error()), "quota") {
		t.Errorf("completing an existing compute cluster ran the quota check: %v", err)
	}
	if !strings.Contains(err.Error(), "SSH key") {
		t.Errorf("expected the adopting build to reach its first step (the SSH key), got %v", err)
	}
}
