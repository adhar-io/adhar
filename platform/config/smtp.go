package config

import (
	"fmt"
	"net"
	"net/mail"
	"slices"
	"strconv"
	"strings"
)

// SMTP is globalSettings.smtp: the platform's outgoing mail server, optional.
//
// When the block is present, `adhar up` writes it into Secret
// adhar-system/adhar-smtp — the contract Keycloak's realm smtpServer and the
// Console's mail both follow (keycloak-config.yaml `# >>> smtp`, console
// smtp-config.ts). Keycloak applies it within five minutes and turns email
// verification and "Forgot password?" on; the Console sends its invitations
// through it. Without the block nothing is written and mail stays whatever the
// Console's Settings → Email last saved.
//
// The password resolves through ResolveSecret like every other credential,
// first found wins: `password` inline, `passwordFile`, $ADHAR_SMTP_PASSWORD, or
// a path in $ADHAR_SMTP_PASSWORD_FILE.
type SMTPConfig struct {
	// Enabled defaults to true when the block is present; false writes a
	// disabled Secret, which clears the realm's mail server.
	Enabled         *bool  `mapstructure:"enabled" json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Host            string `mapstructure:"host" json:"host,omitempty" yaml:"host,omitempty"`
	Port            int    `mapstructure:"port" json:"port,omitempty" yaml:"port,omitempty"`             // 0 = 587 / 465 / 25 by security
	Security        string `mapstructure:"security" json:"security,omitempty" yaml:"security,omitempty"` // starttls (default) | ssl | none
	From            string `mapstructure:"from" json:"from,omitempty" yaml:"from,omitempty"`
	FromDisplayName string `mapstructure:"fromDisplayName" json:"fromDisplayName,omitempty" yaml:"fromDisplayName,omitempty"`
	Username        string `mapstructure:"username" json:"username,omitempty" yaml:"username,omitempty"` // empty = no SMTP AUTH
	Password        string `mapstructure:"password" json:"password,omitempty" yaml:"password,omitempty"`
	PasswordFile    string `mapstructure:"passwordFile" json:"passwordFile,omitempty" yaml:"passwordFile,omitempty"`
}

const (
	SMTPSecurityStartTLS = "starttls"
	SMTPSecuritySSL      = "ssl"
	SMTPSecurityNone     = "none"

	// SMTPPasswordEnv and SMTPPasswordFileEnv are the environment sources of
	// the password, after `password` and `passwordFile`.
	SMTPPasswordEnv     = "ADHAR_SMTP_PASSWORD"
	SMTPPasswordFileEnv = "ADHAR_SMTP_PASSWORD_FILE"
)

// IsEnabled reports whether the block turns mail on (present and not
// enabled: false).
func (s *SMTPConfig) IsEnabled() bool {
	return s != nil && (s.Enabled == nil || *s.Enabled)
}

// security is the normalised security mode, starttls when unset.
func (s *SMTPConfig) security() string {
	if v := strings.ToLower(strings.TrimSpace(s.Security)); v != "" {
		return v
	}
	return SMTPSecurityStartTLS
}

// ResolvedPort is the configured port, or the default for the security mode.
func (s *SMTPConfig) ResolvedPort() int {
	if s.Port != 0 {
		return s.Port
	}
	switch s.security() {
	case SMTPSecuritySSL:
		return 465
	case SMTPSecurityNone:
		return 25
	default:
		return 587
	}
}

// ValidateSMTPConfig checks globalSettings.smtp without touching the
// environment or the filesystem (`adhar config validate` runs it where the
// password may not be exported yet; `adhar up` resolves it in its preflight).
// Nil is valid: no block, nothing written. A disabled block needs nothing else.
//
// Keycloak refuses an enabled Secret with no host or sender and then leaves
// email verification OFF, so a typo here would silently give a platform with
// no mail; it is refused before anything is built instead.
func ValidateSMTPConfig(s *SMTPConfig) []batchSettingError {
	if s == nil || !s.IsEnabled() {
		return nil
	}
	var out []batchSettingError
	if strings.TrimSpace(s.Host) == "" {
		out = append(out, batchSettingError{"globalSettings.smtp.host", s.Host, "the SMTP server's host name is required"})
	}
	if from := strings.TrimSpace(s.From); from == "" {
		out = append(out, batchSettingError{"globalSettings.smtp.from", s.From, "the sender address is required"})
	} else if a, err := mail.ParseAddress(from); err != nil || a.Address != from {
		out = append(out, batchSettingError{"globalSettings.smtp.from", s.From, "must be a bare email address, e.g. platform@example.com (the display name goes in fromDisplayName)"})
	}
	switch s.security() {
	case SMTPSecurityStartTLS, SMTPSecuritySSL, SMTPSecurityNone:
	default:
		out = append(out, batchSettingError{"globalSettings.smtp.security", s.Security, "security must be starttls, ssl or none"})
	}
	if s.Port < 0 || s.Port > 65535 {
		out = append(out, batchSettingError{"globalSettings.smtp.port", s.Port, "port must be between 1 and 65535 (unset = 587 for starttls, 465 for ssl, 25 for none)"})
	}
	if strings.TrimSpace(s.Username) == "" && (strings.TrimSpace(s.Password) != "" || strings.TrimSpace(s.PasswordFile) != "") {
		out = append(out, batchSettingError{"globalSettings.smtp.username", s.Username, "a password is given but no username: SMTP AUTH needs both (leave both out for a relay without AUTH)"})
	}
	return out
}

// SMTPSecretData is the adhar-smtp Secret's contents for the block: exactly
// the contract's eight keys. The password is resolved here (ResolveSecret);
// a username with no password from any source is an error, because the server
// would refuse every message and nothing would say why until someone was
// invited. It returns where the password came from, for a log line that never
// carries the password itself.
func SMTPSecretData(s *SMTPConfig) (data map[string]string, passwordSource string, err error) {
	if s == nil {
		return nil, "", nil
	}
	if errs := ValidateSMTPConfig(s); len(errs) > 0 {
		msgs := make([]string, 0, len(errs))
		for _, e := range errs {
			msgs = append(msgs, e.field+": "+e.msg)
		}
		return nil, "", fmt.Errorf("%s", strings.Join(msgs, "; "))
	}
	if !s.IsEnabled() {
		return map[string]string{"enabled": "false", "host": "", "port": "", "security": "", "from": "", "fromDisplayName": "", "username": "", "password": ""}, "", nil
	}
	password := ""
	user := strings.TrimSpace(s.Username)
	if user != "" {
		password, passwordSource, err = ResolveSecret(s.Password, s.PasswordFile, SMTPPasswordEnv, SMTPPasswordFileEnv)
		if err != nil {
			return nil, "", fmt.Errorf("globalSettings.smtp password: %w", err)
		}
		if password == "" {
			return nil, "", fmt.Errorf("globalSettings.smtp.username is %q but no password was found: set passwordFile, or export %s (or %s with a path)",
				user, SMTPPasswordEnv, SMTPPasswordFileEnv)
		}
	}
	return map[string]string{
		"enabled":         "true",
		"host":            strings.TrimSpace(s.Host),
		"port":            strconv.Itoa(s.ResolvedPort()),
		"security":        s.security(),
		"from":            strings.TrimSpace(s.From),
		"fromDisplayName": strings.TrimSpace(s.FromDisplayName),
		"username":        user,
		"password":        password,
	}, passwordSource, nil
}

// cloudBlockedMailPorts are the SMTP ports a cloud's own network drops on the
// way out, whatever the cluster's firewall allows. Civo drops all three: from a
// pod (2026-12-19) portquiz.net answered on 588 and not on 587, with a firewall
// that permits all egress. DigitalOcean documents the same default
// (docs.digitalocean.com/support/why-is-smtp-blocked). AWS, Azure and GCP block
// plain port 25 only.
var cloudBlockedMailPorts = map[string][]int{
	"civo":         {25, 465, 587},
	"digitalocean": {25, 465, 587},
	"aws":          {25},
	"azure":        {25},
	"gcp":          {25},
}

// BlockedPortReason says why mail set in globalSettings.smtp will not leave a
// cluster on this cloud, or "" when nothing is known to stop it. Nothing in the
// cluster reports it: the connection times out, sign-up quietly works without
// email verification, and invitations never arrive. A warning and not an error,
// because a cloud can lift the block for an account. A relay inside the cluster
// or on a private address never crosses the cloud's edge, so it is not judged.
func (s *SMTPConfig) BlockedPortReason(cloud string) string {
	if !s.IsEnabled() || internalMailHost(s.Host) {
		return ""
	}
	port := s.ResolvedPort()
	if !slices.Contains(cloudBlockedMailPorts[strings.ToLower(strings.TrimSpace(cloud))], port) {
		return ""
	}
	return fmt.Sprintf("%s blocks outgoing connections on port %d by default, so the platform cannot reach %s:%d",
		cloud, port, strings.TrimSpace(s.Host), port)
}

func internalMailHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback()
	}
	return !strings.Contains(host, ".") || strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local")
}
