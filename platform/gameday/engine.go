package gameday

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ReservedEnv are the fault variables Kyverno's adhar-chaosengine-guardrails
// refuses from anyone but the platform: each redirects a fault away from the
// engine's appinfo (another namespace, a node, a privileged helper image).
// BuildEngine never sets one, whatever the catalogue or the plan says.
var ReservedEnv = []string{"TARGETS", "APP_NAMESPACE", "APP_LABEL", "APP_KIND", "TARGET_NODES", "TARGET_NODE",
	"NODE_LABEL", "LIB_IMAGE", "LIB_IMAGE_PULL_POLICY", "SOCKET_PATH", "CONTAINER_RUNTIME", "CHAOS_NAMESPACE"}

// MaxEngineName leaves room for a dash and the longest installed fault name
// (pod-network-duplication, 23): 39 + 1 + 23 = 63.
const MaxEngineName = 39

// EngineInput is everything one fault step needs to render its ChaosEngine.
type EngineInput struct {
	Snapshot   *Snapshot
	Catalogue  *Catalogue // the live catalogue: knob validation only; the scenario comes from the snapshot
	Stage      int
	Index      int
	Run        string // the workflow's name
	ProbeURL   string // empty: no hypothesis probe (scenario probe "none" or no Service)
	ProbeCode  int
	Attended   bool
	OwnerAppNS string
	// AppKind is the owner kind of the target's pods as Litmus names it
	// (AppKindOfPods). Litmus selects by label AND kind, and an empty kind
	// makes it look for no workload at all: the engine then ends with no
	// target, which reads as a broken cluster rather than a broken plan.
	AppKind string
}

// LitmusAppKinds are the workload kinds Litmus can target by label.
var LitmusAppKinds = []string{"deployment", "statefulset", "daemonset", "rollout"}

// AppKindOfPods is the kind of workload that owns pods, as Litmus's appkind
// names it, by the console's rules (chaos-kinds.ts appKindOfPods) so a launch
// from either side aims at the same thing; "" when the pods disagree or none
// is owned by a kind Litmus can target (a CNPG instance, a Job's pod).
func AppKindOfPods(pods []corev1.Pod) string {
	kinds := map[string]bool{}
	for _, p := range pods {
		owner := ""
		if len(p.OwnerReferences) > 0 {
			owner = p.OwnerReferences[0].Kind
		}
		switch {
		case p.Labels["rollouts-pod-template-hash"] != "":
			kinds["rollout"] = true
		case owner == "StatefulSet":
			kinds["statefulset"] = true
		case owner == "DaemonSet":
			kinds["daemonset"] = true
		case owner == "ReplicaSet" || p.Labels["pod-template-hash"] != "":
			kinds["deployment"] = true
		}
	}
	if len(kinds) != 1 {
		return ""
	}
	for k := range kinds {
		return k
	}
	return ""
}

// EngineName is `<run>-s<stage>-<index>-<scenario>`, cut with a hash suffix
// to MaxEngineName: Litmus derives the ChaosResult (`<engine>-<fault>`), the
// runner pod and label values from it, and those must stay under 63.
func EngineName(run string, stage, index int, scenario string) string {
	name := fmt.Sprintf("%s-s%d-%d-%s", run, stage+1, index, scenario)
	if len(name) <= MaxEngineName {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return strings.TrimRight(name[:MaxEngineName-9], "-") + "-" + hex.EncodeToString(sum[:])[:8]
}

// BuildEngine renders one fault of the plan as a ChaosEngine in adhar-system.
// Pure: the same input always yields the same object (the CLI parity fixture
// testdata/engine-golden.yaml pins it, and the console's preview renders it
// from the same rules).
func BuildEngine(in EngineInput) (*unstructured.Unstructured, error) {
	s := in.Snapshot
	f, t, sc, err := s.FaultAt(in.Stage, in.Index)
	if err != nil {
		return nil, err
	}
	if sc.NodeLevel {
		return nil, fmt.Errorf("scenario %s is a node fault; node faults are platform game days only", sc.ID)
	}
	if t.Namespace == "" || t.Namespace == PlatformNamespace || strings.HasPrefix(t.Namespace, "kube-") {
		return nil, fmt.Errorf("refusing to aim a fault at namespace %q", t.Namespace)
	}
	if !contains(LitmusAppKinds, in.AppKind) {
		return nil, fmt.Errorf("target %s (%s) is not a workload Litmus can fault: its pods resolve to kind %q, want one of %s",
			t.Selector, t.Namespace, in.AppKind, strings.Join(LitmusAppKinds, ", "))
	}
	env := map[string]string{}
	for k, v := range sc.Env {
		env[k] = v
	}
	if len(f.Params) > 0 {
		def, ok := in.Catalogue.Fault(sc.Fault)
		if !ok {
			return nil, fmt.Errorf("fault %s is not in the catalogue", sc.Fault)
		}
		knobs := map[string]bool{}
		for _, k := range def.Knobs {
			knobs[k.Env] = true
		}
		for k, v := range f.Params {
			if !knobs[k] {
				return nil, fmt.Errorf("%s is not a knob of fault %s", k, sc.Fault)
			}
			env[k] = v
		}
	}
	env["TOTAL_CHAOS_DURATION"] = strconv.Itoa(int(Duration(f.Duration, 60*time.Second).Seconds()))
	// "one" (the default) keeps a scenario's own share (pod-delete-majority's 67);
	// percent and all are the plan's explicit choice.
	if _, set := env["PODS_AFFECTED_PERC"]; !set || f.Mode == "percent" || f.Mode == "all" {
		env["PODS_AFFECTED_PERC"] = f.AffectedPercent()
	}
	for _, r := range ReservedEnv {
		if _, bad := env[r]; bad {
			return nil, fmt.Errorf("scenario %s sets the reserved variable %s", sc.ID, r)
		}
	}
	var envList []any
	for _, k := range sortedKeys(env) {
		envList = append(envList, map[string]any{"name": k, "value": env[k]})
	}
	experiment := map[string]any{"name": sc.Fault, "spec": map[string]any{"components": map[string]any{"env": envList}}}
	if in.ProbeURL != "" && sc.Probe != "none" {
		code := in.ProbeCode
		if code == 0 {
			code = 200
		}
		experiment["spec"].(map[string]any)["probe"] = []any{map[string]any{
			"name": "steady-state",
			"type": "httpProbe",
			"mode": "Continuous",
			"httpProbe/inputs": map[string]any{
				"url":    in.ProbeURL,
				"method": map[string]any{"get": map[string]any{"criteria": "==", "responseCode": strconv.Itoa(code)}},
			},
			"runProperties": map[string]any{"probeTimeout": "5s", "interval": "5s", "retry": int64(1), "stopOnFailure": in.Attended},
		}}
	}
	labels := map[string]any{
		LabelGameDay: s.Plan, LabelRun: in.Run, LabelPlan: s.Plan, LabelStage: s.Parameters.Stages[in.Stage].Name,
		LabelProject: s.Project, LabelEnvironment: s.Environment, LabelManagedBy: ManagedBy,
		"adhar.io/chaos-scenario": sc.ID, "adhar.io/chaos-fault": sc.Fault,
	}
	if f.App != "" {
		labels[LabelApplication] = f.App
	}
	if s.Parameters.Program != "" {
		labels[LabelProgram] = s.Parameters.Program
	}
	engine := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "litmuschaos.io/v1alpha1",
		"kind":       "ChaosEngine",
		"metadata": map[string]any{
			"name":      EngineName(in.Run, in.Stage, in.Index, sc.ID),
			"namespace": PlatformNamespace,
			"labels":    labels,
			"annotations": map[string]any{
				"adhar.io/gameday-namespace": s.Namespace,
				"adhar.io/hypothesis":        sc.Hypothesis,
			},
		},
		"spec": map[string]any{
			"engineState":         "active",
			"annotationCheck":     "false",
			"chaosServiceAccount": ChaosRunnerIdentity,
			"jobCleanUpPolicy":    "retain",
			"appinfo":             map[string]any{"appns": t.Namespace, "applabel": t.Selector, "appkind": in.AppKind},
			"experiments":         []any{experiment},
		},
	}}
	return engine, nil
}

// ResultVerdict reads a ChaosResult: done once the experiment completed in any
// way, Pass/Fail by Litmus's verdict, Error for anything else that finished.
func ResultVerdict(result *unstructured.Unstructured) (verdict, probeSuccess string, done bool) {
	if result == nil {
		return "", "", false
	}
	phase, _, _ := unstructured.NestedString(result.Object, "status", "experimentStatus", "phase")
	v, _, _ := unstructured.NestedString(result.Object, "status", "experimentStatus", "verdict")
	probe, _, _ := unstructured.NestedFieldNoCopy(result.Object, "status", "experimentStatus", "probeSuccessPercentage")
	probeSuccess = fmt.Sprint(probe)
	if probe == nil {
		probeSuccess = ""
	}
	switch {
	case strings.HasPrefix(phase, "Completed"):
		switch v {
		case "Pass":
			return "Pass", probeSuccess, true
		case "Fail":
			return "Fail", probeSuccess, true
		}
		return "Error", probeSuccess, true
	case phase == "Error" || phase == "Stopped" || v == "Stopped" || v == "Error":
		return "Error", probeSuccess, true
	}
	return "", probeSuccess, false
}

// EngineSelector selects every engine of one run.
func EngineSelector(run string) string { return LabelRun + "=" + run }

// sortedFaults returns the faults of a stage in index order.
func sortedTargets(ts []Target) []Target {
	out := append([]Target(nil), ts...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Stage != out[j].Stage {
			return out[i].Stage < out[j].Stage
		}
		return out[i].Index < out[j].Index
	})
	return out
}
