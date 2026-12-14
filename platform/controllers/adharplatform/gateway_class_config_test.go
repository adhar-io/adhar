package adharplatform

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigsyaml "sigs.k8s.io/yaml"

	"adhar-io/adhar/globals"
)

var gatewayClassConfigGVK = schema.GroupVersionKind{Group: "cilium.io", Version: "v2alpha1", Kind: "CiliumGatewayClassConfig"}

func TestTheGatewayClassConfigMustHaveLanded(t *testing.T) {
	s := providedScheme(t)
	ctx := context.Background()

	// The cluster has no CiliumGatewayClassConfig kind at all (Gateway API off
	// on a foreign Cilium): not landed, and not an error that stops the pass.
	none := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s}
	if landed, err := none.gatewayClassConfigLanded(ctx); err != nil || landed {
		t.Errorf("no such kind: landed=%v err=%v, want false and no error", landed, err)
	}

	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(gatewayClassConfigGVK, meta.RESTScopeNamespace)
	empty := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).Build(), Scheme: s}
	if landed, err := empty.gatewayClassConfigLanded(ctx); err != nil || landed {
		t.Errorf("kind registered, object absent: landed=%v err=%v, want false", landed, err)
	}

	cfg := &unstructured.Unstructured{}
	cfg.SetGroupVersionKind(gatewayClassConfigGVK)
	cfg.SetName(gatewayClassConfigName)
	cfg.SetNamespace(globals.AdharSystemNamespace)
	there := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).WithObjects(cfg).Build(), Scheme: s}
	if landed, err := there.gatewayClassConfigLanded(ctx); err != nil || !landed {
		t.Errorf("object present: landed=%v err=%v, want true", landed, err)
	}
}

// Both manifests must name the object the check looks for, or the check waits
// for something that is never created.
func TestTheGatewayManifestsDeclareTheCheckedClassConfig(t *testing.T) {
	for _, path := range []string{"resources/gateway/gateway.yaml", "resources/gateway/gateway-cloud.yaml"} {
		raw, err := gatewayFS.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "kind: CiliumGatewayClassConfig\nmetadata:\n  name: "+gatewayClassConfigName+"\n  namespace: "+globals.AdharSystemNamespace) {
			t.Errorf("%s does not declare CiliumGatewayClassConfig %s/%s", path, globals.AdharSystemNamespace, gatewayClassConfigName)
		}
	}
}

// ReconcileGateway must not mark the Gateway Available before the class config
// has landed: Available is what stops the gateway step from ever running again.
func TestReconcileGatewayWaitsForTheClassConfigBeforeAvailable(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "gateway.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	src, _ := os.ReadFile("gateway.go")
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "ReconcileGateway" {
			continue
		}
		body := string(src[fset.Position(fn.Body.Pos()).Offset:fset.Position(fn.Body.End()).Offset])
		check := strings.Index(body, "r.gatewayClassConfigLanded(ctx)")
		available := strings.Index(body, "resource.Status.Gateway.Available = true")
		if check < 0 || available < 0 || check > available {
			t.Error("ReconcileGateway marks the Gateway Available without checking that its CiliumGatewayClassConfig landed")
		}
		return
	}
	t.Fatal("no ReconcileGateway in gateway.go")
}

// Turning Gateway API on in a foreign Cilium must set every key the platform's
// own Cilium install relies on for it — read from that install, so the two
// cannot drift.
func TestForeignCiliumGetsEveryGatewayKeyThePlatformsOwnInstallSets(t *testing.T) {
	raw, err := ciliumFS.ReadFile("resources/cilium/install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var own map[string]string
	for _, doc := range strings.Split(string(raw), "\n---") {
		var cm struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Data map[string]string `json:"data"`
		}
		if sigsyaml.Unmarshal([]byte(doc), &cm) == nil && cm.Kind == "ConfigMap" && cm.Metadata.Name == "cilium-config" {
			own = cm.Data
		}
	}
	if own == nil {
		t.Fatal("no cilium-config in the embedded install")
	}
	for _, k := range []string{"enable-gateway-api", "enable-envoy-config", "enable-gateway-api-secrets-sync"} {
		if own[k] == "" {
			t.Fatalf("the platform's own cilium-config no longer sets %s; revisit this guard", k)
		}
		if ciliumGatewayAPIConfig[k] != own[k] {
			t.Errorf("a foreign Cilium gets %s=%q, the platform's own install sets %q", k, ciliumGatewayAPIConfig[k], own[k])
		}
	}
}
