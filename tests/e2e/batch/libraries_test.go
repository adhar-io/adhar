package batch

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func run(name, status, reason string) unstructured.Unstructured {
	u := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": name},
	}}
	if status != "" {
		u.Object["status"] = map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": "Succeeded", "status": status, "reason": reason},
		}}
	}
	return u
}

// A scaffold must not start while the library its first build resolves from
// Nexus is still being released (AWS compute, 2026-12-10).
func TestTheScaffoldWaitsForTheLibraryRelease(t *testing.T) {
	cases := []struct {
		name     string
		runs     []unstructured.Unstructured
		pipeline bool
		want     bool
	}{
		{"package off: nothing will ever release it", nil, false, true},
		{"pipeline installed, no run queued yet", nil, true, false},
		{"release still running", []unstructured.Unstructured{run("r1", "Unknown", "Running")}, true, false},
		{"release not yet reporting", []unstructured.Unstructured{run("r1", "", "")}, true, false},
		{"only a failed release", []unstructured.Unstructured{run("r1", "False", "Failed")}, true, false},
		{"a retry succeeded after a failure", []unstructured.Unstructured{run("r1", "False", "Failed"), run("r2", "True", "Succeeded")}, true, true},
		{"released earlier, a newer release in flight", []unstructured.Unstructured{run("r1", "True", "Succeeded"), run("r2", "Unknown", "Running")}, true, true},
		{"released", []unstructured.Unstructured{run("r1", "True", "Succeeded")}, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, why := libraryReleased("adhar-kit", c.runs, c.pipeline)
			if got != c.want {
				t.Fatalf("libraryReleased = %v (%s), want %v", got, why, c.want)
			}
			if !got && why == "" {
				t.Fatal("a wait must say what it is waiting for")
			}
		})
	}
}

func TestTheScaffoldWaitsForEveryTemplateLibrary(t *testing.T) {
	want := map[string]bool{"adhar-kit": false, "adhar-ui": false}
	for _, l := range scaffoldLibraries {
		want[l] = true
	}
	for l, ok := range want {
		if !ok {
			t.Errorf("the scaffold does not wait for %s", l)
		}
	}
}

// A ballast the kubelet refused is re-placed at what fits now (AWS compute,
// 2026-12-10: OutOfcpu after the platform started pods on the node).
func TestARefusedBallastIsReplacedWithWhatFitsNow(t *testing.T) {
	refused := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "OutOfcpu"}}
	if !ballastRefused(refused) {
		t.Error("an OutOfcpu ballast is not seen as refused")
	}
	for _, p := range []*corev1.Pod{
		{Status: corev1.PodStatus{Phase: corev1.PodPending}},
		{Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}},
		// Only a terminal pod is refused: one still Pending may yet be admitted.
		{Status: corev1.PodStatus{Phase: corev1.PodPending, Reason: "OutOfcpu"}},
	} {
		if ballastRefused(p) {
			t.Errorf("%s/%s is not a kubelet admission refusal", p.Status.Phase, p.Status.Reason)
		}
	}
	if r, ok := reBallast(Room{MilliCPU: 6390}, Room{MilliCPU: 5210}); !ok || r.MilliCPU != 5190 {
		t.Errorf("re-placed %v %v, want 5190m: what is free now, less 20m", r, ok)
	}
	if r, ok := reBallast(Room{MilliCPU: 300}, Room{MilliCPU: 5000}); !ok || r.MilliCPU != 300 {
		t.Errorf("re-placed %v %v, want the planned 300m: never more than planned", r, ok)
	}
	if _, ok := reBallast(Room{MilliCPU: 6390}, Room{MilliCPU: 25}); ok {
		t.Error("a node with 5m to spare must get no ballast")
	}
}
