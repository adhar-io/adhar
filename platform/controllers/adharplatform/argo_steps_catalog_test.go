package adharplatform

// The platform step catalogue `adhar-steps` (docs/design/0026 §5.7, W2) and the
// draft lifecycle (policy #7 + the draft-expiry DeletingPolicy, §6.4). Each way
// these drift fails far from the file that drifted:
//   - an Argo expression the seed-time Go template rendered away reaches Argo
//     as "" and the step breaks in someone else's workflow;
//   - an approval whose decision has no default `reject` resumes on timeout
//     with no decision (v4.1.6 OverrideOutputParametersWithDefault refuses a
//     supplied output without a default), and one without its question /
//     approvers / forbidSelfApproval inputs is treated by the console and the
//     CLI as a TIMER, which nobody may approve;
//   - wait-healthy's command line is the CLI's (cmd/workflow/wait.go), on the
//     platform image, or the step runs logic the control plane never shipped;
//   - k6's exit 99 (a threshold) failing the step turns a measurement into an
//     outage, and a parameter spliced into the script is shell injection;
//   - a cleanup policy that matches more than drafts deletes teams' templates.
// Every guard here was mutation-tested (the behaviour reverted, the test seen
// failing, the behaviour restored).

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"adhar-io/adhar/platform/utils/files"
	"adhar-io/adhar/platform/workflows"
)

const (
	platformStepsFile  = "manifests/catalog/adhar-steps.yaml.tmpl"
	platformStepsImage = "ghcr.io/adhar-io/adhar:9.9.9-steps"
)

// platformSteps renders the catalogue file exactly as stageStack does and
// returns the ClusterWorkflowTemplate, its templates by name, and the text.
func platformSteps(t *testing.T) (map[string]any, map[string]map[string]any, string) {
	t.Helper()
	data := argoStageData()
	data.platformImage = platformStepsImage
	out, err := files.ApplyTemplate([]byte(readStackFile(t, argoPkg+"/"+platformStepsFile)), data)
	if err != nil {
		t.Fatalf("rendering %s: %v", platformStepsFile, err)
	}
	docs := parseDocs(t, platformStepsFile, string(out))
	if len(docs) != 1 {
		t.Fatalf("%s renders %d documents; it must be the one ClusterWorkflowTemplate", platformStepsFile, len(docs))
	}
	cwt := argoFind(docs, "ClusterWorkflowTemplate", "adhar-steps")
	if cwt == nil {
		t.Fatalf("%s holds no ClusterWorkflowTemplate adhar-steps", platformStepsFile)
	}
	byName := map[string]map[string]any{}
	for _, raw := range asList(dig(cwt, "spec", "templates")) {
		if m, ok := raw.(map[string]any); ok {
			byName[argoStr(m["name"])] = m
		}
	}
	return cwt, byName, string(out)
}

// platformStepNodeKinds is §4.7's adhar.io/node-kind for each W2 step: the
// designer's palette reads it.
var platformStepNodeKinds = map[string]string{
	"approval":     "approval",
	"http-check":   "http-check",
	"wait-healthy": "wait-healthy",
	"k6-load":      "k6",
	"durable-run":  "durable-run", // docs/design/0029 §7.10 (T5-2)
}

func TestPlatformStepsAreInTheCatalogue(t *testing.T) {
	cwt, steps, _ := platformSteps(t)
	if dig(cwt, "metadata", "labels", "adhar.io/catalog") != "true" {
		t.Error(`adhar-steps is not labelled adhar.io/catalog: "true"; the designer's palette will not offer it`)
	}
	var names []string
	for n := range steps {
		names = append(names, n)
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "approval,durable-run,http-check,k6-load,wait-healthy"; got != want {
		t.Errorf("adhar-steps templates = %s, want %s (§5.7 W2, 0029 §7.10)", got, want)
	}
	for name, kind := range platformStepNodeKinds {
		s := steps[name]
		if s == nil {
			continue
		}
		if got := argoStr(dig(s, "metadata", "annotations", "adhar.io/node-kind")); got != kind {
			t.Errorf("adhar-steps/%s node kind = %q, want %q (§4.7)", name, got, kind)
		}
		for _, key := range []string{"workflows.argoproj.io/title", "workflows.argoproj.io/description"} {
			if argoStr(dig(s, "metadata", "annotations", key)) == "" {
				t.Errorf("adhar-steps/%s has no %s annotation", name, key)
			}
		}
		for _, raw := range asList(dig(s, "inputs", "parameters")) {
			if p, _ := raw.(map[string]any); p != nil && argoStr(p["description"]) == "" {
				t.Errorf("adhar-steps/%s input %v has no description; the designer's form shows it", name, p["name"])
			}
		}
		for _, k := range []string{"serviceAccountName", "automountServiceAccountToken", "priorityClassName"} {
			if s[k] != nil {
				t.Errorf("adhar-steps/%s sets %s: a catalogue step runs as the WORKFLOW's identity, never one it names", name, k)
			}
		}
	}
	kust := withoutComments(readStackFile(t, argoPkg+"/manifests/catalog/kustomization.yaml"))
	if !regexp.MustCompile(`(?m)^\s*-\s*adhar-steps\.yaml\s*$`).MatchString(kust) {
		t.Error("manifests/catalog/kustomization.yaml does not list adhar-steps.yaml (the rendered name)")
	}
}

// Every Argo expression survived the seed-time Go template, and each names an
// input of the template it is in, or a workflow variable.
func TestPlatformStepsSurviveTheSeedTimeTemplate(t *testing.T) {
	_, steps, rendered := platformSteps(t)
	body := withoutComments(rendered)
	if strings.Contains(body, "{{ .") || strings.Contains(body, "{{.") {
		t.Error("the rendered catalogue still holds a Go template action")
	}
	ref := regexp.MustCompile(`\{\{\s*([a-zA-Z]+)\.([A-Za-z0-9_.-]+)\s*\}\}`)
	for name, s := range steps {
		declared := batchStepParams(s, "inputs", "parameters")
		text := mustJSON(s)
		for _, m := range ref.FindAllStringSubmatch(text, -1) {
			switch m[1] {
			case "inputs":
				p := strings.TrimPrefix(m[2], "parameters.")
				if _, ok := declared[p]; !ok {
					t.Errorf("adhar-steps/%s references %s, which it does not declare", name, m[0])
				}
			case "workflow":
			default:
				t.Errorf("adhar-steps/%s references %s; a catalogue step reads only its inputs and the workflow", name, m[0])
			}
		}
	}
	// The other direction: every input a step declares is used, so an
	// expression the Go template rendered away (to "") shows up as an input
	// nothing reads. The approval's question, approvers and forbidSelfApproval
	// are read by the console and the CLI from the node, not by the template.
	readByDeciders := map[string]bool{workflows.InputQuestion: true, workflows.InputApprovers: true, workflows.InputForbidSelfApproval: true}
	for name, s := range steps {
		text := mustJSON(s)
		for p := range batchStepParams(s, "inputs", "parameters") {
			if name == "approval" && readByDeciders[p] {
				continue
			}
			if !strings.Contains(text, "{{inputs.parameters."+p+"}}") {
				t.Errorf("adhar-steps/%s declares input %s but nothing reads it: was its expression rendered away at seed time?", name, p)
			}
		}
	}
}

// Every pod a step starts is pinned, sized, non-root and read-only.
func TestPlatformStepPodsArePinnedSizedAndNonRoot(t *testing.T) {
	_, steps, _ := platformSteps(t)
	pods := 0
	for name, s := range steps {
		c, _ := s["container"].(map[string]any)
		if c == nil {
			c, _ = s["script"].(map[string]any)
		}
		if c == nil {
			continue
		}
		pods++
		img := argoStr(c["image"])
		if !regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9./_-]+:[A-Za-z0-9._-]+$`).MatchString(img) || strings.HasSuffix(img, ":latest") {
			t.Errorf("adhar-steps/%s runs %q: pin a registry, a repository and a tag", name, img)
		}
		for _, path := range [][]string{{"requests", "cpu"}, {"requests", "memory"}, {"limits", "memory"}} {
			if argoStr(dig(c, append([]string{"resources"}, path...)...)) == "" {
				t.Errorf("adhar-steps/%s has no resources.%s; the team LimitRange would size it", name, strings.Join(path, "."))
			}
		}
		sc, _ := c["securityContext"].(map[string]any)
		if sc["runAsNonRoot"] != true || sc["readOnlyRootFilesystem"] != true || sc["allowPrivilegeEscalation"] != false {
			t.Errorf("adhar-steps/%s securityContext %v: non-root, read-only, no privilege escalation", name, sc)
		}
		if drop := argoStrings(dig(sc, "capabilities", "drop")); len(drop) != 1 || drop[0] != "ALL" {
			t.Errorf("adhar-steps/%s drops %v capabilities, want ALL", name, drop)
		}
		if argoStr(dig(sc, "seccompProfile", "type")) != "RuntimeDefault" {
			t.Errorf("adhar-steps/%s has no RuntimeDefault seccomp profile", name)
		}
		tmp := false
		for _, raw := range asList(c["volumeMounts"]) {
			if m, _ := raw.(map[string]any); m != nil && m["mountPath"] == "/tmp" {
				tmp = true
			}
		}
		if !tmp {
			t.Errorf("adhar-steps/%s mounts nothing writable at /tmp, and its root filesystem is read-only", name)
		}
	}
	if pods != 3 {
		t.Errorf("found %d pod-running steps, want 3 (wait-healthy, k6-load, durable-run): approval and http-check start no pod of their own", pods)
	}
}

// The approval contract the console (model.ts approvalOf, isTimerNode) and the
// CLI (platform/workflows approval.go, IsTimer) read, and §17 Q2's answer: on
// v4.1.6 an expired suspend resumes with each supplied output's DEFAULT
// (operator.go executeSuspend → OverrideOutputParametersWithDefault), so the
// decision's default IS what an unanswered approval decides.
func TestApprovalStepRejectsWhenNobodyDecides(t *testing.T) {
	_, steps, _ := platformSteps(t)
	a := steps["approval"]
	if a == nil {
		t.Fatal("adhar-steps has no approval template")
	}
	if got := argoStr(dig(a, "suspend", "duration")); got != "{{inputs.parameters.timeout}}" {
		t.Errorf("approval suspend.duration = %q, want the timeout input: with no duration an unanswered approval never decides", got)
	}
	inputs := batchStepParams(a, "inputs", "parameters")
	for _, n := range []string{workflows.InputQuestion, workflows.InputApprovers, workflows.InputForbidSelfApproval, "timeout"} {
		if _, ok := inputs[n]; !ok {
			t.Errorf("approval lacks input %q; without question/approvers/forbidSelfApproval the console and CLI treat it as a timer", n)
		}
	}
	if argoStr(inputs["timeout"]["default"]) == "" {
		t.Error("approval's timeout has no default: an approval dragged onto the canvas would wait for the workflow deadline")
	}
	if got := argoStr(inputs[workflows.InputForbidSelfApproval]["default"]); got != "true" {
		t.Errorf("forbidSelfApproval defaults to %q; separation of duties is the default", got)
	}
	outputs := batchStepParams(a, "outputs", "parameters")
	for _, n := range []string{workflows.OutputDecision, workflows.OutputApprover, workflows.OutputComment} {
		p := outputs[n]
		if p == nil {
			t.Errorf("approval lacks output %q", n)
			continue
		}
		vf, _ := p["valueFrom"].(map[string]any)
		if vf == nil || vf["supplied"] == nil {
			t.Errorf("approval output %q is not valueFrom.supplied; argo-server's set refuses it", n)
		}
		if _, ok := vf["default"]; !ok {
			t.Errorf("approval output %q has no default; v4.1.6 fails the node on timeout without one", n)
		}
	}
	if d := outputs[workflows.OutputDecision]; d != nil {
		if got := argoStr(dig(d, "valueFrom", "default")); got != workflows.DecisionReject {
			t.Errorf("decision defaults to %q; an approval nobody answered must be a rejection (D-6.6, §17 Q2)", got)
		}
		if got := strings.Join(argoStrings(d["enum"]), ","); got != workflows.DecisionApprove+","+workflows.DecisionReject {
			t.Errorf("decision enum = %s, want approve,reject", got)
		}
	}
}

// wait-healthy is `adhar workflow wait` on the platform image, in the
// workflow's own namespace, retried only when its pod is lost.
func TestPlatformStepsWaitHealthyRunsTheCLIContract(t *testing.T) {
	_, steps, _ := platformSteps(t)
	w := steps["wait-healthy"]
	c, _ := w["container"].(map[string]any)
	if c == nil {
		t.Fatal("wait-healthy is not a container step")
	}
	if got := argoStr(c["image"]); got != platformStepsImage {
		t.Errorf("wait-healthy runs %q; it must be {{ .PlatformImage }} (%q here)", got, platformStepsImage)
	}
	if got := strings.Join(argoStrings(c["command"]), " "); got != "/adhar" {
		t.Errorf("command = %q, want /adhar (the image has no shell)", got)
	}
	want := []string{"workflow", "wait", "--kind", "{{inputs.parameters.kind}}", "--name", "{{inputs.parameters.name}}",
		"-n", "{{workflow.namespace}}", "--for", "Healthy", "--timeout={{inputs.parameters.timeout}}", "-o", "json"}
	if got := argoStrings(c["args"]); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("args = %q,\nwant %q", got, want)
	}
	kinds := batchStepParams(w, "inputs", "parameters")["kind"]
	if got := strings.Join(argoStrings(kinds["enum"]), ","); got != "Deployment,StatefulSet,Rollout,Job" {
		t.Errorf("kind enum = %s, want the four kinds `adhar workflow wait` assesses", got)
	}
	if p := argoStr(dig(w, "retryStrategy", "retryPolicy")); w["retryStrategy"] != nil && p != "OnError" {
		t.Errorf("wait-healthy retries on %q; only a lost pod may retry — a timeout is the answer", p)
	}
}

// durable-run is `adhar workflow submit --engine temporal` on the platform
// image, waiting for the run, in the workflow's own namespace (docs/design/0029
// §7.10). It must NEVER retry: a retried step creates a second DurableRun, and
// the durable run already retries its own steps. Parameters travel as one JSON
// object because the image has no shell to expand a list into repeated -p.
// TestSubmitAcceptsTheDurableRunStepsFlags (cmd/workflow) pins the CLI side.
func TestPlatformStepsDurableRunRunsTheCLIContract(t *testing.T) {
	_, steps, _ := platformSteps(t)
	d := steps["durable-run"]
	if d == nil {
		t.Fatal("adhar-steps has no durable-run")
	}
	c, _ := d["container"].(map[string]any)
	if c == nil {
		t.Fatal("durable-run is not a container step")
	}
	if got := argoStr(c["image"]); got != platformStepsImage {
		t.Errorf("durable-run runs %q; it must be {{ .PlatformImage }} (%q here), the release whose CLI knows --parameters-json", got, platformStepsImage)
	}
	if got := strings.Join(argoStrings(c["command"]), " "); got != "/adhar" {
		t.Errorf("command = %q, want /adhar (the image has no shell)", got)
	}
	want := []string{"workflow", "submit", "--engine", "temporal", "--from", "durable/{{inputs.parameters.definition}}",
		"--parameters-json={{inputs.parameters.parameters}}", "-n", "{{workflow.namespace}}", "--wait",
		"--timeout={{inputs.parameters.timeout}}", "-o", "json"}
	if got := argoStrings(c["args"]); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("args = %q,\nwant %q", got, want)
	}
	if d["retryStrategy"] != nil {
		t.Errorf("durable-run has a retryStrategy %v: a retried step starts a SECOND DurableRun", d["retryStrategy"])
	}
	if got := argoStr(dig(d, "metadata", "annotations", "adhar.io/node-kind")); got != "durable-run" {
		t.Errorf("durable-run node kind = %q, want durable-run", got)
	}
	params := batchStepParams(d, "inputs", "parameters")
	if p := params["parameters"]; p == nil || argoStr(p["default"]) != "{}" {
		t.Errorf("durable-run's parameters input must default to {} (no parameters), got %v", p)
	}
	if params["definition"] == nil || params["definition"]["default"] != nil {
		t.Errorf("durable-run's definition input must be required (no default), got %v", params["definition"])
	}
}

// k6's thresholds are a measurement: exit 99 succeeds the step unless the
// caller asked otherwise, parameters reach the script only as environment, the
// image is the resilience runner's pin, and the outputs survive a failed run.
func TestK6StepTreatsThresholdsAsAResult(t *testing.T) {
	_, steps, _ := platformSteps(t)
	k := steps["k6-load"]
	s, _ := k["script"].(map[string]any)
	if s == nil {
		t.Fatal("k6-load is not a script step")
	}
	src := argoStr(s["source"])
	if strings.Contains(src, "{{") {
		t.Error("k6-load splices an Argo expression into its script source; parameters must arrive as environment (§6.6)")
	}
	if !regexp.MustCompile(`"\$code" -eq 99 \] && \[ "\$FAIL_ON_THRESHOLDS" != "true" \]`).MatchString(src) {
		t.Error("k6-load no longer turns k6's exit 99 (a failed threshold) into a result unless failOnThresholds is true")
	}
	if !strings.Contains(src, `exit "$code"`) {
		t.Error("k6-load must exit with k6's own code otherwise, or a script that could not run would pass")
	}
	env := map[string]string{}
	for _, raw := range asList(s["env"]) {
		if m, _ := raw.(map[string]any); m != nil {
			env[argoStr(m["name"])] = argoStr(m["value"])
		}
	}
	for name, want := range map[string]string{
		"TARGET_URL": "{{inputs.parameters.url}}", "VUS": "{{inputs.parameters.vus}}", "DURATION": "{{inputs.parameters.duration}}",
		"P95_MS": "{{inputs.parameters.p95Ms}}", "ERROR_RATE": "{{inputs.parameters.errorRate}}",
		"FAIL_ON_THRESHOLDS": "{{inputs.parameters.failOnThresholds}}",
	} {
		if env[name] != want {
			t.Errorf("k6-load env %s = %q, want %q", name, env[name], want)
		}
	}
	if got := argoStr(batchStepParams(k, "inputs", "parameters")["failOnThresholds"]["default"]); got != "false" {
		t.Errorf("failOnThresholds defaults to %q; a threshold is a result unless the caller says otherwise", got)
	}
	runner := readStackFile(t, "application/adhar-scorecards/manifests/resilience-runner.yaml")
	pin := regexp.MustCompile(`K6_IMAGE:-([^}]+)\}`).FindStringSubmatch(runner)
	if pin == nil {
		t.Fatal("resilience-runner.yaml no longer pins K6_IMAGE; this guard needs another source for the k6 pin")
	}
	if img := argoStr(s["image"]); !strings.HasSuffix(img, "/"+pin[1]) && img != pin[1] {
		t.Errorf("k6-load runs %q, the resilience runner %q: one k6 on the platform", img, pin[1])
	}
	for name, p := range batchStepParams(k, "outputs", "parameters") {
		vf, _ := p["valueFrom"].(map[string]any)
		path := argoStr(vf["path"])
		if !strings.HasPrefix(path, "/tmp/adhar-k6/") || !strings.Contains(src, "'"+path+"'") {
			t.Errorf("k6-load output %s is read from %q, which handleSummary does not write", name, path)
		}
		if _, ok := vf["default"]; !ok {
			t.Errorf("k6-load output %s has no default: a run that never wrote it errors the step", name)
		}
	}
}

// http-check is a check, bounded by its own timeout.
func TestHTTPCheckIsAReadBoundedByItsTimeout(t *testing.T) {
	_, steps, _ := platformSteps(t)
	h := steps["http-check"]
	if h["http"] == nil {
		t.Fatal("http-check is not an HTTP template")
	}
	if got := argoStr(dig(h, "retryStrategy", "backoff", "maxDuration")); got != "{{inputs.parameters.timeout}}" {
		t.Errorf("http-check backoff.maxDuration = %q; the timeout input must end the retries", got)
	}
	if got := argoStr(dig(h, "retryStrategy", "retryPolicy")); got != "Always" {
		t.Errorf("http-check retryPolicy = %q; a condition not yet met fails the attempt, so it must retry on failure", got)
	}
	if dig(h, "http", "timeoutSeconds") == nil {
		t.Error("http-check has no per-attempt timeoutSeconds; one hung request would hold the step until the workflow deadline")
	}
	if got := strings.Join(argoStrings(batchStepParams(h, "inputs", "parameters")["method"]["enum"]), ","); got != "GET,HEAD,POST" {
		t.Errorf("http-check method enum = %s; it runs in the agent and is retried, so it offers no PUT, PATCH or DELETE", got)
	}
	if dig(h, "http", "insecureSkipVerify") == true {
		t.Error("http-check skips TLS verification")
	}
}

// The whole package stages with the catalogue rendered to the listed name.
func TestPlatformStepsRenderInTheStagedStack(t *testing.T) {
	src := filepath.Join(stackPackagesDir(t), filepath.FromSlash(argoPkg))
	t.Setenv(PlatformImageEnv, "")
	out, cleanup, err := stageStackWith(src, stackTemplateData{BuildCustomizationSpec: argoStageData().BuildCustomizationSpec, platformImage: platformStepsImage})
	if err != nil {
		t.Fatalf("staging %s: %v", argoPkg, err)
	}
	defer cleanup()
	b, err := os.ReadFile(filepath.Join(out, "manifests", "catalog", "adhar-steps.yaml"))
	if err != nil {
		t.Fatalf("the staged package has no manifests/catalog/adhar-steps.yaml: %v", err)
	}
	if !strings.Contains(string(b), "image: "+platformStepsImage) {
		t.Errorf("the staged wait-healthy step does not run the platform image %s", platformStepsImage)
	}
}

// ── Drafts (W2-2) ──────────────────────────────────────────────────────────

// The janitor deletes drafts and nothing else, and the cleanup controller may
// delete exactly that — granted before the policy that needs it arrives.
func TestDraftExpiryDeletesOnlyDrafts(t *testing.T) {
	docs := argoDocs(t, "manifests/platform/cleanup.yaml")
	dp := argoFind(docs, "DeletingPolicy", "adhar-workflow-draft-expiry")
	if dp == nil {
		t.Fatal("manifests/platform/cleanup.yaml no longer declares DeletingPolicy adhar-workflow-draft-expiry")
	}
	if len(docs) != 1 {
		t.Errorf("cleanup.yaml holds %d objects; the kyverno CLI loads it as a policy file, so it holds the policy alone", len(docs))
	}
	rules := asList(dig(dp, "spec", "matchConstraints", "resourceRules"))
	if len(rules) != 1 {
		t.Fatalf("the draft janitor matches %d resource rules, want 1 (workflowtemplates)", len(rules))
	}
	r, _ := rules[0].(map[string]any)
	if strings.Join(argoStrings(r["apiGroups"]), ",") != "argoproj.io" || strings.Join(argoStrings(r["resources"]), ",") != "workflowtemplates" {
		t.Errorf("the draft janitor matches %v; it must match argoproj.io workflowtemplates only", r)
	}
	if got := argoStr(dig(dp, "spec", "matchConstraints", "objectSelector", "matchLabels", "adhar.io/workflow-draft")); got != "true" {
		t.Errorf("the draft janitor's objectSelector is %v; without adhar.io/workflow-draft=true it deletes every expired-looking WorkflowTemplate",
			dig(dp, "spec", "matchConstraints", "objectSelector"))
	}
	if exprs := asList(dig(dp, "spec", "matchConstraints", "objectSelector", "matchExpressions")); len(exprs) != 0 {
		t.Errorf("the draft janitor's objectSelector adds matchExpressions %v; review them against the drafts-only rule", exprs)
	}
	if argoStr(dig(dp, "spec", "schedule")) == "" {
		t.Error("the draft janitor has no schedule")
	}
	// Policy #7 admits drafts only in dev; a draft label anywhere else came from
	// Git while Kyverno was down and is Argo CD's. The behaviour is proven by
	// policy-tests/draft-expiry (shop-prod and adhar-system rows are kept).
	inDev := false
	for _, raw := range asList(dig(dp, "spec", "conditions")) {
		c, _ := raw.(map[string]any)
		e := argoStr(c["expression"])
		if strings.Contains(e, "'adhar.io/tier'") && strings.Contains(e, "== 'dev'") {
			inDev = true
		}
	}
	if !inDev {
		t.Error("the draft janitor has no condition holding it to adhar.io/tier=dev namespaces; it would delete a draft-labelled template in test, prod or adhar-system")
	}

	role := argoFind(argoDocs(t, "manifests/platform/cleanup-rbac.yaml"), "ClusterRole", "adhar-workflow-draft-cleanup")
	if role == nil {
		t.Fatal("cleanup-rbac.yaml no longer grants the cleanup controller anything; Kyverno deletes nothing it may not delete")
	}
	if dig(role, "metadata", "labels", "rbac.kyverno.io/aggregate-to-cleanup-controller") != "true" {
		t.Error("adhar-workflow-draft-cleanup is not labelled rbac.kyverno.io/aggregate-to-cleanup-controller; kyverno:cleanup-controller will not aggregate it")
	}
	var verbs []string
	for _, raw := range asList(role["rules"]) {
		rule, _ := raw.(map[string]any)
		if strings.Join(argoStrings(rule["resources"]), ",") != "workflowtemplates" || strings.Join(argoStrings(rule["apiGroups"]), ",") != "argoproj.io" {
			t.Errorf("adhar-workflow-draft-cleanup grants %v; only workflowtemplates expire", rule)
		}
		verbs = append(verbs, argoStrings(rule["verbs"])...)
	}
	if !strings.Contains(","+strings.Join(verbs, ",")+",", ",delete,") {
		t.Errorf("adhar-workflow-draft-cleanup grants %v, without delete", verbs)
	}
	if w := func(d map[string]any) string {
		return argoStr(dig(d, "metadata", "annotations", "argocd.argoproj.io/sync-wave"))
	}; atoiOrZero(w(role)) >= atoiOrZero(w(dp)) {
		t.Errorf("the cleanup role (wave %s) must sync before the policy (wave %s)", w(role), w(dp))
	}
	kust := withoutComments(readStackFile(t, argoPkg+"/manifests/platform/kustomization.yaml"))
	for _, f := range []string{"cleanup.yaml", "cleanup-rbac.yaml"} {
		if !regexp.MustCompile(`(?m)^\s*-\s*` + regexp.QuoteMeta(f) + `\s*$`).MatchString(kust) {
			t.Errorf("manifests/platform/kustomization.yaml does not list %s", f)
		}
	}
}

// The kyverno CLI reads only the FIRST document of a CRD file, so the
// draft-expiry suite maps WorkflowTemplate with a one-CRD copy; it must say
// what the shipped minimal CRD says, or the suite proves a different kind.
func TestDraftExpiryFixtureMapsTheShippedCRD(t *testing.T) {
	fix := argoFind(argoDocs(t, "policy-tests/draft-expiry/workflowtemplate-crd.yaml"), "CustomResourceDefinition", "workflowtemplates.argoproj.io")
	shipped := argoFind(argoDocs(t, "manifests/base/crds-minimal.yaml"), "CustomResourceDefinition", "workflowtemplates.argoproj.io")
	if fix == nil || shipped == nil {
		t.Fatal("the WorkflowTemplate CRD is missing from the fixture or from manifests/base/crds-minimal.yaml")
	}
	for _, path := range [][]string{{"spec", "group"}, {"spec", "scope"}, {"spec", "names", "kind"}, {"spec", "names", "plural"}} {
		if a, b := argoStr(dig(fix, path...)), argoStr(dig(shipped, path...)); a != b {
			t.Errorf("fixture %s = %q, shipped %q", strings.Join(path, "."), a, b)
		}
	}
	version := func(d map[string]any) string {
		for _, raw := range asList(dig(d, "spec", "versions")) {
			if v, _ := raw.(map[string]any); v != nil && v["storage"] == true {
				return argoStr(v["name"])
			}
		}
		return ""
	}
	if version(fix) != version(shipped) {
		t.Errorf("fixture storage version %q, shipped %q", version(fix), version(shipped))
	}
}

// Policy #7 is admission-only, fail-open and Enforcing, like its siblings, and
// matches drafts by the label's PRESENCE (so a misspelt value is refused, not
// ignored). A CEL ValidatingPolicy since the Kyverno 1.20 migration: the three
// former rules are validations, found by their messages.
func TestDraftsPolicyEnforcesOnEveryDraft(t *testing.T) {
	p := argoFind(argoDocs(t, "manifests/platform/policies.yaml"), "ValidatingPolicy", "adhar-workflow-drafts-dev-only")
	if p == nil {
		t.Fatal("policies.yaml no longer declares ValidatingPolicy adhar-workflow-drafts-dev-only (#7)")
	}
	if dig(p, "spec", "evaluation", "background", "enabled") != false || argoStr(dig(p, "spec", "failurePolicy")) != "Ignore" {
		t.Error("#7 must be admission-only (evaluation.background.enabled: false) and failurePolicy: Ignore (DEC-4)")
	}
	if got := mustJSON(dig(p, "spec", "validationActions")); got != `["Deny"]` {
		t.Errorf("#7 must refuse ([Deny]), as the legacy Enforce did: %s", got)
	}
	if sel := mustJSON(dig(p, "spec", "matchConstraints", "objectSelector")); !strings.Contains(sel, `"key":"adhar.io/workflow-draft","operator":"Exists"`) {
		t.Errorf("#7 does not match every template carrying adhar.io/workflow-draft: %s", sel)
	}
	if ops := mustJSON(dig(celResourceRule(p, "workflowtemplates"), "operations")); !strings.Contains(ops, "CREATE") || !strings.Contains(ops, "UPDATE") {
		t.Errorf("#7 must match WorkflowTemplate CREATE and UPDATE: %s", ops)
	}
	// Every UPDATE is checked as the create was (the legacy rules set
	// allowExistingViolations: false): nothing in #7 may consult the old object.
	if strings.Contains(mustJSON(p["spec"]), "oldObject") {
		t.Error("#7 must check every UPDATE, not skip one for its old object (legacy allowExistingViolations: false)")
	}
	dev := argoStr(celValidation(t, p, "drafts are test-run only in a dev")["expression"])
	if !strings.Contains(dev, "namespaceObject.metadata.?labels[?'adhar.io/tier'].orValue('') == 'dev'") {
		t.Errorf("drafts-only-in-dev must refuse every namespace whose tier is not dev (no tier included): %s", dev)
	}
	if label := argoStr(celValidation(t, p, "to something other than")["expression"]); !strings.Contains(label, "['adhar.io/workflow-draft'] == 'true'") {
		t.Errorf("drafts-are-labelled-true must admit only the value \"true\": %s", label)
	}
	// The window is the designer's contract: every save writes now+7d, so #7
	// must admit exactly that (plus clock skew), and the janitor's fallback for
	// an unreadable expiry is the same week. policy-tests/drafts-dev-only proves
	// "a FUTURE expiry within the week is admitted" only while its fixed
	// 2026-11-30 dates are ahead; after that every admitted row is a past time,
	// so a narrowed window (e.g. '0s', refusing every future expiry and every
	// save the console makes) would pass it. This pins the window itself.
	if exp := argoStr(celValidation(t, p, "must carry adhar.io/draft-expires")["expression"]); !strings.Contains(exp, "time.now(), duration('1s')) + duration('168h5m')") {
		t.Errorf("drafts-expire-within-a-week must refuse an expiry more than 168h5m ahead of now, the console's now+7d plus skew: %s", exp)
	}
	dp := argoFind(argoDocs(t, "manifests/platform/cleanup.yaml"), "DeletingPolicy", "adhar-workflow-draft-expiry")
	if dp == nil || !strings.Contains(mustJSON(dig(dp, "spec", "conditions")), `duration('168h')`) {
		t.Error("the draft janitor must delete a draft with no readable expiry 168h after creation, the same week #7 admits")
	}
}
