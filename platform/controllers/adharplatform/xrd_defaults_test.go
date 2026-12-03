package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every XRD names its default Composition, and that Composition composes the
// same kind (2026-12-02). Without a default, a request that names none — the
// Console's generic form, `kubectl apply` of a bare manifest, `adhar repo` —
// is matched against EVERY Composition of its kind and Crossplane picks one at
// random; ten kinds had none, Secret among them, which had two Compositions
// and one of them referenced a store that does not exist.
func TestEveryXRDNamesADefaultCompositionOfItsOwnKind(t *testing.T) {
	compKind := map[string]string{} // composition name -> kind it composes
	root := filepath.Join(controlPlaneDir(t), "compositions")
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return nil
		}
		for _, d := range readYAMLDocs(t, p) {
			if d["kind"] == "Composition" {
				compKind[toString(dig(d, "metadata", "name"))] = toString(dig(d, "spec", "compositeTypeRef", "kind"))
			}
		}
		return nil
	})
	for _, path := range xrdFiles(t) {
		for _, doc := range readYAMLDocs(t, path) {
			if doc["kind"] != "CompositeResourceDefinition" {
				continue
			}
			kind := toString(dig(doc, "spec", "names", "kind"))
			ref := toString(dig(doc, "spec", "defaultCompositionRef", "name"))
			switch {
			case ref == "":
				t.Errorf("%s (%s) names no defaultCompositionRef", filepath.Base(path), kind)
			case compKind[ref] != kind:
				t.Errorf("%s (%s): defaultCompositionRef %q composes %q", filepath.Base(path), kind, ref, compKind[ref])
			}
		}
	}
}

// No Secret composition names a store that does not exist, and the external
// path uses the store that serves the namespace: tenant-<org> or platform.
func TestSecretCompositionsUseAStoreThatServesTheNamespace(t *testing.T) {
	for _, f := range []string{"local.yaml", "external-secrets.yaml"} {
		text := readConfigurationFile(t, "compositions", "secrets", f)
		if strings.Contains(text, "platform-secret-store") {
			t.Errorf("secrets/%s names SecretStore platform-secret-store, which no package creates", f)
		}
		for _, ns := range []struct{ ns, org, store string }{{"shop-dev", "acme", "tenant-acme"}, {"adhar-system", "", "platform"}} {
			req := tenantXR("Secret", nil)
			xr := req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)
			xr["metadata"].(map[string]any)["namespace"] = ns.ns
			xr["spec"] = map[string]any{"name": "creds", "type": "external", "namespace": "default"}
			var labels map[string]any
			if ns.org != "" {
				labels = orgLabel(ns.org)
			}
			docs, err := tryRenderGoTemplate(t, withExtras(req, map[string][]map[string]any{"tenantNamespace": {nsObj(ns.ns, labels)}}), "compositions", "secrets", f)
			if err != nil {
				t.Fatalf("secrets/%s: %v", f, err)
			}
			es := directDoc(docs, "ExternalSecret", "creds")
			if es == nil {
				t.Errorf("secrets/%s in %s composes no ExternalSecret for type external", f, ns.ns)
				continue
			}
			if got := toString(dig(es, "spec", "secretStoreRef", "name")); got != ns.store {
				t.Errorf("secrets/%s in %s uses store %q, want %q", f, ns.ns, got, ns.store)
			}
			if got := toString(dig(es, "metadata", "namespace")); got != ns.ns {
				t.Errorf("secrets/%s writes into namespace %q; a namespaced XR composes only into its own (%s)", f, got, ns.ns)
			}
		}
	}
	// A namespace with no organisation gets no ExternalSecret at all.
	for _, f := range []string{"local.yaml", "external-secrets.yaml"} {
		req := tenantXR("Secret", nil)
		req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["spec"] = map[string]any{"name": "creds", "type": "external"}
		docs, _ := tryRenderGoTemplate(t, withExtras(req, map[string][]map[string]any{"tenantNamespace": {nsObj("shop-dev", nil)}}), "compositions", "secrets", f)
		if directDoc(docs, "ExternalSecret", "creds") != nil {
			t.Errorf("secrets/%s composes an ExternalSecret in a namespace no store serves", f)
		}
	}
}

// directDoc returns a document composed directly (not wrapped in an Object).
func directDoc(docs []map[string]any, kind, name string) map[string]any {
	for _, d := range docs {
		if d["kind"] == kind && dig(d, "metadata", "name") == name {
			return d
		}
	}
	return nil
}
