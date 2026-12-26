/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package tenancy

import (
	"context"
	"fmt"
	"io"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/spf13/cobra"
)

var (
	orgDisplayName    string
	orgDescription    string
	orgCPU            string
	orgMemory         string
	orgPods           int64
	orgNoProject      bool
	wait              bool
	waitTimeout       time.Duration
	outputFormat      string
	pollEvery         = 5 * time.Second
	adoptionInterval  = "a minute"
	consoleAdoptsNote = "The Console creates its Keycloak groups and lists it within " + adoptionInterval + " of the control plane accepting it."
)

// OrganisationCmd is `adhar organisation`.
var OrganisationCmd = &cobra.Command{
	Use:     "organisation",
	Aliases: []string{"organization", "org", "orgs", "organisations", "organizations"},
	Short:   "Create and inspect organisations (Organisation → Team → Project → Application)",
	Long: `Create and inspect organisations, the top of the Adhar ownership hierarchy.

An organisation is the unit of isolation between tenants of the platform. It is
an Organisation in the control plane (namespace adhar-system), and the control
plane composes everything it is granted: its home namespace and quota, role
bindings for its Keycloak groups, its Gitea organisation, a private Harbor
project, object storage, messaging and its own delivery credentials.

This is the same path the Console's "create organisation" takes. The Console
creates the organisation's Keycloak groups (org-<name> and org-<name>-admin)
within a minute of the control plane accepting it, and lists it.

Examples:
  adhar organisation create acme --display-name "Acme Corp"
  adhar organisation create acme --wait
  adhar organisation list
  adhar organisation status acme

Related:
  adhar team create <team> --org <organisation>
  adhar project create --org <organisation> --team <team> --name <project>`,
}

func init() {
	OrganisationCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "table", "Output format (table, json, yaml)")

	orgCreateCmd.Flags().StringVar(&orgDisplayName, "display-name", "", "What people call it (default: the name)")
	orgCreateCmd.Flags().StringVar(&orgDescription, "description", "", "A sentence about the organisation")
	orgCreateCmd.Flags().StringVar(&orgCPU, "cpu", "", "CPU quota of the organisation's HOME namespace (default 8; projects carry their own)")
	orgCreateCmd.Flags().StringVar(&orgMemory, "memory", "", "Memory quota of the home namespace (default 16Gi)")
	orgCreateCmd.Flags().Int64Var(&orgPods, "pods", 0, "Pod quota of the home namespace (default 50)")
	orgCreateCmd.Flags().BoolVar(&orgNoProject, "no-default-project", false, "Do not create the organisation's default project (named after it, with dev, test and prod)")
	orgCreateCmd.Flags().BoolVar(&wait, "wait", false, "Wait until the control plane has finished setting the organisation up")
	orgCreateCmd.Flags().DurationVar(&waitTimeout, "timeout", 10*time.Minute, "How long --wait waits")

	OrganisationCmd.AddCommand(orgCreateCmd, orgListCmd, orgStatusCmd)
}

var orgCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create an organisation, its Platform Team and its default project",
	Long: `Create an organisation.

Like the Console's onboarding, this declares three things in the control plane:

  Organisation <name>            home namespace, quota, access, Gitea organisation,
                                 Harbor project, storage, messaging, delivery credentials
  Team <name>-platform           its first team, "Platform Team" (Keycloak group
                                 ws-team-<name>.platform, Gitea team platform)
  Project <name>                 its default project, in the organisation's home
                                 namespace, with <name>-dev, <name>-test and <name>-prod

The name is also the home namespace, the Gitea organisation and the suffix of its
Keycloak groups. It cannot be changed later, and once the organisation's setup has
run it stays reserved even after the organisation is deleted.

Re-running is safe: what exists is left as it is, and an organisation the platform
or the Console already declares is reported, not written over.

Platform admins administer every organisation. To make someone its admin, add them
to org-<name>-admin in Keycloak once the Console has created it, or from the Console's
Settings → Members.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		slug := args[0]
		if err := ValidateOrganisationSlug(slug); err != nil {
			return err
		}
		s, err := NewStore()
		if err != nil {
			return err
		}
		c := ctx(cmd)
		w := cmd.OutOrStdout()

		manifests := []*unstructured.Unstructured{
			OrganisationXR(OrganisationParams{Slug: slug, DisplayName: orgDisplayName, Description: orgDescription,
				CPU: orgCPU, Memory: orgMemory, Pods: orgPods}),
			TeamXR(TeamParams{Slug: DefaultTeamSlug, Organisation: slug, DisplayName: DefaultTeamName,
				Description: fmt.Sprintf("The first team of %s.", firstNonEmpty(orgDisplayName, slug))}),
		}
		if !orgNoProject {
			manifests = append(manifests, DefaultProjectXR(slug, orgDisplayName, orgDescription))
		}

		helpers.Printf("▣ Creating organisation %s\n", slug)
		var follow []Waiting
		for _, m := range manifests {
			out := Declare(c, s, m)
			if out.Err != nil {
				return fmt.Errorf("%s: %w", m.GetKind(), out.Err)
			}
			report(w, out)
			follow = append(follow, Waiting{Kind: out.Kind, Name: out.Name})
		}

		helpers.Println("")
		helpers.Println(consoleAdoptsNote)
		if wait {
			return waitFor(c, w, s, follow)
		}
		helpers.Printf("Follow it with: adhar organisation status %s\n", slug)
		return nil
	},
}

// report prints one Declare outcome.
func report(w io.Writer, out Outcome) {
	switch out.Target.Action {
	case ActionSkip:
		fmt.Fprintln(w, helpers.CreateSuccess(fmt.Sprintf("%s — nothing to do", out.Target.Reason)))
	default:
		fmt.Fprintln(w, helpers.CreateSuccess(fmt.Sprintf("%s/%s declared", out.Kind, out.Name)))
	}
}

func waitFor(c context.Context, w io.Writer, s Store, follow []Waiting) error {
	helpers.Printf("Waiting up to %s for the control plane…\n", waitTimeout)
	err := Wait(c, s, follow, waitTimeout, pollEvery, func(x Waiting, r Readiness) {
		fmt.Fprintf(w, "  %s %s/%s: %s\n", stateLabel(r.State), x.Kind, x.Name, r.Detail)
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(w, helpers.CreateSuccess("Ready"))
	return nil
}

func stateLabel(s State) string {
	switch s {
	case StateReady:
		return helpers.StateReady("ready")
	case StateFailed:
		return helpers.StateFailed("refused")
	case StateMissing:
		return helpers.StateUnknown("missing")
	default:
		return helpers.StatePending("waiting")
	}
}

// orgRow is one organisation as the list and status commands show it.
type orgRow struct {
	Name        string      `json:"name"`
	Object      string      `json:"object"`
	DisplayName string      `json:"displayName,omitempty"`
	Namespace   string      `json:"namespace,omitempty"`
	Gitea       string      `json:"giteaOrganisation,omitempty"`
	MemberGroup string      `json:"memberGroup"`
	AdminGroup  string      `json:"adminGroup"`
	Delivery    string      `json:"deliveryStore,omitempty"`
	DeclaredBy  string      `json:"declaredBy"`
	Readiness   Readiness   `json:"readiness"`
	Age         string      `json:"age"`
	Teams       []string    `json:"teams,omitempty"`
	Conditions  []Condition `json:"-"`
}

func orgRowOf(o *unstructured.Unstructured) orgRow {
	p := paramsOf(o)
	name, _ := p["name"].(string)
	if name == "" {
		name = o.GetName()
	}
	display, _ := p["displayName"].(string)
	st := func(k string) string { v, _, _ := unstructured.NestedString(o.Object, "status", k); return v }
	r := ReadinessOf(kindOrganisation, o.GetName(), o)
	return orgRow{
		Name: name, Object: o.GetName(), DisplayName: display,
		Namespace: st("namespace"), Gitea: st("giteaOrganisation"),
		MemberGroup: firstNonEmpty(st("memberGroup"), OrgMemberGroup(name)),
		AdminGroup:  firstNonEmpty(st("adminGroup"), OrgAdminGroup(name)),
		Delivery:    st("deliveryStore"), DeclaredBy: declaredBy(o), Readiness: r,
		Age:        duration.HumanDuration(time.Since(o.GetCreationTimestamp().Time)),
		Conditions: r.Conditions,
	}
}

var orgListCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List organisations",
	RunE: func(cmd *cobra.Command, args []string) error {
		s, err := NewStore()
		if err != nil {
			return err
		}
		items, err := s.List(ctx(cmd), kindOrganisation)
		if err != nil {
			return fmt.Errorf("listing organisations in %s: %w", Namespace, err)
		}
		rows := make([]orgRow, 0, len(items))
		for i := range items {
			rows = append(rows, orgRowOf(&items[i]))
		}
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(rows)
		case "yaml":
			return helpers.PrintYAML(rows)
		}
		if len(rows) == 0 {
			helpers.Println("No organisations yet. Create one: adhar organisation create <name>")
			return nil
		}
		t := helpers.NewTable("NAME", "DISPLAY NAME", "NAMESPACE", "STATE", "DECLARED BY", "AGE")
		for _, r := range rows {
			t.Row(r.Name, dash(r.DisplayName), dash(r.Namespace), stateLabel(r.Readiness.State), r.DeclaredBy, r.Age)
		}
		fmt.Fprintln(cmd.OutOrStdout(), t.Render())
		return nil
	},
}

var orgStatusCmd = &cobra.Command{
	Use:     "status <name>",
	Aliases: []string{"get", "describe"},
	Short:   "Show what the control plane has set up for an organisation",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		s, err := NewStore()
		if err != nil {
			return err
		}
		c := ctx(cmd)
		o, known := FindOrganisation(c, s, args[0])
		if !known {
			// Listing was refused; read the object at the organisation's name.
			got, gerr := s.Get(c, kindOrganisation, args[0])
			if gerr != nil {
				return fmt.Errorf("reading organisation %s: %w", args[0], gerr)
			}
			o = got
		}
		if o == nil {
			return fmt.Errorf("no organisation %q (adhar organisation list shows them)", args[0])
		}
		row := orgRowOf(o)
		if teams, err := s.List(c, kindTeam); err == nil {
			for i := range teams {
				if paramsOf(&teams[i])["organisation"] == row.Name {
					if n, _ := paramsOf(&teams[i])["name"].(string); n != "" {
						row.Teams = append(row.Teams, n)
					}
				}
			}
		}
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(row)
		case "yaml":
			return helpers.PrintYAML(row)
		}
		w := cmd.OutOrStdout()
		fmt.Fprintf(w, "  organisation   %s (%s)\n", row.Name, firstNonEmpty(row.DisplayName, row.Name))
		fmt.Fprintf(w, "  state          %s %s\n", stateLabel(row.Readiness.State), row.Readiness.Detail)
		fmt.Fprintf(w, "  declared by    %s (Organisation/%s in %s)\n", row.DeclaredBy, row.Object, Namespace)
		fmt.Fprintf(w, "  namespace      %s\n", dash(row.Namespace))
		fmt.Fprintf(w, "  gitea          %s\n", dash(row.Gitea))
		fmt.Fprintf(w, "  groups         %s (members), %s (admins)\n", row.MemberGroup, row.AdminGroup)
		fmt.Fprintf(w, "  delivery       %s\n", dash(row.Delivery))
		fmt.Fprintf(w, "  teams          %s\n", dash(joinComma(row.Teams)))
		printConditions(w, row.Conditions)
		return nil
	},
}

func printConditions(w io.Writer, conds []Condition) {
	if len(conds) == 0 {
		return
	}
	t := helpers.NewTable("CONDITION", "STATUS", "REASON", "MESSAGE")
	for _, c := range conds {
		t.Row(c.Type, c.Status, dash(c.Reason), dash(c.Message))
	}
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, t.Render())
}

func ctx(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func joinComma(v []string) string {
	out := ""
	for i, s := range v {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}
