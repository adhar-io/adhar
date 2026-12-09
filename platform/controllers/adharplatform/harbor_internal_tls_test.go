package adharplatform

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pemCert(t *testing.T, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// mintFunction is the mint() shell function of the Harbor internal-TLS Job.
func mintFunction(t *testing.T) string {
	b, err := os.ReadFile(filepath.Join("..", "..", "stack", "packages", "application", "harbor", "manifests", "10-internal-tls-certs.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "mint() {")
	if i < 0 {
		t.Fatal("the internal-TLS Job has no mint() function")
	}
	j := strings.Index(s[i:], "\n              }\n")
	if j < 0 {
		t.Fatal("cannot find the end of mint()")
	}
	return s[i : i+j+len("\n              }\n")]
}

// The core certificate names harbor-core's ClusterIP, which follows the
// cluster's Service range. A certificate the Job minted for the old address
// (10.96.222.222, before the GKE fix) was kept because only its CA was checked,
// so nodes dialling 34.118.224.222 would fail TLS. A certificate that no longer
// names every requested address must be replaced; one that does is kept.
func TestHarborInternalTLSReplacesACertificateForAnOldAddress(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not available")
	}
	caKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "harbor-ca"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(ip string) []byte {
		k, _ := rsa.GenerateKey(rand.Reader, 2048)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "harbor-core"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
		if ip != "" { // "" = a certificate with no SANs at all
			tmpl.DNSNames = []string{"harbor-core", "localhost"}
			tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP(ip)}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caTmpl, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return pemCert(t, der)
	}
	caPEM := pemCert(t, caDER)
	caKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(caKey)})
	sans := "DNS:harbor-core,DNS:localhost,IP:127.0.0.1,IP:34.118.224.222"

	run := func(leafIP string) string {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600)
		_ = os.WriteFile(filepath.Join(dir, "ca.key"), caKeyPEM, 0o600)
		_ = os.WriteFile(filepath.Join(dir, "have-ca.b64"), []byte(base64.StdEncoding.EncodeToString(caPEM)), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "have-tls.b64"), []byte(base64.StdEncoding.EncodeToString(leaf(leafIP))), 0o600)
		bin := filepath.Join(dir, "bin")
		_ = os.MkdirAll(bin, 0o755)
		fake := `#!/bin/bash
echo "$*" >> "$KLOG"
case "$*" in
  *"get secret"*"ca\.crt"*) cat "$FAKEDIR/have-ca.b64" ;;
  *"get secret"*"tls\.crt"*) cat "$FAKEDIR/have-tls.b64" ;;
  *"get secret"*) exit 0 ;;
  *) exit 0 ;;
esac
`
		_ = os.WriteFile(filepath.Join(bin, "kubectl"), []byte(fake), 0o755)
		script := "set -euo pipefail\nNS=adhar-system\nRESTART=\nCA_FP=$(openssl x509 -in ca.crt -noout -fingerprint -sha256)\n" +
			mintFunction(t) + "\nmint core '" + sans + "'\necho \"RESTART=$RESTART\"\n"
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "KLOG="+filepath.Join(dir, "klog"), "FAKEDIR="+dir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("mint failed: %v\n%s", err, out)
		}
		klog, _ := os.ReadFile(filepath.Join(dir, "klog"))
		return string(out) + "\n" + string(klog)
	}

	old := run("10.96.222.222")
	if !strings.Contains(old, "delete secret harbor-core-internal-tls") || !strings.Contains(old, "RESTART= core") {
		t.Errorf("a certificate for the old ClusterIP was kept:\n%s", old)
	}
	// No SAN at all: grep finds nothing under pipefail, and the Job must
	// replace the certificate rather than exit.
	if none := run(""); !strings.Contains(none, "delete secret harbor-core-internal-tls") {
		t.Errorf("a certificate with no SANs was kept:\n%s", none)
	}
	cur := run("34.118.224.222")
	if strings.Contains(cur, "delete secret") || !strings.Contains(cur, "keeping") {
		t.Errorf("a certificate naming every requested address was replaced:\n%s", cur)
	}
}
