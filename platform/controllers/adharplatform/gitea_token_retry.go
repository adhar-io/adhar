package adharplatform

import (
	"context"
	"fmt"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/utils"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// giteaTokenJob mints the Gitea admin API token into gitea-credential's
// `token` key, which the preview-environments ApplicationSet, the console's
// gitea-credentials ExternalSecret, Coder and the app-ci catch-up all read.
const giteaTokenJob = "gitea-token-gen"

// retryGiteaTokenJob gives the token Job another life when it gave up before
// writing the token. The foundation installers (which apply the Job) run only
// until Gitea first reports Available, so a Job that exhausted its backoff
// then stayed Failed for good: on the first live EKS run it failed while the
// cluster had no DNS (2026-12-10), and preview environments and the console
// stayed Degraded with `key "token" in secret gitea-credential not found`
// although everything they waited for had long been fixed. Every reconcile
// now checks: token missing AND Job Failed → delete the Job and apply it
// again. A Job still running, or a Secret that has its token, is left alone.
func (r *AdharPlatformReconciler) retryGiteaTokenJob(ctx context.Context, resource *v1alpha1.AdharPlatform) (bool, error) {
	var sec corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: utils.GiteaNamespace, Name: utils.GiteaAdminSecret}, &sec); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if len(sec.Data[utils.GiteaAdminTokenFieldName]) > 0 {
		return false, nil
	}
	var job batchv1.Job
	if err := r.Get(ctx, client.ObjectKey{Namespace: utils.GiteaNamespace, Name: giteaTokenJob}, &job); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !jobFailed(&job) {
		return false, nil
	}
	log.FromContext(ctx).Info("gitea-token-gen gave up before writing the Gitea admin token; running it again")
	bg := metav1.DeletePropagationBackground
	if err := r.Delete(ctx, &job, &client.DeleteOptions{PropagationPolicy: &bg}); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("deleting the failed %s Job: %w", giteaTokenJob, err)
	}
	manifest, err := giteaFS.ReadFile("resources/gitea/post-install.yaml")
	if err != nil {
		return false, err
	}
	if manifest, err = r.renderEmbedded(manifest); err != nil {
		return false, err
	}
	doc := keepManifestDocument(manifest, "Job", giteaTokenJob)
	if len(doc) == 0 {
		return false, fmt.Errorf("the Gitea post-install manifest has no Job %s", giteaTokenJob)
	}
	if err := r.applyManifest(ctx, doc, resource, "Gitea token Job (retry)"); err != nil {
		return false, err
	}
	return true, nil
}

func jobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
