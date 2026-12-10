/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestParseTemporalRef(t *testing.T) {
	r, ok, err := ParseTemporalRef("temporal:shop-dev/canvas/release-check-1a2b3c4d/0193-abc")
	if !ok || err != nil || r.Namespace != "shop-dev" || r.Scope != ScopeCanvas || r.WorkflowID != "release-check-1a2b3c4d" || r.RunID != "0193-abc" {
		t.Fatalf("parsed %+v ok=%v err=%v", r, ok, err)
	}
	if r.String() != "temporal:shop-dev/canvas/release-check-1a2b3c4d/0193-abc" {
		t.Fatalf("round trip: %s", r)
	}
	if _, ok, _ := ParseTemporalRef("nightly-report-x7k2p"); ok {
		t.Fatal("an Argo run name was taken for a durable reference")
	}
	for _, bad := range []string{"temporal:shop-dev/canvas", "temporal:Shop/canvas/x", "temporal:shop-dev/other/x",
		"temporal:shop-dev/canvas/..%2f", "temporal:shop-dev/code/a/b/c"} {
		if _, ok, err := ParseTemporalRef(bad); !ok || err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestConsoleURLFromIssuer(t *testing.T) {
	got, err := ConsoleURLFromIssuer("https://keycloak.adhar.localtest.me:8443/realms/adhar")
	if err != nil || got != "https://console.adhar.localtest.me:8443" {
		t.Fatalf("%s %v", got, err)
	}
	if _, err := ConsoleURLFromIssuer("https://idp.example.com/realms/x"); err == nil {
		t.Fatal("an issuer that is not keycloak.<host> was turned into a console URL")
	}
}

// The bearer is the caller's platform token, sent to the console only, over
// TLS (or loopback); the client refuses to start without one.
func TestTemporalBFFSendsTheCallersBearer(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{"runs":[{"workflowId":"wf-1","runId":"r1","status":"Running"}],"nextPageToken":"n"}`))
	}))
	defer srv.Close()
	b, err := NewTemporalBFF(srv.URL, "tok-1", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	l, err := b.ListRuns(context.Background(), "shop-dev", ScopeCanvas, RunFilter{Status: "Running", Definition: "release-check"})
	if err != nil || len(l.Runs) != 1 || l.NextPageToken != "n" {
		t.Fatalf("%+v %v", l, err)
	}
	if got.Header.Get("Authorization") != "Bearer tok-1" || got.Method != http.MethodGet ||
		got.URL.Path != "/api/workflows/temporal/shop-dev/canvas/runs" || got.URL.Query().Get("definition") != "release-check" {
		t.Fatalf("request: %s %s %v", got.Method, got.URL, got.Header)
	}
	if got.URL.Query().Has("query") {
		t.Fatal("a free-text visibility query was sent")
	}
	if _, err := NewTemporalBFF(srv.URL, " ", nil); !errors.Is(err, ErrNoPlatformToken) {
		t.Fatalf("no token: %v", err)
	}
	if _, err := NewTemporalBFF("http://console.example.com", "t", nil); err == nil {
		t.Fatal("a bearer would cross the network in clear text")
	}
}

func TestTemporalBFFErrorsSayWhy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	b, _ := NewTemporalBFF(srv.URL, "t", srv.Client())
	_, err := b.GetRun(context.Background(), TemporalRef{Namespace: "shop-dev", Scope: ScopeCode, WorkflowID: "orders-1"})
	var ae *TemporalAPIError
	if !errors.As(err, &ae) || ae.Status != 403 || !strings.Contains(err.Error(), "no access to this project's Temporal namespace") {
		t.Fatalf("%v", err)
	}
}

func TestTemporalBFFFollowsHistoryAsServerSentEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") != "true" || r.Header.Get("Accept") != "text/event-stream" {
			http.Error(w, "not a stream", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"eventId\":\"1\"}\n\n: keep-alive\n\ndata: {\"eventId\":\"2\"}\n\nevent: end\ndata: {}\n\n")
	}))
	defer srv.Close()
	b, _ := NewTemporalBFF(srv.URL, "t", srv.Client())
	var ids []string
	err := b.History(context.Background(), TemporalRef{Namespace: "shop-dev", Scope: ScopeCanvas, WorkflowID: "wf"}, true, func(e json.RawMessage) error {
		var m struct{ EventID string }
		_ = json.Unmarshal(e, &m)
		ids = append(ids, m.EventID)
		return nil
	})
	if err != nil || strings.Join(ids, ",") != "1,2" {
		t.Fatalf("%v %v", ids, err)
	}
}

// INV-T3/D-35: the CLI's Temporal client can only read. Every exported method
// is one of the §8.9 read routes; a mutating method added here fails.
func TestTemporalBFFClientHasNoMutatingMethod(t *testing.T) {
	reads := map[string]bool{"Capabilities": true, "ListRuns": true, "CountRuns": true, "GetRun": true, "History": true,
		"Query": true, "Schedules": true, "Schedule": true, "TaskQueue": true}
	ty := reflect.TypeOf(&TemporalBFF{})
	for i := 0; i < ty.NumMethod(); i++ {
		if m := ty.Method(i).Name; !reads[m] {
			t.Errorf("TemporalBFF.%s is not a §8.9 read route; writes are request objects, never Temporal calls", m)
		}
	}
}
