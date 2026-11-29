package adharplatform

// Readers for the CEL policies (policies.kyverno.io/v1) the argo-workflows
// package ships since the Kyverno 1.20 migration. A legacy ClusterPolicy had
// named rules the guards looked up; a ValidatingPolicy has one list of
// validations, and each former rule is the validation whose expression or
// message carries a phrase only it has.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// argoPolicy returns the policy of that kind and name in one of the engine's
// policy files (policies.yaml, or provenance.yaml for its mutating policy).
func argoPolicy(t *testing.T, kind, name string) map[string]any {
	t.Helper()
	for _, f := range []string{"manifests/platform/policies.yaml", "manifests/platform/provenance.yaml"} {
		if d := argoFind(argoDocs(t, f), kind, name); d != nil {
			return d
		}
	}
	t.Fatalf("manifests/platform has no %s %s", kind, name)
	return nil
}

// celValidation returns the one validation of a ValidatingPolicy whose
// expression, message or messageExpression contains frag.
func celValidation(t *testing.T, policy map[string]any, frag string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, v := range asList(dig(policy, "spec", "validations")) {
		vm, _ := v.(map[string]any)
		text := argoStr(vm["expression"]) + "\n" + argoStr(vm["message"]) + "\n" + argoStr(vm["messageExpression"])
		if strings.Contains(text, frag) {
			found = append(found, vm)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%v has %d validations containing %q; want exactly one", dig(policy, "metadata", "name"), len(found), frag)
	}
	return found[0]
}

// celVariable returns the expression of a policy's variable.
func celVariable(policy map[string]any, name string) string {
	for _, v := range asList(dig(policy, "spec", "variables")) {
		if vm, _ := v.(map[string]any); vm["name"] == name {
			return argoStr(vm["expression"])
		}
	}
	return ""
}

// celResourceRule returns the matchConstraints resourceRule naming resource.
func celResourceRule(policy map[string]any, resource string) map[string]any {
	for _, r := range asList(dig(policy, "spec", "matchConstraints", "resourceRules")) {
		rm, _ := r.(map[string]any)
		for _, res := range asList(rm["resources"]) {
			if argoStr(res) == resource {
				return rm
			}
		}
	}
	return nil
}

var celListRe = regexp.MustCompile(`\[([^\[\]]*)\]`)

// celList returns the quoted strings of the first CEL list literal that
// follows anchor in expr (`e.name in ['HOME', 'X']` -> HOME, X).
func celList(expr, anchor string) ([]string, bool) {
	i := strings.Index(expr, anchor)
	if i < 0 {
		return nil, false
	}
	m := celListRe.FindStringSubmatch(expr[i+len(anchor):])
	if m == nil {
		return nil, false
	}
	var out []string
	for _, s := range strings.Split(m[1], ",") {
		if s = strings.Trim(strings.TrimSpace(s), `'"`); s != "" {
			out = append(out, s)
		}
	}
	return out, true
}

// celQuoted returns the quoted string that follows anchor in expr
// (the image a check pins, after the anchor `variables.runner.?image.orValue(...) ==`).
func celQuoted(expr, anchor string) (string, bool) {
	i := strings.Index(expr, anchor)
	if i < 0 {
		return "", false
	}
	rest := strings.TrimSpace(expr[i+len(anchor):])
	if rest == "" || (rest[0] != '\'' && rest[0] != '"') {
		return "", false
	}
	j := strings.IndexByte(rest[1:], rest[0])
	if j < 0 {
		return "", false
	}
	return rest[1 : j+1], true
}

// celUsernames returns every ServiceAccount username a policy names.
func celUsernames(policy map[string]any) []string {
	return regexp.MustCompile(`system:serviceaccount:[a-z0-9.*-]+:[a-z0-9.*-]+`).FindAllString(fmt.Sprint(policy["spec"]), -1)
}
