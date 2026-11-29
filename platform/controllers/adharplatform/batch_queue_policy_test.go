package adharplatform

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// core/adhar-batch's Volcano policies (manifests/volcano/kyverno-queue.yaml, design
// 0025 §4.3, §10.3, PLAT-2.4) bind a namespace to the leaf queue the Team composition
// composes. The kyverno CLI proves the rules (make policy-test,
// policy-tests/queue-binding and policy-tests/volcano-pod-standards); these tests hold
// the agreements the CLI cannot see: the name both halves compute, the labels one
// writes and the other reads, where the policies are synced from, and what the CLI
// loads. CEL policies (policies.kyverno.io/v1) since the Kyverno 1.20 migration:
// each legacy rule is one validation or mutation of its policy.

func queuePolicyDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(stackPackagesDir(t), "core", "adhar-batch")
}

func queuePolicies(t *testing.T) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, d := range readYAMLDocs(t, filepath.Join(queuePolicyDir(t), "manifests", "volcano", "kyverno-queue.yaml")) {
		out[dig(d, "metadata", "name").(string)] = d
	}
	return out
}

// celVariables is a CEL policy's variables, by name.
func celVariables(p map[string]any) map[string]string {
	out := map[string]string{}
	for _, v := range toSlice(dig(p, "spec", "variables")) {
		m := v.(map[string]any)
		out[toString(m["name"])] = strings.Join(strings.Fields(toString(m["expression"])), " ")
	}
	return out
}

// The policies compute the leaf from the namespace's organisation, team and TIER —
// exactly the names the Team composition gives its queues — for every validation and
// mutation, and the Environment composition stamps that tier on every namespace.
func TestQueueBindingComputesTheLeavesTheTeamComposes(t *testing.T) {
	const want = `variables.ns[?'adhar.io/organisation'].orValue('') + '-' + variables.ns[?'adhar.io/team'].orValue('') + '-' + variables.ns[?'adhar.io/tier'].orValue('')`
	ruled := 0
	for _, name := range []string{"adhar-batch-queue-default", "adhar-batch-queue-binding"} {
		p := queuePolicies(t)[name]
		if p == nil {
			t.Fatalf("no policy %s", name)
		}
		vars := celVariables(p)
		if vars["leaf"] != want {
			t.Errorf("%s computes the leaf as %s", name, vars["leaf"])
		}
		if vars["ns"] != "namespaceObject.metadata.?labels.orValue({})" {
			t.Errorf("%s reads the namespace from %s, not the request's namespace object", name, vars["ns"])
		}
		// Only namespaces that carry all three labels have a leaf.
		keys := map[string]bool{}
		for _, e := range toSlice(dig(p, "spec", "matchConstraints", "namespaceSelector", "matchExpressions")) {
			keys[toString(e.(map[string]any)["key"])] = true
		}
		if !keys["adhar.io/organisation"] || !keys["adhar.io/team"] || !keys["adhar.io/tier"] {
			t.Errorf("%s matches namespaces by %v", name, keys)
		}
		// Every legacy rule carried the leaf: every validation (its check or its
		// message) and every mutation uses it.
		for _, kind := range []string{"validations", "mutations"} {
			for _, v := range toSlice(dig(p, "spec", kind)) {
				b, _ := json.Marshal(v)
				if !strings.Contains(string(b), "variables.leaf") {
					t.Errorf("%s: a %s entry does not use the leaf: %s", name, kind, b)
				}
				ruled++
			}
		}
	}
	// The legacy policies' 16 rules: 11 validations, and 5 mutations of which the
	// batch/v1 Job's and CronJob's are one here (the same template, at two paths).
	if ruled < 15 {
		t.Errorf("only %d validations and mutations carry the leaf; the legacy policies' rules are 15 of them", ruled)
	}
	docs, _ := tqRender(t, tqXR(t), tqCluster(t, nil), nil)
	for _, tier := range []string{"dev", "test", "prod"} {
		q := tqQueues(docs)["acme-payments-"+tier]
		if q == nil {
			t.Errorf("the Team composition composes no leaf acme-payments-%s for the policy to bind", tier)
			continue
		}
		// What the-team-queue-belongs-to-the-team reads off the Queue.
		for k, v := range map[string]string{"adhar.io/organisation": "acme", "adhar.io/team": "payments"} {
			if dig(q, "metadata", "labels", k) != v {
				t.Errorf("leaf %s labels %s = %v; the binding reads it to tell the team's queue from a namesake's", tier, k, dig(q, "metadata", "labels", k))
			}
		}
	}
	env := readConfigurationFile(t, "compositions", "env", "local.yaml")
	if !strings.Contains(env, `adhar.io/tier: {{ $tier | quote }}`) {
		t.Error("the Environment composition no longer stamps adhar.io/tier on its namespace; the binding reads it")
	}
	if !regexp.MustCompile(`enum:\s*\n\s*- dev\s*\n\s*- test\s*\n\s*- prod`).MatchString(readConfigurationFile(t, "xrd", "env.xrd.yaml")) {
		t.Error("an Environment's tier is no longer exactly dev|test|prod; the Team composes one leaf per tier")
	}
}

// The controllers that execute an admitted run are excluded by username in the
// policies' matchConditions, as kyverno-run-integrity.yaml does; nothing is excluded
// by label. A CEL policy's matchConditions are the webhook's (Kyverno copies them
// onto it) AND Kyverno's own (its engine evaluates them on every request), which is
// what the legacy rules' duplicated preconditions were for. Volcano's controllers
// everywhere; Kubernetes' Job and CronJob controllers (2026-11-14) only from the
// binding, and only for objects whose controller owner is a batch/v1 Job or CronJob,
// whose template the binding checked: without that, a scheduled single run on Volcano
// waits for Kyverno, and with the username alone `system:kube-controller-manager`
// (every controller, without per-controller credentials) would carry a Deployment's
// pods past the checks. The binding fails closed and the defaulting fails open
// (DEC-4). The binding's last matchCondition only narrows the webhook to what Volcano
// schedules, and the default's second is its legacy rules' preconditions
// (TestFailClosedPoliciesReachOnlyWhatTheyCheck proves what the binding's let through,
// and policy-tests/queue-binding/{job-controller,kube-controller-manager} what the
// policy does).
func TestQueueBindingExcludesOnlyTheControllersThatRunWhatItAdmitted(t *testing.T) {
	const sa = "system:serviceaccount:adhar-system:volcano-controllers"
	jobControllers := []string{"system:serviceaccount:kube-system:job-controller", "system:serviceaccount:kube-system:cronjob-controller", "system:kube-controller-manager"}
	failure := map[string]string{"adhar-batch-queue-default": "Ignore", "adhar-batch-queue-binding": "Fail"}
	conditions := map[string][]string{
		"adhar-batch-queue-default": {"not-volcanos-own-controllers", "names-no-queue"},
		"adhar-batch-queue-binding": {"not-volcanos-own-controllers", "not-the-job-controllers-own-runs", "only-what-volcano-schedules"},
	}
	ownerCEL := "r.apiVersion == 'batch/v1' && (r.kind == 'Job' || r.kind == 'CronJob') && has(r.controller) && r.controller"
	for _, name := range []string{"adhar-batch-queue-default", "adhar-batch-queue-binding"} {
		p := queuePolicies(t)[name]
		mc := toSlice(dig(p, "spec", "matchConditions"))
		var names []string
		for _, c := range mc {
			names = append(names, toString(c.(map[string]any)["name"]))
		}
		if strings.Join(names, ",") != strings.Join(conditions[name], ",") {
			t.Errorf("%s matchConditions are %v, want %v", name, names, conditions[name])
			continue
		}
		if !strings.Contains(toString(mc[0].(map[string]any)["expression"]), "request.userInfo.username != '"+sa+"'") {
			t.Errorf("%s matchConditions[0] = %v", name, mc[0])
		}
		all := ""
		for _, c := range mc {
			all += strings.Join(strings.Fields(toString(c.(map[string]any)["expression"])), " ")
		}
		named := true
		for _, u := range jobControllers {
			named = named && strings.Contains(all, "'"+u+"'")
		}
		if name == "adhar-batch-queue-binding" {
			expr := strings.Join(strings.Fields(toString(mc[1].(map[string]any)["expression"])), " ")
			if !named || !strings.Contains(expr, ownerCEL) || !strings.HasPrefix(expr, "!(") {
				t.Errorf("%s/not-the-job-controllers-own-runs does not exempt exactly the Job and CronJob controllers' controller-owned objects: %s", name, expr)
			}
		} else if strings.Contains(all, "job-controller") {
			t.Errorf("%s exempts the Job controllers; only the binding, which checked their templates, may", name)
		}
		if got := dig(p, "spec", "failurePolicy"); got != failure[name] {
			t.Errorf("%s failurePolicy = %v, want %s (DEC-4: the binding fails closed so a person's run cannot slip past an outage; the default fails open)", name, got, failure[name])
		}
		if dig(p, "spec", "rules") != nil || dig(p, "spec", "matchConstraints", "objectSelector") != nil {
			t.Errorf("%s skips by something other than the controllers' username (rules or an object selector)", name)
		}
		// Nothing below the matchConditions skips by who is asking.
		for _, kind := range []string{"validations", "mutations", "variables"} {
			b, _ := json.Marshal(dig(p, "spec", kind))
			if strings.Contains(string(b), "userInfo") {
				t.Errorf("%s's %s read the requester; only the matchConditions may", name, kind)
			}
		}
	}
}

// The policies name kinds only Volcano serves, and Kyverno refuses a policy naming a
// kind the cluster does not serve. adhar-batch is enabled in every profile and Volcano
// in none, so they must not be in the directory adhar-batch's element syncs — which
// the ApplicationSet syncs non-recursively.
func TestQueueBindingIsNotSyncedWithoutVolcano(t *testing.T) {
	manifests := filepath.Join(queuePolicyDir(t), "manifests")
	entries, err := os.ReadDir(manifests)
	if err != nil {
		t.Fatal(err)
	}
	// A legacy kind (group/version/Kind) or a CEL resource rule's API group.
	volcanoKinds := regexp.MustCompile(`(batch|scheduling|bus)\.volcano\.sh(/v1(alpha1|beta1)/|["']\s*[\],])`)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(manifests, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`(?m)^apiVersion: (policies\.)?kyverno\.io/`).Match(b) {
			continue // RBAC may name Volcano's API groups; only a policy is refused
		}
		if volcanoKinds.Match([]byte(blankComments(string(b)))) {
			t.Errorf("manifests/%s names a Volcano kind in a policy, and adhar-batch syncs it on clusters without Volcano", e.Name())
		}
	}
	for _, appset := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml", "adhar-appset-gitops.yaml"} {
		b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "..", appset))
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`(?m)^\s*recurse:\s*true`).Match(b) {
			t.Errorf("%s syncs directories recursively; manifests/volcano would reach every cluster through adhar-batch", appset)
		}
	}
}

// The element that syncs manifests/volcano (`adhar-batch-volcano`, Phase 2 stage 2) is
// enabled exactly where `volcano` is: without Volcano Kyverno refuses the policies, and
// with Volcano but without them any namespace may name any queue.
func TestQueueBindingIsSyncedWhereVolcanoIs(t *testing.T) {
	// An element is `- name: "<n>"`, then any comment lines, then `enabled:`.
	enabled := func(name string) *regexp.Regexp {
		return regexp.MustCompile(`- name: "` + regexp.QuoteMeta(name) + `"\n(?:[ \t]*#[^\n]*\n)*[ \t]*enabled: "(true|false)"\n(?:[^\n]*\n){0,3}?[ \t]*manifestPath: "([^"]+)"`)
	}
	files := []string{
		"adhar-appset-local.yaml", "adhar-appset-production.yaml", "adhar-appset-gitops.yaml",
		filepath.Join("environments", "local", "config.yaml"), filepath.Join("environments", "prod", "config.yaml"),
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "..", f))
		if err != nil {
			t.Fatal(err)
		}
		volcano := enabled("volcano").FindSubmatch(b)
		policies := enabled("adhar-batch-volcano").FindSubmatch(b)
		if volcano == nil {
			t.Errorf("%s: no volcano element", f)
			continue
		}
		if policies == nil {
			t.Errorf("%s has no adhar-batch-volcano element", f)
			continue
		}
		if string(policies[2]) != "core/adhar-batch/manifests/volcano" {
			t.Errorf("%s: adhar-batch-volcano syncs %s, not core/adhar-batch/manifests/volcano", f, policies[2])
		}
		if string(volcano[1]) != string(policies[1]) {
			t.Errorf("%s: adhar-batch-volcano is enabled=%s and volcano enabled=%s; they go together", f, policies[1], volcano[1])
		}
	}
}

// The suites run the shipped policies (the 1.20 CLI evaluates a CEL policy's
// matchConditions, which the legacy copy had to strip); only pod-update runs a copy,
// generate-policies.sh's, whose prior object is mocked
// (TestBatchPolicyCopiesAreTheShippedPolicies holds it to the manifest). The
// defaulting and binding policies keep their matchConditions.
func TestQueueBindingFixtureIsTheShippedPolicy(t *testing.T) {
	dir := filepath.Join(queuePolicyDir(t), "policy-tests", "queue-binding")
	suites, err := filepath.Glob(filepath.Join(dir, "*", "kyverno-test.yaml"))
	if err != nil || len(suites) < 7 {
		t.Fatalf("found %d queue-binding suites (%v)", len(suites), err)
	}
	for _, f := range suites {
		want := "[../../../manifests/volcano/kyverno-queue.yaml]"
		if filepath.Base(filepath.Dir(f)) == "pod-update" {
			want = "[../policy-under-test.yaml]"
		}
		if got := fmt.Sprint(readYAMLDocs(t, f)[0]["policies"]); got != want {
			t.Errorf("%s runs %s, want %s", rel(t, f), got, want)
		}
	}
	script, err := os.ReadFile(filepath.Join(queuePolicyDir(t), "policy-tests", "generate-policies.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "gen ../manifests/volcano/kyverno-queue.yaml queue-binding/pod-update/old-objects.yaml queue-binding/policy-under-test.yaml") {
		t.Error("generate-policies.sh no longer writes queue-binding/policy-under-test.yaml from the manifest")
	}
	for name, p := range queuePolicies(t) {
		if name != "adhar-batch-volcano-pod-standards" && len(toSlice(dig(p, "spec", "matchConditions"))) == 0 {
			t.Errorf("%s has no matchConditions", name)
		}
	}
}

// Kyverno's admission controller reads the leaf Queue; the grant reaches it by the
// aggregation label the shipped Kyverno selects on, and grants nothing but reading Queues.
func TestQueueBindingCanReadTheQueue(t *testing.T) {
	docs := readYAMLDocs(t, filepath.Join(queuePolicyDir(t), "manifests", "volcano", "rbac.yaml"))
	if len(docs) != 1 || docs[0]["kind"] != "ClusterRole" {
		t.Fatalf("manifests/volcano/rbac.yaml = %v", docs)
	}
	const label = "rbac.kyverno.io/aggregate-to-admission-controller"
	if dig(docs[0], "metadata", "labels", label) != "true" {
		t.Errorf("the queue reader is not aggregated to Kyverno's admission controller: %v", dig(docs[0], "metadata", "labels"))
	}
	install, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "security", "kyverno", "manifests", "install.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(install), label+`: "true"`) {
		t.Errorf("the shipped Kyverno no longer aggregates %s", label)
	}
	if got := tqJSON(docs[0]["rules"]); got != `[{"apiGroups":["scheduling.volcano.sh"],"resources":["queues"],"verbs":["get","list","watch"]}]` {
		t.Errorf("the queue reader grants %s", got)
	}
}
