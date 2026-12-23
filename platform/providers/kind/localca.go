package kind

// Browser-trusted TLS for the local platform, with nothing to install.
//
// A self-signed certificate makes every browser warn on every platform URL. So
// `adhar up` signs the local platform certificate with a local root CA and adds
// that CA to the user's trust store, once per machine:
//
//   - The CA is mkcert's when mkcert has one (CAROOT, `mkcert -CAROOT`, or its
//     per-OS default), so mkcert users keep one CA. Otherwise adhar creates its
//     own in ~/.adhar/ca, silently. That CA carries critical NAME CONSTRAINTS
//     (localtest.me, localhost and the configured host): its key sits unencrypted
//     in the home directory, and a constrained root cannot be used to impersonate
//     any other site even if the key leaks.
//   - Trust is added WITHOUT sudo and without a terminal prompt: the macOS login
//     keychain (macOS shows its own confirmation once — no program can change
//     trust settings without it), the per-user NSS databases of Chrome and
//     Firefox on Linux (no confirmation), the CurrentUser Root store on Windows
//     (Windows confirms once).
//
// tls.crt holds the leaf followed by the root, so everything that reads it as a
// trust bundle (the apiserver's --oidc-ca-file, containerd's hosts.toml, the
// adhar-ca ConfigMaps, Keycloak, OpenBao, the console) has a real root. The CA
// key never leaves the host. ADHAR_LOCAL_TLS=self-signed turns all of this off.
// Guards: localca_test.go.

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"adhar-io/adhar/platform/logger"
)

const (
	// LocalTLSEnv selects the local certificate issuer; "self-signed" turns the
	// local CA off.
	LocalTLSEnv = "ADHAR_LOCAL_TLS"

	// Both mkcert's CA and adhar's own use these file names.
	localCACertFile = "rootCA.pem"
	localCAKeyFile  = "rootCA-key.pem"

	localCAValidity = 10 * 365 * 24 * time.Hour
	// Apple rejects TLS server certificates valid for more than 825 days, even
	// under a user-installed root; mkcert itself issues 2 years 3 months.
	localLeafValidity = 820 * 24 * time.Hour
	// A cached leaf closer than this to expiry is re-issued at the next cluster
	// creation.
	localLeafRenewBefore = 30 * 24 * time.Hour

	localCATrustName = "adhar local development CA"
)

// localCA is a root CA on this machine: its certificate and signing key, and
// the directory it lives in.
type localCA struct {
	cert    *x509.Certificate
	certPEM []byte
	key     crypto.Signer
	dir     string
}

func (ca *localCA) certPath() string { return filepath.Join(ca.dir, localCACertFile) }

func localTLSOptedOut() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(LocalTLSEnv)), "self-signed")
}

// adharCADir is where adhar keeps its own CA when there is no mkcert CA.
func adharCADir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".adhar", "ca")
}

// mkcertCARoot returns the directory mkcert keeps its CA in: $CAROOT, else what
// `mkcert -CAROOT` reports, else mkcert's per-OS default.
func mkcertCARoot() string {
	if v := os.Getenv("CAROOT"); v != "" {
		return v
	}
	if bin, err := exec.LookPath("mkcert"); err == nil {
		if out, err := exec.Command(bin, "-CAROOT").Output(); err == nil {
			if dir := strings.TrimSpace(string(out)); dir != "" {
				return dir
			}
		}
	}
	return defaultMkcertCARoot(runtime.GOOS, os.Getenv)
}

// defaultMkcertCARoot mirrors mkcert's getCAROOT for when the binary is not on
// PATH.
func defaultMkcertCARoot(goos string, getenv func(string) string) string {
	switch goos {
	case "windows":
		if dir := getenv("LocalAppData"); dir != "" {
			return filepath.Join(dir, "mkcert")
		}
	case "darwin":
		if dir := getenv("HOME"); dir != "" {
			return filepath.Join(dir, "Library", "Application Support", "mkcert")
		}
	default:
		if dir := getenv("XDG_DATA_HOME"); dir != "" {
			return filepath.Join(dir, "mkcert")
		}
		if dir := getenv("HOME"); dir != "" {
			return filepath.Join(dir, ".local", "share", "mkcert")
		}
	}
	return ""
}

// loadLocalCA reads a CA from dir. It returns nil, nil when there is none.
func loadLocalCA(dir string) (*localCA, error) {
	if dir == "" {
		return nil, nil
	}
	certPEM, cErr := os.ReadFile(filepath.Join(dir, localCACertFile))
	keyPEM, kErr := os.ReadFile(filepath.Join(dir, localCAKeyFile))
	if errors.Is(cErr, os.ErrNotExist) || errors.Is(kErr, os.ErrNotExist) {
		return nil, nil
	}
	if cErr != nil {
		return nil, fmt.Errorf("reading CA certificate in %s: %w", dir, cErr)
	}
	if kErr != nil {
		return nil, fmt.Errorf("reading CA key in %s: %w", dir, kErr)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s holds no PEM certificate", filepath.Join(dir, localCACertFile))
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing CA certificate in %s: %w", dir, err)
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("%s is not a CA certificate", filepath.Join(dir, localCACertFile))
	}
	key, err := parseSigner(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parsing CA key in %s: %w", dir, err)
	}
	return &localCA{cert: cert, certPEM: pem.EncodeToMemory(block), key: key, dir: dir}, nil
}

func parseSigner(keyPEM []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	var (
		k   any
		err error
	)
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		k, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		k, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	}
	if err != nil {
		return nil, err
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("unsupported key type %T", k)
	}
	return s, nil
}

// permittedDomains is what adhar's own CA may sign for: localtest.me (every
// default and per-cluster local host), localhost, and the configured hosts.
func permittedDomains(sans []string) []string {
	out := []string{"localtest.me", "localhost"}
	for _, s := range sans {
		d := strings.ToLower(strings.TrimPrefix(s, "*."))
		if d == "" || caPermitsName(out, d) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// caPermitsName applies RFC 5280 DNS name constraints the way x509 does: a
// domain permits itself and every name beneath it. No constraints permit all.
func caPermitsName(permitted []string, name string) bool {
	if len(permitted) == 0 {
		return true
	}
	name = strings.ToLower(strings.TrimPrefix(name, "*."))
	for _, p := range permitted {
		p = strings.ToLower(strings.TrimPrefix(p, "."))
		if name == p || strings.HasSuffix(name, "."+p) {
			return true
		}
	}
	return false
}

func caPermitsSANs(ca *localCA, sans []string) bool {
	for _, s := range sans {
		if !caPermitsName(ca.cert.PermittedDNSDomains, s) {
			return false
		}
	}
	return true
}

// createAdharCA makes adhar's own root CA in dir, name-constrained to permitted.
func createAdharCA(dir string, permitted []string, now time.Time) (*localCA, error) {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		return nil, fmt.Errorf("generating CA key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generating serial number: %w", err)
	}
	who := "adhar"
	if u, err := user.Current(); err == nil && u.Username != "" {
		who = u.Username
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		who += "@" + h
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization:       []string{localCATrustName},
			OrganizationalUnit: []string{who},
			CommonName:         localCATrustName + " " + who,
		},
		NotBefore:                   now.Add(-5 * time.Minute),
		NotAfter:                    now.Add(localCAValidity),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         permitted,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("creating CA certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal CA key: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, localCAKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o400); err != nil {
		return nil, fmt.Errorf("writing CA key: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, localCACertFile), certPEM, 0o644); err != nil {
		return nil, fmt.Errorf("writing CA certificate: %w", err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &localCA{cert: cert, certPEM: certPEM, key: key, dir: dir}, nil
}

// ensureLocalCA returns the CA that signs the local platform certificate:
// mkcert's when present, else adhar's own, created on first use. It returns
// nil when adhar's CA cannot sign for sans (a host outside the constraints it
// was created with), so the caller falls back to a self-signed certificate.
func ensureLocalCA(sans []string, now time.Time) (*localCA, error) {
	ca, err := loadLocalCA(mkcertCARoot())
	if err != nil {
		logger.Debugf("ignoring the mkcert CA: %v", err)
	} else if ca != nil {
		return ca, nil
	}
	dir := adharCADir()
	if dir == "" {
		return nil, errors.New("no home directory for the local CA")
	}
	ca, err = loadLocalCA(dir)
	if err != nil {
		return nil, err
	}
	if ca == nil {
		if ca, err = createAdharCA(dir, permittedDomains(sans), now); err != nil {
			return nil, err
		}
	}
	if !caPermitsSANs(ca, sans) {
		logger.Infof("The local CA in %s cannot sign for %v (it is limited to %v); using a self-signed certificate. Delete that directory to make a new CA.",
			dir, sans, ca.cert.PermittedDNSDomains)
		return nil, nil
	}
	return ca, nil
}

// signLocalLeaf issues a server certificate for sans, signed by ca. The
// returned certificate PEM is the leaf followed by the root.
func signLocalLeaf(ca *localCA, sans []string, now time.Time) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating private key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, fmt.Errorf("generating serial number: %w", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization:       []string{certificateOrgName},
			OrganizationalUnit: []string{"adhar local development"},
		},
		// A few minutes back, so a node clock slightly behind the host does
		// not reject a certificate from the future.
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(localLeafValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              sans,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return nil, nil, fmt.Errorf("signing certificate with the local CA: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal private key: %w", err)
	}
	var chain bytes.Buffer
	_ = pem.Encode(&chain, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	chain.Write(ca.certPEM)
	return chain.Bytes(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

// issuedByLocalCA reports whether a cached certificate can be reused: its leaf
// chains to ca, covers sans and is not about to expire.
func issuedByLocalCA(certPEM []byte, ca *localCA, sans []string, now time.Time) bool {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return false
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	if leaf.CheckSignatureFrom(ca.cert) != nil {
		return false
	}
	if now.Add(localLeafRenewBefore).After(leaf.NotAfter) {
		return false
	}
	return certificateCoversSANs(certPEM, sans)
}

// EnsureLocalPlatformCertificateOnDisk is EnsurePlatformCertificateOnDisk for a
// local Kind cluster: dir ends up holding a certificate signed by the local CA
// (created on first use), re-issuing a cached self-signed one. With
// ADHAR_LOCAL_TLS=self-signed, or when no CA can be used, it behaves as before.
//
// Call it only while the cluster is being CREATED: the file is the apiserver's
// --oidc-ca-file and the source of the adhar-cert Secret, so replacing it under
// a running cluster would split the two.
func EnsureLocalPlatformCertificateOnDisk(dir string, sans []string) ([]byte, []byte, error) {
	if localTLSOptedOut() {
		return EnsurePlatformCertificateOnDisk(dir, sans)
	}
	ca, err := ensureLocalCA(sans, time.Now())
	if err != nil {
		logger.Warnf("Local CA unavailable (%v); the platform certificate will be self-signed", err)
		return EnsurePlatformCertificateOnDisk(dir, sans)
	}
	if ca == nil {
		return EnsurePlatformCertificateOnDisk(dir, sans)
	}
	return ensureLocalCASignedOnDisk(dir, sans, ca, time.Now())
}

func ensureLocalCASignedOnDisk(dir string, sans []string, ca *localCA, now time.Time) ([]byte, []byte, error) {
	certPath := filepath.Join(dir, PlatformCertFileName)
	keyPath := filepath.Join(dir, PlatformKeyFileName)
	cert, cErr := os.ReadFile(certPath)
	key, kErr := os.ReadFile(keyPath)
	if cErr == nil && kErr == nil && len(key) > 0 && issuedByLocalCA(cert, ca, sans, now) {
		return cert, key, nil
	}

	cert, key, err := signLocalLeaf(ca, sans, now)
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
	logger.Debugf("platform certificate for %v signed by the local CA in %s", sans, ca.dir)
	return cert, key, nil
}

// systemTrustsLocalCA reports whether this machine's trust store accepts a
// server certificate signed by ca — the question a browser asks. It signs a
// throwaway leaf for a name the CA may sign and verifies it against the system
// roots (the platform verifier on macOS and Windows). A variable so tests can
// stand in for the machine's trust store.
var systemTrustsLocalCA = func(ca *localCA) bool {
	name := "adhar.localtest.me"
	if !caPermitsName(ca.cert.PermittedDNSDomains, name) {
		name = strings.TrimPrefix(ca.cert.PermittedDNSDomains[0], ".")
	}
	pemBytes, _, err := signLocalLeaf(ca, []string{name}, time.Now())
	if err != nil {
		return false
	}
	block, _ := pem.Decode(pemBytes)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: name})
	return err == nil
}

// trustCommand is one command that adds the CA to a trust store.
type trustCommand struct {
	store string
	name  string
	args  []string
}

// localTrustCommands lists how to trust caPath for the current user on goos —
// never through sudo or a system-wide store. Linux has no per-user system
// store, so it trusts the browsers' NSS databases (Chrome's ~/.pki/nssdb and
// each Firefox profile), which needs certutil.
func localTrustCommands(goos, caPath, home string, lookPath func(string) (string, error), glob func(string) ([]string, error)) ([]trustCommand, error) {
	switch goos {
	case "darwin":
		return []trustCommand{{
			store: "login keychain",
			name:  "security",
			args: []string{"add-trusted-cert", "-r", "trustRoot", "-k",
				filepath.Join(home, "Library", "Keychains", "login.keychain-db"), caPath},
		}}, nil
	case "windows":
		return []trustCommand{{store: "CurrentUser Root store", name: "certutil", args: []string{"-user", "-addstore", "Root", caPath}}}, nil
	default:
		certutil, err := lookPath("certutil")
		if err != nil {
			return nil, errors.New("certutil not found (install libnss3-tools / nss-tools to trust it in Chrome and Firefox)")
		}
		var dbs []string
		if _, err := os.Stat(filepath.Join(home, ".pki", "nssdb")); err == nil {
			dbs = append(dbs, filepath.Join(home, ".pki", "nssdb"))
		}
		for _, pattern := range []string{
			filepath.Join(home, ".mozilla", "firefox", "*", "cert9.db"),
			filepath.Join(home, "snap", "firefox", "common", ".mozilla", "firefox", "*", "cert9.db"),
		} {
			matches, _ := glob(pattern)
			for _, m := range matches {
				dbs = append(dbs, filepath.Dir(m))
			}
		}
		if len(dbs) == 0 {
			return nil, errors.New("no Chrome or Firefox certificate database found")
		}
		var cmds []trustCommand
		for _, db := range dbs {
			cmds = append(cmds, trustCommand{
				store: "NSS " + db,
				name:  certutil,
				args:  []string{"-A", "-d", "sql:" + db, "-t", "C,,", "-n", localCATrustName, "-i", caPath},
			})
		}
		return cmds, nil
	}
}

// hostTrustCommands builds the trust commands for THIS machine; a variable so a
// test of PrepareLocalTrust does not depend on what the host has installed (a
// Linux CI runner has no certutil and no browser NSS database).
var hostTrustCommands = func(caPath, home string) ([]trustCommand, error) {
	return localTrustCommands(runtime.GOOS, caPath, home, exec.LookPath, filepath.Glob)
}

// runTrustCommand runs one trust command; a variable for tests.
var runTrustCommand = func(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PrepareLocalTrust runs before a local cluster is CREATED, while the terminal
// is still free (the live checklist has not started). It makes sure the local
// CA exists and that this machine trusts it, so the cluster's certificate opens
// in a browser without a warning. Nothing is asked in the terminal; macOS and
// Windows show their own confirmation the one time trust is added. It never
// fails `adhar up`: the worst case is a browser warning.
func PrepareLocalTrust(out io.Writer, interactive bool, sans []string) {
	if localTLSOptedOut() {
		return
	}
	ca, err := ensureLocalCA(sans, time.Now())
	if err != nil || ca == nil {
		if err != nil {
			fmt.Fprintf(out, "  ● Local CA unavailable (%v); browsers will warn on the platform's self-signed certificate.\n", err)
		}
		return
	}
	if systemTrustsLocalCA(ca) {
		return
	}
	if !interactive {
		// No desktop session to confirm in (CI, a pipe): the certificate is
		// still CA-signed and everything in the cluster trusts it.
		return
	}
	home, _ := os.UserHomeDir()
	cmds, err := hostTrustCommands(ca.certPath(), home)
	if err != nil {
		fmt.Fprintf(out, "  ● Could not trust the local CA automatically (%v). Trust %s to remove the browser warning.\n", err, ca.certPath())
		return
	}
	fmt.Fprintln(out, "  ● Trusting the adhar local CA so platform URLs open without a certificate warning (once per machine).")
	for _, c := range cmds {
		if err := runTrustCommand(c.name, c.args...); err != nil {
			fmt.Fprintf(out, "  ● Not added to the %s (%v); browsers using it will warn. Trust %s to fix it.\n", c.store, err, ca.certPath())
		}
	}
}

// reissueFromLocalCA re-signs the on-disk platform certificate for sans when
// running — the certificate the cluster serves — was issued by the local CA
// this machine still has. ok is false, with nothing changed, when it was not
// (self-signed, ADHAR_LOCAL_TLS=self-signed, another machine's CA): then a new
// certificate would come with a root kube-apiserver does not trust.
func reissueFromLocalCA(dir string, sans []string, running []byte, now time.Time) (cert, key []byte, ok bool, err error) {
	if localTLSOptedOut() {
		return nil, nil, false, nil
	}
	block, _ := pem.Decode(running)
	if block == nil {
		return nil, nil, false, nil
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, false, nil
	}
	ca, err := ensureLocalCA(sans, now)
	if err != nil || ca == nil {
		return nil, nil, false, nil
	}
	if leaf.CheckSignatureFrom(ca.cert) != nil {
		return nil, nil, false, nil
	}
	cert, key, err = ensureLocalCASignedOnDisk(dir, sans, ca, now)
	if err != nil {
		return nil, nil, false, err
	}
	return cert, key, true, nil
}

// missingSANs lists the names in sans that certPEM does not cover.
func missingSANs(certPEM []byte, sans []string) []string {
	var out []string
	for _, s := range sans {
		if !certificateCoversSANs(certPEM, []string{s}) {
			out = append(out, s)
		}
	}
	return out
}
