package adharplatform

import (
	"os"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
)

// The PlatformConfig page under Adhar Resources → Tenancy was empty on every
// cluster: the kind, its composition and the page existed, and nothing created
// one. The controller now publishes PlatformConfig/platform from the
// AdharPlatform. These pin what it publishes and that the API server accepts it
// — a features value of the wrong type is refused for the whole object, which
// is exactly how the shipped example failed unnoticed.

func civoPlatform() v1alpha1.AdharPlatformSpec {
	return v1alpha1.AdharPlatformSpec{
		Provider:    v1alpha1.ProviderCivo,
		Autoscaling: &v1alpha1.AutoscalingSpec{Enabled: true},
		BuildCustomization: v1alpha1.BuildCustomizationSpec{
			Protocol: "https", Host: "hub.example.io", Port: "443",
			ClusterName: "adhar", DNSProvider: "civo",
		},
	}
}

func TestThePlatformPublishesItsOwnPlatformConfig(t *testing.T) {
	obj := platformConfigObject(civoPlatform())
	if obj.GetKind() != "PlatformConfig" || obj.GetAPIVersion() != "platform.adhar.io/v1alpha1" {
		t.Fatalf("kind = %s %s", obj.GetAPIVersion(), obj.GetKind())
	}
	if obj.GetName() != "platform" || obj.GetNamespace() != "adhar-system" {
		t.Errorf("published as %s/%s; the example, the docs and the Console read adhar-system/platform", obj.GetNamespace(), obj.GetName())
	}
	params := obj.Object["spec"].(map[string]interface{})["parameters"].(map[string]interface{})
	want := map[string]interface{}{"domain": "hub.example.io", "defaultProvider": "civo", "namespace": "adhar-system"}
	for k, v := range want {
		if params[k] != v {
			t.Errorf("parameters.%s = %v, want %v", k, params[k], v)
		}
	}
	features := params["features"].(map[string]interface{})
	for k, v := range map[string]bool{"edgeDNS": true, "publicCertificates": true, "nodeAutoscaling": true, "highAvailability": false} {
		if features[k] != v {
			t.Errorf("features.%s = %v, want %v", k, features[k], v)
		}
	}
	settings := params["settings"].(map[string]interface{})
	if settings["url"] != "https://hub.example.io" {
		t.Errorf("settings.url = %v: a standard port carries no suffix", settings["url"])
	}

	// Local: no provider recorded means kind, and the port is in the URL.
	local := platformConfigObject(v1alpha1.AdharPlatformSpec{BuildCustomization: v1alpha1.BuildCustomizationSpec{
		Protocol: "https", Host: "adhar.localtest.me", Port: "8443",
	}})
	lp := local.Object["spec"].(map[string]interface{})["parameters"].(map[string]interface{})
	if lp["defaultProvider"] != "kind" {
		t.Errorf("an empty provider published as %v; it is kind everywhere else", lp["defaultProvider"])
	}
	if u := lp["settings"].(map[string]interface{})["url"]; u != "https://adhar.localtest.me:8443" {
		t.Errorf("local url = %v", u)
	}
	if lp["features"].(map[string]interface{})["edgeDNS"] != false {
		t.Error("a platform with no DNS provider published edgeDNS")
	}
}

func TestThePublishedPlatformConfigMatchesItsSchema(t *testing.T) {
	schema := schemaForKind(t)["PlatformConfig"]
	if schema == nil {
		t.Fatal("no PlatformConfig XRD")
	}
	for name, spec := range map[string]v1alpha1.AdharPlatformSpec{"civo": civoPlatform(), "empty": {}} {
		obj := platformConfigObject(spec)
		for _, problem := range checkAgainstSchema(obj.Object["spec"], schema, "spec") {
			t.Errorf("%s: %s", name, problem)
		}
	}
}

// Published once the control plane has defined the kind, never holding the
// reconcile: before that the apply is a NoMatch, and a platform must not stop
// converging over an object that only describes it.
func TestPlatformConfigIsPublishedAfterTheControlPlaneAndNeverHoldsTheReconcile(t *testing.T) {
	raw, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	gate := strings.Index(src, `logger.Info("Waiting for Crossplane control plane to finish applying; will retry")`)
	call := strings.Index(src, "r.reconcilePlatformConfig(ctx, &localBuild)")
	if gate < 0 || call < 0 || call < gate {
		t.Fatalf("reconcilePlatformConfig must run after the ControlPlaneApplied gate (gate at %d, call at %d)", gate, call)
	}
	tail := src[call:]
	end := strings.Index(tail, "\n\t}\n")
	if end < 0 || strings.Contains(tail[:end], "return ") {
		t.Error("a PlatformConfig failure returns from the reconcile; it must only be logged")
	}
}

// The example checker refuses a value of the wrong type, as the API server does.
func TestTheExampleCheckerRefusesAWrongType(t *testing.T) {
	schema := map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"features": map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "boolean"}},
		"replicas": map[string]interface{}{"type": "integer"},
		"port":     map[string]interface{}{"x-kubernetes-int-or-string": true},
	}}
	good := map[string]interface{}{"features": map[string]interface{}{"a": true}, "replicas": float64(2), "port": "http"}
	if p := checkAgainstSchema(good, schema, "spec"); len(p) != 0 {
		t.Errorf("a valid object was refused: %v", p)
	}
	for name, bad := range map[string]map[string]interface{}{
		"quoted boolean":   {"features": map[string]interface{}{"a": "true"}},
		"fraction integer": {"replicas": 1.5},
		"string integer":   {"replicas": "2"},
	} {
		if p := checkAgainstSchema(bad, schema, "spec"); len(p) == 0 {
			t.Errorf("%s was accepted", name)
		}
	}
}
