package adharplatform

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

func gkeCriticalPodsSource() *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: gkeCriticalPodsQuota, Namespace: "kube-system"},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1G")},
			ScopeSelector: &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
				ScopeName: corev1.ResourceQuotaScopePriorityClass,
				Operator:  corev1.ScopeSelectorOpIn,
				Values:    []string{"system-node-critical", "system-cluster-critical"},
			}}},
		},
	}
}

// GKE admits system-*-critical pods only in a namespace holding a quota scoped
// to those classes. Where kube-system carries GKE's, adhar-system must carry
// the same scope and limit — or Cilium's DaemonSets create no pods at all.
// Where it does not, nothing is created.
func TestCriticalPodsAreAdmittedWhereTheClusterLimitsThem(t *testing.T) {
	src := gkeCriticalPodsSource()
	q := criticalPodsQuotaFor(src)
	if q == nil {
		t.Fatal("GKE's critical-pods quota was not mirrored")
	}
	if q.Namespace != globals.AdharSystemNamespace || q.Name != adharCriticalPodsQuota {
		t.Errorf("mirrored into %s/%s, want %s/%s", q.Namespace, q.Name, globals.AdharSystemNamespace, adharCriticalPodsQuota)
	}
	got := q.Spec.ScopeSelector.MatchExpressions
	if len(got) != 1 || got[0].ScopeName != corev1.ResourceQuotaScopePriorityClass ||
		strings.Join(got[0].Values, ",") != "system-node-critical,system-cluster-critical" {
		t.Errorf("scope selector %+v does not admit both critical classes", got)
	}
	if pods := q.Spec.Hard[corev1.ResourcePods]; pods.Cmp(resource.MustParse("1G")) != 0 {
		t.Errorf("hard pods = %s, want GKE's 1G", pods.String())
	}
	// A deep copy: mutating the mirror must not touch the cluster's object.
	q.Spec.ScopeSelector.MatchExpressions[0].Values[0] = "x"
	if src.Spec.ScopeSelector.MatchExpressions[0].Values[0] != "system-node-critical" {
		t.Error("the mirror shares the source's scope selector")
	}
	if criticalPodsQuotaFor(&corev1.ResourceQuota{}) != nil || criticalPodsQuotaFor(nil) != nil {
		t.Error("a quota with no scope selector, or none at all, must mirror nothing")
	}

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	platform := &v1alpha1.AdharPlatform{ObjectMeta: metav1.ObjectMeta{Name: "adhar", Namespace: globals.AdharSystemNamespace, UID: "uid"}}
	ctx := context.Background()
	key := client.ObjectKey{Name: adharCriticalPodsQuota, Namespace: globals.AdharSystemNamespace}

	gke := fake.NewClientBuilder().WithScheme(scheme).WithObjects(platform, gkeCriticalPodsSource()).Build()
	if err := (&AdharPlatformReconciler{Client: gke, Scheme: scheme}).reconcileCriticalPodsQuota(ctx, platform); err != nil {
		t.Fatalf("reconcile on GKE: %v", err)
	}
	applied := &corev1.ResourceQuota{}
	if err := gke.Get(ctx, key, applied); err != nil {
		t.Fatalf("on a cluster limiting critical pods adhar-system has no quota admitting them: %v", err)
	}
	if applied.Spec.ScopeSelector == nil {
		t.Error("the applied quota carries no scope selector")
	}

	plain := fake.NewClientBuilder().WithScheme(scheme).WithObjects(platform).Build()
	if err := (&AdharPlatformReconciler{Client: plain, Scheme: scheme}).reconcileCriticalPodsQuota(ctx, platform); err != nil {
		t.Fatalf("reconcile without a GKE quota: %v", err)
	}
	if err := plain.Get(ctx, key, &corev1.ResourceQuota{}); err == nil {
		t.Error("a quota was created on a cluster that does not limit critical pods")
	}
}

// Pods GKE started before Cilium keep GKE's network unless the operator
// restarts them; its default selector restarts only kube-dns.
func TestPodsStartedBeforeCiliumAreMovedOntoIt(t *testing.T) {
	install := ciliumRepoFile(t, ciliumInstallRel)
	out, ok := withCiliumRestartingEveryUnmanagedPod([]byte(install))
	if !ok {
		t.Fatal("the embedded Cilium manifest no longer carries the unmanaged-pod-watcher-interval anchor")
	}
	if !strings.Contains(string(out), "  unmanaged-pod-watcher-interval: \"15s\"\n  pod-restart-selector: \"\"\n") {
		t.Error("cilium-config does not carry an empty pod-restart-selector beside the watcher interval")
	}
	if _, ok := withCiliumRestartingEveryUnmanagedPod(out); ok {
		t.Error("a manifest that already names a pod-restart-selector must not get a second one")
	}
	if strings.Contains(install, "pod-restart-selector") {
		t.Error("the stock manifest must keep Cilium's default selector; only GKE widens it")
	}
}

// Both GKE repairs are only as good as their call sites: ReconcileCilium must
// admit critical pods before it applies anything, and widen the restart
// selector on the clusters whose CNI directory it moves.
func TestReconcileCiliumWiresTheGKERepairs(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "cilium.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	order := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "ReconcileCilium" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				var name string
				switch f := c.Fun.(type) {
				case *ast.SelectorExpr:
					name = f.Sel.Name
				case *ast.Ident:
					name = f.Name
				}
				order++
				if _, seen := calls[name]; !seen {
					calls[name] = order
				}
			}
			return true
		})
	}
	quota, ok := calls["reconcileCriticalPodsQuota"]
	if !ok {
		t.Fatal("ReconcileCilium never mirrors the critical-pods quota")
	}
	if apply, ok := calls["applyManifest"]; ok && apply < quota {
		t.Error("ReconcileCilium applies a manifest before admitting critical pods")
	}
	if fc, ok := calls["foreignCilium"]; ok && fc < quota {
		t.Error("the quota must be mirrored before the foreign-Cilium early return, which also needs critical pods")
	}
	if _, ok := calls["withCiliumRestartingEveryUnmanagedPod"]; !ok {
		t.Error("ReconcileCilium never widens the unmanaged-pod restart selector")
	}
}
