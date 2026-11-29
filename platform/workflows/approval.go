/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The approval contract of `adhar-steps/approval` (design 0026 §5.7): the
// suspend node's inputs say who may decide, and it supplies three output
// parameters. A hand-written `suspend: {}` declares none of them and is still
// an approval: anyone with `update workflows` may resume it.
const (
	InputQuestion           = "question"
	InputApprovers          = "approvers"
	InputForbidSelfApproval = "forbidSelfApproval"
	OutputDecision          = "decision"
	OutputComment           = "comment"
	OutputApprover          = "approver"

	DecisionApprove = "approve"
	DecisionReject  = "reject"
)

// Identity is who the caller is, as the API server authenticated them
// (SelfSubjectReview), never as they describe themselves.
type Identity struct {
	Username string   `json:"username"`
	Groups   []string `json:"groups,omitempty"`
}

// Approvers lists the node's declared approvers: comma-separated Keycloak
// groups or usernames, each optionally prefixed `group:` or `user:`. Empty
// means anyone allowed to update the run. Commas only, as the console splits
// them (model.ts approvalOf): a group name may hold a space.
func Approvers(n Node) []string {
	raw, _ := n.Inputs.Get(InputApprovers)
	var out []string
	for _, f := range strings.Split(raw, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// normName is how the console compares names (model.ts norm): without the API
// server's `oidc:` user/group prefix, case-insensitively. The prefix is the
// API server's spelling, not the person's, so "alice", "oidc:alice" and
// "OIDC:Alice" are one person — compared any other way, a submitter could
// approve their own run by being spelled differently.
func normName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 5 && strings.EqualFold(s[:5], "oidc:") {
		s = s[5:]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// groupName is normName for a group, without a Keycloak full-path "/".
func groupName(s string) string { return strings.TrimPrefix(normName(s), "/") }

// displayName is the caller as the console names them in a decision
// (model.ts actorLabel: the preferred_username): the authenticated name
// without the API server's `oidc:` prefix, case kept.
func displayName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 5 && strings.EqualFold(s[:5], "oidc:") {
		s = s[5:]
	}
	return s
}

// isApprover is the console's isEligibleApprover: `group:X` matches a group,
// `user:X` a username, a bare X either.
func isApprover(approvers []string, who Identity) bool {
	user := normName(who.Username)
	groups := map[string]bool{}
	for _, g := range who.Groups {
		// A Keycloak full-path group ("/ops") is the group "ops", as the
		// console reads it (approvals.ts isApprover, model.ts normGroup).
		if g = groupName(g); g != "" {
			groups[g] = true
		}
	}
	for _, a := range approvers {
		switch {
		case len(a) > 6 && strings.EqualFold(a[:6], "group:"):
			if groups[groupName(a[6:])] {
				return true
			}
		case len(a) > 5 && strings.EqualFold(a[:5], "user:"):
			if n := normName(a[5:]); n != "" && n == user {
				return true
			}
		default:
			if n := normName(a); n != "" && (n == user || groups[groupName(a)]) {
				return true
			}
		}
	}
	return false
}

// CheckEligible applies the approver policy the console's BFF applies
// (design 0026 §6.4): the caller must be one of the declared approvers or in
// one of their groups, and — when the node forbids self-approval — must not be
// the person Kyverno recorded as the run's submitter.
//
// It runs on the client, so it is advisory: argo-server has no approver policy
// and the caller's RBAC (`update workflows`) is what admits the request. The
// CLI applies it anyway so the same person gets the same answer from the CLI
// as from the console; the console is the enforced path.
func CheckEligible(n Node, submittedBy string, who Identity) error {
	if !n.Waiting() {
		return fmt.Errorf("node %s is not waiting for a decision (phase %s, type %s)", n.Label(), n.Phase, n.Type)
	}
	if v, _ := n.Inputs.Get(InputForbidSelfApproval); strings.EqualFold(strings.TrimSpace(v), "true") {
		if submittedBy == "" {
			return fmt.Errorf("node %s forbids self-approval and the run records no submitter (%s); it cannot be decided safely here — use the console", n.Label(), AnnotationSubmittedBy)
		}
		if normName(submittedBy) == normName(who.Username) {
			return fmt.Errorf("you submitted this run and node %s forbids self-approval; someone else must decide it", n.Label())
		}
	}
	approvers := Approvers(n)
	if len(approvers) == 0 || isApprover(approvers, who) {
		return nil
	}
	return fmt.Errorf("%s is not an approver of node %s (approvers: %s)", who.Username, n.Label(), strings.Join(approvers, ", "))
}

// Decision is what `set` writes on the node before it is resumed.
type Decision struct {
	NodeFieldSelector string
	Message           string
	// OutputParameters is the JSON object `set` takes, or "" when the node
	// supplies none of the three outputs.
	OutputParameters string
	// Phase, when set, ends the node in that phase instead of resuming it:
	// how a node with no `decision` output is rejected (argo-server `set`
	// accepts Succeeded, Failed and Error for a suspend node).
	Phase string
}

// Resumes reports whether the decision is completed by resuming the node.
func (d Decision) Resumes() bool { return d.Phase == "" }

// BuildDecision builds the set request for decision on n.
//
// Only outputs the node DECLARES AS SUPPLIED are sent: argo-server v4.1.6
// refuses the whole request with "node is not expecting output parameter" (or
// "does not use valueFrom.raw or it was already set") for any other,
// which would make a hand-written suspend that declares only `decision`
// impossible to approve. The approver and the message are derived from the
// authenticated identity, never from a flag.
//
// A reject needs somewhere to put "reject": a node that declares no
// `decision` output cannot be rejected by resuming it (resuming IS approving),
// so it is rejected the way the console rejects it (model.ts setBody): `set`
// marks the node Failed and it is not resumed — the run then fails there, or
// takes whatever path the template gives a failed step.
func BuildDecision(n Node, decision, comment string, who Identity, via string) (Decision, error) {
	if decision != DecisionApprove && decision != DecisionReject {
		return Decision{}, fmt.Errorf("decision %q: expected approve or reject", decision)
	}
	// Declared AND still waiting to be supplied: argo-server refuses any
	// other ("does not use valueFrom.raw or it was already set").
	declared := map[string]bool{}
	if n.Outputs != nil {
		for _, p := range n.Outputs.Parameters {
			if p.Supplied() {
				declared[p.Name] = true
			}
		}
	}
	user := displayName(who.Username)
	out := map[string]string{}
	if declared[OutputDecision] {
		out[OutputDecision] = decision
	}
	if declared[OutputComment] {
		out[OutputComment] = comment
	}
	if declared[OutputApprover] {
		out[OutputApprover] = user
	}
	// The console's message, word for word but the surface (model.ts
	// setBody): "Approved by <user> via Adhar console: <comment>".
	d := Decision{
		NodeFieldSelector: "id=" + n.ID,
		Message:           fmt.Sprintf("%s by %s via %s", decisionWord(decision), user, via),
	}
	if comment != "" {
		d.Message += ": " + comment
	}
	if decision == DecisionReject && !declared[OutputDecision] {
		d.Phase = PhaseFailed
	}
	if len(out) > 0 {
		b, err := json.Marshal(out)
		if err != nil {
			return Decision{}, err
		}
		d.OutputParameters = string(b)
	}
	return d, nil
}

func decisionWord(d string) string {
	if d == DecisionReject {
		return "Rejected"
	}
	return "Approved"
}
