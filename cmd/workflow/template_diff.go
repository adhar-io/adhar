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
	"adhar-io/adhar/platform/workflows/durable"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

var diffFile string

var templateDiffCmd = &cobra.Command{
	Use:   "diff NAME --home app:ORG/REPO|project:NAME [-n NS | --file FILE]",
	Short: "Compare a definition in Git with the one running in a namespace (or a local file)",
	Long: `Shows how NAME as published in its home differs from the object of that name
in a namespace (-n; the drift a hand edit or a pending promotion leaves) or
from a local file (--file; what a publish would change). Both sides are
compared as publish writes them — no namespace, status or cluster metadata —
so only what a reviewer would see differs.

Exit status: 0 when they are the same, 1 when they differ.`,
	Args: cobra.ExactArgs(1),
	RunE: runTemplateDiff,
}

func init() {
	templateDiffCmd.Flags().StringVar(&diffFile, "file", "", "Compare with this file instead of the cluster")
}

func runTemplateDiff(cmd *cobra.Command, args []string) error {
	cx := ctx(cmd)
	name := args[0]
	home, kind, err := templateTarget(cx, cmd)
	if err != nil {
		return err
	}
	g, err := connectGit(cmd)
	if err != nil {
		return err
	}
	p := workflows.PublishPath(home, kind, name)
	left, err := g.File(cx, home.Owner, home.Repo, branchFlag, p)
	if err != nil {
		return err
	}
	var gitSide []byte
	if left != nil {
		if gitSide, err = normaliseDefinition(home, left.Content); err != nil {
			return fmt.Errorf("%s@%s:%s: %w", home.FullName(), branchFlag, p, err)
		}
	}
	var other []byte
	var otherLabel string
	if diffFile != "" {
		objs, err := readDefinitions([]string{diffFile})
		if err != nil {
			return err
		}
		obj := pickDefinition(objs, kind, name)
		if obj == nil {
			return fmt.Errorf("%s holds no %s %s", diffFile, kind, name)
		}
		otherLabel = diffFile
		if other, err = prepared(home, obj); err != nil {
			return err
		}
	} else {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		live, err := c.dc.Resource(definitionGVR(kind)).Namespace(ns).Get(cx, name, metav1.GetOptions{})
		if err != nil {
			return kubeErr(err, strings.ToLower(kind), ns, name)
		}
		otherLabel = "cluster " + ns + "/" + name
		if other, err = prepared(home, live.Object); err != nil {
			return err
		}
	}
	out := unifiedDiff(home.FullName()+"@"+branchFlag+":"+p, otherLabel, string(gitSide), string(other))
	if out == "" {
		say("%s %s is the same in Git and in %s.", helpers.IconReady, name, otherLabel)
		return nil
	}
	_, _ = fmt.Fprint(stdout, out)
	// diff(1)'s convention; the difference is already printed.
	cmd.SilenceErrors = true
	return helpers.ExitCode(1, nil)
}

// definitionGVR is where a kind lives in the cluster.
func definitionGVR(kind string) schema.GroupVersionResource {
	switch kind {
	case "CronWorkflow":
		return workflows.CronWorkflowGVR
	case "WorkflowEventBinding":
		return workflows.WorkflowEventBindingGVR
	case "DurableWorkflow":
		return durable.GVRDurableWorkflow
	}
	return workflows.WorkflowTemplateGVR
}

func pickDefinition(objs []map[string]any, kind, name string) map[string]any {
	for _, o := range objs {
		m, _ := o["metadata"].(map[string]any)
		if o["kind"] == kind && m["name"] == name {
			return o
		}
	}
	return nil
}

// prepared is an object as publish would commit it.
func prepared(home workflows.Home, obj map[string]any) ([]byte, error) {
	d, err := workflows.PrepareDefinition(home, obj)
	if err != nil {
		return nil, err
	}
	return d.Content, nil
}

// normaliseDefinition re-prints a committed file the way publish prints one,
// so formatting and key order never show as a difference.
func normaliseDefinition(home workflows.Home, b []byte) ([]byte, error) {
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if d, err := workflows.PrepareDefinition(home, m); err == nil {
		return d.Content, nil
	}
	return yaml.Marshal(m)
}

// unifiedDiff is a line diff of a and b with three lines of context, or "" when
// they are equal. Definitions are a few hundred lines, so the quadratic
// longest-common-subsequence table is cheap.
func unifiedDiff(aName, bName, a, b string) string {
	if a == b {
		return ""
	}
	al, bl := splitLines(a), splitLines(b)
	n, m := len(al), len(bl)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if al[i] == bl[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type op struct {
		kind byte // ' ', '-', '+'
		text string
	}
	var ops []op
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && al[i] == bl[j]:
			ops = append(ops, op{' ', al[i]})
			i++
			j++
		case i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]):
			// A removal before the insertion that replaces it: the order
			// every reader of a unified diff expects.
			ops = append(ops, op{'-', al[i]})
			i++
		default:
			ops = append(ops, op{'+', bl[j]})
			j++
		}
	}
	const ctxLines = 3
	keep := make([]bool, len(ops))
	for k, o := range ops {
		if o.kind != ' ' {
			for d := k - ctxLines; d <= k+ctxLines; d++ {
				if d >= 0 && d < len(ops) {
					keep[d] = true
				}
			}
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", aName, bName)
	gap := false
	for k, o := range ops {
		if !keep[k] {
			gap = true
			continue
		}
		if gap || k == 0 {
			sb.WriteString("@@\n")
			gap = false
		}
		sb.WriteByte(o.kind)
		sb.WriteString(o.text)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}
