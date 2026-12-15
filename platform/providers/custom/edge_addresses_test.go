package custom

import (
	"context"
	"strings"
	"testing"
)

// Hosts behind a NAT (a cloud's floating IPs, an office router) are reached by
// the operator on one address and by the internet on another. DNS must carry
// the second: a private host address in a public zone resolves and never
// connects. edgeAddresses names them; without it the host addresses are used.
func TestTheEdgeIsPublishedAtEdgeAddressesWhenGiven(t *testing.T) {
	cfg := configFromMap(map[string]interface{}{"config": map[string]interface{}{
		"masterIPs":     []interface{}{"192.168.1.2"},
		"workerIPs":     []interface{}{"192.168.1.3"},
		"edgeAddresses": []interface{}{"203.0.113.2", "203.0.113.3"},
	}})
	got, err := (&Provider{config: cfg}).GatewayAddresses(context.Background(), "")
	if err != nil || strings.Join(got, ",") != "203.0.113.2,203.0.113.3" {
		t.Errorf("GatewayAddresses = %v, %v; want the edgeAddresses", got, err)
	}
	cfg.EdgeAddresses = nil
	got, _ = (&Provider{config: cfg}).GatewayAddresses(context.Background(), "")
	if strings.Join(got, ",") != "192.168.1.2,192.168.1.3" {
		t.Errorf("without edgeAddresses the hosts are the edge, got %v", got)
	}
}
