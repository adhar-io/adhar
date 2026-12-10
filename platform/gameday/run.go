package gameday

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// TemplateName is the WorkflowTemplate a plan renders into.
func TemplateName(plan string) string {
	n := "gameday-" + plan
	if len(n) > 63 {
		n = strings.TrimRight(n[:63], "-")
	}
	return n
}

// PlanStatus is what `adhar gameday plan show` and `run` read of a GameDay.
type PlanStatus struct {
	Name       string           `json:"name"`
	Namespace  string           `json:"namespace"`
	Template   string           `json:"template"`
	Target     string           `json:"targetNamespace"`
	Tier       string           `json:"tier"`
	Estimate   string           `json:"estimatedDuration"`
	Validation []map[string]any `json:"validation"`
	PlanValid  string           `json:"planValid"`
	Message    string           `json:"message"`
}

// ReadPlan reads a GameDay's status.
func ReadPlan(ctx context.Context, dyn dynamic.Interface, ns, name string) (*unstructured.Unstructured, PlanStatus, error) {
	gd, err := dyn.Resource(GameDayGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, PlanStatus{}, err
	}
	ps := PlanStatus{Name: name, Namespace: ns}
	ps.Template, _, _ = unstructured.NestedString(gd.Object, "status", "template")
	ps.Target, _, _ = unstructured.NestedString(gd.Object, "status", "namespace")
	ps.Tier, _, _ = unstructured.NestedString(gd.Object, "status", "tier")
	ps.Estimate, _, _ = unstructured.NestedString(gd.Object, "status", "estimatedDuration")
	if v, ok, _ := unstructured.NestedSlice(gd.Object, "status", "validation"); ok {
		for _, x := range v {
			if m, ok := x.(map[string]any); ok {
				ps.Validation = append(ps.Validation, m)
			}
		}
	}
	conds, _, _ := unstructured.NestedSlice(gd.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "PlanValid" {
			ps.PlanValid, _ = m["status"].(string)
			ps.Message, _ = m["message"].(string)
		}
	}
	return gd, ps, nil
}

// StartOptions shape a run.
type StartOptions struct {
	Parent    string // "<namespace>/<workflow>" of a calling workflow (G2)
	Requester string
	Trigger   string // cli, console, workflow
}

// StartRun creates a Workflow from the plan's WorkflowTemplate, after checking
// the plan renders (PlanValid) and the template exists. The run is labelled
// so the console, the scorer and a parent workflow find it.
func StartRun(ctx context.Context, dyn dynamic.Interface, ns, plan string, o StartOptions) (*unstructured.Unstructured, error) {
	_, ps, err := ReadPlan(ctx, dyn, ns, plan)
	if err != nil {
		return nil, fmt.Errorf("reading GameDay %s/%s: %w", ns, plan, err)
	}
	if ps.Template == "" {
		why := ps.Message
		for _, v := range ps.Validation {
			if v["level"] == "block" {
				why = fmt.Sprint(v["message"])
				break
			}
		}
		return nil, fmt.Errorf("GameDay %s/%s has no runnable template: %s", ns, plan, firstNonEmpty(why, "the plan has not been validated yet"))
	}
	labels := map[string]any{LabelGameDay: plan, LabelPlan: plan, "adhar.io/gameday-trigger": firstNonEmpty(o.Trigger, "cli")}
	if o.Parent != "" {
		// A label value cannot hold "/"; the annotation keeps the full reference.
		labels[LabelParent] = strings.ReplaceAll(o.Parent, "/", ".")
	}
	annotations := map[string]any{}
	if o.Parent != "" {
		annotations["adhar.io/parent-workflow-ref"] = o.Parent
	}
	if o.Requester != "" {
		annotations["adhar.io/submitted-by"] = o.Requester
	}
	wf := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata":   map[string]any{"generateName": ps.Template + "-", "namespace": ns, "labels": labels, "annotations": annotations},
		"spec":       map[string]any{"workflowTemplateRef": map[string]any{"name": ps.Template}},
	}}
	return dyn.Resource(WorkflowGVR).Namespace(ns).Create(ctx, wf, metav1.CreateOptions{})
}

// RunOutcome is a finished run as `run --wait` and run-gameday report it.
type RunOutcome struct {
	Run     string `json:"run"`
	Phase   string `json:"phase"`
	Verdict string `json:"verdict"`
	Score   string `json:"score"`
	Report  string `json:"report,omitempty"`
}

// Wait polls the run until it finishes (or timeout) and reads collect's outputs.
func Wait(ctx context.Context, dyn dynamic.Interface, ns, run string, timeout time.Duration, every time.Duration) (RunOutcome, error) {
	deadline := time.Now().Add(timeout)
	for {
		wf, err := dyn.Resource(WorkflowGVR).Namespace(ns).Get(ctx, run, metav1.GetOptions{})
		if err != nil {
			return RunOutcome{Run: run}, err
		}
		phase, _, _ := unstructured.NestedString(wf.Object, "status", "phase")
		if phase == "Succeeded" || phase == "Failed" || phase == "Error" {
			return OutcomeOf(wf), nil
		}
		if time.Now().After(deadline) {
			return RunOutcome{Run: run, Phase: phase, Verdict: VerdictError}, fmt.Errorf("run %s/%s still %s after %s", ns, run, firstNonEmpty(phase, "Pending"), timeout)
		}
		select {
		case <-ctx.Done():
			return RunOutcome{Run: run, Phase: phase}, ctx.Err()
		case <-time.After(every):
		}
	}
}

// OutcomeOf reads a finished run: collect's outputs, or Error when the run
// never reached collect.
func OutcomeOf(wf *unstructured.Unstructured) RunOutcome {
	phase, _, _ := unstructured.NestedString(wf.Object, "status", "phase")
	out := RunOutcome{Run: wf.GetName(), Phase: phase, Verdict: VerdictError, Score: "0"}
	if n, ok := NodesOf(wf)["collect"]; ok {
		out.Verdict = firstNonEmpty(n.Outputs["verdict"], VerdictError)
		out.Score = firstNonEmpty(n.Outputs["score"], "0")
		out.Report = n.Outputs["report"]
	}
	return out
}

// Abort records the reason and Stops a run as the caller; the run's guard and
// revert stop its engines (the caller need not hold engine rights).
func Abort(ctx context.Context, dyn dynamic.Interface, ns, run, reason, by string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("an abort needs a reason (--reason); it goes into the report")
	}
	wf, err := dyn.Resource(WorkflowGVR).Namespace(ns).Get(ctx, run, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if wf.GetLabels()[LabelGameDay] == "" {
		return fmt.Errorf("%s/%s is not a game-day run", ns, run)
	}
	msg := reason
	if by != "" {
		msg = fmt.Sprintf("%s (aborted by %s)", reason, by)
	}
	return StopWorkflow(ctx, dyn, ns, run, msg)
}

// SetLever engages or releases the safety lever as the caller. engage=false
// with an empty reason is refused: a release is as much a decision as an engage.
func SetLever(ctx context.Context, kube kubernetes.Interface, engage bool, reason, by string, now time.Time) (*corev1.ConfigMap, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("say why (--reason): it is shown on every refused run and on the console's banner")
	}
	state := "released"
	if engage {
		state = "engaged"
	}
	patch, _ := json.Marshal(map[string]any{"data": map[string]string{
		"safetyLever": state, "reason": reason, "by": by, "at": Timestamp(now),
	}})
	cm, err := kube.CoreV1().ConfigMaps(PlatformNamespace).Patch(ctx, SettingsConfigMap, types.MergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) && engage {
		// Engaging must work even when the ConfigMap is gone (it already reads
		// as engaged, but say who and why).
		return kube.CoreV1().ConfigMaps(PlatformNamespace).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: SettingsConfigMap, Namespace: PlatformNamespace},
			Data:       map[string]string{"safetyLever": state, "reason": reason, "by": by, "at": Timestamp(now)},
		}, metav1.CreateOptions{})
	}
	return cm, err
}
