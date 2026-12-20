package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func boolp(b bool) *bool { return &b }

// Every field of SMTPConfig is in config.schema.json and the schema names
// nothing the struct would drop: a key the decoder ignores is a setting the
// operator believes is applied and is not.
func TestSMTPSchemaMatchesTheStruct(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "config.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			GlobalSettings struct {
				Properties map[string]struct {
					Properties           map[string]any `json:"properties"`
					AdditionalProperties *bool          `json:"additionalProperties"`
				} `json:"properties"`
			} `json:"globalSettings"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	smtp, ok := schema.Properties.GlobalSettings.Properties["smtp"]
	if !ok {
		t.Fatal("config.schema.json has no globalSettings.smtp")
	}
	var got []string
	for k := range smtp.Properties {
		got = append(got, k)
	}
	sort.Strings(got)
	if want := jsonFields(reflect.TypeOf(SMTPConfig{})); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("globalSettings.smtp: schema has %v, struct has %v", got, want)
	}
	if smtp.AdditionalProperties == nil || *smtp.AdditionalProperties {
		t.Error("globalSettings.smtp must set additionalProperties: false")
	}
}

func TestSMTPValidation(t *testing.T) {
	ok := SMTPConfig{Host: "smtp.example.com", From: "platform@example.com"}
	cases := []struct {
		name  string
		s     *SMTPConfig
		field string // "" = valid
	}{
		{"absent", nil, ""},
		{"minimal", &ok, ""},
		{"disabled needs nothing else", &SMTPConfig{Enabled: boolp(false)}, ""},
		{"no host", &SMTPConfig{From: "a@example.com"}, "globalSettings.smtp.host"},
		{"no from", &SMTPConfig{Host: "h"}, "globalSettings.smtp.from"},
		{"from with a display name", &SMTPConfig{Host: "h", From: "Adhar <a@example.com>"}, "globalSettings.smtp.from"},
		{"from not an address", &SMTPConfig{Host: "h", From: "platform"}, "globalSettings.smtp.from"},
		{"unknown security", &SMTPConfig{Host: "h", From: "a@example.com", Security: "tls"}, "globalSettings.smtp.security"},
		{"port too high", &SMTPConfig{Host: "h", From: "a@example.com", Port: 70000}, "globalSettings.smtp.port"},
		{"negative port", &SMTPConfig{Host: "h", From: "a@example.com", Port: -1}, "globalSettings.smtp.port"},
		{"password without username", &SMTPConfig{Host: "h", From: "a@example.com", Password: "x"}, "globalSettings.smtp.username"},
		{"password file without username", &SMTPConfig{Host: "h", From: "a@example.com", PasswordFile: "/x"}, "globalSettings.smtp.username"},
		{"security is case-insensitive", &SMTPConfig{Host: "h", From: "a@example.com", Security: "SSL"}, ""},
	}
	for _, c := range cases {
		errs := ValidateSMTPConfig(c.s)
		if c.field == "" {
			if len(errs) > 0 {
				t.Errorf("%s: want valid, got %v", c.name, errs)
			}
			continue
		}
		found := false
		for _, e := range errs {
			found = found || e.field == c.field
		}
		if !found {
			t.Errorf("%s: want an error on %s, got %v", c.name, c.field, errs)
		}
	}
}

// The schema validator (what `adhar config validate` and LoadConfig run)
// reports SMTP errors, not only `adhar up`.
func TestTheConfigValidatorChecksSMTP(t *testing.T) {
	cfg := getDefaultKindConfig()
	cfg.GlobalSettings.SMTP = &SMTPConfig{Host: "smtp.example.com"}
	err := NewSchemaValidator().ValidateConfig(&cfg)
	if err == nil || !strings.Contains(err.Error(), "globalSettings.smtp.from") {
		t.Fatalf("want a globalSettings.smtp.from error, got %v", err)
	}
}

func TestSMTPSecretDataDefaultsAndKeys(t *testing.T) {
	t.Setenv(SMTPPasswordEnv, "")
	t.Setenv(SMTPPasswordFileEnv, "")
	for sec, port := range map[string]string{"": "587", "starttls": "587", "ssl": "465", "none": "25"} {
		d, _, err := SMTPSecretData(&SMTPConfig{Host: " smtp.example.com ", From: "a@example.com", Security: sec})
		if err != nil {
			t.Fatalf("security %q: %v", sec, err)
		}
		if d["port"] != port {
			t.Errorf("security %q: port %q, want %q", sec, d["port"], port)
		}
		wantSec := sec
		if wantSec == "" {
			wantSec = "starttls"
		}
		if d["security"] != wantSec || d["host"] != "smtp.example.com" || d["enabled"] != "true" {
			t.Errorf("security %q: %v", sec, d)
		}
	}
	d, _, err := SMTPSecretData(&SMTPConfig{Host: "h", From: "a@example.com", Port: 2525, FromDisplayName: "Adhar"})
	if err != nil {
		t.Fatal(err)
	}
	if d["port"] != "2525" || d["fromDisplayName"] != "Adhar" || d["username"] != "" || d["password"] != "" {
		t.Errorf("explicit port, no AUTH: %v", d)
	}
	// Exactly the contract's keys — Keycloak's smtp_val and the console's SMTP_KEYS.
	var keys []string
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != "enabled,from,fromDisplayName,host,password,port,security,username" {
		t.Errorf("Secret keys %s", got)
	}
}

func TestSMTPSecretDataDisabled(t *testing.T) {
	d, _, err := SMTPSecretData(&SMTPConfig{Enabled: boolp(false), Host: "h", From: "a@example.com", Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if d["enabled"] != "false" || d["host"] != "" || d["password"] != "" || len(d) != 8 {
		t.Errorf("a disabled block writes enabled=false and nothing else: %v", d)
	}
}

func TestSMTPPasswordResolution(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "pw")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := SMTPConfig{Host: "h", From: "a@example.com", Username: "apikey"}

	// A path in the config beats a stale export (ResolveSecret's precedence).
	t.Setenv(SMTPPasswordEnv, "from-env")
	s := base
	s.PasswordFile = file
	d, src, err := SMTPSecretData(&s)
	if err != nil || d["password"] != "from-file" || src != file {
		t.Errorf("passwordFile: password=%q source=%q err=%v", d["password"], src, err)
	}
	// A password written in the config wins over everything else.
	s.Password = "inline"
	d, src, err = SMTPSecretData(&s)
	if err != nil || d["password"] != "inline" || src != "configuration" {
		t.Errorf("inline password: password=%q source=%q err=%v", d["password"], src, err)
	}
	// The environment when the config names nothing.
	d, src, err = SMTPSecretData(&base)
	if err != nil || d["password"] != "from-env" || src != "$"+SMTPPasswordEnv {
		t.Errorf("env: password=%q source=%q err=%v", d["password"], src, err)
	}
	// A username with no password anywhere is refused, naming where to put one.
	t.Setenv(SMTPPasswordEnv, "")
	t.Setenv(SMTPPasswordFileEnv, "")
	if _, _, err := SMTPSecretData(&base); err == nil || !strings.Contains(err.Error(), SMTPPasswordEnv) {
		t.Errorf("username with no password: want an error naming %s, got %v", SMTPPasswordEnv, err)
	}
	// An unreadable file is an error, not "no password".
	s = base
	s.PasswordFile = filepath.Join(dir, "missing")
	if _, _, err := SMTPSecretData(&s); err == nil {
		t.Error("an unreadable passwordFile must be an error")
	}
	// No username: no AUTH, and an exported password is not carried along.
	t.Setenv(SMTPPasswordEnv, "stray")
	s = SMTPConfig{Host: "h", From: "a@example.com"}
	if d, _, _ := SMTPSecretData(&s); d["password"] != "" {
		t.Errorf("no username but password %q was written", d["password"])
	}
	// Invalid blocks never resolve anything.
	if _, _, err := SMTPSecretData(&SMTPConfig{Host: "h"}); err == nil {
		t.Error("an invalid block must be an error")
	}
}

// The block decodes from a config file (the mapstructure tags).
func TestSMTPDecodesFromAConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`globalSettings:
  adharContext: x
  defaultHost: example.com
  smtp:
    enabled: true
    host: smtp.example.com
    port: 2525
    security: ssl
    from: platform@example.com
    fromDisplayName: Adhar
    username: apikey
    passwordFile: /run/pw
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := decodeConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := SMTPConfig{Enabled: boolp(true), Host: "smtp.example.com", Port: 2525, Security: "ssl", From: "platform@example.com",
		FromDisplayName: "Adhar", Username: "apikey", PasswordFile: "/run/pw"}
	if cfg.GlobalSettings.SMTP == nil || !reflect.DeepEqual(*cfg.GlobalSettings.SMTP, want) {
		t.Errorf("decoded %+v, want %+v", cfg.GlobalSettings.SMTP, want)
	}
}

// The clouds that drop mail ports at their own edge, proven on Civo with a
// neutral server that answered on 588 and not on 587. The configuration is
// valid and the Secret is written either way, so this is the only place the
// operator can be told.
func TestAMailPortTheCloudBlocksIsNamed(t *testing.T) {
	off := false
	for _, tc := range []struct {
		name, cloud string
		s           *SMTPConfig
		want        string
	}{
		{"civo, ssl", "civo", &SMTPConfig{Host: "smtp.example.com", Port: 465, Security: "ssl"}, "port 465"},
		{"civo, the default port", "civo", &SMTPConfig{Host: "smtp.example.com"}, "port 587"},
		{"civo, plain", " Civo ", &SMTPConfig{Host: "smtp.example.com", Security: "none"}, "port 25"},
		{"digitalocean 587", "digitalocean", &SMTPConfig{Host: "smtp.example.com"}, "port 587"},
		{"digitalocean 465", "digitalocean", &SMTPConfig{Host: "smtp.example.com", Port: 465}, "port 465"},
		{"aws 25", "aws", &SMTPConfig{Host: "smtp.example.com", Port: 25}, "port 25"},
		{"azure 25", "azure", &SMTPConfig{Host: "smtp.example.com", Port: 25}, "port 25"},
		{"gcp 25", "gcp", &SMTPConfig{Host: "smtp.example.com", Port: 25}, "port 25"},
		{"a public address", "civo", &SMTPConfig{Host: "203.0.113.9"}, "port 587"},

		{"civo, a relay's alternate port", "civo", &SMTPConfig{Host: "smtp.example.com", Port: 2525}, ""},
		{"gcp lets 587 out", "gcp", &SMTPConfig{Host: "smtp.example.com"}, ""},
		{"unknown cloud", "custom", &SMTPConfig{Host: "smtp.example.com"}, ""},
		{"mail off", "civo", &SMTPConfig{Host: "smtp.example.com", Enabled: &off}, ""},
		{"no block", "civo", nil, ""},
		{"a relay in the cluster", "civo", &SMTPConfig{Host: "relay.mail.svc.cluster.local", Port: 25}, ""},
		{"short service name", "civo", &SMTPConfig{Host: "relay.mail.svc", Port: 25}, ""},
		{"bare name", "civo", &SMTPConfig{Host: "relay", Port: 25}, ""},
		{"private address", "civo", &SMTPConfig{Host: "10.0.0.4", Port: 25}, ""},
		{"loopback", "civo", &SMTPConfig{Host: "127.0.0.1", Port: 25}, ""},
	} {
		got := tc.s.BlockedPortReason(tc.cloud)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: reason %q, want it to mention %q", tc.name, got, tc.want)
		}
	}
}
