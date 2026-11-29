package helpers

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// KyvernoPolicyKind is one Kyverno policy type the CLI lists, exports and deletes.
type KyvernoPolicyKind struct {
	Kind       string
	GVR        schema.GroupVersionResource
	Namespaced bool
}

func celPolicy(kind, resource string, namespaced bool) KyvernoPolicyKind {
	return KyvernoPolicyKind{Kind: kind, Namespaced: namespaced,
		GVR: schema.GroupVersionResource{Group: "policies.kyverno.io", Version: "v1", Resource: resource}}
}

// KyvernoPolicyKinds are the policy types Kyverno ENFORCES: the CEL types of
// policies.kyverno.io. Kyverno 1.20 deleted the legacy engine, so a kyverno.io
// ClusterPolicy or Policy is still accepted by the API server and does nothing
// (see LegacyKyvernoPolicyKinds). v1 is served by both the 1.19 and the 1.20 CRDs.
var KyvernoPolicyKinds = []KyvernoPolicyKind{
	celPolicy("ValidatingPolicy", "validatingpolicies", false),
	celPolicy("ImageValidatingPolicy", "imagevalidatingpolicies", false),
	celPolicy("MutatingPolicy", "mutatingpolicies", false),
	celPolicy("GeneratingPolicy", "generatingpolicies", false),
	celPolicy("DeletingPolicy", "deletingpolicies", false),
	celPolicy("NamespacedValidatingPolicy", "namespacedvalidatingpolicies", true),
	celPolicy("NamespacedImageValidatingPolicy", "namespacedimagevalidatingpolicies", true),
	celPolicy("NamespacedMutatingPolicy", "namespacedmutatingpolicies", true),
	celPolicy("NamespacedGeneratingPolicy", "namespacedgeneratingpolicies", true),
	celPolicy("NamespacedDeletingPolicy", "namespaceddeletingpolicies", true),
}

// LegacyKyvernoPolicyKinds are the kyverno.io types Kyverno 1.20 no longer
// enforces. The CLI reads them only to say they are there (a cluster that still
// holds them believes it has guardrails it does not have) and to delete them.
var LegacyKyvernoPolicyKinds = []KyvernoPolicyKind{
	{Kind: "ClusterPolicy", GVR: schema.GroupVersionResource{Group: "kyverno.io", Version: "v1", Resource: "clusterpolicies"}},
	{Kind: "Policy", Namespaced: true, GVR: schema.GroupVersionResource{Group: "kyverno.io", Version: "v1", Resource: "policies"}},
}

// FindKyvernoPolicyKind resolves a kind name (any case, singular or plural) to one
// of KyvernoPolicyKinds or LegacyKyvernoPolicyKinds.
func FindKyvernoPolicyKind(name string) (KyvernoPolicyKind, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, k := range append(append([]KyvernoPolicyKind{}, KyvernoPolicyKinds...), LegacyKyvernoPolicyKinds...) {
		if n == strings.ToLower(k.Kind) || n == k.GVR.Resource {
			return k, true
		}
	}
	return KyvernoPolicyKind{}, false
}

// KyvernoPolicyAction is what a policy does with a violation: the CEL
// validationActions (Audit, Deny, Warn), the legacy validationFailureAction, or
// "-" for a type that has none (mutating, generating, deleting).
func KyvernoPolicyAction(obj map[string]interface{}) string {
	if actions, ok, _ := unstructured.NestedStringSlice(obj, "spec", "validationActions"); ok && len(actions) > 0 {
		return strings.Join(actions, ",")
	}
	if a, _, _ := unstructured.NestedString(obj, "spec", "validationFailureAction"); a != "" {
		return a
	}
	return "-"
}

// KyvernoPolicyBackground reports whether a policy runs in background scans: a CEL
// policy's spec.evaluation.background.enabled (default true for the types that
// have it), a legacy policy's spec.background (default true).
func KyvernoPolicyBackground(obj map[string]interface{}) bool {
	if v, ok, _ := unstructured.NestedBool(obj, "spec", "evaluation", "background", "enabled"); ok {
		return v
	}
	if v, ok, _ := unstructured.NestedBool(obj, "spec", "background"); ok {
		return v
	}
	return true
}

// KyvernoPolicyRules counts what a policy evaluates: a CEL policy's validations,
// mutations, generate entries or deletion conditions; a legacy policy's rules.
func KyvernoPolicyRules(obj map[string]interface{}) int {
	for _, field := range []string{"validations", "mutations", "generate", "conditions", "rules"} {
		if s, ok, _ := unstructured.NestedSlice(obj, "spec", field); ok {
			return len(s)
		}
	}
	return 0
}

// KyvernoPolicyReady renders a policy's readiness: ✓ ready, ✖ not ready, ◍ not yet
// reported. A CEL policy reports status.conditionStatus.ready; a legacy one a Ready
// condition.
func KyvernoPolicyReady(obj map[string]interface{}) string {
	if v, ok, _ := unstructured.NestedBool(obj, "status", "conditionStatus", "ready"); ok {
		if v {
			return "✓"
		}
		return "✖"
	}
	conds, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, c := range conds {
		if cm, ok := c.(map[string]interface{}); ok && fmt.Sprintf("%v", cm["type"]) == "Ready" {
			if fmt.Sprintf("%v", cm["status"]) == "True" {
				return "✓"
			}
			return "✖"
		}
	}
	return "◍"
}
