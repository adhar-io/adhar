package civo

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/civo/civogo"
)

// fakeFirewallAPI serves one firewall named for the cluster with the given
// rules, records every rule created and deleted, and fails the listing named
// in failPath.
type fakeFirewallAPI struct {
	mu       sync.Mutex
	created  []civogo.FirewallRuleConfig
	deleted  []string
	newFws   int
	failPath string
}

func newFirewallFixture(t *testing.T, cluster string, existing []civogo.FirewallRule, failPath string) (*Provider, *fakeFirewallAPI) {
	t.Helper()
	api := &fakeFirewallAPI{failPath: failPath}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		path := r.URL.Path
		if path == api.failPath && r.Method == http.MethodGet {
			http.Error(w, `{"code":"internal_error"}`, http.StatusInternalServerError)
			return
		}
		switch {
		case r.Method == http.MethodGet && path == "/v2/firewalls":
			_, _ = w.Write([]byte(`[{"id":"fw-1","name":"adhar-` + cluster + `-fw"}]`))
		case r.Method == http.MethodPost && path == "/v2/firewalls":
			api.newFws++
			_, _ = w.Write([]byte(`{"id":"fw-new","name":"x","result":"success"}`))
		case r.Method == http.MethodGet && path == "/v2/networks/net-1":
			_, _ = w.Write([]byte(`{"id":"net-1","cidr":"192.168.1.0/24"}`))
		case r.Method == http.MethodGet && path == "/v2/firewalls/fw-1/rules":
			b, _ := json.Marshal(existing)
			_, _ = w.Write(b)
		case r.Method == http.MethodPost && path == "/v2/firewalls/fw-1/rules":
			body, _ := io.ReadAll(r.Body)
			var rule civogo.FirewallRuleConfig
			_ = json.Unmarshal(body, &rule)
			api.created = append(api.created, rule)
			_, _ = w.Write([]byte(`{"id":"r-new"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/v2/firewalls/fw-1/rules/"):
			api.deleted = append(api.deleted, strings.TrimPrefix(path, "/v2/firewalls/fw-1/rules/"))
			_, _ = w.Write([]byte(`{"result":"success"}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	return &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "compute"}}, api
}

// The NodePort range must not be reachable from the internet: the edge is the
// host-network Gateway on 80/443, and on the live Civo cluster (2026-12-14)
// the open range published Airbyte's unauthenticated connector builder. A
// firewall an earlier release built with that rule has it removed.
func TestTheComputeFirewallClosesThePublicNodePortRange(t *testing.T) {
	existing := []civogo.FirewallRule{
		{ID: "r-ssh", Label: "ssh", Protocol: "tcp", StartPort: "22"},
		{ID: "r-np-tcp", Label: "nodeports-tcp", Protocol: "tcp", StartPort: "30000", EndPort: "32767", Cidr: []string{"0.0.0.0/0"}},
		{ID: "r-np-udp", Label: "nodeports-udp", Protocol: "udp", StartPort: "30000", EndPort: "32767", Cidr: []string{"0.0.0.0/0"}},
	}
	p, api := newFirewallFixture(t, "adhar", existing, "")
	if _, err := p.ensureComputeFirewall("adhar", "net-1"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(api.deleted, ",") != "r-np-tcp,r-np-udp" {
		t.Errorf("deleted rules = %v, want the two public NodePort rules", api.deleted)
	}
	for _, rule := range api.created {
		if rule.StartPort == "30000" || strings.HasPrefix(rule.Label, "nodeports") {
			t.Errorf("created a public NodePort rule again: %+v", rule)
		}
		if rule.Direction == "ingress" && len(rule.Cidr) == 1 && rule.Cidr[0] == "0.0.0.0/0" {
			switch rule.StartPort {
			case "22", "6443", "80", "443":
			default:
				t.Errorf("ingress from anywhere beyond ssh/api/edge: %+v", rule)
			}
		}
	}
}

// Cilium's node health checks ping every member; the firewall must carry ICMP
// between members, and egress ICMP, or every node reads unreachable.
func TestTheComputeFirewallCarriesICMP(t *testing.T) {
	p, api := newFirewallFixture(t, "adhar", nil, "")
	if _, err := p.ensureComputeFirewall("adhar", "net-1"); err != nil {
		t.Fatal(err)
	}
	var internal, egress bool
	for _, rule := range api.created {
		if rule.Protocol != "icmp" {
			continue
		}
		switch {
		case rule.Direction == "ingress" && len(rule.Cidr) == 1 && rule.Cidr[0] == "192.168.1.0/24":
			internal = true
		case rule.Direction == "egress":
			egress = true
		}
	}
	if !internal || !egress {
		t.Errorf("icmp between members=%v, icmp egress=%v; want both (created %+v)", internal, egress, api.created)
	}
}

// A listing that fails is not "nothing there": guessing creates a second
// firewall of the same name, or re-creates every rule and fails on the first
// duplicate.
func TestTheComputeFirewallStopsWhenCivoCannotListIt(t *testing.T) {
	for _, path := range []string{"/v2/firewalls", "/v2/firewalls/fw-1/rules"} {
		p, api := newFirewallFixture(t, "adhar", nil, path)
		if _, err := p.ensureComputeFirewall("adhar", "net-1"); err == nil {
			t.Errorf("listing %s failed and the firewall reconcile reported success", path)
		}
		if api.newFws != 0 || len(api.created) != 0 {
			t.Errorf("listing %s failed, yet created %d firewall(s) and %d rule(s)", path, api.newFws, len(api.created))
		}
	}
}
