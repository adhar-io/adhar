package adharplatform

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"reflect"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"adhar-io/adhar/globals"
)

// Turning Gateway API on in a Cilium the platform did not install is two
// changes, and the config key is only one of them.
//
// The Cilium chart grants the operator its Gateway API permissions ONLY when
// it is rendered with gatewayAPI.enabled: the gateway.networking.k8s.io rules,
// and the Service/EndpointSlice writes it uses to build each Gateway's own
// Service. Civo's managed k3s renders Cilium without it, so after
// enableGatewayAPIOnForeignCilium the operator starts its Gateway controllers
// and every list is `forbidden`. The GatewayClass and the Gateway then stay
// Unknown, no HTTPRoute is ever given a status, and not one platform URL
// answers — while the controller restarts the operator every three minutes,
// which cannot help, because nothing is wrong with the operator (mum1,
// 2026-12-12: twelve hours of that).
//
// The grants are the platform's OWN chart's — read from the embedded manifest,
// so they follow the Cilium version the platform ships — in objects the
// platform owns beside the cluster's. The cluster's Helm-managed roles are not
// edited: the next upgrade of that release would take the edit away again.

const foreignCiliumGrantPrefix = "adhar-foreign-"

// foreignCiliumGrant is one role from the embedded chart and the ServiceAccount
// of the cluster's Cilium it is bound to.
type foreignCiliumGrant struct {
	chartRole      string // the role's name in the embedded chart
	namespace      string // "" = cluster-scoped
	serviceAccount string
}

var foreignCiliumGrants = []foreignCiliumGrant{
	{chartRole: "cilium-operator", serviceAccount: "cilium-operator"},
	// TLS material: the agent's Envoy reads the Gateway's certificate, and the
	// operator syncs it, in the namespace gateway-api-secrets-namespace names.
	{chartRole: "cilium-gateway-secrets", namespace: globals.AdharSystemNamespace, serviceAccount: "cilium"},
	{chartRole: "cilium-operator-gateway-secrets", namespace: globals.AdharSystemNamespace, serviceAccount: "cilium-operator"},
}

// embeddedCiliumRoleRules reads a ClusterRole (namespace "") or Role from the
// embedded Cilium install.
func embeddedCiliumRoleRules(name, namespace string) ([]rbacv1.PolicyRule, error) {
	raw, err := ciliumFS.ReadFile("resources/cilium/install.yaml")
	if err != nil {
		return nil, err
	}
	kind := "ClusterRole"
	if namespace != "" {
		kind = "Role"
	}
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var doc struct {
			Kind     string              `json:"kind"`
			Metadata metav1.ObjectMeta   `json:"metadata"`
			Rules    []rbacv1.PolicyRule `json:"rules"`
		}
		if err := dec.Decode(&doc); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if doc.Kind == kind && doc.Metadata.Name == name && doc.Metadata.Namespace == namespace {
			return doc.Rules, nil
		}
	}
	return nil, fmt.Errorf("the embedded Cilium install has no %s %s", kind, name)
}

// grantGatewayAPIToForeignCilium makes sure the cluster's own Cilium holds the
// permissions Gateway API needs. Reports whether anything changed, so the
// caller restarts the operator once and never on a pass that changed nothing.
func (r *AdharPlatformReconciler) grantGatewayAPIToForeignCilium(ctx context.Context, ciliumNamespace string) (bool, error) {
	if ciliumNamespace == "" || ciliumNamespace == globals.AdharSystemNamespace {
		return false, nil
	}
	changed := false
	for _, g := range foreignCiliumGrants {
		rules, err := embeddedCiliumRoleRules(g.chartRole, g.namespace)
		if err != nil {
			return changed, err
		}
		c, err := r.ensureForeignCiliumGrant(ctx, g, rules, ciliumNamespace)
		if err != nil {
			return changed, fmt.Errorf("granting %s to %s/%s: %w", g.chartRole, ciliumNamespace, g.serviceAccount, err)
		}
		changed = changed || c
	}
	if changed {
		log.FromContext(ctx).Info("Granted the cluster's Cilium the permissions Gateway API needs",
			"ciliumNamespace", ciliumNamespace)
	}
	return changed, nil
}

func (r *AdharPlatformReconciler) ensureForeignCiliumGrant(ctx context.Context, g foreignCiliumGrant, rules []rbacv1.PolicyRule, ciliumNamespace string) (bool, error) {
	name := foreignCiliumGrantPrefix + g.chartRole
	meta := metav1.ObjectMeta{Name: name, Namespace: g.namespace,
		Labels: map[string]string{"app.kubernetes.io/managed-by": "adhar"}}
	subjects := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: g.serviceAccount, Namespace: ciliumNamespace}}

	var role, binding client.Object
	var roleRef rbacv1.RoleRef
	if g.namespace == "" {
		role = &rbacv1.ClusterRole{ObjectMeta: meta, Rules: rules}
		roleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
		binding = &rbacv1.ClusterRoleBinding{ObjectMeta: meta, RoleRef: roleRef, Subjects: subjects}
	} else {
		role = &rbacv1.Role{ObjectMeta: meta, Rules: rules}
		roleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}
		binding = &rbacv1.RoleBinding{ObjectMeta: meta, RoleRef: roleRef, Subjects: subjects}
	}
	changedRole, err := r.ensureRBACObject(ctx, role)
	if err != nil {
		return false, err
	}
	changedBinding, err := r.ensureRBACObject(ctx, binding)
	return changedRole || changedBinding, err
}

// ensureRBACObject creates want, or brings an existing object's rules /
// subjects back to it. A binding whose roleRef differs is replaced (roleRef is
// immutable).
func (r *AdharPlatformReconciler) ensureRBACObject(ctx context.Context, want client.Object) (bool, error) {
	have := want.DeepCopyObject().(client.Object)
	err := r.Get(ctx, client.ObjectKeyFromObject(want), have)
	if apierrors.IsNotFound(err) {
		return true, r.Create(ctx, want)
	}
	if err != nil {
		return false, err
	}
	switch w := want.(type) {
	case *rbacv1.ClusterRole:
		h := have.(*rbacv1.ClusterRole)
		if reflect.DeepEqual(h.Rules, w.Rules) {
			return false, nil
		}
		h.Rules = w.Rules
	case *rbacv1.Role:
		h := have.(*rbacv1.Role)
		if reflect.DeepEqual(h.Rules, w.Rules) {
			return false, nil
		}
		h.Rules = w.Rules
	case *rbacv1.ClusterRoleBinding:
		h := have.(*rbacv1.ClusterRoleBinding)
		if h.RoleRef != w.RoleRef {
			if err := r.Delete(ctx, h); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
			return true, r.Create(ctx, w)
		}
		if reflect.DeepEqual(h.Subjects, w.Subjects) {
			return false, nil
		}
		h.Subjects = w.Subjects
	case *rbacv1.RoleBinding:
		h := have.(*rbacv1.RoleBinding)
		if h.RoleRef != w.RoleRef {
			if err := r.Delete(ctx, h); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
			return true, r.Create(ctx, w)
		}
		if reflect.DeepEqual(h.Subjects, w.Subjects) {
			return false, nil
		}
		h.Subjects = w.Subjects
	}
	return true, r.Update(ctx, have)
}
