/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package release provides `adhar release` — promoting an application's
// freight into an environment, as an object.
//
// A release is a namespaced `Release` XR (platform.adhar.io): "promote freight F
// of application A into environment E of project P". The control plane submits
// a Kargo Promotion to the project's shared Stage `<E>`; Kargo fills in the
// steps from the Stage, so a release carries no pipeline of its own. dev and
// test auto-promote; prod does not, and until 2026-12-02 nothing on the paved
// road could create a Release, so a production promotion meant the Kargo UI or
// a hand-written XR. Being an object, a release can sit in a pull request, be
// listed and be audited.
//
// The Release lives in the PROJECT's namespace by default (`-n` overrides). In a
// team's namespace the composition promotes only that organisation's projects.
// One Release is one attempt: promote again with a new one, never by editing.
package release

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/logger"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/spf13/cobra"
)

const (
	xrKind   = "Release"
	xrPlural = "releases"
)

var (
	namespace    string
	outputFormat string

	project     string
	application string
	environment string
	freight     string
	reason      string
)

// ReleaseCmd is `adhar release`.
var ReleaseCmd = &cobra.Command{
	Use:     "release",
	Aliases: []string{"releases", "rel"},
	Short:   "Promote an application's build into an environment (a Kargo promotion, as an object)",
	Long: `Promote an application's freight into an environment.

dev and test are promoted automatically when a new build appears; prod is
promoted by a release. A release names the project, the application, the
environment and the FREIGHT — the content hash Kargo gives a set of artefacts
(see the Console's Delivery view, or ` + "`kargo get freight --project <project>`" + `),
never an alias, which can move.

Examples:
  adhar release create shop-api-v42 --project shop --app shop-api --env prod \
      --freight f7c9e2a1b4d8365f0a9c1e7b2d4f6a8c3e5b7d91 --reason "CHANGE-4821"
  adhar release list --project shop
  adhar release status shop-api-v42 --project shop

A release is one attempt: to promote again, create another.`,
}

func init() {
	ReleaseCmd.PersistentFlags().StringVarP(&namespace, "namespace", "n", "", "Namespace of the Release (default: the project's namespace)")
	ReleaseCmd.PersistentFlags().StringVarP(&project, "project", "p", "", "Project (also its Kargo namespace)")
	ReleaseCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "table", "Output format (table, json, yaml)")

	createCmd.Flags().StringVarP(&application, "app", "a", "", "Application whose freight is promoted")
	createCmd.Flags().StringVarP(&environment, "env", "e", "prod", "Target environment: dev, test or prod")
	createCmd.Flags().StringVar(&freight, "freight", "", "Kargo Freight NAME (the content hash, not an alias)")
	createCmd.Flags().StringVar(&reason, "reason", "", "Why: the change ticket, the approver; recorded on the Promotion")

	ReleaseCmd.AddCommand(createCmd, listCmd, statusCmd)
}

// ns is the Release's namespace: -n, else the project's own namespace.
func ns() (string, error) {
	if namespace != "" {
		return namespace, nil
	}
	if project == "" {
		return "", fmt.Errorf("--project is required (or -n for the namespace the releases live in)")
	}
	return project, nil
}

func ctx(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}

// releaseSpec validates the create flags the way the XRD does, before the
// apiserver says it less helpfully.
func releaseSpec() (map[string]interface{}, error) {
	var missing []string
	for flag, v := range map[string]string{"--project": project, "--app": application, "--freight": freight} {
		if strings.TrimSpace(v) == "" {
			missing = append(missing, flag)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	switch environment {
	case "dev", "test", "prod":
	default:
		return nil, fmt.Errorf("--env %q: the platform's environments are dev, test and prod", environment)
	}
	p := map[string]interface{}{
		"project": project, "application": application, "environment": environment, "freight": freight,
	}
	if reason != "" {
		p["reason"] = reason
	}
	return map[string]interface{}{"parameters": p}, nil
}

var createCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Promote a freight into an environment",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		spec, err := releaseSpec()
		if err != nil {
			return err
		}
		where, err := ns()
		if err != nil {
			return err
		}
		obj := helpers.NewDefaultXR(xrKind, args[0], where, spec)
		logger.Info(fmt.Sprintf("▸ Releasing %s/%s into %s (freight %s)", project, application, environment, freight))
		if err := helpers.ApplyXR(ctx(cmd), xrPlural, obj); err != nil {
			return fmt.Errorf("creating release %s: %w", args[0], err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Release %s created in %s", args[0], where)))
		helpers.Printf("  follow it: adhar release status %s -n %s\n", args[0], where)
		return nil
	},
}

type releaseInfo struct {
	Name        string `json:"name"`
	Application string `json:"application"`
	Environment string `json:"environment"`
	Freight     string `json:"freight"`
	Phase       string `json:"phase,omitempty"`
	Message     string `json:"message,omitempty"`
	Age         string `json:"age"`
}

func flatten(obj *unstructured.Unstructured) releaseInfo {
	p, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	str := func(k string) string { s, _ := p[k].(string); return s }
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	msg, _, _ := unstructured.NestedString(obj.Object, "status", "message")
	if w := helpers.XRWaitingOn(obj); msg == "" || strings.Contains(helpers.XRReadyLabel(obj), "Refused") {
		if w != "" {
			msg = w
		}
	}
	return releaseInfo{
		Name: obj.GetName(), Application: str("application"), Environment: str("environment"), Freight: str("freight"),
		Phase: phase, Message: msg, Age: duration.HumanDuration(time.Since(obj.GetCreationTimestamp().Time)),
	}
}

func phaseLabel(obj *unstructured.Unstructured, phase string) string {
	switch phase {
	case "Submitted", "Succeeded":
		return helpers.StateReady(phase)
	case "Failed", "Errored", "Aborted":
		return helpers.StateFailed(phase)
	}
	if strings.Contains(helpers.XRReadyLabel(obj), "Refused") {
		return helpers.StateFailed("Refused")
	}
	if phase == "" {
		phase = "Pending"
	}
	return helpers.StatePending(phase)
}

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List a project's releases",
	RunE: func(cmd *cobra.Command, args []string) error {
		where, err := ns()
		if err != nil {
			return err
		}
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		list, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(where).List(ctx(cmd), metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("listing releases in %s: %w", where, err)
		}
		items := make([]releaseInfo, 0, len(list.Items))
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
			helpers.Printf("No releases in namespace %s\n", where)
			return nil
		}
		t := helpers.NewTable(helpers.IconApp+" NAME", "APPLICATION", "ENV", "PHASE", "FREIGHT", "AGE")
		for i := range list.Items {
			r := items[i]
			f := r.Freight
			if len(f) > 12 {
				f = f[:12]
			}
			t.Row(r.Name, r.Application, r.Environment, phaseLabel(&list.Items[i], r.Phase), f, r.Age)
		}
		fmt.Println(t.Render())
		return nil
	},
}

var statusCmd = &cobra.Command{
	Use:   "status <name>",
	Short: "Show one release's phase and what it waits on",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		where, err := ns()
		if err != nil {
			return err
		}
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		obj, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(where).Get(ctx(cmd), args[0], metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading release %s in %s: %w", args[0], where, err)
		}
		r := flatten(obj)
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(r)
		case "yaml":
			return helpers.PrintYAML(r)
		}
		helpers.Printf("%s %s\n", helpers.IconApp, r.Name)
		fmt.Printf("  application  %s\n", r.Application)
		fmt.Printf("  environment  %s\n", r.Environment)
		fmt.Printf("  freight      %s\n", r.Freight)
		fmt.Printf("  phase        %s\n", phaseLabel(obj, r.Phase))
		if r.Message != "" {
			fmt.Printf("  message      %s\n", r.Message)
		}
		return nil
	},
}
