package adharplatform

import (
	"context"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/utils"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The Gitea token Job is applied only while the foundation installs, so one
// that gave up (no DNS yet on the first EKS run, 2026-12-10) left preview
// environments and the console Degraded for good. A reconcile reruns it while
// the token is missing; it never touches a running Job or a Secret that has
// its token.
func TestAGiteaTokenJobThatGaveUpIsRunAgain(t *testing.T) {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = v1alpha1.AddToScheme(s)
	secret := func(token string) *corev1.Secret {
		d := map[string][]byte{"username": []byte("gitea_admin"), "password": []byte("x")}
		if token != "" {
			d["token"] = []byte(token)
		}
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: utils.GiteaAdminSecret, Namespace: utils.GiteaNamespace}, Data: d}
	}
	job := func(failed bool) *batchv1.Job {
		j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: giteaTokenJob, Namespace: utils.GiteaNamespace, UID: "old"}}
		if failed {
			j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
		}
		return j
	}
	platform := &v1alpha1.AdharPlatform{ObjectMeta: metav1.ObjectMeta{Name: "adhar", Namespace: utils.GiteaNamespace, UID: "p"}}
	cases := []struct {
		name  string
		objs  []client.Object
		rerun bool
	}{
		{"token missing, Job failed: rerun", []client.Object{secret(""), job(true)}, true},
		{"token missing, Job still running: wait", []client.Object{secret(""), job(false)}, false},
		{"token present, Job failed: nothing to do", []client.Object{secret("t"), job(true)}, false},
		{"token missing, no Job: nothing to rerun", []client.Object{secret("")}, false},
	}
	for _, c := range cases {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(append(c.objs, platform)...).WithStatusSubresource(&batchv1.Job{}).Build()
		r := &AdharPlatformReconciler{Client: cl, Scheme: s}
		rerun, err := r.retryGiteaTokenJob(context.Background(), platform)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if rerun != c.rerun {
			t.Errorf("%s: rerun = %v, want %v", c.name, rerun, c.rerun)
		}
		var got batchv1.Job
		err = cl.Get(context.Background(), client.ObjectKey{Namespace: utils.GiteaNamespace, Name: giteaTokenJob}, &got)
		if c.rerun {
			if err != nil {
				t.Errorf("%s: the Job was not applied again: %v", c.name, err)
			} else if jobFailed(&got) || got.UID == "old" {
				t.Errorf("%s: the failed Job is still the one there", c.name)
			}
		}
	}
}
