package policy

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
)

var (
	listCmd = &cobra.Command{
		Use:   "list",
		Short: "List current policies",
		Long: `List the Kyverno policies applied to the platform: the CEL policy types of
policies.kyverno.io/v1 (ValidatingPolicy, ImageValidatingPolicy, MutatingPolicy,
GeneratingPolicy, DeletingPolicy and their Namespaced variants), read via the
dynamic client.

Kyverno 1.20 removed the legacy engine: a kyverno.io ClusterPolicy or Policy is
still accepted by the API server but enforces nothing. They are not listed; if
any remain, a note says how many, so a cluster is never mistaken for guarded.

Examples:
  adhar policy list                     # All Kyverno policies
  adhar policy list --namespace=prod    # Namespaced policies in prod (cluster-wide ones too)
  adhar policy list --type=validating   # Only ValidatingPolicy / NamespacedValidatingPolicy`,
		RunE: runListPolicies,
	}

	// List specific flags
	showDetails bool
	filterType  string
	output      string
)

func init() {
	listCmd.Flags().BoolVarP(&showDetails, "detailed", "d", false, "Show detailed policy information")
	listCmd.Flags().StringVarP(&filterType, "type", "t", "", "Filter by policy type (validating, imagevalidating, mutating, generating, deleting)")
	listCmd.Flags().StringVarP(&output, "output", "o", "table", "Output format: table, json, yaml")
}

type policyRow struct {
	Kind       string
	Name       string
	Namespace  string
	Background string
	Action     string
	Ready      string
	Age        string
}

// listedKinds are the policy kinds `adhar policy list` reads, narrowed by --type:
// "validating" matches ValidatingPolicy and NamespacedValidatingPolicy, not
// ImageValidatingPolicy.
func listedKinds(filter string) []helpers.KyvernoPolicyKind {
	f := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(filter), "policy"))
	var out []helpers.KyvernoPolicyKind
	for _, k := range helpers.KyvernoPolicyKinds {
		base := strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(k.Kind), "namespaced"), "policy")
		if f == "" || f == base || f == strings.ToLower(strings.TrimSuffix(k.Kind, "Policy")) {
			out = append(out, k)
		}
	}
	return out
}

func runListPolicies(cmd *cobra.Command, args []string) error {
	fmt.Println(helpers.TitleStyle.Render("▸ Kyverno Policies"))

	kinds := listedKinds(filterType)
	if len(kinds) == 0 {
		return fmt.Errorf("unknown policy type %q: use validating, imagevalidating, mutating, generating or deleting", filterType)
	}

	dyn, err := getDynamicClient()
	if err != nil {
		return unreachable(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rows, notes, err := collectPolicyRows(ctx, dyn, kinds, namespace)
	if err != nil {
		return err
	}

	if output == "json" {
		return helpers.PrintJSON(rows)
	}
	if output == "yaml" {
		return helpers.PrintYAML(rows)
	}

	if len(rows) == 0 {
		fmt.Println(helpers.CreateMuted("   No Kyverno policies found"))
	} else {
		t := helpers.NewTable("KIND", "NAME", "NAMESPACE", "ACTION", "READY", "AGE")
		for _, r := range rows {
			ns := r.Namespace
			if ns == "" {
				ns = "<cluster>"
			}
			t.Row(r.Kind, r.Name, ns, r.Action, r.Ready, r.Age)
		}
		fmt.Println(t.Render())
	}

	for _, n := range notes {
		fmt.Println(helpers.CreateMuted("   " + n))
	}
	return nil
}

// collectPolicyRows lists every given kind (namespaced kinds in ns, all namespaces
// when ns is empty) and counts the legacy kyverno.io policies Kyverno no longer
// enforces. A kind whose CRD is absent becomes a note, never an error: the CEL
// CRDs arrive with Kyverno 1.14+, and a cluster without Kyverno has none.
func collectPolicyRows(ctx context.Context, dyn dynamic.Interface, kinds []helpers.KyvernoPolicyKind, ns string) ([]policyRow, []string, error) {
	var rows []policyRow
	var notes []string
	missing := 0
	for _, k := range kinds {
		ri := dynamic.ResourceInterface(dyn.Resource(k.GVR))
		if k.Namespaced {
			ri = dyn.Resource(k.GVR).Namespace(ns)
		}
		list, err := ri.List(ctx, metav1.ListOptions{})
		if err != nil {
			if crdMissing(err) {
				missing++
				continue
			}
			return nil, nil, fmt.Errorf("failed to list %s: %w", k.Kind, err)
		}
		for _, p := range list.Items {
			rows = append(rows, policyRowFrom(k.Kind, p.Object, p.GetName(), p.GetNamespace(), p.GetCreationTimestamp().Time))
		}
	}
	if missing == len(kinds) {
		notes = append(notes, "Kyverno policy CRDs (policies.kyverno.io) not installed (Kyverno not present)")
	}

	legacy := 0
	for _, k := range helpers.LegacyKyvernoPolicyKinds {
		if list, err := dyn.Resource(k.GVR).Namespace("").List(ctx, metav1.ListOptions{}); err == nil {
			legacy += len(list.Items)
		}
	}
	if legacy > 0 {
		notes = append(notes, fmt.Sprintf("%d legacy kyverno.io ClusterPolicy/Policy object(s) remain; Kyverno 1.20 does not enforce them (adhar policy delete <name> --kind=ClusterPolicy)", legacy))
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Kind != rows[j].Kind {
			return rows[i].Kind < rows[j].Kind
		}
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].Name < rows[j].Name
	})
	return rows, notes, nil
}

// crdMissing reports whether a List error is just an absent CRD.
func crdMissing(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsNotFound(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "could not find") || strings.Contains(msg, "no matches for kind")
}

func policyRowFrom(kind string, obj map[string]interface{}, name, ns string, created time.Time) policyRow {
	return policyRow{
		Kind:       kind,
		Name:       name,
		Namespace:  ns,
		Background: fmt.Sprintf("%t", helpers.KyvernoPolicyBackground(obj)),
		Action:     helpers.KyvernoPolicyAction(obj),
		Ready:      helpers.KyvernoPolicyReady(obj),
		Age:        policyAge(created),
	}
}

func policyAge(t time.Time) string {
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
