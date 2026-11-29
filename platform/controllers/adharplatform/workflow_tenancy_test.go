package adharplatform

// Team workflows run in the team's own namespaces (docs/design/0026 §4.3, §5.6):
// every Environment namespace and every Project home namespace gets the
// `adhar-workflow` ServiceAccount the controller's workflowDefaults name, bound to
// the executor, `view` and launcher roles, and each environment namespace gets the
// running-workflow limit the controller reads from its label. Composed only on a
// cluster whose workflows CRD exists, so a cluster without Argo Workflows (the
// local profile) renders exactly what it did before. These render the
// compositions the way function-go-templating does (renderGoTemplate), with and
// without the CRD among the required resources.

import (
	"fmt"
	"path/filepath"
	"sort"
	"testing"
)

const workflowExecutorSA = "adhar-workflow"

// The ClusterRole each composed RoleBinding grants the executor identity.
var workflowExecutorBindings = map[string]string{
	"adhar-workflow-executor": "adhar-workflow-executor",
	"adhar-workflow-view":     "view",
	"adhar-workflow-launcher": "adhar-workflow-launcher",
}

func argoWorkflowsCRDPresent() map[string]any {
	return map[string]any{"argoWorkflowsCRD": map[string]any{"items": []any{map[string]any{"resource": map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "workflows.argoproj.io"},
	}}}}}
}

func workflowEnvRequest(tier string, params map[string]any, argo bool) map[string]any {
	p := map[string]any{"name": "shop-" + tier, "tier": tier, "environment": tier, "organisation": "acme",
		"team": "payments", "project": "shop", "access": "admin"}
	for k, v := range params {
		p[k] = v
	}
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Environment",
		"metadata": map[string]any{"name": "shop-" + tier, "namespace": "team-payments"},
		"spec":     map[string]any{"parameters": p},
	}}}}
	if argo {
		req["extraResources"] = argoWorkflowsCRDPresent()
	}
	return req
}

func workflowProjectRequest(argo bool) map[string]any {
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Project",
		"metadata": map[string]any{"name": "shop", "namespace": "team-payments"},
		"spec":     map[string]any{"parameters": map[string]any{"organisation": "acme", "team": "payments"}},
	}}}}
	if argo {
		req["extraResources"] = argoWorkflowsCRDPresent()
	}
	return req
}

// executorIdentity returns what the rendered documents give adhar-workflow in ns:
// whether its ServiceAccount exists, and RoleBinding name -> ClusterRole.
func executorIdentity(t *testing.T, docs []map[string]any, ns string) (bool, map[string]string) {
	t.Helper()
	sa := false
	bindings := map[string]string{}
	for _, m := range manifestsOfKind(docs, "ServiceAccount") {
		if dig(m, "metadata", "name") == workflowExecutorSA && dig(m, "metadata", "namespace") == ns {
			sa = true
		}
	}
	for _, m := range manifestsOfKind(docs, "RoleBinding") {
		subjects, _ := m["subjects"].([]any)
		for _, s := range subjects {
			sm, _ := s.(map[string]any)
			if sm["kind"] != "ServiceAccount" || sm["name"] != workflowExecutorSA {
				continue
			}
			if sm["namespace"] != ns || dig(m, "metadata", "namespace") != ns {
				t.Errorf("RoleBinding %v binds %s/%s in namespace %v; the executor identity is bound only in its own namespace %s",
					dig(m, "metadata", "name"), sm["namespace"], sm["name"], dig(m, "metadata", "namespace"), ns)
			}
			if dig(m, "roleRef", "kind") != "ClusterRole" {
				t.Errorf("RoleBinding %v refers to a %v; the executor roles are ClusterRoles bound per namespace", dig(m, "metadata", "name"), dig(m, "roleRef", "kind"))
			}
			bindings[fmt.Sprint(dig(m, "metadata", "name"))] = fmt.Sprint(dig(m, "roleRef", "name"))
		}
	}
	return sa, bindings
}

func requiresArgoWorkflowsCRD(docs []map[string]any) bool {
	for _, d := range docs {
		if d["kind"] != "ExtraResources" {
			continue
		}
		req, _ := dig(d, "requirements", "argoWorkflowsCRD").(map[string]any)
		if req["kind"] == "CustomResourceDefinition" && req["matchName"] == "workflows.argoproj.io" {
			return true
		}
	}
	return false
}

func TestTenantNamespacesGetAnExecutorOnlyWhenArgoIsInstalled(t *testing.T) {
	// Environments: the identity, the bindings and the parallelism label, by tier.
	for tier, want := range map[string]string{"dev": "3", "test": "3", "prod": "5"} {
		ns := "shop-" + tier

		without := renderGoTemplate(t, workflowEnvRequest(tier, nil, false), "compositions", "env", "local.yaml")
		if !requiresArgoWorkflowsCRD(without) {
			t.Fatalf("env/%s: the composition does not ask for the workflows.argoproj.io CRD (ExtraResources argoWorkflowsCRD), so it can never compose the executor", tier)
		}
		if sa, b := executorIdentity(t, without, ns); sa || len(b) > 0 {
			t.Errorf("env/%s without Argo Workflows composes the executor identity (ServiceAccount %v, bindings %v); a cluster without the engine must render nothing for it", tier, sa, b)
		}
		nsObj := composedManifest(without, "Namespace", ns)
		if v := dig(nsObj, "metadata", "labels", "workflows.argoproj.io/parallelism-limit"); v != nil {
			t.Errorf("env/%s without Argo Workflows labels its namespace with a parallelism limit (%v)", tier, v)
		}
		if st := docOfKind(without, "Environment"); dig(st, "status", "workflows", "enabled") != false {
			t.Errorf("env/%s without Argo Workflows reports status.workflows %v; want enabled: false", tier, dig(st, "status", "workflows"))
		}

		with := renderGoTemplate(t, workflowEnvRequest(tier, nil, true), "compositions", "env", "local.yaml")
		sa, bindings := executorIdentity(t, with, ns)
		if !sa {
			t.Errorf("env/%s with Argo Workflows has no ServiceAccount %s/%s; workflowDefaults name it, so every team workflow would fail to start", tier, ns, workflowExecutorSA)
		}
		if fmt.Sprint(bindings) != fmt.Sprint(workflowExecutorBindings) {
			t.Errorf("env/%s binds %s to %v; want exactly %v", tier, workflowExecutorSA, bindings, workflowExecutorBindings)
		}
		nsObj = composedManifest(with, "Namespace", ns)
		if got := dig(nsObj, "metadata", "labels", "workflows.argoproj.io/parallelism-limit"); got != want {
			t.Errorf("env/%s namespace parallelism label = %v (%T); want the string %q", tier, got, got, want)
		}
		st := docOfKind(with, "Environment")
		if dig(st, "status", "workflows", "enabled") != true || dig(st, "status", "workflows", "serviceAccount") != workflowExecutorSA {
			t.Errorf("env/%s status.workflows = %v; want enabled with serviceAccount %s", tier, dig(st, "status", "workflows"), workflowExecutorSA)
		}
	}

	// The parameter overrides the tier default.
	with := renderGoTemplate(t, workflowEnvRequest("prod", map[string]any{"workflowParallelism": 12}, true), "compositions", "env", "local.yaml")
	if got := dig(composedManifest(with, "Namespace", "shop-prod"), "metadata", "labels", "workflows.argoproj.io/parallelism-limit"); got != "12" {
		t.Errorf("workflowParallelism 12 labels the namespace %v; want \"12\"", got)
	}

	// Projects: the same identity in the home namespace.
	without := renderGoTemplate(t, workflowProjectRequest(false), "compositions", "project", "local.yaml")
	if !requiresArgoWorkflowsCRD(without) {
		t.Fatal("project: the composition does not ask for the workflows.argoproj.io CRD (ExtraResources argoWorkflowsCRD)")
	}
	if sa, b := executorIdentity(t, without, "shop"); sa || len(b) > 0 {
		t.Errorf("project without Argo Workflows composes the executor identity (ServiceAccount %v, bindings %v)", sa, b)
	}
	with = renderGoTemplate(t, workflowProjectRequest(true), "compositions", "project", "local.yaml")
	sa, bindings := executorIdentity(t, with, "shop")
	if !sa {
		t.Errorf("project with Argo Workflows has no ServiceAccount shop/%s in its home namespace", workflowExecutorSA)
	}
	if fmt.Sprint(bindings) != fmt.Sprint(workflowExecutorBindings) {
		t.Errorf("project binds %s to %v; want exactly %v", workflowExecutorSA, bindings, workflowExecutorBindings)
	}
}

// The identity's name is a contract between three files: the controller's
// workflowDefaults (what pods run as when a template names nothing), the
// compositions (which create it) and the roles they bind, which the package
// ships. provider-kubernetes applies the bindings, and the API server refuses a
// RoleBinding to a role its creator neither holds nor may `bind`.
func TestTheWorkflowExecutorIdentityIsOneContract(t *testing.T) {
	cfg := controllerConfig(t)
	defaults := cfgMap(t, cfg, "workflowDefaults")
	if got := dig(defaults, "spec", "serviceAccountName"); got != workflowExecutorSA {
		t.Errorf("workflowDefaults.spec.serviceAccountName = %v; the compositions create %s", got, workflowExecutorSA)
	}

	shipped := map[string]bool{}
	for _, d := range argoDocs(t, "manifests/platform/rbac.yaml") {
		if d["kind"] == "ClusterRole" {
			shipped[fmt.Sprint(dig(d, "metadata", "name"))] = true
		}
	}
	var bound []string
	for _, d := range readYAMLDocs(t, filepath.Join(controlPlaneDir(t), "providers/provider-runtime-rbac.yaml")) {
		rules, _ := d["rules"].([]any)
		for _, r := range rules {
			rm, _ := r.(map[string]any)
			if fmt.Sprint(rm["verbs"]) != "[bind]" {
				continue
			}
			names, _ := rm["resourceNames"].([]any)
			for _, n := range names {
				bound = append(bound, fmt.Sprint(n))
			}
		}
	}
	sort.Strings(bound)
	for _, role := range workflowExecutorBindings {
		if role == "view" {
			continue // built in, and already bindable
		}
		if !shipped[role] {
			t.Errorf("the compositions bind ClusterRole %s, which application/argo-workflows manifests/platform/rbac.yaml does not ship", role)
		}
		if !fnContains(bound, role) {
			t.Errorf("provider-kubernetes may not bind %s (it may bind %v): the API server refuses the RoleBinding as privilege escalation", role, bound)
		}
	}
}
