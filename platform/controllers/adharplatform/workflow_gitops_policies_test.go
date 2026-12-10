package adharplatform

// W3-2 (docs/design/0026 §5.8): from W3 a team workflow starts a saved template
// (#5, Enforce) and a definition in a test or prod namespace comes from Git
// (#6, Enforce). S-1 stays Audit: its soak was waived by the user on 2026-12-10
// and it moves to Enforce only when an operator flips it (§18), so its mode is
// pinned here too — the flip is a deliberate edit of this test.

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestWorkflowPoliciesEnforceFromW3(t *testing.T) {
	docs := argoDocs(t, "manifests/platform/policies.yaml")
	modes := map[string]string{
		"adhar-workflows-reference-templates":     `["Deny"]`,
		"adhar-workflow-definitions-gitops-only":  `["Deny"]`,
		"adhar-reserved-serviceaccount-workloads": `["Audit"]`,
	}
	for name, want := range modes {
		p := argoFind(docs, "ValidatingPolicy", name)
		if p == nil {
			t.Errorf("policies.yaml declares no ValidatingPolicy %s", name)
			continue
		}
		if got := mustJSON(dig(p, "spec", "validationActions")); got != want {
			why := "W3 enforces it (§5.8)"
			if want == `["Audit"]` {
				why = "S-1 stays Audit until an operator flips it (soak waived by the user 2026-12-10, design 0026 §18); flipping it is a deliberate change of this pin too"
			}
			t.Errorf("%s validationActions = %s; want %s: %s", name, got, want, why)
		}
		if dig(p, "spec", "evaluation", "background", "enabled") != false {
			t.Errorf("%s runs in the background; every workflow policy is admission-only (TestArgoPoliciesAddNoPolicyReports)", name)
		}
	}

	p := argoFind(docs, "ValidatingPolicy", "adhar-workflow-definitions-gitops-only")
	if p == nil {
		t.FailNow()
	}
	// Which tiers and kinds.
	var tiers []string
	for _, e := range asList(dig(p, "spec", "matchConstraints", "namespaceSelector", "matchExpressions")) {
		em, _ := e.(map[string]any)
		if em["key"] == "adhar.io/tier" && em["operator"] == "In" {
			for _, v := range asList(em["values"]) {
				tiers = append(tiers, argoStr(v))
			}
		}
	}
	sort.Strings(tiers)
	if !reflect.DeepEqual(tiers, []string{"prod", "test"}) {
		t.Errorf("#6 applies to tiers %v; want exactly test and prod (dev is where a team tries things)", tiers)
	}
	var kinds []string
	for _, r := range asList(dig(p, "spec", "matchConstraints", "resourceRules")) {
		for _, k := range asList(dig(r.(map[string]any), "resources")) {
			kinds = append(kinds, argoStr(k))
		}
	}
	sort.Strings(kinds)
	if !reflect.DeepEqual(kinds, []string{"cronworkflows", "workfloweventbindings", "workflowtemplates"}) {
		t.Errorf("#6 matches %v; want WorkflowTemplate, CronWorkflow and WorkflowEventBinding", kinds)
	}
	// Exactly the GitOps writers are exempt: a wider list is a way around Git.
	var exempt string
	for _, c := range asList(dig(p, "spec", "matchConditions")) {
		if cm, _ := c.(map[string]any); cm["name"] == "not-a-gitops-writer" {
			exempt = argoStr(cm["expression"])
		}
	}
	for _, sa := range []string{"argocd-application-controller", "crossplane", "provider-kubernetes", "argo"} {
		if !strings.Contains(exempt, "'system:serviceaccount:adhar-system:"+sa+"'") {
			t.Errorf("#6 does not exempt %s, which writes definitions in test and prod legitimately", sa)
		}
	}
	if n := strings.Count(exempt, "system:serviceaccount:"); n != 4 {
		t.Errorf("#6 exempts %d identities; want exactly the four GitOps writers: %s", n, exempt)
	}
}

// The kyverno CLI's UPDATE has old == new, so the staff-suspend rule is proven
// against a copy whose `old` is the schedule as Git declares it.
func TestDefinitionsGitOpsOnlyFixtureIsThisPolicy(t *testing.T) {
	shipped := argoFind(argoDocs(t, "manifests/platform/policies.yaml"), "ValidatingPolicy", "adhar-workflow-definitions-gitops-only")
	fixture := argoFind(argoDocs(t, "policy-tests/definitions-gitops-only/staff/policy-under-test.yaml"), "ValidatingPolicy", "adhar-workflow-definitions-gitops-only")
	if shipped == nil || fixture == nil {
		t.Fatal("the policy or its fixture copy is missing")
	}
	if got := celVariable(shipped, "old"); got != "oldObject" {
		t.Fatalf("the shipped policy's variable old is %q; it must read oldObject (and only it)", got)
	}
	if old := celVariable(fixture, "old"); !strings.Contains(old, `"name": dyn("nightly-ledger-check")`) {
		t.Errorf("the fixture's old object is not the prod schedule shop-prod/nightly-ledger-check: %s", old)
	}
	for _, v := range asList(dig(fixture, "spec", "variables")) {
		if vm, _ := v.(map[string]any); vm["name"] == "old" {
			vm["expression"] = "oldObject"
		}
	}
	if !reflect.DeepEqual(fixture, shipped) {
		t.Errorf("policy-tests/definitions-gitops-only/staff/policy-under-test.yaml differs from the shipped policy in more than the variable `old`:\nfixture %s\nshipped %s", mustJSON(fixture), mustJSON(shipped))
	}
}
