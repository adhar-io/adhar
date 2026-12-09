package dataplane

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A fleet hub that is installed but does not answer must not be skipped on the
// first try: the member left behind was inherited by the recreated vc-aks with
// the old plane's connection (AKS, 2026-12-10). It must still not hold a
// deletion for ever, and a hub that is not installed never holds one.
func TestAPlaneLeavesTheFleetBeforeItIsGone(t *testing.T) {
	unanswering := fake.NewClientBuilder().WithScheme(fleetScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return errors.New("net/http: TLS handshake timeout")
		},
	}).Build()

	for name, c := range map[string]struct {
		karmada   bool
		deletedAt time.Duration
		wantRetry bool
	}{
		"hub installed, not answering, just deleted": {true, time.Minute, true},
		"hub installed, not answering for too long":  {true, fleetLeavePatience + time.Minute, false},
		"hub not installed":                          {false, time.Minute, false},
	} {
		r, _ := newReconciler(t, memberKubeconfig, c.karmada)
		r.FleetClientFor = func(*rest.Config) (client.Client, error) { return unanswering, nil }
		dp := testDataPlane()
		dp.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-c.deletedAt)}
		if got := r.leaveFleet(context.Background(), dp); got != c.wantRetry {
			t.Errorf("%s: retry = %v, want %v", name, got, c.wantRetry)
		}
	}

	r, _ := newReconciler(t, memberKubeconfig, true)
	dp := testDataPlane()
	dp.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	if r.leaveFleet(context.Background(), dp) {
		t.Error("a hub that answers was retried")
	}
}

// finalize must act on that answer: while it retries, nothing after the fleet
// step (the Argo CD registration, the plane's cluster, the finalizer) goes.
func TestFinalizeWaitsForTheFleetToLetGo(t *testing.T) {
	unanswering := fake.NewClientBuilder().WithScheme(fleetScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return errors.New("net/http: TLS handshake timeout")
		},
	}).Build()
	r, _ := newReconciler(t, memberKubeconfig, true)
	r.FleetClientFor = func(*rest.Config) (client.Client, error) { return unanswering, nil }
	dp := testDataPlane()
	dp.Finalizers = []string{dataPlaneFinalizer}
	dp.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	res, err := r.finalize(context.Background(), dp)
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("finalize went on past an unanswering fleet hub (result %+v)", res)
	}
	if len(dp.Finalizers) != 1 {
		t.Fatalf("the finalizer was removed while the fleet member remains: %v", dp.Finalizers)
	}
}
