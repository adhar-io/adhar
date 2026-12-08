package adharplatform

import (
	"fmt"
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
		t.Error("probe-budget.yaml declares variables; keep the mutations self-contained, as the fixtures prove them")
	}
	// Pods only (2026-12-08). A raised Deployment template is drift to Argo CD's
	// server-side diff (an UPDATE the CREATE-only variant does not mutate), so
	// self-heal re-applied Git's probes and ROLLED the workload — Nexus mid
	// bring-up, which failed the adhar-kit release it had just admitted.
	if c, ok := dig(policy, "spec", "autogen", "podControllers", "controllers").([]any); !ok || len(c) != 0 {
		t.Error("probe-budget.yaml must set autogen.podControllers.controllers: []; a mutated controller template reads as drift and Argo CD rolls the workload to revert it")
	}
	for _, r := range anySlice(dig(policy, "spec", "matchConstraints", "resourceRules")) {
		rm, _ := r.(map[string]any)
		ops := anySlice(dig(rm, "operations"))
		res := anySlice(dig(rm, "resources"))
		if len(ops) != 1 || ops[0] != "CREATE" || len(res) != 1 || res[0] != "pods" {
			t.Errorf("probe-budget.yaml matches %v on %v; only CREATE of pods (a running pod's probes are immutable)", ops, res)
		}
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

// The local profile shrinks Nexus — the largest memory reservation it runs —
// and nothing else, and never below the size that boots (2026-12-08). An
// earlier trim to a 1Gi heap under a 2Gi limit starved Nexus's start-up so it
// never went Ready, so the heap floor is pinned; the limit must hold heap +
// direct memory + the JVM's own overhead or the kernel OOM-kills it mid-build.
// The policy must stay Pod-only: mutating the Deployment would make Argo CD
// see drift on every sync.
func TestTheLocalBudgetShrinksOnlyNexus(t *testing.T) {
	policy := localBudgetMutatingPolicy(t, "security/kyverno/local-budget/nexus-memory.yaml")

	if c, ok := dig(policy, "spec", "autogen", "podControllers", "controllers").([]any); !ok || len(c) != 0 {
		t.Error("nexus-memory.yaml must turn the Pod-controller variant off: a mutated Deployment is drift Argo CD reverts on every sync")
	}
	if got := dig(policy, "spec", "matchConstraints", "objectSelector", "matchLabels", "app.kubernetes.io/name"); got != "nexus" {
		t.Errorf("objectSelector selects %v; it must select only app.kubernetes.io/name=nexus", got)
	}
	var cond string
	for _, c := range anySlice(dig(policy, "spec", "matchConditions")) {
		cm, _ := c.(map[string]any)
		cond += compactCEL(toString(cm["expression"])) + " "
	}
	if !strings.Contains(cond, `request.namespace == "adhar-system"`) || !strings.Contains(cond, `== "nexus"`) {
		t.Errorf("matchConditions %q must pin the platform Nexus (namespace adhar-system, name label nexus); a team's Nexus is not ours to resize", cond)
	}

	var jvm string
	for _, v := range anySlice(dig(policy, "spec", "variables")) {
		vm, _ := v.(map[string]any)
		if vm["name"] == "jvm" {
			jvm = compactCEL(toString(vm["expression"]))
		}
	}
	mi := func(re string, s string) int {
		m := regexp.MustCompile(re).FindStringSubmatch(s)
		if m == nil {
			return -1
		}
		n, _ := strconv.Atoi(m[1])
		if m[2] == "g" || m[2] == "Gi" {
			n *= 1024
		}
		return n
	}
	heap := mi(`"-Xmx(\d+)(m|g)"`, jvm)
	direct := mi(`"-XX:MaxDirectMemorySize=(\d+)(m|g)"`, jvm)
	if heap < 1536 {
		t.Errorf("local Nexus heap is %dm; below 1536m its boot thrashes GC and it never goes Ready (the 1Gi trim)", heap)
	}
	if direct < 0 {
		t.Error("the jvm variable no longer caps MaxDirectMemorySize; Nexus then sizes direct memory to the heap and overruns the limit")
	}
	mutation := compactCEL(toString(dig(anySlice(dig(policy, "spec", "mutations"))[0].(map[string]any), "jsonPatch", "expression")))
	limit := mi(`/resources/limits/memory", value: "(\d+)(Mi|Gi)"`, mutation)
	if limit < heap+direct+256 {
		t.Errorf("local Nexus limit %dMi cannot hold a %dm heap + %dm direct memory + JVM overhead; the kernel OOM-kills it mid-build", limit, heap, direct)
	}

	// The policy finds Nexus by these names; if the package renames them it
	// silently stops applying.
	install := readStackFile(t, "application/nexus/manifests/install.yaml")
	for _, want := range []string{"app.kubernetes.io/name: nexus", "- name: nexus\n", "INSTALL4J_ADD_VM_PARAMS"} {
		if !strings.Contains(install, want) {
			t.Errorf("application/nexus/manifests/install.yaml no longer contains %q; nexus-memory.yaml would match nothing", want)
		}
	}
}

// Nexus and the local budget are separate Argo CD Applications that sync
// together, and Argo CD cannot order resources across Applications: on the
// first fresh bring-up the Nexus pod was admitted 15 s before
// adhar-local-nexus-memory existed and ran at its cloud size (2026-12-08). The
// Nexus package holds its Deployment behind a Sync hook that waits for that
// policy — but only where the local budget is installed, and it must never
// fail the sync or hold production.
func TestNexusWaitsForItsLocalBudget(t *testing.T) {
	policy := localBudgetMutatingPolicy(t, "security/kyverno/local-budget/nexus-memory.yaml")
	policyName := toString(dig(policy, "metadata", "name"))

	var job, deploy map[string]any
	for _, f := range []string{"local-budget-gate.yaml", "install.yaml"} {
		for _, d := range yamlDocs(t, filepath.Join(stackPackagesDir(t), "application", "nexus", "manifests", f)) {
			switch {
			case d["kind"] == "Job" && dig(d, "metadata", "name") == "nexus-local-budget-gate":
				job = d
			case d["kind"] == "Deployment" && dig(d, "metadata", "name") == "nexus":
				deploy = d
			}
		}
	}
	if job == nil || deploy == nil {
		t.Fatal("application/nexus must ship the nexus-local-budget-gate Job and the nexus Deployment")
	}
	ann := func(o map[string]any, k string) string {
		return toString(dig(o, "metadata", "annotations", k))
	}
	if ann(job, "argocd.argoproj.io/hook") != "Sync" {
		t.Errorf("the gate is a %q hook; only a Sync hook runs before the Deployment's wave", ann(job, "argocd.argoproj.io/hook"))
	}
	jw, _ := strconv.Atoi(ann(job, "argocd.argoproj.io/sync-wave"))
	dw, _ := strconv.Atoi(ann(deploy, "argocd.argoproj.io/sync-wave"))
	if jw >= dw {
		t.Errorf("gate wave %d is not before the Deployment's wave %d; Nexus would be admitted before the policy", jw, dw)
	}
	script := ""
	if c := anySlice(dig(job, "spec", "template", "spec", "containers")); len(c) == 1 {
		cm, _ := c[0].(map[string]any)
		for _, e := range anySlice(cm["env"]) {
			em, _ := e.(map[string]any)
			script += " " + toString(em["name"]) + "=" + toString(em["value"])
		}
		for _, a := range anySlice(cm["args"]) {
			script += "\n" + toString(a)
		}
	}
	for _, want := range []string{"POLICY=" + policyName, "BUDGET_APP=adhar-local-budget", `get applications.argoproj.io "${BUDGET_APP}"`} {
		if !strings.Contains(script, want) {
			t.Errorf("the gate script lacks %q: it must wait for %s, and only where the local budget is installed", want, policyName)
		}
	}
	if regexp.MustCompile(`(?m)^\s*exit [1-9]`).MatchString(script) || strings.Contains(script, "set -e") {
		t.Error("the gate can fail the sync; a Kyverno that never readies must start Nexus at full size, not hold it")
	}
}

// The local profile resizes the platform Prometheus and Grafana at admission
// (monitoring-memory.yaml) and restarts, once, any of them admitted before the
// policy existed (monitoring-readmit.yaml). The two files and kube-prometheus's
// install.yaml must keep agreeing on names, or the resize silently stops: a
// policy matching nothing, or a hook that restarts pods forever or never.
func TestTheLocalBudgetRightSizesMonitoring(t *testing.T) {
	policy := localBudgetMutatingPolicy(t, "security/kyverno/local-budget/monitoring-memory.yaml")
	name := toString(dig(policy, "metadata", "name"))
	if c, ok := dig(policy, "spec", "autogen", "podControllers", "controllers").([]any); !ok || len(c) != 0 {
		t.Error("monitoring-memory.yaml must turn the Pod-controller variant off: a mutated Deployment is drift Argo CD reverts")
	}
	mutation := compactCEL(toString(dig(anySlice(dig(policy, "spec", "mutations"))[0].(map[string]any), "jsonPatch", "expression")))
	if !strings.Contains(mutation, `value: "`+name+`"`) || !strings.Contains(mutation, `"adhar.io/local-budget": "`+name+`"`) {
		t.Errorf("the policy must stamp adhar.io/local-budget=%s on every pod it admits (with and without an annotations map); the re-admit hook keys on it", name)
	}
	if !strings.Contains(mutation, "isGreaterThan") {
		t.Error("the policy must only LOWER requests and limits")
	}

	var job map[string]any
	for _, d := range yamlDocs(t, filepath.Join(stackPackagesDir(t), "security", "kyverno", "local-budget", "monitoring-readmit.yaml")) {
		if d["kind"] == "Job" {
			job = d
		}
	}
	if job == nil {
		t.Fatal("local-budget must ship the monitoring re-admit Job")
	}
	if h := toString(dig(job, "metadata", "annotations", "argocd.argoproj.io/hook")); h != "PostSync" {
		t.Errorf("the re-admit Job is a %q hook; it must be PostSync so it runs after the policy is ready", h)
	}
	var script string
	if c := anySlice(dig(job, "spec", "template", "spec", "containers")); len(c) == 1 {
		cm, _ := c[0].(map[string]any)
		for _, e := range anySlice(cm["env"]) {
			em, _ := e.(map[string]any)
			script += " " + toString(em["name"]) + "=" + toString(em["value"])
		}
		for _, a := range anySlice(cm["args"]) {
			script += "\n" + toString(a)
		}
	}
	for _, want := range []string{
		"MARKER=" + name,
		`"${marker}" != "${MARKER}"`,
		"app.kubernetes.io/name=prometheus,operator.prometheus.io/name=prometheus-kube-prometheus-prometheus",
		"app.kubernetes.io/instance=prometheus,app.kubernetes.io/name=grafana",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the re-admit script lacks %q; it must restart exactly the pods the policy resizes, and only unstamped ones", want)
		}
	}
	var cond string
	for _, c := range anySlice(dig(policy, "spec", "matchConditions")) {
		cm, _ := c.(map[string]any)
		cond += compactCEL(toString(cm["expression"]))
	}
	for _, want := range []string{`request.namespace == "adhar-system"`, `"prometheus-kube-prometheus-prometheus"`, `== "grafana"`, `== "prometheus"`} {
		if !strings.Contains(cond, want) {
			t.Errorf("matchConditions lack %q; they must pin the platform Prometheus and Grafana", want)
		}
	}
	if regexp.MustCompile(`(?m)^\s*exit [1-9]`).MatchString(script) || strings.Contains(script, "set -e") {
		t.Error("the re-admit hook can fail the sync; a pod it cannot restart only keeps its full size")
	}

	install := readStackFile(t, "observability/kube-prometheus/manifests/install.yaml")
	for _, want := range []string{
		"operator.prometheus.io/name: prometheus-kube-prometheus-prometheus",
		"app.kubernetes.io/name: grafana\n        app.kubernetes.io/instance: prometheus",
		"\n  retention: 10d\n",
	} {
		if !strings.Contains(install, want) {
			t.Errorf("kube-prometheus install.yaml no longer contains %q; monitoring-memory.yaml would match nothing", want)
		}
	}
}

// Locally the platform Prometheus scrapes and evaluates every 60 s. The policy
// must mutate on UPDATE as well as CREATE: Argo CD compares this Prometheus with
// a server-side dry-run, which is an UPDATE through admission, and a CREATE-only
// mutation reads as drift that self-heal reverts (the probe-budget restart of
// Nexus, 2026-12-08). It must touch only the platform Prometheus.
func TestTheLocalBudgetSlowsTheMonitoringScrape(t *testing.T) {
	policy := localBudgetMutatingPolicy(t, "security/kyverno/local-budget/monitoring-scrape.yaml")
	rules := anySlice(dig(policy, "spec", "matchConstraints", "resourceRules"))
	if len(rules) != 1 {
		t.Fatalf("want one resource rule, got %d", len(rules))
	}
	r, _ := rules[0].(map[string]any)
	if fmt.Sprint(r["apiGroups"]) != "[monitoring.coreos.com]" || fmt.Sprint(r["resources"]) != "[prometheuses]" {
		t.Errorf("the policy matches %v %v; want monitoring.coreos.com prometheuses", r["apiGroups"], r["resources"])
	}
	ops := fmt.Sprint(r["operations"])
	if !strings.Contains(ops, "CREATE") || !strings.Contains(ops, "UPDATE") {
		t.Errorf("the policy mutates on %s; it needs CREATE and UPDATE, or Argo CD's dry-run reads the mutation as drift", ops)
	}
	if fmt.Sprint(dig(policy, "spec", "failurePolicy")) != "Ignore" {
		t.Error("the scrape policy must fail open: a missed mutation is a default interval, never a refused apply")
	}
	cond := compactCEL(toString(dig(anySlice(dig(policy, "spec", "matchConditions"))[0].(map[string]any), "expression")))
	for _, want := range []string{`request.namespace == "adhar-system"`, `object.metadata.name == "prometheus-kube-prometheus-prometheus"`} {
		if !strings.Contains(cond, want) {
			t.Errorf("the policy's matchCondition lacks %s: %s", want, cond)
		}
	}
	muts := anySlice(dig(policy, "spec", "mutations"))
	if len(muts) != 1 {
		t.Fatalf("want one mutation, got %d", len(muts))
	}
	m, _ := muts[0].(map[string]any)
	if m["patchType"] != "JSONPatch" {
		t.Errorf("patchType %v: an ApplyConfiguration needs a schema Kyverno does not hold for this CRD", m["patchType"])
	}
	expr := compactCEL(toString(dig(m, "jsonPatch", "expression")))
	for _, field := range []string{"scrapeInterval", "evaluationInterval"} {
		if !strings.Contains(expr, `path: "/spec/`+field+`", value: "60s"`) {
			t.Errorf("the policy does not set %s to 60s: %s", field, expr)
		}
	}
	// That only the local profile runs it is TestTheLocalBudgetRelaxesProbesOnlyUpward's
	// check that adhar-local-budget stays disabled in production.
}
