package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// Every label the stack ships must be one the API server accepts.
//
// On the DigitalOcean cluster (2026-11-28) the step catalogue carried
// `adhar.io/catalog-tags: approvals,checks,load`. A comma is not allowed in a
// label value, so the API server rejected the ClusterWorkflowTemplate — and
// because Argo CD applies a package as one sync, that one object held back
// EVERY other change in argo-workflows (both Deployments, the SSO
// ExternalSecret, the HTTPRoute, five policies) with the app stuck OutOfSync.
// Nothing offline noticed: the YAML is valid and kustomize does not validate
// label syntax. This checks the RENDERED stack, the exact text Gitea receives.
func TestEveryStackLabelIsOneTheAPIServerAccepts(t *testing.T) {
	stack, err := filepath.Abs("../../stack")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stack); err != nil {
		t.Skip("platform/stack not available")
	}
	spec := v1alpha1.BuildCustomizationSpec{Protocol: "https", Host: globals.DefaultHostName, Port: "8443"}
	spec.Normalize()
	out, cleanup, err := stageStack(stack, spec, spec.TXTOwnerID())
	if err != nil {
		t.Fatalf("staging stack: %v", err)
	}
	defer cleanup()

	checked := 0
	_ = filepath.Walk(filepath.Join(out, "packages"), func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() && info.Name() == "policy-tests" {
			return filepath.SkipDir // Kyverno fixtures: invalid input on purpose, never shipped
		}
		if info.IsDir() || !(strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")) {
			return nil
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		rel, _ := filepath.Rel(out, p)
		for _, doc := range strings.Split(string(raw), "\n---") {
			var obj map[string]any
			if yaml.Unmarshal([]byte(doc), &obj) != nil || obj == nil {
				continue // not a manifest (Helm values, a script, a template fragment)
			}
			if _, ok := obj["kind"]; !ok {
				continue
			}
			for _, where := range labelMaps(obj) {
				for k, v := range where.labels {
					s, ok := v.(string)
					if !ok {
						continue // a number or bool is a different error, caught by the schema
					}
					if strings.Contains(s, "{{") || strings.Contains(k, "{{") {
						continue // rendered later by Helm, Crossplane or Kargo, not by the stack
					}
					checked++
					for _, msg := range validation.IsQualifiedName(k) {
						t.Errorf("%s: %s label key %q: %s", rel, where.at, k, msg)
					}
					for _, msg := range validation.IsValidLabelValue(s) {
						t.Errorf("%s: %s label %s=%q: %s", rel, where.at, k, s, msg)
					}
				}
			}
		}
		return nil
	})
	if checked < 1000 {
		t.Fatalf("only %d labels checked; the walk is not reading the stack", checked)
	}
}

type labelMap struct {
	at     string
	labels map[string]any
}

// labelMaps returns the label maps of an object and of the pod template a
// workload stamps out (Deployment, StatefulSet, DaemonSet, Job, CronJob).
func labelMaps(obj map[string]any) []labelMap {
	var out []labelMap
	if l := nestedMap(obj, "metadata", "labels"); l != nil {
		out = append(out, labelMap{"metadata", l})
	}
	if l := nestedMap(obj, "spec", "template", "metadata", "labels"); l != nil {
		out = append(out, labelMap{"pod template", l})
	}
	if l := nestedMap(obj, "spec", "jobTemplate", "spec", "template", "metadata", "labels"); l != nil {
		out = append(out, labelMap{"cron pod template", l})
	}
	return out
}
