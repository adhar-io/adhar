package adharplatform

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// Tenant organisations build on the shared CI.
//
// Until 2026-12-18 el-app-ci took pushes of the organisation `adhar` only, and
// app-ci cloned adhar/<repo> and pushed library/<repo>, so every other
// organisation's push built nothing. Each Organisation now composes a Trigger for
// its own pushes, and the Pipeline takes the owner and the Harbor project as
// params. The build, test and e2e tasks run the repository's own scripts, so
// these tests also pin what a tenant's scripts find beside them.

const tenantsManifest = supplyChain + "78-app-ci-tenants.yaml"

var tektonTriggersCRD = map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
	"metadata": map[string]any{"name": "triggers.triggers.tekton.dev"}}

func renderOrganisationOnCI(t *testing.T, org string) []map[string]any {
	t.Helper()
	return renderOrganisationWith(t, org, map[string][]map[string]any{"tektonTriggersCRD": {tektonTriggersCRD}})
}

func tenantTrigger(t *testing.T, org string) map[string]any {
	t.Helper()
	tr := manifestsOfKind(renderOrganisationOnCI(t, org), "Trigger")
	if len(tr) != 1 {
		t.Fatalf("Organisation %s composes %d app-ci Triggers, want 1", org, len(tr))
	}
	return tr[0]
}

// tenantPushFilter is the CEL filter of the Trigger an organisation composes.
func tenantPushFilter(t *testing.T, org string) string {
	t.Helper()
	return fmt.Sprint(sgDig(tenantTrigger(t, org), "spec", "interceptors", 0, "params", 0, "value"))
}

func pushOf(org, repo string) map[string]any {
	return map[string]any{"ref": "refs/heads/main", "after": strings.Repeat("ab", 20),
		"repository":  map[string]any{"name": repo, "owner": map[string]any{"login": org}},
		"head_commit": map[string]any{"message": "feat: x"}}
}

func TestATenantTriggerTakesOnlyItsOwnPushes(t *testing.T) {
	acme, globex := tenantPushFilter(t, "acme"), tenantPushFilter(t, "globex")
	platform := listenerFilter(t, appCIManifest, "app-ci", "app-push")
	for _, c := range []struct {
		org, repo              string
		acme, globex, platform bool
	}{
		{"acme", "orders", true, false, false},
		{"globex", "orders", false, true, false}, // the same name in two organisations
		{"adhar", "orders", false, false, true},
		{"acme-corp", "orders", false, false, false}, // a longer name
		{"a.user", "orders", false, false, false},    // a personal repository with a webhook
		{"acme", "templates", true, false, false},    // a platform repository's name, not the platform's repository
	} {
		got := [3]bool{celAccepts(t, acme, pushOf(c.org, c.repo)), celAccepts(t, globex, pushOf(c.org, c.repo)), celAccepts(t, platform, pushOf(c.org, c.repo))}
		if want := [3]bool{c.acme, c.globex, c.platform}; got != want {
			t.Errorf("push to %s/%s: acme, globex, platform triggers take it %v, want %v", c.org, c.repo, got, want)
		}
	}
	// Beyond the owner it is app-push's filter: whatever app-push refuses for its
	// shape, branch or marker, this refuses too.
	squash := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	want := squash(platform)
	i, j := strings.Index(want, "!(body.repository.name in ["), strings.Index(want, "(!has(body.head_commit)")
	want = strings.Replace(want[:i]+want[j:], "== 'adhar'", "== 'acme'", 1)
	if got := squash(acme); got != want {
		t.Errorf("the tenant filter is\n  %s\nand app-push's, for that owner and without the platform's exclusions,\n  %s", got, want)
	}
}

// The organisation reaches the Pipeline from the platform's object, and the
// listener finds the Trigger.
func TestTheListenerBuildsEveryOrganisationThePlatformComposed(t *testing.T) {
	tr := tenantTrigger(t, "acme")
	el := findDoc(t, docsOf(t, appCIManifest), "EventListener", "app-ci")
	for k, v := range sgDig(el, "spec", "labelSelector", "matchLabels").(map[string]any) {
		if sgDig(tr, "metadata", "labels", k) != v {
			t.Errorf("el-app-ci selects Triggers with %s=%v; the composed one has %v", k, v, sgDig(tr, "metadata", "labels", k))
		}
	}
	if sgDig(tr, "metadata", "namespace") != "adhar-system" {
		t.Error("the listener reads Triggers in its own namespace")
	}
	literal := ""
	for _, raw := range sgList(sgDig(tr, "spec", "bindings")) {
		if b := raw.(map[string]any); b["name"] == "organisation" {
			literal = fmt.Sprint(b["value"])
		}
	}
	if literal != "acme" {
		t.Errorf("binding organisation = %q; it must be the literal name, never a field of the payload", literal)
	}
	// The Gitea owner is bound as a literal too: an organisation's own repositories
	// live under its name, a project's under the project's Gitea organisation.
	owner := ""
	for _, raw := range sgList(sgDig(tr, "spec", "bindings")) {
		if b := raw.(map[string]any); b["name"] == "repo-owner" {
			owner = fmt.Sprint(b["value"])
		}
	}
	if owner != "acme" {
		t.Errorf("binding repo-owner = %q; the run would clone from another owner's repositories", owner)
	}
	tt := findDoc(t, docsOf(t, tenantsManifest), "TriggerTemplate", fmt.Sprint(sgDig(tr, "spec", "template", "ref")))
	params := map[string]bool{}
	for _, raw := range sgList(sgDig(tt, "spec", "params")) {
		params[fmt.Sprint(raw.(map[string]any)["name"])] = true
	}
	for _, want := range []string{"repo-name", "revision", "organisation", "repo-owner"} {
		if !params[want] {
			t.Errorf("TriggerTemplate params %v lack %s, which the Trigger binds", sgDig(tt, "spec", "params"), want)
		}
	}
	if len(params) != 4 {
		t.Errorf("TriggerTemplate params %v; the Trigger binds repo-name, revision, organisation and repo-owner", sgDig(tt, "spec", "params"))
	}

	// No Tekton Triggers, or the platform's own organisation: no Trigger.
	if tr := manifestsOfKind(renderOrganisationWith(t, "acme", nil), "Trigger"); len(tr) != 0 {
		t.Error("an Organisation composes a Trigger on a cluster without Tekton Triggers; it could never become Ready")
	}
	if tr := manifestsOfKind(renderOrganisationOnCI(t, "adhar"), "Trigger"); len(tr) != 0 {
		t.Error("the platform organisation composes a Trigger beside app-push: every push would build twice")
	}
	// Tekton labels the run with the Trigger's name.
	long := strings.Repeat("a", 60)
	if n := fmt.Sprint(sgDig(tenantTrigger(t, long), "metadata", "name")); len(n) > 63 {
		t.Errorf("Trigger name %s is %d characters; a label value holds 63", n, len(n))
	}
	// Crossplane's provider may write it.
	grants, _ := providerComposeRole(t)
	for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
		ok := false
		for _, g := range grants {
			ok = ok || g.allows("triggers.tekton.dev", "triggers", verb)
		}
		if !ok {
			t.Errorf("provider-kubernetes may not %s triggers.tekton.dev/triggers; every Organisation would stay unready", verb)
		}
	}
}

func TestAnOrganisationCannotTakeThePlatformsHarborProject(t *testing.T) {
	_, err := tryRenderGoTemplate(t, tenancyRequest("Organisation", "library", map[string]any{"name": "library"}),
		"compositions", "organisation", "local.yaml")
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("an organisation called library renders (%v); its robot could push the platform's images", err)
	}
}

func tenantRunSpec(t *testing.T) map[string]any {
	t.Helper()
	return sgDig(findDoc(t, docsOf(t, tenantsManifest), "TriggerTemplate", "run-app-ci-tenant"), "spec", "resourcetemplates", 0, "spec").(map[string]any)
}

// The tasks that run a repository's own scripts.
var codeTasks = []string{"build", "test", "e2e"}

func TestATenantsCodeRunsWithoutThePlatformsCredentials(t *testing.T) {
	spec := tenantRunSpec(t)
	if sa := sgDig(spec, "taskRunTemplate", "serviceAccountName"); sa != "app-ci-tenant" {
		t.Errorf("a tenant run defaults to %v; adhar-pipeline may read the platform's signing key", sa)
	}
	sa := map[string]string{}
	for _, raw := range sgList(spec["taskRunSpecs"]) {
		s := raw.(map[string]any)
		sa[fmt.Sprint(s["pipelineTaskName"])] = fmt.Sprint(s["serviceAccountName"])
	}
	want := map[string]string{"scan-policy": "adhar-scan-gate", "scan-gate": "adhar-scan-gate", "scan-report": "adhar-scan-gate",
		"test":        "app-ci-org-$(tt.params.organisation)",
		"scan-attest": "adhar-pipeline", "sign": "adhar-pipeline", "attest": "adhar-pipeline", "verify": "adhar-pipeline"}
	if !reflect.DeepEqual(sa, want) {
		t.Errorf("identities %v, want exactly %v", sa, want)
	}
	pipeline := findDoc(t, docsOf(t, appCIManifest), "Pipeline", "app-ci")
	tasks := pipelineTasks(t, pipeline, "tasks")
	for n := range want {
		if tasks[n] == nil && pipelineTasks(t, pipeline, "finally")[n] == nil {
			t.Errorf("the template names task %s, which the Pipeline does not have: Tekton refuses the run", n)
		}
	}

	// app-ci-tenant holds nothing at all; `test` runs as its organisation's own
	// account, bound by the Organisation (tenant_ci_sandbox_test.go).
	var bound []string
	dir := "../../stack/packages/" + supplyChain
	files, _ := filepath.Glob(dir + "*.yaml")
	for _, f := range files {
		for _, d := range docsOf(t, supplyChain+filepath.Base(f)) {
			if d["kind"] != "RoleBinding" && d["kind"] != "ClusterRoleBinding" {
				continue
			}
			for _, s := range sgList(d["subjects"]) {
				if sgDig(s, "name") == "app-ci-tenant" {
					bound = append(bound, fmt.Sprintf("%v %v/%v", d["kind"], sgDig(d, "metadata", "namespace"), sgDig(d, "roleRef", "name")))
				}
			}
		}
	}
	if len(bound) != 0 {
		t.Errorf("app-ci-tenant is bound to %v; a test suite holds its token", bound)
	}

	// The Secrets a code task mounts: parameterised, and pointed elsewhere.
	params := map[string]string{}
	for _, raw := range sgList(spec["params"]) {
		p := raw.(map[string]any)
		params[fmt.Sprint(p["name"])] = fmt.Sprint(p["value"])
	}
	if params["registry-secret"] != "app-ci-$(tt.params.organisation)-registry" || params["nexus-account-secret"] != "app-ci-$(tt.params.organisation)-nexus" || params["nexus-client-secret"] != "app-ci-$(tt.params.organisation)-nexus" {
		t.Errorf("a tenant build mounts %q, %q and %q", params["registry-secret"], params["nexus-account-secret"], params["nexus-client-secret"])
	}
	if params["organisation"] != "$(tt.params.organisation)" || params["image-project"] != "$(tt.params.organisation)" {
		t.Errorf("organisation %q, image-project %q; both are the organisation", params["organisation"], params["image-project"])
	}
	build := taskParams(tasks["build"])
	if build["registry-secret"] != "$(params.registry-secret)" || build["nexus-account-secret"] != "$(params.nexus-account-secret)" {
		t.Error("the Pipeline does not hand the build its credentials' names; it would mount the platform's")
	}
	for _, f := range []struct{ file, task string }{{"60-build-pipelines.yaml", "buildpacks-build"}, {"72-app-ci-stages.yaml", "test-auto"}, {"72-app-ci-stages.yaml", "e2e-playwright"}} {
		b, _ := json.Marshal(findDoc(t, docsOf(t, supplyChain+f.file), "Task", f.task)["spec"])
		for _, secret := range []string{`"secretName":"harbor-dockercfg"`, `"name":"cosign-key"`, `"name":"gitea-ci-creds"`, `"name":"harbor-core"`} {
			if strings.Contains(string(b), secret) {
				t.Errorf("Task %s names %s outright; a tenant's scripts run beside it", f.task, secret)
			}
		}
		for _, key := range []string{"username", "password"} {
			if strings.Contains(string(b), `"secretKeyRef":{"key":"`+key+`","name":"nexus-credentials"`) {
				t.Errorf("Task %s reads the platform's Nexus %s outright", f.task, key)
			}
		}
	}

	// They run beside the scans, whose findings sit in the shared checkout.
	for _, name := range []string{"test-auto", "e2e-playwright"} {
		if sgDig(findDoc(t, docsOf(t, supplyChain+"72-app-ci-stages.yaml"), "Task", name), "spec", "workspaces", 0, "readOnly") != true {
			t.Errorf("Task %s may write the shared checkout: a test could rewrite the findings scan-gate judges", name)
		}
	}
}

func TestATenantsCodeReachesNoOtherPartOfThePlatform(t *testing.T) {
	p := findDoc(t, docsOf(t, tenantsManifest), "CiliumNetworkPolicy", "app-ci-tenant-code")
	labels := sgDig(findDoc(t, docsOf(t, tenantsManifest), "TriggerTemplate", "run-app-ci-tenant"), "spec", "resourcetemplates", 0, "metadata", "labels").(map[string]any)
	for k, v := range sgDig(p, "spec", "endpointSelector", "matchLabels").(map[string]any) {
		if labels[k] != v {
			t.Errorf("the policy selects %s=%v, which a tenant run's pods do not carry (%v)", k, v, labels[k])
		}
	}
	if got := strList(sgDig(p, "spec", "endpointSelector", "matchExpressions", 0, "values")); !reflect.DeepEqual(got, codeTasks) {
		t.Errorf("the policy covers %v; %v run the repository's scripts", got, codeTasks)
	}
	var to []string
	for _, raw := range sgList(sgDig(p, "spec", "egress")) {
		r := raw.(map[string]any)
		for _, e := range sgList(r["toEndpoints"]) {
			m := sgDig(e, "matchLabels").(map[string]any)
			ns := fmt.Sprint(m["k8s:io.kubernetes.pod.namespace"])
			if ns == "adhar-system" && (len(m) < 2 || r["toPorts"] == nil) {
				t.Errorf("the policy opens %v in adhar-system without naming the service and its port", m)
			}
			to = append(to, ns)
		}
		for _, e := range strList(r["toEntities"]) {
			to = append(to, e)
		}
		for _, c := range sgList(r["toCIDRSet"]) {
			to = append(to, fmt.Sprint(sgDig(c, "cidr")))
			if !sgHas(strList(sgDig(c, "except")), "169.254.0.0/16") {
				t.Error("the cloud metadata address is reachable: it serves the node's credentials")
			}
		}
	}
	sort.Strings(to)
	if want := []string{"0.0.0.0/0", "adhar-system", "adhar-system", "kube-system"}; !reflect.DeepEqual(to, want) {
		t.Errorf("egress to %v, want %v", to, want)
	}
}

// One owner and one Harbor project, everywhere the Pipeline names either.
func TestThePipelineNamesTheOwnerAndTheProjectByParamOnly(t *testing.T) {
	docs := docsOf(t, appCIManifest)
	p := findDoc(t, docs, "Pipeline", "app-ci")
	b, _ := json.Marshal(sgDig(p, "spec", "tasks"))
	f, _ := json.Marshal(sgDig(p, "spec", "finally"))
	all := string(b) + string(f)
	for _, fixed := range []string{"local/library/", ":3000/adhar/"} {
		if strings.Contains(all, fixed) {
			t.Errorf("the Pipeline still names %q: a tenant's build would read or overwrite the platform's", fixed)
		}
	}
	defaults := map[string]string{}
	for _, raw := range sgList(sgDig(p, "spec", "params")) {
		d := raw.(map[string]any)
		defaults[fmt.Sprint(d["name"])] = fmt.Sprint(d["default"])
	}
	for k, v := range map[string]string{"organisation": "adhar", "image-project": "library", "registry-secret": "harbor-dockercfg", "nexus-account-secret": "nexus-credentials"} {
		if defaults[k] != v {
			t.Errorf("param %s defaults to %q; the platform's own runs rely on %q", k, defaults[k], v)
		}
	}
	deploy := taskParams(pipelineTasks(t, p, "tasks")["deploy"])
	if deploy["organisation"] != "$(params.organisation)" || deploy["image-project"] != "$(params.image-project)" {
		t.Error("the writeback is not told whose repository it writes to")
	}
	wb := stepScript(t, findDoc(t, docs, "Task", "gitops-writeback"), "writeback")
	if strings.Contains(wb, ":3000/adhar/") || strings.Contains(wb, "local/library") {
		t.Error("the writeback addresses the platform's repository or image whatever the organisation")
	}
}

// An application name is unique on the platform, a repository name only in its
// organisation: globex/orders must not be judged by the waivers of acme's
// application `orders`.
func TestTheScanPolicyOfAnotherOrganisationDoesNotApply(t *testing.T) {
	script := stepScript(t, findDoc(t, docsOf(t, supplyChain+"74-scan-governance.yaml"), "Task", "scan-policy"), "resolve")
	i, j := strings.Index(script, "get() {"), strings.Index(script, "# project value, else global value")
	if i < 0 || j < i {
		t.Fatal("the resolve step no longer has the part this test runs")
	}
	dir := t.TempDir()
	stub := "#!/bin/bash\ncase \"$*\" in\n" +
		"*applications.platform.adhar.io\\ orders*) printf shop ;;\n" +
		"*projects.platform.adhar.io\\ shop*organisation*) printf acme ;;\n" +
		"*projects.platform.adhar.io\\ shop*) printf shop ;;\n" +
		"*configmap*) echo '{\"data\":{\"from\":\"'\"$4\"'\"}}' ;;\n" +
		"*) echo 'Error: NotFound' >&2; exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ org, app, want string }{
		{"acme", "orders", "shop|shop"},
		{"globex", "orders", "|"},
		{"globex", "unregistered", "|"},
		{"adhar", "unregistered", "adhar|adhar"},
	} {
		cmd := exec.Command("bash", "-c", "set -uo pipefail\nAPP="+c.app+"\n"+script[i:j]+"\nprintf 'RESULT %s|%s|%s\\n' \"$PROJECT\" \"$NS\" \"$PW\"")
		cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "PARAM_ORGANISATION=" + c.org}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s/%s: %v\n%s", c.org, c.app, err, out)
		}
		_, got, _ := strings.Cut(string(out), "RESULT ")
		if !strings.HasPrefix(got, c.want+"|") {
			t.Errorf("%s/%s resolves project|namespace|waivers %q, want %s", c.org, c.app, strings.TrimSpace(got), c.want)
		}
		if c.want == "|" && strings.TrimSpace(got) != "||{}" {
			t.Errorf("%s/%s is judged with project waivers %q", c.org, c.app, got)
		}
	}
}

// The setup Job's build robot: push to the organisation's own project and
// nowhere else, kept while it works, and a Secret the build can log in with.
func TestAnOrganisationsBuildRobotPushesToItsOwnProjectOnly(t *testing.T) {
	var script string
	for _, j := range manifestsOfKind(renderOrganisationOnCI(t, "acme"), "Job") {
		for _, raw := range sgList(sgDig(j, "spec", "template", "spec", "containers")) {
			if sgDig(raw, "name") == "setup" {
				script = fmt.Sprint(sgDig(raw, "args", 0))
			}
		}
	}
	i, j := strings.Index(script, "# ── Harbor: the robot this organisation's builds push with"), strings.Index(script, "# ── RabbitMQ: the organisation's virtual host")
	if i < 0 || j < i {
		t.Fatal("the setup Job mints no build robot")
	}
	run := func(org, existing string) (string, string) {
		dir := t.TempDir()
		stubs := map[string]string{
			// A robot that exists answers 200 to its own login.
			"curl": "#!/bin/bash\nprintf '%s\\n' \"$*\" >> " + dir + "/curl.log\nout=/dev/null\nargs=(\"$@\"); for k in \"${!args[@]}\"; do [ \"${args[$k]}\" = -o ] && out=\"${args[$((k+1))]}\"; done\n" +
				"case \"$*\" in\n*-X\\ POST*/robots*) echo '{\"name\":\"robot$ci-acme\",\"secret\":\"Aa1p\\\"w\"}' > \"$out\"; printf 201 ;;\n" +
				"*robots\\?q=*) echo '[]' > \"$out\"; printf 200 ;;\n*repositories*) printf 200 ;;\n*) printf 500 ;;\nesac\n",
			"kubectl": "#!/bin/bash\ncase \"$*\" in\n*get\\ secret*) printf '%s' '" + existing + "' ;;\n*apply*) cat > " + dir + "/applied.json ;;\nesac\n",
		}
		for n, s := range stubs {
			if err := os.WriteFile(filepath.Join(dir, n), []byte(s), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		pre := "set -eu\nCA=/ca; HARBOR=https://h/api/v2.0; HARBOR_PASSWORD=x\n" +
			"status() { curl -s -o /tmp/out -w \"%{http_code}\" \"$@\"; }\nhadmin() { status -u \"admin:$HARBOR_PASSWORD\" \"$@\"; }\nrnd() { printf minted; }\n"
		body := strings.ReplaceAll(pre+script[i:j], "/tmp/", dir+"/")
		cmd := exec.Command("bash", "-c", body)
		cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "ORG=" + org, "CI_ROBOT=ci-" + org, "CI_SECRET=app-ci-" + org + "-registry"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the build robot step fails: %v\n%s", err, out)
		}
		applied, _ := os.ReadFile(filepath.Join(dir, "applied.json"))
		log, _ := os.ReadFile(filepath.Join(dir, "curl.log"))
		return string(applied), string(log)
	}

	applied, log := run("acme", "")
	var secret struct {
		Type       string
		Metadata   struct{ Name, Namespace string }
		StringData map[string]string
	}
	if err := json.Unmarshal([]byte(applied), &secret); err != nil {
		t.Fatalf("the applied Secret is not JSON: %v\n%s", err, applied)
	}
	if secret.Type != "kubernetes.io/dockerconfigjson" || secret.Metadata.Name != "app-ci-acme-registry" || secret.Metadata.Namespace != "adhar-system" {
		t.Errorf("Secret %+v; the tenant run mounts adhar-system/app-ci-acme-registry", secret.Metadata)
	}
	var cfg struct {
		Auths map[string]struct{ Username, Password, Auth string } `json:"auths"`
	}
	if err := json.Unmarshal([]byte(secret.StringData[".dockerconfigjson"]), &cfg); err != nil {
		t.Fatal(err)
	}
	a := cfg.Auths["harbor-core.adhar-system.svc.cluster.local"]
	if a.Username != "robot$ci-acme" || a.Password != `Aa1p"w` || a.Auth != base64.StdEncoding.EncodeToString([]byte(`robot$ci-acme:Aa1p"w`)) {
		t.Errorf("the Secret does not log the robot in: %+v", a)
	}
	_, body, _ := strings.Cut(log, " -d ")
	body, _, _ = strings.Cut(body, "\n")
	var robot struct {
		Name        string
		Permissions []struct {
			Kind, Namespace string
			Access          []struct{ Resource, Action string }
		}
	}
	if err := json.Unmarshal([]byte(body), &robot); err != nil {
		t.Fatalf("the robot request is not JSON: %v\n%s", err, log)
	}
	if robot.Name != "ci-acme" || len(robot.Permissions) != 1 || robot.Permissions[0].Namespace != "acme" || robot.Permissions[0].Kind != "project" {
		t.Errorf("robot %+v; it may reach project acme and no other", robot)
	}

	// A working robot is kept: a new password would break the builds running now.
	if applied, log := run("acme", base64.StdEncoding.EncodeToString([]byte(secret.StringData[".dockerconfigjson"]))); applied != "" || strings.Contains(log, "POST") {
		t.Errorf("a working robot was replaced:\n%s\n%s", applied, log)
	}
	if applied, log := run("adhar", ""); applied != "" || log != "" {
		t.Error("the platform organisation got a build robot; it builds with the platform's login")
	}
}

// A Trigger nothing delivers to builds nothing. The organisation's webhook came
// from a Repository alone, so on the live platform (2026-12-18) organisation
// `anvita`, which had a project and no Application yet, had none at all.
func TestAnOrganisationsPushesReachTheListener(t *testing.T) {
	setup := func(objs []map[string]any) (string, map[string]string) {
		for _, j := range manifestsOfKind(objs, "Job") {
			for _, raw := range sgList(sgDig(j, "spec", "template", "spec", "containers")) {
				if sgDig(raw, "name") != "setup" {
					continue
				}
				env := map[string]string{}
				for _, e := range sgList(sgDig(raw, "env")) {
					env[fmt.Sprint(sgDig(e, "name"))] = fmt.Sprint(sgDig(e, "value"))
				}
				return fmt.Sprint(sgDig(raw, "args", 0)), env
			}
		}
		t.Fatal("the Organisation composes no setup Job")
		return "", nil
	}
	script, env := setup(renderOrganisationOnCI(t, "acme"))
	i := strings.Index(script, "# ── the webhook that starts app-ci on a push")
	if i < 0 {
		t.Fatal("the setup Job registers no app-ci webhook")
	}
	step := script[i:]
	// Up to the end of the surrounding `if [ "$GITEA_ON" = true ]`.
	end := strings.Index(step, "\nfi\n")
	if end < 0 {
		t.Fatal("cannot find the end of the webhook step")
	}
	step = step[:end+1]

	// run executes the step against a Gitea that has the given hooks.
	run := func(env map[string]string, hooks, created string) (log string, err error) {
		dir := t.TempDir()
		stub := "#!/bin/bash\nprintf '%s\\n' \"$*\" >> " + dir + "/curl.log\n" +
			"case \"$*\" in\n*-X\\ POST*) printf '{}' > " + dir + "/out; printf " + created + " ;;\n" +
			"*) printf '%s' '" + hooks + "' > " + dir + "/out; printf 200 ;;\nesac\n"
		if werr := os.WriteFile(filepath.Join(dir, "curl"), []byte(stub), 0o755); werr != nil {
			t.Fatal(werr)
		}
		cmd := exec.Command("bash", "-c", strings.ReplaceAll("set -eu\nAPI=http://g/api/v1\ngadmin() { curl \"$@\"; }\n"+step, "/tmp/", dir+"/"))
		cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "ORG=acme",
			"CI_ON=" + env["CI_ON"], "CI_LISTENER=" + env["CI_LISTENER"], "HOOK_PAYLOAD=" + env["HOOK_PAYLOAD"]}
		_, err = cmd.CombinedOutput()
		b, _ := os.ReadFile(filepath.Join(dir, "curl.log"))
		return string(b), err
	}

	log, err := run(env, "[]", "201")
	if err != nil || !strings.Contains(log, "-X POST http://g/api/v1/orgs/acme/hooks") {
		t.Fatalf("an organisation without the webhook did not get it (%v):\n%s", err, log)
	}
	_, body, _ := strings.Cut(log, " -d ")
	var hook struct {
		Type   string
		Active bool
		Events []string
		Config map[string]string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &hook); err != nil {
		t.Fatalf("the webhook payload is not JSON: %v\n%s", err, body)
	}
	if !hook.Active || hook.Type != "gitea" || hook.Config["content_type"] != "json" ||
		hook.Config["url"] != "http://el-app-ci.adhar-system.svc.cluster.local:8080" || !reflect.DeepEqual(hook.Events, []string{"push", "pull_request"}) {
		t.Errorf("webhook %+v does not deliver pushes to el-app-ci", hook)
	}
	// A second hook would build every push twice.
	if log, err := run(env, `[{"config":{"url":"http://el-app-ci.adhar-system.svc.cluster.local:8080"}}]`, "201"); err != nil || strings.Contains(log, "POST") {
		t.Errorf("the webhook was registered again (%v):\n%s", err, log)
	}
	if _, err := run(env, "[]", "500"); err == nil {
		t.Error("a refused webhook passes: the organisation would read Ready and never build")
	}

	// Without Tekton nothing listens, and `adhar` has its own webhook Job.
	for name, objs := range map[string][]map[string]any{"no Tekton": renderOrganisationWith(t, "acme", nil), "adhar": renderOrganisationOnCI(t, "adhar")} {
		_, off := setup(objs)
		if log, err := run(off, "[]", "201"); err != nil || log != "" {
			t.Errorf("%s: the setup Job touches webhooks (%v):\n%s", name, err, log)
		}
	}
	// Tekton arriving later has to run the Job again: its name is its declaration.
	jobName := func(objs []map[string]any) string {
		return fmt.Sprint(sgDig(manifestsOfKind(objs, "Job")[0], "metadata", "name"))
	}
	if jobName(renderOrganisationOnCI(t, "acme")) == jobName(renderOrganisationWith(t, "acme", nil)) {
		t.Error("the setup Job keeps its name when Tekton is installed later, so the webhook is never registered")
	}
}

func TestAProjectsImagesDefaultToWhereItsOrganisationsCIPublishes(t *testing.T) {
	const harbor = "harbor-core.adhar-system.svc.cluster.local/"
	for _, c := range []struct{ org, set, want string }{
		{"acme", "", harbor + "acme"},
		{"adhar", "", harbor + "library"},
		// What the XRD's old default stored in every Project created before
		// 2026-12-18: kept, Kargo would watch a registry no tenant build reaches.
		{"acme", harbor + "library", harbor + "acme"},
		{"adhar", harbor + "library", harbor + "library"},
		{"acme", "ghcr.io/acme", "ghcr.io/acme"}, // said so: kept
	} {
		params := map[string]any{"name": "shop", "organisation": c.org, "team": "web"}
		if c.set != "" {
			params["imageRegistry"] = c.set
		}
		got := ""
		for _, d := range renderGoTemplate(t, tenancyRequest("Project", "shop", params), "compositions", "project", "local.yaml") {
			if d["kind"] == "Project" && dig(d, "status", "imageRegistry") != nil {
				got = toString(dig(d, "status", "imageRegistry"))
			}
		}
		if got != c.want {
			t.Errorf("project of %s with imageRegistry %q publishes %q, want %q", c.org, c.set, got, c.want)
		}
	}
	if strings.Contains(readConfigurationFile(t, "xrd", "project.xrd.yaml"), "default: harbor-core.adhar-system.svc.cluster.local/library") {
		t.Error("the XRD defaults imageRegistry to the platform's project, so the composition never sees it unset")
	}
	// The organisation's Harbor project stays private; another one has no login.
	for registry, public := range map[string]bool{harbor + "acme": false, harbor + "library": true, harbor + "team-payments": true} {
		repo, _ := renderAppRepository(t, "argocd-multienv.yaml", "https://gitea.example.io/acme/shopfront.git", "", registry)
		if got := dig(repo, "spec", "parameters", "container", "public"); got != public {
			t.Errorf("Harbor project of %s created public=%v, want %v", registry, got, public)
		}
	}
}

// ── the catch-up, for tenants ──

func TestAppCICatchupRefiresATenantsLostPush(t *testing.T) {
	in := func(org, name string) catchupRepo {
		r := lost(name, 20*time.Minute)
		r.org = org
		r.sha = shaOf(org + "/" + name)
		return r
	}
	ours, theirs, personal := in("adhar", "orders"), in("acme", "orders"), in("globex", "orders")
	world := func() *catchupWorld {
		return &catchupWorld{orgs: []string{"acme", "globex", "adhar"},
			hooks:   map[string][]catchupHook{"adhar": {appHook()}, "acme": {appHook()}, "globex": {appHook()}},
			repos:   []catchupRepo{ours, theirs, personal},
			tenants: []string{"acme"}}
	}
	// globex has a hook but no Trigger: the listener would drop it.
	wantFired(t, newCatchupEnv(t, world()).run(0, "MAX_PER_RUN=10"), theirs, ours)

	// A run of the same repository name in another organisation is not this one's.
	w := world()
	theirs.sha = ours.sha
	w.repos = []catchupRepo{ours, theirs}
	w.runs = []obj{appCIRun("orders", ours.sha, "Succeeded", map[string]string{"adhar.io/organisation": "acme"})}
	r := newCatchupEnv(t, w).run(0, "MAX_PER_RUN=10")
	if len(r.posts) != 1 || sgDig(r.posts[0].payload(t), "repository", "owner", "login") != "adhar" {
		t.Errorf("acme's run of orders must not hide adhar's lost push:\n%s", r.out)
	}

	// Its pull requests are built only when it has a pull-request Trigger.
	w = world()
	pr := built("web", previewPR(3, "feature/x", 20*time.Minute))
	pr.org = "acme"
	w.repos = []catchupRepo{pr}
	wantFired(t, newCatchupEnv(t, w).run(0))
	w.previewing = []string{"acme"}
	if r := newCatchupEnv(t, w).run(0); len(r.posts) != 1 || r.posts[0].sha(t) != pr.prs[0].sha ||
		sgDig(r.posts[0].payload(t), "repository", "owner", "login") != "acme" {
		t.Errorf("acme's lost preview build was not re-fired:\n%s", r.out)
	}

	// Which organisations build is never guessed.
	if r := newCatchupEnv(t, world()).run(0, "STUB_FAIL=get triggers"); r.ok || len(r.posts) != 0 {
		t.Errorf("fired %d re-fires without knowing the tenant Triggers", len(r.posts))
	}
}
