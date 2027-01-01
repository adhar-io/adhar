/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package apps

import (
	"adhar-io/adhar/globals"
	"context"
	"fmt"
	"time"

	"adhar-io/adhar/cmd/helpers"

	"github.com/spf13/cobra"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// restartCmd restarts an application's workload: the Argo Rollout that the
// canary and blue/green strategies render, or the Deployment of the rolling
// update and recreate strategies (deploymentStrategy in the templates).
var restartCmd = &cobra.Command{
	Use:   "restart [app-name]",
	Short: "Restart an application's pods",
	Long: `Restart an application's pods, the way its deployment strategy replaces them.

A Rollout (canary, blue/green) is restarted through Argo Rollouts (spec.restartAt,
as kubectl argo rollouts restart), which replaces pods a few at a time. A
Deployment is restarted as kubectl rollout restart does: a rolling update keeps
the app available, a Recreate strategy stops every pod first.

Examples:
  adhar application restart my-app
  adhar application restart my-app --namespace=platform-apps`,
	Args: cobra.ExactArgs(1),
	RunE: runRestart,
}

var rolloutsGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}

func runRestart(cmd *cobra.Command, args []string) error {
	appName := args[0]
	ns := namespace
	if ns == "" {
		ns = globals.DefaultEnvironment()
	}

	kubeconfigPath, err := cmd.Root().PersistentFlags().GetString("kubeconfig")
	if err != nil {
		return fmt.Errorf("read kubeconfig flag: %w", err)
	}
	if kubeconfigPath == "" {
		kubeconfigPath = helpers.GetKubeConfigPath()
	}
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return fmt.Errorf("build kubeconfig: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("create kubernetes client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("create kubernetes client: %w", err)
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	kind, err := restartWorkload(ctx, dyn, clientset, ns, appName, time.Now())
	if err != nil {
		return err
	}
	fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Restarting %s in namespace %s", appName, ns)))
	if kind == "Rollout" {
		fmt.Println(helpers.CreateMuted(fmt.Sprintf("   Track it: kubectl -n %s get rollout %s -w", ns, appName)))
	} else {
		fmt.Println(helpers.CreateMuted(fmt.Sprintf("   Track it: kubectl -n %s rollout status deployment/%s", ns, appName)))
	}
	return nil
}

// restartWorkload restarts the application's Rollout, else its Deployment, and
// returns which kind it restarted. Until 2027-01-01 it looked for a Deployment
// only, so it failed with "deployment not found" for every application the
// templates scaffold, because their workload is a Rollout.
func restartWorkload(ctx context.Context, dyn dynamic.Interface, cs kubernetes.Interface, ns, name string, now time.Time) (string, error) {
	stamp := now.UTC().Format(time.RFC3339)
	rollouts := dyn.Resource(rolloutsGVR).Namespace(ns)
	_, err := rollouts.Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		// Argo Rollouts restarts every pod older than restartAt, respecting
		// maxUnavailable, and never touches the pod template (which would
		// start a new canary or blue/green release of the same version).
		patch := fmt.Sprintf(`{"spec":{"restartAt":%q}}`, stamp)
		if _, err := rollouts.Patch(ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
			return "", fmt.Errorf("restart rollout: %w", err)
		}
		return "Rollout", nil
	case !k8serrors.IsNotFound(err):
		// NotFound is also what a cluster without Argo Rollouts answers.
		return "", fmt.Errorf("get rollout: %w", err)
	}

	deployments := cs.AppsV1().Deployments(ns)
	if _, err := deployments.Get(ctx, name, metav1.GetOptions{}); err != nil {
		if k8serrors.IsNotFound(err) {
			return "", fmt.Errorf("no Rollout or Deployment named %q in namespace %q", name, ns)
		}
		return "", fmt.Errorf("get deployment: %w", err)
	}
	// The canonical rolling-restart trigger: stamp the pod template with a
	// restart timestamp so the Deployment controller replaces the pods, in
	// its own strategy (RollingUpdate or Recreate).
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`, stamp)
	if _, err := deployments.Patch(ctx, name, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		return "", fmt.Errorf("restart deployment: %w", err)
	}
	return "Deployment", nil
}
