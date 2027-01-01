package apps

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var restartNow = time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)

func rolloutObj(ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("argoproj.io/v1alpha1")
	u.SetKind("Rollout")
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

func restartClients(objs ...runtime.Object) (*dynfake.FakeDynamicClient, *fake.Clientset) {
	var dynObjs, typed []runtime.Object
	for _, o := range objs {
		if _, ok := o.(*unstructured.Unstructured); ok {
			dynObjs = append(dynObjs, o)
		} else {
			typed = append(typed, o)
		}
	}
	scheme := runtime.NewScheme()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{rolloutsGVR: "RolloutList"}, dynObjs...)
	return dyn, fake.NewClientset(typed...)
}

// The templates' canary and blue/green services are Rollouts: restarting one
// through Argo Rollouts (spec.restartAt) must not touch the pod template,
// which would start a new release of the same version.
func TestRestartRestartsARolloutThroughArgoRollouts(t *testing.T) {
	dyn, cs := restartClients(rolloutObj("dev", "shop"))
	kind, err := restartWorkload(context.Background(), dyn, cs, "dev", "shop", restartNow)
	if err != nil || kind != "Rollout" {
		t.Fatalf("kind %q, err %v", kind, err)
	}
	got, _ := dyn.Resource(rolloutsGVR).Namespace("dev").Get(context.Background(), "shop", metav1.GetOptions{})
	at, _, _ := unstructured.NestedString(got.Object, "spec", "restartAt")
	if at != "2027-01-01T08:00:00Z" {
		t.Errorf("spec.restartAt = %q", at)
	}
	if _, found, _ := unstructured.NestedMap(got.Object, "spec", "template"); found {
		t.Error("the restart wrote the pod template")
	}
}

// rollingUpdate and recreate render a Deployment.
func TestRestartFallsBackToTheDeployment(t *testing.T) {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "dev", Name: "shop"}}
	dyn, cs := restartClients(d)
	kind, err := restartWorkload(context.Background(), dyn, cs, "dev", "shop", restartNow)
	if err != nil || kind != "Deployment" {
		t.Fatalf("kind %q, err %v", kind, err)
	}
	got, _ := cs.AppsV1().Deployments("dev").Get(context.Background(), "shop", metav1.GetOptions{})
	if got.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] != "2027-01-01T08:00:00Z" {
		t.Errorf("annotations = %v", got.Spec.Template.Annotations)
	}
}

func TestRestartOfNothingSaysSo(t *testing.T) {
	dyn, cs := restartClients()
	_, err := restartWorkload(context.Background(), dyn, cs, "dev", "shop", restartNow)
	if err == nil || !strings.Contains(err.Error(), `no Rollout or Deployment named "shop"`) {
		t.Fatalf("err = %v", err)
	}
}

// A Rollout that cannot be read (RBAC, an API outage) is not a missing one:
// falling through would restart a same-named Deployment instead.
func TestRestartDoesNotFallBackWhenTheRolloutCannotBeRead(t *testing.T) {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "dev", Name: "shop"}}
	dyn, cs := restartClients(d)
	dyn.PrependReactor("get", "rollouts", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewForbidden(rolloutsGVR.GroupResource(), "shop", nil)
	})
	if _, err := restartWorkload(context.Background(), dyn, cs, "dev", "shop", restartNow); err == nil || !strings.Contains(err.Error(), "get rollout") {
		t.Fatalf("err = %v", err)
	}
	got, _ := cs.AppsV1().Deployments("dev").Get(context.Background(), "shop", metav1.GetOptions{})
	if len(got.Spec.Template.Annotations) != 0 {
		t.Errorf("the Deployment was restarted: %v", got.Spec.Template.Annotations)
	}
}
