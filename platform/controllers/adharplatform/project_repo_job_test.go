package adharplatform

import (
	"strings"
	"testing"
)

// projectRepoJob returns the composed Object wrapping the project's repository
// Job, failing on a Job composed directly: a namespaced XR puts what it composes
// directly in its OWN namespace, so a tenant Project's Job ran in `<org>`,
// where gitea-credential does not exist, and never created the repository
// (AWS, 2026-12-10).
func projectRepoJob(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	var found map[string]any
	for _, d := range docs {
		if d["kind"] == "Job" {
			t.Errorf("a Job is composed directly (%v): it lands in the XR's namespace, not adhar-system", dig(d, "metadata", "name"))
		}
		m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any)
		if d["kind"] == "Object" && m != nil && m["kind"] == "Job" && strings.HasPrefix(toString(dig(m, "metadata", "name")), "project-repo-") {
			found = d
		}
	}
	if found == nil {
		t.Fatal("no Object wraps the project-repo Job")
	}
	return found
}


func TestTheProjectRepoJobRunsInThePlatformNamespace(t *testing.T) {
	req := workflowProjectRequest(false)
	obj := projectRepoJob(t, renderGoTemplate(t, req, "compositions", "project", "local.yaml"))
	job := dig(obj, "spec", "forProvider", "manifest").(map[string]any)
	if ns := dig(job, "metadata", "namespace"); ns != "adhar-system" {
		t.Errorf("repo Job in %v; want adhar-system, where gitea-credential lives", ns)
	}
	if ttl := dig(job, "spec", "ttlSecondsAfterFinished"); ttl != nil {
		t.Errorf("repo Job has ttlSecondsAfterFinished %v; provider-kubernetes would re-create and re-run it", ttl)
	}
	res := toString(dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name"))
	if dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "False" {
		t.Error("the repo Object is Ready before its Job succeeded")
	}
	// Once observed succeeded, it is Ready.
	req["observed"].(map[string]any)["resources"] = map[string]any{res: map[string]any{"resource": map[string]any{
		"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": map[string]any{"succeeded": 1}}}}}}}
	if got := dig(projectRepoJob(t, renderGoTemplate(t, req, "compositions", "project", "local.yaml")), "metadata", "annotations", "gotemplating.fn.crossplane.io/ready"); got != "True" {
		t.Errorf("the repo Object is %v after its Job succeeded; want True", got)
	}
	// A changed declaration is a new Job (a hash-named Job never runs twice).
	other := workflowProjectRequest(false)
	other["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["spec"].(map[string]any)["parameters"].(map[string]any)["description"] = "changed"
	if dig(projectRepoJob(t, renderGoTemplate(t, other, "compositions", "project", "local.yaml")), "spec", "forProvider", "manifest", "metadata", "name") == dig(job, "metadata", "name") {
		t.Error("a changed declaration keeps the same Job name; the hash-named Job would never run again")
	}
}
