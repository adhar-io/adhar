/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

var (
	publishFiles  []string
	publishCommit bool
	publishTitle  string
	publishDesc   string
	publishDryRun bool
)

var templatePublishCmd = &cobra.Command{
	Use:   "publish -f FILE --home app:ORG/REPO|project:NAME",
	Short: "Publish workflow definitions to their home in Git (a pull request, as you)",
	Long: `Commits WorkflowTemplates, CronWorkflows, WorkflowEventBindings and
DurableWorkflows from FILE(s) into their home and, by default, opens a pull
request for review — authored by you, through your own Gitea token.

Each object lands at a fixed path, one file per object:
  <dir>/<name>.yaml            WorkflowTemplate
  <dir>/<name>.cron.yaml       CronWorkflow
  <dir>/<name>.trigger.yaml    WorkflowEventBinding
  <dir>/<name>.durable.yaml    DurableWorkflow
where <dir> is deploy/base/workflows (app) or automation/workflows (project).
An app home's deploy/base/workflows/kustomization.yaml lists every file, and the
first publish adds "workflows" to deploy/base/kustomization.yaml.

What is committed: the object without its namespace, status, cluster metadata
or draft markers, stamped with adhar.io/source (repo@path) and adhar.io/spec-hash.
An object identical to the one already in Git is skipped, so re-publishing an
unchanged template creates no commit and no pull request.

--commit pushes straight to the base branch instead of opening a pull request;
Gitea refuses it unless you may push there.`,
	Args: cobra.NoArgs,
	RunE: runTemplatePublish,
}

func init() {
	f := templatePublishCmd.Flags()
	f.StringArrayVarP(&publishFiles, "filename", "f", nil, "File with the definition(s) to publish ('-' reads stdin); repeatable")
	f.BoolVar(&publishCommit, "commit", false, "Commit to the base branch instead of opening a pull request")
	f.StringVar(&publishTitle, "title", "", "Pull request title / commit subject (default: names what is published)")
	f.StringVar(&publishDesc, "description", "", "Pull request description")
	f.BoolVar(&publishDryRun, "dry-run", false, "Show what would be committed, and commit nothing")
	_ = templatePublishCmd.MarkFlagRequired("filename")
}

// stdin is what `-f -` reads, replaceable by tests.
var stdin io.Reader = os.Stdin

// publishPlan is what a publish would write.
type publishPlan struct {
	Home      string        `json:"home"`
	Branch    string        `json:"branch"`
	Files     []plannedFile `json:"files"`
	Unchanged []string      `json:"unchanged,omitempty"`
	Warnings  []string      `json:"warnings,omitempty"`
}

type plannedFile struct {
	Path     string `json:"path"`
	Action   string `json:"action"` // create | update
	Kind     string `json:"kind,omitempty"`
	Name     string `json:"name,omitempty"`
	SpecHash string `json:"specHash,omitempty"`
	content  []byte
	sha      string
}

// publishResult is what was done.
type publishResult struct {
	publishPlan
	Mode   string `json:"mode"` // pr | commit | none
	Commit string `json:"commit,omitempty"`
	PR     *gitPR `json:"pullRequest,omitempty"`
}

func runTemplatePublish(cmd *cobra.Command, _ []string) error {
	if err := checkOutput(); err != nil {
		return err
	}
	cx := ctx(cmd)
	home, err := workflows.ParseHome(homeFlag)
	if err != nil {
		return err
	}
	objs, err := readDefinitions(publishFiles)
	if err != nil {
		return err
	}
	home, err = resolveHome(cx, cmd, home)
	if err != nil {
		return err
	}
	g, err := connectGit(cmd)
	if err != nil {
		return err
	}
	plan, err := planPublish(cx, g, home, branchFlag, objs)
	if err != nil {
		return err
	}
	res := publishResult{publishPlan: *plan, Mode: "none"}
	if publishDryRun || len(plan.Files) == 0 {
		return reportPublish(res, publishDryRun)
	}
	if _, err := g.Me(cx); err != nil {
		return err
	}
	msg, body := publishMessage(plan)
	changes := make([]gitChange, 0, len(plan.Files))
	for _, f := range plan.Files {
		changes = append(changes, gitChange{Path: f.Path, Content: f.content, SHA: f.sha})
	}
	if publishCommit {
		sha, err := g.Commit(cx, home.Owner, home.Repo, branchFlag, "", msg, changes)
		if err != nil {
			return err
		}
		res.Mode, res.Commit = "commit", sha
		return reportPublish(res, false)
	}
	head := publishBranch(plan)
	exists, err := g.BranchExists(cx, home.Owner, home.Repo, head)
	if err != nil {
		return err
	}
	if exists {
		// The same change, published again while its pull request is open:
		// point at that one instead of opening a second.
		prs, _ := g.OpenPRs(cx, home.Owner, home.Repo)
		for i := range prs {
			if prs[i].Head == head {
				res.Mode, res.PR = "pr", &prs[i]
				return reportPublish(res, false)
			}
		}
		return fmt.Errorf("branch %s already exists in %s with no open pull request; delete it, or publish with different content", head, home.FullName())
	}
	sha, err := g.Commit(cx, home.Owner, home.Repo, branchFlag, head, msg, changes)
	if err != nil {
		return err
	}
	pr, err := g.OpenPR(cx, home.Owner, home.Repo, head, branchFlag, msg, body)
	if err != nil {
		return fmt.Errorf("%w (the commit %s is on branch %s)", err, short(sha), head)
	}
	res.Mode, res.Commit, res.PR = "pr", sha, pr
	return reportPublish(res, false)
}

// readDefinitions reads every YAML document of every file.
func readDefinitions(files []string) ([]map[string]any, error) {
	var out []map[string]any
	for _, f := range files {
		var r io.Reader
		if f == "-" {
			r = stdin
		} else {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			r = bytes.NewReader(b)
		}
		dec := utilyaml.NewYAMLOrJSONDecoder(r, 4096)
		for {
			var m map[string]any
			if err := dec.Decode(&m); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			if len(m) == 0 {
				continue
			}
			// A List (kubectl get -o yaml) carries its objects in items.
			if items, ok := m["items"].([]any); ok && strings.HasSuffix(fmt.Sprint(m["kind"]), "List") {
				for _, it := range items {
					if im, ok := it.(map[string]any); ok {
						out = append(out, im)
					}
				}
				continue
			}
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no objects in the given file(s)")
	}
	return out, nil
}

// planPublish decides every file the publish writes, reading what is in Git.
func planPublish(cx context.Context, g gitHost, home workflows.Home, branch string, objs []map[string]any) (*publishPlan, error) {
	plan := &publishPlan{Home: home.String(), Branch: branch}
	seen := map[string]bool{}
	var files []string
	for _, o := range objs {
		d, err := workflows.PrepareDefinition(home, o)
		if err != nil {
			return nil, err
		}
		if !workflows.AllowedPublishPath(home, d.Path) {
			return nil, fmt.Errorf("refusing to write %s in %s", d.Path, home)
		}
		if seen[d.Path] {
			return nil, fmt.Errorf("%s %s appears twice in the input", d.Kind, d.Name)
		}
		seen[d.Path] = true
		plan.Warnings = append(plan.Warnings, d.Warnings...)
		cur, err := g.File(cx, home.Owner, home.Repo, branch, d.Path)
		if err != nil {
			return nil, err
		}
		files = append(files, path.Base(d.Path))
		pf := plannedFile{Path: d.Path, Action: "create", Kind: d.Kind, Name: d.Name, SpecHash: d.SpecHash, content: d.Content}
		if cur != nil {
			if workflows.SameDefinition(cur.Content, d.Content) {
				plan.Unchanged = append(plan.Unchanged, d.Path)
				continue
			}
			pf.Action, pf.sha = "update", cur.SHA
		}
		plan.Files = append(plan.Files, pf)
	}
	if home.Kind != workflows.HomeApp {
		return plan, nil
	}
	// An app home lists its files in deploy/base/workflows/kustomization.yaml,
	// which deploy/base/kustomization.yaml includes once.
	dir := workflows.HomeDir(home)
	for _, k := range []struct{ path, entry string }{
		{dir + "/kustomization.yaml", ""},
		{"deploy/base/kustomization.yaml", "workflows"},
	} {
		cur, err := g.File(cx, home.Owner, home.Repo, branch, k.path)
		if err != nil {
			return nil, err
		}
		var existing []byte
		var sha string
		if cur != nil {
			existing, sha = cur.Content, cur.SHA
		} else if k.entry != "" {
			return nil, fmt.Errorf("%s has no %s on %s, so nothing would deploy deploy/base/workflows; an application repository keeps its manifests under deploy/base (the golden-path templates do)", home.FullName(), k.path, branch)
		}
		add := files
		if k.entry != "" {
			add = []string{k.entry}
		}
		b, changed, err := workflows.EnsureKustomizationResources(existing, add...)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k.path, err)
		}
		if !changed {
			continue
		}
		if len(plan.Files) == 0 && k.entry == "" {
			// Every definition is unchanged but one is missing from the
			// kustomization: that IS a change (it was never deployed).
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s did not list every published file", k.path))
		}
		action := "update"
		if cur == nil {
			action = "create"
		}
		plan.Files = append(plan.Files, plannedFile{Path: k.path, Action: action, content: b, sha: sha})
	}
	return plan, nil
}

// publishBranch is a branch named by what it carries: publishing the same
// change twice finds the first pull request instead of opening another.
func publishBranch(plan *publishPlan) string {
	h := sha256.New()
	var names []string
	for _, f := range plan.Files {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		h.Write(f.content)
		h.Write([]byte{0})
		if f.Name != "" {
			names = append(names, f.Name)
		}
	}
	sort.Strings(names)
	first := "definitions"
	if len(names) > 0 {
		first = names[0]
	}
	if len(first) > 40 {
		first = first[:40]
	}
	return "adhar/publish/" + strings.TrimSuffix(first, "-") + "-" + hex.EncodeToString(h.Sum(nil))[:8]
}

func publishMessage(plan *publishPlan) (string, string) {
	var names []string
	for _, f := range plan.Files {
		if f.Name != "" {
			names = append(names, strings.ToLower(f.Kind)+" "+f.Name)
		}
	}
	title := publishTitle
	if title == "" {
		title = "workflows: publish " + strings.Join(names, ", ")
		if len(names) == 0 {
			title = "workflows: list published definitions"
		}
	}
	var b strings.Builder
	if publishDesc != "" {
		b.WriteString(publishDesc + "\n\n")
	}
	b.WriteString("Published with `adhar workflow template publish`.\n\n")
	for _, f := range plan.Files {
		fmt.Fprintf(&b, "- %s `%s`", f.Action, f.Path)
		if f.SpecHash != "" {
			fmt.Fprintf(&b, " (spec %s)", f.SpecHash)
		}
		b.WriteString("\n")
	}
	return title, b.String()
}

func reportPublish(res publishResult, dry bool) error {
	if machineReadable() {
		return printMachine(res)
	}
	for _, w := range res.Warnings {
		say("%s %s", helpers.IconDegraded, w)
	}
	for _, u := range res.Unchanged {
		say("%s %s is already in Git as published", helpers.MutedStyle.Render("="), u)
	}
	if len(res.Files) == 0 {
		say("Nothing to publish: %s already holds every definition as given. No commit was made.", res.Home)
		return nil
	}
	for _, f := range res.Files {
		say("%s %s %s", map[string]string{"create": "+", "update": "~"}[f.Action], f.Action, f.Path)
	}
	switch {
	case dry:
		say("%s", helpers.MutedStyle.Render("Dry run: nothing was committed."))
	case res.Mode == "commit":
		say("%s Committed %s to %s of %s.", helpers.IconReady, short(res.Commit), res.Branch, res.Home)
	case res.PR != nil:
		say("%s Pull request #%d: %s", helpers.IconReady, res.PR.Number, res.PR.URL)
	}
	return nil
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
