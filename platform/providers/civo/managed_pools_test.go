package civo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/civo/civogo"
)

// The live layout of a managed mum1 cluster (2026-12-12): the general pool has
// no adhar.io/node-pool label and its first instance is the k3s server
// (public IP = master_ip); the models pool carries the label.
const (
	liveClusterID = "b062ba85-b1ff-4dab-a88c-fa3247245f16"
	liveGeneral   = "b829d2e7-cd80-4758-8eac-7b3e3ab2d995"
	liveModels    = "5720c790-a985-407b-a42c-08c49e4f1477"
	liveMasterIP  = "212.2.249.157"
)

type poolUpdate struct {
	pool  string
	count int
}

// lastPoolBodies holds the raw body of each pool update, by pool id.
var lastPoolBodies sync.Map

// fakeManagedCivo answers the calls the managed scale path makes and records
// every pool update.
func fakeManagedCivo(t *testing.T) (*Provider, func() []poolUpdate) {
	t.Helper()
	var mu sync.Mutex
	var updates []poolUpdate
	pools := `[
	  {"id":"` + liveGeneral + `","count":3,"size":"g4c.kube.small","instances":[
	     {"hostname":"node-pool-092e-bvde6","public_ip":"` + liveMasterIP + `"},
	     {"hostname":"node-pool-092e-cfppu"},{"hostname":"node-pool-092e-u2zhw"}]},
	  {"id":"` + liveModels + `","count":1,"size":"g4c.kube.large","labels":{"adhar.io/node-pool":"models"},
	   "taints":[{"key":"adhar.io/models","value":"true","effect":"NoSchedule"}],
	   "instances":[{"hostname":"node-pool-828b-6djmb"}]}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/v2/instances":
			_, _ = io.WriteString(w, `{"page":1,"per_page":100,"pages":1,"items":[]}`)
		case r.Method == http.MethodGet && path == "/v2/kubernetes/clusters/"+liveClusterID:
			_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar","master_ip":"`+liveMasterIP+`"}`)
		case r.Method == http.MethodGet && path == "/v2/kubernetes/clusters/"+liveClusterID+"/pools":
			_, _ = io.WriteString(w, pools)
		case r.Method == http.MethodPut && strings.HasPrefix(path, "/v2/kubernetes/clusters/"+liveClusterID+"/pools/"):
			raw, _ := io.ReadAll(r.Body)
			lastPoolBodies.Store(strings.TrimPrefix(path, "/v2/kubernetes/clusters/"+liveClusterID+"/pools/"), string(raw))
			var body civogo.KubernetesClusterPoolUpdateConfig
			if err := json.Unmarshal(raw, &body); err != nil || body.Count == nil {
				t.Errorf("pool update body: %v %+v", err, body)
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			id := strings.TrimPrefix(path, "/v2/kubernetes/clusters/"+liveClusterID+"/pools/")
			if id != liveGeneral && id != liveModels {
				// What Civo answers for a pool id it does not know.
				http.Error(w, `{"code":"database_cluster_pool_not_found","reason":"Failed to find that cluster pool in the internal database"}`, http.StatusNotFound)
				return
			}
			mu.Lock()
			updates = append(updates, poolUpdate{pool: id, count: *body.Count})
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"`+id+`"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "managed"}}
	return p, func() []poolUpdate {
		mu.Lock()
		defer mu.Unlock()
		return append([]poolUpdate(nil), updates...)
	}
}

// The autoscaler and `adhar cluster scale` name the group as the configuration
// does and ask for a WORKER count. Civo must receive the pool's UUID and
// exactly that count: Civo hosts the k3s server, so no pool node is anything
// but a worker and none is added on top (2026-12-14).
func TestManagedScaleAddressesThePoolByName(t *testing.T) {
	p, updates := fakeManagedCivo(t)
	ctx := context.Background()

	if err := p.ScaleNodeGroup(ctx, liveClusterID, "workers", 4); err != nil {
		t.Fatalf("scaling the general pool by its node-group name: %v", err)
	}
	if err := p.ScaleNodeGroup(ctx, liveClusterID, "models", 2); err != nil {
		t.Fatalf("scaling the models pool by its node-group name: %v", err)
	}
	if err := p.ScaleNodeGroup(ctx, liveClusterID, liveModels, 3); err != nil {
		t.Fatalf("a pool UUID must still be accepted: %v", err)
	}

	want := []poolUpdate{{liveGeneral, 4}, {liveModels, 2}, {liveModels, 3}}
	got := updates()
	if len(got) != len(want) {
		t.Fatalf("pool updates %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("update %d = %+v, want %+v (4 workers is 4 nodes)", i, got[i], want[i])
		}
	}
}

// A pool update that changes nothing still starts a Civo cluster reconcile
// (UPGRADING); the models-pool floor asks for one on every bring-up, before
// Civo has labelled the pool's node. It must never reach Civo.
func TestManagedScaleNeverSendsAnUpdateThatChangesNothing(t *testing.T) {
	p, updates := fakeManagedCivo(t)
	ctx := context.Background()
	if err := p.ScaleNodeGroup(ctx, liveClusterID, "models", 1); err != nil {
		t.Fatalf("models pool already at 1: %v", err)
	}
	if err := p.ScaleNodeGroup(ctx, liveClusterID, "workers", 3); err != nil {
		t.Fatalf("general pool already at 3 workers: %v", err)
	}
	if got := updates(); len(got) != 0 {
		t.Errorf("sent %v to Civo for pools already at their size", got)
	}
}

func TestCivoPoolForRefusesWhatItCannotTell(t *testing.T) {
	general := civogo.KubernetesPool{ID: "g1"}
	models := civogo.KubernetesPool{ID: "m1", Labels: map[string]string{"adhar.io/node-pool": "models"}}

	if p, err := civoPoolFor([]civogo.KubernetesPool{general, models}, "my-workers"); err != nil || p.ID != "g1" {
		t.Errorf("a custom autoscaling.nodeGroup name is the general pool: %v %v", p, err)
	}
	if _, err := civoPoolFor([]civogo.KubernetesPool{general}, "models"); err == nil {
		t.Error("a models scale-up with no models pool must fail, not grow the general pool")
	}
	if _, err := civoPoolFor([]civogo.KubernetesPool{general, {ID: "g2"}}, "workers"); err == nil {
		t.Error("two unlabelled pools: which one is 'workers' is a guess, and it must not be made")
	}
	if _, err := civoPoolFor([]civogo.KubernetesPool{models, {ID: "m2", Labels: models.Labels}}, "models"); err == nil {
		t.Error("two pools labelled models: ambiguous")
	}
}

// A count change must not touch the pool's taints or labels: civogo sends
// "taints": null unless told otherwise, and the models pool's NoSchedule taint
// is what keeps platform pods off the model server's node.
func TestManagedScaleKeepsThePoolsTaintsAndLabels(t *testing.T) {
	p, _ := fakeManagedCivo(t)
	if err := p.ScaleNodeGroup(context.Background(), liveClusterID, "models", 2); err != nil {
		t.Fatal(err)
	}
	v, ok := lastPoolBodies.Load(liveModels)
	if !ok {
		t.Fatal("no update reached the models pool")
	}
	var body civogo.KubernetesClusterPoolUpdateConfig
	if err := json.Unmarshal([]byte(v.(string)), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Taints) != 1 || body.Taints[0].Key != "adhar.io/models" || string(body.Taints[0].Effect) != "NoSchedule" {
		t.Errorf("models pool update sent taints %+v (body %s); the pool's taint would be cleared", body.Taints, v)
	}
	if body.Labels["adhar.io/node-pool"] != "models" {
		t.Errorf("models pool update dropped its label: %s", v)
	}
}
