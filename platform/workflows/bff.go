/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// TemporalBFF is the CLI's client of the console's READ routes for durable
// workflows, `/api/workflows/temporal/*` (design 0029 §8.9, §8.10). Reads of a
// Temporal run go through the console because only the console may turn a
// person's token into one Temporal accepts (token exchange, D-11) — after its
// own SelfSubjectAccessReview as that person in the run's namespace. The CLI
// never talks to Temporal and holds no Temporal credential.
//
// Writes never come here: they are request objects (DurableRun,
// DurableApproval, DurableRunAction) created with the caller's kubeconfig.
//
// Every route is a GET except /lint and the query route, which Temporal
// classifies as a read; the client has no method that could change a run
// (TestTemporalBFFClientHasNoMutatingMethod).
type TemporalBFF struct {
	base  string // https://console.<host>/api/workflows/temporal
	http  *http.Client
	token string // the caller's platform (Keycloak) access token
}

// TemporalBFFPath is where the console serves the routes.
const TemporalBFFPath = "/api/workflows/temporal"

// ErrNoPlatformToken: the CLI has no platform session to read with.
var ErrNoPlatformToken = errors.New("reading durable workflow runs needs your platform sign-in: run `adhar auth login` (or pass --token \"$(adhar auth token)\")")

// NewTemporalBFF builds the client. consoleURL is the console's public origin.
func NewTemporalBFF(consoleURL, token string, hc *http.Client) (*TemporalBFF, error) {
	u, err := url.Parse(strings.TrimRight(consoleURL, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("console URL %q is not an http(s) origin", consoleURL)
	}
	if u.Scheme == "http" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" {
		// A bearer never crosses the network in clear text.
		return nil, fmt.Errorf("console URL %q is not https", consoleURL)
	}
	token = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(token), "Bearer "))
	if token == "" {
		return nil, ErrNoPlatformToken
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	return &TemporalBFF{base: u.Scheme + "://" + u.Host + TemporalBFFPath, http: hc, token: token}, nil
}

// ConsoleURLFromIssuer derives the console's origin from the platform realm's
// issuer: https://keycloak.<host>[:port]/realms/<realm> → https://console.<host>[:port].
func ConsoleURLFromIssuer(issuer string) (string, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("issuer %q is not a URL", issuer)
	}
	host, ok := strings.CutPrefix(u.Host, "keycloak.")
	if !ok {
		return "", fmt.Errorf("issuer %q is not the platform's keycloak.<host>; pass --console-url", issuer)
	}
	return u.Scheme + "://console." + host, nil
}

// Scopes of a run (§4.3): the canvas namespace `<ns>.adhar` or the code namespace `<ns>`.
const (
	ScopeCanvas = "canvas"
	ScopeCode   = "code"
)

// TemporalRef names a durable run: temporal:NS/SCOPE/WID[/RID] (the console's
// run reference, so a link copied from one pastes into the other).
type TemporalRef struct {
	Namespace  string
	Scope      string
	WorkflowID string
	RunID      string
}

// TemporalRefPrefix marks a durable run reference.
const TemporalRefPrefix = "temporal:"

func (r TemporalRef) String() string {
	s := TemporalRefPrefix + r.Namespace + "/" + r.Scope + "/" + r.WorkflowID
	if r.RunID != "" {
		s += "/" + r.RunID
	}
	return s
}

// widRE: Temporal workflow ids here are interpreter-made (`<def>-<hash8>`,
// `<wid>.<node path>`) or `<type>-<hash8>`; nothing needs a slash.
var widRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@~\[\]-]{0,254}$`)

// ParseTemporalRef parses temporal:NS/SCOPE/WID[/RID]. ok is false when ref is
// not a durable reference at all (an Argo run name).
func ParseTemporalRef(ref string) (TemporalRef, bool, error) {
	rest, ok := strings.CutPrefix(ref, TemporalRefPrefix)
	if !ok {
		return TemporalRef{}, false, nil
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || len(parts) > 4 {
		return TemporalRef{}, true, fmt.Errorf("%q: a durable run is temporal:NAMESPACE/canvas|code/WORKFLOW_ID[/RUN_ID]", ref)
	}
	r := TemporalRef{Namespace: parts[0], Scope: parts[1], WorkflowID: parts[2]}
	if len(parts) == 4 {
		r.RunID = parts[3]
	}
	return r, true, r.Validate()
}

// Validate refuses a reference that could steer a request path.
func (r TemporalRef) Validate() error {
	if errs := validation.IsDNS1123Label(r.Namespace); len(errs) > 0 {
		return fmt.Errorf("namespace %q: %s", r.Namespace, strings.Join(errs, "; "))
	}
	if r.Scope != ScopeCanvas && r.Scope != ScopeCode {
		return fmt.Errorf("scope %q is neither canvas nor code", r.Scope)
	}
	if !widRE.MatchString(r.WorkflowID) {
		return fmt.Errorf("workflow id %q is not valid", r.WorkflowID)
	}
	if r.RunID != "" && !widRE.MatchString(r.RunID) {
		return fmt.Errorf("run id %q is not valid", r.RunID)
	}
	return nil
}

// TemporalAPIError is a BFF answer other than 2xx: {error, detail}.
type TemporalAPIError struct {
	Status  int
	Message string
	Detail  string
}

func (e *TemporalAPIError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return "the console did not accept your platform token (expired? run `adhar auth login`): " + e.Message
	case http.StatusNotFound:
		if e.Message == "" {
			return "not found (or not yours to see)"
		}
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s (%s)", e.Message, e.Detail)
	}
	if e.Message == "" {
		return fmt.Sprintf("the console answered %d", e.Status)
	}
	return e.Message
}

// RunFilter narrows a run list (§8.9). The console builds the visibility
// query from these fields; a free-text query is never sent (or accepted).
type RunFilter struct {
	Status     string // Running | Completed | Failed | Canceled | Terminated | TimedOut | ContinuedAsNew
	Type       string
	Definition string
	Submitter  string
	Since      string // a duration: 24h, 7d
	PageToken  string
}

func (f RunFilter) values() url.Values {
	v := url.Values{}
	for k, x := range map[string]string{"status": f.Status, "type": f.Type, "definition": f.Definition,
		"submitter": f.Submitter, "since": f.Since, "pageToken": f.PageToken} {
		if x != "" {
			v.Set(k, x)
		}
	}
	return v
}

// TemporalRun is one execution as the console lists it (the fields of
// Temporal's WorkflowExecutionInfo the CLI shows).
type TemporalRun struct {
	WorkflowID string            `json:"workflowId"`
	RunID      string            `json:"runId"`
	Type       string            `json:"type"`
	Status     string            `json:"status"`
	StartTime  string            `json:"startTime,omitempty"`
	CloseTime  string            `json:"closeTime,omitempty"`
	Definition string            `json:"definition,omitempty"`
	Submitter  string            `json:"submitter,omitempty"`
	Provenance string            `json:"provenance,omitempty"`
	Awaiting   []string          `json:"awaiting,omitempty"`
	TaskQueue  string            `json:"taskQueue,omitempty"`
	Extra      map[string]string `json:"-"`
}

// TemporalRunList is a page of runs.
type TemporalRunList struct {
	Runs          []TemporalRun `json:"runs"`
	NextPageToken string        `json:"nextPageToken,omitempty"`
}

func (b *TemporalBFF) path(ns, scope string, rest ...string) (string, error) {
	if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
		return "", fmt.Errorf("namespace %q: %s", ns, strings.Join(errs, "; "))
	}
	p := "/" + ns
	if scope != "" {
		if scope != ScopeCanvas && scope != ScopeCode {
			return "", fmt.Errorf("scope %q is neither canvas nor code", scope)
		}
		p += "/" + scope
	}
	for _, s := range rest {
		p += "/" + url.PathEscape(s)
	}
	return p, nil
}

func (b *TemporalBFF) runPath(r TemporalRef, rest ...string) (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	rid := r.RunID
	if rid == "" {
		rid = "latest"
	}
	return b.path(r.Namespace, r.Scope, append([]string{"runs", r.WorkflowID, rid}, rest...)...)
}

func (b *TemporalBFF) do(ctx context.Context, method, path string, q url.Values, body any, out any) error {
	resp, err := b.send(ctx, method, path, q, body, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("the console's answer to %s is not JSON: %w", path, err)
	}
	return nil
}

func (b *TemporalBFF) send(ctx context.Context, method, path string, q url.Values, body any, accept string) (*http.Response, error) {
	u := b.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reaching the console: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		e := &TemporalAPIError{Status: resp.StatusCode}
		var m struct {
			Error  string `json:"error"`
			Detail string `json:"detail"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&m) == nil {
			e.Message, e.Detail = m.Error, m.Detail
		}
		if resp.StatusCode == http.StatusForbidden && e.Message == "" {
			e.Message = "your account has no access to this project's Temporal namespace"
		}
		return nil, e
	}
	return resp, nil
}

// Capabilities is GET /capabilities: whether the platform runs Temporal.
func (b *TemporalBFF) Capabilities(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	return out, b.do(ctx, http.MethodGet, "/capabilities", nil, nil, &out)
}

// ListRuns is GET /:ns/:scope/runs.
func (b *TemporalBFF) ListRuns(ctx context.Context, ns, scope string, f RunFilter) (*TemporalRunList, error) {
	p, err := b.path(ns, scope, "runs")
	if err != nil {
		return nil, err
	}
	var out TemporalRunList
	return &out, b.do(ctx, http.MethodGet, p, f.values(), nil, &out)
}

// CountRuns is GET /:ns/:scope/runs/count.
func (b *TemporalBFF) CountRuns(ctx context.Context, ns, scope string, f RunFilter) (int64, error) {
	p, err := b.path(ns, scope, "runs", "count")
	if err != nil {
		return 0, err
	}
	var out struct {
		Count int64 `json:"count"`
	}
	return out.Count, b.do(ctx, http.MethodGet, p, f.values(), nil, &out)
}

// GetRun is GET /:ns/:scope/runs/:wid/:rid (rid "latest" when unset).
func (b *TemporalBFF) GetRun(ctx context.Context, r TemporalRef) (map[string]any, error) {
	p, err := b.runPath(r)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, b.do(ctx, http.MethodGet, p, nil, nil, &out)
}

// History reads a run's history. Without follow it returns every event; with
// follow it streams them (SSE) to fn until the run closes or ctx ends. Events
// are Temporal's HistoryEvent JSON.
func (b *TemporalBFF) History(ctx context.Context, r TemporalRef, follow bool, fn func(json.RawMessage) error) error {
	p, err := b.runPath(r, "history")
	if err != nil {
		return err
	}
	if !follow {
		q := url.Values{}
		for {
			var page struct {
				Events        []json.RawMessage `json:"events"`
				NextPageToken string            `json:"nextPageToken"`
			}
			if err := b.do(ctx, http.MethodGet, p, q, nil, &page); err != nil {
				return err
			}
			for _, e := range page.Events {
				if err := fn(e); err != nil {
					return err
				}
			}
			if page.NextPageToken == "" {
				return nil
			}
			q.Set("pageToken", page.NextPageToken)
		}
	}
	resp, err := b.send(ctx, http.MethodGet, p, url.Values{"follow": {"true"}}, nil, "text/event-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return readSSE(resp.Body, fn)
}

// readSSE hands each `data:` payload of an event stream to fn; an `event:
// error` carries {error, detail}.
func readSSE(r io.Reader, fn func(json.RawMessage) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var data strings.Builder
	event := ""
	flush := func() error {
		defer func() { data.Reset(); event = "" }()
		if data.Len() == 0 {
			return nil
		}
		if event == "error" {
			var m struct{ Error, Detail string }
			_ = json.Unmarshal([]byte(data.String()), &m)
			return &TemporalAPIError{Status: http.StatusBadGateway, Message: m.Error, Detail: m.Detail}
		}
		if event == "end" {
			return io.EOF
		}
		return fn(json.RawMessage(data.String()))
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if err := flush(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return sc.Err()
}

// Query is the one upstream POST, classified read by Temporal: GET
// /:ns/:scope/runs/:wid/:rid/query/:name. The console allow-lists the names.
func (b *TemporalBFF) Query(ctx context.Context, r TemporalRef, name string) (json.RawMessage, error) {
	p, err := b.runPath(r, "query", name)
	if err != nil {
		return nil, err
	}
	var out json.RawMessage
	return out, b.do(ctx, http.MethodGet, p, nil, nil, &out)
}

// Schedules is GET /:ns/schedules.
func (b *TemporalBFF) Schedules(ctx context.Context, ns string) ([]map[string]any, error) {
	p, err := b.path(ns, "", "schedules")
	if err != nil {
		return nil, err
	}
	var out struct {
		Schedules []map[string]any `json:"schedules"`
	}
	return out.Schedules, b.do(ctx, http.MethodGet, p, nil, nil, &out)
}

// Schedule is GET /:ns/schedules/:id.
func (b *TemporalBFF) Schedule(ctx context.Context, ns, id string) (map[string]any, error) {
	p, err := b.path(ns, "", "schedules", id)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, b.do(ctx, http.MethodGet, p, nil, nil, &out)
}

// TaskQueue is GET /:ns/:scope/task-queues/:name: pollers and backlog.
func (b *TemporalBFF) TaskQueue(ctx context.Context, ns, scope, name string) (map[string]any, error) {
	p, err := b.path(ns, scope, "task-queues", name)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, b.do(ctx, http.MethodGet, p, nil, nil, &out)
}
