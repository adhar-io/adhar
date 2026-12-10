/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

// fakeGit is a Gitea that records what a publish did.
type fakeGit struct {
	files    map[string]*gitFile // "<owner>/<repo>@<ref>:<path>"
	branches map[string]bool     // "<owner>/<repo>:<branch>"
	commits  []fakeCommit
	prs      []gitPR
	prFiles  map[int64][]string
	history  []gitCommit
}

type fakeCommit struct {
	repo, base, newBranch, message string
	files                          []gitChange
}

func newFakeGit() *fakeGit {
	return &fakeGit{files: map[string]*gitFile{}, branches: map[string]bool{}, prFiles: map[int64][]string{}}
}

func (f *fakeGit) put(repo, ref, path, content string) {
	f.files[repo+"@"+ref+":"+path] = &gitFile{Content: []byte(content), SHA: "sha-" + path}
}

func (f *fakeGit) Me(context.Context) (string, error) { return "alice", nil }
func (f *fakeGit) File(_ context.Context, owner, repo, ref, path string) (*gitFile, error) {
	return f.files[owner+"/"+repo+"@"+ref+":"+path], nil
}
func (f *fakeGit) BranchExists(_ context.Context, owner, repo, branch string) (bool, error) {
	return f.branches[owner+"/"+repo+":"+branch], nil
}
func (f *fakeGit) Commit(_ context.Context, owner, repo, base, newBranch, message string, files []gitChange) (string, error) {
	f.commits = append(f.commits, fakeCommit{owner + "/" + repo, base, newBranch, message, files})
	if newBranch != "" {
		f.branches[owner+"/"+repo+":"+newBranch] = true
	}
	return fmt.Sprintf("c0ffee%04d", len(f.commits)), nil
}
func (f *fakeGit) OpenPR(_ context.Context, owner, repo, head, base, title, body string) (*gitPR, error) {
	pr := gitPR{Number: int64(len(f.prs) + 1), Title: title, Author: "alice", Head: head, URL: fmt.Sprintf("https://gitea/%s/%s/pulls/%d", owner, repo, len(f.prs)+1)}
	f.prs = append(f.prs, pr)
	return &pr, nil
}
func (f *fakeGit) OpenPRs(context.Context, string, string) ([]gitPR, error) { return f.prs, nil }
func (f *fakeGit) PRFiles(_ context.Context, _, _ string, n int64) ([]string, error) {
	return f.prFiles[n], nil
}
func (f *fakeGit) History(_ context.Context, _, _, _, _ string, _ int) ([]gitCommit, error) {
	return f.history, nil
}

const publishWT = `apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: ledger-check
  namespace: shop-dev
spec:
  entrypoint: main
  templates:
    - name: main
      container: {image: docker.io/library/busybox:1.36}
---
apiVersion: argoproj.io/v1alpha1
kind: CronWorkflow
metadata: {name: ledger-check}
spec:
  schedules: ["0 2 * * *"]
  workflowSpec:
    workflowTemplateRef: {name: ledger-check}
`

func gitHarness(t *testing.T, g *fakeGit) (*harness, string) {
	t.Helper()
	h := newHarness(t, "oidc:alice@example.com", nil)
	prev := connectGit
	connectGit = func(*cobra.Command) (gitHost, error) { return g, nil }
	t.Cleanup(func() { connectGit = prev; resetTemplateFlags() })
	f := filepath.Join(t.TempDir(), "defs.yaml")
	if err := os.WriteFile(f, []byte(publishWT), 0o600); err != nil {
		t.Fatal(err)
	}
	return h, f
}

func resetTemplateFlags() {
	homeFlag, kindFlag, branchFlag, giteaURLFlag, giteaTokenFlg = "", "template", "main", "", ""
	publishFiles, publishCommit, publishTitle, publishDesc, publishDryRun = nil, false, "", "", false
	historyLimit, diffFile = 20, ""
}

func execTemplate(t *testing.T, h *harness, args ...string) error {
	t.Helper()
	resetTemplateFlags()
	return h.execute(t, args...)
}

func TestPublishOpensAPullRequestIntoTheAppHome(t *testing.T) {
	g := newFakeGit()
	g.put("acme/ledger", "main", "deploy/base/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - deployment.yaml\n")
	h, f := gitHarness(t, g)
	if err := execTemplate(t, h, "template", "publish", "-f", f, "--home", "app:acme/ledger"); err != nil {
		t.Fatalf("publish: %v\n%s", err, h.out)
	}
	if len(g.commits) != 1 || len(g.prs) != 1 {
		t.Fatalf("commits %d, pull requests %d; want one commit on a new branch and one pull request", len(g.commits), len(g.prs))
	}
	c := g.commits[0]
	if c.base != "main" || !strings.HasPrefix(c.newBranch, "adhar/publish/ledger-check-") || g.prs[0].Head != c.newBranch {
		t.Errorf("commit base %q branch %q, PR head %q; want a fresh adhar/publish/ branch off main, and the PR from it", c.base, c.newBranch, g.prs[0].Head)
	}
	got := map[string]gitChange{}
	for _, fc := range c.files {
		got[fc.Path] = fc
	}
	for _, p := range []string{"deploy/base/workflows/ledger-check.yaml", "deploy/base/workflows/ledger-check.cron.yaml", "deploy/base/workflows/kustomization.yaml", "deploy/base/kustomization.yaml"} {
		if _, ok := got[p]; !ok {
			t.Errorf("the publish did not write %s (wrote %v)", p, keysOf(got))
		}
	}
	if len(got) != 4 {
		t.Errorf("the publish wrote %v; want exactly the two definitions and the two kustomizations", keysOf(got))
	}
	var wk map[string]any
	_ = yaml.Unmarshal(got["deploy/base/workflows/kustomization.yaml"].Content, &wk)
	if fmt.Sprint(wk["resources"]) != "[ledger-check.yaml ledger-check.cron.yaml]" {
		t.Errorf("workflows kustomization resources = %v", wk["resources"])
	}
	var bk map[string]any
	_ = yaml.Unmarshal(got["deploy/base/kustomization.yaml"].Content, &bk)
	if fmt.Sprint(bk["resources"]) != "[deployment.yaml workflows]" || got["deploy/base/kustomization.yaml"].SHA == "" {
		t.Errorf("base kustomization = %v (sha %q); want workflows appended as an UPDATE of the existing file", bk["resources"], got["deploy/base/kustomization.yaml"].SHA)
	}
	var wt map[string]any
	_ = yaml.Unmarshal(got["deploy/base/workflows/ledger-check.yaml"].Content, &wt)
	if ns := dig2(wt, "metadata", "namespace"); ns != nil {
		t.Errorf("the committed template keeps namespace %v; an app's template must reach every environment", ns)
	}
	if !strings.Contains(h.out.String(), "Pull request #1") {
		t.Errorf("output does not name the pull request:\n%s", h.out)
	}
}

func TestRepublishingAnUnchangedDefinitionCommitsNothing(t *testing.T) {
	g := newFakeGit()
	h, f := gitHarness(t, g)
	// What the first publish committed into a project home.
	home := workflows.Home{Kind: workflows.HomeProject, Owner: "acme", Repo: "shop", Project: "shop"}
	objs, err := readDefinitions([]string{f})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		d, err := workflows.PrepareDefinition(home, o)
		if err != nil {
			t.Fatal(err)
		}
		// Re-formatted by a person in between: still the same definition.
		var m map[string]any
		_ = yaml.Unmarshal(d.Content, &m)
		j, _ := json.Marshal(m)
		g.put("acme/shop", "main", d.Path, string(j))
	}
	if err := execTemplate(t, h, "template", "publish", "-f", f, "--home", "project:acme/shop"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if len(g.commits) != 0 || len(g.prs) != 0 {
		t.Errorf("re-publishing unchanged definitions made %d commit(s) and %d pull request(s); W3 acceptance 4 wants none", len(g.commits), len(g.prs))
	}
	if !strings.Contains(h.out.String(), "Nothing to publish") {
		t.Errorf("output does not say nothing was published:\n%s", h.out)
	}
}

func TestPublishingTheSameChangeTwiceFindsTheOpenPullRequest(t *testing.T) {
	g := newFakeGit()
	h, f := gitHarness(t, g)
	for i := 0; i < 2; i++ {
		if err := execTemplate(t, h, "template", "publish", "-f", f, "--home", "project:acme/shop"); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	if len(g.prs) != 1 || len(g.commits) != 1 {
		t.Errorf("two publishes of one change opened %d pull requests with %d commits; want the second to find the first", len(g.prs), len(g.commits))
	}
	// A project home has no kustomization: Argo CD reads the directory.
	for _, fc := range g.commits[0].files {
		if !strings.HasPrefix(fc.Path, "automation/workflows/") || strings.Contains(fc.Path, "kustomization") {
			t.Errorf("a project publish wrote %s", fc.Path)
		}
	}
}

func TestPublishCommitModeWritesTheBaseBranch(t *testing.T) {
	g := newFakeGit()
	h, f := gitHarness(t, g)
	if err := execTemplate(t, h, "template", "publish", "-f", f, "--home", "project:acme/shop", "--commit", "--branch", "trunk"); err != nil {
		t.Fatal(err)
	}
	if len(g.commits) != 1 || g.commits[0].newBranch != "" || g.commits[0].base != "trunk" || len(g.prs) != 0 {
		t.Errorf("--commit made %+v and %d PRs; want one commit straight onto trunk", g.commits, len(g.prs))
	}
}

func TestPublishDryRunAndMissingBaseKustomization(t *testing.T) {
	g := newFakeGit()
	h, f := gitHarness(t, g)
	if err := execTemplate(t, h, "template", "publish", "-f", f, "--home", "project:acme/shop", "--dry-run"); err != nil {
		t.Fatal(err)
	}
	if len(g.commits) != 0 {
		t.Error("--dry-run committed")
	}
	err := execTemplate(t, h, "template", "publish", "-f", f, "--home", "app:acme/ledger")
	if err == nil || !strings.Contains(err.Error(), "deploy/base/kustomization.yaml") {
		t.Errorf("an app repository with no deploy/base/kustomization.yaml was published into (%v); nothing would ever deploy it", err)
	}
}

func TestPublishWithoutAGiteaTokenSaysHowToGetOne(t *testing.T) {
	h := newHarness(t, "oidc:alice@example.com", nil)
	t.Setenv("ADHAR_GITEA_TOKEN", "")
	t.Setenv("GITEA_TOKEN", "")
	f := filepath.Join(t.TempDir(), "d.yaml")
	_ = os.WriteFile(f, []byte(publishWT), 0o600)
	err := execTemplate(t, h, "template", "publish", "-f", f, "--home", "project:acme/shop")
	if err == nil || !strings.Contains(err.Error(), "write:repository") {
		t.Errorf("publish with no Gitea token: %v; it must say it writes as you and how to make a token", err)
	}
}

func TestHistoryListsCommitsAndOnlyThePullRequestsTouchingTheFile(t *testing.T) {
	g := newFakeGit()
	g.history = []gitCommit{{SHA: "abcdef1234567", Author: "Alice", Message: "workflows: publish ledger-check"}}
	g.prs = []gitPR{{Number: 4, Title: "touches it", Head: "adhar/publish/x"}, {Number: 5, Title: "does not", Head: "feature"}}
	g.prFiles[4] = []string{"deploy/base/workflows/ledger-check.cron.yaml"}
	g.prFiles[5] = []string{"src/main.go"}
	h, _ := gitHarness(t, g)
	if err := execTemplate(t, h, "template", "history", "ledger-check", "--kind", "cron", "--home", "app:acme/ledger", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	var v historyView
	if err := json.Unmarshal(h.out.Bytes(), &v); err != nil {
		t.Fatalf("%v\n%s", err, h.out)
	}
	if v.Path != "deploy/base/workflows/ledger-check.cron.yaml" || len(v.Commits) != 1 || len(v.Open) != 1 || v.Open[0].Number != 4 {
		t.Errorf("history = %+v; want the cron's path, its commit and only PR #4", v)
	}
}

func TestDiffComparesGitWithAFileAndExitsOneWhenTheyDiffer(t *testing.T) {
	g := newFakeGit()
	h, f := gitHarness(t, g)
	home := workflows.Home{Kind: workflows.HomeApp, Owner: "acme", Repo: "ledger"}
	objs, _ := readDefinitions([]string{f})
	d, _ := workflows.PrepareDefinition(home, objs[0])
	g.put("acme/ledger", "main", d.Path, string(d.Content))
	if err := execTemplate(t, h, "template", "diff", "ledger-check", "--home", "app:acme/ledger", "--file", f); err != nil {
		t.Fatalf("diff of identical definitions: %v\n%s", err, h.out)
	}
	changed := filepath.Join(t.TempDir(), "changed.yaml")
	_ = os.WriteFile(changed, []byte(strings.Replace(publishWT, "busybox:1.36", "busybox:1.37", 1)), 0o600)
	err := execTemplate(t, h, "template", "diff", "ledger-check", "--home", "app:acme/ledger", "--file", changed)
	if code, ok := helpers.ExitCodeOf(err); !ok || code != 1 {
		t.Errorf("diff of different definitions returned %v; want exit 1", err)
	}
	out := h.out.String()
	if !strings.Contains(out, "-") || !strings.Contains(out, "busybox:1.37") || !strings.Contains(out, "busybox:1.36") {
		t.Errorf("diff output does not show the change:\n%s", out)
	}
}

func TestUnifiedDiffShowsOnlyTheChangeWithContext(t *testing.T) {
	a := strings.Join([]string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}, "\n")
	b := strings.Join([]string{"1", "2", "3", "4", "5", "six", "7", "8", "9", "10"}, "\n")
	out := unifiedDiff("a", "b", a, b)
	if !strings.Contains(out, "-6\n+six\n") || strings.Contains(out, " 1\n") || !strings.Contains(out, " 3\n") {
		t.Errorf("unifiedDiff = \n%s", out)
	}
	if unifiedDiff("a", "b", a, a) != "" {
		t.Error("equal inputs produced a diff")
	}
}

func keysOf(m map[string]gitChange) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func dig2(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}
