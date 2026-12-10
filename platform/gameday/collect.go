package gameday

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"adhar-io/adhar/platform/events"
)

// Node is one node of a run as the report needs it.
type Node struct {
	Task       string
	Phase      string
	StartedAt  string
	FinishedAt string
	Outputs    map[string]string
}

var cpTask = regexp.MustCompile(`^cp(\d+)$`)

// NodesOf reads a Workflow's status.nodes by DAG task name.
func NodesOf(wf *unstructured.Unstructured) map[string]Node {
	out := map[string]Node{}
	nodes, _, _ := unstructured.NestedMap(wf.Object, "status", "nodes")
	for _, raw := range nodes {
		n, _ := raw.(map[string]any)
		task, _ := n["displayName"].(string)
		if task == "" {
			continue
		}
		node := Node{Task: task, Outputs: map[string]string{}}
		node.Phase, _ = n["phase"].(string)
		node.StartedAt, _ = n["startedAt"].(string)
		node.FinishedAt, _ = n["finishedAt"].(string)
		params, _, _ := unstructured.NestedSlice(n, "outputs", "parameters")
		for _, p := range params {
			pm, _ := p.(map[string]any)
			name, _ := pm["name"].(string)
			value, _ := pm["value"].(string)
			node.Outputs[name] = value
		}
		// A retried node has children of the same name; keep the finished one.
		if prev, ok := out[task]; ok && prev.FinishedAt > node.FinishedAt {
			continue
		}
		out[task] = node
	}
	return out
}

// BuildReport assembles a run's report from its nodes. Pure: given the same
// snapshot and nodes it returns the same report (the CLI parity fixture
// testdata/report-golden.json pins it).
func BuildReport(s *Snapshot, run string, nodes map[string]Node, abortReason, startedAt, finishedAt string, det *Detection) Report {
	r := Report{Run: run, Plan: s.Plan, Project: s.Project, Organisation: s.Organisation, Team: s.Team,
		Environment: s.Environment, Namespace: s.EnvironmentNamespace, Program: s.Parameters.Program,
		Generation: s.Generation, DryRun: s.Parameters.DryRun, StartedAt: startedAt, FinishedAt: finishedAt, Reason: abortReason}
	targets := map[string]Target{}
	for _, t := range s.Targets {
		targets[fmt.Sprintf("%s/%d", t.Stage, t.Index)] = t
	}
	for i, st := range s.Parameters.Stages {
		stageNo := i + 1
		rec, ran := nodes[fmt.Sprintf("s%d-recover", stageNo)]
		sr := StageReport{Name: st.Name, Verdict: "Skipped", RecoverySeconds: -1}
		if ran && rec.Outputs["verdict"] != "" {
			sr.Verdict = rec.Outputs["verdict"]
			sr.RecoverySeconds, _ = strconv.Atoi(rec.Outputs["recoverySeconds"])
		}
		r.Stages = append(r.Stages, sr)
		if cp, ok := nodes[fmt.Sprintf("cp%d", stageNo)]; ok {
			r.Checkpoints = append(r.Checkpoints, CheckpointLog{Stage: st.Name, Decision: firstNonEmpty(cp.Outputs["decision"], "pending"),
				Approver: cp.Outputs["approver"], Note: cp.Outputs["note"]})
		}
		for k, f := range st.Faults {
			t := targets[fmt.Sprintf("%s/%d", st.Name, k)]
			fr := FaultReport{Stage: st.Name, Index: k, Scenario: f.Scenario, Fault: t.Fault, App: f.App, Blast: t.Blast,
				Verdict: "Skipped", RecoverySeconds: sr.RecoverySeconds}
			if f.Expect != nil {
				fr.RecoveryWithin = int(Duration(f.Expect.RecoveryWithin, 0).Seconds())
			}
			if n, ok := nodes[fmt.Sprintf("s%d-f%d", stageNo, k)]; ok {
				fr.Engine = n.Outputs["engine"]
				fr.ProbeSuccess = n.Outputs["probeSuccess"]
				fr.StartedAt, fr.EndedAt = n.Outputs["startedAt"], n.Outputs["endedAt"]
				switch {
				case n.Outputs["verdict"] != "":
					fr.Verdict = n.Outputs["verdict"]
				case n.Phase == "Failed" || n.Phase == "Error":
					fr.Verdict = "Error"
				}
			}
			r.Faults = append(r.Faults, fr)
		}
	}
	r.Verdict = RunVerdict(r.Faults, abortReason != "")
	r.Score, r.ScoreParts = Score(r.Faults, det, nil)
	if r.Verdict == VerdictError {
		r.Score = 0
	}
	return r.Trim()
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// Collect builds the report from the run's own Workflow, deletes the run's
// ChaosResults (they are evidence only until the report holds them, G1 F6),
// writes gameday-results-<plan> and publishes the outcome. Exit 0 always.
func (rt *Runtime) Collect(ctx context.Context) error {
	s := rt.Snapshot
	wf, err := rt.Dyn.Resource(WorkflowGVR).Namespace(rt.HomeNS).Get(ctx, rt.Run, metav1.GetOptions{})
	if err != nil {
		r := Report{Run: rt.Run, Plan: s.Plan, Project: s.Project, Environment: s.Environment, Namespace: s.EnvironmentNamespace,
			Verdict: VerdictError, Reason: "the run's Workflow could not be read: " + err.Error(), FinishedAt: Timestamp(rt.now())}
		return rt.finish(ctx, r)
	}
	nodes := NodesOf(wf)
	abort := wf.GetAnnotations()[AnnotationAbort]
	if abort == "" {
		if sd, _, _ := unstructured.NestedString(wf.Object, "spec", "shutdown"); sd != "" {
			abort = "stopped (" + sd + ")"
		}
	}
	if abort == "" {
		for task, n := range nodes {
			if cpTask.MatchString(task) && n.Outputs["decision"] == "abort" {
				abort = "checkpoint " + task + " decided abort"
			}
		}
	}
	if abort == "" {
		if pre, ok := nodes["preflight"]; ok && pre.Phase == "Failed" {
			abort = "preflight refused the run"
		}
	}
	started, _, _ := unstructured.NestedString(wf.Object, "status", "startedAt")
	det := rt.detection(ctx, started)
	r := BuildReport(s, rt.Run, nodes, abort, started, Timestamp(rt.now()), det)
	r.Parent = wf.GetAnnotations()["adhar.io/parent-workflow-ref"]
	// The ChaosResults are in the report now.
	results := rt.Dyn.Resource(ResultGVR).Namespace(PlatformNamespace)
	if list, err := results.List(ctx, metav1.ListOptions{LabelSelector: EngineSelector(rt.Run)}); err == nil {
		for _, res := range list.Items {
			_ = results.Delete(ctx, res.GetName(), metav1.DeleteOptions{})
		}
	}
	return rt.finish(ctx, r)
}

// detection counts the stage's expected alerts that fired during the run.
func (rt *Runtime) detection(ctx context.Context, startedAt string) *Detection {
	if rt.Prom == nil {
		return nil
	}
	start, err := time.Parse(time.RFC3339, startedAt)
	if err != nil {
		return nil
	}
	window := rt.now().Sub(start).Round(time.Second)
	if window < time.Minute {
		window = time.Minute
	}
	det := &Detection{}
	for _, st := range rt.Snapshot.Parameters.Stages {
		if st.Expect == nil {
			continue
		}
		for _, a := range st.Expect.Alerts {
			det.Expected++
			q := fmt.Sprintf(`max_over_time(ALERTS{alertname=%q,alertstate="firing"}[%ds])`, a.Name, int(window.Seconds()))
			if v, ok, err := rt.Prom.Query(ctx, q); err == nil && ok && v > 0 {
				det.Fired++
			}
		}
	}
	return det
}

func (rt *Runtime) finish(ctx context.Context, r Report) error {
	s := rt.Snapshot
	cms := rt.Kube.CoreV1().ConfigMaps(s.EnvironmentNamespace)
	existing, err := cms.Get(ctx, ResultsConfigMapName(s.Plan), metav1.GetOptions{})
	if err != nil {
		existing = nil
	}
	cm, err := ResultsConfigMap(s, existing, r)
	if err == nil {
		if existing == nil {
			_, err = cms.Create(ctx, cm, metav1.CreateOptions{})
		} else {
			_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
		}
	}
	if err != nil && !apierrors.IsAlreadyExists(err) {
		r.Reason = strings.TrimSpace(r.Reason + " (gameday-results not written: " + err.Error() + ")")
	}
	b, _ := json.Marshal(r)
	_ = rt.Output("report", string(b))
	_ = rt.Output("verdict", r.Verdict)
	_ = rt.Output("score", strconv.Itoa(r.Score))
	typ := events.TypeGameDayCompleted
	if r.Verdict == VerdictAborted {
		typ = events.TypeGameDayAborted
	}
	rt.publish(ctx, typ, map[string]any{"run": r.Run, "plan": r.Plan, "verdict": r.Verdict, "score": r.Score, "reason": r.Reason})
	rt.publish(ctx, events.TypeReportFinalized, r)
	return nil
}
