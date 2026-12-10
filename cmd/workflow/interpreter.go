/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"adhar-io/adhar/platform/workflows/durable"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	sdkclient "go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

var (
	interpKubeconfig string
	interpMetrics    string
	interpHealth     string
)

// interpreterCmd is the durable workflow interpreter (docs/design/0029 §7): one
// process per Kubernetes namespace, run by the TemporalNamespace composition in
// adhar-system as interp-<hash10(ns)>. Hidden: people never run it.
var interpreterCmd = &cobra.Command{
	Use:    "interpreter",
	Hidden: true,
	Short:  "Run the durable workflow interpreter for one namespace (platform use)",
	Args:   cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ns := namespaceFlag
		if ns == "" {
			return errors.New("--namespace is required: an interpreter serves exactly one namespace")
		}
		log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("namespace", ns)
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer stop()

		var rc *rest.Config
		var err error
		if interpKubeconfig != "" {
			rc, err = clientcmd.BuildConfigFromFlags("", interpKubeconfig)
		} else {
			rc, err = rest.InClusterConfig()
		}
		if err != nil {
			return err
		}
		dyn, err := dynamic.NewForConfig(rc)
		if err != nil {
			return err
		}
		kube, err := kubernetes.NewForConfig(rc)
		if err != nil {
			return err
		}
		cfg := durable.ConfigFromEnv(ns)
		// Pinned Worker Versioning (D-20, T6-4): the composition names the build
		// and the role; an unset build id is an unversioned worker.
		ver, err := durable.VersioningFromEnv()
		if err != nil {
			return err
		}
		canvas, code, err := durable.Dial(ctx, cfg, sdkclient.Options{Logger: sdklog.NewStructuredLogger(log)})
		if err != nil {
			return fmt.Errorf("connecting to Temporal: %w", err)
		}
		defer canvas.Close()
		a := &durable.Activities{Namespace: ns, Dynamic: dyn, Kube: kube, Canvas: canvas, Code: code, PlatformImage: cfg.PlatformImage}

		ready := false
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
		mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
			if !ready {
				http.Error(w, "starting", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("ok"))
		})
		health := &http.Server{Addr: interpHealth, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		mm := http.NewServeMux()
		mm.Handle("/metrics", promhttp.Handler())
		metrics := &http.Server{Addr: interpMetrics, Handler: mm, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = health.ListenAndServe() }()
		go func() { _ = metrics.ListenAndServe() }()
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = health.Shutdown(sctx)
			_ = metrics.Shutdown(sctx)
		}()

		w := durable.NewVersionedWorker(a, ver)
		if err := w.Start(); err != nil {
			return fmt.Errorf("starting the worker: %w", err)
		}
		defer w.Stop()
		ready = true
		log.Info("interpreter running", "temporalNamespace", durable.CanvasNamespace(ns), "taskQueue", durable.TaskQueue,
			"deployment", ver.DeploymentName, "buildId", ver.BuildID, "role", ver.Role)
		if ver.Promotes() {
			// Only now that this build polls: new runs start on it from here on,
			// while runs pinned to a previous build stay with that build's
			// draining Deployment.
			go func() { _ = durable.PromoteToCurrent(ctx, canvas, ver, log) }()
		}
		if !ver.RunsWatcher() {
			// A draining build serves the runs pinned to it and nothing else.
			<-ctx.Done()
			return nil
		}
		return (&durable.Watcher{A: a, Log: log}).Run(ctx)
	},
}

var lintFile string

// lintCmd is level C (§7.7) from the terminal and app-ci: the SAME Validate the
// start activity runs, offline, with CEL compiled for real.
var lintCmd = &cobra.Command{
	Use:   "lint -f FILE",
	Short: "Validate a DurableWorkflow document exactly as the interpreter will at start",
	Long: `lint runs the interpreter's own validator on a DurableWorkflow (kind
DurableWorkflow, workflows.adhar.io/v1alpha1) — the same rules, CEL compiled for
real, the same history-size estimate — without a cluster. Exit 1 when it is refused.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		b, err := os.ReadFile(lintFile)
		if err != nil {
			return err
		}
		var doc map[string]any
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return err
		}
		spec, ok := doc["spec"].(map[string]any)
		if !ok {
			return errors.New("the document has no spec")
		}
		raw, _ := json.Marshal(spec)
		s, m, err := durable.ParseSpec(raw)
		if err != nil {
			return err
		}
		v := durable.Validate(s, m)
		hash, _ := durable.SpecHash(spec)
		if outputFlag == "json" {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"specHash": hash, "verdict": v})
		} else {
			for _, d := range v.Errors {
				fmt.Fprintf(stdout, "error   %s: %s\n", d.Path, d.Message)
			}
			for _, d := range v.Warnings {
				fmt.Fprintf(stdout, "warning %s: %s\n", d.Path, d.Message)
			}
			fmt.Fprintf(stdout, "%d activities, ~%d history events at most, spec-hash %s\n", v.Activities, v.Events, hash)
		}
		if !v.OK() {
			cmd.SilenceUsage = true
			return fmt.Errorf("refused: %d error(s)", len(v.Errors))
		}
		return nil
	},
}

func init() {
	interpreterCmd.Flags().StringVar(&interpKubeconfig, "kubeconfig", "", "Kubeconfig for running out of cluster (tests); in cluster the pod's ServiceAccount")
	interpreterCmd.Flags().StringVar(&interpMetrics, "metrics-addr", ":9464", "Prometheus metrics address")
	interpreterCmd.Flags().StringVar(&interpHealth, "health-addr", ":8081", "Health probe address (/healthz, /readyz)")
	lintCmd.Flags().StringVarP(&lintFile, "file", "f", "", "DurableWorkflow YAML")
	_ = lintCmd.MarkFlagRequired("file")
	WorkflowCmd.AddCommand(interpreterCmd, lintCmd)
}
