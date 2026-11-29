package policy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var (
	deleteCmd = &cobra.Command{
		Use:   "delete <policy-name>",
		Short: "Delete a Kyverno policy or a compliance-policy XR",
		Long: `Delete a policy by name.

By default the cluster-wide Kyverno policy of that name is deleted, whichever CEL
type it is (ValidatingPolicy, ImageValidatingPolicy, MutatingPolicy,
GeneratingPolicy, DeletingPolicy). --kind names the type when two share a name,
selects a Namespaced type (with --namespace), or removes a legacy kyverno.io
ClusterPolicy/Policy, which Kyverno 1.20 no longer enforces.

With --xr the named CompliancePolicy is deleted instead, so the control plane
garbage-collects the policies it composed.

Examples:
  adhar policy delete baseline-require-limits
  adhar policy delete baseline-require-limits --kind=ClusterPolicy
  adhar policy delete team-quota --kind=NamespacedValidatingPolicy --namespace=team-a
  adhar policy delete baseline --xr
  adhar policy delete baseline --xr --namespace=team-a`,
		Args: cobra.ExactArgs(1),
		RunE: runDeletePolicy,
	}

	deleteXR   bool
	deleteKind string
)

func init() {
	deleteCmd.Flags().BoolVar(&deleteXR, "xr", false, "Delete the CompliancePolicy XR instead of a Kyverno policy")
	deleteCmd.Flags().StringVar(&deleteKind, "kind", "", "Policy kind (e.g. ValidatingPolicy, NamespacedMutatingPolicy, ClusterPolicy); default: whichever cluster-wide CEL policy has the name")
}

// compliancePolicyGVR mirrors the XRD plural.
var compliancePolicyGVR = schema.GroupVersionResource{
	Group: "platform.adhar.io", Version: "v1alpha1", Resource: "compliancepolicies",
}

func runDeletePolicy(cmd *cobra.Command, args []string) error {
	name := args[0]

	dyn, err := getDynamicClient()
	if err != nil {
		return unreachable(err)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	if ctx == nil {
		ctx = context.Background()
	}

	if deleteXR {
		ns := namespace
		if ns == "" {
			ns = "default"
		}
		helpers.Printf("✖ Deleting CompliancePolicy %s (namespace %s)...\n", name, ns)
		if err := dyn.Resource(compliancePolicyGVR).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("delete compliance policy %s: %w", name, err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("CompliancePolicy %s deleted", name)))
		return nil
	}

	kind, ns, err := resolvePolicyForDelete(ctx, dyn, name, deleteKind, namespace)
	if err != nil {
		return err
	}
	ri := dynamic.ResourceInterface(dyn.Resource(kind.GVR))
	where := ""
	if kind.Namespaced {
		ri = dyn.Resource(kind.GVR).Namespace(ns)
		where = " (namespace " + ns + ")"
	}
	helpers.Printf("✖ Deleting Kyverno %s %s%s...\n", kind.Kind, name, where)
	if err := ri.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("delete %s %s: %w", kind.Kind, name, err)
	}
	fmt.Println(helpers.CreateSuccess(fmt.Sprintf("%s %s deleted", kind.Kind, name)))
	return nil
}

// resolvePolicyForDelete picks the policy to delete. With --kind it is that kind
// (namespaced kinds in ns, "default" when none is given). Without, it is the ONE
// cluster-wide CEL policy carrying the name; two kinds sharing it is refused rather
// than guessed, and a name only a legacy ClusterPolicy carries is pointed at
// --kind=ClusterPolicy, so a typo never deletes the wrong thing.
func resolvePolicyForDelete(ctx context.Context, dyn dynamic.Interface, name, kindName, ns string) (helpers.KyvernoPolicyKind, string, error) {
	if kindName != "" {
		k, ok := helpers.FindKyvernoPolicyKind(kindName)
		if !ok {
			return helpers.KyvernoPolicyKind{}, "", fmt.Errorf("unknown Kyverno policy kind %q", kindName)
		}
		if k.Namespaced && ns == "" {
			ns = "default"
		}
		return k, ns, nil
	}
	var found []helpers.KyvernoPolicyKind
	for _, k := range helpers.KyvernoPolicyKinds {
		if k.Namespaced {
			continue
		}
		if _, err := dyn.Resource(k.GVR).Get(ctx, name, metav1.GetOptions{}); err == nil {
			found = append(found, k)
		}
	}
	switch len(found) {
	case 1:
		return found[0], "", nil
	case 0:
		for _, k := range helpers.LegacyKyvernoPolicyKinds {
			if !k.Namespaced {
				if _, err := dyn.Resource(k.GVR).Get(ctx, name, metav1.GetOptions{}); err == nil {
					return helpers.KyvernoPolicyKind{}, "", fmt.Errorf("%s is a legacy kyverno.io %s, which Kyverno 1.20 no longer enforces; delete it with --kind=%s", name, k.Kind, k.Kind)
				}
			}
		}
		return helpers.KyvernoPolicyKind{}, "", fmt.Errorf("no cluster-wide Kyverno policy named %s (a namespaced one needs --kind and --namespace)", name)
	default:
		var kinds []string
		for _, k := range found {
			kinds = append(kinds, k.Kind)
		}
		return helpers.KyvernoPolicyKind{}, "", fmt.Errorf("%s names a %s; say which with --kind", name, strings.Join(kinds, " and a "))
	}
}
