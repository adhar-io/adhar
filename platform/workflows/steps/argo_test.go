/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package steps

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The adhar-step binary is copied into every step pod by an init container with
// a 64 MiB limit (the T1 live run OOM-killed one that copied the platform
// binary). This package is that binary's body, so it imports no Kubernetes or
// Temporal client: the delegation's wait loop runs over an interface the
// interpreter implements.
func TestTheStepPackageImportsNoKubernetesClient(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		pf, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range pf.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if strings.HasPrefix(p, "k8s.io/") || strings.HasPrefix(p, "sigs.k8s.io/") || strings.HasPrefix(p, "go.temporal.io/") {
				t.Errorf("%s imports %s: the step binary must stay small", f, p)
			}
		}
	}
}

// A Workflow in a team namespace may set only the run form (Kyverno
// adhar-workflows-reference-templates, Deny). A delegation that set anything
// else — a retryStrategy above all (V-16) — would be refused at admission on
// every run. RunFormFields is read back from the policy itself.
func TestADelegatedWorkflowIsARunForm(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "stack", "packages", "application", "argo-workflows", "manifests", "platform", "policies.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)- name: runForm\s+expression: >-\s+\[(.*?)\]`).FindSubmatch(b)
	if m == nil {
		t.Fatal("policies.yaml no longer declares variables.runForm")
	}
	var policy []string
	for _, f := range regexp.MustCompile(`'([A-Za-z]+)'`).FindAllSubmatch(m[1], -1) {
		policy = append(policy, string(f[1]))
	}
	got := append([]string(nil), RunFormFields...)
	sort.Strings(got)
	sort.Strings(policy)
	if !reflect.DeepEqual(got, policy) {
		t.Fatalf("RunFormFields %v differs from the policy's runForm %v", got, policy)
	}
	wf, err := BuildArgoWorkflow("shop-dev", ArgoStep{Name: "da-1", WorkflowID: "w", NodePath: "main/load",
		WorkflowTemplate: "release-checks", Entrypoint: "smoke", ClusterScope: true, Submitter: "alice",
		Parameters: map[string]string{"url": "https://x", "env": "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	spec := wf["spec"].(map[string]any)
	for k := range spec {
		if !inList(RunFormFields, k) {
			t.Errorf("the delegated Workflow sets spec.%s, which policy #5 refuses in a team namespace", k)
		}
	}
	if ref := spec["workflowTemplateRef"].(map[string]any); ref["name"] != "release-checks" || ref["clusterScope"] != true {
		t.Errorf("workflowTemplateRef %v", ref)
	}
	if spec["entrypoint"] != "smoke" {
		t.Errorf("entrypoint %v", spec["entrypoint"])
	}
	params := spec["arguments"].(map[string]any)["parameters"].([]any)
	if len(params) != 2 || params[0].(map[string]any)["name"] != "env" {
		t.Errorf("arguments must be every parameter, sorted by name: %v", params)
	}
	md := wf["metadata"].(map[string]any)
	if md["namespace"] != "shop-dev" || md["labels"].(map[string]any)[LabelLaunchedByDurable] != "true" {
		t.Errorf("metadata %v", md)
	}
	if md["annotations"].(map[string]any)[AnnDurableSubmitter] != "alice" {
		t.Errorf("the durable run's submitter is not recorded: %v", md["annotations"])
	}
}

// fakeArgo is a namespace's Workflows; its status advances one phase per Get.
type fakeArgo struct {
	mu        sync.Mutex
	objs      map[string]map[string]any
	creates   int
	stops     int
	phases    []string // the phase each successive Get after the first reports
	gets      int
	createErr error
	lostRace  bool // Create stores the object (another attempt made it) and says AlreadyExists
	getErr    error
	outputs   map[string]any
}

func (f *fakeArgo) Get(_ context.Context, name string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	o, ok := f.objs[name]
	if !ok {
		return nil, ErrArgoNotFound
	}
	if f.gets < len(f.phases) {
		st := map[string]any{"phase": f.phases[f.gets]}
		if f.phases[f.gets] == "Succeeded" && f.outputs != nil {
			st["nodes"] = map[string]any{name: map[string]any{"outputs": f.outputs}}
		}
		o["status"] = st
	}
	f.gets++
	return o, nil
}

func (f *fakeArgo) Create(_ context.Context, obj map[string]any) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.creates++
	if f.objs == nil {
		f.objs = map[string]map[string]any{}
	}
	f.objs[nameOf(obj)] = obj
	if f.lostRace {
		return nil, ErrArgoAlreadyExists
	}
	return obj, nil
}

func (f *fakeArgo) Stop(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	return nil
}

var step = ArgoStep{Name: "da-0123456789", WorkflowID: "wf-1", NodePath: "main/load", WorkflowTemplate: "release-checks", Entrypoint: "smoke"}

func noBeat(string) {}

// §7.11: create-or-get. A delegation creates its Workflow once, and a retried
// activity (the same name) waits on that Workflow instead of starting another.
func TestADelegationIsCreatedOnceAndAdopted(t *testing.T) {
	f := &fakeArgo{phases: []string{"Running", "Running", "Succeeded"},
		outputs: map[string]any{"parameters": []any{map[string]any{"name": "p95", "value": "120"}}}}
	res, err := RunArgo(context.Background(), f, "shop-dev", step, noBeat, time.Millisecond)
	if err != nil || res.Parameters["p95"] != "120" || res.Workflow != step.Name {
		t.Fatalf("res %+v err %v", res, err)
	}
	f.phases, f.gets = []string{"Succeeded"}, 0
	if _, err := RunArgo(context.Background(), f, "shop-dev", step, noBeat, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 {
		t.Fatalf("a retried delegation created %d Workflows; it must adopt the first", f.creates)
	}
	// A Workflow of that name that is not this run's node is never adopted.
	other := step
	other.WorkflowID = "wf-2"
	if _, err := RunArgo(context.Background(), f, "shop-dev", other, noBeat, time.Millisecond); !isClass(err, ClassErrored) || !strings.Contains(err.Error(), "belongs to another run") {
		t.Fatalf("adopted another run's Workflow: %v", err)
	}
	// Losing the create race is the same lookup.
	race := &fakeArgo{lostRace: true, phases: []string{"Succeeded"}}
	if _, err := RunArgo(context.Background(), race, "shop-dev", step, noBeat, time.Millisecond); err != nil {
		t.Fatalf("an AlreadyExists on create must be read back and adopted, got %v", err)
	}
}

// 0026 INV-8: cancelling a durable run asks Argo to Stop the delegated
// Workflow — its exit handlers run, which is a game day's clean-up — and never
// deletes or terminates it.
func TestCancellingADelegationStopsIt(t *testing.T) {
	f := &fakeArgo{phases: []string{"Running", "Running", "Running", "Running"}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err := RunArgo(ctx, f, "shop-dev", step, noBeat, 5*time.Millisecond)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if f.stops != 1 {
		t.Fatalf("cancelled delegation sent %d Stops, want 1", f.stops)
	}
	if _, ok := reflect.TypeOf((*ArgoWorkflows)(nil)).Elem().MethodByName("Delete"); ok {
		t.Fatal("ArgoWorkflows must not offer Delete: a cancelled delegation is Stopped")
	}
}

func TestArgoOutcomeClassifies(t *testing.T) {
	wf := func(phase, msg string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": "da-1"}, "status": map[string]any{"phase": phase, "message": msg}}
	}
	for phase, class := range map[string]string{"Failed": ClassFailed, "Error": ClassErrored} {
		_, done, err := ArgoOutcome(wf(phase, "boom"))
		if !done || !isClass(err, class) || !strings.Contains(err.Error(), "boom") {
			t.Errorf("%s: done %v err %v, want class %s", phase, done, err, class)
		}
	}
	for _, phase := range []string{"", "Pending", "Running"} {
		if _, done, _ := ArgoOutcome(wf(phase, "")); done {
			t.Errorf("phase %q is not final", phase)
		}
	}
	// The root node's outputs win over a global output of the same name, and
	// outputs are bounded before they reach history.
	big := strings.Repeat("x", MaxArgoOutputBytes+10)
	ok := wf("Succeeded", "")
	ok["status"].(map[string]any)["nodes"] = map[string]any{"da-1": map[string]any{"outputs": map[string]any{"parameters": []any{
		map[string]any{"name": "a", "value": "root"}, map[string]any{"name": "big", "value": big}}}}}
	ok["status"].(map[string]any)["outputs"] = map[string]any{"parameters": []any{
		map[string]any{"name": "a", "value": "global"}, map[string]any{"name": "g", "value": "only-global"}}}
	res, done, err := ArgoOutcome(ok)
	if !done || err != nil || res.Parameters["a"] != "root" || res.Parameters["g"] != "only-global" ||
		len(res.Parameters["big"]) != MaxArgoOutputBytes || !inList(res.Truncated, "big") {
		t.Fatalf("outputs %+v err %v", res, err)
	}
}

func TestADelegationWithoutArgoIsInvalid(t *testing.T) {
	f := &fakeArgo{getErr: ErrArgoNotInstalled}
	if _, err := RunArgo(context.Background(), f, "shop-dev", step, noBeat, time.Millisecond); !isClass(err, ClassInvalid) {
		t.Fatalf("no Argo installed must be InvalidStep (never retried), got %v", err)
	}
	f = &fakeArgo{createErr: ErrArgoInvalid}
	if _, err := RunArgo(context.Background(), f, "shop-dev", step, noBeat, time.Millisecond); !isClass(err, ClassInvalid) {
		t.Fatalf("an admission refusal must be InvalidStep, got %v", err)
	}
	f = &fakeArgo{createErr: ErrArgoForbidden}
	if _, err := RunArgo(context.Background(), f, "shop-dev", step, noBeat, time.Millisecond); !isClass(err, ClassForbidden) {
		t.Fatalf("a forbidden create must be Forbidden, got %v", err)
	}
}

func isClass(err error, class string) bool {
	var se *StepError
	return errors.As(err, &se) && se.Class == class
}

func inList(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
