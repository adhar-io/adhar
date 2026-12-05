package adharplatform

import (
	"fmt"
	"strings"
	"testing"
)

// Every MCP target the stack declares must satisfy the AgentgatewayBackend
// CRD's own rules for a static target — the apiserver rejects the WHOLE
// backend for one bad target, and Argo CD then retries the agentgateway sync
// forever. That is what happened on the first GCP bring-up (2026-12-05): the
// observability target carried `policies.auth.passthrough` beside a
// `backendRef`, v1.5.0 refuses that combination, `adhar-mcp` never existed,
// and every MCP tool behind the gateway was gone for 13 hours while the app
// read Degraded.
func TestEveryMCPTargetSatisfiesTheCRDRules(t *testing.T) {
	crd := readStackFile(t, "ai/agentgateway/manifests/install.yaml")
	// The rules this test encodes, as the pinned CRD spells them. If the CRD
	// changes them, re-read them and update the checks below.
	for _, rule := range []string{
		`rule: '!has(self.backendRef) || !has(self.policies)'`,
		`message: exactly one of the fields in [host backendRef]`,
	} {
		if !strings.Contains(crd, rule) {
			t.Fatalf("the pinned AgentgatewayBackend CRD no longer carries %q; re-derive this test from it", rule)
		}
	}
	be := obsDocNamed(t, obsDocs(t, "ai/agentgateway/manifests/mcp-federation.yaml"), "AgentgatewayBackend", "adhar-mcp")
	targets, _ := obsDig(be, "spec", "mcp", "targets").([]any)
	if len(targets) == 0 {
		t.Fatal("adhar-mcp declares no targets")
	}
	for _, tgt := range targets {
		name := fmt.Sprint(obsDig(tgt, "name"))
		st, _ := obsDig(tgt, "static").(map[string]any)
		if st == nil {
			continue
		}
		_, hasRef := st["backendRef"]
		_, hasHost := st["host"]
		_, hasPolicies := st["policies"]
		if hasRef == hasHost {
			t.Errorf("MCP target %s: exactly one of host / backendRef must be set (backendRef=%v host=%v)", name, hasRef, hasHost)
		}
		if hasRef && hasPolicies {
			t.Errorf("MCP target %s: policies beside a backendRef are refused by the CRD; address it by host", name)
		}
		if hasHost && !strings.HasSuffix(fmt.Sprint(st["host"]), ".adhar-system.svc.cluster.local") {
			t.Errorf("MCP target %s: host %v must be a platform Service's cluster DNS name", name, st["host"])
		}
	}
}
