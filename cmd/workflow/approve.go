/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"fmt"
	"strings"

	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var (
	decideNode    string
	decideComment string
)

var approveCmd = &cobra.Command{
	Use:   "approve <run> [--node ID|NAME] [--comment C]",
	Short: "Approve a step waiting for a decision",
	Long: decideLong + `

Approving resumes the step with decision=approve (where the step declares it).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return decideCommand(cmd, args[0], workflows.DecisionApprove)
	},
}

var rejectCmd = &cobra.Command{
	Use:   "reject <run> [--node ID|NAME] [--comment C]",
	Short: "Reject a step waiting for a decision",
	Long: decideLong + `

Rejecting resumes the step with decision=reject, and the template decides what
a rejection does. A plain suspend step declares no decision output, so resuming
it could only mean approve: it is marked Failed instead, as the console rejects
it, and the run takes the path the template gives a failed step.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return decideCommand(cmd, args[0], workflows.DecisionReject)
	},
}

const decideLong = `Decide a suspend step that waits for someone — an approval step, or any
hand-written suspend. --node names it by id, full name or display name; with one
step waiting it may be left out. ` + "`adhar workflow get`" + ` lists the waiting steps.

The decision is recorded on the step as "<approved|rejected> by <you> via adhar
CLI", with your comment, and in the step's decision/comment/approver outputs
where it declares them; "you" is the person your platform sign-in names, never
a flag. The CLI asks the console for the decision: the console checks that you
may update runs in the namespace and applies the step's declared approvers and
forbidSelfApproval — the same rule, in the same place, as a decision made in
the console — and only then does argo-server record and resume it.`

func init() {
	for _, c := range []*cobra.Command{approveCmd, rejectCmd} {
		c.Flags().StringVar(&decideNode, "node", "", "The waiting step: node id, name or display name")
		c.Flags().StringVar(&decideComment, "comment", "", "A comment recorded with the decision")
	}
}

func decideCommand(cmd *cobra.Command, ref, decision string) error {
	if err := checkOutput(); err != nil {
		return err
	}
	c, err := connect(cmd)
	if err != nil {
		return err
	}
	ns, name := parseRef(ref, c.namespaceOf())
	node, rec, wf, err := decide(ctx(cmd), c, ns, name, decideNode, decision, decideComment)
	if err != nil {
		return err
	}
	if machineReadable() {
		return printMachine(map[string]interface{}{"namespace": ns, "name": name, "node": node.ID, "decision": decision, "approver": rec.Approver, "message": rec.Message, "run": workflows.Summarize(wf)})
	}
	word := "Approved"
	if decision == workflows.DecisionReject {
		word = "Rejected"
	}
	say("%s %s on %s/%s as %s.", word, node.Label(), ns, name, dash(rec.Approver))
	return nil
}

// decide names the waiting step and asks the console to record the decision.
// Which step is the CLI's to work out (a person names it by display name);
// whether the caller may decide it is the console's (RBAC as the caller, the
// approver rule), so a refusal comes back from there.
func decide(c context.Context, cl *clients, ns, name, nodeRef, decision, comment string) (workflows.Node, *workflows.GateDecision, *unstructured.Unstructured, error) {
	wf, err := getRun(c, cl.dc, ns, name)
	if err != nil {
		return workflows.Node{}, nil, nil, err
	}
	nodes, err := workflows.Nodes(wf)
	if err != nil {
		return workflows.Node{}, nil, nil, err
	}
	var node workflows.Node
	if nodeRef == "" {
		waiting := workflows.WaitingNodes(nodes)
		switch len(waiting) {
		case 0:
			return workflows.Node{}, nil, nil, fmt.Errorf("no step of %s/%s is waiting for a decision", ns, name)
		case 1:
			node = waiting[0]
		default:
			var ids []string
			for _, n := range waiting {
				ids = append(ids, n.Label()+" ("+n.ID+")")
			}
			return workflows.Node{}, nil, nil, fmt.Errorf("%d steps are waiting; name one with --node: %s", len(waiting), strings.Join(ids, ", "))
		}
	} else if node, err = workflows.FindNode(nodes, nodeRef); err != nil {
		return workflows.Node{}, nil, nil, err
	}
	if !node.Waiting() {
		return workflows.Node{}, nil, nil, fmt.Errorf("step %s of %s/%s is not waiting for a decision", node.Label(), ns, name)
	}
	a, err := cl.argoGate(c)
	if err != nil {
		return workflows.Node{}, nil, nil, cl.argoFail(c, err)
	}
	rec, err := a.Decide(c, ns, name, node.ID, decision, comment)
	if err != nil {
		return workflows.Node{}, nil, nil, cl.argoFail(c, err)
	}
	return node, rec, cl.reread(c, &workflows.GateRun{Name: name, Namespace: ns, UID: string(wf.GetUID())}), nil
}
