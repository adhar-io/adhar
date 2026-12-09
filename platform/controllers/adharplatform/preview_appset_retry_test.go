package adharplatform

import (
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/yaml"
)

// A preview Application is created when the PR is labelled, long before app-ci
// has built and signed its image, so its first syncs are refused by the
// signature policy. Argo CD never auto-syncs a head SHA again once the retries
// are spent, so a bounded retry leaves every preview whose build outlasts it
// empty until the next push (GKE, 2026-12-09: limit 5 ran out at 9.5 min, the
// build signed at 11). The retry must not run out.
func TestPreviewApplicationsRetryUntilTheSignedImageExists(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "application", "adhar-preview-environments", "manifests", "20-preview-appset.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var appset struct {
		Kind string `json:"kind"`
		Spec struct {
			Template struct {
				Spec struct {
					SyncPolicy struct {
						Automated *struct{} `json:"automated"`
						Retry     *struct {
							Limit   *int64 `json:"limit"`
							Backoff struct {
								MaxDuration string `json:"maxDuration"`
							} `json:"backoff"`
						} `json:"retry"`
					} `json:"syncPolicy"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &appset); err != nil {
		t.Fatal(err)
	}
	if appset.Kind != "ApplicationSet" {
		t.Fatalf("20-preview-appset.yaml holds a %q, want the ApplicationSet", appset.Kind)
	}
	sp := appset.Spec.Template.Spec.SyncPolicy
	if sp.Automated == nil {
		t.Fatal("preview Applications must auto-sync, or a labelled PR never deploys")
	}
	if sp.Retry == nil || sp.Retry.Limit == nil || *sp.Retry.Limit >= 0 {
		t.Fatal("preview Applications must retry without limit (retry.limit: -1): a bounded retry runs out " +
			"while app-ci is still signing the image, and Argo CD never retries that head SHA again")
	}
	if sp.Retry.Backoff.MaxDuration == "" {
		t.Fatal("an unbounded retry needs a backoff.maxDuration, or a broken preview is retried at the base interval forever")
	}
}
