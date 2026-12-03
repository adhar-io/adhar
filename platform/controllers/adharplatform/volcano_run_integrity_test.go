package adharplatform

// The Volcano half of run integrity (FU-8, design 0025 §10.3): a Volcano Job that
// claims a BatchJob must be that BatchJob's composed run template, as a batch/v1 Job
// must be under the native policy. The policy itself is proven by the kyverno CLI
// (`make policy-test`, policy-tests/volcano-run-integrity/: every field a client may
// and may not change); these hold its fixtures to what the composition and the
// manifest actually are, and its outage alert to its webhook name. Each guard was
// mutation-tested (the behaviour reverted, the test seen failing, restored).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

func volcanoIntegrityDir(t *testing.T) string {
	return filepath.Join(queuePolicyDir(t), "policy-tests", "volcano-run-integrity")
}

// canonicalJSON reads YAML or JSON into its sorted-key JSON form.
func canonicalJSON(t *testing.T, what string, raw []byte) string {
	t.Helper()
	var v any
	if err := sigsyaml.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s does not parse: %v", what, err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// The CLI suite's template is the composition's own run template for the design's
// partitioned example, so the suite proves the policy against what a real BatchJob
// composes, not against a hand-written guess of it.
func TestVolcanoRunIntegrityFixtureIsTheComposedTemplate(t *testing.T) {
	var composed string
	for _, d := range vcMustRender(t, vcXR(t, "xr-partitioned.yaml"), vcCluster(t), nil) {
		if dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name") == "run-template" {
			if dig(d, "data", "kind") != "VolcanoJob" {
				t.Fatalf("xr-partitioned.yaml with Volcano composes a %v run template, not a VolcanoJob", dig(d, "data", "kind"))
			}
			composed, _ = dig(d, "data", "template.yaml").(string)
		}
	}
	if composed == "" {
		t.Fatal("xr-partitioned.yaml composes no run template")
	}
	fixture, err := os.ReadFile(filepath.Join(volcanoIntegrityDir(t), "run-template.json"))
	if err != nil {
		t.Fatal(err)
	}
	if canonicalJSON(t, "run-template.json", fixture) != canonicalJSON(t, "the composed template.yaml", []byte(composed)) {
		t.Error("policy-tests/volcano-run-integrity/run-template.json is not the run template the composition renders for xr-partitioned.yaml; copy it from golden-volcano-gang.yaml and run generate-resources.sh")
	}
	// cluster.yaml (the ConfigMap the CLI hands the policy) is generated from that file.
	for file, transform := range map[string]func(string) string{
		"cluster.yaml": func(s string) string { return s },
		"pinned-template/cluster.yaml": func(s string) string {
			return regexp.MustCompile(`("image":"[^"@]+)"`).ReplaceAllString(s, `$1@sha256:1111111111111111111111111111111111111111111111111111111111111111"`)
		},
	} {
		tpl, _ := json.Marshal(runTemplateInCluster(t, filepath.Join(volcanoIntegrityDir(t), file), "reconciler-run"))
		if want := transform(canonicalJSON(t, "run-template.json", fixture)); canonicalJSON(t, file, tpl) != want {
			t.Errorf("policy-tests/volcano-run-integrity/%s does not hand the policy run-template.json; run generate-resources.sh", file)
		}
	}
}

// The suites run the shipped policy itself (the 1.20 CLI evaluates a CEL policy's
// matchConditions, which the legacy copy had to strip), and the fail-closed policy
// keeps the two matchConditions its fail-closed webhook is safe with.
func TestVolcanoRunIntegrityFixtureIsTheShippedPolicy(t *testing.T) {
	for _, doc := range readYAMLDocs(t, filepath.Join(queuePolicyDir(t), "manifests", "volcano", "kyverno-run-integrity.yaml")) {
		if toString(metaName(doc)) != "adhar-batch-run-integrity-volcano" {
			continue
		}
		var names []string
		for _, c := range toSlice(dig(doc, "spec", "matchConditions")) {
			names = append(names, toString(c.(map[string]any)["name"]))
		}
		if strings.Join(names, ",") != "not-the-controllers-that-execute-the-schedule,only-batch-runs" {
			t.Errorf("adhar-batch-run-integrity-volcano's matchConditions are %v; the fail-closed policy needs exactly the controllers' exemption and the batch-run filter", names)
		}
	}
	if _, err := os.Stat(filepath.Join(volcanoIntegrityDir(t), "policy-under-test.yaml")); err == nil {
		t.Error("policy-tests/volcano-run-integrity still ships a policy copy; the suites run the manifest")
	}
}

// The policy must name the Volcano Job kind, and only on CREATE, and it must live in
// manifests/volcano/: Kyverno refuses a policy naming a kind the cluster does not
// serve, and manifests/ syncs everywhere.
func TestVolcanoRunIntegrityCoversVolcanoRunsOnly(t *testing.T) {
	var policy map[string]any
	for _, doc := range readYAMLDocs(t, filepath.Join(queuePolicyDir(t), "manifests", "volcano", "kyverno-run-integrity.yaml")) {
		if toString(metaName(doc)) == "adhar-batch-run-integrity-volcano" {
			policy = doc
		}
	}
	if policy == nil {
		t.Fatal("manifests/volcano/kyverno-run-integrity.yaml ships no adhar-batch-run-integrity-volcano")
	}
	if got := tqJSON(dig(policy, "spec", "matchConstraints", "resourceRules")); got != `[{"apiGroups":["batch.volcano.sh"],"apiVersions":["v1alpha1"],"operations":["CREATE"],"resources":["jobs"]}]` {
		t.Errorf("adhar-batch-run-integrity-volcano matches %s; want the Volcano Job on CREATE", got)
	}
	if got := tqJSON(dig(policy, "spec", "validationActions")); got != `["Deny"]` {
		t.Errorf("adhar-batch-run-integrity-volcano's validationActions are %s, not [Deny] (Enforce)", got)
	}
}

// Each fail-closed policy has a webhook of its own (a policy with matchConditions is
// registered fine-grained), and the fail-open alert must count every one of them, or
// an override back to Ignore admits that kind of run unchecked and reads exactly like
// a quiet week.
func TestEveryFailClosedPolicyHasAFailOpenAlert(t *testing.T) {
	matcher := regexp.MustCompile(`apiserver_admission_webhook_fail_open_count\{[^}]*name=~"([^"]+)"`)
	var patterns []string
	// Each fail-closed policy's package carries its alert (design 0029 P5/P6: application/temporal rules.yaml).
	var docs []map[string]any
	for _, f := range []string{filepath.Join(queuePolicyDir(t), "manifests", "alerts.yaml"),
		filepath.Join(stackPackagesDir(t), "application", "temporal", "manifests", "platform", "rules.yaml")} {
		docs = append(docs, yamlDocs(t, f)...)
	}
	for _, doc := range docs {
		for _, g := range toSlice(dig(doc, "spec", "groups")) {
			for _, r := range toSlice(g.(map[string]any)["rules"]) {
				if m := matcher.FindStringSubmatch(toString(r.(map[string]any)["expr"])); m != nil {
					patterns = append(patterns, strings.ReplaceAll(m[1], `\\`, `\`))
				}
			}
		}
	}
	if len(patterns) == 0 {
		t.Fatal("core/adhar-batch alerts.yaml has no fail-open alert")
	}
	for _, name := range failClosedNames() {
		for _, failure := range []string{"ignore", "fail"} {
			// A CEL ValidatingPolicy's webhook (Kyverno 1.20 pkg/config
			// ValidatingPolicyWebhookName).
			webhook := "vpol.validate.kyverno.svc-" + failure + "-finegrained-" + name
			seen := false
			for _, p := range patterns {
				seen = seen || regexp.MustCompile("^(?:"+p+")$").MatchString(webhook)
			}
			if !seen {
				t.Errorf("no fail-open alert counts webhook %s, which Kyverno registers for the fail-closed policy %s", webhook, name)
			}
		}
	}
}
