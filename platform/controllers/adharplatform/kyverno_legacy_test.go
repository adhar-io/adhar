package adharplatform

// Kyverno 1.20 (chart 3.10.0) deleted the kyverno.io policy engine. A
// ClusterPolicy, Policy, ClusterCleanupPolicy, CleanupPolicy or kyverno.io
// PolicyException still applies — the CRDs stay installed and the API server
// stores it — but nothing evaluates it: the policy it describes enforces, mutates,
// generates and reports NOTHING, and nothing says so. Every policy the platform
// ships was converted to the policies.kyverno.io (CEL) types; these guards keep
// it that way and keep the chart's own gate for such leftovers switched on.

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// legacyGroupKindsStillServed are the only kyverno.io kinds a package may ship:
// GlobalContextEntry (kyverno.io/v2), which the CEL policies still read through
// the globalContext library. Everything else in that group — ClusterPolicy,
// Policy, ClusterCleanupPolicy, CleanupPolicy, PolicyException, and a kind this
// scan cannot tell — is the engine 1.20 deleted.
var legacyGroupKindsStillServed = map[string]bool{"GlobalContextEntry": true}

// Every spelling a manifest, a composition template or a KCL program uses for an
// apiVersion in the legacy group: `apiVersion: kyverno.io/v1`,
// `"apiVersion": "kyverno.io/v2"`, `apiVersion = "kyverno.io/v1"`, a flow map.
// The leading boundary keeps policies.kyverno.io/v1 and cli.kyverno.io out.
var (
	legacyAPIVersionLine = regexp.MustCompile(`(?:^|[\s{,"'])apiVersion["']?\s*[:=]\s*["']?kyverno\.io/v[0-9a-z]+`)
	kindLine             = regexp.MustCompile(`(?:^|[\s{,"'])kind["']?\s*[:=]\s*["']?([A-Za-z]+)`)
	commentLine          = regexp.MustCompile(`^\s*(#|//)`)
)

// legacyKyvernoObjects returns every legacy kyverno.io object in content. It
// reads the TEXT, line by line, rather than parsing YAML: a Go-templated .tmpl, a
// KCL program inside a Composition, a manifest embedded in a provider-kubernetes
// Object or a go-templating string, and a JSON fragment all spell the apiVersion
// on a line of their own, and none of them is a YAML document this test could
// rely on parsing.
func legacyKyvernoObjects(content string) []string {
	var found []string
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if commentLine.MatchString(line) || !legacyAPIVersionLine.MatchString(line) {
			continue
		}
		// The kind sits beside the apiVersion: on the same line (flow style), or
		// within the same object a few lines either way. A stop at a document
		// separator or the next apiVersion keeps a neighbour's kind out.
		kind := ""
		if m := kindLine.FindStringSubmatch(strings.SplitN(line, "apiVersion", 2)[1]); m != nil {
			kind = m[1]
		}
		for j := i + 1; kind == "" && j < len(lines) && j <= i+40; j++ {
			if strings.HasPrefix(strings.TrimSpace(lines[j]), "---") || strings.Contains(lines[j], "apiVersion") {
				break
			}
			if m := kindLine.FindStringSubmatch(lines[j]); m != nil && !commentLine.MatchString(lines[j]) {
				kind = m[1]
			}
		}
		for j := i - 1; kind == "" && j >= 0 && j >= i-5; j-- {
			if strings.HasPrefix(strings.TrimSpace(lines[j]), "---") || strings.Contains(lines[j], "apiVersion") {
				break
			}
			if m := kindLine.FindStringSubmatch(lines[j]); m != nil && !commentLine.MatchString(lines[j]) {
				kind = m[1]
			}
		}
		if !legacyGroupKindsStillServed[kind] {
			found = append(found, strings.TrimSpace(line)+" (kind "+kind+")")
		}
	}
	return found
}

func TestNoLegacyKyvernoPolicyShips(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{
		filepath.Clean(filepath.Join(wd, "..", "..", "stack")),        // packages, environments, templates, ApplicationSets
		filepath.Clean(filepath.Join(wd, "..", "..", "controlplane")), // what CompliancePolicy / Policy compose
	}
	scanned := map[string]int{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == ".git" || n == "node_modules" || n == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			n := d.Name()
			if !(strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml") || strings.HasSuffix(n, ".tmpl") ||
				strings.HasSuffix(n, ".json") || strings.HasSuffix(n, ".k")) {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			scanned[root]++
			if !strings.Contains(string(raw), "kyverno.io/") {
				return nil
			}
			for _, obj := range legacyKyvernoObjects(string(raw)) {
				t.Errorf("%s: %s — Kyverno 1.20 stores this and enforces NOTHING; convert it to a policies.kyverno.io type (ValidatingPolicy, MutatingPolicy, GeneratingPolicy, ImageValidatingPolicy, DeletingPolicy, policies.kyverno.io/v1 PolicyException) with a policy-tests/ fixture", rel(t, path), obj)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", root, err)
		}
	}
	// Both trees, each in full: a root this walk silently skipped would pass.
	for root, least := range map[string]int{roots[0]: 1000, roots[1]: 100} {
		if scanned[root] < least {
			t.Errorf("scanned %d files under %s; expected at least %d", scanned[root], root, least)
		}
	}
}

// The detector itself, on every spelling the tree scan relies on it to catch,
// and on the CEL kinds and the one legacy-group kind it must let through.
func TestLegacyKyvernoDetectorSeesEverySpelling(t *testing.T) {
	legacy := map[string]string{
		"block":        "apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: a\n",
		"kind first":   "kind: Policy\napiVersion: kyverno.io/v1\nmetadata: {name: a, namespace: b}\n",
		"flow":         "items:\n- {apiVersion: kyverno.io/v2, kind: PolicyException, metadata: {name: a}}\n",
		"json":         `{"apiVersion": "kyverno.io/v2", "kind": "ClusterCleanupPolicy", "metadata": {"name": "a"}}`,
		"kcl":          "    _p = {\n        apiVersion = \"kyverno.io/v1\"\n        kind = \"ClusterPolicy\"\n    }\n",
		"embedded":     "spec:\n  forProvider:\n    manifest: |\n      apiVersion: kyverno.io/v2\n      kind: CleanupPolicy\n",
		"template":     "{{- if .Values.x }}\napiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: {{ .Values.name }}\n{{- end }}\n",
		"unknown kind": "apiVersion: kyverno.io/v1\nmetadata:\n  name: a\n",
	}
	for name, content := range legacy {
		if got := legacyKyvernoObjects(content); len(got) == 0 {
			t.Errorf("%s: a legacy kyverno.io object went unseen:\n%s", name, content)
		}
	}
	clean := map[string]string{
		"cel":                        "apiVersion: policies.kyverno.io/v1\nkind: ValidatingPolicy\nmetadata:\n  name: a\n",
		"cel exception":              "apiVersion: policies.kyverno.io/v1\nkind: PolicyException\nmetadata:\n  name: a\n",
		"global context":             "apiVersion: kyverno.io/v2\nkind: GlobalContextEntry\nmetadata:\n  name: a\n",
		"global context, kind first": "kind: GlobalContextEntry\napiVersion: kyverno.io/v2\nmetadata:\n  name: a\n",
		"global context, flow":       "entries:\n- {apiVersion: kyverno.io/v2, kind: GlobalContextEntry, metadata: {name: a}}\n",
		"comment":                    "# was: apiVersion: kyverno.io/v1\napiVersion: policies.kyverno.io/v1\nkind: MutatingPolicy\n",
		"argo ignore":                "ignoreDifferences:\n- group: kyverno.io\n  kind: ClusterPolicy\n  jsonPointers: [/status]\n",
		"label":                      "metadata:\n  labels:\n    generate.kyverno.io/policy-name: x\n",
	}
	for name, content := range clean {
		if got := legacyKyvernoObjects(content); len(got) != 0 {
			t.Errorf("%s: flagged %v in content that ships no legacy policy:\n%s", name, got, content)
		}
	}
}

// Chart 3.10.0 blocks an install or upgrade while legacy kyverno.io policy
// objects exist on the cluster: a render-time lookup (never evaluated here — the
// package is rendered with `helm template`) and a pre-install,pre-upgrade hook Job
// running `kyverno check-legacy-policies`, which Argo CD runs as a PreSync hook.
// That hook is what keeps a MIGRATING cluster on the 1.19 engine until Argo CD
// has pruned the ClusterPolicies the CEL policies replace, so it must stay on and
// must not be "acknowledged" away (values.yaml has the reasoning).
func TestKyvernoLegacyPolicyGateStaysOn(t *testing.T) {
	dir := filepath.Join(stackRoot(t), "packages", "security", "kyverno")
	raw, err := os.ReadFile(filepath.Join(dir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Upgrade struct {
			Acknowledge       *bool `yaml:"acknowledgeLegacyPoliciesNotEnforced"`
			LegacyPolicyCheck struct {
				Enabled *bool `yaml:"enabled"`
			} `yaml:"legacyPolicyCheck"`
			AllowLegacyPolicies *bool `yaml:"allowLegacyPolicies"`
		} `yaml:"upgrade"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if a := values.Upgrade.Acknowledge; a == nil || *a {
		t.Error("security/kyverno values.yaml must state upgrade.acknowledgeLegacyPoliciesNotEnforced: false — true lets the 1.20 engine replace 1.19 while legacy policies are still the only thing enforcing")
	}
	if e := values.Upgrade.LegacyPolicyCheck.Enabled; e == nil || !*e {
		t.Error("security/kyverno values.yaml must state upgrade.legacyPolicyCheck.enabled: true — the hook Job is the only half of the gate a `helm template` render keeps")
	}
	if values.Upgrade.AllowLegacyPolicies != nil {
		t.Error("upgrade.allowLegacyPolicies was removed in chart 3.10.0 (a true value fails the render)")
	}

	install := yamlDocs(t, filepath.Join(dir, "manifests", "install.yaml"))
	var job map[string]any
	for _, doc := range install {
		if doc["kind"] == "Job" && metaName(doc) == "kyverno-check-legacy-policies" {
			job = doc
		}
	}
	if job == nil {
		t.Fatal("manifests/install.yaml carries no kyverno-check-legacy-policies Job; regenerate it with generate-manifests.sh")
	}
	hook, _ := metaAnnotations(job)["helm.sh/hook"].(string)
	if !strings.Contains(hook, "pre-install") || !strings.Contains(hook, "pre-upgrade") {
		t.Errorf("kyverno-check-legacy-policies has helm.sh/hook %q; without pre-install/pre-upgrade Argo CD applies it as a plain Job instead of a PreSync gate", hook)
	}
	spec, _ := job["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)
	var args []string
	if len(containers) == 1 {
		c, _ := containers[0].(map[string]any)
		for _, a := range c["args"].([]any) {
			args = append(args, a.(string))
		}
	}
	if strings.Join(args, " ") != "check-legacy-policies" {
		t.Errorf("kyverno-check-legacy-policies runs %v, not the CLI's check-legacy-policies", args)
	}
}

// Kyverno 1.20 reports the CEL policies under their own SOURCE names, not the
// legacy engine's `kyverno` (kyverno 1.20 pkg/utils/report/source.go), and the
// Policy Reporter UI configures each source separately. The chart fills in
// `kyverno` and KyvernoValidatingPolicy when they are not named, but not the
// image-verification and mutation sources, so those would show warn/error engine
// noise and the "create PolicyException" button. Checked in the RENDERED UI
// config too, because values that were never regenerated configure nothing.
func TestPolicyReporterConfiguresTheCELReportSources(t *testing.T) {
	type source struct {
		Name       string `yaml:"name"`
		Exceptions *bool  `yaml:"exceptions"`
		Excludes   struct {
			Results []string `yaml:"results"`
		} `yaml:"excludes"`
	}
	check := func(where string, sources []source) {
		t.Helper()
		byName := map[string]source{}
		for _, s := range sources {
			byName[s.Name] = s
		}
		for _, want := range []string{"KyvernoValidatingPolicy", "KyvernoImageValidatingPolicy", "KyvernoMutatingPolicy"} {
			s, ok := byName[want]
			if !ok {
				t.Errorf("%s: no UI source %s; the results Kyverno 1.20 reports under it get the UI's defaults", where, want)
				continue
			}
			if s.Exceptions == nil || *s.Exceptions {
				t.Errorf("%s: source %s must set exceptions: false (exceptions ship from adhar-system through Git)", where, want)
			}
			if strings.Join(s.Excludes.Results, ",") != "warn,error" {
				t.Errorf("%s: source %s excludes %v, want [warn error] (engine noise, not findings)", where, want, s.Excludes.Results)
			}
		}
	}

	dir := filepath.Join(stackRoot(t), "packages", "security", "adhar-policy-reporter")
	raw, err := os.ReadFile(filepath.Join(dir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		UI struct {
			Sources []source `yaml:"sources"`
		} `yaml:"ui"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	check("values.yaml", values.UI.Sources)

	var rendered []source
	for _, doc := range yamlDocs(t, filepath.Join(dir, "manifests", "install.yaml")) {
		if doc["kind"] != "Secret" || metaName(doc) != "policy-reporter-ui-config" {
			continue
		}
		data, _ := doc["data"].(map[string]any)
		enc, _ := data["config.yaml"].(string)
		cfg, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			t.Fatalf("policy-reporter-ui-config: %v", err)
		}
		var ui struct {
			Sources []source `yaml:"sources"`
		}
		if err := yaml.Unmarshal(cfg, &ui); err != nil {
			t.Fatalf("policy-reporter-ui-config config.yaml: %v", err)
		}
		rendered = ui.Sources
	}
	if rendered == nil {
		t.Fatal("manifests/install.yaml has no policy-reporter-ui-config Secret with sources; run generate-manifests.sh")
	}
	check("manifests/install.yaml (rendered UI config)", rendered)
}

// The metrics the deleted engine exported went with it (kyverno 1.20 pkg/metrics
// has none of these names). A dashboard on them reads "no data"; a stat written
// `... or vector(0)` and an alert on `> 0` read as a platform with no policy
// failures at all. The CEL policies export one family per type instead:
// kyverno_{validating,image_validating,mutating,generating}_policy_results_total
// and ..._execution_duration_seconds, labelled `result` and per policy.
func TestNothingQueriesAMetricKyvernoNoLongerExports(t *testing.T) {
	removed := []string{
		"kyverno_policy_results_total",
		"kyverno_policy_execution_duration_seconds",
		"kyverno_policy_rule_info_total",
		"kyverno_policy_changes_total",
		"kyverno_cleanup_controller_deletedobjects_total",
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join("packages", "security", "kyverno", "manifests", "install.yaml")
	var scanned int
	for _, root := range []string{filepath.Join(wd, "..", "..", "stack"), filepath.Join(wd, "..", "..", "controlplane")} {
		root = filepath.Clean(root)
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == ".git" || n == "node_modules" || n == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			n := d.Name()
			if !(strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".tmpl") || strings.HasSuffix(n, ".json") ||
				strings.HasSuffix(n, ".py") || strings.HasSuffix(n, ".libsonnet") || strings.HasSuffix(n, ".jsonnet")) {
				return nil
			}
			// The chart's own commented-out example rules name engine metrics of
			// every vintage; they are not queried by anything.
			if strings.HasSuffix(path, install) {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			scanned++
			for _, m := range removed {
				if strings.Contains(string(raw), m) {
					t.Errorf("%s queries %s, which Kyverno 1.20 no longer exports; use the per-type CEL families (kyverno_validating_policy_results_total, ..., label `result`)", rel(t, path), m)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned < 1000 {
		t.Fatalf("scanned %d files; expected the whole stack and control plane", scanned)
	}
}
