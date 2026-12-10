/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func postLint(t *testing.T, h http.Handler, body []byte) (*httptest.ResponseRecorder, lintResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/lint", bytes.NewReader(body)))
	var out lintResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("lint answered 200 with a body that is not JSON: %v", err)
		}
	}
	return rec, out
}

// The endpoint is the interpreter's own Validate: every shared vector the CLI,
// the console and the interpreter agree on must get the same verdict through
// HTTP, with the same error paths.
func TestLintServerAgreesWithEverySharedVector(t *testing.T) {
	raw, err := os.ReadFile("../../platform/workflows/durable/testdata/validate-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Validate []struct {
			Name   string         `json:"name"`
			Spec   map[string]any `json:"spec"`
			OK     bool           `json:"ok"`
			Errors []string       `json:"errors"` // fragments of the refusal message
		} `json:"validate"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Validate) < 100 {
		t.Fatalf("only %d vectors; the shared file should carry the full set", len(file.Validate))
	}
	h := lintHandler()
	for _, v := range file.Validate {
		body, _ := json.Marshal(lintRequest{Namespace: "shop-dev", Manifest: map[string]any{
			"apiVersion": "workflows.adhar.io/v1alpha1", "kind": "DurableWorkflow", "spec": v.Spec}})
		rec, out := postLint(t, h, body)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: HTTP %d", v.Name, rec.Code)
			continue
		}
		if out.Valid != v.OK {
			t.Errorf("%s: valid=%v, the vector says %v (%s)", v.Name, out.Valid, v.OK, out.Message)
			continue
		}
		for _, want := range v.Errors {
			if !strings.Contains(out.Message, want) {
				t.Errorf("%s: no error mentioning %q in %q", v.Name, want, out.Message)
			}
		}
		if !v.OK && out.Message == "" {
			t.Errorf("%s: a refusal must carry a message the designer can show", v.Name)
		}
		if v.OK && out.SpecHash == "" {
			t.Errorf("%s: an accepted definition must report its spec hash", v.Name)
		}
	}
}

func TestLintServerRefusesWhatIsNotALintRequest(t *testing.T) {
	h := lintHandler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/lint", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /lint = %d, want 405", rec.Code)
	}

	if rec, _ := postLint(t, h, []byte("{not json")); rec.Code != http.StatusBadRequest {
		t.Errorf("a body that is not JSON = %d, want 400", rec.Code)
	}
	if rec, _ := postLint(t, h, []byte(`{"namespace":"shop-dev"}`)); rec.Code != http.StatusBadRequest {
		t.Errorf("no manifest = %d, want 400", rec.Code)
	}
	big := append([]byte(`{"namespace":"shop-dev","manifest":{"spec":{"x":"`), bytes.Repeat([]byte("a"), lintMaxBody+1)...)
	big = append(big, []byte(`"}}}`)...)
	if rec, _ := postLint(t, h, big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over the cap = %d, want 413", rec.Code)
	}

	_, out := postLint(t, h, []byte(`{"namespace":"shop-dev","manifest":{"kind":"Workflow","spec":{}}}`))
	if out.Valid || !strings.Contains(out.Message, "not DurableWorkflow") {
		t.Errorf("an Argo Workflow must be refused as the wrong kind, got %+v", out)
	}
	_, out = postLint(t, h, []byte(`{"namespace":"shop-dev","manifest":{"kind":"DurableWorkflow"}}`))
	if out.Valid || !strings.Contains(out.Message, "no spec") {
		t.Errorf("a DurableWorkflow with no spec must be refused, got %+v", out)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz = %d", rec.Code)
	}
}

func TestLintServerIsAHiddenInterpreterSubcommand(t *testing.T) {
	c, _, err := interpreterCmd.Find([]string{"lint-server"})
	if err != nil || c != lintServerCmd {
		t.Fatalf("`adhar workflow interpreter lint-server` is what the Deployment runs; found %v (%v)", c, err)
	}
	if !lintServerCmd.Hidden {
		t.Error("lint-server is a process entrypoint, not a person's command; it must stay hidden")
	}
}
