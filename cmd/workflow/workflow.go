/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package workflow is `adhar workflow`: the platform's Argo Workflows runs,
// templates and schedules from the terminal (design 0026 §9) — the same
// objects and the same actions as the console's Workflows area, with nothing
// invented beside them.
//
// Two paths, one person. Everything that is a Kubernetes object — list,
// get, watch, submit, stop, suspend, resume, terminate, resubmit, delete,
// logs, crons — goes through the caller's kubeconfig. What only argo-server
// serves — retry, memoized resubmit, approve/reject and the archive — goes
// through the console's gate with the caller's platform token
// (platform/workflows.ArgoGate): the console asks the caller's Kubernetes RBAC
// and the approver rule first, then calls argo-server for them. The CLI never
// reaches argo-server itself for these: the API server's service proxy needs
// `services/proxy`, and argo-server applies no approver rule (design 0026
// drift 19).
package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"adhar-io/adhar/cmd/auth"
	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/workflows"

	"github.com/spf13/cobra"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

// via is how the CLI signs the decisions it records on approval nodes; the
// console signs "Adhar console".
const via = "adhar CLI"

// exitNeedsToken is the exit code of an argo-server action whose caller has no
// platform token the console accepts (design 0026 §9).
const exitNeedsToken = 3

var (
	namespaceFlag string
	outputFlag    string
	tokenFlag     string

	// now is the clock, replaceable by tests.
	now = time.Now
	// stdout is where every command writes, replaceable by tests.
	stdout io.Writer = os.Stdout
)

// argoAPI is what the commands use of argo-server, through the console's gate
// (workflows.ArgoGate).
type argoAPI interface {
	Retry(ctx context.Context, namespace, name string, o workflows.RetryOptions) (*workflows.GateRun, error)
	ResubmitMemoized(ctx context.Context, namespace, name string, params map[string]string) (*workflows.GateRun, error)
	Decide(ctx context.Context, namespace, name, nodeID, decision, comment string) (*workflows.GateDecision, error)
	ArchiveList(ctx context.Context, q workflows.ArchiveQuery) ([]unstructured.Unstructured, string, error)
	ArchiveGet(ctx context.Context, namespace, uid string) (*unstructured.Unstructured, error)
	ArchiveRetry(ctx context.Context, namespace, uid string, o workflows.RetryOptions) (*workflows.GateRun, error)
	ArchiveResubmit(ctx context.Context, namespace, uid string, memoized bool, params map[string]string) (*workflows.GateRun, error)
}

// clients are what a command talks to. argo is built on first use, so a
// command that needs only the kubeconfig never fails for want of a platform
// sign-in.
type clients struct {
	dc        dynamic.Interface
	cs        kubernetes.Interface
	cfg       *rest.Config
	namespace string // the kubeconfig context's namespace, "" when unset
	argo      argoAPI
}

// connect is replaceable by tests, which hand in fake clients.
var connect = func(cmd *cobra.Command) (*clients, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kc, _ := cmd.Flags().GetString("kubeconfig"); kc != "" {
		rules.ExplicitPath = kc
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{})
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("could not connect to the cluster (is it running? try `adhar up`): %w", err)
	}
	// client-go answers "default" for a context that names no namespace;
	// no workflow runs there on this platform, so that means "not set".
	ns, _, _ := cc.Namespace()
	if ns == "default" {
		ns = ""
	}
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create dynamic client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}
	return &clients{dc: dc, cs: cs, cfg: cfg, namespace: ns}, nil
}

// argoGate returns the console's gate for this caller.
func (c *clients) argoGate(cx context.Context) (argoAPI, error) {
	if c.argo != nil {
		return c.argo, nil
	}
	a, err := connectGate(cx)
	if err != nil {
		return nil, err
	}
	c.argo = a
	return a, nil
}

// connectGate builds the console gate from the caller's platform token
// (--token, else `adhar auth login`'s session) and the console's origin;
// replaceable by tests.
var connectGate = func(cx context.Context) (argoAPI, error) {
	token, err := platformToken(cx, workflows.ErrNoGateToken)
	if err != nil {
		return nil, err
	}
	base, err := consoleURL(cx)
	if err != nil {
		return nil, err
	}
	return workflows.NewArgoGate(base, token, nil)
}

// platformToken is --token, else the platform session's access token; none is
// `missing`.
func platformToken(cx context.Context, missing error) (string, error) {
	if t := strings.TrimSpace(tokenFlag); t != "" {
		return t, nil
	}
	t, err := auth.PlatformToken(cx)
	if err != nil || strings.TrimSpace(t) == "" {
		return "", missing
	}
	return t, nil
}

// consoleURL is --console-url, else $ADHAR_CONSOLE_URL, else derived from the
// platform sign-in's issuer (https://keycloak.<host> → https://console.<host>).
func consoleURL(cx context.Context) (string, error) {
	if consoleURLFlag != "" {
		return consoleURLFlag, nil
	}
	if u := os.Getenv("ADHAR_CONSOLE_URL"); u != "" {
		return u, nil
	}
	_, issuer := auth.PlatformIdentity(cx)
	return workflows.ConsoleURLFromIssuer(issuer)
}

// argoErr turns "no platform token the console accepts" into exit 3 (design
// 0026 §9) — there is no sign-in, or the console refused the token (expired,
// or not one issued to the CLI) — and leaves every other error alone: a
// refusal of the ACTION (the caller's RBAC, the approver rule) is the console
// saying no, not a token problem.
func argoErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, workflows.ErrNoGateToken) {
		return helpers.ExitCode(exitNeedsToken, err)
	}
	var ge *workflows.GateError
	if errors.As(err, &ge) && ge.Status == http.StatusUnauthorized {
		return helpers.ExitCode(exitNeedsToken, err)
	}
	return err
}

// argoFail is argoErr, except that "no platform token" is first checked
// against whether argo-server exists at all: on a cluster without the
// argo-workflows package (the local profile's default) a caller would
// otherwise be told to sign in for a server that is not there. Only a definite
// NotFound changes the answer; a caller who may not read Services keeps the
// sign-in message.
func (c *clients) argoFail(cx context.Context, err error) error {
	if errors.Is(err, workflows.ErrNoGateToken) && c.cs != nil {
		_, gerr := c.cs.CoreV1().Services(globals.AdharSystemNamespace).Get(cx, workflows.ArgoServerService, metav1.GetOptions{})
		if apierrors.IsNotFound(gerr) {
			return fmt.Errorf("argo-server is not running on this cluster (no Service %s/%s; the argo-workflows package is off), so retry, approvals and the archive are unavailable here",
				globals.AdharSystemNamespace, workflows.ArgoServerService)
		}
	}
	return argoErr(err)
}

// WorkflowCmd is `adhar workflow`.
var WorkflowCmd = &cobra.Command{
	Use:     "workflow",
	Aliases: []string{"wf", "workflows"},
	Short:   "Run, watch and operate workflows on both engines: Argo Workflows and durable (Temporal)",
	Long: `Workflows run on one of two engines behind the same verbs. Argo Workflows runs
pod-per-step work started from saved WorkflowTemplates: ops automation, approvals,
batch orchestration and game days. The durable engine (Temporal) runs what must
survive restarts and wait for days: canvas definitions ("adhar workflow durable",
run by the platform's interpreter) and code-first workflows a team's own worker
runs ("adhar workflow worker"). Pick the engine with --engine, or let the
reference choose it (temporal:NS/SCOPE/WID, --from durable/NAME). Templates and schedules
are declared in Git; this command starts runs from them, watches them, decides
their approvals, stops, retries and resubmits them, and reads their history —
the same actions the console's Workflows area offers, on the same objects.

Runs, templates and schedules are read and changed with your kubeconfig, as you.
Retry, memoized resubmit, approve/reject and the archive are served only by
argo-server; the CLI asks the console for them with your platform sign-in
(` + "`adhar auth login`" + `), and the console checks your Kubernetes rights in the
run's namespace — and, for an approval, that you are one of its approvers —
before argo-server acts. Without a sign-in (or --token "$(adhar auth token)"),
or with one the console no longer accepts, those commands exit 3.

A run is named NAME or NAMESPACE/NAME. The namespace defaults to -n, then the
kubeconfig context's namespace, then the ` + globals.DefaultEnvironment() + ` environment.

Exit codes of watch and submit --wait: 0 succeeded, 1 failed, 2 error,
4 stopped or terminated, 3 an argo-server action without a usable token.

Examples:
  adhar workflow list -A --phase Failed           # failed runs everywhere you can see
  adhar workflow submit --from template/nightly-report -p env=test --watch
  adhar workflow get nightly-report-x7k2p         # the run as a tree, per node
  adhar workflow logs nightly-report-x7k2p --node render -f
  adhar workflow approve release-x7k2p --node approve --comment "LGTM"
  adhar workflow stop nightly-report-x7k2p        # exit handlers still run
  adhar workflow retry nightly-report-x7k2p       # failed nodes only
  adhar workflow archive list -n team-dev --since 7d
  adhar workflow cron list`,
}

func init() {
	WorkflowCmd.PersistentFlags().StringVarP(&namespaceFlag, "namespace", "n", "", "Namespace (default: the kubeconfig context's, then the "+globals.DefaultEnvironment()+" environment)")
	WorkflowCmd.PersistentFlags().StringVarP(&outputFlag, "output", "o", "table", "Output format (table, json, yaml)")
	WorkflowCmd.PersistentFlags().StringVar(&tokenFlag, "token", "", "Platform token for the actions that go through the console (default: your `adhar auth login` session; e.g. \"$(adhar auth token)\")")

	WorkflowCmd.AddCommand(listCmd, getCmd, watchCmd, submitCmd, logsCmd,
		stopCmd, suspendCmd, resumeCmd, terminateCmd, deleteCmd,
		retryCmd, resubmitCmd, approveCmd, rejectCmd, archiveCmd, cronCmd)
	silenceUsageOnceParsed(WorkflowCmd)
}

// silenceUsageOnceParsed: once flags and arguments parsed, an error is about
// the cluster or the run, and forty lines of usage above it bury it.
func silenceUsageOnceParsed(parent *cobra.Command) {
	for _, c := range parent.Commands() {
		if run := c.RunE; run != nil {
			c.RunE = func(cmd *cobra.Command, args []string) error {
				cmd.SilenceUsage = true
				return run(cmd, args)
			}
		}
		silenceUsageOnceParsed(c)
	}
}

func ctx(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

// namespaceOf is where the command looks.
func (c *clients) namespaceOf() string {
	if namespaceFlag != "" {
		return namespaceFlag
	}
	if c.namespace != "" {
		return c.namespace
	}
	return globals.DefaultEnvironment()
}

// parseRef accepts NAME or NAMESPACE/NAME (the console's deep-link form).
func parseRef(ref, defaultNamespace string) (namespace, name string) {
	if ns, n, ok := strings.Cut(ref, "/"); ok && ns != "" && n != "" {
		return ns, n
	}
	return defaultNamespace, ref
}

// reread reads the run an action through the gate created or changed, as the
// caller, so the output shows it as list and get do; when it cannot be read
// (yet), it is what the console reported. The console's warning travels along.
func (c *clients) reread(cx context.Context, r *workflows.GateRun) *unstructured.Unstructured {
	out := r.Object()
	if c.dc != nil {
		if wf, err := c.dc.Resource(workflows.WorkflowGVR).Namespace(r.Namespace).Get(cx, r.Name, metav1.GetOptions{}); err == nil {
			out = wf
		}
	}
	if r.Warning != "" {
		anns := out.GetAnnotations()
		if anns == nil {
			anns = map[string]string{}
		}
		anns[gateWarning] = r.Warning
		out.SetAnnotations(anns)
	}
	return out
}

// gateWarning carries the console's warning from reread to warn; it never
// leaves the process.
const gateWarning = "adhar.io/cli-gate-warning"

// warn prints the console's warning about an action that took.
func warn(wf *unstructured.Unstructured) {
	if w := wf.GetAnnotations()[gateWarning]; w != "" {
		say("%s", helpers.CreateWarning(w))
	}
}

// getRun reads one run with a message that says where it looked.
func getRun(c context.Context, dc dynamic.Interface, namespace, name string) (*unstructured.Unstructured, error) {
	wf, err := dc.Resource(workflows.WorkflowGVR).Namespace(namespace).Get(c, name, metav1.GetOptions{})
	if err != nil {
		return nil, kubeErr(err, "run", namespace, name)
	}
	return wf, nil
}

// kubeErr explains the three refusals people hit.
func kubeErr(err error, what, namespace, name string) error {
	switch {
	case apierrors.IsNotFound(err):
		if isNoKind(err) {
			return fmt.Errorf("this cluster does not serve Argo Workflows (the argo-workflows package is off)")
		}
		return fmt.Errorf("%s %s was not found in %s", what, name, namespace)
	case apierrors.IsForbidden(err):
		if name == "" {
			return fmt.Errorf("you may not list %s in %s: %w", what, namespace, err)
		}
		return fmt.Errorf("you may not read %s %s in %s: %w", what, name, namespace, err)
	}
	return fmt.Errorf("reading %s %s/%s: %w", what, namespace, name, err)
}

// isNoKind tells "the CRD is not installed" from "no such object".
func isNoKind(err error) bool {
	var se *apierrors.StatusError
	if errors.As(err, &se) && se.ErrStatus.Details != nil {
		return se.ErrStatus.Details.Name == "" && strings.Contains(se.ErrStatus.Message, "the server could not find the requested resource")
	}
	return false
}

// whoAmI asks the API server who the caller is. It is the identity a
// decision is signed with, and the one --mine filters on.
func whoAmI(c context.Context, cs kubernetes.Interface) (workflows.Identity, error) {
	r, err := cs.AuthenticationV1().SelfSubjectReviews().Create(c, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return workflows.Identity{}, fmt.Errorf("asking the API server who you are: %w", err)
	}
	u := r.Status.UserInfo
	if u.Username == "" {
		return workflows.Identity{}, errors.New("the API server did not say who you are")
	}
	return workflows.Identity{Username: u.Username, Groups: u.Groups}, nil
}

func machineReadable() bool {
	return outputFlag == "json" || outputFlag == "yaml" || outputFlag == "yml"
}

// printMachine writes v as JSON or YAML, and nothing else, to stdout.
func printMachine(v interface{}) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if outputFlag == "yaml" || outputFlag == "yml" {
		if b, err = yaml.JSONToYAML(b); err != nil {
			return err
		}
		_, err = stdout.Write(b)
		return err
	}
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}

// say prints a line behind the CLI's gutter.
func say(format string, args ...interface{}) {
	_, _ = fmt.Fprintln(stdout, helpers.Indent(fmt.Sprintf(format, args...)))
}

func checkOutput() error {
	switch outputFlag {
	case "", "table", "wide", "json", "yaml", "yml":
		return nil
	}
	return fmt.Errorf("-o %q: expected table, json or yaml", outputFlag)
}

// stateCell renders a run state with the CLI's one icon vocabulary.
func stateCell(s workflows.State) string {
	switch s {
	case workflows.StateSucceeded:
		return helpers.StateReady(string(s))
	case workflows.StateFailed, workflows.StateError:
		return helpers.StateFailed(string(s))
	case workflows.StateStopped, workflows.StateTerminated:
		return helpers.StateDisabled(string(s))
	case workflows.StateSuspended, workflows.StateWaiting:
		return helpers.StateDegraded(string(s))
	case workflows.StateUnknown:
		return helpers.StateUnknown(string(s))
	}
	return helpers.StatePending(string(s))
}

// nodeCell renders a node phase.
func nodeCell(n workflows.Node) string {
	switch {
	case n.Waiting():
		return helpers.StateDegraded("Waiting")
	case n.Phase == workflows.PhaseSucceeded:
		return helpers.StateReady(n.Phase)
	case n.Phase == workflows.PhaseFailed || n.Phase == workflows.PhaseError:
		return helpers.StateFailed(n.Phase)
	case n.Phase == workflows.PhaseSkipped || n.Phase == workflows.PhaseOmitted:
		return helpers.StateDisabled(n.Phase)
	case n.Phase == "":
		return helpers.StatePending("Pending")
	}
	return helpers.StatePending(n.Phase)
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// age is a short human duration: 42s, 7m, 3h, 5d.
func age(d time.Duration) string {
	switch {
	case d <= 0:
		return "—"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func since(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return age(now().Sub(t))
}

func runDuration(s workflows.Summary) string {
	if s.StartedAt.IsZero() {
		return "—"
	}
	end := s.FinishedAt
	if end.IsZero() {
		end = now()
	}
	return age(end.Sub(s.StartedAt))
}

// gvrFor names a source's resource.
func gvrFor(kind string) schema.GroupVersionResource {
	switch kind {
	case "cluster-template":
		return workflows.ClusterWorkflowTemplateGVR
	case "cron":
		return workflows.CronWorkflowGVR
	}
	return workflows.WorkflowTemplateGVR
}
