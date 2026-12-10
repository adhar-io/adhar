package adharplatform

import "testing"

// Argo's agent pod (every `http:` step) mounts the executor's
// `<sa>.service-account-token` Secret, and since Kubernetes 1.24 nothing
// creates one: on AWS (2026-12-10) the agent sat in Init for 49 minutes on
// `secret "adhar-workflow.service-account-token" not found`. Every namespace
// that composes the executor ServiceAccount composes its token beside it.
func TestWorkflowExecutorHasTheTokenArgosAgentMounts(t *testing.T) {
	const sa, token = "adhar-workflow", "adhar-workflow.service-account-token"
	check := func(t *testing.T, what string, docs []map[string]any, ns string) {
		t.Helper()
		if composedManifest(docs, "ServiceAccount", sa) == nil {
			t.Fatalf("%s: no ServiceAccount %s", what, sa)
		}
		s := composedManifest(docs, "Secret", token)
		if s == nil {
			t.Fatalf("%s: no Secret %s; every http: step's agent pod waits for it forever", what, token)
		}
		if s["type"] != "kubernetes.io/service-account-token" {
			t.Errorf("%s: %s has type %v; want kubernetes.io/service-account-token", what, token, s["type"])
		}
		if got := dig(s, "metadata", "annotations", "kubernetes.io/service-account.name"); got != sa {
			t.Errorf("%s: %s names account %v; want %s", what, token, got, sa)
		}
		if got := dig(s, "metadata", "namespace"); got != ns {
			t.Errorf("%s: %s in namespace %v; want %s", what, token, got, ns)
		}
	}
	for _, tier := range []string{"dev", "prod"} {
		check(t, "env/"+tier, renderGoTemplate(t, workflowEnvRequest(tier, nil, true), "compositions", "env", "local.yaml"), "shop-"+tier)
		if docs := renderGoTemplate(t, workflowEnvRequest(tier, nil, false), "compositions", "env", "local.yaml"); composedManifest(docs, "Secret", token) != nil {
			t.Errorf("env/%s without Argo Workflows composes the executor token", tier)
		}
	}
	check(t, "project", renderGoTemplate(t, workflowProjectRequest(true), "compositions", "project", "local.yaml"), "shop")
}
