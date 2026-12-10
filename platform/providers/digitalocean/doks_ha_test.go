package digitalocean

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/digitalocean/godo"

	"adhar-io/adhar/platform/types"
)

// createRequestHA runs CreateCluster in managed mode against a fake DigitalOcean
// API and returns the `ha` field of the cluster-create request it sent.
func createRequestHA(t *testing.T, providerBlock map[string]interface{}, spec *types.ClusterSpec) (bool, bool) {
	t.Helper()
	var sent map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/options":
			_, _ = io.WriteString(w, `{"options":{"versions":[{"slug":"1.37.2-do.1","kubernetes_version":"1.37.2"}]}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/kubernetes/clusters":
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &sent)
			// Stop here: the request is what this test is about.
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"id":"unprocessable_entity","message":"stopped by the test"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	block := map[string]interface{}{"token": "test", "region": "blr1", "clusterMode": "managed"}
	for k, v := range providerBlock {
		block[k] = v
	}
	cfg, err := parseProviderConfig(block)
	if err != nil {
		t.Fatalf("parseProviderConfig: %v", err)
	}
	client := godo.NewFromToken("test")
	client.BaseURL, _ = url.Parse(srv.URL + "/")
	p := &Provider{client: client, config: cfg, clusters: map[string]*types.Cluster{}}

	if _, err := p.CreateCluster(context.Background(), spec); err == nil {
		t.Fatal("CreateCluster succeeded against a server that refuses every create")
	}
	if sent == nil {
		t.Fatal("CreateCluster never sent a cluster-create request")
	}
	ha, present := sent["ha"].(bool)
	return ha, present
}

// DOKS's single control plane could not carry the platform: DigitalOcean's own
// controller-manager and scheduler lost their leases four times in two hours and
// took every controller on the cluster down with them; the same cluster on HA
// had none (blr1, 2026-12-10). So `adhar up` asks for HA unless the provider
// block says `controlPlaneHA: false`.
func TestDOKSIsCreatedWithTheHAControlPlaneUnlessItIsDeclined(t *testing.T) {
	spec := func() *types.ClusterSpec {
		return &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "adhar"}, Provider: "digitalocean",
			NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 1}}}
	}

	if ha, present := createRequestHA(t, nil, spec()); !present || !ha {
		t.Errorf("a DOKS cluster with nothing said about its control plane was created with ha=%v (sent: %v); the single control plane collapses under the platform", ha, present)
	}
	if ha, present := createRequestHA(t, map[string]interface{}{"config": map[string]interface{}{"controlPlaneHA": false}}, spec()); !present || ha {
		t.Errorf("`controlPlaneHA: false` was not honoured: ha=%v (sent: %v)", ha, present)
	}
	declinedButAsked := spec()
	declinedButAsked.ControlPlane.HighAvailability = true
	if ha, _ := createRequestHA(t, map[string]interface{}{"config": map[string]interface{}{"controlPlaneHA": false}}, declinedButAsked); !ha {
		t.Error("a spec that asks for an HA control plane itself was given the single one")
	}
}
