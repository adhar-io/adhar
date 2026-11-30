package autoscaler

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// On 2026-11-29 the DigitalOcean autoscaler chose workers-3 for scale-down while
// Harbor's database pod was not on it at that instant, cordoned it, and the node
// was neither removed nor uncordoned. Harbor's database, Redis and Trivy volumes
// (adhar-local: the node's own disk) were pinned there, so those pods stayed
// Pending for 30 hours and every build failed on a refused registry.

func nodeLocalPV(name, node, ns, claim string) corev1.PersistentVolume {
	return corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: ns, Name: claim},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
					{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{node}},
				}}},
			}},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
}

func TestNodeLocalVolumesOfReadsThePinnedNode(t *testing.T) {
	released := nodeLocalPV("pv-old", "w9", "x", "gone")
	released.Status.Phase = corev1.VolumeReleased
	block := nodeLocalPV("pv-block", "w8", "x", "disk")
	block.Spec.NodeAffinity = nil // a cloud block volume follows its pod
	got := NodeLocalVolumesOf([]corev1.PersistentVolume{
		nodeLocalPV("pv-db", "w3", "adhar-system", "database-data-harbor-database-0"),
		released, block,
	})
	if got["w3"] != "adhar-system/database-data-harbor-database-0" {
		t.Errorf("w3 -> %q; a Bound node-local volume pins its node", got["w3"])
	}
	if _, ok := got["w9"]; ok {
		t.Error("a Released volume pins nothing; no claim depends on it")
	}
	if _, ok := got["w8"]; ok {
		t.Error("a volume with no node affinity is not node-local")
	}
}

// The node with the lowest load is still never chosen while it holds a node-local
// volume — even with no pod on it at all.
func TestANodeHoldingANodeLocalVolumeIsNeverRetired(t *testing.T) {
	workers := []corev1.Node{worker("w1"), worker("w3")}
	busy := placed("apps", "api", "w1", 500, 1)
	candidate, why := scaleDownCandidate(workers, []corev1.Pod{busy}, map[string]bool{},
		map[string]string{"w3": "adhar-system/database-data-harbor-database-0"})
	if candidate == "w3" {
		t.Fatal("the empty node holding Harbor's database volume was chosen for removal")
	}
	if candidate != "w1" {
		t.Errorf("candidate %q (%s); w1 holds no node-local volume and is safe", candidate, why)
	}
	if c, why := scaleDownCandidate([]corev1.Node{worker("w3")}, nil, map[string]bool{},
		map[string]string{"w3": "adhar-system/x"}); c != "" || why == "" {
		t.Errorf("with only the pinned node, got %q (%q); want no candidate and a reason", c, why)
	}
}

func cordoned(name string, markedAt *time.Time) *corev1.Node {
	n := worker(name)
	n.Spec.Unschedulable = true
	if markedAt != nil {
		n.Annotations = map[string]string{autoscalerCordonAnnotation: markedAt.UTC().Format(time.RFC3339)}
	}
	return &n
}

func TestAStaleAutoscalerCordonIsLiftedAndOnlyThatOne(t *testing.T) {
	stale := testNow.Add(-2 * time.Hour)
	fresh := testNow.Add(-time.Minute)
	r := newReconciler(t, &fakeScaler{},
		cordoned("stranded", &stale), // our cordon, its scale-down long gone
		cordoned("draining", &fresh), // our cordon, a scale-down in progress
		cordoned("operator", nil),    // an operator's cordon
	)
	if err := r.liftStaleCordons(context.Background()); err != nil {
		t.Fatal(err)
	}
	get := func(name string) corev1.Node {
		n := corev1.Node{}
		if err := r.Get(context.Background(), client.ObjectKey{Name: name}, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := get("stranded"); n.Spec.Unschedulable || n.Annotations[autoscalerCordonAnnotation] != "" {
		t.Error("an autoscaler cordon that outlived its scale-down was left in place; the node is stranded for good")
	}
	if !get("draining").Spec.Unschedulable {
		t.Error("a scale-down still in progress had its cordon lifted")
	}
	if !get("operator").Spec.Unschedulable {
		t.Error("an operator's cordon was lifted; only the autoscaler's own may be")
	}
}

// The cordon a drain adds is marked, so it can be told apart from an operator's.
func TestTheAutoscalersCordonIsMarked(t *testing.T) {
	w := worker("w2")
	r := newReconciler(t, &fakeScaler{}, &w)
	if _, err := r.drainNode(context.Background(), "w2"); err != nil {
		t.Fatal(err)
	}
	n := corev1.Node{}
	if err := r.Get(context.Background(), client.ObjectKey{Name: "w2"}, &n); err != nil {
		t.Fatal(err)
	}
	if !n.Spec.Unschedulable || n.Annotations[autoscalerCordonAnnotation] == "" {
		t.Errorf("drain cordoned=%v mark=%q; the autoscaler's cordon must carry its mark", n.Spec.Unschedulable, n.Annotations[autoscalerCordonAnnotation])
	}
}

// After a failed removal the node is returned to service — but only if the
// autoscaler's own cordon is what held it: an operator who cordoned it first
// (the decision skips cordoned nodes, but the cordon can land mid-scale-down)
// keeps their cordon.
func TestLiftingACordonNeverUndoesAnOperators(t *testing.T) {
	ours := testNow.Add(-time.Minute)
	r := newReconciler(t, &fakeScaler{}, cordoned("operator", nil), cordoned("ours", &ours))
	for _, n := range []string{"operator", "ours"} {
		if err := r.liftAutoscalerCordon(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	op, mine := corev1.Node{}, corev1.Node{}
	_ = r.Get(context.Background(), client.ObjectKey{Name: "operator"}, &op)
	_ = r.Get(context.Background(), client.ObjectKey{Name: "ours"}, &mine)
	if !op.Spec.Unschedulable {
		t.Error("an operator's cordon was lifted")
	}
	if mine.Spec.Unschedulable {
		t.Error("the autoscaler's own cordon was not lifted")
	}
}
