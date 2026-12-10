package adharplatform

// Game days (docs/design/0026 §8, docs/GAMEDAYS.md): the stack half — the
// litmus package's identities, admission policy, settings and execution plane,
// and the scorer's game-day evidence.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const litmusDir = "application/litmus/manifests/"

// G0-1 (G1 F2): adhar-chaos-gameday once held k8s-chaos-admin — pods/exec,
// secrets, node writes in EVERY namespace — through a ClusterRoleBinding, so
// anyone who could start a workflow as it borrowed the fault runner's rights.
// The only ClusterRoleBinding to k8s-chaos-admin is the runner's own, and no
// game-day identity is bound cluster-wide to anything.
func TestTheGameDayServiceAccountIsNotClusterWide(t *testing.T) {
	root := stackPackagesDir(t)
	gameDayIdentities := map[string]bool{"adhar-chaos-gameday": true, "adhar-gameday": true}
	found := 0
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yaml.tmpl")) {
			return err
		}
		for _, d := range yamlDocs(t, path) {
			if d["kind"] != "ClusterRoleBinding" {
				continue
			}
			rel, _ := filepath.Rel(root, path)
			ref, _ := d["roleRef"].(map[string]any)
			for _, s := range asList(d["subjects"]) {
				sm, _ := s.(map[string]any)
				name, _ := sm["name"].(string)
				if gameDayIdentities[name] {
					t.Errorf("%s: ClusterRoleBinding %v binds the game-day identity %s cluster-wide (to %v); game-day rights are the adhar-gameday-engines Role in adhar-system",
						rel, dig(d, "metadata", "name"), name, ref["name"])
				}
				if ref["name"] == "k8s-chaos-admin" {
					found++
					if name != "k8s-chaos-admin" {
						t.Errorf("%s: ClusterRoleBinding %v gives k8s-chaos-admin to %s; only the Litmus runner's own account may hold it",
							rel, dig(d, "metadata", "name"), name)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == 0 {
		t.Fatal("no ClusterRoleBinding to k8s-chaos-admin found: the walk is not reading the litmus package")
	}
	// And what replaced it: the engines Role, bound to the platform's game-day account.
	role := stackObject(t, litmusDir+"gameday-rbac.yaml", "Role", "adhar-gameday-engines")
	if ns := dig(role, "metadata", "namespace"); ns != "adhar-system" {
		t.Errorf("Role adhar-gameday-engines is in %v; game-day engines live in adhar-system", ns)
	}
	for _, r := range asList(role["rules"]) {
		rm, _ := r.(map[string]any)
		for _, res := range asList(rm["resources"]) {
			if res == "configmaps" && len(asList(rm["resourceNames"])) == 0 {
				t.Error("adhar-gameday-engines reads every ConfigMap in adhar-system; it may read adhar-chaos-settings and adhar-gameday-catalogue only")
			}
			if res == "configmaps" {
				for _, v := range asList(rm["verbs"]) {
					if v != "get" {
						t.Errorf("adhar-gameday-engines may %v ConfigMaps; the lever is the console's and the CLI's, never a game day's", v)
					}
				}
			}
		}
	}
	rb := stackObject(t, litmusDir+"gameday-rbac.yaml", "RoleBinding", "adhar-gameday-engines")
	if dig(rb, "roleRef", "name") != "adhar-gameday-engines" {
		t.Error("RoleBinding adhar-gameday-engines does not bind the adhar-gameday-engines Role")
	}
}

// §8.5: the lever and the caps are written at run time by the console and the
// CLI as the person. If Argo CD self-healed /data, an engaged lever would be
// released by the next sync — in the middle of the incident it was engaged for.
func TestChaosSettingsAreNotSelfHealed(t *testing.T) {
	data := configMapData(t, litmusDir+"chaos-settings.yaml", "adhar-chaos-settings")
	for k, want := range map[string]string{"safetyLever": "released", "allowProductionGameDays": "false", "maxRunMinutes": "240", "maxConcurrentGameDays": "3", "blackouts": "[]"} {
		if data[k] != want {
			t.Errorf("adhar-chaos-settings %s = %q, want the shipped default %q", k, data[k], want)
		}
	}
	for _, f := range []string{"adhar-appset-production.yaml", "adhar-appset-local.yaml"} {
		ok := false
		for _, rule := range appSetIgnoreDifferences(t, f) {
			if rule["kind"] == "ConfigMap" && rule["name"] == "adhar-chaos-settings" && (rule["group"] == "" || rule["group"] == nil) {
				for _, p := range asList(rule["jsonPointers"]) {
					if p == "/data" {
						ok = true
					}
				}
			}
		}
		if !ok {
			t.Errorf("%s: ignoreDifferences does not cover ConfigMap adhar-chaos-settings /data, so self-heal would release an engaged safety lever", f)
		}
	}
}

func appSetIgnoreDifferences(t *testing.T, file string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, d := range yamlDocs(t, filepath.Join(stackRoot(t), file)) {
		for _, r := range asList(dig(d, "spec", "template", "spec", "ignoreDifferences")) {
			if rm, ok := r.(map[string]any); ok {
				out = append(out, rm)
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s has no ignoreDifferences", file)
	}
	return out
}

func installedChaosExperiments(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, d := range stackDocs(t, litmusDir+"experiments.yaml") {
		if d["kind"] == "ChaosExperiment" {
			names = append(names, dig(d, "metadata", "name").(string))
		}
	}
	sort.Strings(names)
	if len(names) < 20 {
		t.Fatalf("only %d ChaosExperiments in experiments.yaml", len(names))
	}
	return names
}

var celStringLiteral = regexp.MustCompile(`'([a-z0-9-]+)'`)

func celStrings(expr string) []string {
	var out []string
	for _, m := range celStringLiteral.FindAllStringSubmatch(expr, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

// The policy's catalogue is a literal list (an API lookup that failed would
// read as "not installed" for every fault). It must be exactly what the
// package installs, or a team's valid fault is refused / a removed one admitted;
// and every node-scoped fault the package installs is in the node list.
func TestChaosEngineGuardrailsKnowEveryInstalledFault(t *testing.T) {
	pol := stackObject(t, litmusDir+"policies.yaml", "ValidatingPolicy", "adhar-chaosengine-guardrails")
	installed := installedChaosExperiments(t)
	if got := celStrings(celVariable(pol, "installed")); strings.Join(got, ",") != strings.Join(installed, ",") {
		t.Errorf("adhar-chaosengine-guardrails `installed` = %v\nexperiments.yaml installs %v", got, installed)
	}
	nodeFaults := map[string]bool{}
	for _, n := range celStrings(celVariable(pol, "nodeFaults")) {
		nodeFaults[n] = true
	}
	for _, d := range stackDocs(t, litmusDir+"experiments.yaml") {
		if d["kind"] != "ChaosExperiment" {
			continue
		}
		name := dig(d, "metadata", "name").(string)
		// A fault that does not act on pods: its definition is Cluster-scoped and
		// it targets nodes (or the node's runtime / disks).
		nodeScoped := strings.HasPrefix(name, "node-") || name == "kubelet-service-kill" || name == "docker-service-kill" || name == "disk-loss"
		if nodeScoped != nodeFaults[name] {
			t.Errorf("%s: node-scoped=%t but the policy's nodeFaults says %t", name, nodeScoped, nodeFaults[name])
		}
	}
	// Fail-open by DEC-4 (TestEveryKyvernoPolicyStatesItsFailurePolicy owns the
	// list of fail-closed policies); what holds during a Kyverno outage is RBAC
	// on adhar-system, the step library and the sweeper (drift log).
	if pol["spec"].(map[string]any)["failurePolicy"] != "Ignore" {
		t.Error("adhar-chaosengine-guardrails is fail-open by DEC-4 (design 0026 drift, game-day lane)")
	}
}

// G0-3: the execution plane is ONE release — the operator, the runner and the
// fault images agree with each other and with what ChaosCenter would install —
// except ansible-runner, which upstream never published at 3.33.0.
func TestLitmusExecutionPlaneIsOneRelease(t *testing.T) {
	const want = "3.33.0"
	img := regexp.MustCompile(`litmuschaos/(chaos-operator|chaos-runner|chaos-exporter|go-runner|ansible-runner):([0-9.]+)`)
	for _, f := range []string{"core.yaml", "experiments.yaml", "install.yaml"} {
		for _, m := range img.FindAllStringSubmatch(readStackFile(t, litmusDir+f), -1) {
			tag := m[2]
			if m[1] == "ansible-runner" {
				if tag != "3.31.0" {
					t.Errorf("%s: ansible-runner:%s; upstream publishes no 3.33.0, keep 3.31.0 until it does", f, tag)
				}
				continue
			}
			if tag != want {
				t.Errorf("%s: %s:%s; the execution plane runs %s (generate-manifests.sh EXECUTION_PLANE_VERSION)", f, m[1], tag, want)
			}
		}
	}
	values := readStackFile(t, "application/litmus/values.yaml")
	if !strings.Contains(values, `DEFAULT_HUB_BRANCH_NAME: "v3.33.x"`) {
		t.Error("values.yaml: the ChaosHub branch is not v3.33.x")
	}
	gen := readStackFile(t, "application/litmus/generate-manifests.sh")
	if !strings.Contains(gen, `EXECUTION_PLANE_VERSION="`+want+`"`) {
		t.Errorf("generate-manifests.sh does not pin EXECUTION_PLANE_VERSION=%s", want)
	}
}

// G0-4 (G1 F1): the scorer's chaos_gameday signal counts GAME DAYS — results
// labelled adhar.io/chaos-gameday, and the summaries a GameDay's collect step
// writes — never the hourly runner's or the promotion gate's engines.
func TestScorerCountsOnlyGameDays(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	script := configMapData(t, scorecardsDir+"scorer-cronjob.yaml", "adhar-scorecard-script")
	if !strings.Contains(script["score.sh"], "-l adhar.io/chaos-gameday") || !strings.Contains(script["score.sh"], `-f "$SCRIPT_DIR/gameday.jq"`) {
		t.Fatal("score.sh no longer selects ChaosResults by adhar.io/chaos-gameday through gameday.jq")
	}
	if !strings.Contains(script["score.sh"], "fetch_ns configmaps gameday-reports adhar.io/gameday-results=true") {
		t.Error("score.sh no longer reads the GameDay summaries (gameday-results-<plan>) from the application namespaces")
	}
	if strings.Contains(script["score.sh"], `startswith("adhar-chaos-")`) {
		t.Error("score.sh still recognises game days by engine name")
	}
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	result := func(engine, exp, verdict, at, target string, labels map[string]string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": engine + "-" + exp, "creationTimestamp": at, "labels": labels},
			"spec":     map[string]any{"engine": engine, "experiment": exp},
			"status": map[string]any{
				"experimentStatus": map[string]any{"verdict": verdict, "probeSuccessPercentage": "100"},
				"history":          map[string]any{"targets": []any{map[string]any{"name": target, "kind": "deployment"}}},
			},
		}
	}
	results := map[string]any{"items": []any{
		// The promotion gate and the hourly runner: resilience tests, not game days.
		result("adhar-gate-chaos-checkout", "pod-delete", "Fail", "2026-12-10T01:00:00Z", "checkout", map[string]string{"adhar.io/resilience-test": "chaos"}),
		result("adhar-chaos-checkout", "pod-delete", "Pass", "2026-12-10T02:00:00Z", "checkout", map[string]string{"adhar.io/resilience-test": "chaos"}),
		// A console MVP game day whose engine is NOT named adhar-chaos-*: still a game day.
		result("basics-1-pod-delete-one", "pod-delete", "Pass", "2026-12-10T03:00:00Z", "cart", map[string]string{"adhar.io/chaos-gameday": "basics"}),
		// An engine somebody ran by hand from the Chaos page: no label, not a game day.
		result("adhoc", "pod-cpu-hog", "Pass", "2026-12-10T04:00:00Z", "ledger", nil),
	}}
	run := map[string]any{"run": "gameday-checkout-abc12", "plan": "checkout", "verdict": "Failed", "finishedAt": "2026-12-10T05:00:00Z",
		"faults": []any{
			map[string]any{"scenario": "net-latency", "fault": "pod-network-latency", "app": "checkout", "engine": "gameday-checkout-abc12-s1-0-net-latency", "verdict": "Fail", "probeSuccess": 40},
			map[string]any{"scenario": "pod-delete-one", "fault": "pod-delete", "app": "cart", "engine": "basics-1-pod-delete-one", "verdict": "Pass", "probeSuccess": 100},
		}}
	runJSON, _ := json.Marshal([]any{run})
	reports := map[string]any{"items": []any{
		map[string]any{"metadata": map[string]any{"name": "gameday-results-checkout", "labels": map[string]string{"adhar.io/gameday-results": "true"}},
			"data": map[string]string{"history.json": string(runJSON)}},
		// Not labelled: an unrelated ConfigMap with the same key is ignored.
		map[string]any{"metadata": map[string]any{"name": "lookalike"}, "data": map[string]string{"history.json": string(runJSON)}},
	}}
	rb, _ := json.Marshal(results)
	pb, _ := json.Marshal(reports)
	out, err := exec.Command("jq", "-n", "-c", "-f", write("gameday.jq", script["gameday.jq"]),
		"--slurpfile", "results", write("results.json", string(rb)),
		"--slurpfile", "reports", write("reports.json", string(pb))).CombinedOutput()
	if err != nil {
		t.Fatalf("gameday.jq failed: %v\n%s", err, out)
	}
	var got map[string]struct {
		Count       int
		Experiments []string
		Latest      struct{ Experiment, Engine, Verdict, At string }
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, ok := got["ledger"]; ok {
		t.Error("an unlabelled engine counted as a game day")
	}
	if c := got["checkout"]; c.Count != 1 || c.Latest.Verdict != "Fail" || c.Latest.Experiment != "pod-network-latency" {
		t.Errorf("checkout = %+v; want exactly the GameDay report's fault (the gate's and the runner's results are not game days)", c)
	}
	// The MVP result and the report naming the same engine are ONE fault run.
	if c := got["cart"]; c.Count != 1 || c.Latest.Verdict != "Pass" {
		t.Errorf("cart = %+v; want one game-day fault (result and report deduplicated by engine)", c)
	}
}
