package gameday

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"
)

// CLI parity fixtures (shared with the console's game-day tests, which read the
// same files from this directory):
//   testdata/snapshot-example.json  what the composition embeds for
//                                   examples/gameday.yaml (pinned by
//                                   TestGameDaySnapshotMatchesTheStepCode)
//   testdata/engine-golden.yaml     the ChaosEngine of stage 1, fault 0
//   testdata/report-golden.json     the report of a run whose stage 2 failed
// Regenerate with ADHAR_UPDATE_GOLDEN=1.

func loadSnapshot(t *testing.T) *Snapshot {
	t.Helper()
	b, err := os.ReadFile("testdata/snapshot-example.json")
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseSnapshot(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func loadCatalogue(t *testing.T) *Catalogue {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "stack", "packages", "application", "litmus", "manifests", "gameday-catalogue.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(b, &cm); err != nil {
		t.Fatal(err)
	}
	c, err := ParseCatalogue(cm.Data)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if os.Getenv("ADHAR_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (regenerate with ADHAR_UPDATE_GOLDEN=1)", err)
	}
	if !bytes.Equal(want, got) {
		t.Errorf("%s differs from the golden:\n%s", name, got)
	}
}

func TestEngineMatchesTheGolden(t *testing.T) {
	s := loadSnapshot(t)
	e, err := BuildEngine(EngineInput{Snapshot: s, Catalogue: loadCatalogue(t), Stage: 0, Index: 0, Run: "gameday-checkout-dependency-failures-x7k2p",
		ProbeURL: "http://checkout.shop-test.svc.cluster.local:8080/healthz", Attended: true, AppKind: "deployment"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := yaml.Marshal(e.Object)
	golden(t, "engine-golden.yaml", b)
}

// What Kyverno's adhar-chaosengine-guardrails demands of an engine from a
// project identity, held on the step side too: the runner identity, exactly one
// fault, an httpProbe only, no reserved variable, the game-day label and the
// application, and the plan's own environment as appns.
func TestEngineIsOneTheGuardrailsAdmit(t *testing.T) {
	s := loadSnapshot(t)
	cat := loadCatalogue(t)
	for stage, st := range s.Parameters.Stages {
		for i := range st.Faults {
			e, err := BuildEngine(EngineInput{Snapshot: s, Catalogue: cat, Stage: stage, Index: i, Run: "r1", ProbeURL: "http://x/", Attended: true, AppKind: "deployment"})
			if err != nil {
				t.Fatal(err)
			}
			spec := e.Object["spec"].(map[string]any)
			if spec["chaosServiceAccount"] != ChaosRunnerIdentity || e.GetNamespace() != PlatformNamespace {
				t.Errorf("runner %v in %s", spec["chaosServiceAccount"], e.GetNamespace())
			}
			if ns, _, _ := unstructured.NestedString(e.Object, "spec", "appinfo", "appns"); ns != s.EnvironmentNamespace {
				t.Errorf("appns %s, want %s", ns, s.EnvironmentNamespace)
			}
			exps := spec["experiments"].([]any)
			if len(exps) != 1 {
				t.Fatalf("%d experiments", len(exps))
			}
			for _, p := range asAnyList(dig(exps[0], "spec", "probe")) {
				if p.(map[string]any)["type"] != "httpProbe" {
					t.Errorf("probe type %v", p.(map[string]any)["type"])
				}
			}
			for _, env := range asAnyList(dig(exps[0], "spec", "components", "env")) {
				for _, r := range ReservedEnv {
					if env.(map[string]any)["name"] == r {
						t.Errorf("sets reserved %s", r)
					}
				}
			}
			l := e.GetLabels()
			if l[LabelGameDay] != s.Plan || l[LabelApplication] == "" || l[LabelRun] != "r1" {
				t.Errorf("labels %v", l)
			}
		}
	}
	// A plan parameter naming a reserved variable is refused even if a
	// catalogue were to declare it as a knob.
	bad := *s
	bad.Parameters.Stages = append([]Stage(nil), s.Parameters.Stages...)
	f := bad.Parameters.Stages[0].Faults[0]
	f.Params = map[string]string{"TARGETS": "kube-system"}
	bad.Parameters.Stages[0].Faults = []Fault{f}
	poisoned := *cat
	poisoned.Faults = append([]FaultDef(nil), cat.Faults...)
	for i := range poisoned.Faults {
		poisoned.Faults[i].Knobs = append(append([]Knob(nil), poisoned.Faults[i].Knobs...), Knob{Env: "TARGETS"})
	}
	if _, err := BuildEngine(EngineInput{Snapshot: &bad, Catalogue: &poisoned, Run: "r1", AppKind: "deployment"}); err == nil || !strings.Contains(err.Error(), "TARGETS") {
		t.Errorf("a reserved variable was accepted: %v", err)
	}
	// A target outside the snapshot's environment is refused.
	foreign := *s
	foreign.Targets = append([]Target(nil), s.Targets...)
	foreign.Targets[0].Namespace = "other-shop-test"
	if _, err := BuildEngine(EngineInput{Snapshot: &foreign, Catalogue: cat, Run: "r1", AppKind: "deployment"}); err == nil {
		t.Error("a target in another namespace was accepted")
	}
}

func TestEngineNamesAreValidAndUnique(t *testing.T) {
	long := EngineName(strings.Repeat("a", 60), 0, 0, "pod-delete-majority")
	if len(long) > MaxEngineName || len(long)+1+len("pod-network-duplication") > 63 {
		t.Errorf("%d characters", len(long))
	}
	if EngineName(strings.Repeat("a", 60), 0, 0, "x") == EngineName(strings.Repeat("a", 60), 0, 1, "x") {
		t.Error("two faults share an engine name")
	}
}

func TestResultVerdict(t *testing.T) {
	r := func(phase, verdict string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"experimentStatus": map[string]any{
			"phase": phase, "verdict": verdict, "probeSuccessPercentage": "100"}}}}
	}
	cases := []struct {
		phase, verdict, want string
		done                 bool
	}{
		{"Completed", "Pass", "Pass", true},
		{"Completed", "Fail", "Fail", true},
		{"Completed_With_Probe_Failure", "Fail", "Fail", true},
		{"Completed_With_Error", "Error", "Error", true},
		{"Running", "Awaited", "", false},
		{"Stopped", "Stopped", "Error", true},
	}
	for _, c := range cases {
		v, _, done := ResultVerdict(r(c.phase, c.verdict))
		if v != c.want || done != c.done {
			t.Errorf("%s/%s → %q %v", c.phase, c.verdict, v, done)
		}
	}
}

func TestSettingsFailClosed(t *testing.T) {
	if !ParseSettings(nil, false).Engaged() {
		t.Error("a missing ConfigMap reads as released")
	}
	if !ParseSettings(map[string]string{"safetyLever": "Released"}, true).Engaged() {
		t.Error("anything but exactly `released` must read as engaged")
	}
	if ParseSettings(map[string]string{"safetyLever": "released"}, true).Engaged() {
		t.Error("released reads as engaged")
	}
	s := ParseSettings(map[string]string{"safetyLever": "released", "blackouts": "not json"}, true)
	if in, _ := s.InBlackout(mustTime("2026-12-10T10:00:00Z"), "test"); !in {
		t.Error("an unreadable blackout list is not a blackout")
	}
}

func TestScoreAndVerdict(t *testing.T) {
	faults := []FaultReport{{Verdict: "Pass", Blast: "low"}, {Verdict: "Fail", Blast: "high", RecoveryWithin: 60, RecoverySeconds: 90}}
	if v := RunVerdict(faults, false); v != VerdictFailed {
		t.Errorf("verdict %s", v)
	}
	if v := RunVerdict(faults, true); v != VerdictAborted {
		t.Errorf("an abort reads %s", v)
	}
	if v := RunVerdict([]FaultReport{{Verdict: "Skipped"}}, false); v != VerdictError {
		t.Errorf("nothing ran reads %s", v)
	}
	score, parts := Score(faults, nil, nil)
	// hypotheses 1/4 (40), recovery 0/1 (20) → (10 + 0) / 60 = 17.
	if score != 17 {
		t.Errorf("score %d, parts %+v", score, parts)
	}
}

func TestHistoryKeepsTenAndDedupes(t *testing.T) {
	h := ""
	var err error
	for i := 0; i < 12; i++ {
		h, err = MergeHistory(h, Report{Run: "r" + string(rune('a'+i)), FinishedAt: "2026-12-" + string(rune('a'+i))})
		if err != nil {
			t.Fatal(err)
		}
	}
	h, _ = MergeHistory(h, Report{Run: "rl", FinishedAt: "2026-12-l", Verdict: "again"})
	var runs []Report
	_ = json.Unmarshal([]byte(h), &runs)
	if len(runs) != HistoryLength || runs[len(runs)-1].Run != "rl" || runs[0].Run != "rc" {
		t.Errorf("history %d runs, first %s last %s", len(runs), runs[0].Run, runs[len(runs)-1].Run)
	}
}

// The report of a run where stage 1 held and stage 2 broke, as the console and
// the scorer read it (gameday-results history.json entries have this shape).
func TestReportMatchesTheGolden(t *testing.T) {
	s := loadSnapshot(t)
	nodes := map[string]Node{
		"s1-f0":      {Task: "s1-f0", Phase: "Succeeded", Outputs: map[string]string{"verdict": "Pass", "probeSuccess": "100", "engine": "e1"}},
		"s1-recover": {Task: "s1-recover", Phase: "Succeeded", Outputs: map[string]string{"verdict": "Pass", "recoverySeconds": "42"}},
		"cp2":        {Task: "cp2", Phase: "Succeeded", Outputs: map[string]string{"decision": "proceed", "approver": "bob", "note": "held"}},
		"s2-f0":      {Task: "s2-f0", Phase: "Succeeded", Outputs: map[string]string{"verdict": "Fail", "probeSuccess": "40", "engine": "e2"}},
		"s2-recover": {Task: "s2-recover", Phase: "Succeeded", Outputs: map[string]string{"verdict": "Fail", "recoverySeconds": "180"}},
	}
	r := BuildReport(s, "gameday-checkout-dependency-failures-x7k2p", nodes, "", "2026-12-10T10:00:00Z", "2026-12-10T10:20:00Z", nil)
	if r.Verdict != VerdictFailed {
		t.Errorf("verdict %s", r.Verdict)
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	golden(t, "report-golden.json", append(b, '\n'))
}

func TestDraftKeepsOnlyCatalogueScenarios(t *testing.T) {
	cat := loadCatalogue(t)
	answer := "Here you go:\n" + `{"objective":"Checkout survives what took it down","title":"INC-42",
"stages":[{"name":"Replica loss","faults":[{"scenario":"pod-delete-one","why":"the OOM kill"},{"scenario":"rm-rf"}]},
{"name":"drain","faults":[{"scenario":"node-drain"}]},
{"name":"dns","faults":[{"scenario":"dns-error"}]}]}`
	obj, notes, err := ParseDraft(answer, DraftRequest{App: "checkout", Environment: "prod", Catalogue: cat}, "inc-42", "shop", "INC-42")
	if err != nil {
		t.Fatal(err)
	}
	p := obj["spec"].(map[string]any)["parameters"].(map[string]any)
	if p["environment"] != "test" || p["mode"] != "attended" || p["dryRun"] != true {
		t.Errorf("draft params %v", p)
	}
	stages := p["stages"].([]any)
	if len(stages) != 2 {
		t.Fatalf("%d stages: %v", len(stages), stages)
	}
	joined := strings.Join(notes, "\n")
	for _, want := range []string{"rm-rf", "node-drain", "production"} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes do not mention %s: %s", want, joined)
		}
	}
	if _, _, err := ParseDraft(`{"stages":[{"name":"x","faults":[{"scenario":"nope"}]}]}`, DraftRequest{App: "a", Catalogue: cat}, "d", "shop", ""); err == nil {
		t.Error("a draft with no catalogue scenario was produced")
	}
}

func TestPlanTemplatesInstantiate(t *testing.T) {
	b, _ := os.ReadFile(filepath.Join("..", "stack", "packages", "application", "litmus", "manifests", "gameday-catalogue.yaml"))
	var cm struct {
		Data map[string]string `json:"data"`
	}
	_ = yaml.Unmarshal(b, &cm)
	tpls, err := ParsePlanTemplates(cm.Data)
	if err != nil {
		t.Fatal(err)
	}
	for _, tpl := range tpls {
		vals := map[string]string{"app": "checkout", "database": "orders-db", "batchJob": "importer"}
		p, err := tpl.Instantiate("test", vals)
		if err != nil {
			t.Errorf("%s: %v", tpl.ID, err)
			continue
		}
		if raw, _ := json.Marshal(p); strings.Contains(string(raw), "$") {
			t.Errorf("%s leaves a placeholder: %s", tpl.ID, raw)
		}
	}
	if _, err := tpls[0].Instantiate("test", map[string]string{"app": `x","mode":"unattended`}); err == nil {
		t.Error("a value that is not a DNS label was substituted")
	}
}

func TestObjectivesAndQueries(t *testing.T) {
	o, err := ParseObjective("<= 400ms")
	if err != nil || o.Op != "<=" || o.Value != 0.4 || !o.Holds(0.3) || o.Holds(0.5) {
		t.Errorf("%+v %v", o, err)
	}
	if _, err := SLIQuery(SLI{Name: "x", Kind: "promql"}, "ns"); err == nil {
		t.Error("an empty promql query was accepted")
	}
	q, _ := SLIQuery(SLI{Name: "x", Kind: "promql", Query: `up{namespace="$NS"}`}, "shop-test")
	if q != `up{namespace="shop-test"}` {
		t.Error(q)
	}
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func asAnyList(v any) []any {
	l, _ := v.([]any)
	return l
}

func mustTime(s string) (t time.Time) {
	t, _ = time.Parse(time.RFC3339, s)
	return t
}

// Litmus selects a fault's pods by label AND owner kind; an engine with an
// empty appkind finds nothing and ends without a target (live, 2026-12-11).
func TestAppKindOfPodsNamesTheOwnerLitmusLooksFor(t *testing.T) {
	pod := func(owner string, labels map[string]string) corev1.Pod {
		p := corev1.Pod{}
		p.Labels = labels
		if owner != "" {
			p.OwnerReferences = []metav1.OwnerReference{{Kind: owner}}
		}
		return p
	}
	rollout := pod("ReplicaSet", map[string]string{"rollouts-pod-template-hash": "abc", "pod-template-hash": "abc"})
	deploy := pod("ReplicaSet", map[string]string{"pod-template-hash": "def"})
	for name, c := range map[string]struct {
		pods []corev1.Pod
		want string
	}{
		"rollout":       {[]corev1.Pod{rollout, rollout}, "rollout"},
		"deployment":    {[]corev1.Pod{deploy}, "deployment"},
		"statefulset":   {[]corev1.Pod{pod("StatefulSet", nil)}, "statefulset"},
		"daemonset":     {[]corev1.Pod{pod("DaemonSet", nil)}, "daemonset"},
		"mixed owners":  {[]corev1.Pod{rollout, deploy}, ""},
		"cnpg instance": {[]corev1.Pod{pod("Cluster", nil)}, ""},
		"batch job":     {[]corev1.Pod{pod("Job", nil)}, ""},
		"no owner":      {[]corev1.Pod{pod("", nil)}, ""},
		"no pods":       {nil, ""},
	} {
		if got := AppKindOfPods(c.pods); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	s := loadSnapshot(t)
	for _, kind := range []string{"", "job", "cluster"} {
		if _, err := BuildEngine(EngineInput{Snapshot: s, Catalogue: loadCatalogue(t), Run: "r1", AppKind: kind}); err == nil {
			t.Errorf("an engine with appkind %q was built", kind)
		}
	}
	e, err := BuildEngine(EngineInput{Snapshot: s, Catalogue: loadCatalogue(t), Run: "r1", AppKind: "statefulset"})
	if err != nil {
		t.Fatal(err)
	}
	if k, _, _ := unstructured.NestedString(e.Object, "spec", "appinfo", "appkind"); k != "statefulset" {
		t.Errorf("appkind %q, want the resolved statefulset", k)
	}
}

// The fault step resolves the kind from the target's LIVE pods: a terminating
// pod of a replaced owner does not make the set "mixed", a target with no pod
// is an infrastructure error, and one Litmus cannot fault is refused.
func TestTheFaultStepResolvesTheKindFromLivePods(t *testing.T) {
	sts := corev1.Pod{}
	sts.Name, sts.Namespace, sts.Labels = "db-0", "shop-test", map[string]string{"app": "db"}
	sts.OwnerReferences = []metav1.OwnerReference{{Kind: "StatefulSet"}}
	gone := corev1.Pod{}
	gone.Name, gone.Namespace, gone.Labels = "db-old", "shop-test", map[string]string{"app": "db", "pod-template-hash": "x"}
	now := metav1.Now()
	gone.DeletionTimestamp = &now
	gone.Finalizers = []string{"keep"}
	job := corev1.Pod{}
	job.Name, job.Namespace, job.Labels = "run-1", "shop-test", map[string]string{"app": "batch"}
	job.OwnerReferences = []metav1.OwnerReference{{Kind: "Job"}}
	rt := &Runtime{Kube: kubefake.NewSimpleClientset(&sts, &gone, &job)}
	ctx := context.Background()
	if k, err := rt.targetKind(ctx, Target{Namespace: "shop-test", Selector: "app=db"}); err != nil || k != "statefulset" {
		t.Errorf("db: %q %v, want statefulset", k, err)
	}
	var se *StepError
	if _, err := rt.targetKind(ctx, Target{Namespace: "shop-test", Selector: "app=batch"}); !errors.As(err, &se) || se.Code != ExitRefused {
		t.Errorf("a Job's pods: %v, want refused", err)
	}
	if _, err := rt.targetKind(ctx, Target{Namespace: "shop-test", Selector: "app=none"}); !errors.As(err, &se) || se.Code != ExitError {
		t.Errorf("no pods: %v, want an infrastructure error", err)
	}
}

// The fault step hands BuildEngine the kind it resolved, never a literal: a
// fixed "deployment" fails every StatefulSet and Rollout target the same way
// the empty kind failed all of them.
func TestTheFaultStepPassesTheResolvedKind(t *testing.T) {
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, "steps.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var resolved string
	var passed ast.Expr
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Fault" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if c, ok := n.Rhs[0].(*ast.CallExpr); ok {
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "targetKind" {
						resolved = n.Lhs[0].(*ast.Ident).Name
					}
				}
			case *ast.KeyValueExpr:
				if k, ok := n.Key.(*ast.Ident); ok && k.Name == "AppKind" {
					passed = n.Value
				}
			}
			return true
		})
	}
	id, ok := passed.(*ast.Ident)
	if resolved == "" || !ok || id.Name != resolved {
		t.Errorf("Fault must pass AppKind from rt.targetKind (resolved %q, passed %#v)", resolved, passed)
	}
}
