package cluster

import (
	"fmt"

	"github.com/spf13/cobra"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/providers/gcp"
)

// gkeTokenCmd is the credential plugin a GKE kubeconfig runs when gcloud's
// gke-gcloud-auth-plugin is not installed (platform/providers/gcp/
// exec_credential.go). It is called by kubectl and client-go, not by people,
// so it is hidden and writes nothing but the ExecCredential to stdout.
var gkeTokenCmd = &cobra.Command{
	Use:    "gke-token",
	Short:  "Print a GKE ExecCredential (kubeconfig credential plugin)",
	Hidden: true,
	Args:   cobra.NoArgs,
	// stdout IS the credential: no banner, no footer, logs to stderr. With the
	// banner client-go failed to decode the ExecCredential.
	Annotations: map[string]string{helpers.AnnotationPlainOutput: "true"},
	RunE: func(cmd *cobra.Command, _ []string) error {
		out, err := gcp.GKEExecCredential(cmd.Context())
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(out))
		return err
	},
}

func init() {
	ClusterCmd.AddCommand(gkeTokenCmd)
}
