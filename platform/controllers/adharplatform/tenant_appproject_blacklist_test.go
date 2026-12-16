package adharplatform

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A tenant's AppProject admits every namespaced kind, so before 2026-12-16 a
// tenant's Git could hold a Crossplane managed resource — a provider-kubernetes
// Object or a cloud MR — which runs through the shared ClusterProviderConfig
// with the PLATFORM's authority: an Object can write any object in any
// namespace. The blacklist refuses every managed-resource group the platform's
// providers serve, and the tenancy kinds that are composed in adhar-system only.

// argoGlob mirrors Argo CD's group/kind match: `*` matches any run of
// characters (gobwas/glob with no separators); API groups contain no '/'.
func argoGlob(pattern, s string) bool {
	ok, _ := path.Match(pattern, s)
	return ok
}

func appProjectRefuses(ap map[string]any, group, kind string) bool {
	for _, e := range toSlice(dig(ap, "spec", "namespaceResourceBlacklist")) {
		m := e.(map[string]any)
		if argoGlob(toString(m["group"]), group) && argoGlob(toString(m["kind"]), kind) {
			return true
		}
	}
	return false
}

// managedResourceGroups lists the API groups of every managed resource a
// composition creates — what the platform's providers serve — read from the
// compositions themselves so a new provider cannot slip past the blacklist.
func managedResourceGroups(t *testing.T) []string {
	t.Helper()
	re := regexp.MustCompile(`apiVersion:\s*([a-z0-9.-]+\.(?:crossplane|upbound)\.io)/`)
	seen := map[string]bool{}
	root := filepath.Join(controlPlaneDir(t), "compositions")
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			g := m[1]
			// Crossplane's own machinery, not managed resources.
			if g == "apiextensions.crossplane.io" || strings.HasSuffix(g, "fn.crossplane.io") {
				continue
			}
			seen[g] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for g := range seen {
		out = append(out, g)
	}
	if len(out) < 5 {
		t.Fatalf("found only %v managed-resource groups in the compositions; the scan is broken", out)
	}
	return out
}

// kindsWithOnlyPlatformOnlyCompositions reads every Composition's
// compositeTypeRef and returns the platform.adhar.io kinds all of whose
// compositions are in platformOnlyCompositions.
func kindsWithOnlyPlatformOnlyCompositions(t *testing.T) map[string]bool {
	t.Helper()
	guarded := map[string]bool{}
	for _, c := range platformOnlyCompositions {
		guarded[c.file] = true
	}
	kindRe := regexp.MustCompile(`(?m)^  compositeTypeRef:\s*\n\s+apiVersion: platform\.adhar\.io/v1alpha1\s*\n\s+kind: (\w+)`)
	all, onlyGuarded := map[string]bool{}, map[string]bool{}
	root := filepath.Join(controlPlaneDir(t), "compositions")
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		for _, m := range kindRe.FindAllStringSubmatch(string(b), -1) {
			kind := m[1]
			if _, seen := all[kind]; !seen {
				onlyGuarded[kind] = true
			}
			all[kind] = true
			if !guarded[filepath.ToSlash(rel)] {
				onlyGuarded[kind] = false
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 20 {
		t.Fatalf("found only %d XR kinds among the compositions; the scan is broken", len(all))
	}
	out := map[string]bool{}
	for k, v := range onlyGuarded {
		if v {
			out[k] = true
		}
	}
	return out
}

func TestATenantsGitCannotHoldAManagedResource(t *testing.T) {
	docs := renderShopProject(t)
	ap := composedAppProject(t, docs, "shop")
	for _, g := range managedResourceGroups(t) {
		if !appProjectRefuses(ap, g, "Object") {
			t.Errorf("the tenant AppProject admits managed resources of %s", g)
		}
	}
	for _, kind := range []string{"Organisation", "Team", "GitOps",
		// Every composition of these acts outside the XR's namespace with the
		// platform's authority (platform_only_compositions_test.go).
		"AuthStack", "BackupPolicy", "CompliancePolicy", "CostTracker", "Logging", "Network"} {
		if !appProjectRefuses(ap, "platform.adhar.io", kind) {
			t.Errorf("the tenant AppProject admits platform.adhar.io/%s", kind)
		}
	}
	// A kind none of whose compositions serves a tenant namespace belongs in the
	// blacklist too, so a newly guarded kind cannot be forgotten here.
	for kind := range kindsWithOnlyPlatformOnlyCompositions(t) {
		if !appProjectRefuses(ap, "platform.adhar.io", kind) {
			t.Errorf("every composition of platform.adhar.io/%s refuses a tenant namespace, but the tenant AppProject admits the kind", kind)
		}
	}
	// What tenants are for: the platform's self-service XRs and ordinary workloads.
	// Cluster stays: vcluster is the Cluster composition tenants use.
	for _, gk := range [][2]string{{"platform.adhar.io", "Database"}, {"platform.adhar.io", "Application"}, {"platform.adhar.io", "Cluster"},
		{"platform.adhar.io", "Pipeline"}, {"platform.adhar.io", "SecretRotation"}, {"apps", "Deployment"}, {"", "ConfigMap"}, {"argoproj.io", "WorkflowTemplate"}} {
		if appProjectRefuses(ap, gk[0], gk[1]) {
			t.Errorf("the tenant AppProject refuses %s/%s, which tenants are meant to declare", gk[0], gk[1])
		}
	}
}
