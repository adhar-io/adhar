/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
)

// RuleSet is the validator's version. It is recorded in the start activity's
// result; a later, stricter rule set changes what NEW runs accept and never the
// replay of a recorded one (§7.4, INV-T10).
const RuleSet = 1

// Caps (§7.8, INV-T8).
const (
	MaxTasksPerDAG        = 200
	MaxDepth              = 5
	MaxFanOut             = 100
	MaxActivities         = 2000
	DefaultMaxParallel    = 10
	MaxMaxParallel        = 100
	MaxScriptSource       = 64 * 1024
	MaxSnapshotBytes      = 256 * 1024
	EventBudget           = 8000
	MaxParameterBytes     = 8 * 1024
	MaxInputBytes         = 64 * 1024
	MaxSignalPayloadBytes = 64 * 1024
)

// History-event costs used by the estimate (V-7, measured on the T1 live run:
// 6.7-11 events per activity including the workflow tasks that observe it).
const (
	eventsPerActivity = 9
	eventsPerTimer    = 6
	eventsPerUpdate   = 5
	eventsPerRun      = 12
)

// Diagnostic is one finding, addressed by a path into the document.
type Diagnostic struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Verdict is Validate's answer.
type Verdict struct {
	Errors   []Diagnostic `json:"errors,omitempty"`
	Warnings []Diagnostic `json:"warnings,omitempty"`
	// Activities is the total in-workflow activity count without retries;
	// Events the worst-case event estimate of one execution (every retry spent).
	Activities int `json:"activities"`
	Events     int `json:"events"`
}

// OK is true when there are no errors.
func (v Verdict) OK() bool { return len(v.Errors) == 0 }

// Error renders the errors.
func (v Verdict) Error() string {
	parts := make([]string, 0, len(v.Errors))
	for _, d := range v.Errors {
		parts = append(parts, d.Path+": "+d.Message)
	}
	return strings.Join(parts, "; ")
}

func (v *Verdict) errf(path, f string, a ...any) {
	v.Errors = append(v.Errors, Diagnostic{Path: path, Message: fmt.Sprintf(f, a...)})
}

var (
	nameRE      = regexp.MustCompile(`^[a-zA-Z0-9]([-a-zA-Z0-9_]*[a-zA-Z0-9])?$`)
	secretishRE = regexp.MustCompile(`(?i)(secret|token|passw(or)?d|api[_-]?key|credential|private[_-]?key)`)
	envNameRE   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Field allow-lists, from the raw document: a field Argo knows but this engine
// cannot honour is REFUSED with a reason ("Argo only"), never ignored (§7.2).
var (
	specFields      = set("contract", "entrypoint", "arguments", "defaults", "signals", "schedules", "onExit", "templates")
	templateFields  = set("name", "inputs", "outputs", "dag", "container", "script", "http", "suspend", "signal", "retryStrategy", "activeDeadlineSeconds")
	taskFields      = set("name", "template", "templateRef", "depends", "dependencies", "arguments", "withItems", "when", "compensate", "workflow", "workflowRef")
	containerFields = set("image", "command", "args", "env", "resources", "workingDir")
	scriptFields    = set("image", "command", "source", "env", "resources", "workingDir")
	retryFields     = set("limit", "retryPolicy", "backoff")
	argoOnly        = map[string]string{
		"steps": "steps templates", "containerSet": "containerSet", "daemon": "daemon steps", "sidecars": "sidecars",
		"volumes": "volumes", "volumeMounts": "volumes", "podSpecPatch": "podSpecPatch", "synchronization": "synchronization",
		"memoize": "memoize", "plugin": "plugins", "data": "data templates", "serviceAccountName": "choosing a service account (steps run as adhar-durable-step)",
		"hooks": "lifecycle hooks", "artifacts": "artifacts", "resource": "resource steps (T5 on this engine)", "withParam": "withParam (T5 on this engine; use withItems)",
		"continueOn": "continueOn (use depends with .Failed)", "expression": "retryStrategy.expression", "affinity": "retryStrategy.affinity",
		"initContainers": "initContainers", "securityContext": "securityContext (the platform sets it)", "metadata": "template metadata",
	}
)

func set(xs ...string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func checkFields(v *Verdict, path string, raw map[string]any, allowed map[string]bool) {
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if allowed[k] {
			continue
		}
		if why, ok := argoOnly[k]; ok {
			v.errf(path+"."+k, "Argo only: %s cannot run on the durable engine; convert to Argo or remove it", why)
			continue
		}
		v.errf(path+"."+k, "unknown field %q", k)
	}
}

// Validate is THE validator: the start activity runs it on every start (its
// verdict is recorded), `adhar workflow lint --engine temporal` and the lint
// endpoint run it for level C. Pure: no I/O, no clock.
func Validate(spec *Spec, raw map[string]any) Verdict {
	var v Verdict
	if raw != nil {
		checkFields(&v, "spec", raw, specFields)
		checkRaw(&v, raw)
	}
	supported := false
	for _, c := range SupportedContracts {
		if spec.Contract == c {
			supported = true
		}
	}
	if !supported {
		v.errf("spec.contract", "contract %d is not supported by this interpreter (supported: %v)", spec.Contract, SupportedContracts)
		return v
	}
	names := map[string]bool{}
	for i, t := range spec.Templates {
		p := fmt.Sprintf("spec.templates[%d]", i)
		if !nameRE.MatchString(t.Name) || len(t.Name) > 128 {
			v.errf(p+".name", "template name %q is not a valid name", t.Name)
		}
		if names[t.Name] {
			v.errf(p+".name", "duplicate template %q", t.Name)
		}
		names[t.Name] = true
	}
	if spec.Template(spec.Entrypoint) == nil {
		v.errf("spec.entrypoint", "entrypoint %q is not a template", spec.Entrypoint)
	}
	if spec.OnExit != "" && spec.Template(spec.OnExit) == nil {
		v.errf("spec.onExit", "onExit %q is not a template", spec.OnExit)
	}
	params := map[string]string{}
	if spec.Arguments != nil {
		seen := map[string]bool{}
		for i, a := range spec.Arguments.Parameters {
			p := fmt.Sprintf("spec.arguments.parameters[%d]", i)
			if !nameRE.MatchString(a.Name) {
				v.errf(p, "parameter name %q is not valid", a.Name)
			}
			if seen[a.Name] {
				v.errf(p, "duplicate parameter %q", a.Name)
			}
			seen[a.Name] = true
			for _, val := range []*string{a.Value, a.Default} {
				if val != nil && len(a.Enum) > 0 && !contains(a.Enum, *val) {
					v.errf(p, "value %q is not one of %v", *val, a.Enum)
				}
			}
			params[a.Name] = "0" // a placeholder for limit expressions
		}
	}
	signals := map[string]bool{}
	for i, s := range spec.Signals {
		p := fmt.Sprintf("spec.signals[%d]", i)
		if !nameRE.MatchString(s.Name) || strings.HasPrefix(s.Name, "adhar.") {
			v.errf(p, "signal name %q is not valid (adhar.* is reserved)", s.Name)
		}
		if signals[s.Name] {
			v.errf(p, "duplicate signal %q", s.Name)
		}
		signals[s.Name] = true
	}
	defaultRetry := (*RetryStrategy)(nil)
	if spec.Defaults != nil {
		defaultRetry = spec.Defaults.RetryStrategy
		if spec.Defaults.Timeout != "" {
			if _, err := argoDuration(spec.Defaults.Timeout); err != nil {
				v.errf("spec.defaults.timeout", "%v", err)
			}
		}
	}
	vc := &validation{v: &v, spec: spec, signals: signals, params: params, defaultRetry: defaultRetry, stack: map[string]bool{}}
	vc.schedules(spec)
	for i := range spec.Templates {
		vc.template(fmt.Sprintf("spec.templates[%d]", i), &spec.Templates[i])
	}
	// The event estimate walks what one execution runs: the entrypoint, the
	// exit handler and every compensation.
	if t := spec.Template(spec.Entrypoint); t != nil {
		vc.count(t, 1, 0)
	}
	if t := spec.Template(spec.OnExit); t != nil {
		vc.count(t, 1, 0)
	}
	// The run itself: started, the start activity, completion and their workflow tasks.
	vc.events += eventsPerRun
	v.Activities, v.Events = vc.activities, vc.events
	if vc.activities > MaxActivities {
		v.errf("spec", "one execution would run %d activities; the cap is %d — split it into sub-flows (workflowRef)", vc.activities, MaxActivities)
	}
	if vc.events > EventBudget {
		v.errf("spec", "one execution could write about %d history events with every retry spent; the budget is %d — split it into sub-flows (workflowRef)", vc.events, EventBudget)
	}
	if tighterRules != nil {
		tighterRules(spec, &v)
	}
	return v
}

// tighterRules is a rule set N+1 laid over this one. Always nil in the
// product: TestTighterRulesDoNotBreakRecordedRuns sets it to prove validation
// is recorded at start and never re-run when a history is replayed (§7.4).
var tighterRules func(*Spec, *Verdict)

func contains(xs []string, x string) bool {
	for _, e := range xs {
		if e == x {
			return true
		}
	}
	return false
}

// checkRaw walks the raw document for fields the structs do not carry.
func checkRaw(v *Verdict, raw map[string]any) {
	tmpls, _ := raw["templates"].([]any)
	for i, ti := range tmpls {
		t, ok := ti.(map[string]any)
		if !ok {
			continue
		}
		p := fmt.Sprintf("spec.templates[%d]", i)
		checkFields(v, p, t, templateFields)
		if c, ok := t["container"].(map[string]any); ok {
			checkFields(v, p+".container", c, containerFields)
		}
		if c, ok := t["script"].(map[string]any); ok {
			checkFields(v, p+".script", c, scriptFields)
		}
		if r, ok := t["retryStrategy"].(map[string]any); ok {
			checkFields(v, p+".retryStrategy", r, retryFields)
		}
		if o, ok := t["outputs"].(map[string]any); ok {
			checkFields(v, p+".outputs", o, set("parameters"))
			ps, _ := o["parameters"].([]any)
			for j, pi := range ps {
				pm, _ := pi.(map[string]any)
				if vf, ok := pm["valueFrom"].(map[string]any); ok {
					checkFields(v, fmt.Sprintf("%s.outputs.parameters[%d].valueFrom", p, j), vf, set("path"))
				}
			}
		}
		if d, ok := t["dag"].(map[string]any); ok {
			checkFields(v, p+".dag", d, set("tasks", "maxParallel"))
			ts, _ := d["tasks"].([]any)
			for j, tk := range ts {
				if tm, ok := tk.(map[string]any); ok {
					checkFields(v, fmt.Sprintf("%s.dag.tasks[%d]", p, j), tm, taskFields)
				}
			}
		}
	}
}

type validation struct {
	v            *Verdict
	spec         *Spec
	signals      map[string]bool
	params       map[string]string
	defaultRetry *RetryStrategy
	stack        map[string]bool
	activities   int
	events       int
}

func stepKinds(t *Template) []string {
	var k []string
	if t.DAG != nil {
		k = append(k, "dag")
	}
	if t.Container != nil {
		k = append(k, "container")
	}
	if t.Script != nil {
		k = append(k, "script")
	}
	if t.HTTP != nil {
		k = append(k, "http")
	}
	if t.Suspend != nil {
		k = append(k, "suspend")
	}
	if t.Signal != nil {
		k = append(k, "signal")
	}
	return k
}

func (vc *validation) template(p string, t *Template) {
	v := vc.v
	kinds := stepKinds(t)
	if len(kinds) != 1 {
		v.errf(p, "template %q must be exactly one of dag, container, script, http, suspend or signal (has %v)", t.Name, kinds)
		return
	}
	if t.RetryStrategy != nil {
		if _, err := ResolveRetry(t.RetryStrategy, vc.params); err != nil {
			v.errf(p+".retryStrategy", "%v", err)
		}
	}
	if t.ActiveDeadlineSeconds != nil && (*t.ActiveDeadlineSeconds <= 0 || *t.ActiveDeadlineSeconds > 7*24*3600) {
		v.errf(p+".activeDeadlineSeconds", "must be between 1 and 604800")
	}
	inputs := map[string]bool{}
	if t.Inputs != nil {
		for _, ip := range t.Inputs.Parameters {
			inputs[ip.Name] = true
		}
	}
	vc.tokens(p, t, inputs)
	switch {
	case t.Container != nil:
		c := t.Container
		if c.Image == "" {
			v.errf(p+".container.image", "an image is required")
		}
		vc.requests(p+".container.resources", c.Resources)
		vc.env(p+".container.env", c.Env)
		if t.Outputs != nil && len(t.Outputs.Parameters) > 0 && len(c.Command) == 0 {
			v.errf(p+".container.command", "a container with outputs names its command (the output wrapper runs it)")
		}
	case t.Script != nil:
		s := t.Script
		if s.Image == "" {
			v.errf(p+".script.image", "an image is required")
		}
		if len(s.Source) > MaxScriptSource {
			v.errf(p+".script.source", "the source is %d bytes; the cap is %d", len(s.Source), MaxScriptSource)
		}
		if strings.Contains(s.Source, "{{") {
			v.errf(p+".script.source", "parameters reach a script as environment variables PARAM_<NAME>; {{…}} is never spliced into its source")
		}
		vc.requests(p+".script.resources", s.Resources)
		vc.env(p+".script.env", s.Env)
	case t.HTTP != nil:
		h := t.HTTP
		if h.URL == "" {
			v.errf(p+".http.url", "a url is required")
		} else if u := strings.ToLower(h.URL); !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			v.errf(p+".http.url", "the url must be http(s)")
		}
		switch strings.ToUpper(h.Method) {
		case "", "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD":
		default:
			v.errf(p+".http.method", "method %q is not supported", h.Method)
		}
		if h.TimeoutSeconds < 0 || h.TimeoutSeconds > 300 {
			v.errf(p+".http.timeoutSeconds", "must be between 1 and 300")
		}
		if h.SuccessCondition != "" {
			if _, err := CompileSuccessCondition(h.SuccessCondition); err != nil {
				v.errf(p+".http.successCondition", "%v", err)
			}
		}
		vc.env(p+".http.headers", h.Headers)
		if h.Outputs != nil {
			for k := range h.Outputs.JSONPath {
				if !nameRE.MatchString(k) {
					v.errf(p+".http.outputs.jsonPath", "output name %q is not valid", k)
				}
			}
		}
	case t.Suspend != nil:
		d, err := argoDuration(t.Suspend.Duration)
		if err != nil || d <= 0 {
			v.errf(p+".suspend.duration", "a positive duration is required (a suspend without one would wait for a person: use an approval)")
		}
	case t.Signal != nil:
		if !vc.signals[t.Signal.Name] {
			v.errf(p+".signal.name", "signal %q is not declared in spec.signals", t.Signal.Name)
		}
		if t.Signal.Timeout != "" {
			if d, err := argoDuration(t.Signal.Timeout); err != nil || d <= 0 {
				v.errf(p+".signal.timeout", "not a positive duration")
			}
		}
	case t.DAG != nil:
		vc.dag(p+".dag", t)
	}
	if t.Outputs != nil {
		for j, op := range t.Outputs.Parameters {
			pp := fmt.Sprintf("%s.outputs.parameters[%d]", p, j)
			if t.Container == nil && t.Script == nil {
				v.errf(pp, "only container and script steps declare output parameters")
			}
			if op.ValueFrom == nil || op.ValueFrom.Path == "" {
				v.errf(pp, "an output parameter reads valueFrom.path")
			}
		}
	}
}

func (vc *validation) requests(p string, r Resources) {
	if len(r.Requests) == 0 {
		vc.v.errf(p+".requests", "resources.requests are required (no defaults are applied to step pods)")
	}
}

func (vc *validation) env(p string, env []EnvVar) {
	for i, e := range env {
		ep := fmt.Sprintf("%s[%d]", p, i)
		if !envNameRE.MatchString(e.Name) && !strings.Contains(p, "headers") {
			vc.v.errf(ep, "%q is not a valid environment variable name", e.Name)
		}
		if strings.HasPrefix(e.Name, "ADHAR_") {
			vc.v.errf(ep, "ADHAR_* variables are the platform's")
		}
		if e.Value != nil && e.ValueFrom != nil {
			vc.v.errf(ep, "value and valueFrom are exclusive")
		}
		if e.Value != nil && secretishRE.MatchString(e.Name) {
			vc.v.errf(ep, "%q is named like a secret but carries a literal value; use valueFrom.secretKeyRef so the value never enters the definition or the history", e.Name)
		}
		if e.ValueFrom != nil && (e.ValueFrom.SecretKeyRef == nil) == (e.ValueFrom.ConfigMapKeyRef == nil) {
			vc.v.errf(ep, "valueFrom names exactly one of secretKeyRef or configMapKeyRef")
		}
	}
}

// tokens checks every {{…}} reference a template's own fields make.
func (vc *validation) tokens(p string, t *Template, inputs map[string]bool) {
	var strs []string
	if c := t.Container; c != nil {
		strs = append(strs, c.Command...)
		strs = append(strs, c.Args...)
		for _, e := range c.Env {
			if e.Value != nil {
				strs = append(strs, *e.Value)
			}
		}
	}
	if s := t.Script; s != nil {
		for _, e := range s.Env {
			if e.Value != nil {
				strs = append(strs, *e.Value)
			}
		}
	}
	if h := t.HTTP; h != nil {
		strs = append(strs, h.URL, h.Body)
		for _, e := range h.Headers {
			if e.Value != nil {
				strs = append(strs, *e.Value)
			}
		}
	}
	for _, s := range strs {
		refs, err := tokensIn(s)
		if err != nil {
			vc.v.errf(p, "%v", err)
			continue
		}
		for _, r := range refs {
			switch r.kind {
			case "inputs":
				if !inputs[r.name] {
					vc.v.errf(p, "{{inputs.parameters.%s}}: template %q declares no such input", r.name, t.Name)
				}
			case "workflow":
				if _, ok := vc.params[r.name]; !ok {
					vc.v.errf(p, "{{workflow.parameters.%s}}: no such workflow parameter", r.name)
				}
			default:
				vc.v.errf(p, "a step template reads only its inputs and workflow.parameters; pass task outputs and items in as arguments")
			}
		}
	}
}

func (vc *validation) dag(p string, t *Template) {
	v, d := vc.v, t.DAG
	if len(d.Tasks) == 0 {
		v.errf(p+".tasks", "a DAG has at least one task")
	}
	if len(d.Tasks) > MaxTasksPerDAG {
		v.errf(p+".tasks", "%d tasks; the cap per DAG is %d — split it into sub-flows", len(d.Tasks), MaxTasksPerDAG)
	}
	if d.MaxParallel != nil && (*d.MaxParallel < 1 || *d.MaxParallel > MaxMaxParallel) {
		v.errf(p+".maxParallel", "must be between 1 and %d", MaxMaxParallel)
	}
	byName := map[string]*Task{}
	for i := range d.Tasks {
		tk := &d.Tasks[i]
		if !nameRE.MatchString(tk.Name) {
			v.errf(fmt.Sprintf("%s.tasks[%d].name", p, i), "task name %q is not valid", tk.Name)
		}
		if byName[tk.Name] != nil {
			v.errf(fmt.Sprintf("%s.tasks[%d].name", p, i), "duplicate task %q", tk.Name)
		}
		byName[tk.Name] = tk
	}
	deps := map[string][]string{}
	for i := range d.Tasks {
		tk := &d.Tasks[i]
		tp := fmt.Sprintf("%s.tasks[%d]", p, i)
		n := 0
		for _, set := range []bool{tk.Template != "", tk.TemplateRef != nil, tk.Workflow != nil, tk.WorkflowRef != nil} {
			if set {
				n++
			}
		}
		if n != 1 {
			v.errf(tp, "task %q names exactly one of template, templateRef, workflow or workflowRef", tk.Name)
		}
		if tk.Template != "" {
			if tt := vc.spec.Template(tk.Template); tt == nil {
				v.errf(tp+".template", "template %q does not exist", tk.Template)
			} else if tt.Name == t.Name {
				v.errf(tp+".template", "a DAG cannot run itself")
			} else if tt.Inputs != nil {
				for _, ip := range tt.Inputs.Parameters {
					if ip.Value == nil && ip.Default == nil && argument(tk.Arguments, ip.Name) == nil {
						v.errf(tp+".arguments", "template %q needs input %q", tt.Name, ip.Name)
					}
				}
			}
		}
		if r := tk.TemplateRef; r != nil {
			switch {
			case IsApproval(r):
				vc.approval(tp, tk)
			case r.Name == CatalogueTemplate:
				v.errf(tp+".templateRef", "contract 1 knows one catalogue step, {name: adhar-steps, template: approval, clusterScope: true}; the catalogue's other steps are durable nodes of their own, and another durable workflow is a workflowRef")
			default:
				vc.delegation(tp, tk)
			}
		}
		if tk.Compensate != nil && tk.Template == "" && (tk.TemplateRef == nil || IsApproval(tk.TemplateRef)) {
			v.errf(tp+".compensate", "only a task that runs a template or delegates to Argo has something to compensate; on an approval, a code workflow or a workflowRef it would never run")
		}
		if w := tk.Workflow; w != nil && w.Type == "" {
			v.errf(tp+".workflow.type", "a code workflow names its type")
		}
		if w := tk.Workflow; w != nil && w.Timeout != "" {
			if _, err := argoDuration(w.Timeout); err != nil {
				v.errf(tp+".workflow.timeout", "%v", err)
			}
		}
		if w := tk.WorkflowRef; w != nil && !nameRE.MatchString(w.Name) {
			v.errf(tp+".workflowRef.name", "%q is not a DurableWorkflow name", w.Name)
		}
		if tk.Compensate != nil {
			ct := vc.spec.Template(tk.Compensate.Template)
			if ct == nil {
				v.errf(tp+".compensate.template", "template %q does not exist", tk.Compensate.Template)
			} else if ct.Container == nil && ct.Script == nil && ct.HTTP == nil {
				v.errf(tp+".compensate.template", "a compensation is a container, script or http step")
			}
		}
		if len(tk.WithItems) > MaxFanOut {
			v.errf(tp+".withItems", "%d items; the in-workflow fan-out cap is %d (chunked fan-out arrives in T5) — split it", len(tk.WithItems), MaxFanOut)
		}
		if tk.When != "" {
			if _, err := CompileWhen(tk.When); err != nil {
				v.errf(tp+".when", "%v", err)
			}
		}
		ds, err := DependsOn(*tk)
		if err != nil {
			v.errf(tp+".depends", "%v", err)
		}
		for _, dn := range ds {
			if byName[dn] == nil {
				v.errf(tp+".depends", "task %q does not exist in this DAG", dn)
			}
			if dn == tk.Name {
				v.errf(tp+".depends", "a task cannot depend on itself")
			}
		}
		deps[tk.Name] = ds
	}
	if cyc := findCycle(deps); cyc != "" {
		v.errf(p, "the tasks form a cycle through %q", cyc)
	}
	// Arguments — and a code workflow's input, whose strings are resolved the
	// same way (T4) — may read only tasks the task (transitively) depends on.
	for i := range d.Tasks {
		tk := &d.Tasks[i]
		anc := ancestors(tk.Name, deps)
		var args []string
		if tk.Arguments != nil {
			for _, a := range tk.Arguments.Parameters {
				if a.Value != nil {
					args = append(args, *a.Value)
				}
			}
		}
		groups := []struct {
			path string
			strs []string
		}{{fmt.Sprintf("%s.tasks[%d].arguments", p, i), args}}
		if tk.Workflow != nil {
			groups = append(groups, struct {
				path string
				strs []string
			}{fmt.Sprintf("%s.tasks[%d].workflow.input", p, i), stringsIn(tk.Workflow.Input)})
		}
		for _, g := range groups {
			for _, s := range g.strs {
				refs, err := tokensIn(s)
				if err != nil {
					v.errf(g.path, "%v", err)
					continue
				}
				for _, r := range refs {
					switch r.kind {
					case "task-param", "task-result":
						if !anc[r.task] {
							v.errf(g.path, "task %q reads task %q, which it does not depend on", tk.Name, r.task)
						}
					case "item":
						if len(tk.WithItems) == 0 {
							v.errf(g.path, "{{item}} outside a withItems task")
						}
					case "workflow":
						if _, ok := vc.params[r.name]; !ok {
							v.errf(g.path, "{{workflow.parameters.%s}}: no such workflow parameter", r.name)
						}
					}
				}
			}
		}
	}
}

func argument(a *Arguments, name string) *string {
	if a == nil {
		return nil
	}
	for _, p := range a.Parameters {
		if p.Name == name {
			if p.Value != nil {
				return p.Value
			}
			e := ""
			return &e
		}
	}
	return nil
}

// k8sNameRE is a Kubernetes object name (a DNS-1123 subdomain).
var k8sNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// delegation checks a task delegated to Argo (adhar.step.argo, §7.11): a
// WorkflowTemplate (a ClusterWorkflowTemplate with clusterScope) and the
// template it starts at. Whether it exists, and whether Argo runs here at all,
// is only known when the run reaches it.
func (vc *validation) delegation(tp string, tk *Task) {
	r := tk.TemplateRef
	if len(r.Name) > 253 || !k8sNameRE.MatchString(r.Name) {
		vc.v.errf(tp+".templateRef.name", "%q is not a WorkflowTemplate name", r.Name)
	}
	if r.Template == "" {
		vc.v.errf(tp+".templateRef.template", "a delegation to Argo names the template it starts at (its entrypoint)")
	} else if !nameRE.MatchString(r.Template) {
		vc.v.errf(tp+".templateRef.template", "%q is not a template name", r.Template)
	}
	if tk.Arguments != nil {
		for _, a := range tk.Arguments.Parameters {
			if a.Value == nil {
				vc.v.errf(tp+".arguments", "argument %q of a delegation to Argo has no value", a.Name)
			}
		}
	}
}

// approval checks the arguments of an adhar-steps/approval task.
func (vc *validation) approval(tp string, tk *Task) {
	ap := argument(tk.Arguments, "approvers")
	if ap == nil || strings.TrimSpace(*ap) == "" {
		vc.v.errf(tp+".arguments", "an approval names its approvers (comma-separated groups)")
	}
	if fs := argument(tk.Arguments, "forbidSelfApproval"); fs != nil && *fs != "true" && *fs != "false" {
		vc.v.errf(tp+".arguments", "forbidSelfApproval is true or false")
	}
	if to := argument(tk.Arguments, "timeout"); to != nil {
		if d, err := argoDuration(*to); err != nil || d <= 0 {
			vc.v.errf(tp+".arguments", "timeout %q is not a positive duration", *to)
		}
	}
}

func findCycle(deps map[string][]string) string {
	state := map[string]int{}
	var visit func(string) string
	visit = func(n string) string {
		switch state[n] {
		case 1:
			return n
		case 2:
			return ""
		}
		state[n] = 1
		for _, d := range deps[n] {
			if c := visit(d); c != "" {
				return c
			}
		}
		state[n] = 2
		return ""
	}
	keys := make([]string, 0, len(deps))
	for k := range deps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if c := visit(k); c != "" {
			return c
		}
	}
	return ""
}

func ancestors(n string, deps map[string][]string) map[string]bool {
	out := map[string]bool{}
	var walk func(string)
	walk = func(x string) {
		for _, d := range deps[x] {
			if !out[d] {
				out[d] = true
				walk(d)
			}
		}
	}
	walk(n)
	return out
}

// count adds the worst-case activities and events of running t `times` times,
// at nesting depth `depth` (dag templates are inlined; their depth is bounded).
func (vc *validation) count(t *Template, times, depth int) {
	if depth > MaxDepth {
		vc.v.errf("spec", "templates nest deeper than %d", MaxDepth)
		return
	}
	if vc.stack[t.Name] {
		vc.v.errf("spec", "template %q runs itself", t.Name)
		return
	}
	vc.stack[t.Name] = true
	defer delete(vc.stack, t.Name)
	attempts := 1
	rs := t.RetryStrategy
	if rs == nil {
		rs = vc.defaultRetry
	}
	if plan, err := ResolveRetry(rs, vc.params); err == nil {
		attempts = plan.Limit + 1
	}
	// Events per item, MEASURED on real histories (T1 live run, V-7): a step
	// activity costs 6.7-11 events with the workflow tasks that observe it
	// (scheduled, started, completed + a workflow task per completion when a
	// sequential DAG cannot batch them); 9 is used, plus 2 per user-retry timer.
	switch {
	case t.Container != nil, t.Script != nil, t.HTTP != nil:
		vc.activities += times
		vc.events += times * (attempts*eventsPerActivity + (attempts-1)*2)
	case t.Suspend != nil:
		vc.events += times * eventsPerTimer
	case t.Signal != nil: // a timer for the timeout and the accepting Update
		vc.events += times * (eventsPerTimer + eventsPerUpdate)
	case t.DAG != nil:
		for i := range t.DAG.Tasks {
			tk := &t.DAG.Tasks[i]
			n := times
			if len(tk.WithItems) > 0 {
				n *= len(tk.WithItems)
			}
			switch {
			case tk.Template != "":
				if tt := vc.spec.Template(tk.Template); tt != nil {
					vc.count(tt, n, depth+1)
				}
			case IsApproval(tk.TemplateRef): // approval: its timeout timer, an Update, the read-approval activity
				vc.activities += n
				vc.events += n * (eventsPerTimer + eventsPerUpdate + eventsPerActivity)
			case tk.TemplateRef != nil: // Argo delegation: one activity; heartbeats add no events
				vc.activities += n
				vc.events += n * eventsPerActivity
			case tk.Workflow != nil: // one activity; heartbeats add no events
				vc.activities += n
				vc.events += n * eventsPerActivity
			case tk.WorkflowRef != nil: // a child: initiated, started, completed + a workflow task
				vc.events += n * 6
			}
			if tk.Compensate != nil {
				if ct := vc.spec.Template(tk.Compensate.Template); ct != nil {
					vc.count(ct, n, depth+1)
				}
			}
		}
	}
}

// ResolveParameters checks a run's parameters against spec.arguments: every
// name is declared, enums hold, and every parameter without a value or default
// is given. It returns the full set the run starts with.
func ResolveParameters(spec *Spec, given map[string]string) (map[string]string, error) {
	out := map[string]string{}
	declared := map[string]bool{}
	var errs []string
	if spec.Arguments != nil {
		for _, a := range spec.Arguments.Parameters {
			declared[a.Name] = true
			v, ok := given[a.Name]
			switch {
			case ok:
			case a.Value != nil:
				v = *a.Value
			case a.Default != nil:
				v = *a.Default
			default:
				errs = append(errs, fmt.Sprintf("parameter %q is required", a.Name))
				continue
			}
			if len(a.Enum) > 0 && !contains(a.Enum, v) {
				errs = append(errs, fmt.Sprintf("parameter %q: %q is not one of %v", a.Name, v, a.Enum))
			}
			if len(v) > MaxParameterBytes {
				errs = append(errs, fmt.Sprintf("parameter %q is longer than %d bytes", a.Name, MaxParameterBytes))
			}
			out[a.Name] = v
		}
	}
	keys := make([]string, 0, len(given))
	for k := range given {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !declared[k] {
			errs = append(errs, fmt.Sprintf("parameter %q is not declared by the definition", k))
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return out, nil
}

// CompileSuccessCondition compiles an HTTP step's successCondition, CEL over
// `response` {statusCode, body, headers}. Argo's spelling
// `response.statusCode == 200` is valid CEL as is.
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

// parseApproval reads an approval task's arguments, resolved.
type approvalSpec struct {
	Approvers          []string
	ForbidSelfApproval bool
	Timeout            time.Duration
}

func parseApprovalArgs(args map[string]string) approvalSpec {
	a := approvalSpec{Timeout: 72 * time.Hour}
	for _, g := range strings.Split(args["approvers"], ",") {
		if g = normaliseGroup(g); g != "" {
			a.Approvers = append(a.Approvers, g)
		}
	}
	a.ForbidSelfApproval, _ = strconv.ParseBool(args["forbidSelfApproval"])
	if d, err := argoDuration(args["timeout"]); err == nil && d > 0 {
		a.Timeout = d
	}
	return a
}

// normaliseGroup strips the API server's `oidc:` prefix and Keycloak's `/` path,
// so `oidc:ws-team-acme.shop`, `/ws-team-acme.shop` and `ws-team-acme.shop`
// are one group.
func normaliseGroup(g string) string {
	g = strings.TrimSpace(g)
	g = strings.TrimPrefix(g, "oidc:")
	g = strings.TrimPrefix(g, "/")
	return g
}
