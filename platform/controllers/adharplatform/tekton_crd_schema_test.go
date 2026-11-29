package adharplatform

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	sigsyaml "sigs.k8s.io/yaml"
)

// tektonCRDVersion is one served version of one Tekton CRD the stack installs:
// the schema the apiserver validates and prunes against.
type tektonCRDVersion struct {
	served     bool
	structural *structuralschema.Structural
	// open is true when the root (or its spec) preserves unknown fields with no
	// declared properties: the shape Tekton Triggers still ships, against which
	// nothing can be checked.
	open bool
}

// tektonCRDSchemas reads every tekton.dev / triggers.tekton.dev CRD out of the
// Tekton package's install.yaml, keyed "group/version/Kind".
func tektonCRDSchemas(t *testing.T) map[string]*tektonCRDVersion {
	t.Helper()
	out := map[string]*tektonCRDVersion{}
	raw := readStackFile(t, "application/tekton/manifests/install.yaml")
	for _, doc := range strings.Split(raw, "\n---\n") {
		if !strings.Contains(doc, "kind: CustomResourceDefinition") {
			continue
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := sigsyaml.Unmarshal([]byte(doc), &crd); err != nil {
			t.Fatalf("install.yaml carries a CRD that does not decode: %v", err)
		}
		if crd.Kind != "CustomResourceDefinition" || !strings.HasSuffix(crd.Spec.Group, "tekton.dev") {
			continue
		}
		for _, v := range crd.Spec.Versions {
			key := crd.Spec.Group + "/" + v.Name + "/" + crd.Spec.Names.Kind
			entry := &tektonCRDVersion{served: v.Served}
			if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
				t.Fatalf("%s publishes no schema", key)
			}
			internal := &apiextensions.JSONSchemaProps{}
			if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, internal, nil); err != nil {
				t.Fatalf("%s: schema does not convert: %v", key, err)
			}
			structural, err := structuralschema.NewStructural(internal)
			if err != nil {
				t.Fatalf("%s: schema is not structural: %v", key, err)
			}
			entry.structural = structural
			spec, hasSpec := internal.Properties["spec"]
			entry.open = len(internal.Properties) == 0 || (hasSpec && len(spec.Properties) == 0)
			out[key] = entry
		}
	}
	return out
}

// tektonTypeProblems walks a JSON-shaped value against a structural schema and
// reports what the apiserver's schema validation would: a value of the wrong
// type, a missing required property, a value outside an enum. It is written
// here, over the structural schema, because the apiserver's own validator
// (apiextensions-apiserver/pkg/apiserver/validation) pulls k8s.io/apiserver
// into the module for the sake of one test. Value constraints beyond these
// (patterns, min/max, CEL rules) are not evaluated; Tekton's CRDs declare none
// on the fields this stack sets.
func tektonTypeProblems(x any, s *structuralschema.Structural, path string, root bool) (out []string) {
	if s == nil {
		return nil
	}
	at := func(msg string) string {
		if path == "" {
			return "<root>: " + msg
		}
		return path + ": " + msg
	}
	if x == nil {
		if !s.Nullable && s.Type != "" {
			out = append(out, at("null where the schema wants "+s.Type))
		}
		return out
	}
	if s.XIntOrString {
		switch v := x.(type) {
		case string:
		case float64:
			if v != float64(int64(v)) {
				out = append(out, at("int-or-string given a fraction"))
			}
		default:
			out = append(out, at(fmt.Sprintf("int-or-string given %T", x)))
		}
		return out
	}
	if s.ValueValidation != nil && len(s.ValueValidation.Enum) > 0 {
		ok := false
		for _, e := range s.ValueValidation.Enum {
			if fmt.Sprint(e.Object) == fmt.Sprint(x) {
				ok = true
			}
		}
		if !ok {
			out = append(out, at(fmt.Sprintf("%v is not one of the allowed values", x)))
		}
	}
	switch s.Type {
	case "object":
		m, ok := x.(map[string]any)
		if !ok {
			return append(out, at(fmt.Sprintf("must be an object, got %T", x)))
		}
		if s.ValueValidation != nil {
			for _, req := range s.ValueValidation.Required {
				if _, has := m[req]; !has {
					out = append(out, at("missing required field "+req))
				}
			}
		}
		for k, v := range m {
			if root && (k == "metadata" || k == "apiVersion" || k == "kind") {
				continue
			}
			if prop, declared := s.Properties[k]; declared {
				out = append(out, tektonTypeProblems(v, &prop, path+"."+k, false)...)
			} else if s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil {
				out = append(out, tektonTypeProblems(v, s.AdditionalProperties.Structural, path+"."+k, false)...)
			}
		}
	case "array":
		l, ok := x.([]any)
		if !ok {
			return append(out, at(fmt.Sprintf("must be an array, got %T", x)))
		}
		for i, v := range l {
			out = append(out, tektonTypeProblems(v, s.Items, fmt.Sprintf("%s[%d]", path, i), false)...)
		}
	case "string":
		if _, ok := x.(string); !ok {
			out = append(out, at(fmt.Sprintf("must be a string, got %T (%v)", x, x)))
		}
	case "boolean":
		if _, ok := x.(bool); !ok {
			out = append(out, at(fmt.Sprintf("must be a boolean, got %T (%v)", x, x)))
		}
	case "integer":
		if v, ok := x.(float64); !ok || v != float64(int64(v)) {
			out = append(out, at(fmt.Sprintf("must be an integer, got %T (%v)", x, x)))
		}
	case "number":
		if _, ok := x.(float64); !ok {
			out = append(out, at(fmt.Sprintf("must be a number, got %T (%v)", x, x)))
		}
	}
	return out
}

// checkAgainstTektonCRD does what the apiserver does to a Tekton object on a
// server-side apply: validate it against the version's schema, and refuse any
// field the schema does not declare. It returns one line per problem.
func checkAgainstTektonCRD(schemas map[string]*tektonCRDVersion, obj map[string]any) (problems []string, checked bool) {
	apiVersion, _ := obj["apiVersion"].(string)
	kind, _ := obj["kind"].(string)
	group, _, ok := strings.Cut(apiVersion, "/")
	if !ok || !strings.HasSuffix(group, "tekton.dev") {
		return nil, false
	}
	entry, known := schemas[apiVersion+"/"+kind]
	if !known {
		return []string{fmt.Sprintf("%s %s is not a kind/version the pinned Tekton installs", apiVersion, kind)}, true
	}
	if !entry.served {
		return []string{fmt.Sprintf("%s %s is no longer served", apiVersion, kind)}, true
	}
	if entry.open {
		return nil, false
	}
	problems = append(problems, tektonTypeProblems(obj, entry.structural, "", true)...)
	// Pruning mutates, so it runs on a copy; the paths it removes are exactly
	// the ones a server-side apply rejects with "field not declared in schema".
	buf, _ := json.Marshal(obj)
	var clone map[string]any
	_ = json.Unmarshal(buf, &clone)
	for _, p := range pruning.PruneWithOptions(clone, entry.structural, true, structuralschema.UnknownFieldPathOptions{TrackUnknownFieldPaths: true}) {
		problems = append(problems, p+": field not declared in schema")
	}
	return problems, true
}

// tektonHeredoc matches a shell here-document: `<<EOF … EOF`, quoted or not.
var tektonHeredoc = regexp.MustCompile(`(?s)<<-?\s*['"]?(\w+)['"]?\n(.*?)\n[ \t]*(\w+)[ \t]*(?:\n|$)`)

// tektonShellVar matches a shell expansion a hook script substitutes before it
// hands the manifest to kubectl: ${lib}.
var tektonShellVar = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

// tektonManifestsInScripts finds the Tekton manifests a document's SCRIPTS
// create (`kubectl create -f - <<EOF`), wherever in the document the script
// sits. The bootstrap release hook queues its PipelineRuns that way, and a
// PipelineRun the apiserver refuses there is a hook Job that fails its sync.
func tektonManifestsInScripts(v any, found *[]map[string]any) {
	switch x := v.(type) {
	case map[string]any:
		for _, c := range x {
			tektonManifestsInScripts(c, found)
		}
	case []any:
		for _, c := range x {
			tektonManifestsInScripts(c, found)
		}
	case string:
		if !strings.Contains(x, "tekton.dev/") {
			return
		}
		for _, m := range tektonHeredoc.FindAllStringSubmatch(x, -1) {
			if m[1] != m[3] || !strings.Contains(m[2], "tekton.dev/") {
				continue
			}
			var obj map[string]any
			body := tektonShellVar.ReplaceAllString(m[2], "x")
			if err := sigsyaml.Unmarshal([]byte(body), &obj); err == nil && obj != nil {
				*found = append(*found, obj)
			}
		}
	}
}

// tektonObjectsIn decodes every YAML document of a file into JSON-shaped maps
// and also yields the tekton.dev objects that are created LATER from it: the
// ones a TriggerTemplate stamps out (spec.resourcetemplates, applied by the
// EventListener, where a refusal is a webhook that answered 202 and started
// nothing) and the ones a script hands to kubectl.
func tektonObjectsIn(t *testing.T, path string) (objs []map[string]any, labels []string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, raw := range strings.Split(string(b), "\n---") {
		if !strings.Contains(raw, "tekton.dev/") {
			continue
		}
		var doc map[string]any
		if err := sigsyaml.Unmarshal([]byte(raw), &doc); err != nil || doc == nil {
			continue
		}
		name := fmt.Sprint(dig(doc, "metadata", "name"))
		label := fmt.Sprintf("%s doc %d %v/%s", filepath.Base(path), i, doc["kind"], name)
		objs, labels = append(objs, doc), append(labels, label)
		if doc["kind"] == "TriggerTemplate" {
			templates, _ := dig(doc, "spec", "resourcetemplates").([]any)
			for j, rt := range templates {
				if m, ok := rt.(map[string]any); ok {
					objs = append(objs, m)
					labels = append(labels, fmt.Sprintf("%s resourcetemplates[%d] %v", label, j, m["kind"]))
				}
			}
		}
		var scripted []map[string]any
		tektonManifestsInScripts(doc, &scripted)
		for j, m := range scripted {
			objs = append(objs, m)
			labels = append(labels, fmt.Sprintf("%s script manifest %d %v", label, j, m["kind"]))
		}
	}
	return objs, labels
}

// Since Tekton Pipelines v0.70.0 the tekton.dev CRDs carry STRUCTURAL schemas
// (the platform moved from v0.65.0 to v1.18.0 on 2026-11-27). Before that the
// CRDs were `x-kubernetes-preserve-unknown-fields` roots and only Tekton's
// webhook judged an object; now the apiserver validates every field's type and
// Argo CD's server-side apply rejects a manifest that carries a field the
// schema does not declare — for the whole Application, which then syncs
// nothing (the same blast radius as the `resources` vs `computeResources`
// slip of 2026-10-22). A PipelineRun stamped out of a TriggerTemplate fails
// later and quieter: the EventListener answers the push with 202 and no run
// appears.
//
// So every Tekton object this stack ships — and every one its TriggerTemplates
// will create — is checked here against the CRDs install.yaml carries, the way
// the apiserver would: schema validation plus "no undeclared field".
func TestEveryShippedTektonObjectFitsItsCRDSchema(t *testing.T) {
	schemas := tektonCRDSchemas(t)
	for _, must := range []string{"tekton.dev/v1/Task", "tekton.dev/v1/Pipeline", "tekton.dev/v1/PipelineRun", "tekton.dev/v1/TaskRun"} {
		entry, ok := schemas[must]
		if !ok {
			t.Fatalf("install.yaml no longer carries %s (found %d Tekton CRD versions)", must, len(schemas))
		}
		if entry.open {
			t.Fatalf("%s is schemaless again: this guard would check nothing. If Tekton really dropped its "+
				"structural schemas, TestNoIgnoreDifferencesReachIntoASchemalessCRD is the guard that matters again", must)
		}
	}

	roots := []string{
		filepath.Join(stackRoot(t), "packages"),
		filepath.Join(stackRoot(t), "..", "controlplane", "configuration"),
		filepath.Join(stackRoot(t), "..", "..", "examples"),
	}
	checkedByKind := map[string]int{}
	var failures []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml") {
				return nil
			}
			if strings.HasSuffix(path, filepath.Join("application", "tekton", "manifests", "install.yaml")) {
				return nil
			}
			objs, labels := tektonObjectsIn(t, path)
			for i, obj := range objs {
				problems, checked := checkAgainstTektonCRD(schemas, obj)
				if !checked {
					continue
				}
				checkedByKind[fmt.Sprintf("%v %v", obj["apiVersion"], obj["kind"])]++
				for _, p := range problems {
					failures = append(failures, labels[i]+": "+p)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(failures)
	for _, f := range failures {
		t.Error(f)
	}
	// The stack ships 34 Tasks, 14 Pipelines, the four PipelineRuns its
	// TriggerTemplates stamp out and the one the release hook's script creates
	// (2026-11-27); a walk that finds a handful is a walk that broke.
	if checkedByKind["tekton.dev/v1 Task"] < 30 || checkedByKind["tekton.dev/v1 Pipeline"] < 10 || checkedByKind["tekton.dev/v1 PipelineRun"] < 5 {
		t.Fatalf("checked too few Tekton objects to mean anything: %v", checkedByKind)
	}
	t.Logf("checked against the pinned CRD schemas: %v", checkedByKind)
}

// The guard above is only as good as its two halves, so each is shown to bite:
// a field the schema does not declare, and a declared field of the wrong type.
func TestTektonSchemaCheckCatchesWhatTheAPIServerWould(t *testing.T) {
	schemas := tektonCRDSchemas(t)
	task := func(step map[string]any) map[string]any {
		return map[string]any{
			"apiVersion": "tekton.dev/v1", "kind": "Task",
			"metadata": map[string]any{"name": "probe"},
			"spec":     map[string]any{"steps": []any{step}},
		}
	}
	good, checked := checkAgainstTektonCRD(schemas, task(map[string]any{
		"name": "s", "image": "busybox",
		"computeResources": map[string]any{"requests": map[string]any{"cpu": "100m"}},
	}))
	if !checked || len(good) != 0 {
		t.Fatalf("a valid Task was refused (checked=%v): %v", checked, good)
	}
	undeclared, _ := checkAgainstTektonCRD(schemas, task(map[string]any{
		"name": "s", "image": "busybox",
		"resources": map[string]any{"requests": map[string]any{"cpu": "100m"}},
	}))
	if len(undeclared) == 0 || !strings.Contains(strings.Join(undeclared, "\n"), "not declared in schema") {
		t.Errorf("a v1 step with `resources` (not a v1 field) passed: %v", undeclared)
	}
	wrongType, _ := checkAgainstTektonCRD(schemas, task(map[string]any{"name": "s", "image": "busybox", "args": "not-a-list"}))
	if len(wrongType) == 0 {
		t.Error("a step whose args is a string, not a list, passed")
	}
	gone, checked := checkAgainstTektonCRD(schemas, map[string]any{
		"apiVersion": "tekton.dev/v1beta1", "kind": "ClusterTask", "metadata": map[string]any{"name": "x"},
	})
	if !checked || len(gone) == 0 {
		t.Error("ClusterTask (removed in Tekton Pipelines v1.0.0) was accepted")
	}
}

// The Pipeline XR's composition (compositions/pipeline/tekton.yaml) writes its
// Tekton objects in KCL, where no YAML walk can see them, and still in
// tekton.dev/v1beta1. v1beta1 is served by the pinned release but it is the
// version Tekton will stop serving next (ClusterTask went in v1.0.0); when it
// does, the composition must move first, or every Pipeline XR composes objects
// the apiserver no longer knows.
func TestPipelineCompositionEmitsServedTektonVersions(t *testing.T) {
	schemas := tektonCRDSchemas(t)
	dir := filepath.Join(stackRoot(t), "..", "controlplane", "configuration", "compositions", "pipeline")
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no pipeline compositions under %s (%v)", dir, err)
	}
	kcl := regexp.MustCompile(`apiVersion = "((?:triggers\.)?tekton\.dev/[a-z0-9]+)"\s*\n\s*kind = "(\w+)"`)
	inline := regexp.MustCompile(`apiVersion: ((?:triggers\.)?tekton\.dev/[a-z0-9]+)\\n" \+\s*\n\s*"kind: (\w+)`)
	seen := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, re := range []*regexp.Regexp{kcl, inline} {
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				seen++
				entry, ok := schemas[m[1]+"/"+m[2]]
				if !ok || !entry.served {
					t.Errorf("%s emits %s %s, which the pinned Tekton does not serve", filepath.Base(f), m[1], m[2])
				}
			}
		}
	}
	if seen < 6 {
		t.Fatalf("found only %d Tekton objects in the pipeline compositions; the patterns no longer match", seen)
	}

	// The shapes that composition emits, checked against the v1beta1 schemas:
	// a Pipeline of inline taskSpecs with a finally, and a PipelineRun that
	// still uses the v1beta1-only `timeout` and `serviceAccountName`.
	for _, obj := range []map[string]any{
		{
			"apiVersion": "tekton.dev/v1beta1", "kind": "Pipeline", "metadata": map[string]any{"name": "p"},
			"spec": map[string]any{
				"tasks": []any{map[string]any{"name": "build", "taskSpec": map[string]any{"steps": []any{map[string]any{
					"name": "step-0", "image": "alpine:latest", "command": []any{"/bin/sh"},
					"env": []any{map[string]any{"name": "K", "value": "v"}},
				}}}}},
				"finally": []any{map[string]any{"name": "cleanup", "taskSpec": map[string]any{"steps": []any{map[string]any{
					"name": "cleanup", "image": "alpine:latest", "command": []any{"/bin/sh"}, "args": []any{"-c", "echo done"},
				}}}}},
			},
		},
		{
			"apiVersion": "tekton.dev/v1beta1", "kind": "PipelineRun", "metadata": map[string]any{"generateName": "p-"},
			"spec": map[string]any{"pipelineRef": map[string]any{"name": "p"}, "timeout": "1800s", "serviceAccountName": "tekton-pipeline"},
		},
	} {
		problems, checked := checkAgainstTektonCRD(schemas, obj)
		if !checked || len(problems) != 0 {
			t.Errorf("%v %v as the pipeline composition writes it (checked=%v): %v", obj["apiVersion"], obj["kind"], checked, problems)
		}
	}
}
