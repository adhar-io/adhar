/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package tenancy

import (
	"fmt"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/spf13/cobra"
)

var (
	teamOrg         string
	teamDisplayName string
	teamDescription string
	teamGiteaPerm   string
)

// TeamCmd is `adhar team`.
var TeamCmd = &cobra.Command{
	Use:     "team",
	Aliases: []string{"teams"},
	Short:   "Create and inspect teams inside an organisation",
	Long: `Create and inspect teams, the people who own projects.

A team is a Team in the control plane (namespace adhar-system). It composes the
team's Gitea team inside its organisation and, where batch runs on Volcano, its
leaf queues; its Keycloak group is ws-team-<organisation>.<team>, which the
Console creates within a minute of the control plane accepting the team. A
project owned by the team binds that group to admin in the project's namespaces.

This is the same path the Console's Settings → Teams takes.

Examples:
  adhar team create payments --org acme --display-name "Payments"
  adhar team list --org acme
  adhar team status payments --org acme`,
}

func init() {
	TeamCmd.PersistentFlags().StringVar(&teamOrg, "org", "", "The organisation the team belongs to")
	TeamCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "table", "Output format (table, json, yaml)")

	teamCreateCmd.Flags().StringVar(&teamDisplayName, "display-name", "", "What people call it (default: the name)")
	teamCreateCmd.Flags().StringVar(&teamDescription, "description", "", "A sentence about the team")
	teamCreateCmd.Flags().StringVar(&teamGiteaPerm, "gitea-permission", "", "Permission the Gitea team receives on repositories granted to it: read, write or admin (default write)")
	teamCreateCmd.Flags().BoolVar(&wait, "wait", false, "Wait until the control plane has created the team's Gitea team")
	teamCreateCmd.Flags().DurationVar(&waitTimeout, "timeout", 10*time.Minute, "How long --wait waits")

	TeamCmd.AddCommand(teamCreateCmd, teamListCmd, teamStatusCmd)
}

var teamCreateCmd = &cobra.Command{
	Use:   "create <name> --org <organisation>",
	Short: "Create a team in an organisation",
	Long: `Create a team in an organisation.

The name is unique inside its organisation and cannot be changed later. owners,
members and delivery are taken in every organisation's Gitea.

Re-running is safe: a team that exists is left as it is, and one the platform or
the Console already declares is reported, not written over.

Add people to the team by adding them to Keycloak group ws-team-<organisation>.<name>
once the Console has created it, or from the Console's Settings → Teams.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		slug := args[0]
		if teamOrg == "" {
			return fmt.Errorf("--org is required: a team belongs to an organisation (adhar organisation list shows them)")
		}
		if err := ValidateTeamSlug(slug); err != nil {
			return err
		}
		switch teamGiteaPerm {
		case "", "read", "write", "admin":
		default:
			return fmt.Errorf("invalid --gitea-permission %q: use read, write or admin", teamGiteaPerm)
		}
		s, err := NewStore()
		if err != nil {
			return err
		}
		c := ctx(cmd)
		// The organisation must exist: the Console adopts a team only inside an
		// organisation it knows, so a team declared for a missing one would sit
		// on the cluster with no group and nobody able to see it. When the
		// organisations cannot be listed, the control plane decides.
		if org, known := FindOrganisation(c, s, teamOrg); known && org == nil {
			return fmt.Errorf("there is no organisation %q; create it first: adhar organisation create %s", teamOrg, teamOrg)
		}

		out := Declare(c, s, TeamXR(TeamParams{Slug: slug, Organisation: teamOrg, DisplayName: teamDisplayName,
			Description: teamDescription, GiteaPermission: teamGiteaPerm}))
		if out.Err != nil {
			return fmt.Errorf("Team: %w", out.Err)
		}
		w := cmd.OutOrStdout()
		report(w, out)
		helpers.Printf("Keycloak group %s: the Console creates it within %s of the control plane accepting the team.\n",
			TeamGroup(teamOrg, slug), adoptionInterval)
		if wait {
			return waitFor(c, w, s, []Waiting{{Kind: kindTeam, Name: out.Name}})
		}
		helpers.Printf("Follow it with: adhar team status %s --org %s\n", slug, teamOrg)
		return nil
	},
}

// teamRow is one team as the list and status commands show it.
type teamRow struct {
	Organisation string      `json:"organisation"`
	Name         string      `json:"name"`
	Object       string      `json:"object"`
	DisplayName  string      `json:"displayName,omitempty"`
	Group        string      `json:"group"`
	GiteaTeam    string      `json:"giteaTeam,omitempty"`
	BatchQueues  []string    `json:"batchQueues,omitempty"`
	DeclaredBy   string      `json:"declaredBy"`
	Readiness    Readiness   `json:"readiness"`
	Age          string      `json:"age"`
	Conditions   []Condition `json:"-"`
}

func teamRowOf(o *unstructured.Unstructured) teamRow {
	p := paramsOf(o)
	name, _ := p["name"].(string)
	org, _ := p["organisation"].(string)
	display, _ := p["displayName"].(string)
	group, _, _ := unstructured.NestedString(o.Object, "status", "group")
	gitea, _, _ := unstructured.NestedString(o.Object, "status", "giteaTeam")
	queues, _, _ := unstructured.NestedStringSlice(o.Object, "status", "batchQueues")
	r := ReadinessOf(kindTeam, o.GetName(), o)
	return teamRow{
		Organisation: org, Name: name, Object: o.GetName(), DisplayName: display,
		Group: firstNonEmpty(group, TeamGroup(org, name)), GiteaTeam: gitea, BatchQueues: queues,
		DeclaredBy: declaredBy(o), Readiness: r,
		Age:        duration.HumanDuration(time.Since(o.GetCreationTimestamp().Time)),
		Conditions: r.Conditions,
	}
}

func listTeams(cmd *cobra.Command) ([]teamRow, error) {
	s, err := NewStore()
	if err != nil {
		return nil, err
	}
	items, err := s.List(ctx(cmd), kindTeam)
	if err != nil {
		return nil, fmt.Errorf("listing teams in %s: %w", Namespace, err)
	}
	rows := []teamRow{}
	for i := range items {
		r := teamRowOf(&items[i])
		if teamOrg != "" && r.Organisation != teamOrg {
			continue
		}
		rows = append(rows, r)
	}
	return rows, nil
}

var teamListCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List teams (every organisation's, or one's with --org)",
	RunE: func(cmd *cobra.Command, args []string) error {
		rows, err := listTeams(cmd)
		if err != nil {
			return err
		}
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(rows)
		case "yaml":
			return helpers.PrintYAML(rows)
		}
		if len(rows) == 0 {
			if teamOrg != "" {
				helpers.Printf("No teams in organisation %s. Create one: adhar team create <name> --org %s\n", teamOrg, teamOrg)
			} else {
				helpers.Println("No teams yet. Create one: adhar team create <name> --org <organisation>")
			}
			return nil
		}
		t := helpers.NewTable("ORGANISATION", "TEAM", "DISPLAY NAME", "KEYCLOAK GROUP", "STATE", "DECLARED BY", "AGE")
		for _, r := range rows {
			t.Row(r.Organisation, r.Name, dash(r.DisplayName), r.Group, stateLabel(r.Readiness.State), r.DeclaredBy, r.Age)
		}
		fmt.Fprintln(cmd.OutOrStdout(), t.Render())
		return nil
	},
}

var teamStatusCmd = &cobra.Command{
	Use:     "status <name> --org <organisation>",
	Aliases: []string{"get", "describe"},
	Short:   "Show what the control plane has set up for a team",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if teamOrg == "" {
			return fmt.Errorf("--org is required: team names are unique only inside their organisation")
		}
		rows, err := listTeams(cmd)
		if err != nil {
			return err
		}
		var row *teamRow
		for i := range rows {
			if rows[i].Name == args[0] {
				row = &rows[i]
			}
		}
		if row == nil {
			return fmt.Errorf("no team %q in organisation %q (adhar team list --org %s shows them)", args[0], teamOrg, teamOrg)
		}
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(row)
		case "yaml":
			return helpers.PrintYAML(row)
		}
		w := cmd.OutOrStdout()
		fmt.Fprintf(w, "  team           %s (%s) in %s\n", row.Name, firstNonEmpty(row.DisplayName, row.Name), row.Organisation)
		fmt.Fprintf(w, "  state          %s %s\n", stateLabel(row.Readiness.State), row.Readiness.Detail)
		fmt.Fprintf(w, "  declared by    %s (Team/%s in %s)\n", row.DeclaredBy, row.Object, Namespace)
		fmt.Fprintf(w, "  keycloak group %s\n", row.Group)
		fmt.Fprintf(w, "  gitea team     %s\n", dash(row.GiteaTeam))
		fmt.Fprintf(w, "  batch queues   %s\n", dash(joinComma(row.BatchQueues)))
		printConditions(w, row.Conditions)
		return nil
	},
}
