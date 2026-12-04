package autoscaler

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

// The models node pool (globalSettings.ai.models), the batch pool's sibling.
//
//   - It is never a general worker (Decide → withoutModelPool): its nodes are
//     left out of the general workers' count, utilization and scale-down
//     candidates, and — while the cluster has a pool — a waiting model pod
//     (label adhar.io/model) is never demand for a general worker.
//   - Its own decision (DecideModelPool → modelPoolView) sees only its nodes,
//     between minNodes and maxNodes (both the configured size, 1, unless
//     maxNodes says more), and only model pods that tolerate its taint as
//     demand — a general pod never buys a models node. It grows only for model
//     pods that are WAITING (including for a GPU), never on utilization; it
//     restores its floor when a node is gone; and a node serving a model is
//     never retired (scaleDownCandidate).

// modelLabel is the label every object a Model composition emits carries,
// model pods included.
const modelLabel = "adhar.io/model"

// gpuShortageMarker is the scheduler's wording for a GPU shortage.
const gpuShortageMarker = "insufficient " + globals.GPUResourceName

// isModelPoolNode reports whether a node belongs to the models pool.
func isModelPoolNode(n corev1.Node) bool {
	return n.Labels[globals.BatchNodePoolLabel] == globals.ModelNodePoolValue
}

// isModelPod reports whether a pod serves a model.
func isModelPod(p corev1.Pod) bool {
	return strings.TrimSpace(p.Labels[modelLabel]) != ""
}

// servedModel names the model one of these (live) pods serves, "" when none.
func servedModel(pods []corev1.Pod) string {
	for _, p := range pods {
		if isModelPod(p) && !isTerminated(p) {
			return p.Labels[modelLabel] + " (" + p.Namespace + "/" + p.Name + ")"
		}
	}
	return ""
}

// toleratesModelPool reports whether the pod tolerates the pool's NoSchedule taint.
func toleratesModelPool(p corev1.Pod) bool {
	for _, t := range p.Spec.Tolerations {
		if t.Effect != "" && t.Effect != corev1.TaintEffectNoSchedule {
			continue
		}
		switch {
		case t.Key == "" && t.Operator == corev1.TolerationOpExists:
			return true
		case t.Key != globals.ModelNodePoolTaintKey:
			continue
		case t.Operator == corev1.TolerationOpExists:
			return true
		case t.Value == globals.ModelNodePoolTaintValue:
			return true
		}
	}
	return false
}

// withoutModelPool is the snapshot without the models pool: its nodes always
// (they are tainted for models and hold nothing general), and — when the
// cluster has a pool — every waiting model pod, which is the pool's demand.
func withoutModelPool(s Snapshot) Snapshot {
	out := s
	out.Nodes = make([]corev1.Node, 0, len(s.Nodes))
	for _, n := range s.Nodes {
		if !isModelPoolNode(n) {
			out.Nodes = append(out.Nodes, n)
		}
	}
	if s.Spec.ModelPool == nil {
		return out
	}
	out.Pods = make([]corev1.Pod, 0, len(s.Pods))
	for _, p := range s.Pods {
		if isModelPod(p) && isUnscheduled(p) {
			continue
		}
		out.Pods = append(out.Pods, p)
	}
	return out
}

// modelPoolView is the snapshot of the pool: its nodes as the workers (its
// taint removed, since every pod counted as its demand tolerates it), its
// bounds as min/max, its own clocks, and only waiting model pods that tolerate
// the pool as pending demand.
func modelPoolView(s Snapshot) Snapshot {
	pool := s.Spec.ModelPool.WithDefaults()
	out := s
	out.Spec = s.Spec
	out.Spec.ModelPool = nil
	out.Spec.BatchPool = nil
	out.Spec.NodeGroup = pool.NodeGroup
	out.Spec.MinWorkers = pool.MinNodes
	out.Spec.MaxWorkers = pool.MaxNodes
	out.Status = v1alpha1.AutoscalingStatus{
		Enabled:            s.Status.Enabled,
		Workers:            s.ModelPoolStatus.Nodes,
		LastScaleUp:        s.ModelPoolStatus.LastScaleUp,
		LastScaleDown:      s.ModelPoolStatus.LastScaleDown,
		UnderutilizedSince: s.ModelPoolStatus.UnderutilizedSince,
	}
	out.Nodes = make([]corev1.Node, 0, len(s.Nodes))
	for _, n := range s.Nodes {
		if !isModelPoolNode(n) {
			continue
		}
		n = *n.DeepCopy()
		n.Spec.Taints = WithoutTaint(n.Spec.Taints, globals.ModelNodePoolTaintKey)
		out.Nodes = append(out.Nodes, n)
	}
	out.Pods = make([]corev1.Pod, 0, len(s.Pods))
	for _, p := range s.Pods {
		if isUnscheduled(p) && (!isModelPod(p) || !toleratesModelPool(p)) {
			continue
		}
		out.Pods = append(out.Pods, p)
	}
	out.Gangs = nil
	out.batchIsThePools = false
	out.reactiveOnly = true
	out.gpuIsCapacity = true
	return out
}

// modelPoolNodes counts the pool's nodes that EXIST (cordoned included): the
// floor is about machines, and an operator cordoning a GPU node for
// maintenance must not buy a second one.
func modelPoolNodes(nodes []corev1.Node) int32 {
	var n int32
	for _, node := range nodes {
		if isModelPoolNode(node) && node.DeletionTimestamp == nil {
			n++
		}
	}
	return n
}

// DecideModelPool applies the policy to the models node pool. A cluster
// without a pool gets ActionNone with no reason.
func DecideModelPool(s Snapshot) Decision {
	if s.Spec.ModelPool == nil {
		return Decision{Action: ActionNone}
	}
	pool := s.Spec.ModelPool.WithDefaults()
	view := modelPoolView(s)
	// The floor: a pool node that is gone (preempted, deleted, never joined)
	// comes back without waiting for a model pod to ask — the scheduler's
	// message for a pod with NO pool node is a taint/affinity one, never a
	// capacity one, so the pending rule alone would never restore it.
	if have := modelPoolNodes(s.Nodes); have < pool.MinNodes {
		d := Decision{Action: ActionScaleUp, Workers: have, ScaleUpBy: pool.MinNodes - have}
		if !cooledDown(view.Status.LastScaleUp, s.Now, s.Spec.ScaleUpCooldown.Duration) {
			d.Action, d.ScaleUpBy = ActionNone, 0
			d.Reason = fmt.Sprintf("models pool: %d of minNodes=%d node(s); waiting out the %s scale-up cooldown", have, pool.MinNodes, s.Spec.ScaleUpCooldown.Duration)
			return d
		}
		d.Reason = fmt.Sprintf("models pool: %d of minNodes=%d node(s); restoring the floor (%d→%d)", have, pool.MinNodes, have, pool.MinNodes)
		return d
	}
	d := decide(view)
	d.Reason = "models pool: " + poolReason.Replace(d.Reason)
	return d
}
