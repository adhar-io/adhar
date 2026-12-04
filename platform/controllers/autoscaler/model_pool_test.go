package autoscaler

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

// The models node pool (model_pool.go): model demand grows the POOL and never
// the general workers, a general pod never grows the pool, a models node is
// never a general worker, and a node serving a model is never retired. Each
// rule is asserted against both decisions, because the failure that matters is
// the OTHER group moving.

const gpuShort = "0/4 nodes are available: 1 node(s) had untolerated taint {node-role.kubernetes.io/control-plane: }, 3 Insufficient nvidia.com/gpu."

// modelsNode is a models-pool node as a compute-mode join registers it.
func modelsNode(name string) corev1.Node {
	n := worker(name)
	n.Labels = map[string]string{globals.BatchNodePoolLabel: globals.ModelNodePoolValue, globals.GPUPresentLabel: "true"}
	n.Spec.Taints = []corev1.Taint{{Key: globals.ModelNodePoolTaintKey, Value: globals.ModelNodePoolTaintValue, Effect: corev1.TaintEffectNoSchedule}}
	return n
}

// waitingModel is a pending model pod that tolerates the pool.
func waitingModel(name, message string) corev1.Pod {
	p := pending(name, message)
	p.Namespace = "adhar-system"
	p.Labels = map[string]string{modelLabel: name}
	p.Spec.Tolerations = []corev1.Toleration{{Key: globals.ModelNodePoolTaintKey, Operator: corev1.TolerationOpEqual,
		Value: globals.ModelNodePoolTaintValue, Effect: corev1.TaintEffectNoSchedule}}
	return p
}

// servingModel is a running model pod on a node.
func servingModel(name, node string, cpuMilli, memGi int64) corev1.Pod {
	p := placed("adhar-system", "model-"+name+"-0", node, cpuMilli, memGi)
	p.Labels = map[string]string{modelLabel: name}
	return p
}

func modelSpec(minNodes, maxNodes int32) v1alpha1.AutoscalingSpec {
	s := enabledSpec() // general workers 1..5
	s.ModelPool = &v1alpha1.ModelPoolSpec{MinNodes: minNodes, MaxNodes: maxNodes}
	return s
}

// modelsCluster: two full general workers and one models node serving qwen4.
func modelsCluster(spec v1alpha1.AutoscalingSpec, pods ...corev1.Pod) Snapshot {
	return Snapshot{
		Spec:  spec,
		Nodes: []corev1.Node{controlPlane(), worker("w1"), worker("w2"), modelsNode("m1")},
		Pods: append([]corev1.Pod{
			placed("apps", "busy-1", "w1", 3000, 6), placed("apps", "busy-2", "w2", 3000, 6),
			servingModel("qwen4", "m1", 3500, 7),
		}, pods...),
		Now: testNow,
	}
}

func TestModelDemandNeverGrowsTheGeneralWorkers(t *testing.T) {
	// A model pod waiting for capacity on a full cluster: the general workers do
	// not move, whatever the scheduler's wording.
	for _, msg := range []string{capacityShort, gpuShort} {
		s := modelsCluster(modelSpec(1, 2), waitingModel("coder", msg))
		if d := Decide(s); d.Action != ActionNone {
			t.Errorf("a waiting model pod (%q) grew the general workers: %s (%s)", msg, d.Action, d.Reason)
		}
	}
}

func TestAModelsNodeIsNeverAGeneralWorker(t *testing.T) {
	// Counted as a worker, an idle models node would read as room and hide the
	// general workers' shortage.
	s := modelsCluster(modelSpec(1, 1))
	d := Decide(s)
	if d.Workers != 2 {
		t.Errorf("general workers = %d, want 2: a models node is not a general worker", d.Workers)
	}
	// True even where the environment did not declare the pool to the
	// autoscaler: the node is tainted for models whatever the spec says.
	s.Spec = enabledSpec()
	if d := Decide(s); d.Workers != 2 {
		t.Errorf("without a ModelPool spec the models node still counted: workers=%d", d.Workers)
	}
	// And never the general workers' scale-down candidate.
	since := metav1.NewTime(testNow.Add(-30 * time.Minute))
	idle := modelsCluster(modelSpec(1, 1))
	idle.Pods = []corev1.Pod{placed("apps", "a", "w1", 100, 1), placed("apps", "b", "w2", 50, 1)}
	idle.Status.UnderutilizedSince = &since
	if d := Decide(idle); d.Action != ActionScaleDown || isModelPoolNode(nodeNamed(idle.Nodes, d.Node)) {
		t.Errorf("general scale-down picked %q (%s)", d.Node, d.Reason)
	}
}

func TestAGeneralPodNeverGrowsTheModelsPool(t *testing.T) {
	s := modelsCluster(modelSpec(1, 3), pending("web-7", capacityShort))
	if d := DecideModelPool(s); d.Action != ActionNone {
		t.Errorf("a general pod grew the models pool: %s (%s)", d.Action, d.Reason)
	}
	if d := Decide(s); d.Action != ActionScaleUp {
		t.Errorf("a general pod must still grow the general workers: %s (%s)", d.Action, d.Reason)
	}
	// Not even one that tolerates everything: the pool is for models.
	anything := pending("tolerant", gpuShort)
	anything.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	if d := DecideModelPool(modelsCluster(modelSpec(1, 3), anything)); d.Action != ActionNone {
		t.Errorf("a non-model pod that tolerates every taint grew the models pool: %s (%s)", d.Action, d.Reason)
	}
	// Nor a batch run.
	if d := DecideModelPool(modelsCluster(modelSpec(1, 3), waitingRun("nightly"))); d.Action != ActionNone {
		t.Errorf("a batch run grew the models pool: %s (%s)", d.Action, d.Reason)
	}
}

func TestTheModelsPoolStaysAtItsConfiguredSize(t *testing.T) {
	// min = max = 1 (the default): a waiting model pod is reported, not bought.
	s := modelsCluster(modelSpec(1, 1), waitingModel("coder", gpuShort))
	if d := DecideModelPool(s); d.Action != ActionNone || !strings.Contains(d.Reason, "maxNodes=1") {
		t.Errorf("a one-node pool grew: %s (%s)", d.Action, d.Reason)
	}
	// A larger configured size: a model waiting for a GPU grows it by one.
	s = modelsCluster(modelSpec(1, 2), waitingModel("coder", gpuShort))
	d := DecideModelPool(s)
	if d.Action != ActionScaleUp || d.ScaleUpBy != 1 || d.Workers != 1 {
		t.Fatalf("pool: %s by %d from %d (%s), want a scale-up by 1 from 1", d.Action, d.ScaleUpBy, d.Workers, d.Reason)
	}
	if !strings.HasPrefix(d.Reason, "models pool: ") {
		t.Errorf("reason %q does not say it is the models pool's", d.Reason)
	}
	// A model pod that does NOT tolerate the pool cannot use a new pool node.
	untolerated := waitingModel("coder", gpuShort)
	untolerated.Spec.Tolerations = nil
	if d := DecideModelPool(modelsCluster(modelSpec(1, 2), untolerated)); d.Action != ActionNone {
		t.Errorf("a model pod that cannot run on the pool grew it: %s (%s)", d.Action, d.Reason)
	}
	// Never proactively on utilization: a busy pool with nothing waiting stays.
	if d := DecideModelPool(modelsCluster(modelSpec(1, 2))); d.Action != ActionNone {
		t.Errorf("a busy pool grew on utilization: %s (%s)", d.Action, d.Reason)
	}
}

func TestANodeServingAModelIsNeverRetired(t *testing.T) {
	since := metav1.NewTime(testNow.Add(-30 * time.Minute))
	snap := func(pods ...corev1.Pod) Snapshot {
		return Snapshot{
			Spec:            modelSpec(1, 3),
			ModelPoolStatus: v1alpha1.BatchPoolStatus{UnderutilizedSince: &since},
			Nodes:           []corev1.Node{controlPlane(), worker("w1"), modelsNode("m1"), modelsNode("m2")},
			Pods:            append([]corev1.Pod{placed("apps", "busy", "w1", 3000, 6)}, pods...),
			Now:             testNow,
		}
	}
	// Both idle, m2 emptier but serving a small model: m1 is the one to go.
	d := DecideModelPool(snap(servingModel("fast", "m2", 100, 1)))
	if d.Action != ActionScaleDown || d.Node != "m1" {
		t.Fatalf("idle pool: %s %q (%s), want m1 retired (m2 serves a model)", d.Action, d.Node, d.Reason)
	}
	// Both serving: nothing is retired, and the reason says why.
	d = DecideModelPool(snap(servingModel("fast", "m2", 100, 1), servingModel("embedding", "m1", 100, 1)))
	if d.Action != ActionNone || !strings.Contains(d.Reason, "serves model") {
		t.Errorf("retired a node serving a model: %s %q (%s)", d.Action, d.Node, d.Reason)
	}
}

func TestALostModelsNodeIsRestored(t *testing.T) {
	// The pool's only node is gone: the scheduler's message for a model pod
	// with no pool node is a taint one, so only the floor rule brings it back.
	s := modelsCluster(modelSpec(1, 1))
	s.Nodes = []corev1.Node{controlPlane(), worker("w1"), worker("w2")}
	d := DecideModelPool(s)
	if d.Action != ActionScaleUp || d.Workers+d.ScaleUpBy != 1 {
		t.Fatalf("lost models node: %s to %d (%s), want a scale-up to 1", d.Action, d.Workers+d.ScaleUpBy, d.Reason)
	}
	// Within the cooldown it waits.
	recent := metav1.NewTime(testNow.Add(-time.Minute))
	s.ModelPoolStatus.LastScaleUp = &recent
	if d := DecideModelPool(s); d.Action != ActionNone {
		t.Errorf("restored the floor inside the cooldown: %s (%s)", d.Action, d.Reason)
	}
	// A CORDONED models node still exists: an operator draining a GPU node
	// for maintenance must not buy a second one.
	s = modelsCluster(modelSpec(1, 1))
	for i := range s.Nodes {
		if isModelPoolNode(s.Nodes[i]) {
			s.Nodes[i].Spec.Unschedulable = true
		}
	}
	if d := DecideModelPool(s); d.Action == ActionScaleUp {
		t.Errorf("a cordoned models node was replaced: %s", d.Reason)
	}
}

func TestNoModelPoolMeansNoModelDecision(t *testing.T) {
	s := modelsCluster(enabledSpec(), waitingModel("coder", capacityShort))
	if d := DecideModelPool(s); d.Action != ActionNone || d.Reason != "" {
		t.Errorf("no pool, yet a pool decision: %+v", d)
	}
	// Without a pool a waiting model pod is ordinary demand (a tenant Model on
	// general workers): the general workers may grow for it.
	plain := waitingModel("tenant", capacityShort)
	plain.Spec.Tolerations = nil
	if d := Decide(modelsCluster(enabledSpec(), plain)); d.Action != ActionScaleUp {
		t.Errorf("without a models pool a waiting model pod bought nothing: %s (%s)", d.Action, d.Reason)
	}
}

// The controller carries the pool's decision out on the models node group and
// records it on status.autoscaling.modelPool, one cloud action per tick.
func TestReconcileRestoresTheModelsPoolOnItsOwnGroup(t *testing.T) {
	f := &fakeScaler{}
	cp, w1 := controlPlane(), worker("w1")
	busy := placed("apps", "busy", "w1", 2000, 4)
	spec := &v1alpha1.AutoscalingSpec{Enabled: true, MinWorkers: 1, MaxWorkers: 4,
		ModelPool: &v1alpha1.ModelPoolSpec{MinNodes: 1, MaxNodes: 1}}
	r := newReconciler(t, f, platformWith(spec), &cp, &w1, &busy, clusterSpecConfigMap())

	tick(t, r)
	if len(f.upCalls) != 1 || f.lastGroup != globals.ModelNodeGroupName || f.lastDesired != 1 {
		t.Fatalf("expected the models group scaled to 1, got calls=%v group=%q desired=%d", f.upCalls, f.lastGroup, f.lastDesired)
	}
	st := loadPlatform(t, r).Status.Autoscaling
	if st == nil || st.ModelPool == nil || st.ModelPool.LastScaleUp == nil || !strings.HasPrefix(st.ModelPool.LastReason, "models pool: ") {
		t.Fatalf("status.autoscaling.modelPool not recorded: %+v", st)
	}

	// When the general workers act in the same tick, the pool waits.
	f2 := &fakeScaler{}
	pod := pending("api", "0/2 nodes are available: 2 Insufficient memory.")
	r2 := newReconciler(t, f2, platformWith(spec), &cp, &w1, &pod, clusterSpecConfigMap())
	tick(t, r2)
	if len(f2.upCalls) != 1 || f2.lastGroup != "workers" {
		t.Fatalf("expected only the general workers to act, got %v (last group %q)", f2.upCalls, f2.lastGroup)
	}
	if st := loadPlatform(t, r2).Status.Autoscaling; st.ModelPool == nil || !strings.Contains(st.ModelPool.LastReason, "deferred") {
		t.Errorf("the pool's deferral is not reported: %+v", st.ModelPool)
	}
}
