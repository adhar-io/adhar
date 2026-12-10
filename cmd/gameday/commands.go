package gameday

import (
	"encoding/json"
	"fmt"

	"adhar-io/adhar/cmd/helpers"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"adhar-io/adhar/globals"
	gd "adhar-io/adhar/platform/gameday"
	"adhar-io/adhar/platform/workflows"
)

// ── plan ─────────────────────────────────────────────────────────────────────

var planCmd = &cobra.Command{Use: "plan", Short: "Create, apply and inspect GameDay plans"}

var (
	planFile  string
	planEnv   string
	planApp   string
	planDB    string
	planBatch string
	planMode  string
)

var planApplyCmd = &cobra.Command{
	Use:   "apply -f FILE",
	Short: "Apply a GameDay plan (server-side apply as you); the platform validates it",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cmd.SilenceUsage = true
		raw, err := os.ReadFile(planFile)
		if err != nil {
			return err
		}
		var obj map[string]any
		if err := yaml.Unmarshal(raw, &obj); err != nil {
			return fmt.Errorf("%s: %w", planFile, err)
		}
		u := &unstructured.Unstructured{Object: obj}
		if u.GetKind() != "GameDay" {
			return fmt.Errorf("%s holds a %s, not a GameDay", planFile, u.GetKind())
		}
		if namespaceFlag != "" {
			u.SetNamespace(namespaceFlag)
		}
		if u.GetNamespace() == "" {
			return fmt.Errorf("the plan names no namespace; pass -n <project home namespace>")
		}
		cl, err := connect()
		if err != nil {
			return err
		}
		body, _ := json.Marshal(u.Object)
		force := true
		out, err := cl.dyn.Resource(gd.GameDayGVR).Namespace(u.GetNamespace()).Patch(ctxOf(cmd), u.GetName(), types.ApplyPatchType, body,
			metav1.PatchOptions{FieldManager: "adhar-gameday-cli", Force: &force})
		if err != nil {
			return err
		}
		helpers.Printf("gameday.platform.adhar.io/%s applied in %s (generation %d); `adhar gameday plan show %s -n %s` shows the validation\n",
			out.GetName(), out.GetNamespace(), out.GetGeneration(), out.GetName(), out.GetNamespace())
		return nil
	},
}

var planShowCmd = &cobra.Command{
	Use:   "show PLAN",
	Short: "Show a plan's validation, estimate, target namespace and template",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ns, err := needNamespace()
		if err != nil {
			return err
		}
		cl, err := connect()
		if err != nil {
			return err
		}
		_, ps, err := gd.ReadPlan(ctxOf(cmd), cl.dyn, ns, args[0])
		if err != nil {
			return err
		}
		if done, err := printMachine(ps); done {
			return err
		}
		helpers.Printf("Plan       %s/%s\nTarget     %s (%s)\nEstimate   %s\nTemplate   %s\nValid      %s %s\n",
			ps.Namespace, ps.Name, dash(ps.Target), dash(ps.Tier), dash(ps.Estimate), dash(ps.Template), dash(ps.PlanValid), ps.Message)
		for _, v := range ps.Validation {
			helpers.Printf("  %-7s %s  %v\n", v["level"], v["message"], dashAny(v["path"]))
		}
		return nil
	},
}

var planNewCmd = &cobra.Command{
	Use:   "new TEMPLATE NAME",
	Short: "Write a plan from a catalogue template (prints YAML; apply it with `plan apply`)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ns, err := needNamespace()
		if err != nil {
			return err
		}
		cl, err := connect()
		if err != nil {
			return err
		}
		cm, err := cl.kube.CoreV1().ConfigMaps(gd.PlatformNamespace).Get(ctxOf(cmd), gd.CatalogueConfigMap, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading the catalogue: %w", err)
		}
		tpls, err := gd.ParsePlanTemplates(cm.Data)
		if err != nil {
			return err
		}
		obj, err := NewPlan(tpls, args[0], args[1], ns, planEnv, map[string]string{"app": planApp, "database": planDB, "batchJob": planBatch})
		if err != nil {
			return err
		}
		if planMode != "" {
			obj["spec"].(map[string]any)["parameters"].(map[string]any)["mode"] = planMode
		}
		b, err := yaml.Marshal(obj)
		if err != nil {
			return err
		}
		fmt.Print(string(b))
		return nil
	},
}

// NewPlan instantiates a plan template as a GameDay object. Shared with the
// tests and with `draft` (CLI parity: the console's "From template" produces
// the same object, testdata/plan-from-template.golden.yaml).
func NewPlan(tpls []gd.PlanTemplate, id, name, ns, env string, values map[string]string) (map[string]any, error) {
	for _, t := range tpls {
		if t.ID != id {
			continue
		}
		if env == "" {
			env = "test"
		}
		p, err := t.Instantiate(env, values)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1",
			"kind":       "GameDay",
			"metadata":   map[string]any{"name": name, "namespace": ns},
			"spec":       map[string]any{"parameters": p},
		}, nil
	}
	var ids []string
	for _, t := range tpls {
		ids = append(ids, t.ID)
	}
	return nil, fmt.Errorf("no plan template %q (have: %s)", id, strings.Join(ids, ", "))
}

var templatesCmd = &cobra.Command{
	Use:   "templates",
	Short: "List the plan templates and scenarios of the catalogue",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cmd.SilenceUsage = true
		cl, err := connect()
		if err != nil {
			return err
		}
		cm, err := cl.kube.CoreV1().ConfigMaps(gd.PlatformNamespace).Get(ctxOf(cmd), gd.CatalogueConfigMap, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading the catalogue: %w", err)
		}
		tpls, err := gd.ParsePlanTemplates(cm.Data)
		if err != nil {
			return err
		}
		cat, err := gd.ParseCatalogue(cm.Data)
		if err != nil {
			return err
		}
		if done, err := printMachine(map[string]any{"templates": tpls, "scenarios": cat.Scenarios}); done {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "TEMPLATE\tTYPE\tNEEDS\tTITLE")
		for _, t := range tpls {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", t.ID, t.Type, strings.Join(t.Needs, ","), t.Title)
		}
		fmt.Fprintln(w, "\nSCENARIO\tBLAST\tTARGET\tTITLE")
		for _, s := range cat.Scenarios {
			if s.NodeLevel {
				continue
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.ID, s.Blast, s.Target, s.Title)
		}
		return w.Flush()
	},
}

// ── run / status ─────────────────────────────────────────────────────────────

var (
	runWait         bool
	runTimeout      time.Duration
	runParent       string
	runAllowFailure bool
	runOut          string
)

var runCmd = &cobra.Command{
	Use:   "run PLAN",
	Short: "Start a run of a plan (as you); --wait waits for its verdict",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ns := namespaceFlag
		if ns == "" && runParent != "" {
			ns = strings.SplitN(runParent, "/", 2)[0]
		}
		if ns == "" {
			return fmt.Errorf("name the plan's namespace with -n")
		}
		cl, err := connect()
		if err != nil {
			return err
		}
		c := ctxOf(cmd)
		who, _ := actor(cmd, cl)
		trigger := "cli"
		if runParent != "" {
			trigger = "workflow"
		}
		wf, err := gd.StartRun(c, cl.dyn, ns, args[0], gd.StartOptions{Parent: runParent, Requester: who, Trigger: trigger})
		if err != nil {
			return err
		}
		writeOut("run", wf.GetName())
		if !runWait {
			if done, err := printMachine(map[string]string{"run": wf.GetName(), "namespace": ns}); done {
				return err
			}
			helpers.Printf("started %s/%s — `adhar gameday status %s -n %s`\n", ns, wf.GetName(), wf.GetName(), ns)
			return nil
		}
		out, err := gd.Wait(c, cl.dyn, ns, wf.GetName(), runTimeout, 10*time.Second)
		writeOut("verdict", out.Verdict)
		writeOut("score", out.Score)
		if err != nil {
			return err
		}
		if done, perr := printMachine(out); done {
			if perr != nil {
				return perr
			}
		} else {
			helpers.Printf("%s/%s: %s (score %s)\n", ns, out.Run, out.Verdict, out.Score)
		}
		if out.Verdict != gd.VerdictPassed && !runAllowFailure {
			return fmt.Errorf("game day %s ended %s", out.Run, out.Verdict)
		}
		return nil
	},
}

func writeOut(name, value string) {
	if runOut == "" {
		return
	}
	_ = os.MkdirAll(runOut, 0o755)
	_ = os.WriteFile(runOut+"/"+name, []byte(value), 0o644)
}

var statusCmd = &cobra.Command{
	Use:   "status RUN",
	Short: "Show a run: stages, checkpoints, fault verdicts, the outcome",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ns, err := needNamespace()
		if err != nil {
			return err
		}
		cl, err := connect()
		if err != nil {
			return err
		}
		wf, err := cl.dyn.Resource(gd.WorkflowGVR).Namespace(ns).Get(ctxOf(cmd), args[0], metav1.GetOptions{})
		if err != nil {
			return err
		}
		nodes := gd.NodesOf(wf)
		phase, _, _ := unstructured.NestedString(wf.Object, "status", "phase")
		outcome := gd.OutcomeOf(wf)
		if done, err := printMachine(map[string]any{"run": wf.GetName(), "phase": phase, "nodes": nodes, "outcome": outcome,
			"abortReason": wf.GetAnnotations()[gd.AnnotationAbort]}); done {
			return err
		}
		helpers.Printf("Run      %s/%s  (plan %s)\nPhase    %s\n", ns, wf.GetName(), wf.GetLabels()[gd.LabelPlan], dash(phase))
		if r := wf.GetAnnotations()[gd.AnnotationAbort]; r != "" {
			helpers.Printf("Aborted  %s\n", r)
		}
		names := make([]string, 0, len(nodes))
		for k := range nodes {
			names = append(names, k)
		}
		sort.Strings(names)
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "STEP\tPHASE\tVERDICT/DECISION\tENGINE")
		for _, k := range names {
			n := nodes[k]
			if k == "gameday" || k == "finalize" || strings.HasPrefix(k, wf.GetName()) {
				continue
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", k, n.Phase, dash(firstSet(n.Outputs["verdict"], n.Outputs["decision"])), dash(n.Outputs["engine"]))
		}
		_ = w.Flush()
		if phase == "Succeeded" || phase == "Failed" || phase == "Error" {
			helpers.Printf("Outcome  %s (score %s)\n", outcome.Verdict, outcome.Score)
		}
		return nil
	},
}

// ── approve / abort ──────────────────────────────────────────────────────────

var (
	decideNote  string
	decideNode  string
	decideAbort bool
	abortWhy    string
	tokenFlag   string
)

var approveCmd = &cobra.Command{
	Use:   "approve RUN",
	Short: "Answer a waiting checkpoint: proceed (or --abort to stop at it)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if decideAbort {
			return decideCheckpoint(cmd, args[0], "abort")
		}
		return decideCheckpoint(cmd, args[0], "proceed")
	},
}

var abortCmd = &cobra.Command{
	Use:   "abort RUN --reason TEXT",
	Short: "Abort a run: its engines stop, the revert and the report still run",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ns, err := needNamespace()
		if err != nil {
			return err
		}
		cl, err := connect()
		if err != nil {
			return err
		}
		who, _ := actor(cmd, cl)
		if err := gd.Abort(ctxOf(cmd), cl.dyn, ns, args[0], abortWhy, who); err != nil {
			return err
		}
		helpers.Printf("%s/%s: stopping (%s); revert and collect still run\n", ns, args[0], abortWhy)
		return nil
	},
}

func decideCheckpoint(cmd *cobra.Command, run, decision string) error {
	cmd.SilenceUsage = true
	ns, err := needNamespace()
	if err != nil {
		return err
	}
	cl, err := connect()
	if err != nil {
		return err
	}
	c := ctxOf(cmd)
	wf, err := cl.dyn.Resource(gd.WorkflowGVR).Namespace(ns).Get(c, run, metav1.GetOptions{})
	if err != nil {
		return err
	}
	nodes, err := workflows.Nodes(wf)
	if err != nil {
		return err
	}
	var node workflows.Node
	if decideNode != "" {
		if node, err = workflows.FindNode(nodes, decideNode); err != nil {
			return err
		}
	} else {
		waiting := workflows.WaitingNodes(nodes)
		if len(waiting) != 1 {
			return fmt.Errorf("%d checkpoints of %s are waiting; name one with --node", len(waiting), run)
		}
		node = waiting[0]
	}
	who, err := actor(cmd, cl)
	if err != nil {
		return err
	}
	d := CheckpointDecision(node, decision, decideNote, who)
	a, err := workflows.NewArgoServer(cl.cfg, globals.AdharSystemNamespace, tokenFlag)
	if err != nil {
		return err
	}
	if _, err := a.Decide(c, ns, run, d); err != nil {
		return err
	}
	helpers.Printf("%s/%s %s: %s\n", ns, run, node.DisplayName, decision)
	return nil
}

// CheckpointDecision is the argo-server `set` request answering a game-day
// checkpoint (adhar-gameday-steps/checkpoint: outputs decision proceed|abort,
// note, approver). The approver is the AUTHENTICATED caller, never a flag.
func CheckpointDecision(n workflows.Node, decision, note, who string) workflows.Decision {
	out, _ := json.Marshal(map[string]string{"decision": decision, "note": note, "approver": who})
	msg := fmt.Sprintf("Game-day checkpoint: %s by %s", decision, who)
	if note != "" {
		msg += ": " + note
	}
	return workflows.Decision{NodeFieldSelector: "id=" + n.ID, Message: msg, OutputParameters: string(out)}
}

func actor(cmd *cobra.Command, cl *clients) (string, error) {
	r, err := cl.kube.AuthenticationV1().SelfSubjectReviews().Create(ctxOf(cmd), &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("who am I (SelfSubjectReview): %w", err)
	}
	return strings.TrimPrefix(r.Status.UserInfo.Username, "oidc:"), nil
}

// ── safety ───────────────────────────────────────────────────────────────────

var safetyReason string

var safetyCmd = &cobra.Command{
	Use:   "safety [status|engage|release]",
	Short: "Read or operate the chaos safety lever (engaged stops every game day)",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		cl, err := connect()
		if err != nil {
			return err
		}
		action := "status"
		if len(args) == 1 {
			action = args[0]
		}
		c := ctxOf(cmd)
		switch action {
		case "engage", "release":
			who, err := actor(cmd, cl)
			if err != nil {
				return err
			}
			if _, err := gd.SetLever(c, cl.kube, action == "engage", safetyReason, who, time.Now()); err != nil {
				return err
			}
		case "status":
		default:
			return fmt.Errorf("unknown action %q (status, engage, release)", action)
		}
		cm, err := cl.kube.CoreV1().ConfigMaps(gd.PlatformNamespace).Get(c, gd.SettingsConfigMap, metav1.GetOptions{})
		s := gd.ParseSettings(nil, false)
		if err == nil {
			s = gd.ParseSettings(cm.Data, true)
		}
		if done, err := printMachine(s); done {
			return err
		}
		state := "RELEASED"
		if s.Engaged() {
			state = "ENGAGED"
		}
		helpers.Printf("Safety lever  %s\nReason        %s\nBy            %s at %s\nProduction    %v\nMax run       %dm, %d concurrent\n",
			state, dash(s.Reason), dash(s.By), dash(s.At), s.AllowProductionGameDays, s.MaxRunMinutes, s.MaxConcurrentGameDays)
		return nil
	},
}

func init() {
	planApplyCmd.Flags().StringVarP(&planFile, "file", "f", "", "The GameDay YAML")
	_ = planApplyCmd.MarkFlagRequired("file")
	planNewCmd.Flags().StringVar(&planEnv, "env", "test", "The environment (dev, test, prod)")
	planNewCmd.Flags().StringVar(&planApp, "app", "", "The application ($APP)")
	planNewCmd.Flags().StringVar(&planDB, "database", "", "The Database ($DATABASE), for database-failover")
	planNewCmd.Flags().StringVar(&planBatch, "batch-job", "", "The BatchJob ($BATCHJOB), for batch-restartability")
	planNewCmd.Flags().StringVar(&planMode, "mode", "", "Override the template's mode (attended, unattended)")
	planCmd.AddCommand(planApplyCmd, planShowCmd, planNewCmd)

	runCmd.Flags().BoolVar(&runWait, "wait", false, "Wait for the verdict; exit non-zero unless it is Passed")
	runCmd.Flags().DurationVar(&runTimeout, "timeout", 4*time.Hour, "How long --wait waits")
	runCmd.Flags().StringVar(&runParent, "parent", "", "The calling workflow, <namespace>/<name> (the run-gameday step sets it)")
	runCmd.Flags().BoolVar(&runAllowFailure, "allow-failure", false, "Exit 0 whatever the verdict")
	runCmd.Flags().StringVar(&runOut, "out", "", "Write run, verdict and score files here (a workflow step's outputs)")

	approveCmd.Flags().StringVar(&decideNote, "note", "", "What you saw (recorded in the report)")
	approveCmd.Flags().BoolVar(&decideAbort, "abort", false, "Answer abort: the next stage does not run")
	approveCmd.Flags().StringVar(&decideNode, "node", "", "The checkpoint node (when several wait)")
	approveCmd.Flags().StringVar(&tokenFlag, "token", "", "A bearer for argo-server when the kubeconfig has none")
	abortCmd.Flags().StringVar(&abortWhy, "reason", "", "Why (recorded in the report)")
	safetyCmd.Flags().StringVar(&safetyReason, "reason", "", "Why (engage/release)")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func dashAny(v any) string {
	if v == nil {
		return ""
	}
	return dash(fmt.Sprint(v))
}
