/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fakeJWT(exp time.Time) string {
	p := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix())))
	return "h." + p + ".s"
}

// A token is replaced a minute before ITS exp on the WALL clock. The live run
// (T1) showed a monotonic cache serving an expired token for minutes after the
// host slept: the server compares exp with its wall clock.
func TestInterpreterTokensFollowTheWallClock(t *testing.T) {
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	defer func(f func() time.Time) { wallNow = f }(wallNow)
	wallNow = func() time.Time { return now }
	mints := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mints++
		fmt.Fprintf(w, `{"access_token":%q,"expires_in":300}`, fakeJWT(now.Add(5*time.Minute)))
	}))
	defer srv.Close()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "s"), []byte("x"), 0o600)
	ts := &tokenSource{cfg: Config{TokenURL: srv.URL, ClientID: "c", ClientSecretFile: filepath.Join(dir, "s")}, hc: srv.Client()}
	ctx := context.Background()
	_, _ = ts.Token(ctx)
	_, _ = ts.Token(ctx)
	if mints != 1 {
		t.Fatalf("a valid token was re-minted (%d mints)", mints)
	}
	// The host sleeps for four hours: the monotonic clock does not move, the wall clock does.
	now = now.Add(4 * time.Hour)
	_, _ = ts.Token(ctx)
	if mints != 2 {
		t.Fatal("after a wall-clock jump past exp the cached (expired) token was served")
	}
	if got := refreshAt(fakeJWT(now.Add(10*time.Minute)), 300); !got.Equal(now.Add(9 * time.Minute)) {
		t.Fatalf("refresh at %v, want a minute before the token's own exp", got)
	}
}

// T6-13: a client secret rotation moves the mounted Secret and Keycloak to the
// new value at different moments, in either order (kubelet's file sync vs the
// keycloak reconciler's 5-minute run). The interpreter must keep minting tokens
// through every interleaving without a restart, and a restart in the middle of
// one must not lock it out.
func TestInterpreterSurvivesAClientSecretRotation(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	defer func(f func() time.Time) { wallNow = f }(wallNow)
	wallNow = func() time.Time { return now }
	keycloak, status := "A", 0 // the secret Keycloak holds; a forced status when non-zero
	var tried []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		tried = append(tried, r.Form.Get("client_secret"))
		if status != 0 {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"error":"server_error"}`)
			return
		}
		if r.Form.Get("client_secret") != keycloak {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"unauthorized_client"}`)
			return
		}
		fmt.Fprintf(w, `{"access_token":%q,"expires_in":300}`, fakeJWT(now.Add(5*time.Minute)))
	}))
	defer srv.Close()
	dir := t.TempDir()
	write := func(k, v string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{TokenURL: srv.URL, ClientID: "c", ClientSecretFile: filepath.Join(dir, "clientSecret")}
	ts := &tokenSource{cfg: cfg, hc: srv.Client()}
	mint := func(step string) {
		t.Helper()
		now = now.Add(10 * time.Minute) // past every cached token
		tried = nil
		if _, err := ts.Token(context.Background()); err != nil {
			t.Fatalf("%s: %v (tried %v)", step, err, tried)
		}
	}
	write("clientSecret", "A")
	mint("before any rotation")
	// The Secret changed by something other than the rotation (no next/previous
	// written): the last secret that worked carries it until Keycloak follows.
	write("clientSecret", "A2")
	mint("file changed without a rotation, Keycloak on A")
	write("clientSecret", "A")

	// Rotation step 1 (next = B, previous = A), then step 2 (clientSecret = B);
	// Keycloak still holds A.
	write("clientSecretNext", "B")
	write("clientSecretPrevious", "A")
	mint("next written, Keycloak on A")
	write("clientSecret", "B")
	mint("file on B, Keycloak still on A")
	// The keycloak reconciler runs.
	keycloak = "B"
	mint("both on B")
	if tried[0] != "B" {
		t.Fatalf("once Keycloak follows, the mounted secret must be tried first: %v", tried)
	}

	// Reverse order: Keycloak moves to C while the file still says B (kubelet
	// has not synced clientSecret yet, but step 1's clientSecretNext has).
	write("clientSecretNext", "C")
	write("clientSecretPrevious", "B")
	keycloak = "C"
	mint("Keycloak on C before the file")

	// A restart in the middle (no memory of what worked) with the file already
	// on D and Keycloak still on C: the previous value carries it.
	write("clientSecret", "D")
	write("clientSecretNext", "D")
	write("clientSecretPrevious", "C")
	ts = &tokenSource{cfg: cfg, hc: srv.Client()}
	mint("restarted mid-rotation")

	// An endpoint that is down is not answered by trying more secrets…
	status = http.StatusInternalServerError
	now = now.Add(10 * time.Minute)
	tried = nil
	if _, err := ts.Token(context.Background()); err == nil || len(tried) != 1 {
		t.Fatalf("a 500 must fail after one attempt: err %v, tried %v", err, tried)
	}
	// …and while the cached token's own exp has not passed, a failed refresh
	// serves it instead of failing the call.
	status = 0
	mint("recovered")
	status = http.StatusInternalServerError
	now = now.Add(4*time.Minute + 10*time.Second) // inside the refresh minute, before exp
	if tok, err := ts.Token(context.Background()); err != nil || tok == "" {
		t.Fatalf("a still-valid token must be served when its refresh fails: %v", err)
	}
	now = now.Add(time.Minute) // past exp
	if _, err := ts.Token(context.Background()); err == nil {
		t.Fatal("an expired token was served")
	}
}
