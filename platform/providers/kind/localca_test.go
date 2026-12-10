package kind

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var localSANs = []string{"adhar.localtest.me", "*.adhar.localtest.me"}

// isolateLocalCA points HOME (adhar's CA) and CAROOT (mkcert's) at empty temp
// directories, so no test touches or trusts the real machine's CAs.
func isolateLocalCA(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CAROOT", filepath.Join(t.TempDir(), "mkcert-none"))
	t.Setenv(LocalTLSEnv, "")
	return home
}

// newFakeMkcertCA writes a root CA laid out the way mkcert writes its own
// (rootCA.pem + a PKCS#8 RSA rootCA-key.pem, no name constraints) into CAROOT.
func newFakeMkcertCA(t *testing.T) *x509.Certificate {
	t.Helper()
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(7),
		Subject:               pkix.Name{Organization: []string{"mkcert development CA"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	writeFile(t, filepath.Join(dir, localCACertFile), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	writeFile(t, filepath.Join(dir, localCAKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o400)
	t.Setenv("CAROOT", dir)
	root, _ := x509.ParseCertificate(der)
	return root
}

func writeFile(t *testing.T, path string, b []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, b, mode); err != nil {
		t.Fatal(err)
	}
}

func pemCerts(t *testing.T, b []byte) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	for {
		var block *pem.Block
		block, b = pem.Decode(b)
		if block == nil {
			return out
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
}

// With nothing installed, `adhar up` creates its own CA and the platform
// certificate is a LEAF it signed — what a browser that trusts the CA accepts.
// tls.crt carries the root too, because the apiserver's --oidc-ca-file,
// containerd's hosts.toml and every package that copies tls.crt as its trust
// bundle need a real root in it.
func TestLocalCertificateIsSignedByAnAutomaticallyCreatedCA(t *testing.T) {
	home := isolateLocalCA(t)
	pki := t.TempDir()

	certPEM, keyPEM, err := EnsureLocalPlatformCertificateOnDisk(pki, localSANs)
	if err != nil {
		t.Fatal(err)
	}
	caDir := filepath.Join(home, ".adhar", "ca")
	ca, err := loadLocalCA(caDir)
	if err != nil || ca == nil {
		t.Fatalf("no CA was created in %s: %v", caDir, err)
	}
	if fi, err := os.Stat(filepath.Join(caDir, localCAKeyFile)); err != nil || fi.Mode().Perm() != 0o400 {
		t.Errorf("CA key permissions: %v %v, want 0400", fi.Mode().Perm(), err)
	}

	certs := pemCerts(t, certPEM)
	if len(certs) != 2 {
		t.Fatalf("tls.crt holds %d certificates, want the leaf and the root", len(certs))
	}
	leaf := certs[0]
	if leaf.IsCA {
		t.Error("the served certificate is a CA; browsers expect a leaf under the trusted root")
	}
	if !certs[1].Equal(ca.cert) {
		t.Error("the second certificate in tls.crt is not the local root")
	}
	if d := leaf.NotAfter.Sub(leaf.NotBefore); d > 825*24*time.Hour {
		t.Errorf("leaf is valid for %v; Apple rejects TLS certificates valid for more than 825 days", d)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	for _, name := range []string{"adhar.localtest.me", "argocd.adhar.localtest.me", "keycloak.adhar.localtest.me"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots}); err != nil {
			t.Errorf("%s does not verify against the local root: %v", name, err)
		}
	}
	bundle := x509.NewCertPool()
	bundle.AppendCertsFromPEM(certPEM)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "gitea.adhar.localtest.me", Roots: bundle}); err != nil {
		t.Errorf("tls.crt does not work as a trust bundle: %v", err)
	}
	signer, err := parseSigner(keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if pub, ok := signer.Public().(interface{ Equal(crypto.PublicKey) bool }); !ok || !pub.Equal(leaf.PublicKey) {
		t.Error("tls.key does not match the leaf certificate")
	}
	// The CA key never lands in the pki dir (mounted into the node).
	caKey, _ := os.ReadFile(filepath.Join(caDir, localCAKeyFile))
	entries, _ := os.ReadDir(pki)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(pki, e.Name()))
		if bytes.Contains(b, bytes.TrimSpace(caKey)) {
			t.Errorf("%s contains the CA private key", e.Name())
		}
	}
	if len(entries) != 2 {
		t.Errorf("pki dir holds %d files, want tls.crt and tls.key only", len(entries))
	}

	// Stable: the next cluster creation reuses the same CA and the same pair.
	again, againKey, err := EnsureLocalPlatformCertificateOnDisk(pki, localSANs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, certPEM) || !bytes.Equal(againKey, keyPEM) {
		t.Error("a valid locally signed certificate was re-issued instead of reused")
	}
}

// adhar's CA is created and trusted without the user choosing to, and its key
// sits unencrypted in the home directory: it must not be able to sign for any
// site but the local platform's.
func TestTheAutomaticCAIsNameConstrainedToLocalHosts(t *testing.T) {
	isolateLocalCA(t)
	if _, _, err := EnsureLocalPlatformCertificateOnDisk(t.TempDir(), localSANs); err != nil {
		t.Fatal(err)
	}
	ca, err := loadLocalCA(adharCADir())
	if err != nil || ca == nil {
		t.Fatal(err)
	}
	if !ca.cert.PermittedDNSDomainsCritical || len(ca.cert.PermittedDNSDomains) == 0 {
		t.Fatal("the automatic CA carries no critical name constraints")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	for _, foreign := range []string{"bank.example.com", "github.com", "localtest.me.evil.com"} {
		pemBytes, _, err := signLocalLeaf(ca, []string{foreign}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		leaf := pemCerts(t, pemBytes)[0]
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: foreign, Roots: roots}); err == nil {
			t.Errorf("a certificate for %s signed by the automatic CA verifies", foreign)
		}
	}
	// A custom host given at creation is inside the constraints.
	if got := permittedDomains([]string{"dev.example.test", "*.dev.example.test"}); !caPermitsName(got, "argocd.dev.example.test") {
		t.Errorf("permittedDomains %v does not cover the configured host", got)
	}
}

// A host outside what the existing CA may sign falls back to self-signed rather
// than issuing a certificate no browser would accept.
func TestAHostOutsideTheCAConstraintsFallsBackToSelfSigned(t *testing.T) {
	isolateLocalCA(t)
	if _, _, err := EnsureLocalPlatformCertificateOnDisk(t.TempDir(), localSANs); err != nil {
		t.Fatal(err)
	}
	other := []string{"platform.example.org", "*.platform.example.org"}
	certPEM, _, err := EnsureLocalPlatformCertificateOnDisk(t.TempDir(), other)
	if err != nil {
		t.Fatal(err)
	}
	c := pemCerts(t, certPEM)
	if len(c) != 1 || c[0].CheckSignatureFrom(c[0]) != nil {
		t.Error("a host outside the CA's constraints was not given a self-signed certificate")
	}
}

// mkcert users keep their one CA.
func TestAnExistingMkcertCAIsPreferred(t *testing.T) {
	home := isolateLocalCA(t)
	root := newFakeMkcertCA(t)
	certPEM, _, err := EnsureLocalPlatformCertificateOnDisk(t.TempDir(), localSANs)
	if err != nil {
		t.Fatal(err)
	}
	if pemCerts(t, certPEM)[0].CheckSignatureFrom(root) != nil {
		t.Error("the certificate is not signed by the mkcert CA")
	}
	if _, err := os.Stat(filepath.Join(home, ".adhar", "ca")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a second CA was created although mkcert's exists")
	}
}

// A machine that ran `adhar up` before this has a self-signed pair cached; the
// next cluster creation must replace it, or the browser keeps warning.
func TestACachedSelfSignedCertificateIsReissued(t *testing.T) {
	isolateLocalCA(t)
	pki := t.TempDir()
	old, _, err := EnsurePlatformCertificateOnDisk(pki, localSANs)
	if err != nil {
		t.Fatal(err)
	}
	now, _, err := EnsureLocalPlatformCertificateOnDisk(pki, localSANs)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(now, old) || len(pemCerts(t, now)) != 2 {
		t.Fatal("the cached self-signed certificate was kept")
	}
}

func TestALocalCertificateNearExpiryOrForOtherNamesIsReissued(t *testing.T) {
	newFakeMkcertCA(t)
	ca, err := loadLocalCA(os.Getenv("CAROOT"))
	if err != nil || ca == nil {
		t.Fatalf("loading the fake CA: %v", err)
	}
	pki := t.TempDir()
	start := time.Now()
	first, _, err := ensureLocalCASignedOnDisk(pki, localSANs, ca, start)
	if err != nil {
		t.Fatal(err)
	}
	late, _, _ := ensureLocalCASignedOnDisk(pki, localSANs, ca, start.Add(localLeafValidity-10*24*time.Hour))
	if bytes.Equal(late, first) {
		t.Error("a certificate ten days from expiry was reused")
	}
	other, _, _ := ensureLocalCASignedOnDisk(pki, []string{"dev.example.test", "*.dev.example.test"}, ca, start)
	if bytes.Equal(other, late) || !certificateCoversSANs(other, []string{"*.dev.example.test"}) {
		t.Error("a certificate for another host was reused")
	}
}

func TestLocalTLSCanBeKeptSelfSigned(t *testing.T) {
	home := isolateLocalCA(t)
	t.Setenv(LocalTLSEnv, "self-signed")
	certPEM, _, err := EnsureLocalPlatformCertificateOnDisk(t.TempDir(), localSANs)
	if err != nil {
		t.Fatal(err)
	}
	if c := pemCerts(t, certPEM); len(c) != 1 || c[0].CheckSignatureFrom(c[0]) != nil {
		t.Errorf("%s=self-signed still produced a CA-signed certificate", LocalTLSEnv)
	}
	if _, err := os.Stat(filepath.Join(home, ".adhar", "ca")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s=self-signed still created a CA", LocalTLSEnv)
	}
}

func TestDefaultMkcertCARootMatchesMkcert(t *testing.T) {
	env := map[string]string{"HOME": "/h", "LocalAppData": `C:\L`, "XDG_DATA_HOME": ""}
	get := func(k string) string { return env[k] }
	cases := map[string]string{
		"darwin":  filepath.Join("/h", "Library", "Application Support", "mkcert"),
		"linux":   filepath.Join("/h", ".local", "share", "mkcert"),
		"windows": filepath.Join(`C:\L`, "mkcert"),
	}
	for goos, want := range cases {
		if got := defaultMkcertCARoot(goos, get); got != want {
			t.Errorf("%s: CAROOT %q, want %q", goos, got, want)
		}
	}
	env["XDG_DATA_HOME"] = "/x"
	if got := defaultMkcertCARoot("linux", get); got != filepath.Join("/x", "mkcert") {
		t.Errorf("linux with XDG_DATA_HOME: %q", got)
	}
}

// Trust goes into the USER's stores, never through sudo or a system store.
func TestLocalTrustCommandsAreUserScopedAndNeedNoSudo(t *testing.T) {
	home := t.TempDir()
	ca := "/c/rootCA.pem"
	noGlob := func(string) ([]string, error) { return nil, nil }
	found := func(string) (string, error) { return "/usr/bin/certutil", nil }

	mac, err := localTrustCommands("darwin", ca, home, found, noGlob)
	if err != nil || len(mac) != 1 {
		t.Fatalf("darwin: %v %v", mac, err)
	}
	if got := mac[0].name + " " + strings.Join(mac[0].args, " "); got != "security add-trusted-cert -r trustRoot -k "+filepath.Join(home, "Library", "Keychains", "login.keychain-db")+" "+ca {
		t.Errorf("darwin trusts with %q; want the login keychain without -d (admin domain needs sudo)", got)
	}

	win, _ := localTrustCommands("windows", ca, home, found, noGlob)
	if len(win) != 1 || strings.Join(win[0].args, " ") != "-user -addstore Root "+ca {
		t.Errorf("windows trusts with %v; want the CurrentUser Root store", win)
	}

	if err := os.MkdirAll(filepath.Join(home, ".pki", "nssdb"), 0o700); err != nil {
		t.Fatal(err)
	}
	ff := filepath.Join(home, ".mozilla", "firefox", "abc.default", "cert9.db")
	glob := func(p string) ([]string, error) { return filepath.Glob(p) }
	if err := os.MkdirAll(filepath.Dir(ff), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, ff, nil, 0o600)
	lin, err := localTrustCommands("linux", ca, home, found, glob)
	if err != nil || len(lin) != 2 {
		t.Fatalf("linux: want Chrome's and Firefox's NSS databases, got %v %v", lin, err)
	}
	for _, c := range append(append(mac, win...), lin...) {
		if c.name == "sudo" || strings.Contains(strings.Join(c.args, " "), "/Library/Keychains/System.keychain") {
			t.Errorf("%v reaches a system-wide store", c)
		}
	}
	if _, err := localTrustCommands("linux", ca, home, func(string) (string, error) { return "", errors.New("missing") }, glob); err == nil {
		t.Error("linux without certutil should report it, not silently succeed")
	}
}

// PrepareLocalTrust asks nothing in the terminal; it adds trust only when a
// desktop session can confirm it, and never when trust exists or is opted out.
func TestPrepareLocalTrustAddsTrustOnlyWhenItShould(t *testing.T) {
	isolateLocalCA(t)
	var ran []string
	prevRun, prevTrust, prevCmds := runTrustCommand, systemTrustsLocalCA, hostTrustCommands
	t.Cleanup(func() { runTrustCommand, systemTrustsLocalCA, hostTrustCommands = prevRun, prevTrust, prevCmds })
	// The same machine on every OS: what the host has installed decides only
	// which commands exist, and TestLocalTrustCommandsAreUserScopedAndNeedNoSudo covers that per OS.
	hostTrustCommands = func(caPath, home string) ([]trustCommand, error) {
		return localTrustCommands("darwin", caPath, home, func(string) (string, error) { return "", errors.New("not consulted") }, filepath.Glob)
	}
	runTrustCommand = func(name string, args ...string) error {
		ran = append(ran, name+" "+strings.Join(args, " "))
		return nil
	}
	trusted := false
	systemTrustsLocalCA = func(*localCA) bool { return trusted }
	var out bytes.Buffer

	PrepareLocalTrust(&out, false, localSANs)
	if len(ran) != 0 {
		t.Errorf("trust was added without a terminal (CI): %v", ran)
	}
	if ca, _ := loadLocalCA(adharCADir()); ca == nil {
		t.Error("the CA was not created on a non-interactive run; the cluster would be self-signed")
	}
	if strings.Contains(out.String(), "install mkcert") || strings.Contains(out.String(), "self-signed") {
		t.Errorf("non-interactive run told the user to do something: %q", out.String())
	}

	t.Setenv(LocalTLSEnv, "self-signed")
	PrepareLocalTrust(&out, true, localSANs)
	if len(ran) != 0 {
		t.Errorf("trust was added although %s=self-signed: %v", LocalTLSEnv, ran)
	}
	t.Setenv(LocalTLSEnv, "")

	trusted = true
	PrepareLocalTrust(&out, true, localSANs)
	if len(ran) != 0 {
		t.Errorf("trust was added again although the machine already trusts the CA: %v", ran)
	}

	trusted = false
	PrepareLocalTrust(&out, true, localSANs)
	if len(ran) == 0 {
		t.Fatal("an interactive run with an untrusted CA added no trust")
	}
	if !strings.Contains(ran[0], filepath.Join(adharCADir(), localCACertFile)) {
		t.Errorf("trust was added for %q, not the local CA", ran[0])
	}
}

// The wiring: the certificate is chosen where the cluster is created, and the
// trust step runs before the live checklist owns the terminal.
func TestLocalClusterCreationUsesTheLocalCA(t *testing.T) {
	src, err := os.ReadFile("cluster.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "EnsureLocalPlatformCertificateOnDisk(PlatformPKIDirName") {
		t.Error("ensurePlatformPKI does not use EnsureLocalPlatformCertificateOnDisk; local clusters stay self-signed")
	}
	up, err := os.ReadFile(filepath.Join("..", "..", "..", "cmd", "up", "local.go"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(up)
	trust, tracker := strings.Index(s, "kind.PrepareLocalTrust("), strings.Index(s, "tracker.Start()")
	if trust < 0 || tracker < 0 || trust > tracker {
		t.Error("PrepareLocalTrust must run before tracker.Start(): the OS confirmation and any message would corrupt the checklist")
	}
}
