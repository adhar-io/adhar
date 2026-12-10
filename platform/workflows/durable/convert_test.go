/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func jsonEqual(t *testing.T, a, b map[string]any) bool {
	t.Helper()
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	var x, y any
	_ = json.Unmarshal(ja, &x)
	_ = json.Unmarshal(jb, &y)
	return reflect.DeepEqual(x, y)
}

func paths(ds []Diagnostic) string {
	var p []string
	for _, d := range ds {
		p = append(p, d.Path+": "+d.Message)
	}
	return strings.Join(p, "\n")
}

// §T3 acceptance: Convert Temporal → Argo → Temporal of the common subset is
// JSON-equal. Every valid shared vector that uses no interpreter-only field
// is a case.
func TestTheCommonSubsetRoundTripsUnchanged(t *testing.T) {
	cases := 0
	for _, v := range sharedVectors(t) {
		if !v.OK {
			continue
		}
		argo, rep, err := DurableToArgo(v.Spec)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Refused) > 0 {
			continue // uses an interpreter-only field; TestTemporalOnlyFieldsAreRefused covers those
		}
		if _, ok := argo["contract"]; ok {
			t.Errorf("%s: the Argo document kept contract", v.Name)
		}
		back, rep2, err := ArgoToDurable(argo)
		if err != nil {
			t.Fatal(err)
		}
		if !rep2.OK() {
			t.Errorf("%s: the converted Argo document does not convert back cleanly:\n%s\n%s", v.Name, paths(rep2.Refused), paths(rep2.Invalid))
		}
		if !jsonEqual(t, back, v.Spec) {
			t.Errorf("%s: round trip changed the document", v.Name)
		}
		cases++
	}
	if cases < 8 {
		t.Fatalf("only %d round-trip cases; the shared vectors lost their valid documents", cases)
	}
}

// Argo features the durable engine cannot honour are refused by path, never
// dropped (§7.2).
func TestArgoOnlyFieldsAreRefusedNotDropped(t *testing.T) {
	n := 0
	for _, v := range sharedVectors(t) {
		if !strings.HasPrefix(v.Name, "argo only:") {
			continue
		}
		argo, _ := deepCopy(v.Spec)
		delete(argo, "contract")
		out, rep, err := ArgoToDurable(argo)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Refused) == 0 || !strings.Contains(paths(rep.Refused), "Argo only") {
			t.Errorf("%s: not refused (%s)", v.Name, paths(rep.Invalid))
		}
		if !jsonEqual(t, out, v.Spec) {
			t.Errorf("%s: the refused field was removed from the document shown", v.Name)
		}
		n++
	}
	if n < 15 {
		t.Fatalf("only %d Argo-only vectors", n)
	}

	// Run-level Argo settings are refused too, not carried as unknown fields.
	spec := map[string]any{
		"entrypoint": "main", "ttlStrategy": map[string]any{"secondsAfterCompletion": 60},
		"templates": []any{map[string]any{"name": "main", "suspend": map[string]any{"duration": "1m"}}},
	}
	_, rep, _ := ArgoToDurable(spec)
	if !strings.Contains(paths(rep.Refused), "spec.ttlStrategy: Argo only") {
		t.Errorf("ttlStrategy: %s", paths(rep.Refused))
	}
}

func TestAnArgoWhenIsNotTranslated(t *testing.T) {
	spec := map[string]any{
		"entrypoint": "main",
		"templates": []any{
			map[string]any{"name": "main", "dag": map[string]any{"tasks": []any{
				map[string]any{"name": "a", "template": "s"},
				map[string]any{"name": "b", "template": "s", "depends": "a", "when": "{{tasks.a.outputs.result}} == ok"},
			}}},
			map[string]any{"name": "s", "suspend": map[string]any{"duration": "1m"}},
		},
	}
	_, rep, _ := ArgoToDurable(spec)
	if got := paths(rep.Refused); !strings.Contains(got, "tasks[1].when") || !strings.Contains(got, "rewrite it") {
		t.Errorf("an Argo when converted: %q", got)
	}
}

// Interpreter-only fields have no Argo meaning: refused, by path.
func TestTemporalOnlyFieldsAreRefused(t *testing.T) {
	dw := map[string]any{
		"contract": 1, "entrypoint": "main",
		"defaults":  map[string]any{"timeout": "1h"},
		"signals":   []any{map[string]any{"name": "go"}},
		"schedules": []any{map[string]any{"name": "nightly", "cron": "0 2 * * *"}},
		"templates": []any{
			map[string]any{"name": "main", "dag": map[string]any{"maxParallel": 2, "tasks": []any{
				map[string]any{"name": "a", "template": "s", "compensate": map[string]any{"template": "s"}},
				map[string]any{"name": "b", "workflowRef": map[string]any{"name": "other"}},
				map[string]any{"name": "c", "workflow": map[string]any{"type": "T", "taskQueue": "q"}},
				map[string]any{"name": "d", "template": "s", "depends": "a", "when": "tasks.a.phase == 'Succeeded'"},
			}}},
			map[string]any{"name": "s", "http": map[string]any{"url": "https://example.com", "outputs": map[string]any{"body": true}}},
			map[string]any{"name": "w", "signal": map[string]any{"name": "go"}},
		},
	}
	_, rep, err := DurableToArgo(dw)
	if err != nil {
		t.Fatal(err)
	}
	got := paths(rep.Refused)
	for _, want := range []string{
		"spec.defaults:", "spec.signals:", "spec.schedules:", "dag.maxParallel:", "tasks[0].compensate:",
		"tasks[1].workflowRef:", "tasks[2].workflow:", "tasks[3].when:", "templates[1].http.outputs:", "templates[2].signal:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("not refused: %s\nrefused:\n%s", want, got)
		}
	}
}

// §7.2 "borrowed, with a stated difference": converted, and said.
func TestStatedDifferencesAreNoted(t *testing.T) {
	req := map[string]any{"requests": map[string]any{"cpu": "10m"}}
	spec := map[string]any{
		"entrypoint": "main",
		"templates": []any{
			map[string]any{"name": "main", "dag": map[string]any{"tasks": []any{
				map[string]any{"name": "a", "template": "build"},
				map[string]any{"name": "b", "template": "echo", "depends": "a", "arguments": map[string]any{"parameters": []any{
					map[string]any{"name": "v", "value": "{{tasks.a.outputs.result}}"},
				}}},
			}}},
			map[string]any{"name": "build", "retryStrategy": map[string]any{"limit": "{{workflow.parameters.retries}}"},
				"container": map[string]any{"image": "busybox:1.36", "command": []any{"sh", "-c", "echo 1 > /tmp/v"}, "resources": req},
				"outputs":   map[string]any{"parameters": []any{map[string]any{"name": "v", "valueFrom": map[string]any{"path": "/tmp/v"}}}}},
			map[string]any{"name": "echo", "inputs": map[string]any{"parameters": []any{map[string]any{"name": "v"}}},
				"container": map[string]any{"image": "busybox:1.36", "command": []any{"echo", "{{inputs.parameters.v}}"}, "resources": req}},
		},
		"arguments": map[string]any{"parameters": []any{map[string]any{"name": "retries", "value": "2"}}},
	}
	_, rep, err := ArgoToDurable(spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Refused) > 0 {
		t.Fatalf("refused: %s", paths(rep.Refused))
	}
	notes := paths(rep.Notes)
	for _, want := range []string{"retryStrategy.limit: an expression limit is resolved ONCE", "outputs.parameters: output parameters are read by the platform wrapper", "LAST 3 KiB"} {
		if !strings.Contains(notes, want) {
			t.Errorf("no note %q in\n%s", want, notes)
		}
	}
}

// An Argo templateRef converts unchanged and becomes a delegation (T5-2): it
// validates, and the report says what changes in meaning — its own Workflow,
// the template's retries, once. The catalogue's approval carries no such note.
func TestAnArgoTemplateRefConvertsToADelegationWithANote(t *testing.T) {
	spec := map[string]any{
		"entrypoint": "main",
		"templates": []any{
			map[string]any{"name": "main", "dag": map[string]any{"tasks": []any{
				map[string]any{"name": "chaos", "templateRef": map[string]any{"name": "adhar-gameday-steps", "template": "pod-delete", "clusterScope": true}},
				map[string]any{"name": "gate", "templateRef": map[string]any{"name": "adhar-steps", "template": "approval", "clusterScope": true},
					"arguments": map[string]any{"parameters": []any{map[string]any{"name": "approvers", "value": "ops"}}}},
			}}},
		},
	}
	_, rep, err := ArgoToDurable(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("refused %s invalid %s", paths(rep.Refused), paths(rep.Invalid))
	}
	notes := paths(rep.Notes)
	if !strings.Contains(notes, "tasks[0].templateRef: a templateRef runs as its own Argo Workflow") {
		t.Errorf("no delegation note in\n%s", notes)
	}
	if strings.Contains(notes, "tasks[1].templateRef") {
		t.Errorf("the approval is not a delegation:\n%s", notes)
	}
}
