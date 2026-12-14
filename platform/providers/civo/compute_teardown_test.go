package civo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/civo/civogo"

	provider "adhar-io/adhar/platform/providers"
)

// fakeComputeTeardown serves a compute cluster's instances, firewall, network
// and SSH key. networkFailures is how many network deletes are refused (as
// Civo does while it releases the instances) before one succeeds; -1 refuses
// all of them.
func fakeComputeTeardown(t *testing.T, name string, networkFailures int32) (*Provider, *atomic.Int32) {
	t.Helper()
	old := []any{civoDeletePollInterval, civoTeardownAttempts, civoTeardownRetryInterval}
	civoDeletePollInterval, civoTeardownAttempts, civoTeardownRetryInterval = time.Millisecond, 3, time.Millisecond
	t.Cleanup(func() {
		civoDeletePollInterval = old[0].(time.Duration)
		civoTeardownAttempts = old[1].(int)
		civoTeardownRetryInterval = old[2].(time.Duration)
	})
	p := &Provider{config: &Config{Region: "mum1", ClusterMode: "compute"}}
	label := p.computeNetworkLabel(name)
	tag := computeClusterTag(name)
	var instancesGone atomic.Bool
	var networkDeletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/v2/instances":
			items := `[{"id":"i-1","hostname":"` + name + `-master","tags":["` + tag + `"]}]`
			if instancesGone.Load() {
				items = `[]`
			}
			_, _ = w.Write([]byte(`{"page":1,"per_page":100,"pages":1,"items":` + items + `}`))
		case r.Method == http.MethodDelete && path == "/v2/instances/i-1":
			instancesGone.Store(true)
			_, _ = w.Write([]byte(`{"result":"success"}`))
		case r.Method == http.MethodGet && (path == "/v2/volumes" || path == "/v2/loadbalancers"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && path == "/v2/firewalls":
			_, _ = w.Write([]byte(`[{"id":"fw-1","name":"adhar-` + name + `-fw"}]`))
		case r.Method == http.MethodDelete && path == "/v2/firewalls/fw-1":
			_, _ = w.Write([]byte(`{"result":"success"}`))
		case r.Method == http.MethodGet && path == "/v2/networks":
			_, _ = w.Write([]byte(`[{"id":"net-1","label":"` + label + `"}]`))
		case r.Method == http.MethodDelete && path == "/v2/networks/net-1":
			n := networkDeletes.Add(1)
			if networkFailures < 0 || n <= networkFailures {
				http.Error(w, `{"code":"database_network_inuse_by_instances","reason":"in use"}`, http.StatusConflict)
				return
			}
			_, _ = w.Write([]byte(`{"result":"success"}`))
		case r.Method == http.MethodGet && path == "/v2/sshkeys":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p.client = client
	return p, &networkDeletes
}

func clusterStateExists(t *testing.T, name string) bool {
	t.Helper()
	home, _ := os.UserHomeDir()
	_, err := os.Stat(home + "/.adhar/clusters/" + name)
	return err == nil
}

// A network Civo refuses to delete must fail the teardown and KEEP the local
// record: once the instances are gone it is the only way back to the network.
func TestComputeTeardownKeepsTheRecordWhenSomethingSurvives(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const name = "adhar-teardown"
	if _, err := provider.ClusterStateDir(name); err != nil {
		t.Fatal(err)
	}
	p, _ := fakeComputeTeardown(t, name, -1)
	err := p.deleteComputeCluster(context.Background(), name)
	if err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("a network that could not be deleted must fail the teardown, got %v", err)
	}
	if !clusterStateExists(t, name) {
		t.Error("the local record was dropped although the network survived; a re-run of `adhar down` can no longer find it")
	}
}

// Civo releases a network a little after its instances: a refused delete is
// retried before it counts, and a teardown that got there forgets the cluster.
func TestComputeTeardownRetriesTheNetworkAndThenForgets(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const name = "adhar-teardown"
	if _, err := provider.ClusterStateDir(name); err != nil {
		t.Fatal(err)
	}
	p, deletes := fakeComputeTeardown(t, name, 2)
	if err := p.deleteComputeCluster(context.Background(), name); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if got := deletes.Load(); got != 3 {
		t.Errorf("network delete attempted %d times, want 3 (two refusals then success)", got)
	}
	if clusterStateExists(t, name) {
		t.Error("a complete teardown must remove the local record")
	}
}
