package adharplatform

// W5 (docs/design/0026 §14): database-backed semaphores and mutexes. Argo
// v4.1.6 keys a lock by namespace and name, every namespace shares the
// synchronization tables, and a lock's `namespace:` field overrides the
// workflow's own — so the database locks ship only together with Kyverno #10,
// which refuses a lock in another namespace outside adhar-system. Behaviour is
// proven by policy-tests/locks-stay-home (`make policy-test`); this pins the
// coupling and the shape the fixtures cannot see.

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

const locksPolicy = "adhar-workflow-locks-stay-home"

func TestDatabaseLocksShipWithTheirNamespaceGuard(t *testing.T) {
	cfg := controllerConfig(t)
	sync := cfgMap(t, cfg, "synchronization")
	if sync["enableAPI"] != true {
		t.Errorf("synchronization.enableAPI = %v; W5 turns on the database locks and their API (argo-server's sync service)", sync["enableAPI"])
	}
	if argoStr(sync["controllerName"]) == "" {
		t.Error("synchronization.controllerName is empty; v4.1.6 keys heartbeats and held locks by it")
	}
	// The archive's database, credential and TLS: a second database would be a
	// second thing to back up, and a wrong secret crash-loops argo-server
	// (enableAPI panics when it cannot connect).
	persistence := cfgMap(t, cfg, "persistence")
	pg, _ := sync["postgresql"].(map[string]any)
	archive, _ := persistence["postgresql"].(map[string]any)
	if pg == nil || archive == nil {
		t.Fatalf("synchronization.postgresql = %v, persistence.postgresql = %v; both must be set", pg, archive)
	}
	for _, k := range []string{"host", "port", "database", "userNameSecret", "passwordSecret", "ssl", "sslMode"} {
		if !reflect.DeepEqual(pg[k], archive[k]) {
			t.Errorf("synchronization.postgresql.%s = %v; want the archive's %v", k, pg[k], archive[k])
		}
	}
	if _, ok := pg["tableName"]; ok {
		t.Error("synchronization.postgresql sets tableName; the lock tables are named by limitTableName & co., and the archive's table must not be shared")
	}
	if rc, _ := sync["reconnectionConfig"].(map[string]any); argoNum(rc["maxRetries"]) < 5 {
		t.Errorf("synchronization.reconnectionConfig = %v; ride out a database restart as the archive does", sync["reconnectionConfig"])
	}

	p := argoFind(argoDocs(t, "manifests/platform/policies.yaml"), "ValidatingPolicy", locksPolicy)
	if p == nil {
		t.Fatalf("policies.yaml has no ValidatingPolicy %s, and the database locks are on: a tenant could hold another tenant's lock", locksPolicy)
	}
	if got := mustJSON(dig(p, "spec", "validationActions")); got != `["Deny"]` {
		t.Errorf("%s validationActions = %s; want [\"Deny\"]", locksPolicy, got)
	}
	if dig(p, "spec", "evaluation", "background", "enabled") != false {
		t.Errorf("%s runs in the background; every workflow policy is admission-only", locksPolicy)
	}

	var kinds []string
	for _, r := range asList(dig(p, "spec", "matchConstraints", "resourceRules")) {
		rm, _ := r.(map[string]any)
		if got := mustJSON(rm["operations"]); got != `["CREATE","UPDATE"]` {
			t.Errorf("%s operations = %s; an UPDATE could add the lock a CREATE was refused", locksPolicy, got)
		}
		for _, k := range asList(rm["resources"]) {
			kinds = append(kinds, argoStr(k))
		}
	}
	sort.Strings(kinds)
	if !reflect.DeepEqual(kinds, []string{"cronworkflows", "workflows", "workflowtemplates"}) {
		t.Errorf("%s matches %v; a lock is declared in a Workflow, a WorkflowTemplate or a CronWorkflow", locksPolicy, kinds)
	}
	// Every namespace but adhar-system: a namespace with no platform labels is a
	// tenant too.
	sel := mustJSON(dig(p, "spec", "matchConstraints", "namespaceSelector"))
	if sel != `{"matchExpressions":[{"key":"kubernetes.io/metadata.name","operator":"NotIn","values":["adhar-system"]}]}` {
		t.Errorf("%s namespaceSelector = %s; want every namespace except adhar-system", locksPolicy, sel)
	}
	if dig(p, "spec", "matchConstraints", "objectSelector") != nil {
		t.Errorf("%s has an objectSelector; a label the author controls would switch the guard off", locksPolicy)
	}

	// Exempt: the composers of the GameDay template (it takes the platform's
	// chaos mutex in adhar-system) and the workflow controller. Argo CD is NOT:
	// a team's Git syncs through it.
	got := celUsernames(p)
	sort.Strings(got)
	want := []string{
		"system:serviceaccount:adhar-system:argo",
		"system:serviceaccount:adhar-system:crossplane",
		"system:serviceaccount:adhar-system:provider-kubernetes",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s exempts %v; want exactly %v", locksPolicy, got, want)
	}

	// Every place a lock is declared is read.
	levels := celVariable(p, "level0") + celVariable(p, "level1") + celVariable(p, "locks") + celVariable(p, "spec")
	for _, frag := range []string{"templateDefaults", "?templates", "?dag.?tasks", "?steps", "has(k.inline)", "has(s.inline)",
		"?synchronization.?semaphores", "?synchronization.?mutexes", "?workflowSpec"} {
		if !strings.Contains(levels, frag) {
			t.Errorf("%s never reads %s: a lock declared there is not checked", locksPolicy, frag)
		}
	}
	if !strings.Contains(celVariable(p, "locks"), "variables.level4") {
		t.Errorf("%s does not check the deepest inline level it walks", locksPolicy)
	}
	if !strings.Contains(celVariable(p, "tooDeep"), "variables.level4") {
		t.Errorf("%s does not refuse inline templates deeper than it walks", locksPolicy)
	}
	celValidation(t, p, "variables.tooDeep")
	celValidation(t, p, "variables.foreign.size() == 0")
}

// The fixtures prove allow AND deny, as a person, as Argo CD and as Crossplane.
func TestDatabaseLockGuardHasFixtures(t *testing.T) {
	for dir, want := range map[string][]string{
		"people":     {"pass", "fail", "skip"},
		"argocd":     {"pass", "fail", "skip"},
		"crossplane": {"skip"},
	} {
		docs := argoDocs(t, "policy-tests/locks-stay-home/"+dir+"/kyverno-test.yaml")
		if len(docs) != 1 {
			t.Fatalf("policy-tests/locks-stay-home/%s/kyverno-test.yaml is missing", dir)
		}
		seen := map[string]bool{}
		for _, r := range asList(docs[0]["results"]) {
			rm, _ := r.(map[string]any)
			if rm["policy"] == locksPolicy {
				seen[argoStr(rm["result"])] = true
			}
		}
		for _, w := range want {
			if !seen[w] {
				t.Errorf("policy-tests/locks-stay-home/%s proves no %q result for %s", dir, w, locksPolicy)
			}
		}
	}
}
