package adharplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"adhar-io/adhar/globals"
)

// The batch node pool is spelled in three places that must agree (design 0025
// D14): the kubelet flags a pool node registers with (platform/providers,
// globals.BatchNodePool*), the node autoscaler that tells pool nodes apart, and
// adhar-batch-node-pool, the policy that sends batch runs there. A label or a
// taint spelled differently in the policy leaves every run off the pool — or
// worse, tolerating a taint no node carries — with nothing failing at admission.
// The policy's behaviour itself is proven by policy-tests/node-pool (make
// policy-test); this holds its SHAPE to the constants and to Kyverno's RBAC.
func TestBatchNodePoolPolicyMatchesThePoolNodes(t *testing.T) {
	dir := filepath.Join(stackPackagesDir(t), "core", "adhar-batch")
	raw, err := os.ReadFile(filepath.Join(dir, "manifests", "kyverno-node-pool.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var policy map[string]any
	if err := sigsyaml.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	// A CEL MutatingPolicy since the Kyverno 1.20 migration.
	if policy["kind"] != "MutatingPolicy" {
		t.Fatalf("adhar-batch-node-pool is a %v, not a MutatingPolicy", policy["kind"])
	}
	if got := dig(policy, "spec", "autogen", "podControllers", "controllers"); got == nil || len(toSlice(got)) != 0 {
		t.Errorf("autogen.podControllers.controllers = %v, want []: mutating a Job or CronJob template would diff against Argo CD and against the run template run integrity compares", got)
	}
	if got := toString(dig(policy, "spec", "failurePolicy")); got != "Ignore" {
		t.Errorf("failurePolicy = %q, want Ignore (a run admitted during an outage runs on the general workers)", got)
	}
	rules := toSlice(dig(policy, "spec", "matchConstraints", "resourceRules"))
	if len(rules) != 1 {
		t.Fatalf("%d resource rules, want 1", len(rules))
	}
	if got := tqJSON(rules[0]); got != `{"apiGroups":[""],"apiVersions":["v1"],"operations":["CREATE"],"resources":["pods"]}` {
		t.Errorf("the policy matches %s; want Pods on CREATE", got)
	}
	if got := toString(dig(policy, "spec", "matchConstraints", "objectSelector", "matchLabels", "adhar.io/workload")); got != "batch" {
		t.Errorf("selector adhar.io/workload = %q, want batch: only batch run pods may be sent to the pool", got)
	}

	conds := map[string]string{}
	for _, c := range toSlice(dig(policy, "spec", "matchConditions")) {
		m := c.(map[string]any)
		conds[toString(m["name"])] = strings.Join(strings.Fields(toString(m["expression"])), " ")
	}
	// The pool lookup: a LIST of nodes by the pool's label, the label checked again
	// on what comes back. A lookup that fails is an error in a matchCondition, which
	// under failurePolicy Ignore mutates nothing (the legacy default of 0).
	lookup := conds["a-batch-pool-exists"]
	if !strings.Contains(lookup, `resource.List('v1', 'nodes', '', {'`+globals.BatchNodePoolLabel+`': '`+globals.BatchNodePoolValue+`'})`) ||
		!strings.Contains(lookup, `n.metadata.?labels[?'`+globals.BatchNodePoolLabel+`'].orValue('') == '`+globals.BatchNodePoolValue+`'`) {
		t.Errorf("the pool lookup %q does not select %s=%s", lookup, globals.BatchNodePoolLabel, globals.BatchNodePoolValue)
	}
	vars := celVariables(policy)
	tol := `{'key': '` + globals.BatchNodePoolTaintKey + `', 'operator': 'Equal', 'value': '` + globals.BatchNodePoolTaintValue + `', 'effect': 'NoSchedule'}`
	if vars["poolToleration"] != tol {
		t.Errorf("the toleration %s does not tolerate the pool's taint %s=%s:NoSchedule", vars["poolToleration"], globals.BatchNodePoolTaintKey, globals.BatchNodePoolTaintValue)
	}
	if !strings.Contains(vars["poolPreference"], `'key': dyn('`+globals.BatchNodePoolLabel+`'), 'operator': dyn('In'), 'values': dyn(['`+globals.BatchNodePoolValue+`'])`) {
		t.Errorf("the preferred affinity %s does not name the pool's label %s=%s", vars["poolPreference"], globals.BatchNodePoolLabel, globals.BatchNodePoolValue)
	}
	// The idempotence condition: a pod that already tolerates the pool's taint is left alone.
	if !strings.Contains(conds["not-already-tolerating-the-pool"], `t.?key.orValue('') == '`+globals.BatchNodePoolTaintKey+`'`) {
		t.Errorf("the policy no longer leaves a pod that tolerates %s alone: %v", globals.BatchNodePoolTaintKey, conds)
	}
	// PREFERRED, never required: a full pool must not strand a run a general
	// worker could take.
	if strings.Contains(blankComments(string(raw)), "requiredDuringScheduling") {
		t.Error("the policy writes a REQUIRED affinity; a full pool would strand runs a general worker could take")
	}

	// Kyverno's admission controller can list nodes, or the lookup returns its
	// default and the policy never applies.
	rbac, err := os.ReadFile(filepath.Join(dir, "manifests", "rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, chunk := range regexp.MustCompile(`(?m)^---\s*$`).Split(string(rbac), -1) {
		var doc map[string]any
		if err := sigsyaml.Unmarshal([]byte(chunk), &doc); err != nil || doc == nil || toString(dig(doc, "metadata", "name")) != "adhar-batch-kyverno-nodes" {
			continue
		}
		found = true
		if toString(dig(doc, "metadata", "labels", "rbac.kyverno.io/aggregate-to-admission-controller")) != "true" {
			t.Error("adhar-batch-kyverno-nodes does not aggregate into Kyverno's admission controller")
		}
		ok := false
		for _, r := range doc["rules"].([]any) {
			rm := r.(map[string]any)
			if strings.Contains(fmt.Sprint(rm["resources"]), "nodes") && strings.Contains(fmt.Sprint(rm["verbs"]), "list") {
				ok = true
			}
		}
		if !ok {
			t.Error("adhar-batch-kyverno-nodes does not grant list on nodes")
		}
	}
	if !found {
		t.Error("rbac.yaml has no adhar-batch-kyverno-nodes ClusterRole; Kyverno could not list nodes for adhar-batch-node-pool")
	}
}
