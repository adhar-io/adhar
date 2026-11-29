package policy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

var (
	exportCmd = &cobra.Command{
		Use:   "export [policy-name]",
		Short: "Export cluster-wide Kyverno policies to YAML",
		Long: `Export the cluster-wide Kyverno policies (the CEL types of
policies.kyverno.io/v1: ValidatingPolicy, ImageValidatingPolicy, MutatingPolicy,
GeneratingPolicy, DeletingPolicy) from the cluster to YAML. Server-managed fields
(status, managedFields, resourceVersion, uid, …) are stripped so the output is
re-appliable. Legacy kyverno.io ClusterPolicies are not exported: Kyverno 1.20
does not enforce them, so re-applying one would restore nothing.

With --dir=- (or --stdout) the YAML is printed to stdout; otherwise one file per
policy is written to --dir, named <name>.yaml (<name>.<kind>.yaml when policies
of two kinds share a name).

Examples:
  adhar policy export --all
  adhar policy export baseline-require-limits
  adhar policy export --all --dir=./policies
  adhar policy export --all --stdout`,
		Args: cobra.MaximumNArgs(1),
		RunE: runExportPolicy,
	}

	exportDir    string
	exportAll    bool
	exportStdout bool
)

func init() {
	exportCmd.Flags().StringVarP(&exportDir, "dir", "d", "./policies", "Export directory")
	exportCmd.Flags().BoolVarP(&exportAll, "all", "a", false, "Export all policies")
	exportCmd.Flags().BoolVar(&exportStdout, "stdout", false, "Print to stdout instead of writing files")
}

func runExportPolicy(cmd *cobra.Command, args []string) error {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if name == "" && !exportAll {
		return fmt.Errorf("policy name is required, or use --all")
	}

	dyn, err := getDynamicClient()
	if err != nil {
		return unreachable(err)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	if ctx == nil {
		ctx = context.Background()
	}

	items, err := exportedPolicies(ctx, dyn, name)
	if err != nil {
		return err
	}

	if len(items) == 0 {
		fmt.Println(helpers.CreateMuted("   No Kyverno policies to export."))
		return nil
	}

	toStdout := exportStdout || exportDir == "-"
	if !toStdout {
		if err := os.MkdirAll(exportDir, 0o755); err != nil {
			return fmt.Errorf("create export dir: %w", err)
		}
	}

	for i := range items {
		cleanForExport(&items[i])
		out, err := yaml.Marshal(items[i].Object)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", items[i].GetName(), err)
		}
		if toStdout {
			helpers.Println("---")
			fmt.Print(string(out))
			continue
		}
		path := filepath.Join(exportDir, exportFileName(items, i))
		if err := os.WriteFile(path, out, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		fmt.Printf("   ● exported %s -> %s\n", items[i].GetName(), path)
	}

	if !toStdout {
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Exported %d policy/policies to %s", len(items), exportDir)))
	}
	return nil
}

// cleanForExport strips server-managed metadata and status so the manifest is
// re-appliable.
func cleanForExport(obj *unstructured.Unstructured) {
	unstructured.RemoveNestedField(obj.Object, "status")
	unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(obj.Object, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(obj.Object, "metadata", "uid")
	unstructured.RemoveNestedField(obj.Object, "metadata", "generation")
	unstructured.RemoveNestedField(obj.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(obj.Object, "metadata", "selfLink")
	unstructured.RemoveNestedField(obj.Object, "metadata", "annotations", "kubectl.kubernetes.io/last-applied-configuration")
}

// exportedPolicies reads the named cluster-wide CEL policy (every kind carrying the
// name) or, with no name, all of them. A kind whose CRD is absent is skipped.
func exportedPolicies(ctx context.Context, dyn dynamic.Interface, name string) ([]unstructured.Unstructured, error) {
	var items []unstructured.Unstructured
	for _, k := range helpers.KyvernoPolicyKinds {
		if k.Namespaced {
			continue
		}
		if name != "" {
			obj, err := dyn.Resource(k.GVR).Get(ctx, name, metav1.GetOptions{})
			if err == nil {
				items = append(items, *obj)
			} else if !apierrors.IsNotFound(err) && !crdMissing(err) {
				return nil, fmt.Errorf("get %s %s: %w", k.Kind, name, err)
			}
			continue
		}
		list, err := dyn.Resource(k.GVR).List(ctx, metav1.ListOptions{})
		if err != nil {
			if crdMissing(err) {
				continue
			}
			return nil, fmt.Errorf("list %s: %w", k.Kind, err)
		}
		items = append(items, list.Items...)
	}
	if name != "" && len(items) == 0 {
		return nil, fmt.Errorf("no cluster-wide Kyverno policy named %s", name)
	}
	return items, nil
}

// exportFileName is <name>.yaml, or <name>.<kind>.yaml when another exported
// policy of a different kind has the same name (one file must not overwrite the
// other).
func exportFileName(items []unstructured.Unstructured, i int) string {
	for j := range items {
		if j != i && items[j].GetName() == items[i].GetName() {
			return items[i].GetName() + "." + strings.ToLower(items[i].GetKind()) + ".yaml"
		}
	}
	return items[i].GetName() + ".yaml"
}
