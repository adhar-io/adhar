package adharplatform

// W5 (docs/design/0026 §10, §14): a workflow step opts into Volcano on its own
// template; choosing Volcano for every pod of a workflow is refused (Kyverno
// #11), so control pods — the batch step that starts and watches a run, exit
// handlers — never wait in the queue they are waiting on. The step pod of
// adhar-batch-steps itself names no scheduler (TestBatchStepIsNeverABatchRunItself);
// the queue a Volcano pod lands in is core/adhar-batch's to default and bind.
// Behaviour: policy-tests/control-pods-default-scheduler.

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

const controlPodsPolicy = "adhar-workflow-control-pods-default-scheduler"

func TestWorkflowControlPodsStayOnTheDefaultScheduler(t *testing.T) {
	p := argoFind(argoDocs(t, "manifests/platform/policies.yaml"), "ValidatingPolicy", controlPodsPolicy)
	if p == nil {
		t.Fatalf("policies.yaml has no ValidatingPolicy %s: a workflow could queue its control pods behind its own batch runs", controlPodsPolicy)
	}
	if got := mustJSON(dig(p, "spec", "validationActions")); got != `["Deny"]` {
		t.Errorf("%s validationActions = %s; want [\"Deny\"]", controlPodsPolicy, got)
	}
	if dig(p, "spec", "evaluation", "background", "enabled") != false {
		t.Errorf("%s runs in the background; every workflow policy is admission-only", controlPodsPolicy)
	}
	var kinds []string
	for _, r := range asList(dig(p, "spec", "matchConstraints", "resourceRules")) {
		rm, _ := r.(map[string]any)
		if got := mustJSON(rm["operations"]); got != `["CREATE","UPDATE"]` {
			t.Errorf("%s operations = %s; want CREATE and UPDATE", controlPodsPolicy, got)
		}
		for _, k := range asList(rm["resources"]) {
			kinds = append(kinds, argoStr(k))
		}
	}
	sort.Strings(kinds)
	if !reflect.DeepEqual(kinds, []string{"cronworkflows", "workflows", "workflowtemplates"}) {
		t.Errorf("%s matches %v; want Workflow, WorkflowTemplate and CronWorkflow", controlPodsPolicy, kinds)
	}
	if sel := mustJSON(dig(p, "spec", "matchConstraints", "namespaceSelector")); sel != `{"matchExpressions":[{"key":"kubernetes.io/metadata.name","operator":"NotIn","values":["adhar-system"]}]}` {
		t.Errorf("%s namespaceSelector = %s; want every namespace except adhar-system", controlPodsPolicy, sel)
	}
	if got := celUsernames(p); !reflect.DeepEqual(got, []string{"system:serviceaccount:adhar-system:argo"}) {
		t.Errorf("%s exempts %v; want only the workflow controller", controlPodsPolicy, got)
	}
	// Every workflow-wide way to pick a scheduler, and nothing per template.
	places := celVariable(p, "places")
	for _, frag := range []string{"variables.spec.?schedulerName", "variables.spec.?templateDefaults.?schedulerName",
		"variables.spec.?podSpecPatch", "variables.spec.?templateDefaults.?podSpecPatch"} {
		if !strings.Contains(places, frag) {
			t.Errorf("%s does not read %s: a workflow could choose Volcano for every pod there", controlPodsPolicy, frag)
		}
	}
	if strings.Contains(places, "templates") && !strings.Contains(places, "templateDefaults") || strings.Contains(places, "?templates") {
		t.Errorf("%s reads per-template settings; a step's own template is exactly where Volcano is opted into", controlPodsPolicy)
	}
	if !strings.Contains(celVariable(p, "spec"), "?workflowSpec") {
		t.Errorf("%s does not read a CronWorkflow's workflowSpec", controlPodsPolicy)
	}

	docs := argoDocs(t, "policy-tests/control-pods-default-scheduler/people/kyverno-test.yaml")
	seen := map[string]bool{}
	for _, d := range docs {
		for _, r := range asList(d["results"]) {
			rm, _ := r.(map[string]any)
			seen[argoStr(rm["result"])] = true
		}
	}
	for _, w := range []string{"pass", "fail", "skip"} {
		if !seen[w] {
			t.Errorf("policy-tests/control-pods-default-scheduler proves no %q result", w)
		}
	}
}
