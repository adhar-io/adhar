package dataplane

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
)

// gkeKubeconfig is what provider-gcp-container v2 publishes for a GKE cluster:
// the endpoint and CA, and a user with nothing in it.
const gkeKubeconfig = `apiVersion: v1
kind: Config
clusters: [{name: gke, cluster: {server: SERVER, certificate-authority-data: dGVzdC1jYQ==}}]
contexts: [{name: gke, context: {cluster: gke, user: gke}}]
current-context: gke
users: [{name: gke, user: {}}]
`

func identityScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, rbacv1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func compositePlane(provider string) *v1alpha1.DataPlane {
	return &v1alpha1.DataPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "gke-jkt", UID: "uid-1"},
		Spec: v1alpha1.DataPlaneSpec{Infrastructure: v1alpha1.DataPlaneInfrastructure{
			Mode: v1alpha1.InfraModeComposite, Provider: v1alpha1.EnvironmentProvider(provider),
		}},
	}
}

// Every phase after infra must read the controller's own identity for a
// composite plane — the provider's kubeconfig may carry nothing Argo CD or
// Karmada can use.
func TestACompositePlaneIsReachedThroughTheControllersOwnIdentity(t *testing.T) {
	r := &DataPlaneReconciler{}
	if name, ns := r.resolveKubeconfigRef(compositePlane("gcp")); name != "gke-jkt-access" || ns != controlPlaneNamespace {
		t.Errorf("a composite plane resolves to %s/%s, want %s/gke-jkt-access", ns, name, controlPlaneNamespace)
	}
	// A vcluster's kubeconfig is a client certificate, which Karmada's push
	// mode cannot use: it joined Argo CD and never the fleet (AKS, 2026-12-10).
	vc := testDataPlane()
	vc.Name = "vc-aks"
	vc.Spec.Infrastructure.Mode = v1alpha1.InfraModeVCluster
	vc.Spec.Infrastructure.KubeconfigSecretRef = nil
	if name, _ := r.resolveKubeconfigRef(vc); name != "vc-aks-access" {
		t.Errorf("a vcluster plane resolves to %s, want vc-aks-access", name)
	}
	adopt := testDataPlane()
	adopt.Spec.Infrastructure.KubeconfigSecretRef = &v1alpha1.NamedRef{Name: "theirs"}
	if name, _ := r.resolveKubeconfigRef(adopt); name != "theirs" {
		t.Errorf("an adopted plane resolves to %s, want the referenced Secret", name)
	}
}

// A GKE kubeconfig has no credential; the controller must reach the plane with
// a Google token minted from the platform's service-account key.
func TestAGKEKubeconfigIsGivenAGoogleToken(t *testing.T) {
	tokenEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"google-tok","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenEndpoint.Close()
	var sawAuth string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sawAuth = req.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.6-gke"}`))
	}))
	defer apiServer.Close()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	saKey, _ := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "p", "private_key_id": "k",
		"private_key": string(pemKey), "client_email": "adhar@p.iam.gserviceaccount.com",
		"token_uri": tokenEndpoint.URL,
	})
	r := &DataPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(identityScheme(t)).WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: gcpCredentialsSecret, Namespace: controlPlaneNamespace},
		Data:       map[string][]byte{gcpCredentialsKey: saKey},
	}).Build()}

	cfg, err := clientcmd.RESTConfigFromKubeConfig([]byte(strings.Replace(gkeKubeconfig, "SERVER", apiServer.URL, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if carriesCredential(cfg) {
		t.Fatal("the GKE kubeconfig reads as carrying a credential; nothing would be added")
	}
	if err := r.withProviderCredential(context.Background(), compositePlane("gcp"), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.TLSClientConfig = rest.TLSClientConfig{Insecure: true}
	rc, err := rest.UnversionedRESTClientFor(withCodecs(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Get().AbsPath("/version").Do(context.Background()).Error(); err != nil {
		t.Fatal(err)
	}
	if sawAuth != "Bearer google-tok" {
		t.Errorf("the plane's API server saw Authorization %q, want the Google token", sawAuth)
	}

	// Any other cloud's credential-less kubeconfig is reported, never tried anonymously.
	cfg2, _ := clientcmd.RESTConfigFromKubeConfig([]byte(strings.Replace(gkeKubeconfig, "SERVER", apiServer.URL, 1)))
	if err := r.withProviderCredential(context.Background(), compositePlane("aws"), cfg2); err == nil {
		t.Error("an AWS kubeconfig with no credential was accepted")
	}
}

// The plane identity is a ServiceAccount bound to cluster-admin with a token
// Secret; until the plane's token controller fills it in, the DataPlane waits
// and says why.
func TestThePlaneIdentityWaitsForItsTokenThenReturnsIt(t *testing.T) {
	plane := fake.NewClientBuilder().WithScheme(identityScheme(t)).Build()
	ctx := context.Background()

	tok, err := ensurePlaneServiceAccountToken(ctx, plane)
	reason, waiting := asWaiting(err)
	if tok != "" || !waiting || !strings.Contains(reason, "token") {
		t.Fatalf("before the token is minted: token=%q err=%v, want a waiting reason about the token", tok, err)
	}
	crb := &rbacv1.ClusterRoleBinding{}
	if err := plane.Get(ctx, client.ObjectKey{Name: planeIdentityName}, crb); err != nil {
		t.Fatal(err)
	}
	if crb.RoleRef.Name != "cluster-admin" || len(crb.Subjects) != 1 ||
		crb.Subjects[0].Name != planeIdentityName || crb.Subjects[0].Namespace != planeIdentityNamespace {
		t.Errorf("the plane identity is bound as %+v to %+v", crb.RoleRef, crb.Subjects)
	}
	s := &corev1.Secret{}
	if err := plane.Get(ctx, client.ObjectKey{Namespace: planeIdentityNamespace, Name: planeIdentityTokenName}, s); err != nil {
		t.Fatal(err)
	}
	if s.Type != corev1.SecretTypeServiceAccountToken || s.Annotations[corev1.ServiceAccountNameKey] != planeIdentityName {
		t.Errorf("the token Secret is %s for %q; the plane would never mint it", s.Type, s.Annotations[corev1.ServiceAccountNameKey])
	}

	s.Data = map[string][]byte{corev1.ServiceAccountTokenKey: []byte("sa-token")}
	if err := plane.Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	if tok, err := ensurePlaneServiceAccountToken(ctx, plane); err != nil || tok != "sa-token" {
		t.Errorf("once minted: token=%q err=%v", tok, err)
	}
}

// Before the composition has published anything, the reason says so.
func TestAPlaneWithNoKubeconfigYetSaysWhatItWaitsFor(t *testing.T) {
	r := &DataPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(identityScheme(t)).Build(), Scheme: identityScheme(t)}
	err := r.bootstrapPlaneIdentity(context.Background(), compositePlane("gcp"), "gke-jkt-kubeconfig")
	if reason, ok := asWaiting(err); !ok || !strings.Contains(reason, "gke-jkt-kubeconfig") {
		t.Errorf("err = %v, want a waiting reason naming the Secret", err)
	}
}

func withCodecs(cfg *rest.Config) *rest.Config {
	c := rest.CopyConfig(cfg)
	c.GroupVersion = &corev1.SchemeGroupVersion
	c.NegotiatedSerializer = kscheme.Codecs.WithoutConversion()
	return c
}
