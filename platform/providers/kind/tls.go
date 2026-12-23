package kind

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/k8s"
	"adhar-io/adhar/platform/logger"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	certificateOrgName     = "adhar.io"
	certificateValidLength = time.Hour * 8766
	argocdTLSSecretName    = "argocd-server-tls"
)

func createCertificateAndKeySecret(ctx context.Context, kubeClient client.Client, name, namespace string, cert, key []byte) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       cert,
			corev1.TLSPrivateKeyKey: key,
		},
	}
	err := kubeClient.Create(ctx, secret)
	if err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	return nil
}

// updateSecretData makes an existing Secret hold want's data, writing only when
// it differs: a re-run with the same certificate changes nothing, a re-issued
// one reaches every copy.
func updateSecretData(ctx context.Context, kubeClient client.Client, want *corev1.Secret) error {
	have := &corev1.Secret{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(want), have); err != nil {
		return err
	}
	same := len(have.Data) == len(want.Data)
	for k, v := range want.Data {
		if !bytes.Equal(have.Data[k], v) {
			same = false
		}
	}
	if same {
		return nil
	}
	have.Data = want.Data
	return kubeClient.Update(ctx, have)
}

// RefreshLocalPlatformCertificate brings a RUNNING local cluster's platform
// certificate up to the names it must carry now (PlatformCertificateSANs). It
// runs before SetupSelfSignedCertificate on every local `adhar up`, which only
// ever creates: a cluster made before the environment wildcards existed kept
// serving `*.<host>` alone, and every `<app>.<env>.<host>` route failed in the
// browser (2026-12-24).
//
// The new certificate comes from the SAME local CA, so the root kube-apiserver
// trusts through --oidc-ca-file does not change; a certificate from anywhere
// else is left alone, with a warning, because replacing it would split the two.
// Local (Kind) clusters only: a cloud platform's certificate is cert-manager's.
func RefreshLocalPlatformCertificate(ctx context.Context, kubeClient client.Client, config v1alpha1.BuildCustomizationSpec) error {
	sans := PlatformCertificateSANs(config)
	running, _, err := getIngressCertificateAndKey(ctx, kubeClient, globals.SelfSignedCertSecretName, globals.AdharSystemNamespace)
	if k8serrors.IsNotFound(err) {
		return nil // a new cluster: SetupSelfSignedCertificate creates it with every name
	}
	if err != nil {
		return fmt.Errorf("reading the platform certificate: %w", err)
	}
	if certificateCoversSANs(running, sans) {
		return nil
	}
	cert, key, ok, err := reissueFromLocalCA(PlatformPKIDirName, sans, running, time.Now())
	if err != nil {
		return err
	}
	if !ok {
		logger.Warnf("The platform certificate does not cover %v, so those addresses fail in the browser; `adhar up --recreate` issues one that does", missingSANs(running, sans))
		return nil
	}
	for _, s := range []*corev1.Secret{
		{
			ObjectMeta: metav1.ObjectMeta{Name: globals.SelfSignedCertSecretName, Namespace: globals.AdharSystemNamespace},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: cert, corev1.TLSPrivateKeyKey: key},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: argocdTLSSecretName, Namespace: globals.AdharSystemNamespace},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: cert, corev1.TLSPrivateKeyKey: key},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: globals.SelfSignedCertCMName, Namespace: corev1.NamespaceDefault},
			Data:       map[string][]byte{globals.SelfSignedCertCMKeyName: cert},
		},
	} {
		if err := updateSecretData(ctx, kubeClient, s); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("updating secret %s/%s: %w", s.Namespace, s.Name, err)
		}
	}
	logger.Debugf("re-issued the platform certificate for %v from the local CA", sans)
	return nil
}

func createIngressCertificateSecret(ctx context.Context, kubeClient client.Client, cert []byte) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      globals.SelfSignedCertCMName,
			Namespace: corev1.NamespaceDefault,
		},
		Data: map[string][]byte{
			globals.SelfSignedCertCMKeyName: cert,
		},
	}
	err := kubeClient.Create(ctx, secret)
	if err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("creating configmap for certificate: %w", err)
	}
	return nil
}

func getIngressCertificateAndKey(ctx context.Context, kubeClient client.Client, name, namespace string) ([]byte, []byte, error) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeTLS,
	}

	err := kubeClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)
	if err != nil {
		return nil, nil, err
	}
	cert, ok := secret.Data[corev1.TLSCertKey]
	if !ok {
		return nil, nil, fmt.Errorf("key %s not found in secret %s", corev1.TLSCertKey, name)
	}
	privateKey, ok := secret.Data[corev1.TLSPrivateKeyKey]
	if !ok {
		return nil, nil, fmt.Errorf("key %s not found in secret %s", corev1.TLSPrivateKeyKey, name)
	}

	return cert, privateKey, nil
}

func getOrCreateIngressCertificateAndKey(ctx context.Context, kubeClient client.Client, name, namespace string, sans []string) ([]byte, []byte, error) {
	c, p, err := getIngressCertificateAndKey(ctx, kubeClient, name, namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			cert, privateKey, cErr := createSelfSignedCertificate(sans)
			if cErr != nil {
				return nil, nil, cErr
			}

			cErr = createCertificateAndKeySecret(ctx, kubeClient, name, namespace, cert, privateKey)
			if cErr != nil {
				return nil, nil, fmt.Errorf("creating secret %s: %w", name, err)
			}
			return cert, privateKey, nil
		} else {
			return nil, nil, fmt.Errorf("getting secret %s: %w", name, err)
		}
	}
	return c, p, nil
}

func createSelfSignedCertificate(sans []string) ([]byte, []byte, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating private key: %w", err)
	}

	keyUsage := x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign
	notBefore := time.Now()
	notAfter := notBefore.Add(certificateValidLength)

	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("generating certificate serial number: %w", err)
	}

	cert := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{certificateOrgName},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              keyUsage,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              sans,
	}

	certBytes, err := x509.CreateCertificate(rand.Reader, &cert, &cert, &privateKey.PublicKey, privateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("creating certificate: %w", err)
	}

	var certB bytes.Buffer
	var keyB bytes.Buffer
	err = pem.Encode(io.Writer(&certB), &pem.Block{Type: "CERTIFICATE", Bytes: certBytes})
	if err != nil {
		return nil, nil, fmt.Errorf("encoding cert: %w", err)
	}

	certOut, err := io.ReadAll(&certB)
	if err != nil {
		return nil, nil, fmt.Errorf("reading buffer: %w", err)
	}

	privateKeyBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal private key: %w", err)
	}

	err = pem.Encode(io.Writer(&keyB), &pem.Block{Type: "PRIVATE KEY", Bytes: privateKeyBytes})
	if err != nil {
		return nil, nil, fmt.Errorf("encoding private key: %w", err)
	}
	privateKeyOut, err := io.ReadAll(&keyB)
	if err != nil {
		return nil, nil, fmt.Errorf("reading buffer: %w", err)
	}

	return certOut, privateKeyOut, nil
}

func SetupSelfSignedCertificate(ctx context.Context, kubeclient client.Client, config v1alpha1.BuildCustomizationSpec) ([]byte, error) {
	if err := k8s.EnsureNamespace(ctx, kubeclient, globals.AdharSystemNamespace); err != nil {
		return nil, err
	}

	if err := k8s.EnsureNamespace(ctx, kubeclient, globals.AdharSystemNamespace); err != nil {
		return nil, err
	}

	sans := PlatformCertificateSANs(config)

	logger.Debug("Creating/getting certificate")
	// Adopt the certificate pre-generated on disk before cluster creation (it
	// is mounted into the node as the API server's OIDC CA), so the Secret the
	// Gateway serves and the CA the API server trusts are the same material.
	cert, privateKey, err := getOrCreateIngressCertificateAndKeyFromDisk(
		ctx, kubeclient, globals.SelfSignedCertSecretName, globals.AdharSystemNamespace, sans, PlatformPKIDirName)
	if err != nil {
		return nil, err
	}

	logger.Debug("Creating secret for certificate")
	err = createIngressCertificateSecret(ctx, kubeclient, cert)
	if err != nil {
		return nil, err
	}

	logger.Debug("Creating secret for ArgoCD server")
	err = createCertificateAndKeySecret(ctx, kubeclient, argocdTLSSecretName, globals.AdharSystemNamespace, cert, privateKey)
	if err != nil {
		return nil, err
	}
	return cert, nil
}

// PlatformPKIDirName is the host directory (relative to the working dir) that
// holds the pre-generated platform certificate. It is mounted into the Kind
// node so kube-apiserver can trust the Keycloak issuer for OIDC
// (--oidc-ca-file) from its very first start — the API server refuses to boot
// if that file is missing, so the certificate cannot be generated later.
const PlatformPKIDirName = ".adhar/pki"

// PlatformCertFileName / PlatformKeyFileName are the file names inside
// PlatformPKIDirName, and inside the node at NodePKIPath.
const (
	PlatformCertFileName = "tls.crt"
	PlatformKeyFileName  = "tls.key"
	// NodePKIPath is where PlatformPKIDirName is mounted inside the node.
	NodePKIPath = "/etc/adhar/pki"
)

// EnsurePlatformCertificateOnDisk generates the platform certificate and key
// into dir when absent and returns them. Idempotent: an existing pair is
// reused so the API server's CA file and the adhar-controlplane Secret always hold the
// same material. Called before cluster creation (see cluster.Reconcile).
func EnsurePlatformCertificateOnDisk(dir string, sans []string) ([]byte, []byte, error) {
	certPath := filepath.Join(dir, PlatformCertFileName)
	keyPath := filepath.Join(dir, PlatformKeyFileName)

	cert, cErr := os.ReadFile(certPath)
	key, kErr := os.ReadFile(keyPath)
	if cErr == nil && kErr == nil && len(cert) > 0 && len(key) > 0 {
		// The cached pair is only usable if it actually covers the names being
		// asked for. It used to be returned unconditionally, so a certificate
		// generated for a previous cluster was installed on the next one whatever
		// its hostname: a cloud platform on cloud.adhar.io served a certificate
		// for adhar.localtest.me left behind by a local run. Browsers complain,
		// but the real damage is server-side — Coder's OIDC discovery against
		// Keycloak failed with "certificate is valid for adhar.localtest.me, not
		// keycloak.cloud.adhar.io" and the workspace service never started. A
		// hostname mismatch cannot be worked around by trusting the CA.
		if certificateCoversSANs(cert, sans) {
			return cert, key, nil
		}
		// Debug, not info: this is a cache MISS on a path that handles it — the
		// next few lines generate and cache a correct certificate, and the operator
		// has nothing to do about it. What prevents the bug described above is the
		// certificateCoversSANs check, not this line; it only narrated the miss, and
		// it narrated it on every `adhar up` whose host differed from the last one.
		logger.Debugf("cached platform certificate in %s does not cover %v; generating a new one", dir, sans)
	}

	cert, key, err := createSelfSignedCertificate(sans)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("creating pki dir %s: %w", dir, err)
	}
	if err := os.WriteFile(certPath, cert, 0o644); err != nil {
		return nil, nil, fmt.Errorf("writing %s: %w", certPath, err)
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		return nil, nil, fmt.Errorf("writing %s: %w", keyPath, err)
	}
	return cert, key, nil
}

// certificateCoversSANs reports whether a PEM certificate is valid for every
// name required. A wildcard in the certificate satisfies a matching wildcard or
// a single label beneath it.
func certificateCoversSANs(pemBytes []byte, sans []string) bool {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return false
	}
	parsed, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	for _, want := range sans {
		if !certificateHasName(parsed, want) {
			return false
		}
	}
	return true
}

// certificateHasName reports whether one required name is covered, checking the
// IP SANs too so a certificate pinned to an address still matches.
func certificateHasName(cert *x509.Certificate, want string) bool {
	if ip := net.ParseIP(want); ip != nil {
		for _, have := range cert.IPAddresses {
			if have.Equal(ip) {
				return true
			}
		}
		return false
	}
	// A wildcard request is only satisfied by the same wildcard; verifying a
	// literal "*.example.com" against Go's hostname matcher would never match.
	if strings.HasPrefix(want, "*.") {
		for _, have := range cert.DNSNames {
			if strings.EqualFold(have, want) {
				return true
			}
		}
		return false
	}
	return cert.VerifyHostname(want) == nil
}

// PlatformCertificateSANs returns the SANs the platform certificate must carry
// for the given build configuration.
//
// Besides the host and its wildcard it names `*.<env>.<host>` for every route
// environment: an application's environment hostname is
// `<app>.<env>.<host>`, two labels below the host, and a wildcard covers one,
// so `*.<host>` alone left every app route (transaction-service.dev.…) with a
// name mismatch the browser refuses whatever CA it trusts (2026-12-24). The
// Gateway already listens on `*.<env>.<host>`; this is the same list the cloud
// certificate is issued for (RouteEnvironments).
func PlatformCertificateSANs(config v1alpha1.BuildCustomizationSpec) []string {
	host := globals.DefaultHostName
	if config.Host != "" {
		host = config.Host
	}
	hosts := []string{host}
	if config.IngressHost != host && config.IngressHost != "" {
		hosts = append(hosts, config.IngressHost)
	}
	route := config
	route.Host = host
	var sans []string
	for _, h := range hosts {
		sans = append(sans, h, "*."+h)
		for _, env := range route.RouteEnvironments() {
			sans = append(sans, fmt.Sprintf("*.%s.%s", env, h))
		}
	}
	return sans
}

// getOrCreateIngressCertificateAndKeyFromDisk behaves like
// getOrCreateIngressCertificateAndKey but, when the Secret does not exist yet,
// seeds it from the certificate pre-generated in pkiDir instead of minting a
// fresh one. Falls back to generating when the directory holds nothing.
func getOrCreateIngressCertificateAndKeyFromDisk(ctx context.Context, kubeClient client.Client, name, namespace string, sans []string, pkiDir string) ([]byte, []byte, error) {
	c, p, err := getIngressCertificateAndKey(ctx, kubeClient, name, namespace)
	if err == nil {
		return c, p, nil
	}
	if !k8serrors.IsNotFound(err) {
		return nil, nil, fmt.Errorf("getting secret %s: %w", name, err)
	}

	cert, privateKey, cErr := EnsurePlatformCertificateOnDisk(pkiDir, sans)
	if cErr != nil {
		return nil, nil, cErr
	}
	if cErr = createCertificateAndKeySecret(ctx, kubeClient, name, namespace, cert, privateKey); cErr != nil {
		return nil, nil, fmt.Errorf("creating secret %s: %w", name, cErr)
	}
	return cert, privateKey, nil
}
