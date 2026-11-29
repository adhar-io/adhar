package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// `adhar workflow` (design 0026 §9, D-21) is a Develop command beside `batch`:
// registered on the root, in that group, under its alias `wf`, with the W1
// verbs (W1-4).
func TestWorkflowIsRegisteredUnderDevelopWithItsVerbs(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.Name() != "workflow" {
			continue
		}
		if c.GroupID != GroupDevelop {
			t.Errorf("adhar workflow is in group %q, want %q", c.GroupID, GroupDevelop)
		}
		if !c.HasAlias("wf") {
			t.Error("adhar workflow lacks its alias wf")
		}
		have := map[string]bool{}
		for _, sub := range c.Commands() {
			have[sub.Name()] = true
		}
		for _, want := range []string{"list", "get", "watch", "submit", "logs", "stop", "suspend", "resume", "terminate",
			"retry", "resubmit", "approve", "reject", "delete", "archive", "cron"} {
			if !have[want] {
				t.Errorf("adhar workflow lacks the verb %q", want)
			}
		}
		return
	}
	t.Fatal("adhar workflow is not registered on the root command")
}

// `adhar pipeline template` points at `adhar workflow` for one release.
// Cobra prints a Deprecated notice only for the command that RUNS, so every
// runnable command under it carries the notice, not just the parent — or
// `adhar pipeline template list`, the one that does something, says nothing.
func TestPipelineTemplateIsDeprecatedTowardWorkflow(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.Name() != "pipeline" {
			continue
		}
		for _, sub := range c.Commands() {
			if sub.Name() != "template" {
				continue
			}
			var check func(*cobra.Command)
			check = func(cmd *cobra.Command) {
				if cmd.Runnable() && !strings.Contains(cmd.Deprecated, "adhar workflow") {
					t.Errorf("%s runs without the deprecation toward adhar workflow: %q", cmd.CommandPath(), cmd.Deprecated)
				}
				for _, s := range cmd.Commands() {
					check(s)
				}
			}
			check(sub)
			if list, _, err := sub.Find([]string{"list"}); err != nil || list == sub {
				t.Fatalf("adhar pipeline template list not found: %v", err)
			}
			return
		}
	}
	t.Fatal("adhar pipeline template not found")
}
