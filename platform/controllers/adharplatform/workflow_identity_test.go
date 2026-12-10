package adharplatform

// Who a workflow runs as, and who the console is when it talks to argo-server
// (docs/design/0026 §4.4, §5.6, §11.2; the W1 rows of §15.1). The Kyverno side of
// the same contract is proven allow-and-deny by `make policy-test`
// (application/argo-workflows/policy-tests/); these hold the files that must
// agree with each other together.

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// argoRules returns a role's rules as "group/resource" -> sorted verbs.
func argoRules(t *testing.T, role map[string]any) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	rules, _ := role["rules"].([]any)
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		groups, _ := rm["apiGroups"].([]any)
		resources, _ := rm["resources"].([]any)
		verbs, _ := rm["verbs"].([]any)
		for _, g := range groups {
			for _, res := range resources {
				k := fmt.Sprintf("%v/%v", g, res)
				for _, v := range verbs {
					out[k] = append(out[k], fmt.Sprint(v))
				}
				sort.Strings(out[k])
			}
		}
	}
	return out
}

// The aggregated `watch` role the design proposed (F-11) is not shipped because
// upstream v4.1.6 already grants it: a team member's console watches its runs
// live through `admin`/`edit`/`view` aggregation. If a regeneration ever drops
// `watch`, the console falls back to polling every 60 s with nothing on screen to
// say why — so this fails instead, and the fix is to ship the aggregate role.
func TestTeamRolesCanWatchWorkflows(t *testing.T) {
	docs := argoDocs(t, "manifests/base/install.yaml")
	for _, agg := range []string{"view", "edit", "admin"} {
		name := "argo-aggregate-to-" + agg
		role := argoFind(docs, "ClusterRole", name)
		if role == nil {
			t.Errorf("manifests/base/install.yaml has no ClusterRole %s", name)
			continue
		}
		if dig(role, "metadata", "labels", "rbac.authorization.k8s.io/aggregate-to-"+agg) != "true" {
			t.Errorf("%s is not aggregated into %s", name, agg)
		}
		rules := argoRules(t, role)
		for _, res := range []string{"workflows", "workflowtemplates", "cronworkflows", "workfloweventbindings"} {
			if !fnContains(rules["argoproj.io/"+res], "watch") {
				t.Errorf("%s grants %v on %s, without watch: team members' run views would poll; ship the adhar-argo-aggregate-watch role (design §5.6)", name, rules["argoproj.io/"+res], res)
			}
		}
	}
}

// The roles a team's adhar-workflow identity is bound to are the documented
// minimum and nothing that reaches beyond the namespace they are bound in.
func TestWorkflowRolesShipTheDocumentedMinimum(t *testing.T) {
	docs := argoDocs(t, "manifests/platform/rbac.yaml")
	want := map[string]map[string][]string{
		"adhar-workflow-executor": {
			"argoproj.io/workflowtaskresults":     {"create", "patch"},
			"argoproj.io/workflowtasksets":        {"list", "watch"},
			"argoproj.io/workflowtasksets/status": {"patch"},
		},
		"adhar-workflow-launcher": {
			"argoproj.io/workflows":       {"create", "get", "watch"},
			"batch/jobs":                  {"create", "delete", "get", "list", "watch"},
			"platform.adhar.io/gamedays":  {"get"},
			"platform.adhar.io/batchjobs": {"get"},
			// adhar-steps/durable-run (0029 §7.10): read the definition, start and poll the run.
			"workflows.adhar.io/durableruns":      {"create", "get"},
			"workflows.adhar.io/durableworkflows": {"get"},
		},
		"adhar-workflow-catalog-reader": {
			"argoproj.io/clusterworkflowtemplates": {"get", "list", "watch"},
		},
	}
	for name, rules := range want {
		role := argoFind(docs, "ClusterRole", name)
		if role == nil {
			t.Errorf("manifests/platform/rbac.yaml has no ClusterRole %s", name)
			continue
		}
		if got := argoRules(t, role); fmt.Sprint(got) != fmt.Sprint(rules) {
			t.Errorf("ClusterRole %s grants %v; want exactly %v", name, got, rules)
		}
		for _, l := range []string{"aggregate-to-view", "aggregate-to-edit", "aggregate-to-admin"} {
			if dig(role, "metadata", "labels", "rbac.authorization.k8s.io/"+l) != nil {
				t.Errorf("ClusterRole %s aggregates into a built-in role (%s): it would reach every namespace that role is bound in", name, l)
			}
		}
	}
	// Only the catalogue reader is bound cluster-wide, and only to read the catalogue.
	for _, d := range docs {
		if d["kind"] != "ClusterRoleBinding" {
			continue
		}
		if ref := dig(d, "roleRef", "name"); ref != "adhar-workflow-catalog-reader" {
			t.Errorf("ClusterRoleBinding %v binds %v cluster-wide; the executor and launcher are bound per namespace by the compositions", dig(d, "metadata", "name"), ref)
		}
	}
	crb := argoFind(docs, "ClusterRoleBinding", "adhar-workflow-catalog-reader")
	if crb == nil {
		t.Fatal("nothing binds adhar-workflow-catalog-reader: since v4.0 a ClusterWorkflowTemplate reference needs a cluster-wide read, so no team workflow could use the step catalogue")
	}
	if got, want := fmt.Sprint(crb["subjects"]), fmt.Sprint([]any{map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": "system:authenticated"}}); got != want {
		t.Errorf("adhar-workflow-catalog-reader is bound to %s; want every authenticated identity (%s), the submitter of any team workflow", got, want)
	}
}

// S-1: a resilience gate may start exactly the resilience runner in adhar-system.
// The policy spells the runner out (identity, image, command), so the two files
// must move together: a runner image bump that left the policy behind would make
// every promotion gate's runner Job a violation, and Enforce (W3) would stop
// every promotion at test. (A CEL ValidatingPolicy since the Kyverno 1.20
// migration: the former rule is the validation whose message names the gate.)
func TestTheGateStartsOnlyTheResilienceRunner(t *testing.T) {
	p := argoPolicy(t, "ValidatingPolicy", "adhar-reserved-serviceaccount-workloads")
	if got := mustJSON(dig(p, "spec", "autogen", "podControllers", "controllers")); got != "[]" {
		t.Errorf("adhar-reserved-serviceaccount-workloads autogen.podControllers.controllers = %s; want [], or Kyverno derives Job checks from the Pod checks and refuses the gate's own Job for not coming from the job controller", got)
	}
	rule := argoStr(celValidation(t, p, "was started by a resilience gate")["expression"])
	if !strings.Contains(rule, "object.metadata.namespace == 'adhar-system'") || !strings.Contains(rule, ":adhar-resilience-gate$") {
		t.Errorf("the gate check must apply to a Job any adhar-resilience-gate account starts in adhar-system: %s", rule)
	}

	var runner map[string]any
	for _, d := range parseDocs(t, "resilience-runner.yaml", readStackFile(t, "application/adhar-scorecards/manifests/resilience-runner.yaml")) {
		if d["kind"] == "CronJob" && dig(d, "metadata", "name") == "adhar-resilience-runner" {
			runner, _ = dig(d, "spec", "jobTemplate", "spec", "template", "spec").(map[string]any)
		}
	}
	if runner == nil {
		t.Fatal("application/adhar-scorecards resilience-runner.yaml has no CronJob adhar-resilience-runner")
	}
	containers, _ := runner["containers"].([]any)
	if len(containers) != 1 {
		t.Fatalf("the resilience runner has %d containers; the policy admits exactly one", len(containers))
	}
	c, _ := containers[0].(map[string]any)
	var cmd []string
	for _, a := range c["command"].([]any) {
		cmd = append(cmd, fmt.Sprint(a))
	}
	for anchor, want := range map[string]string{
		"variables.pod.?serviceAccountName.orValue('') ==":   fmt.Sprint(runner["serviceAccountName"]),
		"variables.runner.?image.orValue('') ==":             fmt.Sprint(c["image"]),
		"variables.runner.?command.orValue([]).join(' ') ==": strings.Join(cmd, " "),
	} {
		got, ok := celQuoted(rule, anchor)
		if !ok {
			t.Errorf("the-gate-starts-only-the-resilience-runner no longer checks %s", anchor)
			continue
		}
		if got != want {
			t.Errorf("the-gate-starts-only-the-resilience-runner pins %s %q; the runner's CronJob has %q", anchor, got, want)
		}
	}
	for _, frag := range []string{"variables.pod.?containers.orValue([]).size() == 1", "variables.pod.?initContainers.orValue([]).size() == 0", "variables.runner.?args.orValue([]).size() == 0"} {
		if !strings.Contains(rule, frag) {
			t.Errorf("the-gate-starts-only-the-resilience-runner no longer checks %s", frag)
		}
	}
	if _, ok := runner["initContainers"]; ok {
		t.Error("the resilience runner gained init containers; the policy admits none")
	}
	if _, ok := c["args"]; ok {
		t.Error("the resilience runner gained args; the policy admits none")
	}

	// The allow-lists that keep a gate from running code of its own inside the
	// runner (environment names, container fields, volumes) must admit the runner
	// as the gate really starts it: the CronJob's template plus the environment
	// the gate's jq adds (compositions/project/local.yaml). A runner change the
	// lists do not follow would refuse every promotion gate once S-1 enforces.
	inList := func(list []string, s string) bool {
		for _, v := range list {
			if v == s {
				return true
			}
		}
		return false
	}
	envAllowed, _ := celList(rule, "e.name in ")
	if len(envAllowed) == 0 {
		t.Fatal("the-gate-starts-only-the-resilience-runner no longer limits the runner's environment variable names (bash imports BASH_FUNC_<name>%% as a function, so one variable replaces kubectl in run.sh)")
	}
	envs, _ := c["env"].([]any)
	var names []string
	for _, e := range envs {
		names = append(names, fmt.Sprint(e.(map[string]any)["name"]))
	}
	project := readRepoFile(t, "platform", "controlplane", "configuration", "compositions", "project", "local.yaml")
	for _, n := range []string{"VERIFY_APP", "VERIFY_NAMESPACE", "VERIFY_ENVIRONMENT"} {
		if !strings.Contains(project, fmt.Sprintf("{name: %q", n)) {
			t.Errorf("the promotion gate no longer adds %s to the runner Job; update the policy's environment allow-list with it", n)
		}
		names = append(names, n)
	}
	for _, n := range names {
		if !inList(envAllowed, n) {
			t.Errorf("the resilience runner (as the gate starts it) sets %s, which the-gate-starts-only-the-resilience-runner does not admit", n)
		}
	}

	fields, ok := celList(rule, "variables.runner.all(k, k in ")
	if !ok {
		t.Fatal("the-gate-starts-only-the-resilience-runner no longer limits the runner container's fields (envFrom, lifecycle hooks and exec probes each run code of the gate's choosing)")
	}
	for k := range c {
		if !inList(fields, k) {
			t.Errorf("the resilience runner's container sets %s, which the-gate-starts-only-the-resilience-runner does not admit", k)
		}
	}
	for _, k := range []string{"envFrom", "lifecycle", "livenessProbe", "readinessProbe", "startupProbe", "args"} {
		if inList(fields, k) {
			t.Errorf("the-gate-starts-only-the-resilience-runner admits container field %s, which lets a gate run code of its own as the runner", k)
		}
	}

	cms, ok := celList(rule, "v.configMap.name in ")
	if !ok {
		t.Fatal("the-gate-starts-only-the-resilience-runner no longer limits which ConfigMaps the runner mounts")
	}
	if !strings.Contains(rule, "all(v, has(v.configMap) || has(v.emptyDir))") {
		t.Error("the-gate-starts-only-the-resilience-runner no longer refuses volumes other than ConfigMaps and scratch space (a hostPath)")
	}
	vols, _ := runner["volumes"].([]any)
	for _, v := range vols {
		vm, _ := v.(map[string]any)
		switch {
		case vm["configMap"] != nil:
			if n := fmt.Sprint(dig(vm, "configMap", "name")); !inList(cms, n) {
				t.Errorf("the resilience runner mounts ConfigMap %s, which the-gate-starts-only-the-resilience-runner does not admit", n)
			}
		case vm["emptyDir"] != nil:
		default:
			t.Errorf("the resilience runner mounts volume %v, neither a ConfigMap nor an emptyDir; the policy admits only those", vm["name"])
		}
	}
}

// The console's argo-server identity (D-5) holds nothing outside Argo Workflows,
// the console may mint a token for it and for no other account, and the
// provenance policy trusts exactly it to name the person it acts for.
func TestTheConsoleArgoIdentityHoldsOnlyArgo(t *testing.T) {
	const sa = "adhar-console-argo"
	docs := parseDocs(t, "install.yaml", readStackFile(t, "core/adhar-console/manifests/install.yaml"))

	if acct := argoFind(docs, "ServiceAccount", sa); acct == nil {
		t.Fatalf("core/adhar-console install.yaml has no ServiceAccount %s", sa)
	} else if acct["automountServiceAccountToken"] != false {
		t.Errorf("ServiceAccount %s mounts its token into pods (automountServiceAccountToken %v); its tokens are minted by TokenRequest only", sa, acct["automountServiceAccountToken"])
	}

	role := argoFind(docs, "ClusterRole", sa)
	if role == nil {
		t.Fatalf("core/adhar-console install.yaml has no ClusterRole %s", sa)
	}
	allowedCore := map[string][]string{"/pods/log": {"get"}, "/pods": {"delete"}}
	for res, verbs := range argoRules(t, role) {
		if fnContains(verbs, "*") || strings.Contains(res, "*") {
			t.Errorf("ClusterRole %s grants a wildcard (%s: %v)", sa, res, verbs)
		}
		if strings.HasPrefix(res, "argoproj.io/") {
			if r := strings.TrimPrefix(res, "argoproj.io/"); r == "applications" || r == "appprojects" || r == "applicationsets" || r == "rollouts" {
				t.Errorf("ClusterRole %s grants %s: Argo CD and Rollouts share argoproj.io, and this identity is for Argo Workflows only", sa, res)
			}
			continue
		}
		if want, ok := allowedCore[res]; !ok || fmt.Sprint(verbs) != fmt.Sprint(want) {
			t.Errorf("ClusterRole %s grants %v on %s; outside argoproj.io it may only get pods/log and delete pods (retry)", sa, verbs, res)
		}
	}
	if got := argoRules(t, role)["argoproj.io/workflows"]; !fnContains(got, "update") || !fnContains(got, "create") {
		t.Errorf("ClusterRole %s grants %v on workflows; retry, resubmit and approvals need update and create", sa, got)
	}
	if crb := argoFind(docs, "ClusterRoleBinding", sa); crb == nil || dig(crb, "roleRef", "name") != sa ||
		fmt.Sprint(crb["subjects"]) != fmt.Sprint([]any{map[string]any{"kind": "ServiceAccount", "name": sa, "namespace": "adhar-system"}}) {
		t.Errorf("ClusterRoleBinding %s must bind the ClusterRole to ServiceAccount adhar-system/%s alone (got %v)", sa, sa, crb)
	}

	// The token grant: create on serviceaccounts/token, for this account only.
	tokenRole := argoFind(docs, "Role", "console-argo-token")
	if tokenRole == nil {
		t.Fatal("core/adhar-console install.yaml has no Role console-argo-token")
	}
	rules, _ := tokenRole["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("Role console-argo-token has %d rules; want one", len(rules))
	}
	r := rules[0].(map[string]any)
	if fmt.Sprint(r["resources"]) != "[serviceaccounts/token]" || fmt.Sprint(r["verbs"]) != "[create]" || fmt.Sprint(r["resourceNames"]) != "["+sa+"]" {
		t.Errorf("Role console-argo-token grants %v; want create on serviceaccounts/token for resourceNames [%s] only — without resourceNames the console could mint a token for any adhar-system account", r, sa)
	}
	if rb := argoFind(docs, "RoleBinding", "console-argo-token"); rb == nil ||
		fmt.Sprint(rb["subjects"]) != fmt.Sprint([]any{map[string]any{"kind": "ServiceAccount", "name": "console", "namespace": "adhar-system"}}) {
		t.Errorf("RoleBinding console-argo-token must bind the token grant to the console ServiceAccount alone (got %v)", rb)
	}

	// The BFF reaches argo-server in-cluster, on the port its Service serves.
	var url string
	for _, d := range docs {
		if d["kind"] != "Deployment" {
			continue
		}
		containers, _ := dig(d, "spec", "template", "spec", "containers").([]any)
		for _, c := range containers {
			env, _ := c.(map[string]any)["env"].([]any)
			for _, e := range env {
				if em, _ := e.(map[string]any); em["name"] == "ARGO_SERVER_URL" {
					url = fmt.Sprint(em["value"])
				}
				if em, _ := e.(map[string]any); em["name"] == "ARGO_WORKFLOWS_URL" {
					t.Error("the console still carries ARGO_WORKFLOWS_URL; design §5.12 replaced it with ARGO_SERVER_URL")
				}
			}
		}
	}
	svc := argoFind(argoDocs(t, "manifests/base/install.yaml"), "Service", "argo-server")
	if svc == nil {
		t.Fatal("manifests/base/install.yaml has no Service argo-server")
	}
	ports, _ := dig(svc, "spec", "ports").([]any)
	port := fmt.Sprint(dig(ports[0].(map[string]any), "port"))
	if want := "http://argo-server.adhar-system.svc.cluster.local:" + port; url != want {
		t.Errorf("console ARGO_SERVER_URL = %q; want %q (argo-server serves plain HTTP in-cluster, TLS ends at the Gateway)", url, want)
	}

	// Provenance trusts this account, and only this one, to name the submitter
	// (the MutatingPolicy keeps the annotation only for it, and stamps everyone
	// else's own name).
	prov := argoPolicy(t, "MutatingPolicy", "adhar-workflow-provenance")
	if got := celVariable(prov, "console"); got != "request.userInfo.username == 'system:serviceaccount:adhar-system:"+sa+"'" {
		t.Errorf("adhar-workflow-provenance must single out %s to name the person it acts for: %s", sa, got)
	}
	if sub := celVariable(prov, "submitter"); !strings.HasPrefix(strings.TrimSpace(sub), "variables.console &&") || !strings.HasSuffix(strings.TrimSpace(sub), ": request.userInfo.username") {
		t.Errorf("adhar-workflow-provenance must keep a written submitter only for %s and stamp everyone else's own identity: %s", sa, sub)
	}
	// ...and only it may change that record afterwards (policies.yaml 4b): a stamp
	// the submitter can rewrite a second later is no separation of duties.
	final := argoPolicy(t, "ValidatingPolicy", "adhar-workflow-provenance-is-final")
	if ops := mustJSON(dig(celResourceRule(final, "workflows"), "operations")); ops != `["UPDATE"]` {
		t.Errorf("adhar-workflow-provenance-is-final does not check updates: %s", ops)
	}
	check := argoStr(celValidation(t, final, "records who submitted it")["expression"])
	for _, frag := range []string{`annotations[?'adhar.io/submitted-by']`, `labels[?'adhar.io/submitter']`} {
		if strings.Count(check, frag) != 2 || !strings.Contains(check, "variables.old.metadata.?"+strings.SplitN(frag, "[", 2)[0]) {
			t.Errorf("adhar-workflow-provenance-is-final no longer refuses a change to %s: %s", frag, check)
		}
	}
	if got := celVariable(final, "old"); got != "oldObject" {
		t.Errorf("adhar-workflow-provenance-is-final must compare against oldObject (variable old), got %q", got)
	}
	for name, pol := range map[string]map[string]any{"adhar-workflow-provenance": prov, "adhar-workflow-provenance-is-final": final} {
		if u := celUsernames(pol); len(u) != 1 || u[0] != "system:serviceaccount:adhar-system:"+sa || strings.Contains(mustJSON(pol["spec"]), "groups") {
			t.Errorf("%s trusts more than %s to name a run's submitter: %v", name, sa, u)
		}
	}
}

// The two callers W1 gives argo-server must both reach it (design 0026 §4.4,
// §9): the console BFF in-cluster from adhar-system, and `adhar workflow`
// through the API server's service proxy — a connection that comes FROM the
// API server, which on a managed control plane (EKS, AKS, GKE) is outside the
// cluster and is named only by Cilium's `kube-apiserver` entity. Without it the
// CLI's retry/approve/archive work on Kind and kubeadm clusters and time out on
// every managed one.
func TestArgoServerAdmitsTheConsoleAndTheAPIServerProxy(t *testing.T) {
	docs := argoDocs(t, "manifests/platform/networkpolicy.yaml")
	cnp := argoFind(docs, "CiliumNetworkPolicy", "argo-workflows-server")
	if cnp == nil {
		t.Fatal("no CiliumNetworkPolicy argo-workflows-server")
	}
	var entities []string
	fromSystem := false
	for _, raw := range toSlice(dig(cnp, "spec", "ingress")) {
		rule, _ := raw.(map[string]any)
		ports := fmt.Sprint(rule["toPorts"])
		if !strings.Contains(ports, "2746") {
			continue
		}
		for _, e := range toSlice(rule["fromEntities"]) {
			entities = append(entities, fmt.Sprint(e))
		}
		for _, ep := range toSlice(rule["fromEndpoints"]) {
			if fmt.Sprint(dig(ep.(map[string]any), "matchLabels", "k8s:io.kubernetes.pod.namespace")) == "adhar-system" {
				fromSystem = true
			}
		}
	}
	have := strings.Join(entities, ",")
	for _, want := range []string{"kube-apiserver", "host", "remote-node", "ingress"} {
		if !strings.Contains(","+have+",", ","+want+",") {
			t.Errorf("argo-server's 2746 does not admit the %q entity (has %s)", want, have)
		}
	}
	if !fromSystem {
		t.Error("argo-server's 2746 does not admit adhar-system pods: the console BFF (ARGO_SERVER_URL) is refused")
	}
}
