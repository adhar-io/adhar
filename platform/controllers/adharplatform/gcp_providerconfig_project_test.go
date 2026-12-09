package adharplatform

import (
	"context"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

// The GCP provider REQUIRES projectID on its ProviderConfig; the shipped file
// leaves it empty and claimed "the platform injects the active project", which
// nothing did. Every GCP managed resource then failed to observe with
// "project: required field is not set" — a composite DataPlane on GKE never
// got a cluster (2026-12-09). The controller now fills it from the key.
func TestTheGCPProviderConfigNamesTheProjectOfItsKey(t *testing.T) {
	shipped := readConfigurationFile(t, "providers", "cloud", "gcp-providerconfig.yaml")
	projectOf := func(t *testing.T, data []byte) any {
		t.Helper()
		var m map[string]any
		for _, doc := range strings.Split(string(data), "\n---") {
			if strings.Contains(doc, "kind: ClusterProviderConfig") {
				if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
					t.Fatalf("the ProviderConfig no longer parses: %v", err)
				}
			}
		}
		if m == nil {
			t.Fatal("gcp-providerconfig.yaml holds no ClusterProviderConfig")
		}
		return dig(m, "spec", "projectID")
	}
	key := func(project string) client.Object {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: gcpCredentialsSecret, Namespace: "adhar-system"},
			Data:       map[string][]byte{"credentials": []byte(`{"type":"service_account","project_id":"` + project + `","client_email":"x@y"}`)},
		}
	}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	for _, c := range []struct {
		what string
		objs []client.Object
		want any
	}{
		{"a key naming its project", []client.Object{key("acme-prod-42")}, "acme-prod-42"},
		{"no key yet", nil, ""},
		{"a key without project_id", []client.Object{key("")}, ""},
	} {
		r := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(c.objs...).Build()}
		got := projectOf(t, r.withGCPProject(context.Background(), []byte(shipped)))
		if got != c.want {
			t.Errorf("%s: projectID = %q, want %q", c.what, got, c.want)
		}
	}
	if !strings.Contains(mustRead(t, "crossplane.go"), "if family == \"gcp\" {\n\t\tdata = r.withGCPProject(ctx, data)") {
		t.Error("applyCloudProviders no longer fills the GCP project before applying the ProviderConfig")
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
