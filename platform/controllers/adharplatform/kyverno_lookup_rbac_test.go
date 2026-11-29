package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A CEL policy's resource.Get / resource.List runs as Kyverno's admission
// controller, with its RBAC. The legacy engine's apiCall context hid that in the
// same place, but the Kyverno 1.20 migration made it bite: on the DigitalOcean
// cluster (2026-11-29) adhar-cache-node-bound-priority read a PriorityClass no
// Kyverno controller may read, every evaluation failed, and — failurePolicy
// Ignore — the shared cache pod was admitted with priority 0. Nothing offline
// noticed: the Kyverno CLI evaluates lookups against fixtures, not RBAC.
//
// This checks every lookup any stack policy makes against what the admission
// controller is granted: the chart's own admission-controller roles plus every
// stack ClusterRole aggregated into it.
var celLookup = regexp.MustCompile(`resource\.(Get|List)\(\s*["']([^"']+)["']\s*,\s*["']([^"']+)["']`)

type kyvernoGrant struct{ groups, resources, verbs []string }

func (r kyvernoGrant) allows(group, resource, verb string) bool {
	has := func(list []string, v string) bool {
		for _, x := range list {
			if x == v || x == "*" {
				return true
			}
		}
		return false
	}
	return has(r.groups, group) && has(r.resources, resource) && has(r.verbs, verb)
}

func kyvernoGrantsOf(m map[string]any) []kyvernoGrant {
	var out []kyvernoGrant
	for _, r := range toSlice(m["rules"]) {
		rm, _ := r.(map[string]any)
		out = append(out, kyvernoGrant{toStrings(rm["apiGroups"]), toStrings(rm["resources"]), toStrings(rm["verbs"])})
	}
	return out
}

// builtinView is the read access of Kubernetes' bootstrap `view` ClusterRole
// (plugin/pkg/auth/authorizer/rbac/bootstrappolicy), which the Kyverno chart binds
// to the admission controller (ClusterRoleBinding kyverno:admission-controller:view).
// It deliberately grants no Secrets, Roles/RoleBindings or cluster-scoped kinds
// such as PriorityClasses and Nodes.
var builtinView = []kyvernoGrant{
	{[]string{""}, []string{"configmaps", "endpoints", "persistentvolumeclaims", "pods", "replicationcontrollers", "serviceaccounts", "services", "bindings", "events", "limitranges", "namespaces", "resourcequotas"}, []string{"get", "list", "watch"}},
	{[]string{"apps"}, []string{"controllerrevisions", "daemonsets", "deployments", "replicasets", "statefulsets"}, []string{"get", "list", "watch"}},
	{[]string{"autoscaling"}, []string{"horizontalpodautoscalers"}, []string{"get", "list", "watch"}},
	{[]string{"batch"}, []string{"cronjobs", "jobs"}, []string{"get", "list", "watch"}},
	{[]string{"networking.k8s.io"}, []string{"ingresses", "networkpolicies"}, []string{"get", "list", "watch"}},
	{[]string{"policy"}, []string{"poddisruptionbudgets"}, []string{"get", "list", "watch"}},
	{[]string{"discovery.k8s.io"}, []string{"endpointslices"}, []string{"get", "list", "watch"}},
}

func TestEveryCELLookupIsGrantedToKyverno(t *testing.T) {
	root := stackPackagesDir(t)
	var granted, viewAggregated []kyvernoGrant
	bindsView := false
	type lookup struct{ file, verb, group, resource string }
	var lookups []lookup
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() && (info.Name() == "policy-tests" || info.Name() == "tests") {
			return filepath.SkipDir
		}
		if info.IsDir() || !(strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".tmpl")) {
			return nil
		}
		raw, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		isKyvernoChart := strings.HasPrefix(filepath.ToSlash(rel), "security/kyverno/manifests/")
		for _, doc := range strings.Split(string(raw), "\n---") {
			var m map[string]any
			if yaml.Unmarshal([]byte(doc), &m) != nil || m == nil {
				continue
			}
			if m["kind"] == "ClusterRole" {
				labels, _ := dig(m, "metadata", "labels").(map[string]any)
				aggregated := labels["rbac.kyverno.io/aggregate-to-admission-controller"] == "true"
				chartAdmission := isKyvernoChart && labels["app.kubernetes.io/component"] == "admission-controller"
				if aggregated || chartAdmission {
					granted = append(granted, kyvernoGrantsOf(m)...)
				}
				if labels["rbac.authorization.k8s.io/aggregate-to-view"] == "true" {
					viewAggregated = append(viewAggregated, kyvernoGrantsOf(m)...)
				}
			}
			if m["kind"] == "ClusterRoleBinding" && isKyvernoChart && dig(m, "roleRef", "name") == "view" {
				for _, s := range toSlice(m["subjects"]) {
					if dig(s.(map[string]any), "name") == "kyverno-admission-controller" {
						bindsView = true
					}
				}
			}
			kind := toString(m["kind"])
			if !strings.HasSuffix(kind, "Policy") || !strings.Contains(toString(m["apiVersion"]), "policies.kyverno.io") {
				continue
			}
			for _, mm := range celLookup.FindAllStringSubmatch(doc, -1) {
				group := ""
				if i := strings.LastIndex(mm[2], "/"); i >= 0 {
					group = mm[2][:i]
				}
				lookups = append(lookups, lookup{rel + " (" + toString(dig(m, "metadata", "name")) + ")", strings.ToLower(mm[1]), group, mm[3]})
			}
		}
		return nil
	})
	if len(granted) == 0 {
		t.Fatal("found no Kyverno admission-controller rules; the scan is not reading security/kyverno")
	}
	if len(lookups) == 0 {
		t.Fatal("found no CEL lookups; the scan is not reading the stack's policies")
	}
	if bindsView {
		granted = append(granted, builtinView...)
		granted = append(granted, viewAggregated...)
	}
	for _, l := range lookups {
		ok := false
		for _, r := range granted {
			if r.allows(l.group, l.resource, l.verb) {
				ok = true
				break
			}
		}
		if !ok {
			t.Errorf("%s: resource.%s of %s/%s is not granted to Kyverno's admission controller; add a ClusterRole labelled rbac.kyverno.io/aggregate-to-admission-controller beside the policy, or every evaluation fails (and with failurePolicy Ignore the request is admitted unchecked)",
				l.file, strings.Title(l.verb), l.group, l.resource)
		}
	}
}
