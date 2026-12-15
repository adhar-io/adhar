/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"adhar-io/adhar/cmd/helpers"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// consoleStandIn is an httptest server standing in for the console's gate
// (/api/workflows/*): it records every request and answers with answer.
type consoleStandIn struct {
	srv    *httptest.Server
	seen   []string // "METHOD path body | authorization | cookie"
	answer func(w http.ResponseWriter, r *http.Request)
}

func newConsoleStandIn(t *testing.T) *consoleStandIn {
	t.Helper()
	c := &consoleStandIn{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.seen = append(c.seen, r.Method+" "+r.URL.Path+" "+string(b)+" | "+r.Header.Get("Authorization")+" | "+r.Header.Get("Cookie"))
		if c.answer != nil {
			c.answer(w, r)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/approve"):
			_, _ = w.Write([]byte(`{"ok":true,"decision":"approve","approver":"carol","nodeId":"n1","message":"Approved by carol via adhar CLI"}`))
		case strings.HasPrefix(r.URL.Path, "/api/workflows/archive/") && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"namespace":"team","items":[{"uid":"u1","name":"gone","namespace":"team","phase":"Succeeded","startedAt":"2026-11-25T09:00:00Z"}]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"workflow":{"name":"bad","namespace":"team","uid":"uid-bad","phase":"Running"}}`))
		}
	}))
	t.Cleanup(c.srv.Close)
	return c
}

// The CLI's argo-server-only actions reach argo-server ONLY through the
// console's gate, with the caller's platform token as a bearer: no cookie, no
// API server service proxy, no kubeconfig credential. A ws-team user therefore
// needs no `services/proxy` grant, and the approver rule is applied by the
// console — whose refusal the CLI reports as it is, not as a token problem.
func TestArgoServerOnlyActionsGoThroughTheConsoleGate(t *testing.T) {
	steps := map[string]interface{}{
		"bad-d": map[string]interface{}{"id": "bad-d", "name": "bad.deploy", "displayName": "deploy", "templateName": "deploy", "type": "Pod", "phase": "Failed"},
	}
	h := newHarness(t, "carol", nil,
		run("bad", "team", "Failed", nil, steps),
		run("rel", "team", "Running", nil, map[string]interface{}{"n1": waitingNode("n1", "approve", "decision")}))
	h.cl.argo = nil                           // the real gate client, not the fake
	t.Setenv("ADHAR_CONFIG_DIR", t.TempDir()) // only --token may be what is sent
	t.Setenv("ADHAR_CONSOLE_URL", "")
	console := newConsoleStandIn(t)
	at := []string{"--token", "cli-token", "--console-url", console.srv.URL}
	exec := func(args ...string) error { return h.execute(t, append(args, at...)...) }

	for _, args := range [][]string{
		{"retry", "team/bad", "--restart-successful", "--node-field-selector", "templateName=deploy"},
		{"resubmit", "team/bad", "--memoized", "-p", "env=test"},
		{"approve", "team/rel", "--comment", "ok"},
		{"archive", "list", "-n", "team"},
	} {
		if err := exec(args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		h.cl.argo = nil
	}
	want := []string{
		`POST /api/workflows/runs/team/bad/retry {"nodeFieldSelector":"id=bad-d","restartSuccessful":true} | Bearer cli-token | `,
		`POST /api/workflows/runs/team/bad/resubmit {"memoized":true,"parameters":["env=test"]} | Bearer cli-token | `,
		`POST /api/workflows/runs/team/rel/approve {"comment":"ok","decision":"approve","nodeId":"n1"} | Bearer cli-token | `,
		`GET /api/workflows/archive/team  | Bearer cli-token | `,
	}
	if strings.Join(console.seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("the console saw:\n%s\nwant:\n%s", strings.Join(console.seen, "\n"), strings.Join(want, "\n"))
	}

	// The console refusing the decision (the approver rule) is reported in its
	// own words, and is not exit 3.
	console.answer = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"not_an_approver","detail":"Only release-managers may decide this approval."}`))
	}
	err := exec("approve", "team/rel")
	if err == nil || !strings.Contains(err.Error(), "Only release-managers may decide this approval") {
		t.Errorf("an approver refusal: %v", err)
	}
	if _, ok := helpers.ExitCodeOf(err); ok {
		t.Errorf("an approver refusal is not exit 3: %v", err)
	}
	// A token the console does not accept is exit 3.
	h.cl.argo = nil
	console.answer = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_bearer","detail":"The bearer token was refused: token expired."}`))
	}
	if code, ok := helpers.ExitCodeOf(exec("retry", "team/bad")); !ok || code != exitNeedsToken {
		t.Errorf("a refused token: exit %d %v", code, ok)
	}
}

// With no --token and no platform session there is nothing to hand the
// console: exit 3, and nothing is sent anywhere.
func TestNoPlatformSignInIsExitThree(t *testing.T) {
	h := newHarness(t, "carol", nil, run("bad", "team", "Failed", nil, nil))
	h.cl.argo = nil
	if _, err := h.cs.CoreV1().Services("adhar-system").Create(context.Background(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "argo-server", Namespace: "adhar-system"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADHAR_CONFIG_DIR", t.TempDir()) // no stored session
	t.Setenv("ADHAR_CONSOLE_URL", "")
	console := newConsoleStandIn(t)
	err := h.execute(t, "retry", "team/bad", "--console-url", console.srv.URL)
	if code, ok := helpers.ExitCodeOf(err); !ok || code != exitNeedsToken || !strings.Contains(err.Error(), "adhar auth login") {
		t.Errorf("no sign-in: exit %d %v: %v", code, ok, err)
	}
	if len(console.seen) != 0 {
		t.Errorf("a request without a token reached the console: %v", console.seen)
	}
}
