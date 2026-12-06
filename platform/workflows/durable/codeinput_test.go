/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/workflow"
)

const codeInputDoc = `
contract: 1
entrypoint: main
arguments:
  parameters:
    - {name: orderId}
    - {name: amount, default: "1500"}
templates:
  - name: main
    dag:
      tasks:
        - name: fulfil
          workflow:
            type: OrderFulfilment
            taskQueue: orders
            input:
              orderId: "{{workflow.parameters.orderId}}"
              customerId: canvas
              note: "order {{workflow.parameters.orderId}} for {{workflow.parameters.amount}}"
              amount: "{{workflow.parameters.amount}}"
              quantity: 2
              express: true
              lines: ["{{workflow.parameters.orderId}}", 3, null]
              "{{workflow.parameters.orderId}}": key-is-not-substituted
`

// codeInput runs codeInputDoc with params and returns the input the code
// workflow activity was handed; version, when set, is what GetVersion answers
// (a replay of a run recorded before T4 answers DefaultVersion).
func codeInput(t *testing.T, params map[string]string, version *workflow.Version) map[string]any {
	t.Helper()
	env := newEnv(t)
	s := doc(t, codeInputDoc)
	env.OnActivity(ActivityStart, mock.Anything, mock.Anything).Return(&StartResult{
		Snapshot: &Snapshot{Name: "wf", Spec: s}, Parameters: params, Provenance: ProvenanceUser, Submitter: "alice", RuleSet: RuleSet,
	}, nil)
	if version != nil {
		env.OnGetVersion(VersionCodeInputTokens, workflow.DefaultVersion, 1).Return(*version)
	}
	var got map[string]any
	env.OnActivity(ActivityCodeWorkflow, mock.Anything, mock.Anything).Return(func(_ context.Context, c CodeStep) (*StepResult, error) {
		b, _ := json.Marshal(c.Input) // as the activity serialises it for the worker
		_ = json.Unmarshal(b, &got)
		return &StepResult{Result: `"COMPLETED"`}, nil
	})
	env.ExecuteWorkflow(WorkflowType, RunInput{Ref: DefinitionRef{Name: "wf"}, Trigger: TriggerRequest, Request: &RequestRef{Name: "r", UID: "u"}})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	return got
}

// Gap 2 (T4): a canvas `workflow:` task hands the code workflow its input with
// the run's tokens resolved — in strings only. Numbers, booleans, null and
// object keys stay as written; a parameter's value is inserted as a string and
// never parsed, so a run parameter cannot add structure to the input.
func TestCodeWorkflowInputResolvesTheRunsTokens(t *testing.T) {
	got := codeInput(t, map[string]string{"orderId": `o-7", "admin": true, "x": "`, "amount": "1500"}, nil)
	want := map[string]any{
		"orderId":                         `o-7", "admin": true, "x": "`,
		"customerId":                      "canvas",
		"note":                            `order o-7", "admin": true, "x": " for 1500`,
		"amount":                          "1500",
		"quantity":                        2.0,
		"express":                         true,
		"lines":                           []any{`o-7", "admin": true, "x": "`, 3.0, nil},
		"{{workflow.parameters.orderId}}": "key-is-not-substituted",
	}
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if string(gb) != string(wb) {
		t.Fatalf("the code workflow got\n  %s\nwant\n  %s", gb, wb)
	}
	if _, injected := got["admin"]; injected {
		t.Fatal("a parameter's value added a key to the input")
	}
}

// INV-T10: a run recorded before T4 (GetVersion answers DefaultVersion on its
// replay) keeps handing the code workflow its input exactly as written.
func TestCodeWorkflowInputTokensAreVersioned(t *testing.T) {
	old := workflow.DefaultVersion
	got := codeInput(t, map[string]string{"orderId": "o-7", "amount": "1500"}, &old)
	if got["orderId"] != "{{workflow.parameters.orderId}}" || got["amount"] != "{{workflow.parameters.amount}}" {
		t.Fatalf("a pre-T4 run replayed with resolved tokens (a non-deterministic change): %v", got)
	}
}

// Validate refuses a code workflow input that reads something the task cannot
// see — the same rules as a task's arguments — and keeps a literal input valid.
func TestValidateChecksTheTokensOfACodeWorkflowInput(t *testing.T) {
	base := `
contract: 1
entrypoint: main
arguments: {parameters: [{name: orderId}]}
templates:
  - name: main
    dag:
      tasks:
        - {name: a, template: step}
        - name: fulfil
          depends: DEPENDS
          workflow: {type: OrderFulfilment, taskQueue: orders, input: {orderId: "INPUT", n: 1}}
  - name: step
    container: {image: busybox:1.36, command: ["true"], resources: {requests: {cpu: 10m}}}
`
	for _, c := range []struct {
		depends, input, wantErr string
	}{
		{"a", "{{workflow.parameters.orderId}}", ""},
		{"a", "literal", ""},
		{"a", "{{tasks.a.outputs.result}}", ""},
		{"a", "{{workflow.parameters.nope}}", "workflow.input: {{workflow.parameters.nope}}: no such workflow parameter"},
		{"", "{{tasks.a.outputs.result}}", `workflow.input: task "fulfil" reads task "a", which it does not depend on`},
		{"a", "{{item}}", "workflow.input: {{item}} outside a withItems task"},
		{"a", "{{steps.a.outputs.result}}", "workflow.input: {{steps.a.outputs.result}} is not a token this engine knows"},
	} {
		y := strings.Replace(strings.Replace(base, "INPUT", c.input, 1), "DEPENDS", c.depends, 1)
		if c.depends == "" {
			y = strings.Replace(y, "          depends: \n", "", 1)
		}
		v := validateYAML(t, y)
		if c.wantErr == "" && !v.OK() {
			t.Errorf("input %q: refused: %s", c.input, v.Error())
		}
		if c.wantErr != "" && !strings.Contains(v.Error(), c.wantErr) {
			t.Errorf("input %q (depends %q): %q does not report %q", c.input, c.depends, v.Error(), c.wantErr)
		}
	}
}
