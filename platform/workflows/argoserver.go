/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
)

// ArgoServer reaches argo-server THROUGH THE API SERVER'S SERVICE PROXY, as
// the caller:
//
//	<api server>/api/v1/namespaces/<platform ns>/services/argo-server:web/proxy/api/v1/…
//
// No port-forward (nothing to leak or tear down) and no second address to
// configure; the kubeconfig that reaches the cluster reaches the engine.
//
// The identity is the subtle part. argo-server runs --auth-mode=client: it
// acts with the bearer token the request carries, so it never does more than
// the caller could. But the API server DELETES the Authorization header once
// it has authenticated a request (k8s.io/apiserver filters/authentication.go),
// so a bearer sent the usual way never reaches the proxied service. argo-server
// also reads the token from a cookie named `authorization` (server/auth/
// gatekeeper.go, v4.1.6 — what its own UI uses), and the service proxy passes
// cookies through untouched. So the client mirrors the caller's own
// Authorization header — whatever the kubeconfig produced it from: a static
// token, a token file, an exec plugin, an OIDC auth provider — into that cookie,
// beneath client-go's auth wrappers, where the final header is visible.
//
// A kubeconfig that authenticates with a client certificate has no bearer to
// mirror; argo-server in client mode cannot act as a certificate. Those callers
// pass a token they hold (`--token "$(adhar auth token)"`), or get
// ErrNoBearer, which the CLI turns into exit 3.
type ArgoServer struct {
	base      string
	http      *http.Client
	namespace string // the platform namespace argo-server runs in
}

// ErrNoBearer is returned when the caller's credentials carry no bearer token
// argo-server could act with.
var ErrNoBearer = errors.New("needs a bearer token the API server accepts, and this kubeconfig authenticates without one (a client certificate); " +
	"pass --token \"$(adhar auth token)\", or use the console for this action")

// NewArgoServer builds the client for the cluster cfg names. token, when not
// empty, is used for argo-server instead of the kubeconfig's own bearer (the
// API server still authenticates the proxy request with the kubeconfig).
func NewArgoServer(cfg *rest.Config, platformNamespace, token string) (*ArgoServer, error) {
	c := rest.CopyConfig(cfg)
	// Wrap is applied INNERMOST: client-go adds bearer, exec and auth-provider
	// wrappers around it, so this round tripper sees the request as it leaves.
	c.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &bearerCookie{next: rt, override: strings.TrimSpace(token)}
	})
	hc, err := rest.HTTPClientFor(c)
	if err != nil {
		return nil, fmt.Errorf("building the argo-server client: %w", err)
	}
	return &ArgoServer{
		base: fmt.Sprintf("%s/api/v1/namespaces/%s/services/%s:%s/proxy",
			strings.TrimRight(c.Host, "/"), platformNamespace, ArgoServerService, ArgoServerPort),
		http:      hc,
		namespace: platformNamespace,
	}, nil
}

// NewArgoServerForTest points the client at base with a plain HTTP client.
func NewArgoServerForTest(base string, hc *http.Client) *ArgoServer {
	return &ArgoServer{base: strings.TrimRight(base, "/"), http: hc, namespace: "adhar-system"}
}

// bearerCookie copies the request's bearer into the `authorization` cookie
// argo-server reads, and refuses to send a request that has none.
type bearerCookie struct {
	next     http.RoundTripper
	override string
}

func (b *bearerCookie) RoundTrip(req *http.Request) (*http.Response, error) {
	bearer := req.Header.Get("Authorization")
	if b.override != "" {
		bearer = b.override
		if !strings.HasPrefix(strings.ToLower(bearer), "bearer ") {
			bearer = "Bearer " + bearer
		}
	}
	if !strings.HasPrefix(strings.ToLower(bearer), "bearer ") {
		return nil, ErrNoBearer
	}
	if strings.ContainsAny(bearer, ";\r\n\"") {
		// It would end the cookie early or split the header; no real token does.
		return nil, ErrNoBearer
	}
	r := req.Clone(req.Context())
	// Exactly what argo-server's own UI sends: `authorization=Bearer <token>`.
	r.Header.Add("Cookie", "authorization="+bearer)
	return b.next.RoundTrip(r)
}

// RetryOptions are the knobs of a retry.
type RetryOptions struct {
	RestartSuccessful bool
	NodeFieldSelector string
	Parameters        map[string]string
}

// Retry retries a failed run in place: PUT /api/v1/workflows/{ns}/{name}/retry.
func (a *ArgoServer) Retry(ctx context.Context, namespace, name string, o RetryOptions) (*unstructured.Unstructured, error) {
	if err := validNames(namespace, name); err != nil {
		return nil, err
	}
	body := map[string]interface{}{"name": name, "namespace": namespace}
	if o.RestartSuccessful {
		body["restartSuccessful"] = true
	}
	if o.NodeFieldSelector != "" {
		body["nodeFieldSelector"] = o.NodeFieldSelector
	}
	if p := paramStrings(o.Parameters); len(p) > 0 {
		body["parameters"] = p
	}
	return a.workflowCall(ctx, http.MethodPut, fmt.Sprintf("/api/v1/workflows/%s/%s/retry", namespace, name), body)
}

// ResubmitMemoized resubmits a run reusing its memoized outputs. Only
// argo-server can do this; the plain resubmit is a create through the
// kubeconfig (BuildResubmission).
func (a *ArgoServer) ResubmitMemoized(ctx context.Context, namespace, name string, params map[string]string) (*unstructured.Unstructured, error) {
	if err := validNames(namespace, name); err != nil {
		return nil, err
	}
	body := map[string]interface{}{"name": name, "namespace": namespace, "memoized": true}
	if p := paramStrings(params); len(p) > 0 {
		body["parameters"] = p
	}
	return a.workflowCall(ctx, http.MethodPut, fmt.Sprintf("/api/v1/workflows/%s/%s/resubmit", namespace, name), body)
}

// Decide records a decision on a waiting node and resumes it: `set` (message
// and supplied outputs) and then `resume`, both pinned to that one node.
func (a *ArgoServer) Decide(ctx context.Context, namespace, name string, d Decision) (*unstructured.Unstructured, error) {
	if err := validNames(namespace, name); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(d.NodeFieldSelector, "id=") {
		// Never a broader selector: one decision decides one node.
		return nil, fmt.Errorf("a decision must name one node by id, not %q", d.NodeFieldSelector)
	}
	set := map[string]interface{}{"name": name, "namespace": namespace, "nodeFieldSelector": d.NodeFieldSelector, "message": d.Message}
	if d.OutputParameters != "" {
		set["outputParameters"] = d.OutputParameters
	}
	if d.Phase != "" {
		set["phase"] = d.Phase
	}
	wf, err := a.workflowCall(ctx, http.MethodPut, fmt.Sprintf("/api/v1/workflows/%s/%s/set", namespace, name), set)
	if err != nil {
		return nil, fmt.Errorf("recording the decision: %w", err)
	}
	if !d.Resumes() {
		// The node ended with the decision; resuming it would be a second one.
		return wf, nil
	}
	resume := map[string]interface{}{"name": name, "namespace": namespace, "nodeFieldSelector": d.NodeFieldSelector}
	wf, err = a.workflowCall(ctx, http.MethodPut, fmt.Sprintf("/api/v1/workflows/%s/%s/resume", namespace, name), resume)
	if err != nil {
		return nil, fmt.Errorf("the decision is recorded but resuming the node failed (run `adhar workflow approve` again to resume it): %w", err)
	}
	return wf, nil
}

// ArchiveQuery filters the archive. Only label filters built here are sent:
// never a field selector — GHSA-q65w-j2vp-47c4 was a cross-namespace read
// through exactly that — and the namespace is always pinned.
type ArchiveQuery struct {
	Namespace string
	Labels    map[string]string
	Limit     int
	Continue  string
}

// ArchiveList lists archived runs of one namespace.
func (a *ArgoServer) ArchiveList(ctx context.Context, q ArchiveQuery) ([]unstructured.Unstructured, string, error) {
	if errs := validation.IsDNS1123Label(q.Namespace); len(errs) > 0 {
		return nil, "", fmt.Errorf("the archive is read one namespace at a time; %q is not a namespace", q.Namespace)
	}
	v := url.Values{}
	v.Set("namespace", q.Namespace)
	if sel := LabelSelector(q.Labels); sel != "" {
		v.Set("listOptions.labelSelector", sel)
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	v.Set("listOptions.limit", strconv.Itoa(limit))
	if q.Continue != "" {
		v.Set("listOptions.continue", q.Continue)
	}
	var out struct {
		Items    []map[string]interface{} `json:"items"`
		Metadata struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
	}
	if err := a.do(ctx, http.MethodGet, "/api/v1/archived-workflows?"+v.Encode(), nil, &out); err != nil {
		return nil, "", err
	}
	items := make([]unstructured.Unstructured, 0, len(out.Items))
	for _, it := range out.Items {
		u := unstructured.Unstructured{Object: it}
		// Defence in depth: whatever the server returns, a row from another
		// namespace is not shown.
		if u.GetNamespace() != q.Namespace {
			continue
		}
		items = append(items, u)
	}
	return items, out.Metadata.Continue, nil
}

// ArchiveGet reads one archived run, and reports it as not found unless it
// belongs to namespace: a UID is guessable across namespaces, a namespace is
// what the caller is authorised in.
func (a *ArgoServer) ArchiveGet(ctx context.Context, namespace, uid string) (*unstructured.Unstructured, error) {
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return nil, fmt.Errorf("%q is not a namespace", namespace)
	}
	if !validUID(uid) {
		return nil, fmt.Errorf("%q is not a run UID", uid)
	}
	var obj map[string]interface{}
	if err := a.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/archived-workflows/%s?namespace=%s", uid, url.QueryEscape(namespace)), nil, &obj); err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: obj}
	if u.GetNamespace() != namespace {
		return nil, &APIError{Status: http.StatusNotFound, Message: fmt.Sprintf("no archived run %s in %s", uid, namespace)}
	}
	return u, nil
}

// ArchiveRetry retries an archived run (one whose live object is gone):
// PUT /api/v1/archived-workflows/{uid}/retry. The archived run is read first
// and must belong to namespace (ArchiveGet), the console BFF's archiveAction
// rule: argo-server would otherwise accept a guessed UID from another
// namespace and act on it in the namespace the request names.
func (a *ArgoServer) ArchiveRetry(ctx context.Context, namespace, uid string, o RetryOptions) (*unstructured.Unstructured, error) {
	wf, err := a.ArchiveGet(ctx, namespace, uid)
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{"uid": uid, "name": wf.GetName(), "namespace": namespace}
	if o.RestartSuccessful {
		body["restartSuccessful"] = true
	}
	if o.NodeFieldSelector != "" {
		body["nodeFieldSelector"] = o.NodeFieldSelector
	}
	if p := paramStrings(o.Parameters); len(p) > 0 {
		body["parameters"] = p
	}
	return a.workflowCall(ctx, http.MethodPut, fmt.Sprintf("/api/v1/archived-workflows/%s/retry", uid), body)
}

// ArchiveResubmit starts a new run from an archived one:
// PUT /api/v1/archived-workflows/{uid}/resubmit, namespace-pinned as
// ArchiveRetry is.
func (a *ArgoServer) ArchiveResubmit(ctx context.Context, namespace, uid string, memoized bool, params map[string]string) (*unstructured.Unstructured, error) {
	wf, err := a.ArchiveGet(ctx, namespace, uid)
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{"uid": uid, "name": wf.GetName(), "namespace": namespace}
	if memoized {
		body["memoized"] = true
	}
	if p := paramStrings(params); len(p) > 0 {
		body["parameters"] = p
	}
	return a.workflowCall(ctx, http.MethodPut, fmt.Sprintf("/api/v1/archived-workflows/%s/resubmit", uid), body)
}

// LabelSelector renders an equality selector with sorted keys.
func LabelSelector(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+labels[k])
	}
	return strings.Join(parts, ",")
}

func (a *ArgoServer) workflowCall(ctx context.Context, method, path string, body interface{}) (*unstructured.Unstructured, error) {
	var obj map[string]interface{}
	if err := a.do(ctx, method, path, body, &obj); err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: obj}, nil
}

// APIError is a refusal from argo-server or from the API server in front of it.
type APIError struct {
	Status  int
	Message string
	// Proxy is true when the API server refused or could not proxy the
	// request, false when argo-server itself answered.
	Proxy bool
}

func (e *APIError) Error() string {
	switch {
	case e.Proxy && e.Status == http.StatusForbidden:
		return "the API server will not proxy this request to argo-server for you: " + e.Message +
			"\n  Reaching argo-server needs `services/proxy` on argo-server:web in the platform namespace; argo-server then acts with your own rights"
	case e.Proxy && e.Status == http.StatusNotFound:
		return "argo-server is not running on this cluster (no Service argo-server); the argo-workflows package is off: " + e.Message
	case e.Proxy && e.Status == http.StatusServiceUnavailable:
		return "argo-server has no ready endpoint: " + e.Message
	case e.Status == http.StatusUnauthorized:
		return "argo-server did not accept your token (it must be one the API server accepts): " + e.Message
	case e.Status == http.StatusForbidden:
		return "argo-server refused: your Kubernetes rights do not allow this: " + e.Message
	case e.Status == http.StatusNotFound:
		return "not found: " + e.Message
	}
	return fmt.Sprintf("argo-server answered %d: %s", e.Status, e.Message)
}

// SendEvent posts payload to argo-server's event endpoint for namespace and
// discriminator, exactly as a webhook sender or the platform relay would:
// argo-server evaluates the namespace's WorkflowEventBindings and submits what
// matches AS THE BEARER (the client's token). headers are sent as given; only
// `X-` headers reach a binding, as metadata. The endpoint is asynchronous: 200
// means queued, and a full queue answers 503.
func (a *ArgoServer) SendEvent(ctx context.Context, namespace, discriminator string, payload []byte, headers map[string]string) error {
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return fmt.Errorf("namespace %q: %s", namespace, strings.Join(errs, "; "))
	}
	if discriminator == "" || strings.ContainsAny(discriminator, "/?#%") {
		return fmt.Errorf("discriminator %q is not a path segment", discriminator)
	}
	if !json.Valid(payload) {
		return errors.New("the event payload is not JSON")
	}
	return a.doHeaders(ctx, http.MethodPost, EventPath(namespace, discriminator), json.RawMessage(payload), nil, headers)
}

func (a *ArgoServer) do(ctx context.Context, method, path string, body, out interface{}) error {
	return a.doHeaders(ctx, method, path, body, out, nil)
}

func (a *ArgoServer) doHeaders(ctx context.Context, method, path string, body, out interface{}, headers map[string]string) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		if errors.Is(err, ErrNoBearer) {
			return ErrNoBearer
		}
		return fmt.Errorf("reaching argo-server through the API server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode >= 300 {
		return decodeError(resp.StatusCode, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("argo-server answered something that is not JSON: %w", err)
	}
	return nil
}

// decodeError tells the API server's own refusals (a metav1.Status: kind
// Status) from argo-server's (grpc-gateway: {code, message}).
func decodeError(status int, raw []byte) error {
	var s struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(raw, &s)
	msg := strings.TrimSpace(s.Message)
	if msg == "" {
		msg = strings.TrimSpace(s.Error)
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
	}
	return &APIError{Status: status, Message: msg, Proxy: s.Kind == "Status"}
}

func validNames(namespace, name string) error {
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return fmt.Errorf("%q is not a namespace", namespace)
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("%q is not a run name", name)
	}
	return nil
}

func validUID(uid string) bool {
	if len(uid) < 8 || len(uid) > 64 {
		return false
	}
	for _, r := range uid {
		if !(r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func paramStrings(params map[string]string) []string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+params[k])
	}
	return out
}
