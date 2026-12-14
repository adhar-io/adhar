package civo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/civo/civogo"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/types"
)

func nodeGroupFixture(t *testing.T, mode, instancesJSON, poolsJSON string, poolCreates *[]civogo.KubernetesClusterPoolConfig) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/v2/instances":
			_, _ = io.WriteString(w, `{"page":1,"per_page":100,"pages":1,"items":`+instancesJSON+`}`)
		case r.Method == http.MethodGet && path == "/v2/kubernetes/clusters/"+liveClusterID:
			_, _ = io.WriteString(w, `{"id":"`+liveClusterID+`","name":"adhar"}`)
		case r.Method == http.MethodGet && path == "/v2/kubernetes/clusters/"+liveClusterID+"/pools":
			_, _ = io.WriteString(w, poolsJSON)
		case r.Method == http.MethodPost && path == "/v2/kubernetes/clusters/"+liveClusterID+"/pools":
			raw, _ := io.ReadAll(r.Body)
			var body civogo.KubernetesClusterPoolConfig
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("pool create body: %v", err)
			}
			*poolCreates = append(*poolCreates, body)
			_, _ = io.WriteString(w, `{"result":"success"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	return &Provider{client: client, clusters: map[string]*types.Cluster{},
		config: &Config{Region: "mum1", ClusterMode: mode, Size: "g3.2xlarge", ModelSize: "g4m.large"}}
}

const computeInstances = `[
 {"id":"cp","hostname":"adhar-cp-0","size":"g3.2xlarge","status":"ACTIVE","tags":["adhar-cluster-adhar","adhar-role-master"]},
 {"id":"w0","hostname":"adhar-workers-0","size":"g3.2xlarge","status":"ACTIVE","tags":["adhar-cluster-adhar","adhar-role-worker"]},
 {"id":"w1","hostname":"adhar-workers-1","size":"g3.2xlarge","status":"ACTIVE","tags":["adhar-cluster-adhar","adhar-role-worker"]},
 {"id":"m0","hostname":"adhar-models-0","size":"g4m.large","status":"BUILDING","tags":["adhar-cluster-adhar","adhar-role-worker"]},
 {"id":"x","hostname":"someone-else-0","size":"g3.small","status":"ACTIVE","tags":["adhar-cluster-other","adhar-role-worker"]}
]`

// A compute cluster's node groups are its workers grouped by name, read from
// Civo every time (the in-cluster autoscaler has no state file). These
// methods used to go down the MANAGED path and fail on any compute cluster.
func TestComputeNodeGroupsAreTheWorkersGroupedByName(t *testing.T) {
	p := nodeGroupFixture(t, "compute", computeInstances, "", nil)
	groups, err := p.ListNodeGroups(context.Background(), "adhar")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, g := range groups {
		got = append(got, g.Name+"="+itoa(g.Replicas)+"x"+g.InstanceType+":"+string(g.Status))
	}
	want := "models=1xg4m.large:scaling,workers=2xg3.2xlarge:ready"
	if strings.Join(got, ",") != want {
		t.Errorf("node groups = %s, want %s", strings.Join(got, ","), want)
	}

	w, err := p.GetNodeGroup(context.Background(), "adhar", "workers")
	if err != nil || w.Replicas != 2 {
		t.Errorf("GetNodeGroup(workers) = %+v, %v; want 2 replicas", w, err)
	}
	// An empty group is a group of zero, sized as its first node will be.
	b, err := p.GetNodeGroup(context.Background(), "adhar", "batch")
	if err != nil || b.Replicas != 0 || b.InstanceType == "" {
		t.Errorf("GetNodeGroup(batch) = %+v, %v; want 0 replicas with a size", b, err)
	}
}

func TestComputeWorkerGroupNamesFollowTheClustersScheme(t *testing.T) {
	simple := computeNaming{cluster: "adhar"}
	legacy := computeNaming{cluster: "adhar", legacy: true}
	for _, c := range []struct {
		naming computeNaming
		host   string
		want   string
	}{
		{simple, "adhar-workers-0", "workers"},
		{simple, "adhar-batch-12", "batch"},
		{simple, "adhar-gpu-pool-3", "gpu-pool"},
		{legacy, "adhar-adhar-worker-1", "worker"},
		{simple, "adhar-workers", ""},
		{simple, "other-workers-0", ""},
		{simple, "adhar-workers-x", ""},
	} {
		if got := computeWorkerGroupOf(c.naming, c.host); got != c.want {
			t.Errorf("%s (legacy=%v): group %q, want %q", c.host, c.naming.legacy, got, c.want)
		}
	}
}

// A compute node registers labels and taints from its group NAME; a request
// that carries them for any other group would build nodes without them.
func TestComputeAddNodeGroupRefusesWhatItCannotApply(t *testing.T) {
	p := nodeGroupFixture(t, "compute", computeInstances, "", nil)
	_, err := p.AddNodeGroup(context.Background(), "adhar", &types.NodeGroupSpec{Name: "edge", Replicas: 1,
		Taints: []types.TaintSpec{{Key: "dedicated", Value: "edge", Effect: "NoSchedule"}}})
	if err == nil || !strings.Contains(err.Error(), "by node-group name") {
		t.Errorf("a taint on an arbitrary compute group was accepted: %v", err)
	}
	_, err = p.AddNodeGroup(context.Background(), "adhar", &types.NodeGroupSpec{Name: "workers", Replicas: 1})
	if err == nil || !strings.Contains(err.Error(), "already has 2") {
		t.Errorf("adding an existing group did not say so: %v", err)
	}
}

// A managed pool keeps its group's taints, and a dedicated group its
// node-pool label (how GetNodeGroup/ScaleNodeGroup find it by name later).
func TestManagedAddNodeGroupKeepsTaintsAndTheGroupLabel(t *testing.T) {
	var creates []civogo.KubernetesClusterPoolConfig
	p := nodeGroupFixture(t, "managed", `[]`, `[]`, &creates)
	_, err := p.AddNodeGroup(context.Background(), liveClusterID, &types.NodeGroupSpec{Name: "batch", Replicas: 2,
		InstanceType: "g4c.kube.small",
		Taints:       []types.TaintSpec{{Key: "adhar.io/batch", Value: "true", Effect: "NoSchedule"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(creates) != 1 {
		t.Fatalf("pool creates = %d, want 1", len(creates))
	}
	c := creates[0]
	if len(c.Taints) != 1 || c.Taints[0].Key != "adhar.io/batch" || string(c.Taints[0].Effect) != "NoSchedule" {
		t.Errorf("pool taints = %+v, want the group's NoSchedule taint", c.Taints)
	}
	if c.Labels[globals.BatchNodePoolLabel] != "batch" {
		t.Errorf("pool labels = %v, want %s=batch", c.Labels, globals.BatchNodePoolLabel)
	}
	if c.Count != 2 {
		t.Errorf("pool count = %d, want 2", c.Count)
	}
}

// A managed cluster's groups are listed under the names the scale path takes.
func TestManagedNodeGroupsAreListedByTheNamesTheyScaleBy(t *testing.T) {
	pools := `[{"id":"` + liveGeneral + `","count":3,"size":"g4c.kube.small"},
	           {"id":"` + liveModels + `","count":1,"size":"g4m.kube.large","labels":{"` + globals.BatchNodePoolLabel + `":"models"}}]`
	p := nodeGroupFixture(t, "managed", `[]`, pools, nil)
	groups, err := p.ListNodeGroups(context.Background(), liveClusterID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, g := range groups {
		got = append(got, g.Name)
	}
	if strings.Join(got, ",") != "workers,models" {
		t.Errorf("managed node groups = %v, want [workers models]", got)
	}
}

// A compute cluster has no cluster object; an update says so rather than
// failing to find a managed cluster of that name.
func TestUpdatingAComputeClusterSaysWhatToUseInstead(t *testing.T) {
	p := nodeGroupFixture(t, "compute", computeInstances, "", nil)
	err := p.UpdateCluster(context.Background(), "adhar", &types.ClusterSpec{})
	if err == nil || !strings.Contains(err.Error(), "adhar cluster scale") {
		t.Errorf("UpdateCluster on a compute cluster: %v", err)
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }
