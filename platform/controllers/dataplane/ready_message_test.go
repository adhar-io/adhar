package dataplane

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
)

// A plane past a failure must stop reporting it. vc-aks kept "has no bearer
// token" on Ready while it converged, ten minutes after it had joined the fleet
// with a token (AKS, 2026-12-10): Ready must name the phase it now waits on.
func TestAConvergingPlaneDoesNotKeepAResolvedFailure(t *testing.T) {
	s := identityScheme(t)
	dp := compositePlane("azure")
	dp.Name = "vc-aks"
	r := &DataPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(dp).WithStatusSubresource(dp).Build(), Scheme: s}
	ctx := context.Background()

	if _, err := r.fail(ctx, dp, v1alpha1.DataPlaneFleetJoined, errString("the kubeconfig has no bearer token")); err != nil {
		t.Fatal(err)
	}
	r.setCond(dp, v1alpha1.DataPlaneInfraReady, metav1.ConditionTrue, v1alpha1.ReasonInfraReady, "cluster reachable")
	r.setCond(dp, v1alpha1.DataPlaneRegistered, metav1.ConditionTrue, v1alpha1.ReasonReady, "registered")
	r.setCond(dp, v1alpha1.DataPlaneFleetJoined, metav1.ConditionTrue, v1alpha1.ReasonReady, "fleet member ready")
	r.setCond(dp, v1alpha1.DataPlaneAgentsReady, metav1.ConditionFalse, v1alpha1.ReasonAgentsProgressing, "agents converging")
	if _, err := r.progress(ctx, dp, 20*time.Second); err != nil {
		t.Fatal(err)
	}

	ready := meta.FindStatusCondition(dp.Status.Conditions, v1alpha1.DataPlaneReady)
	if ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %+v; a converging plane is not Ready", ready)
	}
	if strings.Contains(ready.Message, "bearer token") || ready.Reason == v1alpha1.ReasonError {
		t.Fatalf("Ready still reports the resolved failure: %s: %q", ready.Reason, ready.Message)
	}
	if ready.Reason != v1alpha1.ReasonAgentsProgressing || !strings.Contains(ready.Message, v1alpha1.DataPlaneAgentsReady) {
		t.Fatalf("Ready = %s: %q; want the phase it waits on (AgentsReady)", ready.Reason, ready.Message)
	}
}

type errString string

func (e errString) Error() string { return string(e) }
