package gcp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The first managed GCP run passed the generic preflight with a service
// account that held no GKE role, created the network, and failed on
// container.clusters.get. A managed create must be refused before anything
// exists, naming what is missing and the role that grants it.
func TestAManagedCreateIsRefusedWithoutGKEPermissions(t *testing.T) {
	// What the real service account held on 2026-12-09.
	held := []string{"compute.instances.list", "compute.networks.create", "container.clusters.list", "iam.serviceAccounts.actAs"}
	c := judgePermissions("adhar-cloud", "managed (GKE)", requiredPermissions(true), held)
	if c.Status != provider.CheckFail {
		t.Fatalf("status = %s, want fail: %s", c.Status, c.Detail)
	}
	for _, want := range []string{"container.clusters.create", "container.clusters.get", "container.operations.get"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail does not name %s: %s", want, c.Detail)
		}
	}
	if !strings.Contains(c.Fix, "roles/container.admin") || !strings.Contains(c.Fix, "add-iam-policy-binding adhar-cloud") {
		t.Errorf("fix does not say which role to grant where: %s", c.Fix)
	}
	if strings.Contains(c.Detail, "actAs") {
		t.Errorf("a held permission is reported missing: %s", c.Detail)
	}

	all := make([]string, 0)
	for _, w := range requiredPermissions(true) {
		all = append(all, w.name)
	}
	if c := judgePermissions("p", "managed (GKE)", requiredPermissions(true), all); c.Status != provider.CheckPass {
		t.Errorf("holding every permission must pass: %s", c.Detail)
	}
}

// Each mode asks for the permissions ITS create uses: GKE's for managed, the
// instance permissions for compute, the network ones for both.
func TestEachModeChecksThePermissionsItsCreateUses(t *testing.T) {
	names := func(ps []gcpPermission) string {
		var b strings.Builder
		for _, p := range ps {
			b.WriteString(p.name + " ")
		}
		return b.String()
	}
	managed, compute := names(requiredPermissions(true)), names(requiredPermissions(false))
	for _, p := range []string{"container.clusters.create", "container.clusters.delete", "compute.networks.create", "iam.serviceAccounts.actAs"} {
		if !strings.Contains(managed, p) {
			t.Errorf("managed mode does not check %s", p)
		}
	}
	for _, p := range []string{"compute.instances.create", "compute.networks.create", "iam.serviceAccounts.actAs"} {
		if !strings.Contains(compute, p) {
			t.Errorf("compute mode does not check %s", p)
		}
	}
	if strings.Contains(compute, "container.") {
		t.Error("compute mode needs no GKE role and must not be refused for lacking one")
	}
}

// A managed create makes the network and subnet, then asks GKE for the
// cluster. Anything that stops it there (a missing role, a quota, a bad
// version) used to leave both untracked, because the tracker was written only
// once the cluster existed. The state must be saved with the network in it
// BEFORE the cluster is requested.
func TestTheGKENetworkIsTrackedBeforeTheClusterIsRequested(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "managed.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var body *ast.BlockStmt
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "createManagedCluster" {
			body = fn.Body
		}
	}
	if body == nil {
		t.Fatal("createManagedCluster not found in managed.go")
	}
	first := map[string]token.Pos{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			for _, name := range []string{"saveState", "createSubnet", "Create"} {
				if sel.Sel.Name == name && first[name] == 0 {
					first[name] = call.Pos()
				}
			}
		}
		return true
	})
	if first["createSubnet"] == 0 || first["saveState"] == 0 || first["Create"] == 0 {
		t.Fatalf("createManagedCluster no longer calls createSubnet, saveState and Clusters.Create: %v", first)
	}
	if !(first["createSubnet"] < first["saveState"] && first["saveState"] < first["Create"]) {
		t.Errorf("state is first saved at %s, after the GKE cluster is requested at %s: a failed create leaves the network untracked",
			fset.Position(first["saveState"]), fset.Position(first["Create"]))
	}
}

// GKE nodes come up with GKE's CNI already working, so pods scheduled before
// the platform's Cilium is ready land on the wrong network. Every pool starts
// tainted until the Cilium agent on the node is ready (the operator lifts it).
func TestGKENodesWaitForCilium(t *testing.T) {
	p := &Provider{config: &Config{}}
	for _, ng := range []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2},
		{Name: "models", Replicas: 1, Taints: []types.TaintSpec{{Key: "adhar.io/models", Value: "true", Effect: "NoSchedule"}}},
	} {
		pool := p.gkeNodePool(&ng)
		found := false
		for _, tn := range pool.Config.Taints {
			if tn.Key == "node.cilium.io/agent-not-ready" && tn.Effect == "NO_EXECUTE" {
				found = true
			}
		}
		if !found {
			t.Errorf("pool %s starts without the Cilium agent-not-ready taint: %+v", ng.Name, pool.Config.Taints)
		}
		if ng.Name == "models" && len(pool.Config.Taints) != 2 {
			t.Errorf("the models pool lost its own taint: %+v", pool.Config.Taints)
		}
	}
}
