package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Pipeline composition must say how its composed resources become ready:
// with function-auto-ready, or by every template marking its own resources
// (gotemplating.fn.crossplane.io/ready). With neither, Crossplane marks
// nothing ready and the XR reads "Unready resources: …" for ever. The GKE
// Cluster of a composite DataPlane did exactly that on 2026-12-09: the cluster
// and its node pool were Ready=True in GCP, the XR stayed Ready=False, and the
// DataPlane waited on "waiting for infra" indefinitely. AWS, Azure and Civo
// shared the omission; only DigitalOcean's composition carried the step.
func TestEveryPipelineCompositionHasAReadinessSource(t *testing.T) {
	root := filepath.Join(controlPlaneDir(t), "compositions")
	checked := 0
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := string(b)
		if !strings.Contains(s, "kind: Composition") || !strings.Contains(s, "mode: Pipeline") {
			return nil
		}
		checked++
		if strings.Contains(s, "name: function-auto-ready") ||
			strings.Contains(s, "gotemplating.fn.crossplane.io/ready") ||
			strings.Contains(s, "krm.kcl.dev/ready") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		t.Errorf("%s: no function-auto-ready step and no resource marks itself ready, so the XR can never be Ready", rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 40 {
		t.Fatalf("checked only %d Pipeline compositions; the walk is not reading the compositions tree", checked)
	}
}
