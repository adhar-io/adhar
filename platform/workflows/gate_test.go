/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeConsole stands in for the console's BFF (/api/workflows/*) and records
// what reached it.
type fakeConsole struct {
	requests []*http.Request
	bodies   []string
	respond  func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, string(b))
	if f.respond != nil {
		f.respond(w, r)
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"workflow":{"name":"r","namespace":"team-dev","uid":"u-1","phase":"Running"}}`))
}

func newGate(t *testing.T, fc *fakeConsole) *ArgoGate {
	t.Helper()
	srv := httptest.NewServer(fc)
	t.Cleanup(srv.Close)
	g, err := NewArgoGate(srv.URL, "Bearer cli-token", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

const gateUID = "0b9b5c5e-2f9f-4c1e-9d1a-3c1f2a1b0c9d"

// Every action is a request to the console's /api/workflows routes carrying
// the caller's platform token as a bearer — never the argo-server cookie the
// service proxy needed, and never to the API server — with the body the BFF
// parses (model.ts parseRetry, parseResubmit, parseApprove).
func TestTheGateCarriesTheCallersPlatformTokenToTheConsoleRoutes(t *testing.T) {
	fc := &fakeConsole{}
	g := newGate(t, fc)
	cx := context.Background()
	if _, err := g.Retry(cx, "team-dev", "r", RetryOptions{RestartSuccessful: true, NodeFieldSelector: "id=r-1", Parameters: map[string]string{"b": "2", "a": "1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ResubmitMemoized(cx, "team-dev", "r", map[string]string{"env": "test"}); err != nil {
		t.Fatal(err)
	}
	fc.respond = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"decision":"approve","approver":"carol","nodeId":"r-1","message":"Approved by carol via adhar CLI"}`))
	}
	d, err := g.Decide(cx, "team-dev", "r", "r-1", DecisionApprove, "LGTM")
	if err != nil {
		t.Fatal(err)
	}
	if d.Approver != "carol" || d.NodeID != "r-1" {
		t.Errorf("decision %+v", d)
	}
	fc.respond = nil
	if _, err := g.ArchiveRetry(cx, "team-dev", gateUID, RetryOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ArchiveResubmit(cx, "team-dev", gateUID, true, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`POST /api/workflows/runs/team-dev/r/retry {"nodeFieldSelector":"id=r-1","parameters":["a=1","b=2"],"restartSuccessful":true}`,
		`POST /api/workflows/runs/team-dev/r/resubmit {"memoized":true,"parameters":["env=test"]}`,
		`POST /api/workflows/runs/team-dev/r/approve {"comment":"LGTM","decision":"approve","nodeId":"r-1"}`,
		`POST /api/workflows/archive/team-dev/` + gateUID + `/retry {"restartSuccessful":false}`,
		`POST /api/workflows/archive/team-dev/` + gateUID + `/resubmit {"memoized":true}`,
	}
	if len(fc.requests) != len(want) {
		t.Fatalf("%d requests, want %d", len(fc.requests), len(want))
	}
	for i, r := range fc.requests {
		if got := r.Method + " " + r.URL.Path + " " + fc.bodies[i]; got != want[i] {
			t.Errorf("request %d:\n got %s\nwant %s", i, got, want[i])
		}
		if r.Header.Get("Authorization") != "Bearer cli-token" {
			t.Errorf("request %d carries %q, want the caller's platform token", i, r.Header.Get("Authorization"))
		}
		if r.Header.Get("Cookie") != "" || strings.Contains(r.URL.Path, "/proxy") {
			t.Errorf("request %d went the service-proxy way: %s cookie %q", i, r.URL.Path, r.Header.Get("Cookie"))
		}
	}
}

// The console retries a step named by its id; anything wider is refused here
// before a request is made, and a bad name never becomes a path.
func TestTheGateNamesOneStepByIdAndRefusesBadNames(t *testing.T) {
	fc := &fakeConsole{}
	g := newGate(t, fc)
	cx := context.Background()
	for _, sel := range []string{"templateName=deploy", "id=a,phase=Failed", "id=", "id!=x"} {
		if _, err := g.Retry(cx, "team-dev", "r", RetryOptions{RestartSuccessful: true, NodeFieldSelector: sel}); err == nil {
			t.Errorf("selector %q reached the console", sel)
		}
	}
	if _, err := g.Retry(cx, "../x", "r", RetryOptions{}); err == nil {
		t.Error("a namespace that is not one must be refused")
	}
	if _, err := g.Decide(cx, "team-dev", "r", "r-1", "maybe", ""); err == nil {
		t.Error("a decision other than approve/reject must be refused")
	}
	if _, err := g.ArchiveRetry(cx, "team-dev", "../../x", RetryOptions{}); err == nil {
		t.Error("a UID that is not a UID must be refused")
	}
	if len(fc.requests) != 0 {
		t.Errorf("%d refused calls reached the console", len(fc.requests))
	}
}

// The archive is read one namespace at a time, with only the console's
// allow-listed filters — never a field selector or a namespace query value
// (GHSA-q65w-j2vp-47c4) — rows from another namespace are dropped, and an
// archived run is "not found" unless it is in the namespace asked about.
func TestTheGateArchiveIsPinnedToOneNamespace(t *testing.T) {
	fc := &fakeConsole{respond: func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/workflows/archive/team-dev" {
			_, _ = w.Write([]byte(`{"namespace":"team-dev","items":[` +
				`{"uid":"u1","name":"a","namespace":"team-dev","phase":"Failed","startedAt":"2026-11-25T09:00:00Z","template":"nightly","submittedBy":"oidc:bob"},` +
				`{"uid":"u2","name":"b","namespace":"other","phase":"Failed"}],"continue":"next"}`))
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"b","namespace":"other","uid":"` + gateUID + `"}}`))
	}}
	g := newGate(t, fc)
	cx := context.Background()
	since := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	items, cont, err := g.ArchiveList(cx, ArchiveQuery{Namespace: "team-dev", Labels: map[string]string{LabelPhase: "Failed", LabelWorkflowTemplate: "nightly"}, Limit: 500, Since: since})
	if err != nil {
		t.Fatal(err)
	}
	q := fc.requests[0].URL.Query()
	if q.Get("phase") != "Failed" || q.Get("template") != "nightly" || q.Get("limit") != "100" || q.Get("since") != "2026-11-18T10:00:00Z" {
		t.Errorf("query %v", q)
	}
	for k := range q {
		if k == "namespace" || strings.Contains(strings.ToLower(k), "selector") {
			t.Errorf("the archive query carries %s", k)
		}
	}
	if len(items) != 1 || items[0].GetName() != "a" || cont != "next" {
		t.Fatalf("items %v continue %q", items, cont)
	}
	s := Summarize(&items[0])
	if s.State != StateFailed || s.From != "template/nightly" || s.SubmittedBy != "oidc:bob" || s.StartedAt.IsZero() || s.Created.IsZero() {
		t.Errorf("an archived row reads %+v", s)
	}
	if _, _, err := g.ArchiveList(cx, ArchiveQuery{}); err == nil {
		t.Error("an archive read without a namespace must be refused")
	}
	if _, _, err := g.ArchiveList(cx, ArchiveQuery{Namespace: "team-dev", Labels: map[string]string{"team": "x"}}); err == nil {
		t.Error("a filter the console does not offer must be refused, not dropped")
	}
	_, err = g.ArchiveGet(cx, "team-dev", gateUID)
	var ge *GateError
	if !errors.As(err, &ge) || ge.Status != http.StatusNotFound {
		t.Errorf("an archived run of another namespace must read as not found: %v", err)
	}
}

// A refusal says who refused and what to do: a token the console does not
// accept is a sign-in problem; a 403 passes the console's reason (the RBAC
// rule, or the approver rule) through; argo-server being down says so.
func TestTheGateSaysWhyItRefused(t *testing.T) {
	answers := map[string]struct {
		status int
		body   string
		want   string
	}{
		"expired":     {401, `{"error":"invalid_bearer","detail":"The bearer token was refused: \"exp\" claim timestamp check failed."}`, "adhar auth login"},
		"rbac":        {403, `{"error":"forbidden","detail":"not permitted. It needs the Kubernetes RBAC permission \"update workflows.argoproj.io in namespace team-dev\"."}`, `the console refused: not permitted. It needs the Kubernetes RBAC permission "update workflows.argoproj.io`},
		"self":        {403, `{"error":"self_approval_forbidden","detail":"You submitted this run, and its approval forbids self-approval. Ask another approver."}`, "forbids self-approval"},
		"argo-down":   {503, `{"error":"argo_unavailable","detail":"argo-server did not answer"}`, "argo-server is unavailable"},
		"not-waiting": {409, `{"error":"not_waiting","detail":"Node x is not waiting for a decision."}`, "is not waiting"},
	}
	for name, a := range answers {
		a := a
		fc := &fakeConsole{respond: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(a.status)
			_, _ = w.Write([]byte(a.body))
		}}
		g := newGate(t, fc)
		_, err := g.Decide(context.Background(), "team-dev", "r", "r-1", DecisionApprove, "")
		var ge *GateError
		if !errors.As(err, &ge) || ge.Status != a.status || !strings.Contains(err.Error(), a.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The token travels only over TLS (or to this machine), and there must be one.
func TestNewArgoGateNeedsHTTPSAndAToken(t *testing.T) {
	if _, err := NewArgoGate("http://console.example.com", "t", nil); err == nil {
		t.Error("a bearer must not be sent to a remote console in clear text")
	}
	if _, err := NewArgoGate("https://console.example.com", "  ", nil); !errors.Is(err, ErrNoGateToken) {
		t.Errorf("no token: %v", err)
	}
	g, err := NewArgoGate("https://console.example.com:8443/", "Bearer t", nil)
	if err != nil || g.base != "https://console.example.com:8443/api/workflows" || g.token != "t" {
		t.Errorf("gate %+v %v", g, err)
	}
}

// A retry selector is resolved against the run to the ONE step it names.
func TestResolveNodeSelectorNamesExactlyOneStep(t *testing.T) {
	nodes := map[string]Node{
		"r-1": {ID: "r-1", Name: "r.build", DisplayName: "build", TemplateName: "compile"},
		"r-2": {ID: "r-2", Name: "r.deploy(0)", DisplayName: "deploy(0)", TemplateName: "deploy"},
		"r-3": {ID: "r-3", Name: "r.deploy(1)", DisplayName: "deploy(1)", TemplateName: "deploy"},
	}
	for sel, want := range map[string]string{"id=r-1": "r-1", "displayName=build": "r-1", "templateName==compile": "r-1", "name=r.deploy(1)": "r-3"} {
		n, err := ResolveNodeSelector(nodes, sel)
		if err != nil || n.ID != want {
			t.Errorf("%s: %v %v, want %s", sel, n.ID, err, want)
		}
	}
	if _, err := ResolveNodeSelector(nodes, "templateName=deploy"); err == nil || !strings.Contains(err.Error(), "id=r-2") || !strings.Contains(err.Error(), "id=r-3") {
		t.Errorf("two matches must be refused, listing both ids: %v", err)
	}
	for _, bad := range []string{"templateName=nope", "phase=Failed", "templateName!=deploy", "id=r-1,phase=Failed", "deploy", "id="} {
		if _, err := ResolveNodeSelector(nodes, bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	// A comma joins two terms and `!=` negates, in Argo's selector grammar: say
	// so, rather than "matches no step" or "the key must be ...".
	for _, multi := range []string{"id=r-1,phase=Failed", "templateName!=deploy", "id=r-1=x"} {
		if _, err := ResolveNodeSelector(nodes, multi); err == nil || !strings.Contains(err.Error(), "single key=value") {
			t.Errorf("%q must be refused as not one key=value: %v", multi, err)
		}
	}
}
