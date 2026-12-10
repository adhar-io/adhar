/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"fmt"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
)

var historyLimit int

var templateHistoryCmd = &cobra.Command{
	Use:   "history NAME --home app:ORG/REPO|project:NAME",
	Short: "Show the commits that changed a definition, and the open pull requests that would",
	Long: `Lists the commits on the home's base branch that touched NAME's file, newest
first, and the open pull requests that change it — what the console's History
panel shows. Reverting is a pull request too: publish the old version back.`,
	Args: cobra.ExactArgs(1),
	RunE: runTemplateHistory,
}

func init() {
	templateHistoryCmd.Flags().IntVar(&historyLimit, "limit", 20, "How many commits to show")
}

// historyView is the -o json|yaml shape.
type historyView struct {
	Home    string      `json:"home"`
	Path    string      `json:"path"`
	Branch  string      `json:"branch"`
	Commits []gitCommit `json:"commits"`
	Open    []gitPR     `json:"openPullRequests"`
}

func runTemplateHistory(cmd *cobra.Command, args []string) error {
	if err := checkOutput(); err != nil {
		return err
	}
	cx := ctx(cmd)
	home, kind, err := templateTarget(cx, cmd)
	if err != nil {
		return err
	}
	g, err := connectGit(cmd)
	if err != nil {
		return err
	}
	v, err := definitionHistory(cx, g, home, kind, args[0], branchFlag, historyLimit)
	if err != nil {
		return err
	}
	if machineReadable() {
		return printMachine(v)
	}
	say("%s %s  %s", helpers.IconBullet, v.Path, helpers.MutedStyle.Render(v.Home+" @ "+v.Branch))
	if len(v.Commits) == 0 {
		say("%s", helpers.MutedStyle.Render("No commits: it has never been published to this branch."))
	} else {
		t := helpers.NewTable("COMMIT", "WHEN", "AUTHOR", "MESSAGE")
		for _, c := range v.Commits {
			when := "—"
			if !c.Date.IsZero() {
				when = since(c.Date) + " ago"
			}
			t.Row(short(c.SHA), when, dash(c.Author), c.Message)
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
	}
	if len(v.Open) > 0 {
		say("Open pull requests changing it:")
		t := helpers.NewTable("PR", "AUTHOR", "BRANCH", "TITLE")
		for _, p := range v.Open {
			t.Row(fmt.Sprintf("#%d", p.Number), dash(p.Author), p.Head, p.Title)
		}
		_, _ = fmt.Fprintln(stdout, t.Render())
	}
	return nil
}

// templateTarget is --home (resolved) and --kind.
func templateTarget(cx context.Context, cmd *cobra.Command) (workflows.Home, string, error) {
	home, err := workflows.ParseHome(homeFlag)
	if err != nil {
		return home, "", err
	}
	kind, err := workflows.KindFromFlag(kindFlag)
	if err != nil {
		return home, "", err
	}
	home, err = resolveHome(cx, cmd, home)
	return home, kind, err
}

func definitionHistory(cx context.Context, g gitHost, home workflows.Home, kind, name, branch string, limit int) (*historyView, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	p := workflows.PublishPath(home, kind, name)
	v := &historyView{Home: home.String(), Path: p, Branch: branch, Commits: []gitCommit{}, Open: []gitPR{}}
	cs, err := g.History(cx, home.Owner, home.Repo, branch, p, limit)
	if err != nil {
		return nil, err
	}
	v.Commits = append(v.Commits, cs...)
	prs, err := g.OpenPRs(cx, home.Owner, home.Repo)
	if err != nil {
		return nil, err
	}
	for _, pr := range prs {
		files, err := g.PRFiles(cx, home.Owner, home.Repo, pr.Number)
		if err != nil {
			continue // a pull request we cannot read the files of says nothing about this one
		}
		for _, f := range files {
			if f == p {
				v.Open = append(v.Open, pr)
				break
			}
		}
	}
	return v, nil
}
