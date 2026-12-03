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
