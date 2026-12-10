package adharplatform

import (
	"os"
	"regexp"
	"testing"

	"sigs.k8s.io/yaml"
)

// The argoexec image names no non-root user. With runAsNonRoot and no UID the
// kubelet refuses the init container ("image will run as root"), so every step
// of a workflow that sets no pod securityContext of its own — a team's first
// workflow — sits in CreateContainerConfigError until its deadline. The
// platform tasks hid it because each sets its own UID (EKS W0 load, 2026-12-10).
func TestTheWorkflowExecutorRunsAsANamedNonRootUser(t *testing.T) {
	const p = "../../stack/packages/application/argo-workflows/manifests/platform/workflow-controller-configmap.yaml.tmpl"
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// Cut out the executor block (the template is not YAML until rendered):
	// "  executor: |" and every line indented deeper than the key.
	m := regexp.MustCompile(`(?m)^  executor: \|\n((?:    .*\n|\s*\n)+)`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("no executor block in the workflow-controller ConfigMap template")
	}
	block := regexp.MustCompile(`(?m)^    `).ReplaceAll(m[1], nil)
	var executor struct {
		SecurityContext *struct {
			RunAsNonRoot *bool  `json:"runAsNonRoot"`
			RunAsUser    *int64 `json:"runAsUser"`
		} `json:"securityContext"`
	}
	if err := yaml.Unmarshal(block, &executor); err != nil {
		t.Fatalf("executor: %v", err)
	}
	sc := executor.SecurityContext
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Fatal("the executor must run as non-root (runAsNonRoot: true)")
	}
	if sc.RunAsUser == nil || *sc.RunAsUser == 0 {
		t.Fatal("executor sets runAsNonRoot without a non-zero runAsUser: argoexec's image names no user, so the kubelet refuses every step pod that does not set one itself")
	}
}
