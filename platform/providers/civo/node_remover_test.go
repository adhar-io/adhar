package civo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/civo/civogo"

	provider "adhar-io/adhar/platform/providers"
)

var _ provider.NodeRemover = (*Provider)(nil)

// fakeManagedRemoval records pool-instance deletes and pool count updates
// ("PUT <pool>=<count>"). decrements says whether Civo's instance delete lowers
// the pool count itself (undocumented, so both are covered).
func fakeManagedRemoval(t *testing.T, decrements bool) (*Provider, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var deletes []string
	generalCount := 3
	pools := func() string {
		mu.Lock()
		defer mu.Unlock()
		return `[
	  {"id":"` + liveGeneral + `","count":` + strconv.Itoa(generalCount) + `,"instances":[
	     {"id":"i-server","hostname":"node-server","public_ip":"` + liveMasterIP + `"},
	     {"id":"i-2","hostname":"node-2"},{"id":"i-3","hostname":"node-3"}]},
	  {"id":"` + liveModels + `","count":1,"labels":{"adhar.io/node-pool":"models"},"instances":[{"id":"i-m","hostname":"node-models"}]}]`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/clusters/"+liveClusterID:
			_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar","master_ip":"`+liveMasterIP+`"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/clusters/"+liveClusterID+"/pools":
			_, _ = io.WriteString(w, pools())
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v2/kubernetes/clusters/"+liveClusterID+"/pools/"):
			mu.Lock()
			deletes = append(deletes, strings.TrimPrefix(r.URL.Path, "/v2/kubernetes/clusters/"+liveClusterID+"/pools/"))
			if decrements {
				generalCount--
			}
			mu.Unlock()
			_, _ = io.WriteString(w, `{"result":"success"}`)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/kubernetes/clusters/"+liveClusterID+"/pools/"):
			var body civogo.KubernetesClusterPoolUpdateConfig
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			generalCount = *body.Count
			deletes = append(deletes, "PUT "+strings.TrimPrefix(r.URL.Path, "/v2/kubernetes/clusters/"+liveClusterID+"/pools/")+"="+strconv.Itoa(*body.Count))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"`+liveGeneral+`"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "managed"}}
	return p, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), deletes...) }
}

// The autoscaler scales down by naming the node it drained. A managed Civo
// cluster must delete exactly that pool instance — and never the k3s server.
func TestManagedRemoveWorkerNodeDeletesThatInstanceOnly(t *testing.T) {
	p, deletes := fakeManagedRemoval(t, true)
	ctx := context.Background()
	if err := p.RemoveWorkerNode(ctx, liveClusterID, "node-3"); err != nil {
		t.Fatalf("removing a worker: %v", err)
	}
	if err := p.RemoveWorkerNode(ctx, liveClusterID, "node-server"); err == nil {
		t.Error("the k3s server node must never be removed")
	}
	if err := p.RemoveWorkerNode(ctx, liveClusterID, "node-models"); err == nil {
		t.Error("removing a pool's last node must be refused: Civo cannot hold an empty pool")
	}
	if err := p.RemoveWorkerNode(ctx, liveClusterID, "gone"); err != nil {
		t.Errorf("a node already gone is nothing to remove, not an error: %v", err)
	}
	want := []string{liveGeneral + "/instances/i-3"}
	if got := deletes(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("deleted %v, want %v", got, want)
	}
}

func TestComputeRemovalTargetIsAWorkerNeverTheControlPlane(t *testing.T) {
	instances := []civogo.Instance{
		{ID: "m", Hostname: "adhar-control-plane", Tags: []string{computeMasterTag}},
		{ID: "w1", Hostname: "adhar-workers-1", Tags: []string{computeWorkerTag}},
		{ID: "w2", Hostname: "adhar-workers-2", Tags: []string{computeWorkerTag}},
	}
	if got := civoComputeRemovalTarget(instances, "adhar-workers-2", provider.JoinedNodes{}); got == nil || got.ID != "w2" {
		t.Errorf("target = %+v, want w2", got)
	}
	if got := civoComputeRemovalTarget(instances, "adhar-control-plane", provider.JoinedNodes{}); got != nil {
		t.Errorf("the control plane was offered for removal: %+v", got)
	}
	if got := civoComputeRemovalTarget(instances, "elsewhere", provider.JoinedNodes{}); got != nil {
		t.Errorf("an unknown node matched %+v", got)
	}
}

// If Civo's instance delete leaves the pool count alone, the count must be
// lowered too, or Civo reconciles a replacement node back and the scale-down
// saves nothing. If Civo lowered it, no second update may follow (it would
// remove another node).
func TestManagedRemovalLeavesThePoolOneSmaller(t *testing.T) {
	for _, decrements := range []bool{false, true} {
		p, calls := fakeManagedRemoval(t, decrements)
		if err := p.RemoveWorkerNode(context.Background(), liveClusterID, "node-2"); err != nil {
			t.Fatalf("decrements=%v: %v", decrements, err)
		}
		want := []string{liveGeneral + "/instances/i-2"}
		if !decrements {
			want = append(want, "PUT "+liveGeneral+"=2")
		}
		if got := calls(); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("decrements=%v: calls %v, want %v", decrements, got, want)
		}
	}
}
