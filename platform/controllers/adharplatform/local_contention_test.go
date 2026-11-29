package adharplatform

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Harbor's database must hold a CPU request and a liveness budget a loaded
// node can meet (2026-11-22). Without a request it got the smallest CPU share
// on the node, its healthcheck missed the 5 s timeout, kubelet killed a healthy
// Postgres five times in one local bring-up, and while it was down Harbor
// answered every registry login 401 — the kpack ClusterBuilder failed and no
// build ran.
func TestHarborDatabaseSurvivesALoadedNode(t *testing.T) {
	var found bool
	for _, doc := range yamlDocs(t, filepath.Join(stackPackagesDir(t), "application", "harbor", "manifests", "install.yaml")) {
		meta, _ := doc["metadata"].(map[string]any)
		if doc["kind"] != "StatefulSet" || meta["name"] != "harbor-database" {
			continue
		}
		found = true
		c := dig(doc, "spec", "template", "spec", "containers")
		containers, _ := c.([]any)
		for _, raw := range containers {
			ctr, _ := raw.(map[string]any)
			if ctr["name"] != "database" {
				continue
			}
			if dig(ctr, "resources", "requests", "cpu") == nil {
				t.Error("harbor-database has no CPU request: on a contended node it gets the smallest share and misses its probes")
			}
			timeout, _ := dig(ctr, "livenessProbe", "timeoutSeconds").(int)
			threshold, _ := dig(ctr, "livenessProbe", "failureThreshold").(int)
			period, _ := dig(ctr, "livenessProbe", "periodSeconds").(int)
			if budget := threshold * max(period, timeout); budget < 60 || timeout < 10 {
				t.Errorf("harbor-database liveness budget is timeout %ds x %d failures (period %ds); a loaded node needs timeout >= 10s and >= 60s of slow probes before a restart", timeout, threshold, period)
			}
		}
	}
	if !found {
		t.Fatal("no harbor-database StatefulSet in the harbor package")
	}
}

// The local budget must NOT floor containers that have no CPU request
// (2026-11-22): the node of a 4-vCPU runner or laptop already sits within 15m
// of its allocatable CPU, so a floor across ~70 containers leaves pods
// unschedulable. Starved pods get an explicit request in their own package.
//
// The policy is a CEL MutatingPolicy (Kyverno 1.20): the containers it touches
// are the ones its `overTheCap` variable selects, and the only patch it makes
// is a JSON Patch `replace` of those containers' requests.cpu — a `replace` of
// a path that does not exist fails, so it cannot give a container a request it
// did not have. policy-tests/cpu-request-cap proves the behaviour.
func TestTheLocalBudgetAddsNoCPURequests(t *testing.T) {
	policy := localBudgetMutatingPolicy(t, "security/kyverno/local-budget/cpu-request-cap.yaml")
	selector := ""
	for _, v := range anySlice(dig(policy, "spec", "variables")) {
		if vm, _ := v.(map[string]any); vm["name"] == "overTheCap" {
			selector = compactCEL(toString(vm["expression"]))
		}
	}
	if !strings.Contains(selector, `object.spec.containers[i].?resources.?requests[?"cpu"].hasValue() &&`) {
		t.Error("the CPU cap must select only containers whose CPU request is SET; selecting the others sets a request on containers that have none, and on a 4-vCPU node that leaves pods unschedulable")
	}
	if !strings.Contains(selector, `.isGreaterThan(quantity("20m"))`) {
		t.Error("the local budget no longer caps CPU requests at 20m; at 50m the local profile reserves more CPU than a 4-vCPU runner has")
	}
	mutations := anySlice(dig(policy, "spec", "mutations"))
	if len(mutations) == 0 {
		t.Fatal("cpu-request-cap.yaml has no mutations")
	}
	for i, m := range mutations {
		mm, _ := m.(map[string]any)
		expr := compactCEL(toString(dig(mm, "jsonPatch", "expression")))
		if mm["patchType"] != "JSONPatch" || !strings.HasPrefix(expr, "variables.overTheCap.map(") {
			t.Errorf("mutation %d must be a JSON Patch over the overTheCap containers only; anything else can reach a container with no request", i)
		}
		if !strings.Contains(expr, `op: "replace"`) || strings.Contains(expr, `op: "add"`) {
			t.Errorf("mutation %d must only `replace` an existing CPU request; an `add` gives a container a request it did not have", i)
		}
		if !strings.Contains(expr, `path: "/spec/containers/" + string(i) + "/resources/requests/cpu", value: "20m"`) {
			t.Errorf("mutation %d must set exactly the CPU request to 20m", i)
		}
	}
	// The E2E suites' ballast and synthetic gangs are sized by their exact
	// requests; capping them broke the Volcano scenarios' arithmetic. A
	// matchCondition, because the CEL engine also matches an objectSelector
	// against the (empty) old object of a CREATE, which satisfies DoesNotExist.
	exempt := false
	for _, c := range anySlice(dig(policy, "spec", "matchConditions")) {
		cm, _ := c.(map[string]any)
		if compactCEL(toString(cm["expression"])) == `!("adhar.io/e2e" in object.metadata.?labels.orValue({}))` {
			exempt = true
		}
	}
	if !exempt {
		t.Error("the CPU cap must exempt pods labelled adhar.io/e2e (ballast, synthetic gangs) with a matchCondition")
	}
}

// localBudgetMutatingPolicy reads the one Kyverno policy in a stack file and
// fails unless it is a CEL MutatingPolicy: Kyverno 1.20 removed the engine that
// ran kyverno.io ClusterPolicies, so a policy left in that shape is accepted by
// the API server and enforces nothing.
func localBudgetMutatingPolicy(t *testing.T, rel string) map[string]any {
	t.Helper()
	docs := yamlDocs(t, filepath.Join(stackPackagesDir(t), filepath.FromSlash(rel)))
	if len(docs) != 1 {
		t.Fatalf("%s: want one policy, got %d documents", rel, len(docs))
	}
	if docs[0]["apiVersion"] != "policies.kyverno.io/v1" || docs[0]["kind"] != "MutatingPolicy" {
		t.Fatalf("%s: %v/%v is not a policies.kyverno.io/v1 MutatingPolicy; Kyverno 1.20 does not run it", rel, docs[0]["apiVersion"], docs[0]["kind"])
	}
	return docs[0]
}

func anySlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// compactCEL collapses the whitespace a folded YAML scalar leaves in a CEL
// expression, so a guard can match on its text.
func compactCEL(expr string) string {
	return strings.Join(strings.Fields(expr), " ")
}

// The kpack nudge must not restart kpack faster than a ClusterBuilder
// reconcile can finish, and must probe Harbor where Harbor listens. Restarting
// every 30 s killed every in-flight reconcile on a loaded node (65-125 s each),
// and probing http:// on port 80 — which the Service does not serve — meant it
// never saw Harbor come up (2026-11-22).
func TestTheKpackNudgeLetsAReconcileFinish(t *testing.T) {
	job := readStackFile(t, "application/adhar-supply-chain/manifests/15-kpack-harbor-nudge.yaml")
	var code []string
	for _, line := range strings.Split(job, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			code = append(code, line)
		}
	}
	if regexp.MustCompile(`"http://(harbor-core|\$\{REG\})`).MatchString(strings.Join(code, "\n")) {
		t.Error("the nudge probes harbor-core over plain http; the Service serves only 443")
	}
	if !strings.Contains(job, "/api/v2.0/users/current") {
		t.Error("the nudge must wait until Harbor authenticates the push credential (a 401 also means its database is down)")
	}
	if strings.Contains(job, "seq 1 24") || strings.Contains(job, "sleep 30\n              done") {
		t.Error("the nudge restarts kpack in a tight loop; each restart kills the reconcile that would succeed")
	}
	if !strings.Contains(job, "for attempt in 1 2") {
		t.Error("the nudge must restart kpack-controller at most twice")
	}
}

// The local probe budget may only RAISE a probe value, only on containers that
// have that probe, and only in the local profile (2026-11-22). Lowering one
// would make a slow pod die sooner; patching a probe a container lacks would
// create a probe with no handler and the pod would be rejected; and a cloud
// node is sized for the probes its packages ship.
//
// The policy is a CEL MutatingPolicy (Kyverno 1.20); each mutation is one of
// the legacy rule's foreach entries: it selects the containers whose probe
// exists (periodSeconds > 0) and whose value is below a floor, and sets exactly
// that value on exactly those containers. It must stay ApplyConfiguration with
// no `variables`, and keep its Pod-controller variant: Kyverno rewrites
// object.spec to the pod template only inside matchConditions and
// ApplyConfiguration expressions. policy-tests/probe-budget proves the result.
func TestTheLocalBudgetRelaxesProbesOnlyUpward(t *testing.T) {
	policy := localBudgetMutatingPolicy(t, "security/kyverno/local-budget/probe-budget.yaml")
	if dig(policy, "spec", "variables") != nil {
		t.Error("probe-budget.yaml declares variables; Kyverno does not rewrite them for the Pod-controller variant, which would then read a Deployment as if it were a Pod")
	}
	if c, ok := dig(policy, "spec", "autogen", "podControllers", "controllers").([]any); ok && len(c) == 0 {
		t.Error("probe-budget.yaml turns the Pod-controller variant off; the legacy policy raised the probes of Deployment, StatefulSet, DaemonSet, Job and CronJob templates too")
	}
	guard := regexp.MustCompile(`c\.\?(\w+Probe)\.\?periodSeconds\.orValue\(0\) > 0 &&`)
	compare := regexp.MustCompile(`c\.\?(\w+Probe)\.\?(\w+)\.orValue\((\d+)\) (<=|>=|<|>|==|!=) (\d+)`)
	set := regexp.MustCompile(`\.map\(c, Object\.spec\.containers\{name: c\.name, (\w+Probe): Object\.spec\.containers\.(\w+Probe)\{(\w+): (\d+)\}\}\)`)
	covered := map[string]bool{}
	for i, m := range anySlice(dig(policy, "spec", "mutations")) {
		mm, _ := m.(map[string]any)
		expr := compactCEL(toString(dig(mm, "applyConfiguration", "expression")))
		if mm["patchType"] != "ApplyConfiguration" || !strings.HasPrefix(expr, "Object{spec: Object.spec{?containers:") {
			t.Errorf("mutation %d is not an ApplyConfiguration of spec.containers; only that shape reaches the Pod controllers' templates", i)
			continue
		}
		g := guard.FindStringSubmatch(expr)
		if g == nil {
			t.Errorf("mutation %d does not check the probe exists (periodSeconds > 0); it would add a probe with no handler", i)
			continue
		}
		var cmp []string
		for _, c := range compare.FindAllStringSubmatch(expr, -1) {
			if c[2] != "periodSeconds" {
				cmp = append(cmp, c...)
				break
			}
		}
		if cmp == nil {
			t.Errorf("mutation %d compares no probe value against a floor", i)
			continue
		}
		probe, field, op := cmp[1], cmp[2], cmp[4]
		floor, _ := strconv.Atoi(cmp[5])
		if op != "<" {
			t.Errorf("%s.%s: compared with %q; only < keeps the mutation from lowering a value", probe, field, op)
		}
		if g[1] != probe {
			t.Errorf("%s.%s: the existence check reads %s; it must check the probe it patches", probe, field, g[1])
		}
		st := set.FindStringSubmatch(expr)
		if st == nil {
			t.Errorf("%s.%s: the patch must name exactly one container per selected container and set one probe field", probe, field)
			continue
		}
		value, _ := strconv.Atoi(st[4])
		if st[1] != probe || st[2] != probe || st[3] != field || value != floor || floor == 0 {
			t.Errorf("%s.%s: patch sets %s.%s to %d but the floor checked is %d; a mutation must set exactly the floor it tests", probe, field, st[1], st[3], value, floor)
		}
		covered[probe+"."+field] = true
	}
	for _, want := range []string{"livenessProbe.timeoutSeconds", "livenessProbe.failureThreshold", "readinessProbe.timeoutSeconds", "startupProbe.timeoutSeconds", "startupProbe.failureThreshold"} {
		if !covered[want] {
			t.Errorf("probe-budget.yaml no longer raises %s", want)
		}
	}
	if !strings.Contains(readStackRootFile(t, "adhar-appset-production.yaml"), "name: \"adhar-local-budget\"\n            enabled: \"false\"") {
		t.Error("adhar-local-budget must stay disabled in the production profile; the probe budget is for a single local node")
	}
}

// The Nexus reconcile runs every 10 minutes and must not PUT a repository
// whose live configuration already holds what it wants: Nexus restarts a
// repository on every config update, so an unconditional PUT bounced
// maven-central and maven-public every ten minutes, in-flight builds got 500
// ("Invalid state: STOPPED"), Maven cached the failures and the adhar-kit
// release timed out at 1 h (2026-11-22).
func TestNexusReconcileDoesNotBounceUnchangedRepositories(t *testing.T) {
	script := readStackFile(t, "application/nexus/manifests/config-job.yaml")
	start := strings.Index(script, "    upsertrepo() {")
	if start < 0 {
		t.Fatal("config-job.yaml has no upsertrepo")
	}
	body := script[start:]
	body = body[:strings.Index(body, "\n    }\n")]
	get := strings.Index(body, `"${API}/repositories/$1/$2"`)
	contains := strings.Index(body, `contains($want)`)
	put := strings.Index(body, "-X PUT")
	if get < 0 || contains < 0 || put < 0 || !(get < contains && contains < put) {
		t.Fatalf("upsertrepo must GET the live repository and return when it already contains the desired config, BEFORE any PUT (get=%d contains=%d put=%d)", get, contains, put)
	}
	if !strings.Contains(body[contains:put], "return 0") {
		t.Error("upsertrepo must return without writing when the live config already matches")
	}
}
