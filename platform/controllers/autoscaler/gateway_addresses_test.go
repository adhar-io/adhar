package autoscaler

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/globals"
	pfactory "adhar-io/adhar/platform/providers"
)

type edgeProvider struct {
	pfactory.Provider
	addrs []string
}

func (e edgeProvider) GatewayAddresses(context.Context, string) ([]string, error) {
	return e.addrs, nil
}

func specCM(addrs string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: globals.ClusterSpecConfigMapName, Namespace: "adhar-system"},
		Data: map[string]string{"provider": "civo", "clusterName": "adhar"}}
	if addrs != "" {
		cm.Data[globals.ClusterSpecGatewayAddressesKey] = addrs
	}
	return cm
}

func recorded(t *testing.T, r *Reconciler) string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: globals.ClusterSpecConfigMapName, Namespace: "adhar-system"}, cm); err != nil {
		t.Fatal(err)
	}
	return cm.Data[globals.ClusterSpecGatewayAddressesKey]
}

// After a scale the published edge must be the nodes that exist: a removed
// node's IP left in DNS fails requests and may be reassigned to someone else.
func TestEdgeAddressesFollowTheNodeSet(t *testing.T) {
	r := &Reconciler{Client: fake.NewClientBuilder().WithObjects(specCM("1.1.1.1,2.2.2.2")).Build(), Namespace: "adhar-system"}
	r.refreshGatewayAddresses(context.Background(), edgeProvider{addrs: []string{"1.1.1.1", "3.3.3.3"}}, "adhar")
	if got := recorded(t, r); got != "1.1.1.1,3.3.3.3" {
		t.Errorf("recorded %q after the scale, want the current nodes", got)
	}
	// An empty answer is a failed lookup, never "no edge".
	r.refreshGatewayAddresses(context.Background(), edgeProvider{}, "adhar")
	if got := recorded(t, r); got != "1.1.1.1,3.3.3.3" {
		t.Errorf("an empty lookup wiped the edge: %q", got)
	}
}

// A cluster behind a load balancer records no addresses and must keep none.
func TestEdgeAddressesStayAbsentBehindALoadBalancer(t *testing.T) {
	r := &Reconciler{Client: fake.NewClientBuilder().WithObjects(specCM("")).Build(), Namespace: "adhar-system"}
	r.refreshGatewayAddresses(context.Background(), edgeProvider{addrs: []string{"3.3.3.3"}}, "adhar")
	if got := recorded(t, r); got != "" {
		t.Errorf("a load-balanced cluster gained node addresses %q", got)
	}
}

// Both scale paths refresh the edge.
func TestBothScalePathsRefreshTheEdge(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "executor.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || (fn.Name.Name != "scaleUp" && fn.Name.Name != "scaleDown") {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "refreshGatewayAddresses" {
					found[fn.Name.Name] = true
				}
			}
			return true
		})
	}
	for _, name := range []string{"scaleUp", "scaleDown"} {
		if !found[name] {
			t.Errorf("%s does not refresh the edge addresses", name)
		}
	}
}
