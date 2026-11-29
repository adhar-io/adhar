package adharplatform

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The batch pod standards are Enforced from Phase 3 (design 0025 §10.3, PLAT-3.6):
// core/adhar-batch's adhar-batch-pod-standards and, for Volcano's kinds,
// adhar-batch-volcano-pod-standards. The kyverno CLI proves each rule both ways
// (make policy-test: policy-tests/{pod-standards,volcano-pod-standards}) and proves
// that what the BatchJob composition renders passes all of them
// (policy-tests/composed-runs). These tests hold what the CLI cannot see: that no
// rule is quietly left at Audit, that every Job rule has its CronJob twin, and that
// the composed-runs fixture IS the composition's golden renders.

// podStandardsPolicies returns the two pod-standards ClusterPolicies, by name.
func podStandardsPolicies(t *testing.T) map[string]map[string]any {
	t.Helper()
	dir := queuePolicyDir(t)
	out := map[string]map[string]any{}
	for _, f := range []string{
		filepath.Join(dir, "manifests", "kyverno-pod-standards.yaml"),
		filepath.Join(dir, "manifests", "volcano", "kyverno-queue.yaml"),
	} {
		for _, d := range readYAMLDocs(t, f) {
			if name, _ := dig(d, "metadata", "name").(string); name == "adhar-batch-pod-standards" || name == "adhar-batch-volcano-pod-standards" {
				out[name] = d
			}
		}
	}
	if len(out) != 2 {
		t.Fatalf("found %d of the two pod-standards policies", len(out))
	}
	return out
}

// Every standard refuses, and an UPDATE of an object admitted while the standard
// audited is still allowed (stop, resume and hold patch existing runs and schedules).
// The webhook stays fail-open (D18): only run integrity and the queue binding fail
// closed. Both are CEL ValidatingPolicies since the Kyverno 1.20 migration, which has
// no allowExistingViolations switch: each validation says it itself, failing only when
// the new object breaks its standard and the prior one (`old`, oldObject) did not.
func TestBatchPodStandardsAreEnforced(t *testing.T) {
	existing := regexp.MustCompile(`^!\('([a-z-]+)' in variables\.broken\[0\]\) \|\| '([a-z-]+)' in variables\.broken\[1\]$`)
	for name, p := range podStandardsPolicies(t) {
		if p["kind"] != "ValidatingPolicy" || dig(p, "spec", "rules") != nil {
			t.Errorf("%s is a %v, not a CEL ValidatingPolicy", name, p["kind"])
		}
		if fp := dig(p, "spec", "failurePolicy"); fp != "Ignore" {
			t.Errorf("%s: failurePolicy is %v; D18 keeps the pod standards Ignore", name, fp)
		}
		if got := tqJSON(dig(p, "spec", "validationActions")); got != `["Deny"]` {
			t.Errorf("%s: validationActions %s; the pod standards are Enforce from Phase 3 (§10.3)", name, got)
		}
		old := false
		for _, v := range toSlice(dig(p, "spec", "variables")) {
			m := v.(map[string]any)
			old = old || (m["name"] == "old" && m["expression"] == "oldObject")
		}
		if !old {
			t.Errorf("%s reads no prior object (`old`: oldObject), so stopping a run admitted under Audit is refused", name)
		}
		validations := toSlice(dig(p, "spec", "validations"))
		if len(validations) == 0 {
			t.Fatalf("%s has no validations", name)
		}
		for _, v := range validations {
			expr := strings.TrimSpace(toString(v.(map[string]any)["expression"]))
			if m := existing.FindStringSubmatch(expr); m == nil || m[1] != m[2] {
				t.Errorf("%s: validation %q does not allow an existing violation of its own standard", name, expr)
			}
		}
	}
}

// Kyverno's autogen gives a policy that matches Jobs no CronJob rule, so each
// standard holds the CronJob (or Volcano CronJob) too, on its job template. As CEL
// policies the two cannot drift: every standard is computed ONCE, in `broken`, from
// `runs`, which takes the Job's spec and pod or the CronJob's spec.jobTemplate ones,
// and a CronJob is a batch schedule by its JOB TEMPLATE's label, which the runs
// inherit. Every refusal still has its Job and its CronJob message.
func TestBatchPodStandardsHaveCronJobTwins(t *testing.T) {
	groups := map[string]string{"adhar-batch-pod-standards": "batch", "adhar-batch-volcano-pod-standards": "batch.volcano.sh"}
	for name, p := range podStandardsPolicies(t) {
		var resources []string
		for _, r := range toSlice(dig(p, "spec", "matchConstraints", "resourceRules")) {
			rm := r.(map[string]any)
			if tqJSON(rm["apiGroups"]) != `["`+groups[name]+`"]` {
				t.Errorf("%s matches API groups %v, want %s", name, rm["apiGroups"], groups[name])
			}
			for _, res := range toSlice(rm["resources"]) {
				resources = append(resources, toString(res))
			}
		}
		sort.Strings(resources)
		if strings.Join(resources, ",") != "cronjobs,jobs" {
			t.Errorf("%s matches %v; every standard needs the Job and its CronJob twin", name, resources)
		}
		var cond string
		for _, c := range toSlice(dig(p, "spec", "matchConditions")) {
			cond += toString(c.(map[string]any)["expression"])
		}
		if !strings.Contains(cond, "object.spec.?jobTemplate.?metadata.?labels[?'adhar.io/workload'].orValue('') == 'batch'") ||
			!strings.Contains(cond, "object.metadata.?labels[?'adhar.io/workload'].orValue('') == 'batch'") {
			t.Errorf("%s does not select batch schedules by spec.jobTemplate's adhar.io/workload label and runs by their own: %s", name, cond)
		}
		vars := map[string]string{}
		for _, v := range toSlice(dig(p, "spec", "variables")) {
			m := v.(map[string]any)
			vars[toString(m["name"])] = toString(m["expression"])
		}
		if !strings.Contains(vars["runs"], "x.kind == 'CronJob'") || !strings.Contains(vars["runs"], "x.spec.?jobTemplate.?spec") {
			t.Errorf("%s: `runs` does not read a CronJob's job template: %s", name, vars["runs"])
		}
		if strings.Contains(vars["broken"], ".kind") || strings.Contains(vars["broken"], "jobTemplate") {
			t.Errorf("%s: `broken` checks the Job and the CronJob differently; a standard changed on one side only would leave schedules creating runs the other side refuses", name)
		}
		for _, v := range toSlice(dig(p, "spec", "validations")) {
			msg := toString(v.(map[string]any)["messageExpression"])
			if !strings.HasPrefix(strings.TrimSpace(msg), "variables.job ?") || !strings.Contains(msg, "CronJob") {
				t.Errorf("%s: a refusal without its Job and CronJob messages: %s", name, msg)
			}
		}
	}
}

// composedRunsFixtures are the files the kyverno suites load the composition's
// renders from: the pod standards (core/adhar-batch) and the policy packs
// (security/adhar-policy-packs), which must admit a composed run as they would a
// composed service.
var composedRunsFixtures = []string{
	filepath.Join("core", "adhar-batch", "policy-tests", "composed-runs", "resources.yaml"),
	filepath.Join("security", "adhar-policy-packs", "policy-tests", "batch-runs", "resources.yaml"),
}

// composedRuns is every run-shaped object of the BatchJob golden renders
// (testdata/batchjob-volcano: every branch of the composition): the run template a
// client creates a run from, and the CronJob (batch/v1 or Volcano) that the clock
// creates runs from. Each is named <golden>-<composed resource>, the run template
// <golden>-run, so a kyverno-test.yaml row names it.
func composedRuns(t *testing.T) []byte {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(vcFixtureDir, "golden-*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden renders under %s (%v)", vcFixtureDir, err)
	}
	sort.Strings(files)
	var docs [][]byte
	for _, f := range files {
		var g struct {
			Composed map[string]map[string]any `json:"composed"`
		}
		if err := yaml.Unmarshal(mustReadTestdata(t, f), &g); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		stem := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "golden-"), ".yaml")
		names := make([]string, 0, len(g.Composed))
		for n := range g.Composed {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			obj := g.Composed[n]
			name := stem + "-" + n
			if n == "run-template" {
				obj, _ = obj["template.yaml"].(map[string]any)
				name = stem + "-run"
			}
			if obj == nil || (obj["kind"] != "Job" && obj["kind"] != "CronJob") {
				continue
			}
			md, _ := obj["metadata"].(map[string]any)
			md = mapCopy(md)
			md["name"] = name
			delete(md, "annotations") // the render's bookkeeping (composition-resource-name, ready)
			obj = mapCopy(obj)
			obj["metadata"] = md
			b, err := yaml.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			docs = append(docs, b)
		}
	}
	var out bytes.Buffer
	out.WriteString("# GENERATED from platform/controllers/adharplatform/testdata/batchjob-volcano/golden-*.yaml by\n")
	out.WriteString("# TestComposedBatchRunsFixtureIsTheGoldenRenders (ADHAR_UPDATE_GOLDEN=1 rewrites it):\n")
	out.WriteString("# every run template and CronJob the BatchJob composition renders, one per branch.\n")
	for i, d := range docs {
		if i > 0 {
			out.WriteString("---\n")
		}
		out.Write(d)
	}
	return out.Bytes()
}

func mapCopy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// The composed-runs suites prove what the composition renders, so their fixture
// must be the renders: when the composition changes, ADHAR_UPDATE_GOLDEN=1 (the
// same switch that rewrites the goldens) regenerates it, and make policy-test then
// says whether the new render still passes Enforce and the packs. Every resource in
// it must also be asserted by its suite, or a new branch would pass by omission.
func TestComposedBatchRunsFixtureIsTheGoldenRenders(t *testing.T) {
	want := composedRuns(t)
	var docs []map[string]any
	for _, d := range strings.Split(string(want), "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err != nil {
			t.Fatal(err)
		}
		docs = append(docs, m)
	}
	if len(docs) < 6 {
		t.Fatalf("only %d composed runs in the goldens; expected every branch's run template and schedule", len(docs))
	}
	for _, rel := range composedRunsFixtures {
		path := filepath.Join(stackPackagesDir(t), rel)
		if os.Getenv("ADHAR_UPDATE_GOLDEN") == "1" {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (ADHAR_UPDATE_GOLDEN=1 writes it)", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is not the golden renders (ADHAR_UPDATE_GOLDEN=1 rewrites it, then run make policy-test):\n%s", rel, lineDiff(string(want), string(got)))
		}
		test := readStackFile(t, filepath.ToSlash(filepath.Join(filepath.Dir(rel), "kyverno-test.yaml")))
		for _, d := range docs {
			name, _ := dig(d, "metadata", "name").(string)
			if !regexp.MustCompile(`[\[\s,]` + regexp.QuoteMeta(name) + `[\],]`).MatchString(test) {
				t.Errorf("%s asserts nothing about the composed %s %s", filepath.Dir(rel), d["kind"], name)
			}
		}
	}
}
