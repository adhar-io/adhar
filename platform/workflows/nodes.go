/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Node is one node of a run's graph, as Argo records it in status.nodes.
// Only the fields the CLI shows or decides on are decoded; the rest stays in
// the object for -o json|yaml.
type Node struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	DisplayName  string       `json:"displayName"`
	Type         string       `json:"type"`
	TemplateName string       `json:"templateName,omitempty"`
	TemplateRef  *TemplateRef `json:"templateRef,omitempty"`
	Phase        string       `json:"phase"`
	BoundaryID   string       `json:"boundaryID,omitempty"`
	Message      string       `json:"message,omitempty"`
	StartedAt    string       `json:"startedAt,omitempty"`
	FinishedAt   string       `json:"finishedAt,omitempty"`
	Children     []string     `json:"children,omitempty"`
	Inputs       *IO          `json:"inputs,omitempty"`
	Outputs      *IO          `json:"outputs,omitempty"`
	HostNodeName string       `json:"hostNodeName,omitempty"`

	// Timer is set by Nodes for a suspend node that only waits out a
	// duration (IsTimer); it is not in Argo's status.
	Timer bool `json:"-"`
}

// TemplateRef names a template in a WorkflowTemplate or ClusterWorkflowTemplate.
type TemplateRef struct {
	Name         string `json:"name"`
	Template     string `json:"template"`
	ClusterScope bool   `json:"clusterScope,omitempty"`
}

// IO is a node's inputs or outputs; only parameters matter here.
type IO struct {
	Parameters []Parameter `json:"parameters,omitempty"`
}

// Parameter is an Argo parameter. Value is a string in Argo's API (AnyString).
type Parameter struct {
	Name        string   `json:"name"`
	Value       *string  `json:"value,omitempty"`
	Default     *string  `json:"default,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Description string   `json:"description,omitempty"`
	// ValueFrom is kept for `supplied`: an output a suspend node waits for
	// someone to set. argo-server `set` accepts only those (v4.1.6
	// updateSuspendedNode), and clears ValueFrom once it is set.
	ValueFrom *ValueFrom `json:"valueFrom,omitempty"`
}

// ValueFrom is the part of Argo's ValueFrom the CLI reads.
type ValueFrom struct {
	Supplied *struct{} `json:"supplied,omitempty"`
}

// Supplied reports whether the parameter is waiting to be supplied by `set`.
func (p Parameter) Supplied() bool { return p.ValueFrom != nil && p.ValueFrom.Supplied != nil }

// Get returns the named parameter's value, falling back to its default.
func (io *IO) Get(name string) (string, bool) {
	if io == nil {
		return "", false
	}
	for _, p := range io.Parameters {
		if p.Name != name {
			continue
		}
		if p.Value != nil {
			return *p.Value, true
		}
		if p.Default != nil {
			return *p.Default, true
		}
		return "", true
	}
	return "", false
}

// Has reports whether a parameter of that name is declared.
func (io *IO) Has(name string) bool {
	_, ok := io.Get(name)
	return ok
}

// Node phases and types Argo uses.
const (
	PhasePending   = "Pending"
	PhaseRunning   = "Running"
	PhaseSucceeded = "Succeeded"
	PhaseFailed    = "Failed"
	PhaseError     = "Error"
	PhaseSkipped   = "Skipped"
	PhaseOmitted   = "Omitted"

	TypePod     = "Pod"
	TypeSuspend = "Suspend"
)

// Duration is how long the node ran (so far, when it has not finished).
func (n Node) Duration(now time.Time) time.Duration {
	start, err := time.Parse(time.RFC3339, n.StartedAt)
	if err != nil {
		return 0
	}
	end := now
	if f, err := time.Parse(time.RFC3339, n.FinishedAt); err == nil {
		end = f
	}
	if end.Before(start) {
		return 0
	}
	return end.Sub(start)
}

// Label is what a person calls the node: the display name, else the name.
func (n Node) Label() string {
	if n.DisplayName != "" {
		return n.DisplayName
	}
	return n.Name
}

// Waiting reports a suspend node that is still waiting for someone: an
// approval, a checkpoint, or a plain `suspend: {}`. Running only — Argo's own
// IsActiveSuspendNode, which is what `set` and `resume` act on; a Pending
// suspend node has not started waiting and a decision sent to it is lost.
// A timer (IsTimer) waits for the clock, not for a person, and is not
// waiting in this sense — the console's isAwaitingInput, so neither surface
// offers "approve" on a sleep.
func (n Node) Waiting() bool {
	return n.Type == TypeSuspend && n.Phase == PhaseRunning && !n.Timer
}

// IsTimer is the console's isTimerNode (modules/platform/src/workflows/data/
// nodes.ts, mirrored by the BFF's model.ts): a suspend node whose template
// sets suspend.duration and that asks nothing — no question, approvers or
// forbidSelfApproval input and no output waiting to be supplied. Approving it
// would only cut the sleep short, so it is not an approval. A hand-written
// `suspend: {}` with no duration still is one.
func IsTimer(wf *unstructured.Unstructured, n Node) bool {
	if n.Type != TypeSuspend {
		return false
	}
	for _, k := range []string{InputQuestion, InputApprovers, InputForbidSelfApproval} {
		if n.Inputs.Has(k) {
			return false
		}
	}
	if n.Outputs != nil {
		for _, p := range n.Outputs.Parameters {
			if p.Supplied() {
				return false
			}
		}
	}
	t := templateOf(wf, n)
	if t == nil {
		return false
	}
	d, _, _ := unstructured.NestedFieldNoCopy(t, "suspend", "duration")
	switch v := d.(type) {
	case string:
		return v != ""
	case nil:
		return false
	default:
		return true
	}
}

// templateOf finds the template a node ran, the way the console's findTemplate
// does: a templateRef among status.storedTemplates (keyed
// "<scope>/<template name>/<template>"), else by name in the effective spec
// (status.storedWorkflowTemplateSpec for a run started from a template).
func templateOf(wf *unstructured.Unstructured, n Node) map[string]interface{} {
	if wf == nil {
		return nil
	}
	if n.TemplateRef != nil && n.TemplateRef.Name != "" && n.TemplateRef.Template != "" {
		stored, _, _ := unstructured.NestedMap(wf.Object, "status", "storedTemplates")
		suffix := "/" + n.TemplateRef.Name + "/" + n.TemplateRef.Template
		keys := make([]string, 0, len(stored))
		for k := range stored {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.HasSuffix(k, suffix) {
				t, _ := stored[k].(map[string]interface{})
				return t
			}
		}
		return nil
	}
	templates, found, _ := unstructured.NestedSlice(wf.Object, "status", "storedWorkflowTemplateSpec", "templates")
	if !found {
		templates, _, _ = unstructured.NestedSlice(wf.Object, "spec", "templates")
	}
	for _, raw := range templates {
		if t, ok := raw.(map[string]interface{}); ok && t["name"] == n.TemplateName {
			return t
		}
	}
	return nil
}

// Nodes returns a run's node graph by id.
//
// Argo stores it in status.nodes, or — when the status is large — gzipped and
// base64-encoded in status.compressedNodes (design 0026 F-8); both are read.
// Offloaded status (nodeStatusOffLoad, off on this platform) cannot be read
// from the object at all and is reported as such rather than as an empty run.
func Nodes(wf *unstructured.Unstructured) (map[string]Node, error) {
	status, _, _ := unstructured.NestedMap(wf.Object, "status")
	var out map[string]Node
	var err error
	switch enc, _ := status["compressedNodes"].(string); {
	case status["nodes"] != nil:
		out, err = decodeNodes(status["nodes"])
	case enc != "":
		out, err = InflateNodes(enc)
	default:
		if off, _ := status["offloadNodeStatusVersion"].(string); off != "" {
			return nil, fmt.Errorf("the status of %s/%s is offloaded to the archive database; read it through argo-server", wf.GetNamespace(), wf.GetName())
		}
		return map[string]Node{}, nil
	}
	if err != nil {
		return nil, err
	}
	for id, n := range out {
		if IsTimer(wf, n) {
			n.Timer = true
			out[id] = n
		}
	}
	return out, nil
}

func decodeNodes(raw interface{}) (map[string]Node, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	out := map[string]Node{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decoding status.nodes: %w", err)
	}
	return out, nil
}

// InflateNodes decodes status.compressedNodes: base64 (standard encoding) of
// the gzip of the JSON nodes map, as Argo's file.CompressEncodeString writes it.
func InflateNodes(encoded string) (map[string]Node, error) {
	plain, err := inflate(encoded)
	if err != nil {
		return nil, err
	}
	out := map[string]Node{}
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, fmt.Errorf("decoding status.compressedNodes: %w", err)
	}
	return out, nil
}

// InflateNodesRaw decodes status.compressedNodes keeping every field, for
// output that must show the whole status (-o json|yaml).
func InflateNodesRaw(encoded string) (map[string]interface{}, error) {
	plain, err := inflate(encoded)
	if err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, fmt.Errorf("decoding status.compressedNodes: %w", err)
	}
	return out, nil
}

func inflate(encoded string) ([]byte, error) {
	gz, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("status.compressedNodes is not base64: %w", err)
	}
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("status.compressedNodes is not gzip: %w", err)
	}
	defer func() { _ = r.Close() }()
	// Bounded: a status is at most an etcd object (~1.5 MiB compressed); a
	// decompressed graph of 256 MiB is not a run, it is a decompression bomb.
	plain, err := io.ReadAll(io.LimitReader(r, 256<<20))
	if err != nil {
		return nil, fmt.Errorf("inflating status.compressedNodes: %w", err)
	}
	return plain, nil
}

// CompressNodes is the inverse of InflateNodes (for fixtures and tests).
func CompressNodes(nodes map[string]Node) (string, error) {
	plain, err := json.Marshal(nodes)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(plain); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// FindNode resolves what a person typed for a node — its id, its full name
// (`<run>.<step>…`) or its display name — to exactly one node. A display name
// that more than one node carries (a loop's iterations, a retried step) is
// refused with the candidates' ids rather than guessed.
func FindNode(nodes map[string]Node, ref string) (Node, error) {
	if n, ok := nodes[ref]; ok {
		return n, nil
	}
	var hits []Node
	for _, n := range nodes {
		if n.Name == ref {
			return n, nil
		}
		if n.DisplayName == ref {
			hits = append(hits, n)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Node{}, fmt.Errorf("the run has no node %q (by id, name or display name)", ref)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].ID < hits[j].ID })
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	return Node{}, fmt.Errorf("%d nodes are called %q; name one by id: %v", len(hits), ref, ids)
}

// WaitingNodes lists the suspend nodes still waiting, oldest first.
func WaitingNodes(nodes map[string]Node) []Node {
	var out []Node
	for _, n := range nodes {
		if n.Waiting() {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}
