package ekstoken

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

const emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func staticConfig(region, keyID, session string) aws.Config {
	return aws.Config{Region: region, Credentials: credentials.NewStaticCredentialsProvider(keyID, "wJalrXUtnFEMI/K7MDENG", session)}
}

// decode returns the presigned URL inside a token, failing on anything that
// is not "k8s-aws-v1." + unpadded base64url.
func decode(t *testing.T, tok string) *url.URL {
	t.Helper()
	if !strings.HasPrefix(tok, "k8s-aws-v1.") {
		t.Fatalf("token %q does not start with k8s-aws-v1.", tok)
	}
	body := strings.TrimPrefix(tok, "k8s-aws-v1.")
	if strings.ContainsAny(body, "=+/") {
		t.Fatalf("token body %q is not unpadded base64url; the API server rejects it", body)
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		t.Fatalf("token body does not decode: %v", err)
	}
	u, err := url.Parse(string(raw))
	if err != nil {
		t.Fatalf("token does not carry a URL: %v", err)
	}
	return u
}

// verifies re-signs the URL the way STS does, with clusterName as the
// x-k8s-aws-id header, and reports whether the signature matches.
func verifies(t *testing.T, cfg aws.Config, u *url.URL, clusterName string) bool {
	t.Helper()
	q := u.Query()
	sig := q.Get("X-Amz-Signature")
	at, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err != nil {
		t.Fatalf("X-Amz-Date: %v", err)
	}
	for _, k := range []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-SignedHeaders", "X-Amz-Signature", "X-Amz-Security-Token"} {
		q.Del(k)
	}
	unsigned := *u
	unsigned.RawQuery = q.Encode()
	req, _ := http.NewRequest(http.MethodGet, unsigned.String(), nil)
	req.Header.Set("x-k8s-aws-id", clusterName)
	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := v4.NewSigner().PresignHTTP(context.Background(), creds, req, emptyPayloadSHA256, "sts", cfg.Region, at)
	if err != nil {
		t.Fatal(err)
	}
	ou, _ := url.Parse(out)
	return sig != "" && ou.Query().Get("X-Amz-Signature") == sig
}

// The token is what `aws eks get-token` and aws-iam-authenticator emit: a
// presigned sts:GetCallerIdentity URL for the cluster's region, carrying
// X-Amz-Expires=60, with the cluster's name signed in through x-k8s-aws-id.
func TestTheTokenIsAPresignedCallerIdentityBoundToTheCluster(t *testing.T) {
	cfg := staticConfig("ap-southeast-2", "AKIAADHARTEST", "")
	tok, err := Token(context.Background(), cfg, "payments-syd")
	if err != nil {
		t.Fatal(err)
	}
	u := decode(t, tok)
	q := u.Query()
	if u.Scheme != "https" || u.Host != "sts.ap-southeast-2.amazonaws.com" || (u.Path != "/" && u.Path != "") {
		t.Errorf("token URL is %s://%s%s, want https://sts.ap-southeast-2.amazonaws.com/", u.Scheme, u.Host, u.Path)
	}
	if q.Get("Action") != "GetCallerIdentity" || q.Get("Version") != "2011-06-15" {
		t.Errorf("token URL calls %s %s, want GetCallerIdentity 2011-06-15", q.Get("Action"), q.Get("Version"))
	}
	if q.Get("X-Amz-Expires") != "60" {
		t.Errorf("X-Amz-Expires = %q, want 60", q.Get("X-Amz-Expires"))
	}
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		t.Errorf("X-Amz-Algorithm = %q, want SigV4", q.Get("X-Amz-Algorithm"))
	}
	signed := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	hasClusterHeader := false
	for _, h := range signed {
		hasClusterHeader = hasClusterHeader || h == "x-k8s-aws-id"
	}
	if !hasClusterHeader {
		t.Errorf("X-Amz-SignedHeaders = %q; without x-k8s-aws-id the token is good for every cluster the identity can reach", q.Get("X-Amz-SignedHeaders"))
	}
	if !strings.HasPrefix(q.Get("X-Amz-Credential"), "AKIAADHARTEST/") || !strings.Contains(q.Get("X-Amz-Credential"), "/ap-southeast-2/sts/aws4_request") {
		t.Errorf("X-Amz-Credential = %q, want the configured key scoped to ap-southeast-2 sts", q.Get("X-Amz-Credential"))
	}
	if !verifies(t, cfg, u, "payments-syd") {
		t.Error("the signature does not verify for the cluster the token was minted for")
	}
	if verifies(t, cfg, u, "another-cluster") {
		t.Error("the signature verifies for another cluster: the cluster name is not bound into it")
	}
}

// Temporary credentials travel as X-Amz-Security-Token; without it STS
// rejects the signature of a session key.
func TestATemporaryCredentialCarriesItsSessionToken(t *testing.T) {
	tok, err := Token(context.Background(), staticConfig("us-east-1", "ASIAADHARTEST", "session-tok"), "c")
	if err != nil {
		t.Fatal(err)
	}
	if got := decode(t, tok).Query().Get("X-Amz-Security-Token"); got != "session-tok" {
		t.Errorf("X-Amz-Security-Token = %q, want the session token", got)
	}
}

func TestATokenNeedsAClusterName(t *testing.T) {
	if _, err := Token(context.Background(), staticConfig("us-east-1", "AKIA", ""), ""); err == nil {
		t.Error("minted a token bound to no cluster")
	}
}

// The token source hands out one token until a minute before its 14-minute
// lifetime runs out, then mints a fresh one; a failed mint is an error, never
// the stale token.
func TestTheTokenSourceRefreshesBeforeExpiry(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	minted := 0
	var fail error
	s := &source{
		now: func() time.Time { return now },
		mint: func() (string, error) {
			if fail != nil {
				return "", fail
			}
			minted++
			return "tok-" + string(rune('0'+minted)), nil
		},
	}
	get := func() string {
		t.Helper()
		tok, err := s.Token()
		if err != nil {
			t.Fatal(err)
		}
		if tok.TokenType != "Bearer" {
			t.Errorf("token type %q, want Bearer", tok.TokenType)
		}
		return tok.AccessToken
	}
	if got := get(); got != "tok-1" {
		t.Fatalf("first token %q", got)
	}
	tok, _ := s.Token()
	if want := now.Add(14 * time.Minute); !tok.Expiry.Equal(want) {
		t.Errorf("expiry %v, want %v (14 minutes, inside the API server's 15)", tok.Expiry, want)
	}
	now = now.Add(12*time.Minute + 59*time.Second)
	if got := get(); got != "tok-1" || minted != 1 {
		t.Errorf("at 12m59s got %q after %d mints; the cached token was still good", got, minted)
	}
	now = now.Add(time.Second) // 13m: one minute before expiry
	if got := get(); got != "tok-2" || minted != 2 {
		t.Errorf("at 13m got %q after %d mints; want a fresh token a minute before expiry", got, minted)
	}
	now = now.Add(20 * time.Minute)
	fail = errors.New("sts unreachable")
	if tok, err := s.Token(); err == nil {
		t.Errorf("an expired token was handed out (%q) when minting failed", tok.AccessToken)
	}
}

// NewTokenSource is the real minting path, wired to the real clock.
func TestNewTokenSourceMintsRealTokens(t *testing.T) {
	ts := NewTokenSource(staticConfig("eu-west-1", "AKIAADHARTEST", ""), "eu-plane")
	tok, err := ts.Token()
	if err != nil {
		t.Fatal(err)
	}
	u := decode(t, tok.AccessToken)
	if u.Host != "sts.eu-west-1.amazonaws.com" {
		t.Errorf("host %s", u.Host)
	}
	if d := time.Until(tok.Expiry); d < 13*time.Minute || d > 14*time.Minute {
		t.Errorf("expiry in %v, want ~14m", d)
	}
}
