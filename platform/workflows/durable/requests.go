/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Group is the API group of the four kinds (D-16).
const Group = "workflows.adhar.io"

// GVRs of the four kinds.
var (
	GVRDurableWorkflow  = schema.GroupVersionResource{Group: Group, Version: "v1alpha1", Resource: "durableworkflows"}
	GVRDurableRun       = schema.GroupVersionResource{Group: Group, Version: "v1alpha1", Resource: "durableruns"}
	GVRDurableApproval  = schema.GroupVersionResource{Group: Group, Version: "v1alpha1", Resource: "durableapprovals"}
	GVRDurableRunAction = schema.GroupVersionResource{Group: Group, Version: "v1alpha1", Resource: "durablerunactions"}
)

// Request phases (status.phase of the three request kinds).
const (
	PhasePending  = "Pending"
	PhaseAccepted = "Accepted"
	PhaseRefused  = "Refused"
	PhaseDone     = "Done"
)

// Actor is spec.actor: the creator as the API server authenticated them (P5).
type Actor struct {
	Username string   `json:"username"`
	Groups   []string `json:"groups,omitempty"`
}

// IsServiceAccount is true for a workload identity.
func (a Actor) IsServiceAccount() bool {
	return strings.HasPrefix(a.Username, "system:serviceaccount:")
}

// DefinitionRef names a DurableWorkflow in the interpreter's own namespace. It
// never carries a body or a namespace (INV-T4).
type DefinitionRef struct {
	Name string `json:"name"`
}

// RequestRef names the admitted DurableRun a start came from.
type RequestRef struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// Trigger says how a run started.
type Trigger string

// Triggers.
const (
	TriggerRequest  Trigger = "request"
	TriggerSchedule Trigger = "schedule"
	TriggerParent   Trigger = "parent"
)

// RunInput is the interpreter workflow's input (§7.5). There is no definition
// body in it: the start activity reads the admitted object (INV-T4).
type RunInput struct {
	Ref        DefinitionRef     `json:"ref"`
	Request    *RequestRef       `json:"request,omitempty"`
	Parameters map[string]string `json:"parameters,omitempty"`
	Trigger    Trigger           `json:"trigger"`
	ScheduleID string            `json:"scheduleId,omitempty"`
	// Parent starts only: the snapshot the parent's start activity resolved and
	// froze, so a child never re-reads a definition the parent has already pinned.
	Parent *ParentInput `json:"parent,omitempty"`
	// Carry is the previous segment's state, set ONLY by the interpreter's
	// own continue-as-new (§7.5, §7.8) and accepted only when the server
	// attests the execution continued another.
	Carry *CarriedState `json:"carry,omitempty"`
}

// ParentInput is what a parent hands its workflowRef child.
type ParentInput struct {
	WorkflowID string    `json:"workflowId"`
	Snapshot   *Snapshot `json:"snapshot"`
	Submitter  string    `json:"submitter"`
	Groups     []string  `json:"groups,omitempty"`
	Provenance string    `json:"provenance"`
}

// Snapshot is a definition frozen at start: the spec, its hash and the
// definitions it references (workflowRef), resolved transitively.
type Snapshot struct {
	Name     string               `json:"name"`
	SpecHash string               `json:"specHash"`
	Spec     *Spec                `json:"spec"`
	Refs     map[string]*Snapshot `json:"refs,omitempty"`
}

// Provenance values (AdharProvenance, §7.5).
const (
	ProvenanceUser           = "user"
	ProvenanceServiceAccount = "serviceaccount"
	ProvenanceSchedule       = "schedule"
	ProvenanceParent         = "parent"
)

// StartResult is the start activity's recorded result: every later step reads
// only it (§7.5 step 6).
type StartResult struct {
	Snapshot   *Snapshot         `json:"snapshot"`
	Parameters map[string]string `json:"parameters"`
	Provenance string            `json:"provenance"`
	Submitter  string            `json:"submitter"`
	Groups     []string          `json:"groups,omitempty"`
	// Verdict carries the validator's warnings; errors never reach here (the
	// activity fails InvalidDefinition instead).
	Warnings []string `json:"warnings,omitempty"`
	// RuleSet is the validator version that accepted the definition.
	RuleSet int `json:"ruleSet"`
}

// DecideArgs are the arguments of Update adhar.decide (D-18).
type DecideArgs struct {
	ApprovalName string `json:"approvalName"`
	ApprovalUID  string `json:"approvalUid"`
}

// Approval is what the read-approval activity returns from the object.
type Approval struct {
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Actor      Actor  `json:"actor"`
	Node       string `json:"node"`
	Decision   string `json:"decision"`
	Comment    string `json:"comment,omitempty"`
	WorkflowID string `json:"workflowId"`
}

// CodeDecision is the one argument of a CODE-FIRST run's approval Update
// (§7.6): the Update the worker's catalogue declares, named by the
// DurableApproval's spec.node. The actor is copied from the admitted object —
// P5 made it the API server's userInfo at creation, and spec is immutable — and
// never from anything a client sends Temporal. The interpreter is the caller
// Temporal sees (principal propagation stamps it); the person is this field.
type CodeDecision struct {
	Actor    Actor  `json:"actor"`
	Decision string `json:"decision"`
	Comment  string `json:"comment,omitempty"`
}

// SignalArgs are the arguments of Update adhar.signal.
type SignalArgs struct {
	Name       string         `json:"name"`
	Payload    map[string]any `json:"payload,omitempty"`
	RequestUID string         `json:"requestUid"`
	Actor      string         `json:"actor"`
}

// Update and query names.
const (
	UpdateDecide = "adhar.decide"
	UpdateSignal = "adhar.signal"
	QueryState   = "adhar.state"
)

// Search attributes the interpreter sets in `<ns>.adhar` (§4.7).
const (
	SADefinition = "AdharDefinition"
	SASpecHash   = "AdharSpecHash"
	SASubmitter  = "AdharSubmitter"
	SAProvenance = "AdharProvenance"
	SAAwaiting   = "AdharAwaiting"
)
