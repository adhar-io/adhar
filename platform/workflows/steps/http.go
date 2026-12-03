/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
)

// HTTPSpec is the HTTP step's request, as the interpreter hands it over in
// ADHAR_HTTP_SPEC (the JSON of durable.HTTP without its headers, which arrive
// as env so that secret ones are resolved by the kubelet). This package does
// not import the interpreter: it is linked into the small adhar-step binary
// that runs inside step pods.
type HTTPSpec struct {
	URL              string       `json:"url"`
	Method           string       `json:"method,omitempty"`
	Body             string       `json:"body,omitempty"`
	SuccessCondition string       `json:"successCondition,omitempty"`
	TimeoutSeconds   int          `json:"timeoutSeconds,omitempty"`
	Outputs          *HTTPOutputs `json:"outputs,omitempty"`
}

// HTTPOutputs is the output allow-list (INV-T13).
type HTTPOutputs struct {
	Headers  []string          `json:"headers,omitempty"`
	Body     bool              `json:"body,omitempty"`
	JSONPath map[string]string `json:"jsonPath,omitempty"`
}

// CompileSuccessCondition is the same CEL environment as the interpreter's
// validator (CompileSuccessCondition): `response` and nothing else.
func CompileSuccessCondition(expr string) (cel.Program, error) {
	env, err := cel.NewEnv(cel.Variable("response", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		return nil, err
	}
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("successCondition %q: %v", expr, iss.Err())
	}
	return env.Program(ast, cel.CostLimit(100000))
}

// MaxBody is how much of a response body the step reads.
const MaxBody = 1 << 20

// HTTPStep runs an HTTP step from the TENANT namespace's network position
// (§7.11): the request, its headers (secret ones resolved by the kubelet into
// env), the success condition, and an allow-listed output. It returns the
// process exit code: 0 when the condition holds.
func HTTPStep(ctx context.Context, terminationLog string, client *http.Client) int {
	var spec HTTPSpec
	if err := json.Unmarshal([]byte(os.Getenv("ADHAR_HTTP_SPEC")), &spec); err != nil {
		fmt.Fprintf(os.Stderr, "adhar http step: bad spec: %v\n", err)
		return 2
	}
	method := strings.ToUpper(spec.Method)
	if method == "" {
		method = http.MethodGet
	}
	timeout := time.Duration(spec.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if spec.Body != "" {
		body = strings.NewReader(spec.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, spec.URL, body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "adhar http step: %v\n", err)
		return 2
	}
	n, _ := strconv.Atoi(os.Getenv("ADHAR_HTTP_HEADERS"))
	for i := 0; i < n; i++ {
		req.Header.Set(os.Getenv(fmt.Sprintf("ADHAR_HTTP_HEADER_%d_NAME", i)), os.Getenv(fmt.Sprintf("ADHAR_HTTP_HEADER_%d", i)))
	}
	if k := os.Getenv("ADHAR_IDEMPOTENCY_KEY"); k != "" && req.Header.Get("Idempotency-Key") == "" {
		req.Header.Set("Idempotency-Key", k)
	}
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "adhar http step: %v\n", err)
		WriteTermination(terminationLog, Output{Result: "error: " + err.Error()})
		return 1
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, MaxBody))
	out, ok, err := BuildHTTPOutputs(spec, resp.StatusCode, resp.Header, b)
	if err != nil {
		fmt.Fprintf(os.Stderr, "adhar http step: %v\n", err)
		return 2
	}
	WriteTermination(terminationLog, Fit(Redact(out, strings.Split(os.Getenv("ADHAR_REDACT_ENV"), ","))))
	fmt.Fprintf(os.Stdout, "%s %s -> %d\n", method, req.URL.Redacted(), resp.StatusCode)
	if !ok {
		return 1
	}
	return 0
}

var outName = regexp.MustCompile(`[^a-z0-9-]+`)

// BuildHTTPOutputs evaluates the success condition and builds the ALLOW-LISTED
// output: statusCode always; headers only those named; body and jsonPath values
// only when declared (INV-T13). Pure, so it is tested without a network.
func BuildHTTPOutputs(spec HTTPSpec, status int, h http.Header, body []byte) (Output, bool, error) {
	ok := status >= 200 && status < 300
	if spec.SuccessCondition != "" {
		p, err := CompileSuccessCondition(spec.SuccessCondition)
		if err != nil {
			return Output{}, false, err
		}
		headers := map[string]any{}
		for k := range h {
			headers[strings.ToLower(k)] = h.Get(k)
		}
		var parsed any
		if json.Unmarshal(body, &parsed) != nil {
			parsed = string(body)
		}
		v, _, err := p.Eval(map[string]any{"response": map[string]any{"statusCode": status, "body": string(body), "json": parsed, "headers": headers}})
		if err != nil {
			return Output{}, false, fmt.Errorf("successCondition: %v", err)
		}
		b, isBool := v.Value().(bool)
		ok = isBool && b
	}
	out := Output{Result: strconv.Itoa(status), Parameters: map[string]string{"statusCode": strconv.Itoa(status)}}
	if o := spec.Outputs; o != nil {
		for _, name := range o.Headers {
			out.Parameters["header-"+outName.ReplaceAllString(strings.ToLower(name), "-")] = h.Get(name)
		}
		if o.Body {
			out.Parameters["body"] = string(body)
		}
		if len(o.JSONPath) > 0 {
			var doc any
			_ = json.Unmarshal(body, &doc)
			keys := make([]string, 0, len(o.JSONPath))
			for k := range o.JSONPath {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				out.Parameters[k] = jsonPath(doc, o.JSONPath[k])
			}
		}
	}
	return out, ok, nil
}

// jsonPath reads a simple path: $.a.b[0].c (no filters, no wildcards).
func jsonPath(doc any, path string) string {
	cur := doc
	p := strings.TrimPrefix(strings.TrimPrefix(path, "$"), ".")
	for p != "" {
		var seg string
		if i := strings.IndexAny(p, ".["); i == 0 && p[0] == '[' {
			j := strings.Index(p, "]")
			if j < 0 {
				return ""
			}
			idx, err := strconv.Atoi(p[1:j])
			arr, ok := cur.([]any)
			if err != nil || !ok || idx < 0 || idx >= len(arr) {
				return ""
			}
			cur, p = arr[idx], strings.TrimPrefix(p[j+1:], ".")
			continue
		} else if i < 0 {
			seg, p = p, ""
		} else {
			seg, p = p[:i], strings.TrimPrefix(p[i:], ".")
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[seg]
	}
	switch v := cur.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}
