package adharplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The shipped examples are the first thing anyone copies, and a field that is
// spelled wrong in one is invisible: the API server PRUNES unknown fields
// instead of rejecting them, so `kubectl apply` succeeds, the object comes back
// without the setting, and the platform quietly does something else. (Writing
// these examples produced exactly that: `nodeGroups`/`desiredSize` on a
// Cluster, where the schema says `nodePools`/`count`.)
//
// So the examples are checked against the real schemas: every XRD under
// platform/controlplane/configuration/xrd and every platform CRD under
// platform/controllers/resources.

const examplesAPIGroup = "platform.adhar.io/"

func examplesDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "examples"))
	if err != nil {
		t.Fatalf("resolving examples dir: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("examples dir %s: %v", dir, err)
	}
	return dir
}

// schemaForKind is the `spec` schema of every object the platform defines,
// keyed by kind, read from the XRDs and the CRDs themselves.
func schemaForKind(t *testing.T) map[string]map[string]interface{} {
	t.Helper()
	out := map[string]map[string]interface{}{}

	xrdDir := filepath.Join(controlPlaneDir(t), "xrd")
	entries, err := os.ReadDir(xrdDir)
	if err != nil {
		t.Fatalf("reading %s: %v", xrdDir, err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".xrd.yaml") {
			continue
		}
		for _, doc := range readYAMLDocs(t, filepath.Join(xrdDir, e.Name())) {
			if doc["kind"] != "CompositeResourceDefinition" {
				continue
			}
			kind, _ := dig(doc, "spec", "names", "kind").(string)
			versions, _ := dig(doc, "spec", "versions").([]interface{})
			if kind == "" || len(versions) == 0 {
				t.Fatalf("%s: XRD has no kind or no versions", e.Name())
			}
			v, _ := versions[0].(map[string]interface{})
			spec, _ := dig(v, "schema", "openAPIV3Schema", "properties", "spec").(map[string]interface{})
			if spec == nil {
				t.Fatalf("%s: XRD %s has no spec schema", e.Name(), kind)
			}
			out[kind] = spec
		}
	}

	crdDir, err := filepath.Abs(filepath.Join("..", "resources"))
	if err != nil {
		t.Fatalf("resolving CRD dir: %v", err)
	}
	crds, err := os.ReadDir(crdDir)
	if err != nil {
		t.Fatalf("reading %s: %v", crdDir, err)
	}
	for _, e := range crds {
		if !strings.HasPrefix(e.Name(), "platform.adhar.io_") {
			continue
		}
		for _, doc := range readYAMLDocs(t, filepath.Join(crdDir, e.Name())) {
			if doc["kind"] != "CustomResourceDefinition" {
				continue
			}
			kind, _ := dig(doc, "spec", "names", "kind").(string)
			versions, _ := dig(doc, "spec", "versions").([]interface{})
			if kind == "" || len(versions) == 0 {
				continue
			}
			v, _ := versions[0].(map[string]interface{})
			spec, _ := dig(v, "schema", "openAPIV3Schema", "properties", "spec").(map[string]interface{})
			if spec != nil {
				out[kind] = spec
			}
		}
	}
	return out
}

// exampleObjects returns every platform object in examples/, by kind.
func exampleObjects(t *testing.T) map[string][]string {
	t.Helper()
	byKind := map[string][]string{}
	entries, err := os.ReadDir(examplesDir(t))
	if err != nil {
		t.Fatalf("reading examples: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		for _, doc := range readYAMLDocs(t, filepath.Join(examplesDir(t), e.Name())) {
			api, _ := doc["apiVersion"].(string)
			kind, _ := doc["kind"].(string)
			if strings.HasPrefix(api, examplesAPIGroup) && kind != "" {
				byKind[kind] = append(byKind[kind], e.Name())
			}
		}
	}
	return byKind
}

// Every object the platform defines has an example. An API nobody can see an
// example of is an API nobody uses: this is the index a person reads before
// reaching for the schema.
func TestEveryPlatformObjectHasAnExample(t *testing.T) {
	schemas := schemaForKind(t)
	examples := exampleObjects(t)

	var missing []string
	for kind := range schemas {
		if len(examples[kind]) == 0 {
			missing = append(missing, kind)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("no example in examples/ for %d platform object(s): %s\n"+
			"Add one file per object — it is the first thing anyone copies.",
			len(missing), strings.Join(missing, ", "))
	}
}

// An example naming a kind the platform does not define is worse than none: it
// cannot be applied, and it sends the reader looking for a CRD that was renamed
// or removed.
func TestNoExampleNamesAKindThePlatformDoesNotDefine(t *testing.T) {
	schemas := schemaForKind(t)
	for kind, files := range exampleObjects(t) {
		if _, ok := schemas[kind]; !ok {
			t.Errorf("%s: kind %q is in the platform.adhar.io group but no XRD or CRD defines it",
				strings.Join(files, ", "), kind)
		}
	}
}

// The field-by-field check. Unknown fields are the dangerous case (they are
// pruned, silently); missing required fields are the loud one.
func TestExamplesMatchTheirSchema(t *testing.T) {
	schemas := schemaForKind(t)
	dir := examplesDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading examples: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		for _, doc := range readYAMLDocs(t, filepath.Join(dir, e.Name())) {
			api, _ := doc["apiVersion"].(string)
			kind, _ := doc["kind"].(string)
			if !strings.HasPrefix(api, examplesAPIGroup) || kind == "" {
				continue
			}
			schema, ok := schemas[kind]
			if !ok {
				continue // reported by TestNoExampleNamesAKindThePlatformDoesNotDefine
			}
			spec, _ := doc["spec"].(map[string]interface{})
			if spec == nil {
				t.Errorf("%s: %s has no spec", e.Name(), kind)
				continue
			}
			for _, problem := range checkAgainstSchema(spec, schema, "spec") {
				t.Errorf("%s (%s): %s", e.Name(), kind, problem)
			}
		}
	}
}

// checkAgainstSchema compares one object against one OpenAPI schema and returns
// human-readable problems.
//
// Two rules, and the reasons they are the two:
//
//   - A field the schema does not declare is PRUNED by the API server, so the
//     example reads as if it configured something it does not.
//   - A required field with no default is rejected at apply time.
//
// `spec.crossplane` is always allowed: Crossplane injects that stanza into every
// XR (composition selection, revision policy) and an XRD must never declare it,
// so it appears in examples and in no schema.
func checkAgainstSchema(value interface{}, schema map[string]interface{}, path string) []string {
	var problems []string
	if schema == nil {
		// No schema at all for this value — what the API server's pruning does
		// below an `additionalProperties: true` (a bool, not a schema): the key
		// is kept, but everything INSIDE an object value is pruned. Scalars
		// survive.
		return prunedBelow(value, path)
	}
	if preserve, _ := schema["x-kubernetes-preserve-unknown-fields"].(bool); preserve {
		return nil
	}
	// A value of the wrong type is refused for the WHOLE object (the
	// PlatformConfig example's `features: {aiGateway: "true"}` against a
	// boolean schema never applied, and nothing said so until 2026-12-26).
	if want, _ := schema["type"].(string); want != "" && !schemaTypeAccepts(schema, want, value) {
		return []string{fmt.Sprintf("%s is %s, the schema wants %s — the API server REFUSES the object",
			path, jsonTypeOf(value), want)}
	}

	switch v := value.(type) {
	case map[string]interface{}:
		props, _ := schema["properties"].(map[string]interface{})
		additional := schema["additionalProperties"]
		for key, child := range v {
			if path == "spec" && key == "crossplane" {
				continue
			}
			childSchema, declared := props[key].(map[string]interface{})
			switch {
			case declared:
				problems = append(problems, checkAgainstSchema(child, childSchema, path+"."+key)...)
			case additional != nil:
				// A free-form map (labels, tags, features): the keys are the
				// user's, only the value shape is constrained. A bare
				// `additionalProperties: true` constrains NOTHING inside the
				// value, which is exactly why the API server prunes it: free-form
				// content needs `x-kubernetes-preserve-unknown-fields: true`.
				as, _ := additional.(map[string]interface{})
				problems = append(problems, checkAgainstSchema(child, as, path+"."+key)...)
			default:
				// Not declared, no additionalProperties, no preserve-unknown-fields:
				// pruned — also when the object declares no properties at all.
				problems = append(problems, fmt.Sprintf(
					"%s.%s is not in the schema — the API server would PRUNE it, so this example "+
						"would apply cleanly and configure nothing", path, key))
			}
		}
		// Required, unless the schema defaults it (the API server defaults
		// before it validates, which is why e.g. a required-but-defaulted
		// compositionSelector may be omitted).
		required, _ := schema["required"].([]interface{})
		for _, r := range required {
			name, _ := r.(string)
			if name == "" {
				continue
			}
			if _, present := v[name]; present {
				continue
			}
			if sub, ok := props[name].(map[string]interface{}); ok {
				if _, hasDefault := sub["default"]; hasDefault {
					continue
				}
			}
			if path == "spec" && name == "crossplane" {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s.%s is required and missing", path, name))
		}
	case []interface{}:
		items, _ := schema["items"].(map[string]interface{})
		for i, item := range v {
			problems = append(problems, checkAgainstSchema(item, items, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return problems
}

// schemaTypeAccepts reports whether value has the OpenAPI type want. Numbers
// arrive from YAML as float64 or int; an integer must be integral.
func schemaTypeAccepts(schema map[string]interface{}, want string, value interface{}) bool {
	if value == nil {
		nullable, _ := schema["nullable"].(bool)
		return nullable
	}
	if intOrString, _ := schema["x-kubernetes-int-or-string"].(bool); intOrString {
		switch value.(type) {
		case string, int, int64, float64:
			return true
		}
		return false
	}
	switch want {
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "object":
		_, ok := value.(map[string]interface{})
		return ok
	case "array":
		_, ok := value.([]interface{})
		return ok
	case "integer":
		switch n := value.(type) {
		case int, int64:
			return true
		case float64:
			return n == float64(int64(n))
		}
		return false
	case "number":
		switch value.(type) {
		case int, int64, float64:
			return true
		}
		return false
	}
	return true
}

func jsonTypeOf(value interface{}) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case map[string]interface{}:
		return "an object"
	case []interface{}:
		return "an array"
	case int, int64, float64:
		return "a number"
	}
	return fmt.Sprintf("%T", value)
}

// prunedBelow reports what the API server drops from a value it has no schema
// for: every key of an object (and of objects inside arrays). Scalars are kept.
func prunedBelow(value interface{}, path string) []string {
	var problems []string
	switch v := value.(type) {
	case map[string]interface{}:
		for key := range v {
			problems = append(problems, fmt.Sprintf(
				"%s.%s is below a schema that does not describe it (additionalProperties: true is not "+
					"x-kubernetes-preserve-unknown-fields) — the API server would PRUNE it", path, key))
		}
	case []interface{}:
		for i, item := range v {
			problems = append(problems, prunedBelow(item, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return problems
}
