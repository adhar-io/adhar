package adharplatform

// The Kyverno policies the control plane composes per CompliancePolicy are proven by
// fixtures in platform/controlplane/policy-tests (make policy-test), each a copy of
// what a composition emits. A fixture that drifts from its composition proves
// nothing, so these tests hold the two together (Kyverno 1.20 migration, 2026-11-29):
//
//   - compositions/compliancepolicy/local.yaml (go-templating) is RENDERED and its
//     policies must equal policy-tests/compliancepolicy-local/policies.yaml;
//   - compositions/policy/kyverno.yaml is KCL, which cannot run offline, so every
//     policy name, CEL expression and message of policy-tests/policy-kyverno must
//     appear verbatim in its source, and the source may hold no other expression;
//   - no composition may compose a legacy kyverno.io policy any more: Kyverno 1.20
//     deleted that engine, so such a policy is accepted and enforces nothing;
//   - two legacy behaviours a CEL policy lacks are kept (verify pass, 2026-11-29):
//     every policy matches pods/ephemeralcontainers, as the legacy Pod rules did, and
//     ENFORCE appends the existing-violation clause (legacy allowExistingViolations,
//     default true: an UPDATE of an object that already broke the check is not
//     refused) while audit does not; the update/ suites prove it with a mocked
//     oldObject and must be their parent's policies with only that mock added.
//
// Mutation-tested: an expression edited in either composition only, the legacy
// apiVersion restored in one Object, and enforce mapped back to "Enforce" each
// make a test here fail.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func composedPolicyFixture(t *testing.T, name string) []map[string]any {
	t.Helper()
	path := filepath.Join(stackRoot(t), "..", "controlplane", "policy-tests", name, "policies.yaml")
	docs := readYAMLDocs(t, path)
	if len(docs) == 0 {
		t.Fatalf("%s holds no policies", path)
	}
	return docs
}

// normalised round-trips v through JSON so maps decoded by different YAML paths compare.
func normalised(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func renderCompliancePolicies(t *testing.T, mode string) []map[string]any {
	t.Helper()
	xr := map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "CompliancePolicy",
		"metadata": map[string]any{"name": "baseline", "namespace": "adhar-system"},
		"spec":     map[string]any{"parameters": map[string]any{"enforcementMode": mode}},
	}
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": xr}}}
	var out []map[string]any
	for _, d := range renderGoTemplate(t, req, "compositions", "compliancepolicy", "local.yaml") {
		if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && strings.Contains(toString(m["apiVersion"]), "kyverno.io/") {
			out = append(out, m)
		}
	}
	return out
}

// existingViolationClause is what enforce appends to a validation `check` for the
// legacy allowExistingViolations (default true on every legacy Enforce rule): an
// UPDATE of an object that ALREADY failed the same check is not refused.
func existingViolationClause(check string) string {
	return check + " || (request.operation == 'UPDATE' && !(" + strings.ReplaceAll(check, "object.", "oldObject.") + "))"
}

// withoutSpace drops whitespace, which CEL ignores outside string literals (and
// the composed expressions have none inside one), so a folded YAML expression and
// its one-line form compare equal.
func withoutSpace(s string) string { return strings.Join(strings.Fields(s), "") }

// assertPodRules: one core/v1 rule (the shape Kyverno's CEL autogen needs to keep
// the Pod-controller variants) naming pods AND pods/ephemeralcontainers, the
// subresource `kubectl debug` writes, which the legacy Pod rules also saw.
func assertPodRules(t *testing.T, where string, p map[string]any) {
	t.Helper()
	rules := toSlice(dig(p, "spec", "matchConstraints", "resourceRules"))
	if len(rules) != 1 {
		t.Errorf("%s: %s has %d resourceRules; want the one pods rule autogen can derive Pod controllers from", where, toString(metaName(p)), len(rules))
		return
	}
	r, _ := rules[0].(map[string]any)
	if got := normalised(t, r["resources"]); !reflect.DeepEqual(got, []any{"pods", "pods/ephemeralcontainers"}) {
		t.Errorf("%s: %s matches %v; want [pods pods/ephemeralcontainers] (a privileged container added by kubectl debug arrives through the subresource)", where, toString(metaName(p)), got)
	}
}

func TestComposedKyvernoPolicyFixturesAreWhatTheCompositionsEmit(t *testing.T) {
	t.Run("compliancepolicy-local", func(t *testing.T) {
		rendered := renderCompliancePolicies(t, "enforce")
		audit := renderCompliancePolicies(t, "audit")
		fixture := composedPolicyFixture(t, "compliancepolicy-local")
		if len(rendered) != len(fixture) {
			t.Fatalf("compositions/compliancepolicy/local.yaml renders %d Kyverno policies, policy-tests/compliancepolicy-local/policies.yaml holds %d", len(rendered), len(fixture))
		}
		for i := range rendered {
			if got, want := normalised(t, rendered[i]), normalised(t, fixture[i]); !reflect.DeepEqual(got, want) {
				g, _ := json.MarshalIndent(got, "", "  ")
				w, _ := json.MarshalIndent(want, "", "  ")
				t.Errorf("policy %d: the composition renders\n%s\nbut the fixture make policy-test proves is\n%s\nRe-render the fixture from the composition (and re-check its expected results against the legacy verdicts).", i+1, g, w)
			}
		}
		// Enforce = audit's check + the existing-violation clause, per validation; audit
		// has no clause (legacy Audit rules never skipped an update).
		if len(audit) != len(rendered) {
			t.Fatalf("audit renders %d policies, enforce %d", len(audit), len(rendered))
		}
		for i := range rendered {
			assertPodRules(t, "compositions/compliancepolicy/local.yaml", rendered[i])
			assertPodRules(t, "compositions/compliancepolicy/local.yaml (audit)", audit[i])
			ev, av := toSlice(dig(rendered[i], "spec", "validations")), toSlice(dig(audit[i], "spec", "validations"))
			if len(ev) != len(av) || len(ev) == 0 {
				t.Errorf("%s: %d validations in enforce, %d in audit", toString(metaName(rendered[i])), len(ev), len(av))
				continue
			}
			for j := range ev {
				e := toString(ev[j].(map[string]any)["expression"])
				a := toString(av[j].(map[string]any)["expression"])
				if strings.Contains(a, "oldObject") || strings.Contains(a, "request.operation") {
					t.Errorf("%s (audit): validation %d reads the prior object; legacy Audit rules refused nothing, so they skipped nothing: %s", toString(metaName(audit[i])), j+1, a)
				}
				if withoutSpace(e) != withoutSpace(existingViolationClause(a)) {
					t.Errorf("%s (enforce): validation %d is\n%s\nwant audit's check with the existing-violation clause (legacy allowExistingViolations):\n%s", toString(metaName(rendered[i])), j+1, e, existingViolationClause(a))
				}
			}
		}
		// The action: audit only reports, enforce denies (legacy Audit / Enforce).
		for mode, want := range map[string]string{"audit": "Audit", "enforce": "Deny"} {
			for _, m := range renderCompliancePolicies(t, mode) {
				if got := normalised(t, dig(m, "spec", "validationActions")); !reflect.DeepEqual(got, []any{want}) {
					t.Errorf("enforcementMode %s composes %s with validationActions %v; want [%s]", mode, toString(metaName(m)), got, want)
				}
			}
		}
	})

	t.Run("policy-kyverno", func(t *testing.T) {
		src := readConfigurationFile(t, "compositions", "policy", "kyverno.yaml")
		fixture := composedPolicyFixture(t, "policy-kyverno")
		validations := 0
		for _, p := range fixture {
			name := toString(metaName(p))
			suffix := strings.TrimPrefix(name, "baseline-")
			if !strings.Contains(src, `name = "${displayName}-`+suffix+`"`) {
				t.Errorf("compositions/policy/kyverno.yaml composes no policy named ${displayName}-%s, which policy-tests/policy-kyverno proves", suffix)
			}
			if toString(p["apiVersion"]) != "policies.kyverno.io/v1" || toString(p["kind"]) != "ValidatingPolicy" {
				t.Errorf("policy-tests/policy-kyverno: %s is %s %s; want policies.kyverno.io/v1 ValidatingPolicy", name, toString(p["apiVersion"]), toString(p["kind"]))
			}
			assertPodRules(t, "policy-tests/policy-kyverno", p)
			for _, v := range toSlice(dig(p, "spec", "validations")) {
				validations++
				vm, _ := v.(map[string]any)
				if line := `message = "` + toString(vm["message"]) + `"`; !strings.Contains(src, line) {
					t.Errorf("compositions/policy/kyverno.yaml does not compose %s's message %q, which policy-tests/policy-kyverno proves", name, toString(vm["message"]))
				}
				// The fixture is the enforce rendering: audit's check plus the
				// existing-violation clause. The source must choose between exactly
				// those two strings on the action.
				e := toString(vm["expression"])
				check, _, ok := strings.Cut(e, " || (request.operation == 'UPDATE' && !(")
				if !ok || existingViolationClause(check) != e {
					t.Errorf("policy-tests/policy-kyverno: %s's expression %q is not a check plus the existing-violation clause (legacy allowExistingViolations)", name, e)
					continue
				}
				if line := `expression = "` + check + `" if validationAction == "Audit" else "` + e + `"`; !strings.Contains(src, line) {
					t.Errorf("compositions/policy/kyverno.yaml does not compose %s's expression as audit %q / enforce %q, which policy-tests/policy-kyverno proves", name, check, e)
				}
			}
		}
		if !strings.Contains(src, `resources = ["pods", "pods/ephemeralcontainers"]`) {
			t.Error(`compositions/policy/kyverno.yaml no longer matches resources ["pods", "pods/ephemeralcontainers"], which policy-tests/policy-kyverno proves`)
		}
		if n := len(regexp.MustCompile(`(?m)^\s*expression = "`).FindAllString(src, -1)); n != validations {
			t.Errorf("compositions/policy/kyverno.yaml composes %d CEL expressions, policy-tests/policy-kyverno proves %d; add the fixture for the new one", n, validations)
		}
		if !strings.Contains(src, `validationAction = "Audit" if enforcementMode == "audit" else "Deny"`) {
			t.Error(`compositions/policy/kyverno.yaml no longer maps enforcementMode audit/enforce to validationActions Audit/Deny`)
		}
	})

	// update/ proves the existing-violation clause with an oldObject the CLI cannot
	// set: its policy-under-test must be ../policies.yaml with every `oldObject.`
	// read through `variables.old` (old-objects.yaml) and NOTHING else changed, or
	// the update suite proves a policy nobody composes.
	for _, suite := range []string{"compliancepolicy-local", "policy-kyverno"} {
		t.Run(suite+"/update", func(t *testing.T) {
			dir := filepath.Join(stackRoot(t), "..", "controlplane", "policy-tests", suite, "update")
			under := readYAMLDocs(t, filepath.Join(dir, "policy-under-test.yaml"))
			fixture := composedPolicyFixture(t, suite)
			var olds struct {
				OldObjects map[string]any `json:"oldObjects"`
			}
			rawOld, err := os.ReadFile(filepath.Join(dir, "old-objects.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal(rawOld, &olds); err != nil || len(olds.OldObjects) == 0 {
				t.Fatalf("%s/update/old-objects.yaml holds no oldObjects (%v)", suite, err)
			}
			for _, r := range readYAMLDocs(t, filepath.Join(dir, "resources.yaml")) {
				if _, ok := olds.OldObjects[toString(metaName(r))]; !ok {
					t.Errorf("%s/update: %s has no object before its update in old-objects.yaml", suite, toString(metaName(r)))
				}
			}
			if len(under) != len(fixture) {
				t.Fatalf("%s/update/policy-under-test.yaml holds %d policies, ../policies.yaml %d", suite, len(under), len(fixture))
			}
			mock := regexp.MustCompile(`^json\.unmarshal\(r'''(.*)'''\)\[\?object\.metadata\.name\]\.orValue\(null\)$`)
			for i := range under {
				got := normalised(t, under[i]).(map[string]any)
				spec, _ := got["spec"].(map[string]any)
				vars := toSlice(spec["variables"])
				delete(spec, "variables")
				if len(vars) != 1 || toString(vars[0].(map[string]any)["name"]) != "old" {
					t.Errorf("%s/update: %s must declare exactly the variable `old`, got %v", suite, toString(metaName(under[i])), vars)
				} else if m := mock.FindStringSubmatch(toString(vars[0].(map[string]any)["expression"])); m == nil {
					t.Errorf("%s/update: %s's `old` is not the old-objects.yaml lookup by name", suite, toString(metaName(under[i])))
				} else {
					var inPolicy any
					if err := json.Unmarshal([]byte(m[1]), &inPolicy); err != nil || !reflect.DeepEqual(inPolicy, normalised(t, olds.OldObjects)) {
						t.Errorf("%s/update: %s's `old` does not hold old-objects.yaml (%v); regenerate policy-under-test.yaml", suite, toString(metaName(under[i])), err)
					}
				}
				want := normalised(t, fixture[i]).(map[string]any)
				for _, v := range toSlice(dig(want, "spec", "validations")) {
					vm := v.(map[string]any)
					vm["expression"] = strings.ReplaceAll(toString(vm["expression"]), "oldObject.", "variables.old.")
				}
				if !reflect.DeepEqual(got, want) {
					g, _ := json.MarshalIndent(got, "", "  ")
					w, _ := json.MarshalIndent(want, "", "  ")
					t.Errorf("%s/update: policy %d is\n%s\nbut ../policies.yaml with oldObject read through variables.old is\n%s", suite, i+1, g, w)
				}
			}
		})
	}

	// provider-kubernetes creates the composed policies with its own identity, and
	// must still be able to DELETE the ClusterPolicies composed before the migration
	// when Crossplane garbage-collects their Objects (renamed composition resources).
	t.Run("provider-kubernetes is granted them", func(t *testing.T) {
		var rules []struct {
			APIGroups []string `json:"apiGroups"`
			Resources []string `json:"resources"`
			Verbs     []string `json:"verbs"`
		}
		for _, d := range readYAMLDocs(t, filepath.Join(controlPlaneDir(t), "providers/provider-runtime-rbac.yaml")) {
			if d["kind"] == "ClusterRole" && dig(d, "metadata", "name") == "crossplane-provider-kubernetes-compose" {
				raw, _ := json.Marshal(d["rules"])
				if err := json.Unmarshal(raw, &rules); err != nil {
					t.Fatal(err)
				}
			}
		}
		granted := func(group, resource, verb string) bool {
			for _, r := range rules {
				if fnContains(r.APIGroups, group) && fnContains(r.Resources, resource) && fnContains(r.Verbs, verb) {
					return true
				}
			}
			return false
		}
		for _, m := range renderCompliancePolicies(t, "enforce") {
			group := strings.Split(toString(m["apiVersion"]), "/")[0]
			resource := strings.ToLower(toString(m["kind"])) + "s"
			if strings.HasSuffix(resource, "ys") {
				resource = strings.TrimSuffix(resource, "ys") + "ies"
			}
			for _, verb := range []string{"get", "create", "patch", "update", "delete"} {
				if !granted(group, resource, verb) {
					t.Errorf("provider-runtime-rbac.yaml does not grant provider-kubernetes %s on %s.%s, which compositions/compliancepolicy composes (%s)", verb, resource, group, toString(metaName(m)))
				}
			}
		}
		if !granted("kyverno.io", "clusterpolicies", "delete") {
			t.Error("provider-runtime-rbac.yaml no longer grants provider-kubernetes delete on clusterpolicies.kyverno.io: the ClusterPolicies composed before the Kyverno 1.20 migration cannot be removed and their Objects hang on the finalizer")
		}
	})

	t.Run("no legacy policies", func(t *testing.T) {
		legacy := regexp.MustCompile(`(?m)^[^#\n]*apiVersion\s*[:=]\s*"?kyverno\.io/v[0-9a-z]+"?\s*$`)
		root := filepath.Join(stackRoot(t), "..", "controlplane", "configuration")
		walked := 0
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
				return err
			}
			walked++
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if loc := legacy.Find(b); loc != nil {
				r, _ := filepath.Rel(root, path)
				t.Errorf("%s still declares a kyverno.io policy (%s): Kyverno 1.20 accepts it and enforces nothing; compose a policies.kyverno.io type", r, strings.TrimSpace(string(loc)))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if walked < 100 {
			t.Fatalf("walked %d files under controlplane/configuration; the walk is missing some", walked)
		}
	})
}
