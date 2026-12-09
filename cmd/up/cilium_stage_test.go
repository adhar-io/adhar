package up

import (
	"context"
	"os"
	"regexp"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func ciliumDS(ns string, desired, ready int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cilium", Namespace: ns, Labels: map[string]string{"k8s-app": "cilium"}},
		Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: desired, NumberReady: ready},
	}
}

// The "Cilium & Gateway" stage ticked on GKE with no Cilium pod in the
// cluster: the gate must be a running agent on every scheduled node, wherever
// the cluster keeps its Cilium.
func TestTheCiliumStageWaitsForRunningAgents(t *testing.T) {
	s := runtime.NewScheme()
	_ = appsv1.AddToScheme(s)
	for _, tc := range []struct {
		name string
		objs []client.Object
		want bool
	}{
		{"no Cilium at all", nil, false},
		{"refused every pod (GKE quota)", []client.Object{ciliumDS("adhar-system", 0, 0)}, false},
		{"still rolling out", []client.Object{ciliumDS("adhar-system", 7, 3)}, false},
		{"every agent Ready", []client.Object{ciliumDS("adhar-system", 7, 7)}, true},
		{"the cluster's own Cilium", []client.Object{ciliumDS("kube-system", 3, 3)}, true},
		// GKE Dataplane V2's anetd carries k8s-app=cilium too; it is not ours
		// and says nothing about whether the platform's Cilium runs.
		{"only GKE's anetd", []client.Object{func() client.Object {
			ds := ciliumDS("kube-system", 3, 3)
			ds.Name = "anetd"
			return ds
		}()}, false},
	} {
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.objs...).Build()
		if got := ciliumReady(context.Background(), c); got != tc.want {
			t.Errorf("%s: ciliumReady = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// ...and the poller must actually ask it before ticking the stage.
func TestTheGatewayStageIsGatedOnCilium(t *testing.T) {
	src, err := os.ReadFile("local.go")
	if err != nil {
		t.Fatal(err)
	}
	gate := regexp.MustCompile(`if st\.Gateway\.Available && ciliumReady\(ctx, c\) \{\s*tracker\.Done\(idx\.gateway\(\)\)`)
	if !gate.Match(src) {
		t.Error("pollPlatformStages ticks \"Cilium & Gateway\" without checking that Cilium runs")
	}
}
