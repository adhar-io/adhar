package adharplatform

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A CEL policy that scans in the BACKGROUND is only Ready when Kyverno's reports
// controller may get, list and watch every resource it matches. Kyverno 1.20
// checks that with a SubjectAccessReview per matched group/resource and, when it
// fails, sets RBACPermissionsGranted=False and conditionStatus.ready=false — and
// Argo CD 3.6's built-in policies.kyverno.io health check reads that as
// Degraded, so the policy's whole Application stays Degraded.
//
// Found on a live Kyverno 1.20 admission controller (throwaway Kind,
// 2026-11-29); the CLI fixtures cannot see it, because the CLI checks no RBAC.
// Two shapes of it shipped:
//   - `apiGroups: ["*"]` — the faithful translation of a legacy kind-only match
//     (`kinds: [Deployment]` matched a Deployment of ANY group). The SAR is for
//     group "*", which only a rule whose apiGroups contains "*" satisfies; the
//     `view` role the chart binds names apps/batch explicitly and does not.
//   - a CRD group (batch.volcano.sh) nothing aggregates into the reports
//     controller.
//
// The fix is a read-only ClusterRole beside the policy, labelled
// rbac.kyverno.io/aggregate-to-reports-controller.
func TestEveryBackgroundPolicyIsReadableByTheReportsController(t *testing.T) {
	root := stackPackagesDir(t)
	var granted, viewAggregated []kyvernoGrant
	bindsView := false
	type need struct{ file, group, resource string }
	var needs []need
	policies := 0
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
			kind := toString(m["kind"])
			if kind == "ClusterRole" {
				labels, _ := dig(m, "metadata", "labels").(map[string]any)
				aggregated := labels["rbac.kyverno.io/aggregate-to-reports-controller"] == "true"
				chartReports := isKyvernoChart && labels["app.kubernetes.io/component"] == "reports-controller"
				if aggregated || chartReports {
					granted = append(granted, kyvernoGrantsOf(m)...)
				}
				if labels["rbac.authorization.k8s.io/aggregate-to-view"] == "true" {
					viewAggregated = append(viewAggregated, kyvernoGrantsOf(m)...)
				}
			}
			if kind == "ClusterRoleBinding" && isKyvernoChart && dig(m, "roleRef", "name") == "view" {
				for _, s := range toSlice(m["subjects"]) {
					if dig(s.(map[string]any), "name") == "kyverno-reports-controller" {
						bindsView = true
					}
				}
			}
			if !strings.Contains(toString(m["apiVersion"]), "policies.kyverno.io") ||
				!strings.HasSuffix(kind, "Policy") || strings.HasSuffix(kind, "DeletingPolicy") {
				continue
			}
			// Kyverno skips the check (and reports "Background scanning
			// disabled; reporting permissions not required") only when
			// background is switched off explicitly.
			if bg, ok := dig(m, "spec", "evaluation", "background", "enabled").(bool); ok && !bg {
				continue
			}
			policies++
			name := rel + " (" + toString(dig(m, "metadata", "name")) + ")"
			for _, r := range toSlice(dig(m, "spec", "matchConstraints", "resourceRules")) {
				rm, _ := r.(map[string]any)
				for _, g := range toStrings(rm["apiGroups"]) {
					for _, res := range toStrings(rm["resources"]) {
						if strings.Contains(res, "/") {
							continue // subresources are not scanned
						}
						needs = append(needs, need{name, g, res})
					}
				}
			}
		}
		return nil
	})
	if len(granted) == 0 {
		t.Fatal("found no Kyverno reports-controller rules; the scan is not reading security/kyverno")
	}
	if policies < 20 {
		t.Fatalf("found only %d background-scanning CEL policies; the scan is not reading the stack's policies", policies)
	}
	if !bindsView {
		t.Fatal("the Kyverno chart no longer binds `view` to kyverno-reports-controller; builtinView below no longer describes its access")
	}
	granted = append(granted, builtinView...)
	granted = append(granted, viewAggregated...)
	missing := map[string][]string{}
	for _, n := range needs {
		for _, verb := range []string{"get", "list", "watch"} {
			ok := false
			for _, r := range granted {
				if r.allows(n.group, n.resource, verb) {
					ok = true
					break
				}
			}
			if !ok {
				missing[n.file] = append(missing[n.file], verb+" "+n.group+"/"+n.resource)
			}
		}
	}
	files := make([]string, 0, len(missing))
	for f := range missing {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		t.Errorf("%s scans in the background but Kyverno's reports controller may not %s; Kyverno 1.20 marks it RBACPermissionsGranted=False (not Ready, Argo CD Degraded). Add a read-only ClusterRole labelled rbac.kyverno.io/aggregate-to-reports-controller beside it (for apiGroups [\"*\"], the rule must say \"*\" too)",
			f, strings.Join(missing[f], ", "))
	}
}
