/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.temporal.io/sdk/client"
)

// Config is the interpreter's connection, from the environment its Deployment
// sets (CONTRACTS.md; the TemporalNamespace composition).
type Config struct {
	Namespace        string // the Kubernetes namespace this interpreter serves
	Address          string // ADHAR_TEMPORAL_ADDRESS
	TLSServerName    string // ADHAR_TEMPORAL_TLS_SERVER_NAME
	CAFile           string // ADHAR_TEMPORAL_CA_FILE
	TokenURL         string // ADHAR_TEMPORAL_OIDC_TOKEN_URL
	ClientID         string // ADHAR_TEMPORAL_OIDC_CLIENT_ID
	ClientSecretFile string // ADHAR_TEMPORAL_OIDC_CLIENT_SECRET_FILE
	PlatformImage    string // ADHAR_PLATFORM_IMAGE: the step wrapper and the HTTP step
}

// ConfigFromEnv reads the interpreter's environment.
func ConfigFromEnv(ns string) Config {
	return Config{
		Namespace:        ns,
		Address:          os.Getenv("ADHAR_TEMPORAL_ADDRESS"),
		TLSServerName:    os.Getenv("ADHAR_TEMPORAL_TLS_SERVER_NAME"),
		CAFile:           os.Getenv("ADHAR_TEMPORAL_CA_FILE"),
		TokenURL:         os.Getenv("ADHAR_TEMPORAL_OIDC_TOKEN_URL"),
		ClientID:         os.Getenv("ADHAR_TEMPORAL_OIDC_CLIENT_ID"),
		ClientSecretFile: os.Getenv("ADHAR_TEMPORAL_OIDC_CLIENT_SECRET_FILE"),
		PlatformImage:    os.Getenv("ADHAR_PLATFORM_IMAGE"),
	}
}

// Validate refuses a configuration the interpreter must not run with: no TLS
// CA (a JWT must never cross the pod network in clear text, D-14), or a client
// id that is not this namespace's interpreter (INV-T6).
func (c Config) Validate() error {
	var missing []string
	for k, v := range map[string]string{"namespace": c.Namespace, "ADHAR_TEMPORAL_ADDRESS": c.Address, "ADHAR_TEMPORAL_CA_FILE": c.CAFile,
		"ADHAR_TEMPORAL_OIDC_TOKEN_URL": c.TokenURL, "ADHAR_TEMPORAL_OIDC_CLIENT_ID": c.ClientID, "ADHAR_TEMPORAL_OIDC_CLIENT_SECRET_FILE": c.ClientSecretFile} {
		if v == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("interpreter configuration incomplete: %s", strings.Join(missing, ", "))
	}
	if want := "temporal-w-" + c.Namespace + "-interpreter"; c.ClientID != want {
		return fmt.Errorf("client id %q is not this namespace's interpreter (%s)", c.ClientID, want)
	}
	return nil
}

// tokenSource mints client_credentials tokens and caches each until a minute
// before it expires (the realm gives temporal-w-* clients 300 s, D-21).
//
// Client secret rotation (T6-13, security/adhar-credential-rotation) changes
// the Secret mounted at ClientSecretFile while the keycloak package's tenancy
// reconciler moves Keycloak to the new value on ITS next run (every 5 minutes),
// and kubelet updates the mounted files on its own schedule — so for a few
// minutes the file and Keycloak may disagree in either direction. The rotation
// writes the new value to `clientSecretNext` and the old to
// `clientSecretPrevious` beside `clientSecret` (one Secret, projected whole), and
// every refresh tries clientSecret, clientSecretNext, clientSecretPrevious and
// the last secret that worked, first success wins: whichever of the two values
// Keycloak holds at that moment is among them, and no restart is needed.
type tokenSource struct {
	cfg      Config
	hc       *http.Client
	mu       sync.Mutex
	token    string
	expiry   time.Time
	hardExp  time.Time // the token's own exp: still usable until then if a refresh fails
	lastGood string
}

// rotationKeys are the files beside ClientSecretFile a rotation writes.
var rotationKeys = []string{"clientSecretNext", "clientSecretPrevious"}

// errClientRejected is the token endpoint refusing the client's credentials
// (401 / invalid_client) — the one answer worth trying another candidate for.
type errClientRejected struct{ msg string }

func (e errClientRejected) Error() string { return e.msg }

func (t *tokenSource) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Wall-clock comparison (Round(0) strips the monotonic reading): the server
	// checks `exp` against ITS wall clock, and a monotonic clock stops while the
	// host is suspended — comparing monotonically kept serving an expired token
	// for minutes after a suspend ("Request unauthorized", T1 live run; very
	// likely T0's unexplained 6-minute soak failure too).
	if t.token != "" && wallNow().Before(t.expiry) {
		return t.token, nil
	}
	cands, err := t.candidates()
	if err != nil {
		return "", err
	}
	var last error
	for _, secret := range cands {
		tok, expiresIn, err := t.mint(ctx, secret)
		if err == nil {
			t.token, t.expiry, t.hardExp, t.lastGood = tok, refreshAt(tok, expiresIn), jwtExp(tok), secret
			return t.token, nil
		}
		last = err
		if _, rejected := err.(errClientRejected); !rejected {
			break // the endpoint is down or confused: another secret will not help
		}
	}
	// A refresh starts a minute before exp: while the cached token is still
	// valid, serve it rather than fail the call.
	if t.token != "" && !t.hardExp.IsZero() && wallNow().Add(5*time.Second).Before(t.hardExp) {
		return t.token, nil
	}
	return "", last
}

// candidates are the secrets to try, in order, without repeats: the mounted
// clientSecret, the rotation's next and previous values when present, and the
// last one that worked.
func (t *tokenSource) candidates() ([]string, error) {
	b, err := os.ReadFile(t.cfg.ClientSecretFile)
	if err != nil && t.lastGood == "" {
		return nil, fmt.Errorf("reading the client secret: %w", err)
	}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, o := range out {
			if o == s {
				return
			}
		}
		out = append(out, s)
	}
	add(string(b))
	dir := filepath.Dir(t.cfg.ClientSecretFile)
	for _, k := range rotationKeys {
		if b, err := os.ReadFile(filepath.Join(dir, k)); err == nil {
			add(string(b))
		}
	}
	add(t.lastGood)
	if len(out) == 0 {
		return nil, fmt.Errorf("the client secret file %s is empty", t.cfg.ClientSecretFile)
	}
	return out, nil
}

func (t *tokenSource) mint(ctx context.Context, secret string) (string, int, error) {
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {t.cfg.ClientID}, "client_secret": {secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token endpoint: %w", err)
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		msg := fmt.Sprintf("token endpoint answered %d %s", resp.StatusCode, body.Error) // never the body: it may echo the secret
		if resp.StatusCode == http.StatusUnauthorized || body.Error == "invalid_client" || body.Error == "unauthorized_client" {
			return "", 0, errClientRejected{msg}
		}
		return "", 0, fmt.Errorf("%s", msg)
	}
	return body.AccessToken, body.ExpiresIn, nil
}

// wallNow is the wall clock without its monotonic reading.
var wallNow = func() time.Time { return time.Now().Round(0) }

// refreshAt is when a token must be replaced: a minute before the `exp` the
// token itself carries (wall clock), or before expires_in when it has none.
func refreshAt(token string, expiresIn int) time.Time {
	if exp := jwtExp(token); !exp.IsZero() {
		return exp.Add(-time.Minute)
	}
	life := time.Duration(expiresIn) * time.Second
	if life <= 2*time.Minute {
		life = 2 * time.Minute
	}
	return wallNow().Add(life - time.Minute)
}

// jwtExp reads the `exp` claim of a JWT (no verification: it is our own token,
// read only to know when to replace it).
func jwtExp(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil || c.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(c.Exp, 0)
}

// Dial connects the interpreter to Temporal: TLS verified against the
// package's CA, a bearer from the interpreter's own Keycloak client on every
// call. It returns the canvas client (`<ns>.adhar`) and the code client (`<ns>`).
func Dial(ctx context.Context, c Config, opts client.Options) (canvas, code client.Client, err error) {
	if err := c.Validate(); err != nil {
		return nil, nil, err
	}
	pem, err := os.ReadFile(c.CAFile)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the Temporal CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, nil, fmt.Errorf("%s holds no certificate", c.CAFile)
	}
	ts := &tokenSource{cfg: c, hc: &http.Client{Timeout: 15 * time.Second}}
	if _, err := ts.Token(ctx); err != nil {
		return nil, nil, err
	}
	opts.HostPort = c.Address
	opts.Namespace = CanvasNamespace(c.Namespace)
	opts.ConnectionOptions.TLS = &tls.Config{RootCAs: pool, ServerName: c.TLSServerName, MinVersion: tls.VersionTLS12}
	opts.Credentials = client.NewAPIKeyDynamicCredentials(ts.Token)
	canvas, err = client.DialContext(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	code, err = client.NewClientFromExisting(canvas, client.Options{Namespace: c.Namespace, Credentials: opts.Credentials})
	if err != nil {
		canvas.Close()
		return nil, nil, err
	}
	return canvas, code, nil
}
