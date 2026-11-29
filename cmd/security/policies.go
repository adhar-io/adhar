package security

import (
	"context"
	"fmt"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
)

var policiesCmd = &cobra.Command{
	Use:   "policies",
	Short: "List Kyverno security policies and their status",
	Long: `List the cluster-wide Kyverno policies enforcing security on the platform
(the CEL types of policies.kyverno.io/v1: ValidatingPolicy,
ImageValidatingPolicy, MutatingPolicy, GeneratingPolicy, DeletingPolicy)
together with their Ready status, action (Audit/Deny/Warn) and rule count
(validations, mutations, …). Read-only — apply/manage policies via 'adhar policy'.

Kyverno 1.20 removed the legacy engine, so a kyverno.io ClusterPolicy enforces
nothing; any that remain are counted in a note, not listed as protection.

Examples:
  adhar security policies
  adhar security policies --output=json`,
	RunE: runPolicies,
}

type securityPolicyRow struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Action     string `json:"action"`
	Background bool   `json:"background"`
	Rules      int    `json:"rules"`
	Ready      string `json:"ready"`
	Age        string `json:"age"`
}

func runPolicies(cmd *cobra.Command, args []string) error {
	fmt.Println(helpers.TitleStyle.Render("⛨ Security Policies (Kyverno)"))

	dyn, err := getDynamicClient()
	if err != nil {
		return unreachable(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rows, legacy, installed, err := collectSecurityPolicies(ctx, dyn)
	if err != nil {
		return err
	}
	if !installed {
		fmt.Println(helpers.CreateMuted("   Kyverno policy CRDs (policies.kyverno.io) not installed (Kyverno not present)."))
		return nil
	}
	legacyNote := func() {
		if legacy > 0 {
			fmt.Println(helpers.CreateMuted(fmt.Sprintf("   %d legacy kyverno.io ClusterPolicy object(s) remain; Kyverno 1.20 does not enforce them.", legacy)))
		}
	}

	if output == "json" {
		return helpers.PrintJSON(rows)
	}
	if output == "yaml" {
		return helpers.PrintYAML(rows)
	}

	if len(rows) == 0 {
		fmt.Println(helpers.CreateMuted("   No Kyverno policies found."))
		legacyNote()
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tACTION\tRULES\tBACKGROUND\tREADY\tAGE")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%d\t%t\t%s\t%s\n",
			truncate(r.Name, 40), r.Action, r.Rules, r.Background, r.Ready, r.Age)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	legacyNote()
	return nil
}

// collectSecurityPolicies lists the cluster-wide CEL policy kinds as rows and
// counts the legacy kyverno.io ClusterPolicies Kyverno 1.20 no longer enforces
// (counted, never listed as protection). installed is false when no CEL policy
// CRD answers (Kyverno absent).
func collectSecurityPolicies(ctx context.Context, dyn dynamic.Interface) ([]securityPolicyRow, int, bool, error) {
	var rows []securityPolicyRow
	missing, kinds := 0, 0
	for _, k := range helpers.KyvernoPolicyKinds {
		if k.Namespaced {
			continue
		}
		kinds++
		list, err := dyn.Resource(k.GVR).List(ctx, metav1.ListOptions{})
		if err != nil {
			if crdMissing(err) {
				missing++
				continue
			}
			return nil, 0, false, fmt.Errorf("list %s: %w", k.Kind, err)
		}
		for _, item := range list.Items {
			rows = append(rows, securityPolicyRowFrom(k.Kind, item.Object, item.GetName(), item.GetCreationTimestamp().Time))
		}
	}
	if missing == kinds {
		return nil, 0, false, nil
	}
	legacy := 0
	for _, k := range helpers.LegacyKyvernoPolicyKinds {
		if k.Namespaced {
			continue
		}
		if list, err := dyn.Resource(k.GVR).List(ctx, metav1.ListOptions{}); err == nil {
			legacy += len(list.Items)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Name != rows[j].Name {
			return rows[i].Name < rows[j].Name
		}
		return rows[i].Kind < rows[j].Kind
	})
	return rows, legacy, true, nil
}

func securityPolicyRowFrom(kind string, obj map[string]interface{}, name string, created time.Time) securityPolicyRow {
	return securityPolicyRow{
		Kind:       kind,
		Name:       name,
		Action:     helpers.KyvernoPolicyAction(obj),
		Background: helpers.KyvernoPolicyBackground(obj),
		Rules:      helpers.KyvernoPolicyRules(obj),
		Ready:      helpers.KyvernoPolicyReady(obj),
		Age:        age(created),
	}
}

func age(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
