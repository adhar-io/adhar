// Package gameday is `adhar gameday`: plan, run, watch and decide game days,
// operate the chaos safety lever, and the hidden `step` verbs the game-day step
// library (ClusterWorkflowTemplate adhar-gameday-steps) runs in each pod
// (docs/design/0026 §8, §9; docs/GAMEDAYS.md).
//
// Every verb acts as the PERSON (the caller's kubeconfig): a plan is a GameDay
// object, a run is a Workflow created from the plan's WorkflowTemplate, a
// decision resumes a checkpoint through argo-server as the caller, and the
// safety lever is the adhar-chaos-settings ConfigMap. Nothing here holds a
// privilege of its own.
package gameday

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

var (
	namespaceFlag string
	outputFlag    string
	kubeconfig    string
)

// GameDayCmd is `adhar gameday`.
var GameDayCmd = &cobra.Command{
	Use:     "gameday",
	Aliases: []string{"gamedays", "gd"},
	Short:   "Plan, run and review game days (chaos experiments with a hypothesis)",
	Long: `A game day is a planned, observed experiment on one of a project's
environments: a GameDay plan in the project's home namespace, validated by the
platform and rendered into a workflow made only of vetted chaos steps.
docs/GAMEDAYS.md is the guide.`,
	Example: `  adhar gameday templates                                   # ready-made plans
  adhar gameday plan new first-game-day --app checkout --env test -n shop > plan.yaml
  adhar gameday plan apply -f plan.yaml                     # validated server-side
  adhar gameday plan show checkout-first -n shop            # validation, estimate, targets
  adhar gameday run checkout-first -n shop --wait           # start a run, wait for the verdict
  adhar gameday status gameday-checkout-first-x7k2p -n shop # stages, checkpoints, faults
  adhar gameday approve gameday-checkout-first-x7k2p -n shop --note "stage 1 held"
  adhar gameday abort gameday-checkout-first-x7k2p -n shop --reason "pager went off"
  adhar gameday safety engage --reason "incident INC-42"    # stops every game day
  adhar gameday draft --from-incident INC-42 -n shop        # a draft plan from a post-mortem`,
}

func init() {
	GameDayCmd.PersistentFlags().StringVarP(&namespaceFlag, "namespace", "n", "", "The project's home namespace (where its GameDay plans live)")
	GameDayCmd.PersistentFlags().StringVarP(&outputFlag, "output", "o", "table", "Output format (table, json, yaml)")
	GameDayCmd.PersistentFlags().StringVar(&kubeconfig, "kubeconfig", "", "Path to the kubeconfig (default $KUBECONFIG, then ~/.kube/config)")
	GameDayCmd.AddCommand(planCmd, templatesCmd, runCmd, statusCmd, approveCmd, abortCmd, safetyCmd, draftCmd, stepCmd)
}

type clients struct {
	dyn  dynamic.Interface
	kube kubernetes.Interface
	cfg  *rest.Config
}

// connect resolves --kubeconfig, $KUBECONFIG, ~/.kube/config, and in a pod the
// in-cluster identity (the step library's).
func connect() (*clients, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("could not connect to the cluster: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &clients{dyn: dyn, kube: kube, cfg: cfg}, nil
}

func ctxOf(cmd *cobra.Command) context.Context {
	if cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func needNamespace() (string, error) {
	if namespaceFlag == "" {
		return "", fmt.Errorf("name the project's home namespace with -n (game-day plans live there)")
	}
	return namespaceFlag, nil
}

func printMachine(v any) (bool, error) {
	switch outputFlag {
	case "json":
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return true, err
		}
		fmt.Fprintln(os.Stdout, string(b))
		return true, nil
	case "yaml":
		b, err := yaml.Marshal(v)
		if err != nil {
			return true, err
		}
		fmt.Fprint(os.Stdout, string(b))
		return true, nil
	}
	return false, nil
}
