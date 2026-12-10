/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

// `adhar workflow template` — workflow definitions in Git (design 0026 §4.5,
// §9; W3). Templates, schedules and triggers reach test and prod only through
// Git (Kyverno #6), so publishing one is a commit into its HOME — a pull
// request by default — made AS YOU through Gitea with your own token: the pull
// request is authored by you, and Gitea decides what you may push exactly as it
// would for a `git push`. The CLI holds no platform credential for this.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"adhar-io/adhar/platform/utils"
	"adhar-io/adhar/platform/workflows"

	"code.gitea.io/sdk/gitea"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	homeFlag      string
	kindFlag      string
	branchFlag    string
	giteaURLFlag  string
	giteaTokenFlg string
)

var templateCmd = &cobra.Command{
	Use:     "template",
	Aliases: []string{"templates", "tpl"},
	Short:   "Publish workflow definitions to Git, and read their history",
	Long: `A workflow definition — a WorkflowTemplate, the CronWorkflow that schedules it,
a WorkflowEventBinding that triggers it, or a DurableWorkflow — lives in Git, in
one of two HOMES:

  app:ORG/REPO      the application's repository, deploy/base/workflows/;
                    Kargo promotes it with the application, environment by
                    environment
  project:NAME      the project's repository, automation/workflows/; the
                    project's <project>-automation Argo CD Application syncs it
                    into the project's home namespace when it is merged

In test and prod namespaces nothing else may write one (docs/WORKFLOWS.md).

publish, history and diff talk to Gitea AS YOU, with a Gitea access token of
your own (Gitea → Settings → Applications, scope write:repository):
--gitea-token, or $ADHAR_GITEA_TOKEN / $GITEA_TOKEN. The pull request is
yours, and Gitea checks your rights as it would for a git push.

Examples:
  adhar workflow template publish -f ledger-check.yaml --home app:acme/ledger
  adhar workflow template publish -f nightly.yaml --home project:shop --commit
  adhar workflow template history ledger-check --home app:acme/ledger
  adhar workflow template diff ledger-check --home app:acme/ledger -n shop-test`,
}

func init() {
	for _, c := range []*cobra.Command{templatePublishCmd, templateHistoryCmd, templateDiffCmd} {
		c.Flags().StringVar(&homeFlag, "home", "", "Where the definition lives: app:ORG/REPO or project:NAME (required)")
		c.Flags().StringVar(&branchFlag, "branch", "main", "The home's base branch")
		c.Flags().StringVar(&giteaURLFlag, "gitea-url", "", "Gitea base URL (default: the platform's, from the cluster)")
		c.Flags().StringVar(&giteaTokenFlg, "gitea-token", "", "Your Gitea access token (default: $ADHAR_GITEA_TOKEN, then $GITEA_TOKEN)")
		_ = c.MarkFlagRequired("home")
	}
	for _, c := range []*cobra.Command{templateHistoryCmd, templateDiffCmd} {
		c.Flags().StringVar(&kindFlag, "kind", "template", "Which definition NAME is: template, cron, trigger or durable")
	}
	templateCmd.AddCommand(templatePublishCmd, templateHistoryCmd, templateDiffCmd)
	WorkflowCmd.AddCommand(templateCmd)
}

// gitFile is one file at a ref.
type gitFile struct {
	Content []byte
	SHA     string
}

// gitChange is one file a commit writes.
type gitChange struct {
	Path    string
	Content []byte
	SHA     string // the blob being replaced; "" creates
}

// gitCommit is one entry of a file's history.
type gitCommit struct {
	SHA     string    `json:"sha"`
	Author  string    `json:"author"`
	Date    time.Time `json:"date"`
	Message string    `json:"message"`
	URL     string    `json:"url,omitempty"`
}

// gitPR is an open pull request.
type gitPR struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	Author string `json:"author"`
	Head   string `json:"head"`
	URL    string `json:"url"`
}

// gitHost is what template commands need of Gitea, as the caller.
type gitHost interface {
	Me(c context.Context) (string, error)
	File(c context.Context, owner, repo, ref, path string) (*gitFile, error) // nil, nil when absent
	BranchExists(c context.Context, owner, repo, branch string) (bool, error)
	Commit(c context.Context, owner, repo, base, newBranch, message string, files []gitChange) (string, error)
	OpenPR(c context.Context, owner, repo, head, base, title, body string) (*gitPR, error)
	OpenPRs(c context.Context, owner, repo string) ([]gitPR, error)
	PRFiles(c context.Context, owner, repo string, number int64) ([]string, error)
	History(c context.Context, owner, repo, ref, path string, limit int) ([]gitCommit, error)
}

// errNoGiteaToken: the caller has no token to act as themselves with.
var errNoGiteaToken = errors.New("no Gitea token: publishing writes to Git as you, so it needs your own Gitea access token " +
	"(Gitea → Settings → Applications → Generate token, scope write:repository); pass --gitea-token or set $ADHAR_GITEA_TOKEN")

// connectGit is replaceable by tests.
var connectGit = func(cmd *cobra.Command) (gitHost, error) {
	tok := strings.TrimSpace(giteaTokenFlg)
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("ADHAR_GITEA_TOKEN"))
	}
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("GITEA_TOKEN"))
	}
	if tok == "" {
		return nil, errNoGiteaToken
	}
	base := strings.TrimSpace(giteaURLFlag)
	if base == "" {
		u, err := utils.GiteaBaseUrl(ctx(cmd))
		if err != nil {
			return nil, fmt.Errorf("finding the platform's Gitea (pass --gitea-url): %w", err)
		}
		base = u
	}
	gc, err := gitea.NewClient(strings.TrimSuffix(base, "/"),
		gitea.SetHTTPClient(utils.GetHttpClient()),
		gitea.SetToken(tok),
		gitea.SetContext(ctx(cmd)))
	if err != nil {
		return nil, fmt.Errorf("connecting to Gitea at %s: %w", base, err)
	}
	return &giteaHost{gc: gc, base: strings.TrimSuffix(base, "/")}, nil
}

type giteaHost struct {
	gc   *gitea.Client
	base string
}

func notFound(resp *gitea.Response) bool {
	return resp != nil && resp.StatusCode == http.StatusNotFound
}

func (g *giteaHost) Me(context.Context) (string, error) {
	u, _, err := g.gc.GetMyUserInfo()
	if err != nil {
		return "", fmt.Errorf("Gitea did not accept your token: %w", err)
	}
	return u.UserName, nil
}

func (g *giteaHost) File(_ context.Context, owner, repo, ref, path string) (*gitFile, error) {
	c, resp, err := g.gc.GetContents(owner, repo, ref, path)
	if notFound(resp) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s/%s:%s@%s: %w", owner, repo, path, ref, err)
	}
	raw, _, err := g.gc.GetFile(owner, repo, ref, path)
	if err != nil {
		return nil, fmt.Errorf("reading %s/%s:%s@%s: %w", owner, repo, path, ref, err)
	}
	return &gitFile{Content: raw, SHA: c.SHA}, nil
}

func (g *giteaHost) BranchExists(_ context.Context, owner, repo, branch string) (bool, error) {
	_, resp, err := g.gc.GetRepoBranch(owner, repo, branch)
	if notFound(resp) {
		return false, nil
	}
	return err == nil, err
}

func (g *giteaHost) Commit(_ context.Context, owner, repo, base, newBranch, message string, files []gitChange) (string, error) {
	opt := gitea.ChangeFilesOptions{Message: message, Branch: base, NewBranch: newBranch}
	for _, f := range files {
		op := &gitea.ChangeFileOperation{Operation: "create", Path: f.Path, Content: b64(f.Content)}
		if f.SHA != "" {
			op.Operation, op.SHA = "update", f.SHA
		}
		opt.Files = append(opt.Files, op)
	}
	r, _, err := g.gc.ChangeFiles(owner, repo, opt)
	if err != nil {
		return "", fmt.Errorf("committing to %s/%s: %w", owner, repo, err)
	}
	if r != nil && r.Commit != nil {
		return r.Commit.SHA, nil
	}
	return "", nil
}

func (g *giteaHost) OpenPR(_ context.Context, owner, repo, head, base, title, body string) (*gitPR, error) {
	pr, _, err := g.gc.CreatePullRequest(owner, repo, gitea.CreatePullRequestOption{Head: head, Base: base, Title: title, Body: body})
	if err != nil {
		return nil, fmt.Errorf("opening a pull request in %s/%s: %w", owner, repo, err)
	}
	return toPR(pr), nil
}

func toPR(pr *gitea.PullRequest) *gitPR {
	out := &gitPR{Number: pr.Index, Title: pr.Title, URL: pr.HTMLURL}
	if pr.Poster != nil {
		out.Author = pr.Poster.UserName
	}
	if pr.Head != nil {
		out.Head = pr.Head.Ref
	}
	return out
}

func (g *giteaHost) OpenPRs(_ context.Context, owner, repo string) ([]gitPR, error) {
	prs, _, err := g.gc.ListRepoPullRequests(owner, repo, gitea.ListPullRequestsOptions{State: gitea.StateOpen, ListOptions: gitea.ListOptions{PageSize: 50}})
	if err != nil {
		return nil, fmt.Errorf("listing pull requests of %s/%s: %w", owner, repo, err)
	}
	out := make([]gitPR, 0, len(prs))
	for _, p := range prs {
		out = append(out, *toPR(p))
	}
	return out, nil
}

func (g *giteaHost) PRFiles(_ context.Context, owner, repo string, number int64) ([]string, error) {
	files, _, err := g.gc.ListPullRequestFiles(owner, repo, number, gitea.ListPullRequestFilesOptions{ListOptions: gitea.ListOptions{PageSize: 100}})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.Filename)
	}
	return out, nil
}

func (g *giteaHost) History(_ context.Context, owner, repo, ref, path string, limit int) ([]gitCommit, error) {
	cs, _, err := g.gc.ListRepoCommits(owner, repo, gitea.ListCommitOptions{SHA: ref, Path: path, ListOptions: gitea.ListOptions{PageSize: limit}})
	if err != nil {
		return nil, fmt.Errorf("reading the history of %s/%s:%s: %w", owner, repo, path, err)
	}
	out := make([]gitCommit, 0, len(cs))
	for _, c := range cs {
		gcm := gitCommit{SHA: c.SHA, URL: c.HTMLURL}
		if c.RepoCommit != nil {
			gcm.Message = strings.SplitN(strings.TrimSpace(c.RepoCommit.Message), "\n", 2)[0]
			if c.RepoCommit.Author != nil {
				gcm.Author = c.RepoCommit.Author.Name
				gcm.Date, _ = time.Parse(time.RFC3339, c.RepoCommit.Author.Date)
			}
		}
		out = append(out, gcm)
	}
	return out, nil
}

// projectGVR is the Project XR (ADR-0026).
var projectGVR = schema.GroupVersionResource{Group: "platform.adhar.io", Version: "v1alpha1", Resource: "projects"}

// resolveHome fills a project home's organisation from its Project XR when
// --home named only the project. Ambiguity is refused, never guessed: the
// same project name in two organisations is two repositories.
func resolveHome(cx context.Context, cmd *cobra.Command, h workflows.Home) (workflows.Home, error) {
	if h.Kind != workflows.HomeProject || h.Owner != "" {
		return h, nil
	}
	c, err := connect(cmd)
	if err != nil {
		return h, fmt.Errorf("%w (or name the organisation: --home project:ORG/%s)", err, h.Project)
	}
	list, err := c.dc.Resource(projectGVR).Namespace("").List(cx, metav1.ListOptions{})
	if err != nil {
		return h, fmt.Errorf("could not look up project %s (%v); name its organisation: --home project:ORG/%s", h.Project, err, h.Project)
	}
	var owners []string
	for _, p := range list.Items {
		name := p.GetName()
		if pn, ok, _ := unstructuredString(p.Object, "spec", "parameters", "name"); ok && pn != "" {
			name = pn
		}
		if name != h.Project {
			continue
		}
		org, _, _ := unstructuredString(p.Object, "status", "organisation")
		if org == "" {
			org, _, _ = unstructuredString(p.Object, "spec", "parameters", "organisation")
		}
		if org != "" {
			owners = append(owners, org)
		}
	}
	switch len(owners) {
	case 0:
		return h, fmt.Errorf("no project %s that you can see; name its organisation: --home project:ORG/%s", h.Project, h.Project)
	case 1:
		h.Owner = owners[0]
		return h, nil
	}
	return h, fmt.Errorf("project %s exists in more than one organisation (%s); say which: --home project:ORG/%s", h.Project, strings.Join(owners, ", "), h.Project)
}

func unstructuredString(obj map[string]any, path ...string) (string, bool, error) {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false, nil
		}
		cur = m[p]
	}
	s, ok := cur.(string)
	return s, ok, nil
}
