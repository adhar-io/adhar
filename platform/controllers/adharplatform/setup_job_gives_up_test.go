package adharplatform

import (
	"strings"
	"testing"
)

// The Organisation, Team, Repository and Bucket setup Jobs are named by a hash
// of their declaration and run with restartPolicy OnFailure, so every container
// restart counts against backoffLimit. On GKE (2026-12-09) Harbor answered with
// a certificate for its old address for two hours; org-adhar-setup used up a
// budget of 20 restarts (~1.6 h at the 6-minute cap), failed for good, and the
// Organisation said "keeps retrying" while nothing would ever run it again.
// The budget now outlasts a platform service outage, and a Job that has given
// up says so and names the command that reruns it.

const setupJobBudget = 1000

func TestSetupJobsOutlastAPlatformServiceOutage(t *testing.T) {
	for _, f := range [][]string{
		{"compositions", "organisation", "local.yaml"},
		{"compositions", "team", "local.yaml"},
		{"compositions", "repository", "local.yaml"},
		{"compositions", "bucket", "local-rustfs.yaml"},
	} {
		src := readConfigurationFile(t, f...)
		if strings.Count(src, "restartPolicy: OnFailure") == 0 {
			t.Errorf("%s: the setup Job no longer restarts in place; revisit what its budget counts", strings.Join(f, "/"))
		}
		if !strings.Contains(src, "backoffLimit: 1000\n") {
			t.Errorf("%s: the setup Job's backoffLimit is not %d; at 20 a Harbor/Gitea outage of ~1.6 h leaves a Job that never runs again", strings.Join(f, "/"), setupJobBudget)
		}
	}
}

// failedJobStatus is a Job with failed pods; gaveUp adds the terminal Failed
// condition, preceded by FailureTarget as Kubernetes 1.31+ writes it when
// withTarget is set, alone as older releases do.
func failedJobStatus(gaveUp, withTarget bool) map[string]any {
	st := map[string]any{"failed": 3, "conditions": []any{map[string]any{"type": "Failed", "status": "False"}}}
	if gaveUp {
		var cs []any
		if withTarget {
			cs = append(cs, map[string]any{"type": "FailureTarget", "status": "True"})
		}
		st["conditions"] = append(cs, map[string]any{"type": "Failed", "status": "True", "reason": "BackoffLimitExceeded"})
	}
	return st
}

// setupJobCondition renders a composition twice: once to learn the setup
// Job's composition-resource-name, then with that resource observed in the
// given state, and returns the condition of the given type.
func setupJobCondition(t *testing.T, req func() map[string]any, condType string, status map[string]any, parts ...string) map[string]any {
	t.Helper()
	first, err := tryRenderGoTemplate(t, req(), parts...)
	if err != nil {
		t.Fatalf("%s does not render: %v", strings.Join(parts, "/"), err)
	}
	res := ""
	for _, d := range first {
		if dig(d, "kind") != "Object" || dig(d, "spec", "forProvider", "manifest", "kind") != "Job" {
			continue
		}
		name, _ := dig(d, "spec", "forProvider", "manifest", "metadata", "name").(string)
		if strings.Contains(name, "setup") || strings.Contains(name, "gitea") || strings.HasPrefix(name, "repo-") {
			res, _ = dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name").(string)
		}
	}
	if res == "" {
		t.Fatalf("%s: found no setup Job Object", strings.Join(parts, "/"))
	}
	r := req()
	obs := r["observed"].(map[string]any)
	obs["resources"] = map[string]any{res: map[string]any{"resource": map[string]any{
		"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": status}}},
	}}}
	docs, err := tryRenderGoTemplate(t, r, parts...)
	if err != nil {
		t.Fatalf("%s does not render with the Job observed: %v", strings.Join(parts, "/"), err)
	}
	for _, d := range docs {
		if d["kind"] != "ClaimConditions" {
			continue
		}
		for _, c := range toSlice(d["conditions"]) {
			if m, _ := c.(map[string]any); m["type"] == condType {
				return m
			}
		}
	}
	t.Fatalf("%s: no %s condition", strings.Join(parts, "/"), condType)
	return nil
}

func TestASetupJobThatGaveUpSaysSoAndHowToRerunIt(t *testing.T) {
	for _, c := range []struct {
		what, cond string
		req        func() map[string]any
		parts      []string
	}{
		{"Organisation", "CredentialsReady", func() map[string]any {
			return tenancyRequest("Organisation", "acme", map[string]any{"name": "acme"})
		}, []string{"compositions", "organisation", "local.yaml"}},
		{"Team", "GiteaTeamReady", func() map[string]any {
			return tenancyRequest("Team", "acme-web", map[string]any{"name": "web", "organisation": "acme"})
		}, []string{"compositions", "team", "local.yaml"}},
		{"Repository", "Provisioned", func() map[string]any {
			return withExtras(tenancyRequest("Repository", "shop", map[string]any{"organisation": "acme"}), map[string][]map[string]any{
				"tenantNamespace": {nsObj("adhar-system", nil)},
			})
		}, []string{"compositions", "repository", "local.yaml"}},
	} {
		retrying := setupJobCondition(t, c.req, c.cond, failedJobStatus(false, false), c.parts...)
		if retrying["reason"] != "Retrying" {
			t.Errorf("%s: a Job still within its budget reports %v, want Retrying", c.what, retrying["reason"])
		}
		for _, withTarget := range []bool{true, false} {
			gave := setupJobCondition(t, c.req, c.cond, failedJobStatus(true, withTarget), c.parts...)
			if gave["status"] != "False" || gave["reason"] != "GaveUp" {
				t.Errorf("%s (FailureTarget=%v): a Job whose Failed condition is True reports %v/%v; it will never run again, so it must not read as retrying", c.what, withTarget, gave["status"], gave["reason"])
			}
			if m, _ := gave["message"].(string); !strings.Contains(m, "kubectl -n adhar-system delete job ") {
				t.Errorf("%s: GaveUp message %q does not name the command that reruns the Job", c.what, m)
			}
		}
		done := setupJobCondition(t, c.req, c.cond, map[string]any{"succeeded": 1, "failed": 2}, c.parts...)
		if done["status"] != "True" {
			t.Errorf("%s: a Job that succeeded after failures reports %v", c.what, done["status"])
		}
	}
}
