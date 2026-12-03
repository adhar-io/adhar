/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package durable is the platform's Temporal interpreter (docs/design/0029 §7):
// the workflow `adhar.interpreter` that runs a DurableWorkflow document — Argo's
// DAG vocabulary under its own kind — in the Temporal namespace `<ns>.adhar`,
// where the namespace's interpreter is the only writer (D-36, INV-T4).
//
// Layout (§7.12): spec.go (the document), requests.go (the three request kinds),
// validate.go (the one Validate, run in the start activity so its verdict is
// recorded, INV-T10), depends.go + expr.go (Argo's depends grammar, CEL `when`,
// {{…}} tokens), retry.go (Argo retryStrategy → the workflow's own retry loop),
// interpreter.go + scheduler.go (workflow code: deterministic), activities.go
// (start, approval read, steps), watcher.go (request objects → Temporal calls),
// client.go (the interpreter's identity).
package durable

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

// Contract is the document contract this interpreter runs (§7.9). Contract N-1
// stays supported for one platform release once N exists.
const Contract = 1

// SupportedContracts are the contracts a start accepts.
var SupportedContracts = []int{1}

// WorkflowType is the interpreter's Temporal workflow type. It never carries the
// contract number (§7.9).
const WorkflowType = "adhar.interpreter"

// TaskQueue is the interpreter's task queue in `<ns>.adhar`.
const TaskQueue = "adhar-interpreter"

// CanvasNamespace is the Temporal namespace of canvas runs for Kubernetes
// namespace ns; ns itself is the code-first namespace (D-36).
func CanvasNamespace(ns string) string { return ns + ".adhar" }

// Spec is spec of a DurableWorkflow (contract 1, §7.2). Unknown fields are kept
// in the raw document and checked by Validate (refused or unknown), never
// dropped silently.
type Spec struct {
	Contract   int          `json:"contract"`
	Entrypoint string       `json:"entrypoint"`
	Arguments  *Arguments   `json:"arguments,omitempty"`
	Defaults   *Defaults    `json:"defaults,omitempty"`
	Signals    []SignalDecl `json:"signals,omitempty"`
	// Schedules are reconciled by the interpreter in T5; kept verbatim here.
	Schedules []json.RawMessage `json:"schedules,omitempty"`
	OnExit    string            `json:"onExit,omitempty"`
	Templates []Template        `json:"templates"`
}

// Arguments are Argo's arguments: parameters with value, default and enum.
type Arguments struct {
	Parameters []Parameter `json:"parameters,omitempty"`
}

// Parameter is an input or output parameter.
type Parameter struct {
	Name        string     `json:"name"`
	Value       *string    `json:"value,omitempty"`
	Default     *string    `json:"default,omitempty"`
	Enum        []string   `json:"enum,omitempty"`
	Description string     `json:"description,omitempty"`
	ValueFrom   *ValueFrom `json:"valueFrom,omitempty"`
}

// ValueFrom on an output parameter: only `path` (§7.2, "Refused").
type ValueFrom struct {
	Path string `json:"path,omitempty"`
}

// Defaults apply to every step that does not say otherwise.
type Defaults struct {
	RetryStrategy *RetryStrategy `json:"retryStrategy,omitempty"`
	Timeout       string         `json:"timeout,omitempty"`
}

// SignalDecl declares a signal a person may send (a DurableRunAction signal).
type SignalDecl struct {
	Name   string         `json:"name"`
	Schema map[string]any `json:"schema,omitempty"`
}

// Template is one template; exactly one of its kinds is set.
type Template struct {
	Name                  string         `json:"name"`
	Inputs                *Arguments     `json:"inputs,omitempty"`
	Outputs               *Outputs       `json:"outputs,omitempty"`
	DAG                   *DAG           `json:"dag,omitempty"`
	Container             *Container     `json:"container,omitempty"`
	Script                *Script        `json:"script,omitempty"`
	HTTP                  *HTTP          `json:"http,omitempty"`
	Suspend               *Suspend       `json:"suspend,omitempty"`
	Signal                *SignalWait    `json:"signal,omitempty"`
	RetryStrategy         *RetryStrategy `json:"retryStrategy,omitempty"`
	ActiveDeadlineSeconds *int64         `json:"activeDeadlineSeconds,omitempty"`
}

// Outputs of a container or script step.
type Outputs struct {
	Parameters []Parameter `json:"parameters,omitempty"`
}

// DAG is Argo's dag template.
type DAG struct {
	MaxParallel *int   `json:"maxParallel,omitempty"`
	Tasks       []Task `json:"tasks"`
}

// Task is one DAG task.
type Task struct {
	Name         string        `json:"name"`
	Template     string        `json:"template,omitempty"`
	TemplateRef  *TemplateRef  `json:"templateRef,omitempty"`
	Depends      string        `json:"depends,omitempty"`
	Dependencies []string      `json:"dependencies,omitempty"`
	Arguments    *Arguments    `json:"arguments,omitempty"`
	WithItems    []any         `json:"withItems,omitempty"`
	When         string        `json:"when,omitempty"`
	Compensate   *Compensation `json:"compensate,omitempty"`
	Workflow     *CodeWorkflow `json:"workflow,omitempty"`
	WorkflowRef  *WorkflowRef  `json:"workflowRef,omitempty"`
}

// TemplateRef names a catalogue step. Contract 1 knows exactly one:
// {name: adhar-steps, template: approval, clusterScope: true}.
type TemplateRef struct {
	Name         string `json:"name"`
	Template     string `json:"template"`
	ClusterScope bool   `json:"clusterScope,omitempty"`
}

// Compensation is a saga step pushed when its task succeeds.
type Compensation struct {
	Template string `json:"template"`
}

// CodeWorkflow is a code-first workflow started in `<ns>` (§7.3).
type CodeWorkflow struct {
	Type      string         `json:"type"`
	TaskQueue string         `json:"taskQueue,omitempty"`
	Input     map[string]any `json:"input,omitempty"`
	Timeout   string         `json:"timeout,omitempty"`
}

// WorkflowRef is another DurableWorkflow in the same namespace, run as a child.
type WorkflowRef struct {
	Name string `json:"name"`
}

// Container is a container step (a Job in the tenant namespace, §7.11).
type Container struct {
	Image      string    `json:"image"`
	Command    []string  `json:"command,omitempty"`
	Args       []string  `json:"args,omitempty"`
	Env        []EnvVar  `json:"env,omitempty"`
	Resources  Resources `json:"resources"`
	WorkingDir string    `json:"workingDir,omitempty"`
}

// Script is a script step: source in ADHAR_SCRIPT, run as `<command> -c "$ADHAR_SCRIPT"`.
type Script struct {
	Image      string    `json:"image"`
	Command    []string  `json:"command,omitempty"`
	Source     string    `json:"source"`
	Env        []EnvVar  `json:"env,omitempty"`
	Resources  Resources `json:"resources"`
	WorkingDir string    `json:"workingDir,omitempty"`
}

// EnvVar is a value or a Secret reference — never a resolved secret (INV-T13).
type EnvVar struct {
	Name      string        `json:"name"`
	Value     *string       `json:"value,omitempty"`
	ValueFrom *EnvValueFrom `json:"valueFrom,omitempty"`
}

// EnvValueFrom: secretKeyRef or configMapKeyRef, resolved by the kubelet.
type EnvValueFrom struct {
	SecretKeyRef    *KeyRef `json:"secretKeyRef,omitempty"`
	ConfigMapKeyRef *KeyRef `json:"configMapKeyRef,omitempty"`
}

// KeyRef names a key of a Secret or ConfigMap in the step's namespace.
type KeyRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// Resources are required on every step (no defaults are applied).
type Resources struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

// HTTP is an HTTP call made FROM a step pod in the tenant namespace (§7.11).
type HTTP struct {
	URL              string       `json:"url"`
	Method           string       `json:"method,omitempty"`
	Headers          []EnvVar     `json:"headers,omitempty"`
	Body             string       `json:"body,omitempty"`
	SuccessCondition string       `json:"successCondition,omitempty"`
	TimeoutSeconds   int          `json:"timeoutSeconds,omitempty"`
	Outputs          *HTTPOutputs `json:"outputs,omitempty"`
	Resources        *Resources   `json:"resources,omitempty"`
}

// HTTPOutputs is the allow-list of what reaches history (INV-T13).
type HTTPOutputs struct {
	Headers  []string          `json:"headers,omitempty"`
	Body     bool              `json:"body,omitempty"`
	JSONPath map[string]string `json:"jsonPath,omitempty"`
}

// Suspend is Argo's suspend with a duration: a durable timer.
type Suspend struct {
	Duration string `json:"duration"`
}

// SignalWait waits for a declared signal (interpreter only); its payload is the
// task's output parameter `payload` (JSON text).
type SignalWait struct {
	Name    string `json:"name"`
	Timeout string `json:"timeout,omitempty"`
}

// RetryStrategy is Argo's, with Argo's semantics (F-14, §7.3).
type RetryStrategy struct {
	Limit       any      `json:"limit,omitempty"` // int, or an expression string resolved at start
	RetryPolicy string   `json:"retryPolicy,omitempty"`
	Backoff     *Backoff `json:"backoff,omitempty"`
}

// Backoff is Argo's backoff.
type Backoff struct {
	Duration    string `json:"duration,omitempty"`
	Factor      any    `json:"factor,omitempty"`
	Cap         string `json:"cap,omitempty"`
	MaxDuration string `json:"maxDuration,omitempty"`
}

// Template looks a template up by name.
func (s *Spec) Template(name string) *Template {
	for i := range s.Templates {
		if s.Templates[i].Name == name {
			return &s.Templates[i]
		}
	}
	return nil
}

// ParseSpec decodes a DurableWorkflow spec. The raw map is kept for Validate,
// which checks the fields the struct does not carry.
func ParseSpec(raw []byte) (*Spec, map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, fmt.Errorf("spec is not a JSON object: %w", err)
	}
	var s Spec
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, m, fmt.Errorf("spec does not decode: %w", err)
	}
	return &s, m, nil
}

// CanonicalJSON is the canonical form of a JSON value: object keys sorted,
// no insignificant whitespace, HTML characters not escaped. It is what the spec
// hash is taken over, and what the console's publish route stamps as
// adhar.io/spec-hash (the same function in TypeScript, shared vectors in
// testdata/validate-v1.json).
func CanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonical(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonical(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeScalar(buf, k); err != nil {
				return err
			}
			buf.WriteByte(':')
			if err := writeCanonical(buf, t[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	default:
		return writeScalar(buf, t)
	}
	return nil
}

func writeScalar(buf *bytes.Buffer, v any) error {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	buf.Truncate(buf.Len() - 1) // Encode's trailing newline
	return nil
}

// SpecHash is "sha256:<hex>" of the canonical JSON of spec.
func SpecHash(spec map[string]any) (string, error) {
	b, err := CanonicalJSON(spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ShortHash is the first n hex characters of sha256(s): the h(ns) of the
// TemporalNamespace composition (n=10) and the run-id suffix (n=8).
func ShortHash(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:n]
}
