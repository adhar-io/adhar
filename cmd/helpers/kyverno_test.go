package helpers

// The CLI's Kyverno policy kinds must be the CEL types the platform's Kyverno
// actually installs: a policy type it does not know is a policy `adhar policy
// list` and `adhar security policies` silently leave out. Held against the CRDs
// security/kyverno ships. Mutation-tested: a kind removed from
// KyvernoPolicyKinds, and a legacy kind added to it, each fail this test.

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestKyvernoPolicyKindsAreTheCELTypesTheStackInstalls(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "platform", "stack", "packages", "security", "kyverno", "manifests", "install.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var shipped []string
	for _, m := range regexp.MustCompile(`(?m)^  name: ([a-z]+policies)\.policies\.kyverno\.io$`).FindAllStringSubmatch(string(b), -1) {
		shipped = append(shipped, m[1])
	}
	var known []string
	for _, k := range KyvernoPolicyKinds {
		if k.GVR.Group != "policies.kyverno.io" || k.GVR.Version != "v1" {
			t.Errorf("%s is read as %s; the policy kinds Kyverno 1.20 enforces are policies.kyverno.io/v1", k.Kind, k.GVR)
		}
		known = append(known, k.GVR.Resource)
	}
	sort.Strings(shipped)
	sort.Strings(known)
	// policyexceptions is not a policy.
	var want []string
	for _, s := range shipped {
		if s != "policyexceptions" {
			want = append(want, s)
		}
	}
	if strings.Join(known, ",") != strings.Join(want, ",") {
		t.Errorf("the CLI reads %v; security/kyverno installs the policy CRDs %v", known, want)
	}
}

func TestKyvernoPolicyColumnsReadBothShapes(t *testing.T) {
	cel := map[string]interface{}{
		"spec": map[string]interface{}{
			"validationActions": []interface{}{"Audit", "Warn"},
			"evaluation":        map[string]interface{}{"background": map[string]interface{}{"enabled": false}},
			"validations":       []interface{}{map[string]interface{}{}, map[string]interface{}{}},
		},
		"status": map[string]interface{}{"conditionStatus": map[string]interface{}{"ready": true}},
	}
	if a, bg, r, ready := KyvernoPolicyAction(cel), KyvernoPolicyBackground(cel), KyvernoPolicyRules(cel), KyvernoPolicyReady(cel); a != "Audit,Warn" || bg || r != 2 || ready != "✓" {
		t.Errorf("CEL policy: action %q background %v rules %d ready %q", a, bg, r, ready)
	}
	mutating := map[string]interface{}{"spec": map[string]interface{}{"mutations": []interface{}{map[string]interface{}{}}}}
	if a, bg, r, ready := KyvernoPolicyAction(mutating), KyvernoPolicyBackground(mutating), KyvernoPolicyRules(mutating), KyvernoPolicyReady(mutating); a != "-" || !bg || r != 1 || ready != "◍" {
		t.Errorf("MutatingPolicy: action %q background %v rules %d ready %q", a, bg, r, ready)
	}
	legacy := map[string]interface{}{
		"spec":   map[string]interface{}{"validationFailureAction": "Enforce", "background": false, "rules": []interface{}{map[string]interface{}{}}},
		"status": map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "False"}}},
	}
	if a, bg, r, ready := KyvernoPolicyAction(legacy), KyvernoPolicyBackground(legacy), KyvernoPolicyRules(legacy), KyvernoPolicyReady(legacy); a != "Enforce" || bg || r != 1 || ready != "✖" {
		t.Errorf("legacy policy: action %q background %v rules %d ready %q", a, bg, r, ready)
	}
	for _, name := range []string{"ValidatingPolicy", "validatingpolicies", "namespacedmutatingpolicy", "ClusterPolicy"} {
		if _, ok := FindKyvernoPolicyKind(name); !ok {
			t.Errorf("--kind=%s is not recognised", name)
		}
	}
}
