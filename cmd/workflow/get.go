/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"fmt"
	"strings"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var getCmd = &cobra.Command{
	Use:   "get <run>",
	Short: "Show a run as a tree of its steps",
	Long: `Show a run: where it came from, who submitted it, its state, and every step as
a tree with its own state, duration and message. A step waiting for a decision
is listed with its node id, which approve and reject take.

-o tree (the default) draws the tree; -o json and -o yaml print the Workflow
object, with a compressed node status inflated into status.nodes.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if outputFlag != "tree" {
			if err := checkOutput(); err != nil {
				return err
			}
		}
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns, name := parseRef(args[0], c.namespaceOf())
		wf, err := getRun(ctx(cmd), c.dc, ns, name)
		if err != nil {
			return err
		}
		if machineReadable() {
			return printMachine(hydrated(wf).Object)
		}
		_, _ = fmt.Fprintln(stdout, renderRun(wf))
		return nil
	},
}

// hydrated returns the run with status.nodes readable: a compressed status is
// inflated, so a script reading -o json sees the same graph the tree shows.
func hydrated(wf *unstructured.Unstructured) *unstructured.Unstructured {
	enc, _, _ := unstructured.NestedString(wf.Object, "status", "compressedNodes")
	if enc == "" {
		return wf
	}
	nodes, err := workflows.InflateNodesRaw(enc)
	if err != nil {
		return wf
	}
	out := wf.DeepCopy()
	_ = unstructured.SetNestedField(out.Object, nodes, "status", "nodes")
	unstructured.RemoveNestedField(out.Object, "status", "compressedNodes")
	return out
}

// renderRun is the run's header and its tree, behind the gutter.
func renderRun(wf *unstructured.Unstructured) string {
	s := workflows.Summarize(wf)
	var b strings.Builder
	field := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			b.WriteString(helpers.Indent(fmt.Sprintf("%-13s %s", k+":", v)) + "\n")
		}
	}
	// SectionHeading is TitleStyle, which already carries the gutter.
	b.WriteString(helpers.SectionHeading(helpers.IconApp, s.Namespace+"/"+s.Name) + "\n")
	field("State", stateCell(s.State))
	field("From", s.From)
	field("Submitted by", s.SubmittedBy)
	if from := wf.GetLabels()[workflows.LabelResubmittedFrom]; from != "" {
		field("Resubmits", from)
	}
	field("Progress", s.Progress)
	field("Age", since(s.Created))
	field("Duration", runDuration(s))
	field("Message", s.Message)
	if workflows.IsGameDay(wf) {
		field("Game day", "abort with `adhar workflow stop` — never terminate (exit handlers revert the faults)")
	}

	nodes, err := workflows.Nodes(wf)
	if err != nil {
		b.WriteString("\n" + helpers.Indent(helpers.WarningStyle.Render(err.Error())))
		return b.String()
	}
	if len(nodes) == 0 {
		b.WriteString("\n" + helpers.Indent(helpers.MutedStyle.Render("No step has started yet.")))
		return b.String()
	}
	t := helpers.NewTable("STEP", "STATE", "DURATION", "MESSAGE")
	for _, r := range workflows.Tree(nodes, wf.GetName()) {
		d := "—"
		if r.Node.StartedAt != "" {
			d = age(r.Node.Duration(now()))
		}
		t.Row(r.Prefix+r.Node.Label(), nodeCell(r.Node), d, dash(oneLine(r.Node.Message)))
	}
	b.WriteString("\n" + t.Render())
	if waiting := workflows.WaitingNodes(nodes); len(waiting) > 0 {
		b.WriteString("\n\n" + helpers.Indent(helpers.WarningStyle.Render("Waiting for a decision:")) + "\n")
		for _, n := range waiting {
			line := fmt.Sprintf("  %s %s  (node %s)", helpers.IconBullet, n.Label(), n.ID)
			if q, ok := n.Inputs.Get("question"); ok && q != "" {
				line += " — " + q
			}
			if a := workflows.Approvers(n); len(a) > 0 {
				line += "  approvers: " + strings.Join(a, ", ")
			}
			b.WriteString(helpers.Indent(line) + "\n")
		}
		b.WriteString(helpers.Indent(fmt.Sprintf("  adhar workflow approve %s/%s --node <node>", s.Namespace, s.Name)))
	}
	return strings.TrimRight(b.String(), "\n")
}
