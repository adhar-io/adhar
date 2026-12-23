package kind

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// An application's environment route is `<app>.<env>.<host>`, two labels below
// the host. `*.<host>` does not cover it, and on 2026-12-24 every app route of
// the local platform failed in the browser with a name mismatch.
var appRoutes = []string{
	"transaction-service.dev.adhar.localtest.me",
	"transaction-service.test.adhar.localtest.me",
	"transaction-service.prod.adhar.localtest.me",
}

func leafOf(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("no certificate in PEM")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

func TestThePlatformCertificateCoversEveryEnvironmentsAppRoutes(t *testing.T) {
	for _, cfg := range []v1alpha1.BuildCustomizationSpec{{}, {Host: globals.DefaultHostName}} {
		isolateLocalCA(t)
		cert, _, err := EnsureLocalPlatformCertificateOnDisk(t.TempDir(), PlatformCertificateSANs(cfg))
		if err != nil {
			t.Fatal(err)
		}
		leaf := leafOf(t, cert)
		for _, name := range append([]string{"adhar.localtest.me", "console.adhar.localtest.me"}, appRoutes...) {
			if err := leaf.VerifyHostname(name); err != nil {
				t.Errorf("host %q: certificate does not cover %s: %v", cfg.Host, name, err)
			}
		}
	}
}

func TestAnEnvironmentNamedLikeTheHostGetsNoRepeatedLabel(t *testing.T) {
	// The same rule as the Gateway listeners and the cloud certificate: a host
	// whose first label IS an environment does not get *.test.test.<zone>.
	sans := PlatformCertificateSANs(v1alpha1.BuildCustomizationSpec{Host: "test.example.dev"})
	for _, s := range sans {
		if s == "*.test.test.example.dev" {
			t.Fatalf("SANs %v repeat the environment label", sans)
		}
	}
	for _, want := range []string{"*.dev.test.example.dev", "*.prod.test.example.dev"} {
		found := false
		for _, s := range sans {
			found = found || s == want
		}
		if !found {
			t.Errorf("SANs %v lack %s", sans, want)
		}
	}
}

func fakeCertClient(t *testing.T, cert, key []byte) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	tlsSecret := func(name string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: globals.AdharSystemNamespace},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: cert, corev1.TLSPrivateKeyKey: key},
		}
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		tlsSecret(globals.SelfSignedCertSecretName),
		tlsSecret(argocdTLSSecretName),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: globals.SelfSignedCertCMName, Namespace: corev1.NamespaceDefault},
			Data:       map[string][]byte{globals.SelfSignedCertCMKeyName: cert},
		},
	).Build()
}

func secretData(t *testing.T, c client.Client, namespace, name, key string) []byte {
	t.Helper()
	s := &corev1.Secret{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, s); err != nil {
		t.Fatal(err)
	}
	return s.Data[key]
}

func TestARunningClustersCertificateGainsTheAppRouteNames(t *testing.T) {
	home := isolateLocalCA(t)
	t.Chdir(t.TempDir())
	// The cluster was made with the certificate every local cluster had before.
	oldCert, oldKey, err := EnsureLocalPlatformCertificateOnDisk(PlatformPKIDirName, localSANs)
	if err != nil {
		t.Fatal(err)
	}
	c := fakeCertClient(t, oldCert, oldKey)

	if err := RefreshLocalPlatformCertificate(context.Background(), c, v1alpha1.BuildCustomizationSpec{}); err != nil {
		t.Fatal(err)
	}

	served := secretData(t, c, globals.AdharSystemNamespace, globals.SelfSignedCertSecretName, corev1.TLSCertKey)
	leaf := leafOf(t, served)
	for _, name := range appRoutes {
		if err := leaf.VerifyHostname(name); err != nil {
			t.Errorf("the refreshed certificate does not cover %s: %v", name, err)
		}
	}
	// Same root: kube-apiserver's --oidc-ca-file still trusts it.
	ca, err := loadLocalCA(filepath.Join(home, ".adhar", "ca"))
	if err != nil || ca == nil {
		t.Fatalf("loading the local CA: %v", err)
	}
	if err := leaf.CheckSignatureFrom(ca.cert); err != nil {
		t.Errorf("the refreshed certificate is not from the cluster's CA: %v", err)
	}
	if bytes.Equal(secretData(t, c, globals.AdharSystemNamespace, globals.SelfSignedCertSecretName, corev1.TLSPrivateKeyKey), oldKey) {
		t.Error("the key was not replaced with the new certificate's")
	}
	// Every copy follows, and so does the file the node mounts.
	if got := secretData(t, c, globals.AdharSystemNamespace, argocdTLSSecretName, corev1.TLSCertKey); !bytes.Equal(got, served) {
		t.Error("argocd-server-tls still holds the old certificate")
	}
	if got := secretData(t, c, corev1.NamespaceDefault, globals.SelfSignedCertCMName, globals.SelfSignedCertCMKeyName); !bytes.Equal(got, served) {
		t.Error("the default-namespace copy still holds the old certificate")
	}
	onDisk, err := os.ReadFile(filepath.Join(PlatformPKIDirName, PlatformCertFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, served) {
		t.Error("the certificate on disk and the one served differ")
	}
}

func TestACertificateFromAnotherIssuerIsLeftAlone(t *testing.T) {
	isolateLocalCA(t)
	t.Chdir(t.TempDir())
	// Self-signed (ADHAR_LOCAL_TLS=self-signed, or another machine's CA): it is
	// the apiserver's OIDC trust root, so a new one would break sign-in.
	cert, key, err := createSelfSignedCertificate(localSANs)
	if err != nil {
		t.Fatal(err)
	}
	c := fakeCertClient(t, cert, key)
	if err := RefreshLocalPlatformCertificate(context.Background(), c, v1alpha1.BuildCustomizationSpec{}); err != nil {
		t.Fatal(err)
	}
	if got := secretData(t, c, globals.AdharSystemNamespace, globals.SelfSignedCertSecretName, corev1.TLSCertKey); !bytes.Equal(got, cert) {
		t.Error("a certificate the local CA did not issue was replaced")
	}
}

func TestACertificateThatCoversEverythingIsNotRewritten(t *testing.T) {
	isolateLocalCA(t)
	t.Chdir(t.TempDir())
	cert, key, err := EnsureLocalPlatformCertificateOnDisk(PlatformPKIDirName, PlatformCertificateSANs(v1alpha1.BuildCustomizationSpec{}))
	if err != nil {
		t.Fatal(err)
	}
	c := fakeCertClient(t, cert, key)
	before := &corev1.Secret{}
	_ = c.Get(context.Background(), client.ObjectKey{Namespace: globals.AdharSystemNamespace, Name: globals.SelfSignedCertSecretName}, before)
	if err := RefreshLocalPlatformCertificate(context.Background(), c, v1alpha1.BuildCustomizationSpec{}); err != nil {
		t.Fatal(err)
	}
	after := &corev1.Secret{}
	_ = c.Get(context.Background(), client.ObjectKey{Namespace: globals.AdharSystemNamespace, Name: globals.SelfSignedCertSecretName}, after)
	if after.ResourceVersion != before.ResourceVersion {
		t.Error("a certificate that already covers every name was rewritten")
	}
}
