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
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ArgoGate is the CLI's client of the console's Argo Workflows actions,
// `/api/workflows/{runs,archive}` (design 0026 §6.4, drift 19): retry,
// memoized resubmit, approve/reject and the archive — the things only
// argo-server serves.
//
// The CLI does not call argo-server itself. argo-server (auth-mode client)
// acts with whatever bearer it is handed and enforces no approver policy, and
// the only path to it from outside the cluster, the API server's service
// proxy, needs `services/proxy` on argo-server — a right that, together with
// `update workflows`, would let anyone resume an approval step without being
// an approver. The console's BFF is the gate instead: it verifies the caller's
// platform token (issued to the `adhar-cli` client, audience `adhar-console`),
// asks ONE SelfSubjectAccessReview as that person in the run's namespace,
// applies the approver rule (approvers, forbidSelfApproval) on approvals, pins
// the namespace into every argo-server call and records the action. The CLI
// therefore holds nothing a team member does not already hold.
type ArgoGate struct {
	base  string // https://console.<host>/api/workflows
	http  *http.Client
	token string // the caller's platform (Keycloak) access token
}

// ArgoGatePath is where the console serves the routes.
const ArgoGatePath = "/api/workflows"

// ErrNoGateToken: the CLI has no platform sign-in to hand the console.
var ErrNoGateToken = errors.New("retry, memoized resubmit, approve/reject and the archive go through the console, as your platform sign-in, and there is none: " +
	"run `adhar auth login` (or pass --token \"$(adhar auth token)\")")

// NewArgoGate builds the client. consoleURL is the console's public origin.
func NewArgoGate(consoleURL, token string, hc *http.Client) (*ArgoGate, error) {
	origin, err := consoleOrigin(consoleURL)
	if err != nil {
		return nil, err
	}
	token = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(token), "Bearer "))
	if token == "" {
		return nil, ErrNoGateToken
	}
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Minute}
	}
	return &ArgoGate{base: origin + ArgoGatePath, http: hc, token: token}, nil
}

// consoleOrigin validates the console's origin: https, or http only to this
// machine — a bearer never crosses the network in clear text.
func consoleOrigin(consoleURL string) (string, error) {
	u, err := url.Parse(strings.TrimRight(consoleURL, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("console URL %q is not an http(s) origin", consoleURL)
	}
	if u.Scheme == "http" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" {
		return "", fmt.Errorf("console URL %q is not https", consoleURL)
	}
	return u.Scheme + "://" + u.Host, nil
}

// GateError is a refusal from the console: its `{error, detail}` and the
// HTTP status.
type GateError struct {
	Status int
	Code   string
	Detail string
}

func (e *GateError) Error() string {
	d := e.Detail
	if d == "" {
		d = e.Code
	}
	switch {
	case e.Status == http.StatusUnauthorized:
		return "the console did not accept your platform token (expired? run `adhar auth login`, or pass --token \"$(adhar auth token)\"): " + d
	case e.Status == http.StatusForbidden:
		return "the console refused: " + d
	case e.Status == http.StatusNotFound:
		return "not found: " + d
	case e.Status == http.StatusServiceUnavailable && (e.Code == "argo_not_configured" || e.Code == "argo_unavailable"):
		return "argo-server is unavailable: " + d
	case e.Status == http.StatusConflict, e.Status == http.StatusBadRequest, e.Status == http.StatusServiceUnavailable:
		return d
	}
	return fmt.Sprintf("the console answered %d: %s", e.Status, d)
}

// RetryOptions are the knobs of a retry.
type RetryOptions struct {
	RestartSuccessful bool
	// NodeFieldSelector names the step to re-run, as id=<node id>.
	NodeFieldSelector string
	Parameters        map[string]string
}

// GateRun is the run an action created or changed, as the console reports it.
type GateRun struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	UID       string `json:"uid,omitempty"`
	Phase     string `json:"phase,omitempty"`
	// Warning is set when the action took but something after it did not
	// (the console could not record the person as the run's submitter).
	Warning string `json:"-"`
}

// Object is the run as an object carrying only what the console reported.
func (r *GateRun) Object() *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow",
		"metadata": map[string]interface{}{"name": r.Name, "namespace": r.Namespace},
	}}
	if r.UID != "" {
		_ = unstructured.SetNestedField(u.Object, r.UID, "metadata", "uid")
	}
	if r.Phase != "" {
		_ = unstructured.SetNestedField(u.Object, r.Phase, "status", "phase")
	}
	return u
}

// GateDecision is what the console recorded for a decision.
type GateDecision struct {
	Decision string `json:"decision"`
	Approver string `json:"approver"`
	NodeID   string `json:"nodeId"`
	Message  string `json:"message"`
}

// Retry retries a failed run in place: POST /runs/{ns}/{name}/retry. The
// console accepts a node only by id (`id=<node id>`); resolve a wider selector
// against the run first (ResolveNodeSelector).
func (g *ArgoGate) Retry(ctx context.Context, namespace, name string, o RetryOptions) (*GateRun, error) {
	if err := validNames(namespace, name); err != nil {
		return nil, err
	}
	body, err := retryBody(o)
	if err != nil {
		return nil, err
	}
	return g.runAction(ctx, "/runs/"+namespace+"/"+name+"/retry", body)
}

// ResubmitMemoized starts a new run reusing the earlier run's memoized step
// outputs: POST /runs/{ns}/{name}/resubmit {memoized: true}. The plain
// resubmit is a create made with the kubeconfig (BuildResubmission).
func (g *ArgoGate) ResubmitMemoized(ctx context.Context, namespace, name string, params map[string]string) (*GateRun, error) {
	if err := validNames(namespace, name); err != nil {
		return nil, err
	}
	body := map[string]interface{}{"memoized": true}
	if p := paramStrings(params); len(p) > 0 {
		body["parameters"] = p
	}
	return g.runAction(ctx, "/runs/"+namespace+"/"+name+"/resubmit", body)
}

// Decide approves or rejects the waiting node nodeID: POST
// /runs/{ns}/{name}/approve. The console decides whether the caller may — an
// eligible approver, and not the submitter where the node forbids it — and
// signs the decision with the person the token names.
func (g *ArgoGate) Decide(ctx context.Context, namespace, name, nodeID, decision, comment string) (*GateDecision, error) {
	if err := validNames(namespace, name); err != nil {
		return nil, err
	}
	if errs := validation.IsDNS1123Subdomain(nodeID); len(errs) > 0 {
		return nil, fmt.Errorf("%q is not a node id", nodeID)
	}
	if decision != DecisionApprove && decision != DecisionReject {
		return nil, fmt.Errorf("decision %q is neither %s nor %s", decision, DecisionApprove, DecisionReject)
	}
	var out GateDecision
	if err := g.do(ctx, http.MethodPost, "/runs/"+namespace+"/"+name+"/approve", nil,
		map[string]interface{}{"nodeId": nodeID, "decision": decision, "comment": comment}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ArchiveQuery filters the archive of ONE namespace. The console filters by
// phase, template and submitter (Labels LabelPhase, LabelWorkflowTemplate and
// LabelSubmitter); it never forwards a field selector (GHSA-q65w-j2vp-47c4).
type ArchiveQuery struct {
	Namespace string
	Labels    map[string]string
	Limit     int
	Continue  string
	// Since keeps runs that started at or after this time (zero: all).
	Since time.Time
}

// archiveFilters are the labels the console's archive filter reads.
var archiveFilters = map[string]string{LabelPhase: "phase", LabelWorkflowTemplate: "template", LabelSubmitter: "submitter"}

// ArchiveList lists archived runs of one namespace: GET /archive/{ns}. Each
// row is the console's summary as an object, so it reads like a live run.
func (g *ArgoGate) ArchiveList(ctx context.Context, q ArchiveQuery) ([]unstructured.Unstructured, string, error) {
	if errs := validation.IsDNS1123Label(q.Namespace); len(errs) > 0 {
		return nil, "", fmt.Errorf("the archive is read one namespace at a time; %q is not a namespace", q.Namespace)
	}
	v := url.Values{}
	for k, val := range q.Labels {
		key, ok := archiveFilters[k]
		if !ok {
			return nil, "", fmt.Errorf("the archive is filtered by phase, template and submitter only, not by %s", k)
		}
		v.Set(key, val)
	}
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	v.Set("limit", strconv.Itoa(limit))
	if q.Continue != "" {
		v.Set("continue", q.Continue)
	}
	if !q.Since.IsZero() {
		v.Set("since", q.Since.UTC().Format(time.RFC3339))
	}
	var out struct {
		Namespace string         `json:"namespace"`
		Items     []archivedItem `json:"items"`
		Continue  string         `json:"continue"`
	}
	if err := g.do(ctx, http.MethodGet, "/archive/"+q.Namespace, v, nil, &out); err != nil {
		return nil, "", err
	}
	items := make([]unstructured.Unstructured, 0, len(out.Items))
	for _, it := range out.Items {
		// Defence in depth: whatever the console returns, a row from another
		// namespace is not shown.
		if it.Namespace != q.Namespace {
			continue
		}
		items = append(items, *it.object())
	}
	return items, out.Continue, nil
}

// archivedItem is the console's ArchivedSummary (model.ts summarizeArchived).
type archivedItem struct {
	UID             string `json:"uid"`
	Name            string `json:"name"`
	Namespace       string `json:"namespace"`
	Phase           string `json:"phase"`
	StartedAt       string `json:"startedAt"`
	FinishedAt      string `json:"finishedAt"`
	Message         string `json:"message"`
	Template        string `json:"template"`
	ClusterTemplate string `json:"clusterTemplate"`
	Cron            string `json:"cron"`
	SubmittedBy     string `json:"submittedBy"`
	Submitter       string `json:"submitter"`
	ResubmittedFrom string `json:"resubmittedFrom"`
}

func (a archivedItem) object() *unstructured.Unstructured {
	labels := map[string]interface{}{}
	for k, v := range map[string]string{LabelWorkflowTemplate: a.Template, LabelClusterWorkflowTemplate: a.ClusterTemplate,
		LabelCronWorkflow: a.Cron, LabelSubmitter: a.Submitter, LabelResubmittedFrom: a.ResubmittedFrom, LabelPhase: a.Phase} {
		if v != "" {
			labels[k] = v
		}
	}
	md := map[string]interface{}{"name": a.Name, "namespace": a.Namespace, "uid": a.UID, "labels": labels}
	// The archive's summary has no creation time; a run is created when it starts.
	if a.StartedAt != "" {
		md["creationTimestamp"] = a.StartedAt
	}
	if a.SubmittedBy != "" {
		md["annotations"] = map[string]interface{}{AnnotationSubmittedBy: a.SubmittedBy}
	}
	status := map[string]interface{}{"phase": a.Phase}
	for k, v := range map[string]string{"startedAt": a.StartedAt, "finishedAt": a.FinishedAt, "message": a.Message} {
		if v != "" {
			status[k] = v
		}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "metadata": md, "status": status,
	}}
}

// ArchiveGet reads one archived run: GET /archive/{ns}/{uid}. It is not found
// unless it belongs to namespace — the console's rule, checked again here.
func (g *ArgoGate) ArchiveGet(ctx context.Context, namespace, uid string) (*unstructured.Unstructured, error) {
	if err := archiveRef(namespace, uid); err != nil {
		return nil, err
	}
	var obj map[string]interface{}
	if err := g.do(ctx, http.MethodGet, "/archive/"+namespace+"/"+uid, nil, nil, &obj); err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: obj}
	if u.GetNamespace() != namespace {
		return nil, &GateError{Status: http.StatusNotFound, Code: "not_found", Detail: fmt.Sprintf("no archived run %s in %s", uid, namespace)}
	}
	return u, nil
}

// ArchiveRetry retries an archived run whose live object is gone: POST
// /archive/{ns}/{uid}/retry. The console reads the archived run first and acts
// only when it belongs to namespace.
func (g *ArgoGate) ArchiveRetry(ctx context.Context, namespace, uid string, o RetryOptions) (*GateRun, error) {
	if err := archiveRef(namespace, uid); err != nil {
		return nil, err
	}
	body, err := retryBody(o)
	if err != nil {
		return nil, err
	}
	return g.runAction(ctx, "/archive/"+namespace+"/"+uid+"/retry", body)
}

// ArchiveResubmit starts a new run from an archived one: POST
// /archive/{ns}/{uid}/resubmit, namespace-pinned as ArchiveRetry is.
func (g *ArgoGate) ArchiveResubmit(ctx context.Context, namespace, uid string, memoized bool, params map[string]string) (*GateRun, error) {
	if err := archiveRef(namespace, uid); err != nil {
		return nil, err
	}
	body := map[string]interface{}{"memoized": memoized}
	if p := paramStrings(params); len(p) > 0 {
		body["parameters"] = p
	}
	return g.runAction(ctx, "/archive/"+namespace+"/"+uid+"/resubmit", body)
}

func archiveRef(namespace, uid string) error {
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return fmt.Errorf("%q is not a namespace", namespace)
	}
	if !validUID(uid) {
		return fmt.Errorf("%q is not a run UID", uid)
	}
	return nil
}

// retryBody is the console's retry body. A node is named by id only: the
// console refuses any wider selector (model.ts parseRetry).
func retryBody(o RetryOptions) (map[string]interface{}, error) {
	body := map[string]interface{}{"restartSuccessful": o.RestartSuccessful}
	if o.NodeFieldSelector != "" {
		id, ok := strings.CutPrefix(o.NodeFieldSelector, "id=")
		if !ok || id == "" || strings.ContainsAny(id, ",=!") {
			return nil, fmt.Errorf("the console retries a step named by its node id (id=<node id>), not %q", o.NodeFieldSelector)
		}
		body["nodeFieldSelector"] = o.NodeFieldSelector
	}
	if p := paramStrings(o.Parameters); len(p) > 0 {
		body["parameters"] = p
	}
	return body, nil
}

func (g *ArgoGate) runAction(ctx context.Context, path string, body interface{}) (*GateRun, error) {
	var out struct {
		Workflow *GateRun `json:"workflow"`
		Warning  string   `json:"warning"`
	}
	if err := g.do(ctx, http.MethodPost, path, nil, body, &out); err != nil {
		return nil, err
	}
	if out.Workflow == nil || out.Workflow.Name == "" {
		return nil, fmt.Errorf("the console's answer to %s names no run", path)
	}
	out.Workflow.Warning = out.Warning
	return out.Workflow, nil
}

func (g *ArgoGate) do(ctx context.Context, method, path string, q url.Values, body, out interface{}) error {
	u := g.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("reaching the console: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		e := &GateError{Status: resp.StatusCode}
		var m struct {
			Error  string `json:"error"`
			Detail string `json:"detail"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&m) == nil {
			e.Code, e.Detail = m.Error, m.Detail
		}
		return e
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return fmt.Errorf("the console's answer to %s is not JSON: %w", path, err)
	}
	return nil
}

// ResolveNodeSelector turns a retry's node selector into the one node it
// names, because the console retries a step by id only. It accepts one
// equality term on id, name, displayName or templateName; a selector that
// matches no step, or several, is refused with the ids to choose from.
func ResolveNodeSelector(nodes map[string]Node, selector string) (Node, error) {
	sel := strings.TrimSpace(selector)
	key, val, ok := strings.Cut(sel, "=")
	val = strings.TrimPrefix(val, "=") // `==`
	if !ok || val == "" || strings.ContainsAny(val, ",=!") || strings.HasSuffix(key, "!") {
		return Node{}, fmt.Errorf("--node-field-selector %q: name one step with a single key=value on id, name, displayName or templateName", selector)
	}
	field := map[string]func(Node) string{
		"id": func(n Node) string { return n.ID }, "name": func(n Node) string { return n.Name },
		"displayName": func(n Node) string { return n.DisplayName }, "templateName": func(n Node) string { return n.TemplateName },
	}[strings.TrimSpace(key)]
	if field == nil {
		return Node{}, fmt.Errorf("--node-field-selector %q: the key must be id, name, displayName or templateName", selector)
	}
	var hits []Node
	for _, n := range nodes {
		if field(n) == val {
			hits = append(hits, n)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Node{}, fmt.Errorf("--node-field-selector %q matches no step of the run", selector)
	}
	ids := make([]string, 0, len(hits))
	for _, n := range hits {
		ids = append(ids, n.Label()+" (id="+n.ID+")")
	}
	sort.Strings(ids)
	return Node{}, fmt.Errorf("--node-field-selector %q matches %d steps (%s); the console re-runs one step at a time: name it with id=<node id>",
		selector, len(hits), strings.Join(ids, ", "))
}
