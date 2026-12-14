package adharplatform

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/globals"
)

// allows reports whether rules grant verb on group/resource (no wildcards: the
// chart's rules name every resource).
func allows(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
	for _, r := range rules {
		g, res, v := false, false, false
		for _, x := range r.APIGroups {
			g = g || x == group
		}
		for _, x := range r.Resources {
			res = res || x == resource
		}
		for _, x := range r.Verbs {
			v = v || x == verb
		}
		if g && res && v {
			return true
		}
	}
	return false
}

// Civo's managed k3s, as found on 2026-12-12: Gateway API already switched on
// in cilium-config by an earlier release, and the operator forbidden from every
// gateway.networking.k8s.io list because its Helm-rendered role never had the
// rules. The adoption must grant what the platform's own chart grants, to the
// cluster's OWN ServiceAccounts, and restart the operator so it takes effect.
func TestAdoptingTheClustersCiliumGrantsWhatGatewayAPINeeds(t *testing.T) {
	s := providedScheme(t)
	ctx := context.Background()
	enabled := map[string]string{}
	for k, v := range ciliumGatewayAPIConfig {
		enabled[k] = v
	}
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cilium-operator", Namespace: foreignCiliumNamespace}}
	r := &AdharPlatformReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(
			foreignCiliumDaemonSet(), operator, ciliumConfig(foreignCiliumNamespace, enabled),
		).Build(),
		Scheme: s,
	}
	if err := r.adoptForeignCilium(ctx, foreignCiliumNamespace); err != nil {
		t.Fatalf("adoptForeignCilium: %v", err)
	}

	cr := &rbacv1.ClusterRole{}
	if err := r.Get(ctx, client.ObjectKey{Name: "adhar-foreign-cilium-operator"}, cr); err != nil {
		t.Fatalf("no Gateway API ClusterRole for the cluster's operator: %v", err)
	}
	for _, need := range [][3]string{
		{"gateway.networking.k8s.io", "httproutes", "list"},
		{"gateway.networking.k8s.io", "gateways/status", "update"},
		{"gateway.networking.k8s.io", "gatewayclasses/status", "patch"},
		{"", "services", "create"}, // each Gateway's own Service
		{"discovery.k8s.io", "endpointslices", "create"},
	} {
		if !allows(cr.Rules, need[0], need[1], need[2]) {
			t.Errorf("the cluster's operator may not %s %s.%s; the Gateway stays Unknown", need[2], need[1], need[0])
		}
	}
	crb := &rbacv1.ClusterRoleBinding{}
	if err := r.Get(ctx, client.ObjectKey{Name: "adhar-foreign-cilium-operator"}, crb); err != nil {
		t.Fatalf("the ClusterRole is not bound: %v", err)
	}
	if len(crb.Subjects) != 1 || crb.Subjects[0].Name != "cilium-operator" || crb.Subjects[0].Namespace != foreignCiliumNamespace {
		t.Errorf("bound to %+v, want the cluster's own %s/cilium-operator", crb.Subjects, foreignCiliumNamespace)
	}
	for name, sa := range map[string]string{
		"adhar-foreign-cilium-gateway-secrets":          "cilium",
		"adhar-foreign-cilium-operator-gateway-secrets": "cilium-operator",
	} {
		rb := &rbacv1.RoleBinding{}
		if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: globals.AdharSystemNamespace}, rb); err != nil {
			t.Errorf("no %s in %s: the Gateway's certificate cannot be read: %v", name, globals.AdharSystemNamespace, err)
			continue
		}
		if len(rb.Subjects) != 1 || rb.Subjects[0].Name != sa || rb.Subjects[0].Namespace != foreignCiliumNamespace {
			t.Errorf("%s binds %+v, want %s/%s", name, rb.Subjects, foreignCiliumNamespace, sa)
		}
	}

	key := types.NamespacedName{Name: "cilium-operator", Namespace: foreignCiliumNamespace}
	if err := r.Get(ctx, key, operator); err != nil {
		t.Fatal(err)
	}
	first := operator.Spec.Template.Annotations[restartedAtAnnotation]
	if first == "" {
		t.Fatal("the operator was not restarted, so it keeps running without the permissions it was just given")
	}
	if err := r.adoptForeignCilium(ctx, foreignCiliumNamespace); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if err := r.Get(ctx, key, operator); err != nil {
		t.Fatal(err)
	}
	if operator.Spec.Template.Annotations[restartedAtAnnotation] != first {
		t.Error("a pass that changed nothing restarted the cluster's Cilium operator again")
	}
}
