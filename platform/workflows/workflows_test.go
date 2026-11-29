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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

func str(s string) *string { return &s }

// A DAG with a retried task, a fan-out and an exit handler, as v4.1.6 links it:
// task edges point at dependents, attempts and fan-out members sit in the
// DAG's boundary.
func dagRun() map[string]Node {
	return map[string]Node{
		"r":        {ID: "r", Name: "r", DisplayName: "r", Type: TypeDAG, Phase: PhaseRunning, Children: []string{"a"}, StartedAt: "2026-11-25T01:00:00Z"},
		"a":        {ID: "a", Name: "r.a", DisplayName: "a", Type: TypePod, Phase: PhaseSucceeded, BoundaryID: "r", Children: []string{"b", "fan"}, StartedAt: "2026-11-25T01:00:01Z"},
		"b":        {ID: "b", Name: "r.b", DisplayName: "b", Type: TypeRetry, Phase: PhaseRunning, BoundaryID: "r", Children: []string{"b0", "b1"}, StartedAt: "2026-11-25T01:00:02Z"},
		"b0":       {ID: "b0", Name: "r.b(0)", DisplayName: "b(0)", Type: TypePod, Phase: PhaseFailed, BoundaryID: "r", StartedAt: "2026-11-25T01:00:02Z"},
		"b1":       {ID: "b1", Name: "r.b(1)", DisplayName: "b(1)", Type: TypePod, Phase: PhaseRunning, BoundaryID: "r", Children: []string{"c"}, StartedAt: "2026-11-25T01:00:05Z"},
		"fan":      {ID: "fan", Name: "r.fan", DisplayName: "fan", Type: TypeTaskGroup, Phase: PhaseRunning, BoundaryID: "r", Children: []string{"fan0", "fan1"}, StartedAt: "2026-11-25T01:00:03Z"},
		"fan0":     {ID: "fan0", Name: "r.fan(0:x)", DisplayName: "fan(0:x)", Type: TypePod, Phase: PhaseRunning, BoundaryID: "r", StartedAt: "2026-11-25T01:00:03Z"},
		"fan1":     {ID: "fan1", Name: "r.fan(1:y)", DisplayName: "fan(1:y)", Type: TypePod, Phase: PhaseRunning, BoundaryID: "r", StartedAt: "2026-11-25T01:00:03Z"},
		"c":        {ID: "c", Name: "r.c", DisplayName: "c", Type: TypePod, Phase: PhasePending, BoundaryID: "r"},
		"r-onexit": {ID: "r-onexit", Name: "r.onExit", DisplayName: "r.onExit", Type: TypePod, Phase: PhasePending, StartedAt: "2026-11-25T01:09:00Z"},
	}
}

func treeShape(rows []Row) string {
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.Prefix + r.Node.Label() + "\n")
	}
	return b.String()
}

// A DAG's tasks are listed flat under it, attempts under their retry, fan-out
// members under their group, and the exit handler after the run — not the
// staircase that following the dependency edges draws.
func TestTreeFlattensDAGTasksAndNestsAttemptsAndFanOut(t *testing.T) {
	got := treeShape(Tree(dagRun(), "r"))
	want := "r\n" +
		"├─ a\n" +
		"├─ b\n" +
		"│  ├─ b(0)\n" +
		"│  └─ b(1)\n" +
		"├─ fan\n" +
		"│  ├─ fan(0:x)\n" +
		"│  └─ fan(1:y)\n" +
		"└─ c\n" +
		"r.onExit\n"
	if got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
}

// Steps: the [n] groups are hidden and the steps appear in group order; a
// step's link to the NEXT group does not nest it.
func TestTreeHidesStepGroups(t *testing.T) {
	nodes := map[string]Node{
		"s":  {ID: "s", Name: "s", Type: TypeSteps, Phase: PhaseRunning, Children: []string{"g0"}, StartedAt: "2026-11-25T01:00:00Z"},
		"g0": {ID: "g0", Name: "s[0]", DisplayName: "[0]", Type: TypeStepGroup, BoundaryID: "s", Children: []string{"x", "y"}, StartedAt: "2026-11-25T01:00:01Z"},
		"x":  {ID: "x", Name: "s[0].x", DisplayName: "x", Type: TypePod, BoundaryID: "s", Children: []string{"g1"}},
		"y":  {ID: "y", Name: "s[0].y", DisplayName: "y", Type: TypePod, BoundaryID: "s", Children: []string{"g1"}},
		"g1": {ID: "g1", Name: "s[1]", DisplayName: "[1]", Type: TypeStepGroup, BoundaryID: "s", Children: []string{"z"}, StartedAt: "2026-11-25T01:00:05Z"},
		"z":  {ID: "z", Name: "s[1].z", DisplayName: "z", Type: TypeSuspend, BoundaryID: "s", Phase: PhaseRunning},
	}
	got := treeShape(Tree(nodes, "s"))
	if want := "s\n├─ x\n├─ y\n└─ z\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
}

// status.compressedNodes is read exactly like status.nodes, and offloaded
// status is reported, never shown as an empty run.
func TestNodesReadsCompressedAndRefusesOffloadedStatus(t *testing.T) {
	enc, err := CompressNodes(dagRun())
	if err != nil {
		t.Fatal(err)
	}
	wf := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "r", "namespace": "ns"},
		"status":   map[string]interface{}{"phase": "Running", "compressedNodes": enc},
	}}
	nodes, err := Nodes(wf)
	if err != nil || len(nodes) != len(dagRun()) || nodes["b1"].Children[0] != "c" {
		t.Fatalf("inflated %d nodes, err %v", len(nodes), err)
	}
	if _, err := InflateNodes("not base64!"); err == nil {
		t.Error("garbage compressedNodes must fail")
	}
	wf.Object["status"] = map[string]interface{}{"offloadNodeStatusVersion": "fnv:123"}
	if _, err := Nodes(wf); err == nil || !strings.Contains(err.Error(), "offloaded") {
		t.Errorf("offloaded status: %v", err)
	}
}

func TestFindNodeRefusesAmbiguousDisplayNames(t *testing.T) {
	nodes := dagRun()
	for _, ref := range []string{"b1", "r.b(1)", "b(1)"} {
		if n, err := FindNode(nodes, ref); err != nil || n.ID != "b1" {
			t.Errorf("FindNode(%q) = %v %v", ref, n.ID, err)
		}
	}
	nodes["dup"] = Node{ID: "dup", Name: "r.other", DisplayName: "b(0)"}
	if _, err := FindNode(nodes, "b(0)"); err == nil || !strings.Contains(err.Error(), "2 nodes") {
		t.Errorf("an ambiguous display name must be refused: %v", err)
	}
}

func template(name string, annotations map[string]interface{}, params ...map[string]interface{}) *unstructured.Unstructured {
	ps := make([]interface{}, 0, len(params))
	for _, p := range params {
		ps = append(ps, p)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "WorkflowTemplate",
		"metadata": map[string]interface{}{"name": name, "namespace": "team-dev", "annotations": annotations},
		"spec": map[string]interface{}{
			"entrypoint":         "main",
			"serviceAccountName": "adhar-workflow",
			"arguments":          map[string]interface{}{"parameters": ps},
		},
	}}
}

// A submission references the template — never inlines it, never names a
// service account, never claims a submitter — and refuses parameters the
// template does not declare before anything reaches the cluster.
func TestSubmissionReferencesTheTemplateAndNeverChoosesAnIdentity(t *testing.T) {
	tpl := template("nightly", map[string]interface{}{AnnotationSpecHash: "abc123"},
		map[string]interface{}{"name": "env", "value": "dev", "enum": []interface{}{"dev", "test"}},
		map[string]interface{}{"name": "count", "value": "1"})
	src, _ := ParseSource("template/nightly")
	wf, err := BuildSubmission(src, "team-dev", tpl, map[string]string{"count": "3", "env": "test"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(wf.Object)
	js := string(b)
	for _, banned := range []string{"serviceAccountName", "\"templates\"", "entrypoint", AnnotationSubmittedBy, "executor"} {
		if strings.Contains(js, banned) {
			t.Errorf("the submission carries %q: %s", banned, js)
		}
	}
	ref, _, _ := unstructured.NestedString(wf.Object, "spec", "workflowTemplateRef", "name")
	params, _, _ := unstructured.NestedSlice(wf.Object, "spec", "arguments", "parameters")
	if ref != "nightly" || wf.GetGenerateName() != "nightly-" || wf.GetNamespace() != "team-dev" {
		t.Errorf("ref %q generateName %q ns %q", ref, wf.GetGenerateName(), wf.GetNamespace())
	}
	if len(params) != 2 || params[0].(map[string]interface{})["name"] != "env" {
		t.Errorf("parameters keep the declared order: %v", params)
	}
	if l := wf.GetLabels(); l[LabelWorkflowTemplate] != "nightly" || l[LabelTemplateSpecHash] != "abc123" {
		t.Errorf("labels %v", l)
	}
	if _, err := BuildSubmission(src, "team-dev", tpl, map[string]string{"nope": "1"}); err == nil || !strings.Contains(err.Error(), "env, count") {
		t.Errorf("an undeclared parameter must be refused naming the declared ones: %v", err)
	}
	if _, err := BuildSubmission(src, "team-dev", tpl, map[string]string{"env": "prod"}); err == nil || !strings.Contains(err.Error(), "one of dev, test") {
		t.Errorf("a value outside the enum must be refused: %v", err)
	}
	csrc, _ := ParseSource("cluster-template/adhar-steps")
	cwf, err := BuildSubmission(csrc, "team-dev", template("adhar-steps", nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cs, _, _ := unstructured.NestedBool(cwf.Object, "spec", "workflowTemplateRef", "clusterScope"); !cs || cwf.GetLabels()[LabelClusterWorkflowTemplate] != "adhar-steps" {
		t.Errorf("cluster template ref: %v", cwf.Object)
	}
	if _, err := ParseSource("pod/x"); err == nil {
		t.Error("an unknown source kind must be refused")
	}
	if _, err := ParseParams([]string{"a=1", "a=2"}); err == nil {
		t.Error("a parameter given twice must be refused")
	}
}

// A cron's run is its workflowSpec with the parameters overridden, labelled
// with the cron and the template the spec references.
func TestSubmissionFromACronCopiesItsWorkflowSpec(t *testing.T) {
	cron := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "hourly", "namespace": "team"},
		"spec": map[string]interface{}{
			"schedules":        []interface{}{"0 * * * *"},
			"workflowMetadata": map[string]interface{}{"labels": map[string]interface{}{"team": "a"}},
			"workflowSpec": map[string]interface{}{
				"workflowTemplateRef": map[string]interface{}{"name": "sync"},
				"arguments":           map[string]interface{}{"parameters": []interface{}{map[string]interface{}{"name": "full", "value": "false"}}},
			},
		},
	}}
	src, _ := ParseSource("cron/hourly")
	wf, err := BuildSubmission(src, "team", cron, map[string]string{"full": "true"})
	if err != nil {
		t.Fatal(err)
	}
	params, _, _ := unstructured.NestedSlice(wf.Object, "spec", "arguments", "parameters")
	l := wf.GetLabels()
	if len(params) != 1 || params[0].(map[string]interface{})["value"] != "true" || l[LabelCronWorkflow] != "hourly" || l[LabelWorkflowTemplate] != "sync" || l["team"] != "a" {
		t.Errorf("cron run: %v labels %v", params, l)
	}
	orig, _, _ := unstructured.NestedSlice(cron.Object, "spec", "workflowSpec", "arguments", "parameters")
	if orig[0].(map[string]interface{})["value"] != "false" {
		t.Error("building the run must not modify the cron it was read from")
	}
}

// A resubmission is a new run of the same source: what stopped the old one,
// Argo's record of it and its submitter are not carried over.
func TestResubmissionStartsCleanFromTheSameSource(t *testing.T) {
	prev := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "nightly-abcde", "namespace": "team-dev", "generateName": "nightly-",
			"labels": map[string]interface{}{LabelWorkflowTemplate: "nightly", LabelPhase: "Failed", LabelCompleted: "true", LabelSubmitter: "alice", "app": "x"},
		},
		"spec": map[string]interface{}{
			"workflowTemplateRef": map[string]interface{}{"name": "nightly"},
			"shutdown":            "Stop",
			"suspend":             true,
			"arguments":           map[string]interface{}{"parameters": []interface{}{map[string]interface{}{"name": "env", "value": "dev"}}},
		},
	}}
	wf, err := BuildResubmission(prev, map[string]string{"env": "test"})
	if err != nil {
		t.Fatal(err)
	}
	l := wf.GetLabels()
	if l[LabelResubmittedFrom] != "nightly-abcde" || l[LabelWorkflowTemplate] != "nightly" || l["app"] != "x" {
		t.Errorf("labels %v", l)
	}
	for _, k := range []string{LabelPhase, LabelCompleted, LabelSubmitter} {
		if _, ok := l[k]; ok {
			t.Errorf("label %s must not be carried over", k)
		}
	}
	if _, ok, _ := unstructured.NestedString(wf.Object, "spec", "shutdown"); ok {
		t.Error("spec.shutdown carried over: the new run would stop at once")
	}
	if _, ok, _ := unstructured.NestedBool(wf.Object, "spec", "suspend"); ok {
		t.Error("spec.suspend carried over")
	}
	params, _, _ := unstructured.NestedSlice(wf.Object, "spec", "arguments", "parameters")
	if params[0].(map[string]interface{})["value"] != "test" || wf.GetGenerateName() != "nightly-" {
		t.Errorf("params %v generateName %q", params, wf.GetGenerateName())
	}
}

func approvalNode(outputs ...string) Node {
	n := Node{ID: "r-123", Name: "r.approve", DisplayName: "approve", Type: TypeSuspend, Phase: PhaseRunning,
		Inputs: &IO{Parameters: []Parameter{{Name: InputApprovers, Value: str("oncall, bob")}, {Name: InputForbidSelfApproval, Value: str("true")}}}}
	if len(outputs) > 0 {
		n.Outputs = &IO{}
		for _, o := range outputs {
			n.Outputs.Parameters = append(n.Outputs.Parameters, Parameter{Name: o, ValueFrom: &ValueFrom{Supplied: &struct{}{}}})
		}
	}
	return n
}

// The approver policy the console's BFF enforces: a declared approver (by
// name or group, with or without the oidc: prefix) who is not the submitter.
func TestApproverPolicyMatchesTheConsole(t *testing.T) {
	n := approvalNode(OutputDecision)
	if err := CheckEligible(n, "alice", Identity{Username: "carol", Groups: []string{"oidc:oncall"}}); err != nil {
		t.Errorf("a member of a declared group may decide: %v", err)
	}
	if err := CheckEligible(n, "alice", Identity{Username: "bob"}); err != nil {
		t.Errorf("a declared user may decide: %v", err)
	}
	if err := CheckEligible(n, "alice", Identity{Username: "dave", Groups: []string{"devs"}}); err == nil {
		t.Error("someone who is not an approver must be refused")
	}
	if err := CheckEligible(n, "bob", Identity{Username: "bob"}); err == nil || !strings.Contains(err.Error(), "self-approval") {
		t.Errorf("self-approval must be refused when forbidden: %v", err)
	}
	if err := CheckEligible(n, "", Identity{Username: "bob"}); err == nil {
		t.Error("forbidSelfApproval with no recorded submitter must fail closed")
	}
	done := n
	done.Phase = PhaseSucceeded
	if err := CheckEligible(done, "alice", Identity{Username: "bob"}); err == nil {
		t.Error("a node no longer waiting cannot be decided")
	}
	open := Node{ID: "x", Type: TypeSuspend, Phase: PhaseRunning}
	if err := CheckEligible(open, "", Identity{Username: "anyone"}); err != nil {
		t.Errorf("a plain suspend with no approvers is open to anyone with update: %v", err)
	}
	pending := open
	pending.Phase = PhasePending
	if err := CheckEligible(pending, "", Identity{Username: "anyone"}); err == nil {
		t.Error("a suspend node that is not Running is not waiting (Argo's IsActiveSuspendNode): set would not reach it")
	}
}

// The same person gets the same answer from the CLI as from the console
// (model.ts isEligibleApprover / decideApproval): names compare without the
// API server's oidc: prefix and case-insensitively, `group:` and `user:`
// narrow an approver, and approvers are split on commas only. Self-approval
// is caught however the submitter is spelled.
func TestApproverSpellingsMatchTheConsole(t *testing.T) {
	with := func(approvers string) Node {
		n := approvalNode(OutputDecision)
		n.Inputs.Parameters[0].Value = str(approvers)
		return n
	}
	ok := []struct {
		approvers string
		who       Identity
	}{
		{"alice", Identity{Username: "oidc:alice"}},
		{"oidc:Alice", Identity{Username: "alice"}},
		{"Release-Managers", Identity{Username: "x", Groups: []string{"oidc:release-managers"}}},
		{"group:oncall", Identity{Username: "x", Groups: []string{"oncall"}}},
		{"user:carol", Identity{Username: "oidc:carol"}},
		{"Platform Team, bob", Identity{Username: "x", Groups: []string{"platform team"}}},
		// A Keycloak full-path group is the same group (the UI's isApprover).
		{"group:/oncall", Identity{Username: "x", Groups: []string{"/oncall"}}},
		{"oncall", Identity{Username: "x", Groups: []string{"/oncall"}}},
	}
	for _, c := range ok {
		if err := CheckEligible(with(c.approvers), "someone-else", c.who); err != nil {
			t.Errorf("approvers %q, %+v: %v", c.approvers, c.who, err)
		}
	}
	refused := []struct {
		approvers string
		who       Identity
	}{
		{"group:carol", Identity{Username: "carol"}},                             // a user is not a group
		{"user:oncall", Identity{Username: "x", Groups: []string{"oncall"}}},     // nor a group a user
		{"Platform Team", Identity{Username: "x", Groups: []string{"platform"}}}, // commas, not spaces
	}
	for _, c := range refused {
		if err := CheckEligible(with(c.approvers), "someone-else", c.who); err == nil {
			t.Errorf("approvers %q must refuse %+v", c.approvers, c.who)
		}
	}
	for _, submitter := range []string{"oidc:bob", "BOB", "oidc:Bob"} {
		if err := CheckEligible(with("bob"), submitter, Identity{Username: "bob"}); err == nil || !strings.Contains(err.Error(), "self-approval") {
			t.Errorf("submitted by %q, decided by bob: self-approval must be refused: %v", submitter, err)
		}
	}
}

// Only the outputs a node declares are supplied (argo-server refuses the
// whole request otherwise); the approver is the authenticated identity; and a
// node with nowhere to record "reject" cannot be rejected by resuming it.
func TestDecisionSuppliesOnlyDeclaredOutputs(t *testing.T) {
	who := Identity{Username: "bob"}
	d, err := BuildDecision(approvalNode(OutputDecision, OutputComment, OutputApprover), DecisionReject, "not today", who, "adhar CLI")
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	_ = json.Unmarshal([]byte(d.OutputParameters), &out)
	if out[OutputDecision] != "reject" || out[OutputComment] != "not today" || out[OutputApprover] != "bob" || d.NodeFieldSelector != "id=r-123" || d.Message != "Rejected by bob via adhar CLI: not today" {
		t.Errorf("decision %+v outputs %v", d, out)
	}
	d, err = BuildDecision(approvalNode(OutputDecision), DecisionApprove, "ok", who, "adhar CLI")
	if err != nil {
		t.Fatal(err)
	}
	if d.OutputParameters != `{"decision":"approve"}` || !strings.HasSuffix(d.Message, ": ok") {
		t.Errorf("undeclared outputs must not be sent, and the comment lands in the message: %+v", d)
	}
	plain := Node{ID: "p", DisplayName: "wait", Type: TypeSuspend, Phase: PhaseRunning}
	if d, err := BuildDecision(plain, DecisionApprove, "", who, "adhar CLI"); err != nil || d.OutputParameters != "" || !d.Resumes() {
		t.Errorf("a plain suspend is approved by resuming it: %+v %v", d, err)
	}
	// Resuming a node with no decision output can only mean approve, so a
	// reject marks it Failed and does not resume it — as the console does
	// (model.ts setBody), so the CLI offers the same action.
	d, err = BuildDecision(plain, DecisionReject, "no", who, "adhar CLI")
	if err != nil || d.Phase != PhaseFailed || d.Resumes() || d.OutputParameters != "" || d.Message != "Rejected by bob via adhar CLI: no" {
		t.Errorf("reject on a plain suspend: %+v %v", d, err)
	}
	if d, _ := BuildDecision(approvalNode(OutputDecision), DecisionReject, "", who, "adhar CLI"); !d.Resumes() || d.Phase != "" {
		t.Errorf("a node that declares decision is rejected by value, and resumed: %+v", d)
	}
}

// fakeProxy stands in for the API server's service proxy in front of
// argo-server and records what reached it.
type fakeProxy struct {
	t        *testing.T
	requests []*http.Request
	bodies   []string
	respond  func(w http.ResponseWriter, r *http.Request)
}

const proxyPrefix = "/api/v1/namespaces/adhar-system/services/argo-server:web/proxy"

func (f *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, string(b))
	if !strings.HasPrefix(r.URL.Path, proxyPrefix+"/api/v1/") {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","message":"not proxied"}`))
		return
	}
	f.respond(w, r)
}

func okWorkflow(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"metadata":{"name":"r","namespace":"team-dev"}}`))
}

// argo-server is reached through the API server's service proxy, carrying the
// caller's OWN bearer in the cookie argo-server reads (the API server strips
// the Authorization header before proxying); a kubeconfig with no bearer is
// refused before anything is sent, unless a token is given.
func TestArgoServerGoesThroughTheServiceProxyAsTheCaller(t *testing.T) {
	fp := &fakeProxy{t: t, respond: okWorkflow}
	srv := httptest.NewServer(fp)
	defer srv.Close()

	a, err := NewArgoServer(&rest.Config{Host: srv.URL, BearerToken: "caller-token"}, "adhar-system", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Retry(context.Background(), "team-dev", "r", RetryOptions{RestartSuccessful: true, NodeFieldSelector: "id=r-1", Parameters: map[string]string{"b": "2", "a": "1"}}); err != nil {
		t.Fatal(err)
	}
	r := fp.requests[0]
	if r.Method != http.MethodPut || r.URL.Path != proxyPrefix+"/api/v1/workflows/team-dev/r/retry" {
		t.Errorf("request %s %s", r.Method, r.URL.Path)
	}
	if c, err := r.Cookie("authorization"); err != nil || c.Value != "Bearer caller-token" {
		t.Errorf("argo-server must receive the caller's bearer in its cookie: %v %v", c, err)
	}
	if fp.bodies[0] != `{"name":"r","namespace":"team-dev","nodeFieldSelector":"id=r-1","parameters":["a=1","b=2"],"restartSuccessful":true}` {
		t.Errorf("retry body %s", fp.bodies[0])
	}

	// A client certificate is not a bearer: refused before sending.
	certOnly, _ := NewArgoServer(&rest.Config{Host: srv.URL}, "adhar-system", "")
	before := len(fp.requests)
	if _, err := certOnly.Retry(context.Background(), "team-dev", "r", RetryOptions{}); !errors.Is(err, ErrNoBearer) {
		t.Errorf("no bearer: %v", err)
	}
	if len(fp.requests) != before {
		t.Error("a request without a bearer must not be sent")
	}
	// ... unless the caller hands one in.
	withToken, _ := NewArgoServer(&rest.Config{Host: srv.URL}, "adhar-system", "oidc-token")
	if _, err := withToken.Retry(context.Background(), "team-dev", "r", RetryOptions{}); err != nil {
		t.Fatal(err)
	}
	if c, _ := fp.requests[len(fp.requests)-1].Cookie("authorization"); c == nil || c.Value != "Bearer oidc-token" {
		t.Errorf("--token must be what argo-server receives: %v", c)
	}
}

// A decision is set + resume on exactly one node.
func TestDecideSetsThenResumesOneNode(t *testing.T) {
	fp := &fakeProxy{t: t, respond: okWorkflow}
	srv := httptest.NewServer(fp)
	defer srv.Close()
	a := NewArgoServerForTest(srv.URL+proxyPrefix, srv.Client())
	d := Decision{NodeFieldSelector: "id=r-123", Message: "approved by bob via adhar CLI", OutputParameters: `{"decision":"approve"}`}
	if _, err := a.Decide(context.Background(), "team-dev", "r", d); err != nil {
		t.Fatal(err)
	}
	if len(fp.requests) != 2 || !strings.HasSuffix(fp.requests[0].URL.Path, "/r/set") || !strings.HasSuffix(fp.requests[1].URL.Path, "/r/resume") {
		t.Fatalf("calls: %v", fp.requests)
	}
	if !strings.Contains(fp.bodies[0], `"outputParameters":"{\"decision\":\"approve\"}"`) || !strings.Contains(fp.bodies[1], `"nodeFieldSelector":"id=r-123"`) {
		t.Errorf("bodies %v", fp.bodies)
	}
	if _, err := a.Decide(context.Background(), "team-dev", "r", Decision{NodeFieldSelector: "phase=Running"}); err == nil {
		t.Error("a selector broader than one node id must be refused")
	}
	// A reject that ends the node: set with the phase, and no resume.
	before := len(fp.requests)
	if _, err := a.Decide(context.Background(), "team-dev", "r", Decision{NodeFieldSelector: "id=p", Message: "rejected by bob via adhar CLI", Phase: PhaseFailed}); err != nil {
		t.Fatal(err)
	}
	if len(fp.requests) != before+1 || !strings.HasSuffix(fp.requests[before].URL.Path, "/r/set") || !strings.Contains(fp.bodies[before], `"phase":"Failed"`) {
		t.Errorf("a phase-setting decision must be one set and no resume: %d calls, %v", len(fp.requests)-before, fp.bodies[before:])
	}
}

// The archive is read one namespace at a time with no field selector ever
// sent (GHSA-q65w-j2vp-47c4), rows from another namespace are dropped, and an
// archived run is "not found" unless it is in the namespace asked about.
func TestArchiveIsPinnedToOneNamespace(t *testing.T) {
	fp := &fakeProxy{t: t}
	fp.respond = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/archived-workflows") {
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"a","namespace":"team-dev","uid":"u1"}},{"metadata":{"name":"b","namespace":"other","uid":"u2"}}],"metadata":{"continue":"next"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"b","namespace":"other","uid":"0123456789abcdef"}}`))
	}
	srv := httptest.NewServer(fp)
	defer srv.Close()
	a := NewArgoServerForTest(srv.URL+proxyPrefix, srv.Client())
	items, cont, err := a.ArchiveList(context.Background(), ArchiveQuery{Namespace: "team-dev", Labels: map[string]string{LabelPhase: "Failed"}, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	q := fp.requests[0].URL.Query()
	if q.Get("namespace") != "team-dev" || q.Get("listOptions.labelSelector") != LabelPhase+"=Failed" || q.Get("listOptions.limit") != "20" {
		t.Errorf("query %v", q)
	}
	for k := range q {
		if strings.Contains(strings.ToLower(k), "fieldselector") {
			t.Errorf("a field selector was sent: %s", k)
		}
	}
	if len(items) != 1 || items[0].GetName() != "a" || cont != "next" {
		t.Errorf("items %v continue %q", items, cont)
	}
	if _, _, err := a.ArchiveList(context.Background(), ArchiveQuery{}); err == nil {
		t.Error("an archive read without a namespace must be refused")
	}
	_, err = a.ArchiveGet(context.Background(), "team-dev", "0123456789abcdef")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusNotFound {
		t.Errorf("an archived run of another namespace must read as not found: %v", err)
	}
	if _, err := a.ArchiveGet(context.Background(), "team-dev", "../../x"); err == nil {
		t.Error("a UID that is not a UID must be refused")
	}
}

// The API server's own refusal (a metav1.Status) is told apart from
// argo-server's, because the remedy differs.
func TestErrorsSayWhoRefused(t *testing.T) {
	proxyDenied := decodeError(403, []byte(`{"kind":"Status","message":"services \"argo-server:web\" is forbidden"}`))
	if !strings.Contains(proxyDenied.Error(), "services/proxy") {
		t.Errorf("proxy 403: %v", proxyDenied)
	}
	argoDenied := decodeError(403, []byte(`{"code":7,"message":"workflows.argoproj.io is forbidden"}`))
	if strings.Contains(argoDenied.Error(), "services/proxy") || !strings.Contains(argoDenied.Error(), "Kubernetes rights") {
		t.Errorf("argo 403: %v", argoDenied)
	}
	if e := decodeError(404, []byte(`{"kind":"Status","message":"services \"argo-server\" not found"}`)); !strings.Contains(e.Error(), "package is off") {
		t.Errorf("no argo-server: %v", e)
	}
}

func TestStateReadsStopsWaitsAndExitCodes(t *testing.T) {
	mk := func(phase, shutdown string, suspend bool, nodes map[string]interface{}) *unstructured.Unstructured {
		spec := map[string]interface{}{}
		if shutdown != "" {
			spec["shutdown"] = shutdown
		}
		if suspend {
			spec["suspend"] = true
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec, "status": map[string]interface{}{"phase": phase, "nodes": nodes}}}
	}
	waiting := map[string]interface{}{"x": map[string]interface{}{"id": "x", "type": "Suspend", "phase": "Running"}}
	cases := []struct {
		wf   *unstructured.Unstructured
		want State
		code int
	}{
		{mk("Succeeded", "", false, nil), StateSucceeded, 0},
		{mk("Failed", "", false, nil), StateFailed, 1},
		{mk("Error", "", false, nil), StateError, 2},
		{mk("Failed", "Stop", false, nil), StateStopped, 4},
		{mk("Failed", "Terminate", false, nil), StateTerminated, 4},
		{mk("Running", "", true, nil), StateSuspended, 1},
		{mk("Running", "", false, waiting), StateWaiting, 1},
		{mk("Running", "", false, nil), StateRunning, 1},
		{mk("", "", false, nil), StatePending, 1},
	}
	for _, c := range cases {
		if got := StateOf(c.wf); got != c.want || ExitCodeOf(got) != c.code {
			t.Errorf("%v: state %s code %d, want %s %d", c.wf.Object, got, ExitCodeOf(got), c.want, c.code)
		}
	}
}

// A timer — a suspend template with a duration that asks nothing — waits for
// the clock, not a person: it is not "waiting" (no approve, no "Approvals for
// me"), exactly as the console reads it (data/nodes.ts isTimerNode, mirrored
// by the BFF's model.ts). A plain `suspend: {}`, or a timed suspend that asks
// a question or waits for a supplied output, still is an approval.
func TestTimersAreNotApprovals(t *testing.T) {
	supplied := map[string]interface{}{"supplied": map[string]interface{}{}}
	wf := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow",
		"metadata": map[string]interface{}{"name": "r", "namespace": "team-dev"},
		"spec": map[string]interface{}{"templates": []interface{}{
			map[string]interface{}{"name": "sleep", "suspend": map[string]interface{}{"duration": "10m"}},
			map[string]interface{}{"name": "gate", "suspend": map[string]interface{}{}},
		}},
		"status": map[string]interface{}{
			"storedTemplates": map[string]interface{}{
				"namespaced/steps/pause": map[string]interface{}{"name": "pause", "suspend": map[string]interface{}{"duration": "30s"}},
			},
			"nodes": map[string]interface{}{
				"timer":    map[string]interface{}{"id": "timer", "name": "r.sleep", "type": "Suspend", "phase": "Running", "templateName": "sleep"},
				"gate":     map[string]interface{}{"id": "gate", "name": "r.gate", "type": "Suspend", "phase": "Running", "templateName": "gate"},
				"asks":     map[string]interface{}{"id": "asks", "name": "r.asks", "type": "Suspend", "phase": "Running", "templateName": "sleep", "inputs": map[string]interface{}{"parameters": []interface{}{map[string]interface{}{"name": "question", "value": "ship?"}}}},
				"supplies": map[string]interface{}{"id": "supplies", "name": "r.supplies", "type": "Suspend", "phase": "Running", "templateName": "sleep", "outputs": map[string]interface{}{"parameters": []interface{}{map[string]interface{}{"name": "decision", "valueFrom": supplied}}}},
				"ref":      map[string]interface{}{"id": "ref", "name": "r.ref", "type": "Suspend", "phase": "Running", "templateRef": map[string]interface{}{"name": "steps", "template": "pause"}},
			},
		},
	}}
	nodes, err := Nodes(wf)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"timer": false, "gate": true, "asks": true, "supplies": true, "ref": false}
	for id, waiting := range want {
		if got := nodes[id].Waiting(); got != waiting {
			t.Errorf("node %s: Waiting() = %v, want %v (Timer=%v)", id, got, waiting, nodes[id].Timer)
		}
	}
	if got := len(WaitingNodes(nodes)); got != 3 {
		t.Errorf("WaitingNodes = %d, want 3", got)
	}
	// A run whose only suspend is a timer is Running, not Waiting.
	onlyTimer := wf.DeepCopy()
	_ = unstructured.SetNestedMap(onlyTimer.Object, map[string]interface{}{
		"timer": map[string]interface{}{"id": "timer", "name": "r.sleep", "type": "Suspend", "phase": "Running", "templateName": "sleep"},
	}, "status", "nodes")
	_ = unstructured.SetNestedField(onlyTimer.Object, "Running", "status", "phase")
	if s := StateOf(onlyTimer); s != StateRunning {
		t.Errorf("a run sleeping on a timer reads %s, want %s", s, StateRunning)
	}
}

// argo-server `set` takes only outputs still waiting to be supplied (v4.1.6
// updateSuspendedNode: "does not use valueFrom.raw or it was already set"), so
// a declared output with a value is never sent — the console's setBody filter.
func TestDecisionSendsOnlySuppliedOutputs(t *testing.T) {
	n := approvalNode(OutputDecision)
	n.Outputs.Parameters = append(n.Outputs.Parameters, Parameter{Name: OutputApprover, Value: str("already")})
	d, err := BuildDecision(n, DecisionApprove, "", Identity{Username: "oidc:Bob"}, "adhar CLI")
	if err != nil {
		t.Fatal(err)
	}
	if d.OutputParameters != `{"decision":"approve"}` {
		t.Errorf("only the supplied output may be sent: %s", d.OutputParameters)
	}
	// Signed as the console signs (model.ts setBody/actorLabel): capitalised,
	// the person's name without the API server's prefix.
	if d.Message != "Approved by Bob via adhar CLI" {
		t.Errorf("message %q", d.Message)
	}
}

// Archive retry/resubmit read the archived run first and act only when it
// belongs to the namespace asked for — the console's archiveAction rule — and
// send argo-server the uid, the run's name and that namespace.
func TestArchiveRetryAndResubmitArePinnedToTheirNamespace(t *testing.T) {
	const uid = "0123456789abcdef"
	fp := &fakeProxy{t: t}
	owner := "team-dev"
	fp.respond = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"metadata":{"name":"nightly-x","namespace":"` + owner + `","uid":"` + uid + `"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"nightly-x","namespace":"team-dev"}}`))
	}
	srv := httptest.NewServer(fp)
	defer srv.Close()
	a := NewArgoServerForTest(srv.URL+proxyPrefix, srv.Client())
	if _, err := a.ArchiveRetry(context.Background(), "team-dev", uid, RetryOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ArchiveResubmit(context.Background(), "team-dev", uid, true, map[string]string{"env": "test"}); err != nil {
		t.Fatal(err)
	}
	var puts []string
	for i, r := range fp.requests {
		if r.Method == http.MethodPut {
			puts = append(puts, r.URL.Path+" "+fp.bodies[i])
		}
	}
	if len(puts) != 2 ||
		!strings.HasSuffix(strings.Fields(puts[0])[0], "/api/v1/archived-workflows/"+uid+"/retry") ||
		!strings.Contains(puts[0], `"namespace":"team-dev"`) || !strings.Contains(puts[0], `"name":"nightly-x"`) || !strings.Contains(puts[0], `"uid":"`+uid+`"`) ||
		!strings.HasSuffix(strings.Fields(puts[1])[0], "/resubmit") || !strings.Contains(puts[1], `"memoized":true`) || !strings.Contains(puts[1], `"env=test"`) {
		t.Errorf("PUTs %v", puts)
	}
	// The same UID asked for through another namespace: not found, nothing sent.
	owner = "other"
	fp.requests, fp.bodies = nil, nil
	for name, call := range map[string]func() error{
		"retry": func() error {
			_, err := a.ArchiveRetry(context.Background(), "team-dev", uid, RetryOptions{})
			return err
		},
		"resubmit": func() error {
			_, err := a.ArchiveResubmit(context.Background(), "team-dev", uid, false, nil)
			return err
		},
	} {
		var ae *APIError
		if err := call(); !errors.As(err, &ae) || ae.Status != http.StatusNotFound {
			t.Errorf("%s of another namespace's archived run: %v", name, err)
		}
	}
	for _, r := range fp.requests {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s reached argo-server for another namespace's run", r.Method, r.URL.Path)
		}
	}
}
