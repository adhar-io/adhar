package autoscaler

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"adhar-io/adhar/api/v1alpha1"
)

// minWorkers was read only as a scale-down limit: raising it from 3 to 4 on a
// busy BYO cluster with three workers changed nothing (2026-12-15). It is a
// floor in both directions, counted in machines that exist.
func TestTheAutoscalerRestoresTheMinWorkersFloor(t *testing.T) {
	busy := func(nodes ...corev1.Node) Snapshot {
		s := Snapshot{
			Spec:  (&v1alpha1.AutoscalingSpec{Enabled: true, MinWorkers: 4, MaxWorkers: 6}).WithDefaults(),
			Nodes: append([]corev1.Node{controlPlane()}, nodes...),
			Now:   testNow,
		}
		// Busy enough to sit between the two thresholds: neither the
		// utilisation scale-up nor a scale-down would act on its own.
		for _, n := range nodes {
			s.Pods = append(s.Pods, placed("apps", "p-"+n.Name, n.Name, 2500, 4))
		}
		return s
	}

	d := Decide(busy(worker("w1"), worker("w2"), worker("w3")))
	if d.Action != ActionScaleUp || d.Workers+d.ScaleUpBy != 4 {
		t.Fatalf("three workers under minWorkers=4: %s to %d (%s), want a scale-up to 4", d.Action, d.Workers+d.ScaleUpBy, d.Reason)
	}

	// Two short: both come back in one step.
	if d := Decide(busy(worker("w1"), worker("w2"))); d.Action != ActionScaleUp || d.Workers+d.ScaleUpBy != 4 {
		t.Errorf("two workers under minWorkers=4: %s to %d (%s), want a scale-up to 4", d.Action, d.Workers+d.ScaleUpBy, d.Reason)
	}

	// Within the cooldown it waits.
	s := busy(worker("w1"), worker("w2"), worker("w3"))
	recent := metav1.NewTime(testNow.Add(-time.Minute))
	s.Status.LastScaleUp = &recent
	if d := Decide(s); d.Action != ActionNone {
		t.Errorf("restored the floor inside the cooldown: %s (%s)", d.Action, d.Reason)
	}

	// A cordoned worker still exists: draining one for maintenance must not
	// buy a fifth.
	cordoned := worker("w4")
	cordoned.Spec.Unschedulable = true
	if d := Decide(busy(worker("w1"), worker("w2"), worker("w3"), cordoned)); d.Action == ActionScaleUp {
		t.Errorf("a cordoned worker was replaced: %s", d.Reason)
	}

	// Below the floor WITH a cordoned member: the target is the floor in
	// machines (providers plan against the nodes they have), not the
	// schedulable count plus the shortfall.
	if d := Decide(busy(worker("w1"), worker("w2"), cordoned)); d.Action != ActionScaleUp || d.Workers+d.ScaleUpBy != 4 {
		t.Errorf("three machines (one cordoned) under minWorkers=4: %s to %d (%s), want a scale-up to 4", d.Action, d.Workers+d.ScaleUpBy, d.Reason)
	}

	// One being deleted does not count: it is going.
	leaving := worker("w4")
	gone := metav1.NewTime(testNow)
	leaving.DeletionTimestamp = &gone
	if d := Decide(busy(worker("w1"), worker("w2"), worker("w3"), leaving)); d.Action != ActionScaleUp {
		t.Errorf("a worker being deleted held the floor: %s (%s)", d.Action, d.Reason)
	}

	// maxWorkers still wins over a floor set above it.
	s = busy(worker("w1"), worker("w2"))
	s.Spec.MinWorkers, s.Spec.MaxWorkers = 5, 3
	if d := Decide(s); d.Action != ActionScaleUp || d.Workers+d.ScaleUpBy != 3 {
		t.Errorf("floor above maxWorkers: %s to %d (%s), want 3", d.Action, d.Workers+d.ScaleUpBy, d.Reason)
	}

	// At the floor nothing happens.
	if d := Decide(busy(worker("w1"), worker("w2"), worker("w3"), worker("w4"))); d.Action != ActionNone {
		t.Errorf("at minWorkers: %s (%s)", d.Action, d.Reason)
	}
}
