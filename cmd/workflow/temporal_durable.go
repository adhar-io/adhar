/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

// `adhar workflow durable` (§8.10): the DurableWorkflow definitions of a
// namespace, lint, and Convert between the engines (§7.2). Definitions are
// published through Git like WorkflowTemplates (`template publish`); there is
// no write path here.

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows/durable"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

var durableCmd = &cobra.Command{
	Use:   "durable",
	Short: "Durable workflow definitions (DurableWorkflow): list, get, lint, convert",
	Long: `DurableWorkflow documents are the canvas definitions the durable engine
(Temporal) runs. They live in Git, like WorkflowTemplates, and Argo CD applies
them; run one with "adhar workflow submit --from durable/NAME".`,
}

var durableListCmd = &cobra.Command{
	Use:     "list [-n NS]",
	Aliases: []string{"ls"},
	Short:   "DurableWorkflows of a namespace, with their spec hash and schedules",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		l, err := c.dc.Resource(durable.GVRDurableWorkflow).Namespace(ns).List(ctx(cmd), metav1.ListOptions{})
		if err != nil {
			return kubeErr(err, "durableworkflows", ns, "")
		}
		sort.Slice(l.Items, func(i, j int) bool { return l.Items[i].GetName() < l.Items[j].GetName() })
		if machineReadable() {
			return printMachine(l.Items)
		}
		if len(l.Items) == 0 {
			say("%s", helpers.MutedStyle.Render("No DurableWorkflows in "+ns+"."))
			return nil
		}
		t := helpers.NewTable("NAME", "SPEC-HASH", "SCHEDULES", "AGE")
		for _, u := range l.Items {
			spec, _ := u.Object["spec"].(map[string]any)
			hash, err := durable.SpecHash(spec)
			if err != nil {
				hash = "-"
			}
			var scheds []string
			raw, _ := spec["schedules"].([]any)
			for _, e := range raw {
				if m, ok := e.(map[string]any); ok {
					scheds = append(scheds, fmt.Sprint(m["name"]))
				}
			}
			t.Row(u.GetName(), shortHash(hash), dash(strings.Join(scheds, ",")), since(u.GetCreationTimestamp().Time))
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
		return nil
	},
}

func shortHash(h string) string {
	if len(h) > len("sha256:")+12 {
		return h[:len("sha256:")+12]
	}
	return h
}

var durableGetCmd = &cobra.Command{
	Use:   "get NAME [-n NS] [-o yaml|json]",
	Short: "One DurableWorkflow, as stored",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := connect(cmd)
		if err != nil {
			return err
		}
		ns := c.namespaceOf()
		u, err := c.dc.Resource(durable.GVRDurableWorkflow).Namespace(ns).Get(ctx(cmd), args[0], metav1.GetOptions{})
		if err != nil {
			return kubeErr(err, "durableworkflow", ns, args[0])
		}
		if outputFlag == "table" {
			outputFlag = "yaml"
		}
		return printMachine(u.Object)
	},
}

// durableLintCmd is the top-level lint under the durable noun (§8.10 lists
// both spellings); it is the same command.
var durableLintCmd = &cobra.Command{
	Use:   "lint -f FILE",
	Short: "Validate a DurableWorkflow exactly as the interpreter will at start",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return lintCmd.RunE(cmd, args)
	},
}

var (
	convertFile string
	convertTo   string
)

var durableConvertCmd = &cobra.Command{
	Use:   "convert -f FILE --to argo|temporal",
	Short: "Convert a WorkflowTemplate to a DurableWorkflow, or back (§7.2)",
	Long: `convert rewrites a definition for the other engine. The two share their
vocabulary, so the common subset converts unchanged; everything else is
reported rather than dropped:

  refused  a field the target engine cannot honour ("Argo only" / "Temporal
           only"); nothing is written and the exit code is 1
  note     a field borrowed with a stated difference (outputs.result is the
           last 3 KiB of stdout; a retry limit expression is resolved once at
           start); the document is written
  invalid  the converted DurableWorkflow would be refused by the interpreter as
           it is (typically resources.requests, which Argo does not require);
           the document is written so you can finish it, and the exit code is 1

The document goes to stdout; the report to stderr.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		b, err := os.ReadFile(convertFile)
		if err != nil {
			return err
		}
		var doc map[string]any
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("%s: %w", convertFile, err)
		}
		kind, _ := doc["kind"].(string)
		spec, ok := doc["spec"].(map[string]any)
		if !ok {
			return fmt.Errorf("%s has no spec", convertFile)
		}
		var out map[string]any
		var rep durable.ConvertReport
		switch convertTo {
		case engineTemporal:
			if kind != "WorkflowTemplate" && kind != "ClusterWorkflowTemplate" {
				return fmt.Errorf("--to temporal converts a WorkflowTemplate, not a %s", dash(kind))
			}
			s, r, err := durable.ArgoToDurable(spec)
			if err != nil {
				return err
			}
			out, rep = envelope(doc, durable.Group+"/v1alpha1", "DurableWorkflow", s), r
		case engineArgo:
			if kind != "DurableWorkflow" {
				return fmt.Errorf("--to argo converts a DurableWorkflow, not a %s", dash(kind))
			}
			s, r, err := durable.DurableToArgo(spec)
			if err != nil {
				return err
			}
			out, rep = envelope(doc, "argoproj.io/v1alpha1", "WorkflowTemplate", s), r
		default:
			return errors.New("--to is argo or temporal")
		}
		report := func(label string, ds []durable.Diagnostic) {
			for _, d := range ds {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%-8s %s: %s\n", label, d.Path, d.Message)
			}
		}
		report("refused", rep.Refused)
		report("note", rep.Notes)
		report("invalid", rep.Invalid)
		if len(rep.Refused) > 0 {
			cmd.SilenceUsage = true
			return helpers.ExitCode(1, fmt.Errorf("not converted: %d field(s) the %s engine cannot honour", len(rep.Refused), convertTo))
		}
		if outputFlag == "table" {
			outputFlag = "yaml"
		}
		if err := printMachine(out); err != nil {
			return err
		}
		if len(rep.Invalid) > 0 {
			cmd.SilenceUsage = true
			return helpers.ExitCode(1, fmt.Errorf("converted, but the interpreter would refuse it as it is: %d error(s) to fix", len(rep.Invalid)))
		}
		return nil
	},
}

// envelope keeps the document's name, namespace, labels and annotations —
// nothing the API server wrote.
func envelope(doc map[string]any, apiVersion, kind string, spec map[string]any) map[string]any {
	md := map[string]any{}
	if old, ok := doc["metadata"].(map[string]any); ok {
		for _, k := range []string{"name", "namespace", "labels", "annotations"} {
			if v, ok := old[k]; ok {
				md[k] = v
			}
		}
	}
	return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": md, "spec": spec}
}

func init() {
	durableLintCmd.Flags().StringVarP(&lintFile, "file", "f", "", "DurableWorkflow YAML")
	_ = durableLintCmd.MarkFlagRequired("file")
	durableConvertCmd.Flags().StringVarP(&convertFile, "file", "f", "", "WorkflowTemplate or DurableWorkflow YAML")
	durableConvertCmd.Flags().StringVar(&convertTo, "to", "", "argo or temporal")
	_ = durableConvertCmd.MarkFlagRequired("file")
	_ = durableConvertCmd.MarkFlagRequired("to")
	durableCmd.AddCommand(durableListCmd, durableGetCmd, durableLintCmd, durableConvertCmd)
	WorkflowCmd.AddCommand(durableCmd)
}
