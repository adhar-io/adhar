package adharplatform

// Kyverno 1.20 (chart 3.10.0) deleted the kyverno.io policy engine. A
// ClusterPolicy, Policy, ClusterCleanupPolicy, CleanupPolicy or kyverno.io
// PolicyException still applies — the CRDs stay installed and the API server
// stores it — but nothing evaluates it: the policy it describes enforces, mutates,
// generates and reports NOTHING, and nothing says so. Every policy the platform
// ships was converted to the policies.kyverno.io (CEL) types; these guards keep
// it that way and keep the chart's own gate for such leftovers switched on.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// legacyKyvernoKinds are the kyverno.io kinds the 1.20 engine no longer runs.
// GlobalContextEntry (kyverno.io/v2) is NOT among them: the CEL policies still
// read it through the globalContext library.
var legacyKyvernoKinds = map[string]bool{
	"ClusterPolicy":        true,
	"Policy":               true,
	"ClusterCleanupPolicy": true,
	"CleanupPolicy":        true,
	"PolicyException":      true,
}

// The two spellings a manifest, a composition template or a KCL program uses
// for an apiVersion in the legacy group: `apiVersion: kyverno.io/v1`,
// `"apiVersion": "kyverno.io/v2"`, `apiVersion = "kyverno.io/v1"`. The leading
// boundary keeps policies.kyverno.io/v1 out.
var (
	legacyAPIVersionLine = regexp.MustCompile(`(?:^|[\s{,"'])apiVersion["']?\s*[:=]\s*["']?kyverno\.io/v[0-9a-z]+`)
	kindLine             = regexp.MustCompile(`(?:^|[\s{,"'])kind["']?\s*[:=]\s*["']?([A-Za-z]+)`)
	commentLine          = regexp.MustCompile(`^\s*(#|//)`)
)

// legacyKyvernoObjects returns a description of every legacy kyverno.io policy
// object in content. It reads the text twice on purpose: as YAML (which also
// finds flow-style maps and objects embedded in string values — a provider-
// kubernetes manifest, a go-templating template) and line by line (which also
// finds them in files YAML cannot parse: Go-templated .tmpl files, KCL inside a
// Composition, a JSON fragment).
func legacyKyvernoObjects(content string) []string {
	return legacyKyvernoObjectsAt(content, 0)
}

func legacyKyvernoObjectsAt(content string, depth int) []string {
	var found []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			found = append(found, s)
		}
	}

	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			av, _ := x["apiVersion"].(string)
			kind, _ := x["kind"].(string)
			if strings.HasPrefix(av, "kyverno.io/") && legacyKyvernoKinds[kind] {
				name := ""
				if meta, ok := x["metadata"].(map[string]any); ok {
					name, _ = meta["name"].(string)
				}
				add(av + " " + kind + " " + name)
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		case string:
			// A string holding a manifest of its own. Not one that IS this
			// content (a plain scalar decodes to itself) and not without end.
			if depth < 4 && strings.TrimSpace(x) != strings.TrimSpace(content) &&
				strings.Contains(x, "kyverno.io/") && strings.Contains(x, "apiVersion") {
				for _, s := range legacyKyvernoObjectsAt(x, depth+1) {
					add(s)
				}
			}
		}
	}
	dec := yaml.NewDecoder(strings.NewReader(content))
	for {
		var doc any
		if err := dec.Decode(&doc); err != nil {
			break // end of input, or a template YAML cannot read: the line scan covers it
		}
		walk(doc)
	}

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
		// A kyverno.io apiVersion whose kind cannot be told is refused too: the
		// only kind of that group a platform package may ship is GlobalContextEntry.
		if kind != "GlobalContextEntry" {
			add(strings.TrimSpace(line) + " (kind " + kind + ")")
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
	var scanned int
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
			scanned++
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
	if scanned < 500 {
		t.Fatalf("scanned %d files; expected the whole stack and control plane", scanned)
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
		"cel":            "apiVersion: policies.kyverno.io/v1\nkind: ValidatingPolicy\nmetadata:\n  name: a\n",
		"cel exception":  "apiVersion: policies.kyverno.io/v1\nkind: PolicyException\nmetadata:\n  name: a\n",
		"global context": "apiVersion: kyverno.io/v2\nkind: GlobalContextEntry\nmetadata:\n  name: a\n",
		"comment":        "# was: apiVersion: kyverno.io/v1\napiVersion: policies.kyverno.io/v1\nkind: MutatingPolicy\n",
		"argo ignore":    "ignoreDifferences:\n- group: kyverno.io\n  kind: ClusterPolicy\n  jsonPointers: [/status]\n",
		"label":          "metadata:\n  labels:\n    generate.kyverno.io/policy-name: x\n",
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
