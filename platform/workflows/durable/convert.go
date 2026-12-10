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
)

// Convert between an Argo WorkflowTemplate and a DurableWorkflow (§7.2).
//
// The two documents share their vocabulary on purpose, so the common subset
// converts WITHOUT CHANGE: a DurableWorkflow's spec is an Argo spec plus
// `contract`. What a conversion must get right is everything outside that
// subset, and the rule is the one §7.2 states — nothing is dropped silently:
//
//   - a field the target engine cannot honour is REFUSED, by path, with the
//     reason, and no document is produced ("Argo only" one way, "Temporal
//     only" the other);
//   - a field borrowed with a stated difference (outputs.result, outputs
//     from valueFrom.path, retryStrategy.limit as an expression) converts and
//     is listed as a NOTE, so the person sees what changes in meaning;
//   - `when` is different on purpose (CEL here, govaluate/expr in Argo) and is
//     not translated: an Argo `when` with {{…}} tokens is refused with the
//     reason, and a CEL `when` cannot go back to Argo.
//
// The console's Convert dialog (T3-C3) shows the same three lists in its diff
// preview; these functions are what the CLI's `durable convert` runs.

// ConvertReport is what a conversion found.
type ConvertReport struct {
	// Refused fields block the conversion: Path → why.
	Refused []Diagnostic `json:"refused,omitempty"`
	// Notes are the stated differences the converted document carries.
	Notes []Diagnostic `json:"notes,omitempty"`
	// Invalid are the target's own validation errors (DurableWorkflow only):
	// the document converted, but the interpreter would refuse it as it is —
	// typically resources.requests, which Argo does not require.
	Invalid []Diagnostic `json:"invalid,omitempty"`
}

// OK is true when the converted document can be used as it is.
func (r ConvertReport) OK() bool { return len(r.Refused) == 0 && len(r.Invalid) == 0 }

// ConvertContract is the contract a converted DurableWorkflow declares.
const ConvertContract = 1

// ArgoToDurable converts an Argo WorkflowTemplate spec into a DurableWorkflow
// spec. The spec is returned even when fields are refused or the result does
// not validate, so a caller can show it; Refused is what blocks it.
func ArgoToDurable(argo map[string]any) (map[string]any, ConvertReport, error) {
	var rep ConvertReport
	spec, err := deepCopy(argo)
	if err != nil {
		return nil, rep, err
	}
	if _, ok := spec["contract"]; !ok {
		spec["contract"] = ConvertContract
	}
	raw, _ := json.Marshal(spec)
	s, m, err := ParseSpec(raw)
	if err != nil {
		// A shape the durable structs cannot hold (a string where a list
		// goes): no field-level verdict is possible.
		rep.Refused = append(rep.Refused, Diagnostic{Path: "spec", Message: err.Error()})
		return spec, rep, nil
	}
	for _, d := range Validate(s, m).Errors {
		switch {
		case strings.HasPrefix(d.Message, "Argo only:"):
			rep.Refused = append(rep.Refused, d)
		case strings.HasPrefix(d.Message, "unknown field"):
			rep.Refused = append(rep.Refused, Diagnostic{Path: d.Path, Message: "Argo only: " + strings.TrimPrefix(d.Message, "unknown ") + " has no meaning on the durable engine; remove it"})
		case strings.HasSuffix(d.Path, ".when"):
			rep.Refused = append(rep.Refused, Diagnostic{Path: d.Path, Message: "when is CEL on the durable engine (§7.2, different on purpose) and Argo expressions are not translated: rewrite it, e.g. tasks.a.outputs.result == 'ok' — " + d.Message})
		default:
			rep.Invalid = append(rep.Invalid, d)
		}
	}
	rep.Notes = statedDifferences(spec)
	return spec, rep, nil
}

// DurableToArgo converts a DurableWorkflow spec into an Argo WorkflowTemplate
// spec: `contract` goes, and every interpreter-only field is refused.
func DurableToArgo(dw map[string]any) (map[string]any, ConvertReport, error) {
	var rep ConvertReport
	spec, err := deepCopy(dw)
	if err != nil {
		return nil, rep, err
	}
	delete(spec, "contract")
	only := func(path, what string) {
		rep.Refused = append(rep.Refused, Diagnostic{Path: path, Message: "Temporal only: " + what + " has no Argo equivalent; remove it or keep the durable engine"})
	}
	for _, k := range []string{"defaults", "signals", "schedules"} {
		if _, ok := spec[k]; ok {
			only("spec."+k, k)
		}
	}
	tmpls, _ := spec["templates"].([]any)
	for i, ti := range tmpls {
		t, _ := ti.(map[string]any)
		p := fmt.Sprintf("spec.templates[%d]", i)
		if _, ok := t["signal"]; ok {
			only(p+".signal", "a signal wait")
		}
		if _, ok := t["subflow"]; ok {
			only(p+".subflow", "subflow isolation")
		}
		if h, ok := t["http"].(map[string]any); ok {
			if _, ok := h["outputs"]; ok {
				only(p+".http.outputs", "http outputs")
			}
		}
		d, ok := t["dag"].(map[string]any)
		if !ok {
			continue
		}
		if _, ok := d["maxParallel"]; ok {
			only(p+".dag.maxParallel", "dag.maxParallel (Argo's is template.parallelism)")
		}
		tasks, _ := d["tasks"].([]any)
		for j, tk := range tasks {
			tm, _ := tk.(map[string]any)
			tp := fmt.Sprintf("%s.dag.tasks[%d]", p, j)
			for _, k := range []string{"compensate", "workflow", "workflowRef"} {
				if _, ok := tm[k]; ok {
					only(tp+"."+k, k)
				}
			}
			if w, ok := tm["when"].(string); ok && strings.TrimSpace(w) != "" {
				only(tp+".when", "a CEL when (Argo's when is a govaluate expression over {{…}} tokens; §7.2, different on purpose)")
			}
		}
	}
	rep.Notes = statedDifferences(spec)
	return spec, rep, nil
}

var resultRef = regexp.MustCompile(`\{\{\s*(tasks\.[^}]*\.outputs\.result|steps\.[^}]*\.outputs\.result)\s*\}\}|\btasks\.[A-Za-z0-9_-]+\.outputs\.result\b`)

// statedDifferences lists §7.2's "borrowed, with a stated difference" fields
// the document uses.
func statedDifferences(spec map[string]any) []Diagnostic {
	var out []Diagnostic
	seen := map[string]bool{}
	note := func(path, msg string) {
		if !seen[path+msg] {
			seen[path+msg] = true
			out = append(out, Diagnostic{Path: path, Message: msg})
		}
	}
	tmpls, _ := spec["templates"].([]any)
	for i, ti := range tmpls {
		t, _ := ti.(map[string]any)
		p := fmt.Sprintf("spec.templates[%d]", i)
		if rs, ok := t["retryStrategy"].(map[string]any); ok {
			if _, isStr := rs["limit"].(string); isStr {
				note(p+".retryStrategy.limit", "an expression limit is resolved ONCE, at start, against the run's parameters (Argo: per retry)")
			}
		}
		if o, ok := t["outputs"].(map[string]any); ok {
			if ps, _ := o["parameters"].([]any); len(ps) > 0 {
				note(p+".outputs.parameters", "output parameters are read by the platform wrapper from valueFrom.path, within the 4096-byte termination message (Argo: by the executor, larger)")
			}
		}
		if dag, ok := t["dag"].(map[string]any); ok {
			tasks, _ := dag["tasks"].([]any)
			for j, ki := range tasks {
				k, _ := ki.(map[string]any)
				ref, _ := k["templateRef"].(map[string]any)
				if ref == nil || (ref["name"] == CatalogueTemplate && ref["template"] == "approval") {
					continue
				}
				note(fmt.Sprintf("%s.dag.tasks[%d].templateRef", p, j), "a templateRef runs as its own Argo Workflow in the run's namespace (workflowTemplateRef + entrypoint), with the WorkflowTemplate's workflow-level settings and retries, once; its outputs are the Workflow's (Argo: the template is inlined into the calling workflow)")
			}
		}
		walkStrings(t, p, func(path, s string) {
			if resultRef.MatchString(s) {
				note(path, "outputs.result is the LAST 3 KiB of the step's stdout (Argo: all of a script's stdout)")
			}
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func walkStrings(v any, path string, fn func(path, s string)) {
	switch x := v.(type) {
	case string:
		fn(path, x)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walkStrings(x[k], path+"."+k, fn)
		}
	case []any:
		for i, e := range x {
			walkStrings(e, fmt.Sprintf("%s[%d]", path, i), fn)
		}
	}
}

func deepCopy(m map[string]any) (map[string]any, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(b, &out)
}
