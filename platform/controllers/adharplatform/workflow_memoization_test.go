package adharplatform

import (
	"fmt"
	"testing"
)

const workflowMemoCache = "adhar-workflow-memo"

// memoObject returns the composed Object whose manifest is kind/name.
func memoObject(docs []map[string]any, kind, name string) map[string]any {
	for _, d := range docs {
		m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any)
		if m != nil && m["kind"] == kind && dig(m, "metadata", "name") == name {
			return d
		}
	}
	return nil
}

// Memoization (design 0026 §7.3) needs a cache ConfigMap the workflow
// controller may write in the workflow's own namespace. The controller's
// ClusterRole only reads ConfigMaps, and v4 ignores a ConfigMap that is not
// labelled configmap-type Cache, so each workflow namespace gets exactly that
// ConfigMap and a Role over that one name for the controller. The cache is
// never updated by Crossplane: the controller writes its entries into it, and a
// reconcile that restored the declared (empty) data would wipe every entry.
func TestWorkflowNamespacesCarryAMemoizationCacheTheControllerMayWrite(t *testing.T) {
	check := func(t *testing.T, what string, docs []map[string]any, ns string) {
		t.Helper()
		obj := memoObject(docs, "ConfigMap", workflowMemoCache)
		if obj == nil {
			t.Fatalf("%s: no ConfigMap %s/%s; `memoize.cache.configMap.name: %s` would fail every run in this namespace", what, ns, workflowMemoCache, workflowMemoCache)
		}
		cm := composedManifest(docs, "ConfigMap", workflowMemoCache)
		if dig(cm, "metadata", "namespace") != ns {
			t.Errorf("%s: cache ConfigMap in namespace %v; want %s", what, dig(cm, "metadata", "namespace"), ns)
		}
		if got := dig(cm, "metadata", "labels", "workflows.argoproj.io/configmap-type"); got != "Cache" {
			t.Errorf("%s: cache ConfigMap labelled configmap-type %v; Argo Workflows v4 ignores a cache ConfigMap not labelled Cache", what, got)
		}
		policies := toStrings(asList(dig(obj, "spec", "managementPolicies")))
		has := map[string]bool{}
		for _, p := range policies {
			has[p] = true
		}
		if has["*"] || has["Update"] || !has["Create"] || !has["Observe"] {
			t.Errorf("%s: cache Object managementPolicies %v; want Observe+Create (+Delete) and never Update or *, or every reconcile wipes the controller's entries", what, policies)
		}

		role := composedManifest(docs, "Role", workflowMemoCache)
		if role == nil {
			t.Fatalf("%s: no Role %s; the controller's ClusterRole cannot write ConfigMaps", what, workflowMemoCache)
		}
		rules := asList(role["rules"])
		if len(rules) != 1 {
			t.Fatalf("%s: memo Role has %d rules; want exactly one", what, len(rules))
		}
		r, _ := rules[0].(map[string]any)
		if fmt.Sprint(toStrings(asList(r["resources"]))) != "[configmaps]" ||
			fmt.Sprint(toStrings(asList(r["resourceNames"]))) != "["+workflowMemoCache+"]" {
			t.Errorf("%s: memo Role rule %v; want configmaps limited to resourceNames [%s] — the controller must not write the namespace's other ConfigMaps", what, r, workflowMemoCache)
		}
		for _, v := range toStrings(asList(r["verbs"])) {
			if v != "get" && v != "update" && v != "patch" {
				t.Errorf("%s: memo Role grants verb %q; want only get/update/patch", what, v)
			}
		}

		rb := composedManifest(docs, "RoleBinding", workflowMemoCache)
		if rb == nil {
			t.Fatalf("%s: no RoleBinding %s", what, workflowMemoCache)
		}
		if dig(rb, "roleRef", "kind") != "Role" || dig(rb, "roleRef", "name") != workflowMemoCache {
			t.Errorf("%s: memo RoleBinding refers to %v/%v; want Role %s", what, dig(rb, "roleRef", "kind"), dig(rb, "roleRef", "name"), workflowMemoCache)
		}
		subjects := asList(rb["subjects"])
		if len(subjects) != 1 {
			t.Fatalf("%s: memo RoleBinding has %d subjects; want only the workflow controller", what, len(subjects))
		}
		s, _ := subjects[0].(map[string]any)
		if s["kind"] != "ServiceAccount" || s["name"] != "argo" || s["namespace"] != "adhar-system" {
			t.Errorf("%s: memo RoleBinding binds %v; want the workflow controller ServiceAccount adhar-system/argo", what, s)
		}
	}

	for _, tier := range []string{"dev", "prod"} {
		if docs := renderGoTemplate(t, workflowEnvRequest(tier, nil, false), "compositions", "env", "local.yaml"); memoObject(docs, "ConfigMap", workflowMemoCache) != nil {
			t.Errorf("env/%s without Argo Workflows composes the memoization cache", tier)
		}
		check(t, "env/"+tier, renderGoTemplate(t, workflowEnvRequest(tier, nil, true), "compositions", "env", "local.yaml"), "shop-"+tier)
	}
	if docs := renderGoTemplate(t, workflowProjectRequest(false), "compositions", "project", "local.yaml"); memoObject(docs, "ConfigMap", workflowMemoCache) != nil {
		t.Error("project without Argo Workflows composes the memoization cache")
	}
	check(t, "project", renderGoTemplate(t, workflowProjectRequest(true), "compositions", "project", "local.yaml"), "shop")
}
