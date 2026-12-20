package adharplatform

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

// A repository's Testcontainers run as pods (kubedock), and the test suite holds
// the token that starts them. Until 2026-12-19 every tenant organisation's suites
// shared one namespace and one ServiceAccount, so any of them could list, exec into
// and delete another's test database. Each Organisation now composes a sandbox of
// its own (compositions/organisation/local.yaml).

// composedIn returns the one manifest of a kind and name that the docs compose.
func composedIn(t *testing.T, docs []map[string]any, kind, name string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, m := range manifestsOfKind(docs, kind) {
		if sgDig(m, "metadata", "name") == name {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d composed %s %s, want 1", len(found), kind, name)
	}
	return found[0]
}

func asJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnOrganisationsSandboxIsBoxedInLikeThePlatforms(t *testing.T) {
	docs := renderOrganisationOnCI(t, "acme")
	platform := docsOf(t, supplyChain+"74-testcontainers-sandbox.yaml")
	const sandbox = "adhar-ci-sandbox-acme"

	ns, pns := composedIn(t, docs, "Namespace", sandbox), findDoc(t, platform, "Namespace", "adhar-ci-sandbox")
	for _, n := range []map[string]any{ns, pns} {
		if sgDig(n, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "baseline" {
			t.Errorf("%v admits privileged and hostPath pods, and a test suite may create pods there", sgDig(n, "metadata", "name"))
		}
		if sgDig(n, "metadata", "labels", "adhar.io/plane") != "ci" {
			t.Errorf("%v is labelled plane %v; `workload` would hand it an environment's stores", sgDig(n, "metadata", "name"), sgDig(n, "metadata", "labels", "adhar.io/plane"))
		}
	}
	if sgDig(ns, "metadata", "labels", "adhar.io/organisation") != "acme" {
		t.Error("the sandbox does not say whose it is, so the next render refuses it as somebody else's")
	}

	limits := composedIn(t, docs, "LimitRange", "testcontainers-defaults")
	if !reflect.DeepEqual(asJSON(t, limits["spec"]), asJSON(t, findDoc(t, platform, "LimitRange", "testcontainers-defaults")["spec"])) {
		t.Error("its containers' limits are not the platform sandbox's")
	}
	quota := composedIn(t, docs, "ResourceQuota", "testcontainers")
	hard := sgDig(quota, "spec", "hard").(map[string]any)
	for k, v := range sgDig(findDoc(t, platform, "ResourceQuota", "testcontainers"), "spec", "hard").(map[string]any) {
		if hard[k] == nil {
			t.Errorf("its quota does not bound %s", k)
			continue
		}
		if q, most := resource.MustParse(fmt.Sprint(hard[k])), resource.MustParse(fmt.Sprint(v)); q.Cmp(most) > 0 {
			t.Errorf("its quota allows %s=%v, above the platform's own %v", k, hard[k], v)
		}
	}

	policy := composedIn(t, docs, "NetworkPolicy", "testcontainers-isolation")
	pp := findDoc(t, platform, "NetworkPolicy", "testcontainers-isolation")
	for _, k := range []string{"podSelector", "policyTypes", "egress"} {
		if !reflect.DeepEqual(asJSON(t, sgDig(policy, "spec", k)), asJSON(t, sgDig(pp, "spec", k))) {
			t.Errorf("%s of its network policy differs from the platform sandbox's", k)
		}
	}
	for _, m := range []map[string]any{limits, quota, policy} {
		if sgDig(m, "metadata", "namespace") != sandbox {
			t.Errorf("%v is in %v", m["kind"], sgDig(m, "metadata", "namespace"))
		}
	}
}

// Who may come in: the test pods of this organisation, by every label their pods carry.
func TestOnlyItsOwnTestPodsReachAnOrganisationsSandbox(t *testing.T) {
	podLabels := func(org, task string) map[string]any {
		tt := findDoc(t, docsOf(t, tenantsManifest), "TriggerTemplate", "run-app-ci-tenant")
		l := map[string]any{"tekton.dev/pipelineTask": task} // Tekton adds it
		for k, v := range sgDig(tt, "spec", "resourcetemplates", 0, "metadata", "labels").(map[string]any) {
			l[k] = strings.ReplaceAll(fmt.Sprint(v), "$(tt.params.organisation)", org)
		}
		return l
	}
	platformPod := map[string]any{"tekton.dev/pipelineTask": "test", "tekton.dev/pipeline": "app-ci"}
	admits := func(policy map[string]any, labels map[string]any) bool {
		for _, raw := range sgList(sgDig(policy, "spec", "ingress", 0, "from")) {
			if sgDig(raw, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "adhar-system" {
				continue // a pod of the sandbox itself
			}
			ok := true
			want, _ := sgDig(raw, "podSelector", "matchLabels").(map[string]any)
			for k, v := range want {
				ok = ok && labels[k] == v
			}
			for _, e := range sgList(sgDig(raw, "podSelector", "matchExpressions")) {
				if sgDig(e, "operator") != "NotIn" {
					t.Fatalf("this test does not know operator %v", sgDig(e, "operator"))
				}
				ok = ok && !sgHas(strList(sgDig(e, "values")), fmt.Sprint(labels[fmt.Sprint(sgDig(e, "key"))]))
			}
			if ok {
				return true
			}
		}
		return false
	}
	if n := len(sgList(sgDig(composedIn(t, renderOrganisationOnCI(t, "acme"), "NetworkPolicy", "testcontainers-isolation"), "spec", "ingress"))); n != 1 {
		t.Fatalf("%d ingress rules, want 1", n)
	}
	acme := composedIn(t, renderOrganisationOnCI(t, "acme"), "NetworkPolicy", "testcontainers-isolation")
	platform := findDoc(t, docsOf(t, supplyChain+"74-testcontainers-sandbox.yaml"), "NetworkPolicy", "testcontainers-isolation")
	for _, c := range []struct {
		what   string
		policy map[string]any
		labels map[string]any
		want   bool
	}{
		{"its own test pod", acme, podLabels("acme", "test"), true},
		{"its own build", acme, podLabels("acme", "build"), false},
		{"another organisation's test pod", acme, podLabels("globex", "test"), false},
		{"the platform's test pod", acme, platformPod, false},
		{"any other platform pod", acme, map[string]any{"app": "x"}, false},
		{"the platform's test pod, in the platform's sandbox", platform, platformPod, true},
		{"a tenant's test pod, in the platform's sandbox", platform, podLabels("acme", "test"), false},
	} {
		if got := admits(c.policy, c.labels); got != c.want {
			t.Errorf("%s: admitted=%v, want %v", c.what, got, c.want)
		}
	}

	// And where those pods may go: their own sandbox and the API server. Egress
	// rules add up, so nothing else may select a test pod with more.
	var cnp map[string]any
	for _, m := range manifestsOfKind(renderOrganisationOnCI(t, "acme"), "CiliumNetworkPolicy") {
		if sgDig(m, "metadata", "name") == "app-ci-tests-acme" {
			cnp = m
		}
	}
	if cnp == nil || sgDig(cnp, "metadata", "namespace") != "adhar-system" {
		t.Fatalf("app-ci-tests-acme is not composed in adhar-system, where the test pods run")
	}
	wantSel := map[string]any{"adhar.io/app-ci": "tenant", "adhar.io/organisation": "acme", "tekton.dev/pipelineTask": "test"}
	if got := sgDig(cnp, "spec", "endpointSelector", "matchLabels"); !reflect.DeepEqual(got, any(wantSel)) {
		t.Errorf("it selects %v, want %v", got, wantSel)
	}
	b, _ := json.Marshal(sgDig(cnp, "spec", "egress"))
	if want := `[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"adhar-ci-sandbox-acme"}}]},{"toEntities":["kube-apiserver"]}]`; string(b) != want {
		t.Errorf("egress %s, want %s", b, want)
	}
}

// The account a suite runs as, the namespace it names and the role it is bound to
// are spelled in three files.
func TestATenantsTestSuiteMayActInItsOwnSandboxOnly(t *testing.T) {
	docs := renderOrganisationOnCI(t, "acme")
	spec := tenantRunSpec(t)
	expand := func(v any) string {
		return strings.ReplaceAll(fmt.Sprint(v), "$(tt.params.organisation)", "acme")
	}
	account, sandbox := "", ""
	for _, raw := range sgList(spec["taskRunSpecs"]) {
		if sgDig(raw, "pipelineTaskName") == "test" {
			account = expand(sgDig(raw, "serviceAccountName"))
		}
	}
	for _, raw := range sgList(spec["params"]) {
		if sgDig(raw, "name") == "sandbox-namespace" {
			sandbox = expand(sgDig(raw, "value"))
		}
	}
	if sgDig(composedIn(t, docs, "ServiceAccount", account), "metadata", "namespace") != "adhar-system" {
		t.Errorf("ServiceAccount %s is not where the pipeline runs", account)
	}
	composedIn(t, docs, "Namespace", sandbox)

	// Every binding of that account, and of kubedock's role.
	bound := 0
	for _, kind := range []string{"RoleBinding", "ClusterRoleBinding"} {
		for _, rb := range manifestsOfKind(docs, kind) {
			names := false
			for _, s := range sgList(rb["subjects"]) {
				names = names || sgDig(s, "name") == account
			}
			if !names && sgDig(rb, "roleRef", "name") != "adhar-ci-kubedock" {
				continue
			}
			bound++
			got := fmt.Sprintf("%s in %v of %v %v to %v", kind, sgDig(rb, "metadata", "namespace"), sgDig(rb, "roleRef", "kind"), sgDig(rb, "roleRef", "name"), asJSON(t, rb["subjects"]))
			want := fmt.Sprintf("RoleBinding in %s of ClusterRole adhar-ci-kubedock to [map[kind:ServiceAccount name:%s namespace:adhar-system]]", sandbox, account)
			if got != want {
				t.Errorf("%s\nwant %s", got, want)
			}
		}
	}
	if bound != 1 {
		t.Errorf("%d bindings, want 1", bound)
	}
	findDoc(t, docsOf(t, supplyChain+"74-testcontainers-sandbox.yaml"), "ClusterRole", "adhar-ci-kubedock")
	if !strings.Contains(readConfigurationFile(t, "providers", "provider-runtime-rbac.yaml"), `resourceNames: ["adhar-ci-kubedock"]
    verbs: ["bind"]`) {
		t.Error("provider-kubernetes may not bind adhar-ci-kubedock: it holds no pods itself, so the RoleBinding is refused as an escalation")
	}

	// The Pipeline carries the namespace down to kubedock.
	test := pipelineTasks(t, findDoc(t, docsOf(t, appCIManifest), "Pipeline", "app-ci"), "tasks")["test"]
	if got := taskParams(test)["sandbox-namespace"]; got != "$(params.sandbox-namespace)" {
		t.Errorf("the Pipeline hands `test` sandbox-namespace=%q", got)
	}
	for _, d := range []map[string]any{
		findDoc(t, docsOf(t, appCIManifest), "Pipeline", "app-ci"),
		findDoc(t, docsOf(t, supplyChain+"72-app-ci-stages.yaml"), "Task", "test-auto"),
	} {
		found := false
		for _, p := range sgList(sgDig(d, "spec", "params")) {
			found = found || sgDig(p, "name") == "sandbox-namespace" && sgDig(p, "default") == "adhar-ci-sandbox"
		}
		if !found {
			t.Errorf("%v: a run of the platform's repositories no longer defaults to adhar-ci-sandbox", sgDig(d, "metadata", "name"))
		}
	}
}

func TestNobodyElseMayHoldASandbox(t *testing.T) {
	crd := []map[string]any{tektonTriggersCRD}
	render := func(ns ...map[string]any) error {
		_, err := tryRenderGoTemplate(t, withExtras(tenancyRequest("Organisation", "acme", map[string]any{"name": "acme"}),
			map[string][]map[string]any{"tektonTriggersCRD": crd, "sandboxNamespace": ns}), "compositions", "organisation", "local.yaml")
		return err
	}
	requireRefusal(t, "an Organisation over another's sandbox", render(nsObj("adhar-ci-sandbox-acme", orgLabel("globex"))), "adhar-ci-sandbox-acme", "globex")
	requireRefusal(t, "an Organisation over an unowned namespace", render(nsObj("adhar-ci-sandbox-acme", nil)), "adhar-ci-sandbox-acme", "no organisation")
	if err := render(nsObj("adhar-ci-sandbox-acme", orgLabel("acme"))); err != nil {
		t.Errorf("its own sandbox is refused on the second render: %v", err)
	}
	if !strings.Contains(readConfigurationFile(t, "compositions", "organisation", "local.yaml"), "sandboxNamespace:\n                apiVersion: v1\n                kind: Namespace\n                matchName: {{ $sandbox | quote }}") {
		t.Error("the composition does not ask for the namespace it checks")
	}

	_, err := tryRenderGoTemplate(t, tenancyRequest("Organisation", "adhar-ci-sandbox-acme", map[string]any{"name": "adhar-ci-sandbox-acme"}), "compositions", "organisation", "local.yaml")
	requireRefusal(t, "an Organisation", err, "reserved")
	_, err = tryRenderEnvironment(t, "adhar-system", map[string]any{"name": "adhar-ci-sandbox-dev", "organisation": "globex", "environment": "dev", "tier": "dev"}, nil)
	requireRefusal(t, "an Environment", err, "reserved")
	_, err = tryRenderGoTemplate(t, tenancyRequest("Project", "adhar-ci-sandbox", map[string]any{"name": "adhar-ci-sandbox", "organisation": "globex", "team": "web"}), "compositions", "project", "local.yaml")
	requireRefusal(t, "a Project", err, "reserved")
	_, err = renderProjectWith(t, "adhar-system", projectParams("shop", "globex", "web", map[string]any{"name": "dev", "namespace": "adhar-ci-sandbox-acme"}), nil)
	requireRefusal(t, "a Project's pinned namespace", err, "reserved")
	if !strings.Contains(readConfigurationFile(t, "compositions", "agent", "kubernetes.yaml"), `(hasPrefix "adhar-ci-sandbox" $ns)`) {
		t.Error("an AgentWorkload may name a sandbox as its namespace")
	}
}

// No app-ci, no sandbox; and the platform's own organisation has the package's.
func TestASandboxIsComposedOnlyWhereItsSuitesRun(t *testing.T) {
	for what, docs := range map[string][]map[string]any{
		"no Tekton":        renderOrganisationWith(t, "acme", nil),
		"the platform org": renderOrganisationOnCI(t, "adhar"),
	} {
		for _, kind := range []string{"Namespace", "ServiceAccount", "NetworkPolicy"} {
			for _, m := range manifestsOfKind(docs, kind) {
				if s := fmt.Sprint(m); strings.Contains(s, "adhar-ci-sandbox") || strings.Contains(s, "app-ci-org-") {
					t.Errorf("%s: composes %s %v", what, kind, sgDig(m, "metadata", "name"))
				}
			}
		}
	}
	// Names stay legal for the longest organisation name the XRD takes.
	long := strings.Repeat("a", 40)
	composedIn(t, renderOrganisationOnCI(t, long), "Namespace", "adhar-ci-sandbox-"+long)
	if n := len("adhar-ci-sandbox-" + long); n > 63 {
		t.Errorf("a namespace name of %d characters", n)
	}
}
