/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package repo provides `adhar repo` — a team's code repository as one request.
//
// A repository is a namespaced `Repository` XR (platform.adhar.io): the Gitea
// repository, the app-ci webhook that builds it, the Harbor project its images
// go to and, optionally, Nexus hosted repositories — one object, because a team
// given only the git repo discovers the rest when CI first fails. Until
// 2026-12-02 only an Application could ask for one (its `repository` step), so a
// team could not get a repository for a library, a monorepo or an app it had not
// declared yet without writing the XR by hand.
//
// In a team's namespace the repository lives in the namespace's ORGANISATION (the
// composition takes it from the namespace and refuses any other), is private,
// and is granted to its owning team and the organisation's delivery bot.
package repo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/spf13/cobra"
)

const (
	xrKind   = "Repository"
	xrPlural = "repositories"
)

var (
	namespace    string
	outputFormat string

	description  string
	team         string
	project      string
	organisation string
	public       bool
	branch       string
	noCI         bool
	noImages     bool
	imageProject string
	packages     []string
)

// RepoCmd is `adhar repo`.
var RepoCmd = &cobra.Command{
	Use:     "repo",
	Aliases: []string{"repos", "repository", "repositories"},
	Short:   "Self-service code repositories (Gitea + CI + image registry)",
	Long: `Request and manage a team's code repository without filing a ticket.

One request gives you the Gitea repository, the CI webhook that builds every
push, and the Harbor project its images are pushed to (plus Nexus package
repositories with --packages). Everything is created only if missing: an
existing repository's content is never touched, and deleting the request
deletes nothing in Gitea, Harbor or Nexus.

In your team's namespace the repository belongs to your organisation, is
private, and is granted to your team (--team) and to your organisation's
delivery bot, which promotes releases.

Examples:
  adhar repo create payments-api -n shop-dev --team payments
  adhar repo create web-ui -n shop-dev --team web --packages npm
  adhar repo list -n shop-dev
  adhar repo status payments-api -n shop-dev
  adhar repo delete payments-api -n shop-dev     # the Gitea repo is KEPT

Related:
  adhar application create   an application composes its own repository`,
}

func init() {
	RepoCmd.PersistentFlags().StringVarP(&namespace, "namespace", "n", "", "Namespace (default: the platform namespace)")
	RepoCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "table", "Output format (table, json, yaml)")

	createCmd.Flags().StringVar(&description, "description", "", "Repository description")
	createCmd.Flags().StringVar(&team, "team", "", "Owning team; its Gitea team is granted the repository")
	createCmd.Flags().StringVar(&project, "project", "", "Owning project (label adhar.io/project)")
	createCmd.Flags().StringVar(&organisation, "organisation", "", "Gitea organisation (only in the platform namespace; a team namespace uses its own)")
	createCmd.Flags().BoolVar(&public, "public", false, "Make the repository readable by every Gitea user")
	createCmd.Flags().StringVar(&branch, "branch", "main", "Default branch")
	createCmd.Flags().BoolVar(&noCI, "no-ci", false, "Do not ensure the app-ci webhook")
	createCmd.Flags().BoolVar(&noImages, "no-images", false, "No Harbor project for images")
	createCmd.Flags().StringVar(&imageProject, "image-project", "", "Harbor project (default: the organisation's)")
	createCmd.Flags().StringSliceVar(&packages, "packages", nil, "Nexus hosted repositories to create: npm, maven2, pypi, raw, docker, nuget, helm")

	RepoCmd.AddCommand(createCmd, listCmd, statusCmd, deleteCmd)
}

func ns() string {
	if namespace != "" {
		return namespace
	}
	return globals.AdharSystemNamespace
}

func ctx(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}

var packageFormats = map[string]bool{"npm": true, "maven2": true, "pypi": true, "raw": true, "docker": true, "nuget": true, "helm": true}

// repoSpec builds the Repository's spec from the create flags.
func repoSpec(inNamespace string) (map[string]interface{}, error) {
	p := map[string]interface{}{
		"private":       !public,
		"defaultBranch": branch,
		"autoInit":      true,
		"ci":            map[string]interface{}{"webhook": !noCI},
	}
	if description != "" {
		p["description"] = description
	}
	if team != "" {
		p["team"] = team
	}
	if project != "" {
		p["project"] = project
	}
	if organisation != "" {
		if inNamespace != globals.AdharSystemNamespace {
			return nil, fmt.Errorf("--organisation applies only in %s: in a team's namespace the repository belongs to that namespace's organisation", globals.AdharSystemNamespace)
		}
		p["organisation"] = organisation
	}
	container := map[string]interface{}{"enabled": !noImages}
	if imageProject != "" {
		container["project"] = imageProject
	}
	p["container"] = container
	if len(packages) > 0 {
		var formats []interface{}
		for _, f := range packages {
			f = strings.ToLower(strings.TrimSpace(f))
			if !packageFormats[f] {
				return nil, fmt.Errorf("unknown package format %q (npm, maven2, pypi, raw, docker, nuget, helm)", f)
			}
			formats = append(formats, f)
		}
		p["packages"] = map[string]interface{}{"enabled": true, "formats": formats}
	}
	return map[string]interface{}{"parameters": p}, nil
}

// projectGiteaOrganisation reads the Gitea organisation a project holds its
// repositories in (Project status.giteaOrganisation): its own, named after it,
// for a project created since 2026-12-31; "" for an older one, whose
// repositories stay in its organisation's, and for one whose status is not
// written yet. A variable so tests need no cluster.
var projectGiteaOrganisation = func(c context.Context, project string) (string, error) {
	client, err := helpers.DynamicClient()
	if err != nil {
		return "", err
	}
	obj, err := client.Resource(helpers.XRGVR("projects")).Namespace(globals.AdharSystemNamespace).Get(c, project, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading which Gitea organisation holds project %q: %w", project, err)
	}
	owner, _, _ := unstructured.NestedString(obj.Object, "status", "giteaOrganisation")
	return owner, nil
}

// placeInProjectGitea: a repository of a project that has a Gitea organisation
// of its own goes there unless --organisation names another. Without it the
// Repository took the platform's `adhar` (the composition's default in
// adhar-system), beside every other project's repositories. The composition
// accepts a project's Gitea organisation as the owner and keeps the Harbor
// project, Nexus and the delivery store its (tenancy) organisation's.
// Only in adhar-system: a team namespace's repositories are its organisation's.
func placeInProjectGitea(c context.Context, spec map[string]interface{}, inNamespace string) error {
	p, _ := spec["parameters"].(map[string]interface{})
	if p == nil || inNamespace != globals.AdharSystemNamespace {
		return nil
	}
	proj, _ := p["project"].(string)
	if _, named := p["organisation"]; named || proj == "" {
		return nil
	}
	owner, err := projectGiteaOrganisation(c, proj)
	if err != nil || owner == "" {
		return err
	}
	p["organisation"] = owner
	return nil
}

func validateName(name string) error {
	if name == "" || len(name) > 63 {
		return fmt.Errorf("a repository name is 1 to 63 characters")
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' {
			return fmt.Errorf("repository name %q is not a valid DNS label: use lowercase letters, digits and dashes", name)
		}
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return fmt.Errorf("repository name %q may not start or end with a dash", name)
	}
	return nil
}

var createCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Request a repository, its CI webhook and its image project",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		if err := validateName(name); err != nil {
			return err
		}
		spec, err := repoSpec(ns())
		if err != nil {
			return err
		}
		if err := placeInProjectGitea(ctx(cmd), spec, ns()); err != nil {
			return err
		}
		obj := helpers.NewDefaultXR(xrKind, name, ns(), spec)
		logger.Info(fmt.Sprintf("▸ Requesting repository %s in %s", name, ns()))
		if err := helpers.ApplyXR(ctx(cmd), xrPlural, obj); err != nil {
			return fmt.Errorf("requesting repository %s: %w", name, err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Repository %s requested in namespace %s", name, ns())))
		helpers.Printf("  clone URL and image repository appear on: adhar repo status %s -n %s\n", name, ns())
		return nil
	},
}

// repoInfo is the flattened view the commands print.
type repoInfo struct {
	Name     string `json:"name"`
	Team     string `json:"team,omitempty"`
	Ready    string `json:"-"`
	IsReady  bool   `json:"ready"`
	CloneURL string `json:"cloneURL,omitempty"`
	Image    string `json:"imageRepository,omitempty"`
	Message  string `json:"message,omitempty"`
	Age      string `json:"age"`
}

func flatten(obj *unstructured.Unstructured) repoInfo {
	p, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	teamName, _ := p["team"].(string)
	clone, _, _ := unstructured.NestedString(obj.Object, "status", "cloneURL")
	image, _, _ := unstructured.NestedString(obj.Object, "status", "imageRepository")
	ready, _, _, _ := helpers.XRCondition(obj, "Ready")
	msg := helpers.XRWaitingOn(obj)
	if s, _, m, ok := helpers.XRCondition(obj, "Provisioned"); ok && s != "True" && m != "" {
		msg = m
	}
	return repoInfo{
		Name: obj.GetName(), Team: teamName, Ready: helpers.XRReadyLabel(obj), IsReady: ready == "True",
		CloneURL: clone, Image: image, Message: msg,
		Age: duration.HumanDuration(time.Since(obj.GetCreationTimestamp().Time)),
	}
}

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List repositories requested in the namespace",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		list, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).List(ctx(cmd), metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("listing repositories in %s: %w", ns(), err)
		}
		items := make([]repoInfo, 0, len(list.Items))
		for i := range list.Items {
			items = append(items, flatten(&list.Items[i]))
		}
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(items)
		case "yaml":
			return helpers.PrintYAML(items)
		}
		if len(items) == 0 {
			helpers.Printf("No repositories in namespace %s\n", ns())
			return nil
		}
		t := helpers.NewTable(helpers.IconApp+" NAME", "TEAM", "READY", "CLONE URL", "AGE")
		for _, r := range items {
			t.Row(r.Name, dash(r.Team), r.Ready, dash(r.CloneURL), r.Age)
		}
		fmt.Println(t.Render())
		return nil
	},
}

var statusCmd = &cobra.Command{
	Use:   "status <name>",
	Short: "Show one repository's readiness, clone URL and image repository",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		obj, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).Get(ctx(cmd), args[0], metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading repository %s in %s: %w", args[0], ns(), err)
		}
		r := flatten(obj)
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(r)
		case "yaml":
			return helpers.PrintYAML(r)
		}
		helpers.Printf("%s %s\n", helpers.IconApp, r.Name)
		fmt.Printf("  namespace   %s\n", ns())
		fmt.Printf("  ready       %s\n", r.Ready)
		fmt.Printf("  team        %s\n", dash(r.Team))
		fmt.Printf("  clone URL   %s\n", dash(r.CloneURL))
		fmt.Printf("  images      %s\n", dash(r.Image))
		if !r.IsReady && r.Message != "" {
			fmt.Printf("  waiting on  %s\n", r.Message)
		}
		return nil
	},
}

var deleteCmd = &cobra.Command{
	Use:     "delete <name>",
	Aliases: []string{"rm"},
	Short:   "Delete the repository request (the Gitea repository and images are kept)",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		if err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).Delete(ctx(cmd), args[0], metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("deleting repository %s: %w", args[0], err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Repository request %s deleted from %s; the Gitea repository, Harbor project and packages are kept", args[0], ns())))
		return nil
	},
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
