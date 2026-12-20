package up

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	pfactory "adhar-io/adhar/platform/providers"
)

func smtpCfg(s *config.SMTPConfig) *config.Config {
	return &config.Config{GlobalSettings: config.GlobalSettingsConfig{SMTP: s}}
}

func readSMTPSecret(t *testing.T, c client.Client) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: globals.AdharSystemNamespace, Name: SMTPSecretName}, s); err != nil {
		return nil
	}
	return s
}

// With the block, `adhar up` writes Secret adhar-smtp with exactly the
// contract's keys — replacing whatever the Console stored before, since the
// configuration is then the source of truth.
func TestAdharUpWritesTheConfiguredSMTPServer(t *testing.T) {
	t.Setenv(config.SMTPPasswordEnv, "s3cret")
	t.Setenv(config.SMTPPasswordFileEnv, "")
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: SMTPSecretName, Namespace: globals.AdharSystemNamespace,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "adhar-console"}},
		Data: map[string][]byte{"host": []byte("old.example.com"), "legacy": []byte("x")},
	}
	c := fake.NewClientBuilder().WithObjects(existing).Build()
	cfg := smtpCfg(&config.SMTPConfig{Host: "smtp.sendgrid.net", Port: 2525, From: "platform@example.com", Username: "apikey"})
	if err := ensureSMTPSecret(context.Background(), c, cfg); err != nil {
		t.Fatal(err)
	}
	s := readSMTPSecret(t, c)
	if s == nil {
		t.Fatal("no adhar-smtp Secret")
	}
	got := map[string]string{}
	for k, v := range s.Data {
		got[k] = string(v)
	}
	want := map[string]string{"enabled": "true", "host": "smtp.sendgrid.net", "port": "2525", "security": "starttls",
		"from": "platform@example.com", "fromDisplayName": "", "username": "apikey", "password": "s3cret"}
	if len(got) != len(want) {
		t.Errorf("keys %v, want exactly %v (a stale key must not outlive the configuration)", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if s.Labels["app.kubernetes.io/managed-by"] != "adhar-cli" || s.Labels["adhar.io/contract"] != "smtp" {
		t.Errorf("labels %v", s.Labels)
	}
}

// Without the block nothing is written: mail set in Console → Settings →
// Email survives every `adhar up`.
func TestAdharUpLeavesConsoleSMTPAloneWithoutTheBlock(t *testing.T) {
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: SMTPSecretName, Namespace: globals.AdharSystemNamespace},
		Data:       map[string][]byte{"enabled": []byte("true"), "host": []byte("console.example.com")},
	}
	c := fake.NewClientBuilder().WithObjects(existing).Build()
	if err := ensureSMTPSecret(context.Background(), c, smtpCfg(nil)); err != nil {
		t.Fatal(err)
	}
	if s := readSMTPSecret(t, c); s == nil || string(s.Data["host"]) != "console.example.com" {
		t.Errorf("the Console's Secret was changed: %+v", s)
	}
	empty := fake.NewClientBuilder().Build()
	if err := ensureSMTPSecret(context.Background(), empty, nil); err != nil {
		t.Fatal(err)
	}
	if s := readSMTPSecret(t, empty); s != nil {
		t.Error("a Secret was created with no globalSettings.smtp")
	}
}

// A password that resolves nowhere fails BEFORE anything is built.
func TestSMTPPreflightRefusesAUsernameWithoutAPassword(t *testing.T) {
	t.Setenv(config.SMTPPasswordEnv, "")
	t.Setenv(config.SMTPPasswordFileEnv, "")
	if err := preflightSMTP(smtpCfg(&config.SMTPConfig{Host: "h", From: "a@example.com", Username: "u"})); err == nil ||
		!strings.Contains(err.Error(), config.SMTPPasswordEnv) {
		t.Errorf("want an error naming %s, got %v", config.SMTPPasswordEnv, err)
	}
	if err := preflightSMTP(smtpCfg(nil)); err != nil {
		t.Errorf("no block must pass: %v", err)
	}
	if err := preflightSMTP(smtpCfg(&config.SMTPConfig{Host: "h", From: "a@example.com"})); err != nil {
		t.Errorf("a relay without AUTH must pass: %v", err)
	}
}

// The preflight runs on both provisioning paths, and the bootstrap writes the
// Secret: without these calls the block validates and then does nothing.
func TestSMTPIsWiredIntoAdharUp(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if n := strings.Count(read("production.go"), "preflightSMTP(cfg)"); n != 2 {
		t.Errorf("production.go calls preflightSMTP %d times, want 2 (single- and multi-environment paths)", n)
	}
	if !strings.Contains(read("bootstrap.go"), "ensureSMTPSecret(ctx, kubeClient, cfg)") {
		t.Error("bootstrapPlatformOnCluster does not write the adhar-smtp Secret")
	}
	if !strings.Contains(read("bootstrap.go"), "mailBlocker = mailBlockerFor(cfg, envConfig)") {
		t.Error("the bootstrap does not record that the cloud blocks the mail port")
	}
	if n := strings.Count(read("production.go"), "printMailBlocker(os.Stdout, mailBlocker)"); n != 2 {
		t.Errorf("production.go prints the mail blocker %d times in its closing output, want 2 (single- and multi-environment paths)", n)
	}
	if n := strings.Count(read("production.go"), "printMailBlocker(os.Stdout, mailBlockerFor(cfg, envConfig))"); n != 2 {
		t.Errorf("production.go prints the mail blocker in %d dry runs, want 2", n)
	}
}

// The keys written are the keys Keycloak's realm reconcile reads
// (keycloak-config.yaml `# >>> smtp`): a renamed key on either side would
// leave the realm with no mail server and verification off, silently.
func TestSMTPSecretKeysAreTheOnesKeycloakReads(t *testing.T) {
	raw, err := os.ReadFile("../../platform/stack/packages/security/keycloak/manifests/keycloak-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	block := src[strings.Index(src, "# >>> smtp"):strings.Index(src, "# <<< smtp")]
	read := map[string]bool{}
	for _, m := range regexp.MustCompile(`smtp_val ([A-Za-z]+)`).FindAllStringSubmatch(block, -1) {
		read[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`\$\{SMTP_DIR\}/([A-Za-z]+)`).FindAllStringSubmatch(block, -1) {
		read[m[1]] = true
	}
	var want []string
	for k := range read {
		want = append(want, k)
	}
	sort.Strings(want)

	t.Setenv(config.SMTPPasswordEnv, "p")
	d, _, err := config.SMTPSecretData(&config.SMTPConfig{Host: "h", From: "a@example.com", Username: "u"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for k := range d {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("adhar up writes %v; Keycloak reads %v", got, want)
	}
}

// `adhar up` ended in success on Civo with a mail server no pod could reach,
// and only a CronJob's log said so. The closing output names the cause and what
// to do about it; a provided cluster's provider is its DNS zone's cloud, so
// nothing is claimed about the network it runs on.
func TestAdharUpSaysWhenTheCloudBlocksTheMailPort(t *testing.T) {
	env := func(mode string) *config.ResolvedEnvironmentConfig {
		return &config.ResolvedEnvironmentConfig{Name: "prod", ProviderConfig: &config.ConfigProviderConfig{Type: "civo", ClusterMode: mode}}
	}
	smtp := &config.SMTPConfig{Host: "smtp.example.com", Port: 465, Security: "ssl", From: "a@example.com"}

	reason := mailBlockerFor(smtpCfg(smtp), env(pfactory.ClusterModeCompute))
	if reason == "" {
		t.Fatal("Civo drops port 465 and nothing was said")
	}
	var out bytes.Buffer
	printMailBlocker(&out, reason)
	for _, want := range []string{"smtp.example.com:465", "2525", "globalSettings.smtp", "Settings → Email"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the warning does not mention %q:\n%s", want, out.String())
		}
	}

	if r := mailBlockerFor(smtpCfg(smtp), env(pfactory.ClusterModeProvided)); r != "" {
		t.Errorf("a provided cluster was judged by its DNS cloud: %s", r)
	}
	if r := mailBlockerFor(smtpCfg(nil), env(pfactory.ClusterModeCompute)); r != "" {
		t.Errorf("no mail configured, yet: %s", r)
	}
	out.Reset()
	if printMailBlocker(&out, ""); out.Len() != 0 {
		t.Errorf("nothing is wrong, yet it printed:\n%s", out.String())
	}
}
