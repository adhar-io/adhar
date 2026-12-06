/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"cel.dev/cel-go/cel"
)

// TaskOutputs is what later tasks may read of a settled task.
type TaskOutputs struct {
	Phase      string            `json:"phase"`
	Result     string            `json:"result,omitempty"`
	Parameters map[string]string `json:"parameters,omitempty"`
}

// Scope is everything a {{…}} token or a `when` may read (§7.2): nothing else.
type Scope struct {
	Inputs   map[string]string
	Workflow map[string]string // workflow.parameters
	Tasks    map[string]TaskOutputs
	Item     any
	HasItem  bool
}

var tokenRE = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

// tokenRef is a parsed {{…}} reference.
type tokenRef struct {
	kind  string // inputs | workflow | task-param | task-result | item
	name  string // parameter name, or the item key
	task  string
	param string
}

func parseToken(expr string) (tokenRef, error) {
	parts := strings.Split(expr, ".")
	switch {
	case len(parts) == 3 && parts[0] == "inputs" && parts[1] == "parameters":
		return tokenRef{kind: "inputs", name: parts[2]}, nil
	case len(parts) == 3 && parts[0] == "workflow" && parts[1] == "parameters":
		return tokenRef{kind: "workflow", name: parts[2]}, nil
	case len(parts) == 5 && parts[0] == "tasks" && parts[2] == "outputs" && parts[3] == "parameters":
		return tokenRef{kind: "task-param", task: parts[1], param: parts[4]}, nil
	case len(parts) == 4 && parts[0] == "tasks" && parts[2] == "outputs" && parts[3] == "result":
		return tokenRef{kind: "task-result", task: parts[1]}, nil
	case len(parts) == 1 && parts[0] == "item":
		return tokenRef{kind: "item"}, nil
	case len(parts) == 2 && parts[0] == "item":
		return tokenRef{kind: "item", name: parts[1]}, nil
	}
	return tokenRef{}, fmt.Errorf("{{%s}} is not a token this engine knows (inputs.parameters.X, workflow.parameters.X, tasks.T.outputs.parameters.P, tasks.T.outputs.result, item, item.K)", expr)
}

// tokensIn lists the {{…}} references of s.
func tokensIn(s string) ([]tokenRef, error) {
	var out []tokenRef
	for _, m := range tokenRE.FindAllStringSubmatch(s, -1) {
		r, err := parseToken(m[1])
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Substitute replaces every {{…}} token of s from sc. An unresolvable token is
// an error: a step must never run with a literal `{{…}}` in its arguments.
func Substitute(s string, sc Scope) (string, error) {
	var firstErr error
	out := tokenRE.ReplaceAllStringFunc(s, func(m string) string {
		inner := tokenRE.FindStringSubmatch(m)[1]
		r, err := parseToken(inner)
		if err == nil {
			var v string
			v, err = sc.resolve(r)
			if err == nil {
				return v
			}
		}
		if firstErr == nil {
			firstErr = err
		}
		return m
	})
	return out, firstErr
}

// SubstituteValue substitutes {{…}} tokens in every STRING of a JSON value — a
// code workflow's input (§7.3) — and nothing else: object keys, numbers,
// booleans and null are kept as written, and a token's value is inserted as
// a string, never parsed, so a run parameter can never add structure to the
// input or change a value's JSON type. There is no expression language here
// (the same closed token set as Substitute), so nothing is executed.
func SubstituteValue(v any, sc Scope) (any, error) {
	switch t := v.(type) {
	case string:
		return Substitute(t, sc)
	case map[string]any:
		out := make(map[string]any, len(t))
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys) // the first error reported is the same on every replay
		for _, k := range keys {
			x, err := SubstituteValue(t[k], sc)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = x
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			x, err := SubstituteValue(e, sc)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = x
		}
		return out, nil
	}
	return v, nil
}

// stringsIn lists every string of a JSON value (keys excluded), in a stable
// order: what Validate checks the tokens of.
func stringsIn(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var out []string
		for _, k := range keys {
			out = append(out, stringsIn(t[k])...)
		}
		return out
	case []any:
		var out []string
		for _, e := range t {
			out = append(out, stringsIn(e)...)
		}
		return out
	}
	return nil
}

func (sc Scope) resolve(r tokenRef) (string, error) {
	switch r.kind {
	case "inputs":
		if v, ok := sc.Inputs[r.name]; ok {
			return v, nil
		}
		return "", fmt.Errorf("{{inputs.parameters.%s}}: no such input", r.name)
	case "workflow":
		if v, ok := sc.Workflow[r.name]; ok {
			return v, nil
		}
		return "", fmt.Errorf("{{workflow.parameters.%s}}: no such workflow parameter", r.name)
	case "task-param":
		t, ok := sc.Tasks[r.task]
		if !ok {
			return "", fmt.Errorf("{{tasks.%s.outputs.parameters.%s}}: task %s has not run", r.task, r.param, r.task)
		}
		if v, ok := t.Parameters[r.param]; ok {
			return v, nil
		}
		return "", fmt.Errorf("{{tasks.%s.outputs.parameters.%s}}: task %s has no such output", r.task, r.param, r.task)
	case "task-result":
		t, ok := sc.Tasks[r.task]
		if !ok {
			return "", fmt.Errorf("{{tasks.%s.outputs.result}}: task %s has not run", r.task, r.task)
		}
		return t.Result, nil
	case "item":
		if !sc.HasItem {
			return "", fmt.Errorf("{{item}} outside a withItems task")
		}
		if r.name == "" {
			return itemString(sc.Item), nil
		}
		m, ok := sc.Item.(map[string]any)
		if !ok {
			return "", fmt.Errorf("{{item.%s}}: the item is not an object", r.name)
		}
		v, ok := m[r.name]
		if !ok {
			return "", fmt.Errorf("{{item.%s}}: the item has no such key", r.name)
		}
		return itemString(v), nil
	}
	return "", fmt.Errorf("unknown token")
}

// itemString renders an item as Argo does: strings bare, everything else JSON.
func itemString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// whenEnv is the closed CEL environment of `when` (§7.2): inputs, workflow,
// tasks and item, the standard library only — no now(), no I/O, nothing that
// could differ on replay.
func whenEnv() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("inputs", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("workflow", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("tasks", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("item", cel.DynType),
	)
}

// CompileWhen compiles a `when` expression; it must yield a bool.
func CompileWhen(expr string) (cel.Program, error) {
	if strings.Contains(expr, "{{") {
		return nil, fmt.Errorf("when %q: `when` is CEL over inputs, workflow.parameters, tasks and item, not {{…}} tokens (write tasks['a'].outputs.result == 'ok')", expr)
	}
	env, err := whenEnv()
	if err != nil {
		return nil, err
	}
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("when %q: %v", expr, iss.Err())
	}
	if ast.OutputType() != cel.BoolType && ast.OutputType() != cel.DynType {
		return nil, fmt.Errorf("when %q: yields %s, not a bool", expr, ast.OutputType())
	}
	return env.Program(ast, cel.CostLimit(100000))
}

// EvalWhen evaluates a compiled `when` against sc.
func EvalWhen(p cel.Program, sc Scope) (bool, error) {
	tasks := map[string]any{}
	names := make([]string, 0, len(sc.Tasks))
	for k := range sc.Tasks {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		t := sc.Tasks[k]
		params := map[string]any{}
		for pk, pv := range t.Parameters {
			params[pk] = pv
		}
		tasks[k] = map[string]any{"phase": t.Phase, "outputs": map[string]any{"result": t.Result, "parameters": params}}
	}
	inputs := sc.Inputs
	if inputs == nil {
		inputs = map[string]string{}
	}
	wfParams := map[string]any{}
	for k, v := range sc.Workflow {
		wfParams[k] = v
	}
	item := sc.Item
	if !sc.HasItem {
		item = nil
	}
	out, _, err := p.Eval(map[string]any{
		"inputs":   inputs,
		"workflow": map[string]any{"parameters": wfParams},
		"tasks":    tasks,
		"item":     item,
	})
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("when yielded %v, not a bool", out.Value())
	}
	return b, nil
}
