/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package steps

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// INV-T13: a value the kubelet resolved from a Secret never leaves the pod in
// an output, whatever the step printed or wrote.
func TestStepOutputsNeverCarryResolvedSecrets(t *testing.T) {
	t.Setenv("DB_URI", "postgres://app:s3cr3t-value@db:5432/app")
	dir := t.TempDir()
	outFile := filepath.Join(dir, "applied")
	if err := os.WriteFile(outFile, []byte("connected to postgres://app:s3cr3t-value@db:5432/app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	term := filepath.Join(dir, "termination")
	var stdout strings.Builder
	code := Wrap(WrapOptions{
		Outputs: map[string]string{"applied": outFile}, RedactEnv: []string{"DB_URI"},
		Command: []string{"sh", "-c", `echo "uri=$DB_URI"`}, TerminationLog: term, Stdout: &stdout,
	})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	b, _ := os.ReadFile(term)
	if strings.Contains(string(b), "s3cr3t-value") {
		t.Fatalf("a resolved secret reached the termination message: %s", b)
	}
	var out Output
	if err := json.Unmarshal(b, &out); err != nil || !strings.Contains(out.Result, "[redacted]") || !strings.Contains(out.Parameters["applied"], "[redacted]") {
		t.Fatalf("outputs not captured and redacted: %s", b)
	}
}

// The wrapper keeps stdout's TAIL, fits the 4096-byte message, and exits with
// the command's code.
func TestWrapperFitsTheTerminationMessage(t *testing.T) {
	dir := t.TempDir()
	term := filepath.Join(dir, "t")
	big := filepath.Join(dir, "big")
	_ = os.WriteFile(big, []byte(strings.Repeat("x", 6000)), 0o644)
	var sink strings.Builder
	code := Wrap(WrapOptions{Outputs: map[string]string{"big": big}, Command: []string{"sh", "-c", "seq 1 3000; exit 3"}, TerminationLog: term, Stdout: &sink})
	if code != 3 {
		t.Fatalf("exit code %d, want the command's 3", code)
	}
	b, _ := os.ReadFile(term)
	if len(b) > TerminationLimit {
		t.Fatalf("termination message is %d bytes", len(b))
	}
	var out Output
	_ = json.Unmarshal(b, &out)
	if !strings.HasSuffix(out.Result, "3000") || len(out.Truncated) == 0 {
		t.Fatalf("result should be stdout's tail and the cut named: %+v", out.Truncated)
	}
}

// INV-T13: an HTTP step's outputs are the allow-list only: statusCode always,
// headers and body only when declared.
func TestHTTPOutputsPassTheAllowList(t *testing.T) {
	h := http.Header{"Etag": {`"v1"`}, "Set-Cookie": {"session=secret"}}
	body := []byte(`{"token":"t0k3n","build":{"id":42}}`)
	out, ok, err := BuildHTTPOutputs(HTTPSpec{URL: "https://x"}, 200, h, body)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if len(out.Parameters) != 1 || out.Parameters["statusCode"] != "200" {
		t.Fatalf("undeclared outputs leaked: %v", out.Parameters)
	}
	out, _, _ = BuildHTTPOutputs(HTTPSpec{URL: "https://x", Outputs: &HTTPOutputs{Headers: []string{"ETag"}, JSONPath: map[string]string{"build": "$.build.id"}}}, 200, h, body)
	if out.Parameters["header-etag"] != `"v1"` || out.Parameters["build"] != "42" || out.Parameters["body"] != "" {
		t.Fatalf("declared outputs wrong: %v", out.Parameters)
	}
	for _, v := range out.Parameters {
		if strings.Contains(v, "t0k3n") || strings.Contains(v, "session=") {
			t.Fatalf("an undeclared value leaked: %v", out.Parameters)
		}
	}
	// Argo's spelling of the success condition is valid CEL.
	if _, ok, _ := BuildHTTPOutputs(HTTPSpec{SuccessCondition: "response.statusCode == 201"}, 200, h, body); ok {
		t.Fatal("successCondition was not applied")
	}
}
