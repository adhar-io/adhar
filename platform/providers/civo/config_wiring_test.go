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

	provider "adhar-io/adhar/platform/providers"
)

// config.tags reach a compute instance — they were parsed and then dropped
// by compute mode — except a tag in the platform's own namespace, which would
// enrol the instance into another cluster or make a worker read as the
// control plane.
func TestComputeInstancesCarryTheConfiguredTags(t *testing.T) {
	var sent struct {
		Tags string `json:"tags"` // civogo sends them space-joined
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/instances":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &sent)
			_, _ = io.WriteString(w, `{"id":"i-1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v2/instances/i-1":
			_, _ = io.WriteString(w, `{"id":"i-1","status":"ACTIVE","public_ip":"203.0.113.9"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "compute",
		Tags: []string{"team-platform", "adhar-cluster-victim", "adhar-role-master", " cost-centre-7 "}}}
	if _, err := p.createComputeInstance(context.Background(), "adhar-workers-0", "net", "fw", "key", "img", "g3.2xlarge", "", []string{computeClusterTag("adhar"), computeWorkerTag}); err != nil {
		t.Fatal(err)
	}
	got := sent.Tags
	want := computeClusterTag("adhar") + " " + computeWorkerTag + " team-platform cost-centre-7"
	if got != want {
		t.Errorf("instance tags = %q, want %q", got, want)
	}
}

// config.firewall_rules reach the compute firewall, reconciled by a label
// that is stable across runs.
func TestComputeFirewallCarriesTheConfiguredRules(t *testing.T) {
	p, api := newFirewallFixture(t, "adhar", nil, "")
	p.config.FirewallRules = []FirewallRuleConfig{
		{Protocol: "tcp", StartPort: "5432", Cidr: "198.51.100.0/24, 203.0.113.7/32"},
		{Direction: "ingress", Protocol: "udp", StartPort: "51820", EndPort: "51820", Cidr: "0.0.0.0/0", Label: "wireguard"},
	}
	if _, err := p.ensureComputeFirewall("adhar", "net-1"); err != nil {
		t.Fatal(err)
	}
	found := map[string]civogo.FirewallRuleConfig{}
	for _, r := range api.created {
		found[r.Label] = r
	}
	pg, ok := found["user-ingress-tcp-5432-5432"]
	if !ok || strings.Join(pg.Cidr, ",") != "198.51.100.0/24,203.0.113.7/32" || pg.EndPort != "5432" || pg.Direction != "ingress" {
		t.Errorf("postgres rule = %+v (found %v)", pg, ok)
	}
	if wg, ok := found["wireguard"]; !ok || wg.Protocol != "udp" {
		t.Errorf("wireguard rule = %+v (found %v)", wg, ok)
	}
}

// A key that is given and not acted on is named in the preflight, not
// silently dropped.
func TestIgnoredCivoConfigurationIsNamed(t *testing.T) {
	cfg, err := parseProviderConfig(map[string]interface{}{
		"clusterMode": "compute",
		"config": map[string]interface{}{
			"disk_image":             "ubuntu-24.04",
			"ssh_key_ids":            []interface{}{"k-1"},
			"reuse_existing_network": true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	checks := (&Provider{config: cfg}).ignoredConfigChecks()
	if len(checks) != 1 {
		t.Fatalf("checks = %+v, want one warning", checks)
	}
	for _, key := range []string{"disk_image", "ssh_key_ids", "reuse_existing_network"} {
		if !strings.Contains(checks[0].Detail, key) {
			t.Errorf("warning %q does not name %s", checks[0].Detail, key)
		}
	}

	managed := &Provider{config: &Config{ClusterMode: "managed", FirewallRules: []FirewallRuleConfig{{StartPort: "22"}}}}
	if c := managed.ignoredConfigChecks(); len(c) != 1 || !strings.Contains(c[0].Detail, "firewall_rules") {
		t.Errorf("managed firewall_rules: %+v", c)
	}
	clean, _ := parseProviderConfig(map[string]interface{}{"clusterMode": "compute"})
	if c := (&Provider{config: clean}).ignoredConfigChecks(); len(c) != 0 {
		t.Errorf("a clean config was warned: %+v", c)
	}
}

// Both warnings reach the preflight the CLI prints, before anything bills.
func TestThePreflightSaysWhatTheCivoConfigurationCannotDo(t *testing.T) {
	p := fakeQuotaCivo(t, "managed")
	p.config.ignored = []string{"disk_image (…)"}
	spec := civoSpec(3, "g4m.kube.large")
	spec.ControlPlane.HighAvailability = true
	checks := p.Preflight(context.Background(), spec)
	if c := checkNamed(t, checks, "Civo configuration"); c.Status != provider.CheckWarn || !strings.Contains(c.Detail, "disk_image") {
		t.Errorf("ignored keys: %+v", c)
	}
	if c := checkNamed(t, checks, "Civo control plane"); !c.Failed() {
		t.Errorf("managed HA: %+v", c)
	}
}
