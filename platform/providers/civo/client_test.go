package civo

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/civo/civogo"
)

// civogo's http.Client has no timeout and takes no context: a request the API
// never answers used to block its caller for ever.
func TestTheCivoClientTimesOutAHungRequest(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	real, err := civogo.NewClient("token", "mum1")
	if err != nil {
		t.Fatal(err)
	}
	if !boundCivoRequests(real, civoAPIRequestTimeout) {
		t.Fatal("cannot set the timeout on civogo's client any more (a civogo bump moved its http.Client); every Civo call can hang again")
	}

	c, err := civogo.NewClientWithURL("token", srv.URL, "mum1")
	if err != nil {
		t.Fatal(err)
	}
	if !boundCivoRequests(c, 200*time.Millisecond) {
		t.Fatal("timeout not applied")
	}
	done := make(chan error, 1)
	go func() { _, err := c.GetKubernetesCluster("x"); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a hung request returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request the Civo API never answers still blocks its caller")
	}
}

func TestCivoNotFoundIsOnlyNotFound(t *testing.T) {
	for _, err := range []error{
		civogo.DatabaseKubernetesClusterNotFoundError,
		errors.New(`Error: {"code":"database_kubernetes_cluster_not_found","reason":"..."}`),
		civogo.HTTPError{Code: http.StatusNotFound},
	} {
		if !civoNotFound(err) {
			t.Errorf("%v not recognised as not-found", err)
		}
	}
	for _, err := range []error{
		nil,
		civogo.HTTPError{Code: http.StatusInternalServerError, Reason: "upstream"},
		civogo.TimeoutError,
		errors.New("problem connecting to the API"),
		errors.New("429 Too Many Requests"),
	} {
		if civoNotFound(err) {
			t.Errorf("%v counted as not-found; teardown would report a cluster deleted that may still bill", err)
		}
	}
}

// A managed teardown may only finish once Civo says the cluster is GONE. A
// 5xx while waiting used to count as deleted, clear local state, and report
// success for a cluster that could still be billing.
func TestManagedDeleteWaitsThroughErrorsThatAreNotNotFound(t *testing.T) {
	old := civoDeletePollInterval
	civoDeletePollInterval = 10 * time.Millisecond
	defer func() { civoDeletePollInterval = old }()

	const id = "d68dcafe-0000-4000-8000-000000000001"
	var deleted atomic.Bool
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/kubernetes/clusters/"+id:
			deleted.Store(true)
			_, _ = w.Write([]byte(`{"result":"success"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/clusters/"+id:
			if !deleted.Load() {
				_, _ = w.Write([]byte(`{"id":"` + id + `","name":"adhar"}`))
				return
			}
			if polls.Add(1) < 3 {
				http.Error(w, `{"code":"internal_error"}`, http.StatusBadGateway)
				return
			}
			http.Error(w, `{"code":"database_kubernetes_cluster_not_found","reason":"gone"}`, http.StatusNotFound)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/volumes"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/loadbalancers"):
			_, _ = w.Write([]byte(`[]`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	defer srv.Close()
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "managed"}}
	if err := p.DeleteCluster(context.Background(), id); err != nil {
		t.Fatalf("DeleteCluster: %v", err)
	}
	if got := polls.Load(); got < 3 {
		t.Errorf("teardown stopped waiting after %d poll(s): a 502 was taken for deletion", got)
	}
}

// Name lookups must be exact: civogo's FindKubernetesCluster also takes a lone
// substring match, so "adhar" could resolve to "adhar-staging".
func TestCivoClusterLookupIsExact(t *testing.T) {
	clusters := []civogo.KubernetesCluster{{ID: "1", Name: "adhar-staging"}, {ID: "2", Name: "Adhar"}}
	if id, err := civoClusterIDByName(clusters, "adhar"); err != nil || id != "2" {
		t.Errorf("adhar -> %q, %v; want 2", id, err)
	}
	if id, err := civoClusterIDByName(clusters[:1], "adhar"); err == nil {
		t.Errorf("adhar resolved to %q although only adhar-staging exists", id)
	}
	if _, err := civoClusterIDByName(append(clusters, civogo.KubernetesCluster{ID: "3", Name: "adhar"}), "adhar"); err == nil {
		t.Error("two clusters named adhar must be refused, not one picked")
	}
}

// A compute-configured provider must not ask the API whether its cluster is
// compute: a failed instance listing used to send a compute cluster down the
// MANAGED path.
func TestAComputeProviderNeverMistakesItsClusterForManaged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	compute := &Provider{client: client, config: &Config{ClusterMode: "compute"}}
	if !compute.isComputeCluster("adhar") {
		t.Fatal("a compute-configured provider took its cluster for managed when the API failed")
	}
	managed := &Provider{client: client, config: &Config{ClusterMode: "managed"}}
	if managed.isComputeCluster("adhar") {
		t.Fatal("a managed provider must not report compute when nothing says so")
	}
}

func TestCivoTokenComesFromFileOrEitherEnvName(t *testing.T) {
	cfg, err := parseProviderConfig(map[string]interface{}{"credentials_file": "/x/civo-token", "region": "mum1"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TokenFile != "/x/civo-token" {
		t.Errorf("credentials_file dropped: TokenFile=%q", cfg.TokenFile)
	}
	t.Setenv("CIVO_TOKEN", "")
	t.Setenv("CIVO_API_KEY", "from-api-key")
	if got := tokenFromEnv(); got != "from-api-key" {
		t.Errorf("CIVO_API_KEY not used: %q", got)
	}
	if _, err := NewProvider(&Config{Region: "mum1"}); err != nil {
		t.Errorf("with CIVO_API_KEY set and no explicit token the provider must still start: %v", err)
	}
}

// A config switched from managed to compute still has to tear down the managed
// cluster it built: `adhar down` passes that cluster's UUID, and only Civo's
// Kubernetes API confirming it may route it to the managed teardown. A name,
// an unknown UUID or an API error keeps the compute answer.
func TestAComputeConfigStillRecognisesAManagedClusterCivoConfirms(t *testing.T) {
	const managedID = "07c7710d-5fd9-433c-8e55-5a776651ef41"
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		switch r.URL.Path {
		case "/v2/kubernetes/clusters/" + managedID:
			_, _ = io.WriteString(w, `{"id":"`+managedID+`","name":"adhar","status":"ACTIVE"}`)
		case "/v2/kubernetes/clusters/11111111-2222-3333-4444-555555555555":
			http.Error(w, `{"code":"database_kubernetes_cluster_not_found"}`, http.StatusNotFound)
		default:
			http.Error(w, "down", http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{ClusterMode: "compute"}}
	if p.isComputeCluster(managedID) {
		t.Error("the managed cluster Civo confirms was routed to the compute teardown; it would keep running")
	}
	for _, id := range []string{"adhar", computeClusterTagPrefix + "adhar", "11111111-2222-3333-4444-555555555555"} {
		if !p.isComputeCluster(id) {
			t.Errorf("%q is not a confirmed managed cluster and must stay compute", id)
		}
	}
	// A compute cluster's own name is never a UUID: every compute operation
	// asks this, and none of them may cost a Kubernetes API call.
	asked = nil
	p.isComputeCluster("adhar")
	p.isComputeCluster(computeClusterTagPrefix + "adhar")
	if len(asked) != 0 {
		t.Errorf("a compute cluster's name was looked up as a managed cluster: %v", asked)
	}
}
