/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflow

// Durable workflows (Temporal) from `adhar workflow` (design 0029 §8.10).
//
// One rule decides every path. WRITES are Kubernetes request objects —
// DurableRun, DurableApproval, DurableRunAction — created with the caller's
// kubeconfig, their spec.actor filled from SelfSubjectReview, because P5 admits
// a request only when its actor is exactly the API server's userInfo for the
// creating request; the namespace's interpreter then carries it out. READS go
// to the console's read routes (/api/workflows/temporal/*, §8.9) with the
// caller's platform token, which the console exchanges for a Temporal token
// after its own access review. The CLI never holds a Temporal credential and
// has no path that writes to Temporal (INV-T3, D-35).
//
// The existing verbs (list, get, watch, submit, approve, reject, terminate,
// resubmit) gain --engine; a `temporal:NS/SCOPE/WID[/RID]` reference or
// `--from durable/NAME` selects the engine without it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"adhar-io/adhar/cmd/auth"
	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/workflows"
	"adhar-io/adhar/platform/workflows/durable"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Engines.
const (
	engineArgo     = "argo"
	engineTemporal = "temporal"
)

var (
	engineFlag     string
	consoleURLFlag string

	// temporal-only flags on existing verbs
	listDefinition string
	listStatus     string
	listCode       bool
	submitType     string
	submitQueue    string
	submitData     string
)

// connectBFF builds the console read client; replaceable by tests.
var connectBFF = func(cmd *cobra.Command) (*workflows.TemporalBFF, error) {
	cx := ctx(cmd)
	token := strings.TrimSpace(tokenFlag)
	if token == "" {
		t, err := auth.PlatformToken(cx)
		if err != nil {
			return nil, workflows.ErrNoPlatformToken
		}
		token = t
	}
	base := consoleURLFlag
	if base == "" {
		base = os.Getenv("ADHAR_CONSOLE_URL")
	}
	if base == "" {
		_, issuer := auth.PlatformIdentity(cx)
		u, err := workflows.ConsoleURLFromIssuer(issuer)
		if err != nil {
			return nil, err
		}
		base = u
	}
	return workflows.NewTemporalBFF(base, token, &http.Client{Timeout: 0})
}

// temporalVerbs are the existing verbs that also serve durable runs.
var temporalVerbs = map[*cobra.Command]func(*cobra.Command, []string) error{}

func init() {
	temporalVerbs = map[*cobra.Command]func(*cobra.Command, []string) error{
		listCmd: runTemporalList, getCmd: runTemporalGet, watchCmd: runTemporalWatch, submitCmd: runTemporalSubmit,
		approveCmd: runTemporalDecide("approve"), rejectCmd: runTemporalDecide("reject"),
		terminateCmd: runTemporalAction("terminate"), resubmitCmd: runTemporalResubmit,
	}
	for c, fn := range temporalVerbs {
		addFlag(c, "engine", func() {
			c.Flags().StringVar(&engineFlag, "engine", "", "argo or temporal (default: from the reference, else argo)")
		})
		wrapEngine(c, fn)
	}
	addFlag(listCmd, "definition", func() {
		listCmd.Flags().StringVar(&listDefinition, "definition", "", "Temporal: only runs of this DurableWorkflow")
	})
	addFlag(listCmd, "status", func() {
		listCmd.Flags().StringVar(&listStatus, "status", "", "Temporal: Running, Completed, Failed, Canceled, Terminated, TimedOut")
	})
	addFlag(listCmd, "code", func() {
		listCmd.Flags().BoolVar(&listCode, "code", false, "Temporal: code-first runs (namespace <ns>) instead of canvas runs")
	})
	addFlag(submitCmd, "type", func() {
		submitCmd.Flags().StringVar(&submitType, "type", "", "Temporal: a code-first workflow type a DurableWorker declares")
	})
	addFlag(submitCmd, "task-queue", func() {
		submitCmd.Flags().StringVar(&submitQueue, "task-queue", "", "Temporal: the code-first type's task queue")
	})
	addFlag(submitCmd, "parameters-json", func() {
		submitCmd.Flags().StringVar(&submitParamsJSON, "parameters-json", "", "Temporal: a canvas run's parameters as one JSON object of strings (the durable-run catalogue step passes them this way); -p may not repeat a key")
	})
	addFlag(submitCmd, "data", func() {
		submitCmd.Flags().StringVarP(&submitData, "data", "d", "", "Temporal: a code-first run's input, JSON or @file.json")
	})
	WorkflowCmd.PersistentFlags().StringVar(&consoleURLFlag, "console-url", "", "Console origin for durable-run reads (default: $ADHAR_CONSOLE_URL, else derived from your adhar auth login issuer)")
}

// addFlag adds a flag unless the command already has one by that name, so a
// later flag of the Argo verbs never panics at start-up over a duplicate.
func addFlag(c *cobra.Command, name string, add func()) {
	if c.Flags().Lookup(name) == nil {
		add()
	}
}

// wrapEngine routes a verb to its durable implementation when the engine is
// Temporal, and to the verb's own code otherwise.
func wrapEngine(c *cobra.Command, temporal func(*cobra.Command, []string) error) {
	argo := c.RunE
	c.RunE = func(cmd *cobra.Command, args []string) error {
		eng, err := engineOf(cmd, args)
		if err != nil {
			return err
		}
		if eng == engineTemporal {
			return temporal(cmd, args)
		}
		if argo == nil {
			return fmt.Errorf("%s has no Argo form", cmd.Name())
		}
		return argo(cmd, args)
	}
}

// engineOf is --engine, else what the reference says, else argo (§8.10).
func engineOf(cmd *cobra.Command, args []string) (string, error) {
	switch engineFlag {
	case engineArgo, engineTemporal:
		return engineFlag, nil
	case "":
	default:
		return "", fmt.Errorf("--engine %q is neither argo nor temporal", engineFlag)
	}
	if len(args) > 0 && strings.HasPrefix(args[0], workflows.TemporalRefPrefix) {
		return engineTemporal, nil
	}
	if cmd == submitCmd && (strings.HasPrefix(submitFrom, "durable/") || submitType != "") {
		return engineTemporal, nil
	}
	return engineArgo, nil
}

// temporalRef parses a durable run reference argument.
func temporalRef(arg string) (workflows.TemporalRef, error) {
	if !strings.HasPrefix(arg, workflows.TemporalRefPrefix) {
		arg = workflows.TemporalRefPrefix + arg
	}
	r, _, err := workflows.ParseTemporalRef(arg)
	return r, err
}

// actorOf is spec.actor: who the API server says the kubeconfig is. P5 refuses
// a request whose actor differs from the creating request's userInfo in any
// way, so this is the KUBECONFIG's identity — never --token's.
func actorOf(cx context.Context, c *clients) (map[string]any, error) {
	who, err := whoAmI(cx, c.cs)
	if err != nil {
		return nil, err
	}
	a := map[string]any{"username": who.Username}
	if len(who.Groups) > 0 {
		g := make([]any, len(who.Groups))
		for i, x := range who.Groups {
			g[i] = x
		}
		a["groups"] = g
	}
	return a, nil
}

// createRequest creates a request object as the caller.
func createRequest(cx context.Context, c *clients, gvr schema.GroupVersionResource, kind, ns, prefix string, spec map[string]any) (*unstructured.Unstructured, error) {
	actor, err := actorOf(cx, c)
	if err != nil {
		return nil, err
	}
	spec["actor"] = actor
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": durable.Group + "/v1alpha1", "kind": kind,
		"metadata": map[string]any{"generateName": prefix + "-", "namespace": ns,
			"labels": map[string]any{"app.kubernetes.io/managed-by": "adhar-cli"}},
		"spec": spec,
	}}
	out, err := c.dc.Resource(gvr).Namespace(ns).Create(cx, u, metav1.CreateOptions{})
	if err != nil {
		return nil, kubeErr(err, strings.ToLower(kind), ns, prefix)
	}
	return out, nil
}

// requestPhase reads a request's status.
func requestPhase(u *unstructured.Unstructured) (phase, reason, message string) {
	phase, _, _ = unstructured.NestedString(u.Object, "status", "phase")
	reason, _, _ = unstructured.NestedString(u.Object, "status", "reason")
	message, _, _ = unstructured.NestedString(u.Object, "status", "message")
	return
}

// settle waits for the interpreter to act on a request: until its phase is
// not Pending (Accepted, Refused or Done), or the budget runs out. A request
// that is still Pending is not an error: the interpreter may be scaled to
// zero, and its watcher acts when it wakes.
func settle(cx context.Context, c *clients, gvr schema.GroupVersionResource, ns, name string, budget time.Duration, until func(phase string) bool) (*unstructured.Unstructured, error) {
	deadline := now().Add(budget)
	for {
		u, err := c.dc.Resource(gvr).Namespace(ns).Get(cx, name, metav1.GetOptions{})
		if err != nil {
			return nil, kubeErr(err, gvr.Resource, ns, name)
		}
		if p, _, _ := requestPhase(u); until(p) || budget == 0 || now().After(deadline) {
			return u, nil
		}
		select {
		case <-cx.Done():
			return u, cx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// pollEvery is how often a request's status is read; tests shorten it.
var pollEvery = 2 * time.Second

func decided(p string) bool { return p != "" && p != durable.PhasePending }

// reportRequest prints a request's outcome and turns a refusal into an error.
func reportRequest(u *unstructured.Unstructured, what string) error {
	phase, reason, msg := requestPhase(u)
	if machineReadable() {
		return printMachine(u.Object)
	}
	ns, name := u.GetNamespace(), u.GetName()
	switch phase {
	case durable.PhaseRefused:
		return fmt.Errorf("%s %s/%s refused (%s): %s", what, ns, name, reason, msg)
	case "", durable.PhasePending:
		say("%s %s/%s created; the namespace's interpreter has not acted on it yet (it may be waking). `adhar workflow requests list -n %s` shows it.", what, ns, name, ns)
	default:
		say("%s %s/%s %s%s", what, ns, name, strings.ToLower(phase), suffix(reason, msg))
	}
	return nil
}

func suffix(reason, msg string) string {
	switch {
	case reason != "" && msg != "":
		return fmt.Sprintf(" (%s: %s)", reason, oneLine(msg))
	case reason != "":
		return " (" + reason + ")"
	}
	return ""
}

// runExit maps a settled DurableRun's reason to the documented exit codes:
// 0 succeeded, 1 failed, 4 cancelled or terminated, 2 anything else.
func runExit(u *unstructured.Unstructured) error {
	phase, reason, msg := requestPhase(u)
	switch {
	case phase == durable.PhaseRefused:
		return helpers.ExitCode(2, fmt.Errorf("run refused (%s): %s", reason, msg))
	case reason == "Succeeded":
		return nil
	case reason == "Cancelled" || reason == "Terminated":
		return helpers.ExitCode(4, fmt.Errorf("run %s", strings.ToLower(reason)))
	case reason == "Failed" || reason == "TimedOut":
		return helpers.ExitCode(1, fmt.Errorf("run %s: %s", strings.ToLower(reason), oneLine(msg)))
	}
	return helpers.ExitCode(2, fmt.Errorf("run ended %s %s", phase, reason))
}

// jsonArg reads JSON from a literal or @file.
func jsonArg(s string) (map[string]any, error) {
	if s == "" {
		return nil, nil
	}
	b := []byte(s)
	if strings.HasPrefix(s, "@") {
		var err error
		if b, err = os.ReadFile(strings.TrimPrefix(s, "@")); err != nil {
			return nil, err
		}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("not a JSON object: %w", err)
	}
	return m, nil
}

// errNeedsNamespace: Temporal namespaces are per Kubernetes namespace.
var errNeedsNamespace = errors.New("durable runs live in one namespace's Temporal namespaces: pick it with -n (there is no --all-namespaces for them)")
