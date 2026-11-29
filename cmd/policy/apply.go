package policy

import (
	"context"
	"fmt"
	"os"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var (
	applyCmd = &cobra.Command{
		Use:   "apply [policy-file]",
		Short: "Apply a policy through the control plane (or a raw Kyverno file)",
		Long: `Apply a compliance policy.

Default (control-plane) mode creates a CompliancePolicy XR. The
Crossplane control plane reconciles it into Kyverno ValidatingPolicies — the same
declarative path the Adhar Console uses, so a policy request is identical
regardless of entry point.

Power-user mode (--file) applies a raw Kyverno policy manifest (a CEL policy of
policies.kyverno.io: ValidatingPolicy, MutatingPolicy, …, or any Kubernetes
manifest) directly via server-side apply. A legacy kyverno.io ClusterPolicy /
Policy is applied with a warning: Kyverno 1.20 accepts it and enforces nothing.

Examples:
  adhar policy apply --name=baseline --mode=enforce
  adhar policy apply --name=baseline --namespace=team-a
  adhar policy apply --file=my-validatingpolicy.yaml
  adhar policy apply --file=my-validatingpolicy.yaml --dry-run`,
		Args: cobra.MaximumNArgs(1),
		RunE: runApplyPolicy,
	}

	// Apply-specific flags.
	applyName string
	applyMode string
)

func init() {
	applyCmd.Flags().StringVar(&applyName, "name", "", "Name for the compliance policy XR (control-plane mode)")
	applyCmd.Flags().StringVar(&applyMode, "mode", "audit", "Enforcement mode: audit or enforce (control-plane mode)")
}

func runApplyPolicy(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		policyFile = args[0]
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
	defer cancel()
	if ctx == nil {
		ctx = context.Background()
	}

	// Power-user path: apply a raw manifest directly.
	if policyFile != "" {
		return applyPolicyFile(ctx, policyFile)
	}

	// Control-plane path: create a CompliancePolicy XR.
	return applyPolicyXR(ctx)
}

// applyPolicyFile server-side-applies each document in a Kyverno policy file.
func applyPolicyFile(ctx context.Context, file string) error {
	fmt.Println(helpers.TitleStyle.Render("▸ Applying policy manifest: " + file))

	data, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("read policy file: %w", err)
	}
	objs, err := decodeManifests(data)
	if err != nil {
		return err
	}
	if len(objs) == 0 {
		return fmt.Errorf("no manifests found in %s", file)
	}

	dyn, mapper, err := kubeClients()
	if err != nil {
		return unreachable(err)
	}

	for _, obj := range objs {
		if err := applyManifest(ctx, dyn, mapper, obj, namespace, dryRun); err != nil {
			return fmt.Errorf("apply %s/%s: %w", obj.GetKind(), obj.GetName(), err)
		}
		verb := "applied"
		if dryRun {
			verb = "validated (dry-run)"
		}
		fmt.Printf("   ● %s %s/%s\n", verb, obj.GetKind(), obj.GetName())
		if w := legacyKyvernoWarning(obj); w != "" {
			fmt.Println(helpers.CreateWarning("   " + w))
		}
	}
	fmt.Println(helpers.CreateSuccess("Policy manifest applied successfully."))
	return nil
}

// applyPolicyXR creates a CompliancePolicy composite resource.
func applyPolicyXR(ctx context.Context) error {
	if applyName == "" {
		return fmt.Errorf("--name is required (control-plane mode), or use --file to apply a raw policy manifest")
	}
	if applyMode != "audit" && applyMode != "enforce" {
		return fmt.Errorf("--mode must be 'audit' or 'enforce' (got %q)", applyMode)
	}

	ns := namespace
	if ns == "" {
		ns = "default"
	}

	fmt.Println(helpers.TitleStyle.Render(fmt.Sprintf("▸ Creating compliance policy %q (mode: %s, provider: %s)",
		applyName, applyMode, helpers.ActiveProvider())))

	spec := map[string]interface{}{
		// Satisfy the XRD's required top-level compositionSelector as well as the
		// v2 spec.crossplane selector that NewXR adds.
		"compositionSelector": helpers.CompositionSelector("compliance", nil),
		"parameters": map[string]interface{}{
			"displayName":     applyName,
			"policyEngine":    "kyverno",
			"enforcementMode": applyMode,
		},
	}

	xr := helpers.NewXR("CompliancePolicy", applyName, ns, "compliance", nil, spec)

	if dryRun {
		fmt.Println(helpers.CreateMuted("   Dry run — would create CompliancePolicy:"))
		return helpers.PrintYAML(xr.Object)
	}

	if err := helpers.ApplyXR(ctx, "compliancepolicies", xr); err != nil {
		return fmt.Errorf("create compliance policy: %w", err)
	}

	fmt.Println(helpers.CreateSuccess(fmt.Sprintf("CompliancePolicy %s created in namespace %s", applyName, ns)))
	fmt.Println(helpers.CreateMuted("   The control plane will reconcile it into Kyverno ValidatingPolicies."))
	return nil
}

// legacyKyvernoWarning is a warning for a kyverno.io ClusterPolicy/Policy, which
// the API server still accepts and Kyverno 1.20 no longer enforces; "" otherwise.
func legacyKyvernoWarning(obj *unstructured.Unstructured) string {
	gvk := obj.GroupVersionKind()
	if gvk.Group != "kyverno.io" || (gvk.Kind != "ClusterPolicy" && gvk.Kind != "Policy") {
		return ""
	}
	return fmt.Sprintf("%s %s is a legacy kyverno.io policy: Kyverno 1.20 accepts it and enforces NOTHING. Rewrite it as a policies.kyverno.io/v1 ValidatingPolicy / MutatingPolicy / GeneratingPolicy / ImageValidatingPolicy.", gvk.Kind, obj.GetName())
}
