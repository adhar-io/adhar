package adharplatform

// Guards for the External Secrets Operator package
// (platform/stack/packages/security/external-secrets), written with the
// v2.10.0 → v2.15.0 bump of 2026-11-27.
//
// Almost every package reads its credentials through ESO — 139 ExternalSecrets,
// 100 Password generators, the `keycloak` / `gitea` / `vault` ClusterSecretStores
// — so an operator bump that drops an API version, removes a field or changes
// what a missing source means does not fail in this package: it fails as some
// other package's pod sitting in CreateContainerConfigError. These tests read
// the operator's rendered CRDs and hold every consumer in the stack against
// them, offline.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

const esoPackageDir = "packages/security/external-secrets"

func esoInstallManifest(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stackRoot(t), esoPackageDir, "manifests", "install.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// esoServedAPIs returns "group/version/Kind" → openAPIV3Schema for every
// SERVED version of every CRD the package installs.
func esoServedAPIs(t *testing.T) map[string]map[string]interface{} {
	t.Helper()
	served := map[string]map[string]interface{}{}
	for _, chunk := range strings.Split(esoInstallManifest(t), "\n---") {
		if !strings.Contains(chunk, "kind: CustomResourceDefinition") {
			continue
		}
		var crd map[string]interface{}
		if err := sigsyaml.Unmarshal([]byte(chunk), &crd); err != nil {
			t.Fatalf("parsing a CRD in install.yaml: %v", err)
		}
		if crd["kind"] != "CustomResourceDefinition" {
			continue
		}
		group, _ := dig(crd, "spec", "group").(string)
		kind, _ := dig(crd, "spec", "names", "kind").(string)
		versions, _ := dig(crd, "spec", "versions").([]interface{})
		for _, raw := range versions {
			v, _ := raw.(map[string]interface{})
			if v["served"] != true {
				continue
			}
			schema, _ := dig(v, "schema", "openAPIV3Schema").(map[string]interface{})
			if schema == nil {
				t.Fatalf("%s %s %v is served without a schema", group, kind, v["name"])
			}
			served[fmt.Sprintf("%s/%v/%s", group, v["name"], kind)] = schema
		}
	}
	// The three every package depends on. If these are missing the parse is
	// wrong, and an empty map would make every check below pass vacuously.
	for _, must := range []string{
		"external-secrets.io/v1/ExternalSecret",
		"external-secrets.io/v1/ClusterSecretStore",
		"generators.external-secrets.io/v1alpha1/Password",
	} {
		if _, ok := served[must]; !ok {
			t.Fatalf("install.yaml does not serve %s (found %d served APIs) — the stack cannot run on this operator version", must, len(served))
		}
	}
	return served
}

// esoSchemaProblems holds a value against a CRD schema node the way the API
// server's structural validation would, for the failures an operator bump can
// introduce: a field the schema no longer defines, a value outside an enum, a
// required field left out (one the schema defaults is not missing), a value of
// the wrong shape. CEL rules are not evaluated.
func esoSchemaProblems(path string, value interface{}, schema map[string]interface{}) []string {
	if schema["x-kubernetes-int-or-string"] == true {
		return nil
	}
	var problems []string
	if enum, ok := schema["enum"].([]interface{}); ok {
		found := false
		for _, e := range enum {
			if e == value {
				found = true
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("%s: %v is not one of %v", path, value, enum))
		}
	}
	switch schema["type"] {
	case "object":
		obj, ok := value.(map[string]interface{})
		if !ok {
			return append(problems, fmt.Sprintf("%s: expected an object, got %T", path, value))
		}
		props, _ := schema["properties"].(map[string]interface{})
		additional, hasAdditional := schema["additionalProperties"].(map[string]interface{})
		open := schema["x-kubernetes-preserve-unknown-fields"] == true || schema["additionalProperties"] == true
		for _, r := range toSlice(schema["required"]) {
			name := fmt.Sprint(r)
			if _, set := obj[name]; set {
				continue
			}
			if p, _ := props[name].(map[string]interface{}); p != nil {
				if _, defaulted := p["default"]; defaulted {
					continue
				}
			}
			problems = append(problems, fmt.Sprintf("%s.%s: required and not set", path, name))
		}
		for k, v := range obj {
			child := path + "." + k
			switch p, defined := props[k].(map[string]interface{}); {
			case defined:
				problems = append(problems, esoSchemaProblems(child, v, p)...)
			case hasAdditional:
				problems = append(problems, esoSchemaProblems(child, v, additional)...)
			case open:
				// free-form (x-kubernetes-preserve-unknown-fields)
			default:
				problems = append(problems, fmt.Sprintf("%s: not a field the CRD defines — the API server drops or rejects it", child))
			}
		}
	case "array":
		items, ok := value.([]interface{})
		if !ok {
			return append(problems, fmt.Sprintf("%s: expected a list, got %T", path, value))
		}
		itemSchema, _ := schema["items"].(map[string]interface{})
		for i, item := range items {
			if itemSchema != nil {
				problems = append(problems, esoSchemaProblems(fmt.Sprintf("%s[%d]", path, i), item, itemSchema)...)
			}
		}
	case "string":
		if _, ok := value.(string); !ok {
			problems = append(problems, fmt.Sprintf("%s: expected a string, got %T (%v)", path, value, value))
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			problems = append(problems, fmt.Sprintf("%s: expected a boolean, got %T (%v)", path, value, value))
		}
	case "integer", "number":
		if _, ok := value.(float64); !ok {
			problems = append(problems, fmt.Sprintf("%s: expected a number, got %T (%v)", path, value, value))
		}
	}
	return problems
}

// esoConsumerFiles is every file that can carry an ESO object: the packages,
// the control-plane compositions (which emit them from Go templates), the
// bootstrap resources and the rendered composition goldens.
func esoConsumerFiles(t *testing.T) []string {
	t.Helper()
	platformDir := filepath.Dir(stackRoot(t))
	var files []string
	for _, root := range []string{
		filepath.Join(stackRoot(t), "packages"),
		filepath.Join(platformDir, "controlplane", "configuration"),
		filepath.Join(platformDir, "controllers", "adharplatform", "resources"),
		filepath.Join(platformDir, "controllers", "adharplatform", "testdata"),
	} {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, filepath.Join("external-secrets", "manifests", "install.yaml")) {
				return nil // the operator itself, not a consumer
			}
			if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yaml.tmpl") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", root, err)
		}
	}
	return files
}

// The pin lives in four places — the generator, the marketplace contract, the
// chart label and the image tag — and only the last one is what a cluster
// runs. Bumping CHART_VERSION without regenerating (or the reverse) leaves a
// repository that says one version and ships another; that drift, not any
// value, was the Argo CD 30s/120s bug.
func TestExternalSecretsVersionPinsAgree(t *testing.T) {
	dir := filepath.Join(stackRoot(t), esoPackageDir)
	gen, err := os.ReadFile(filepath.Join(dir, "generate-manifests.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^CHART_VERSION="([0-9.]+)"$`).FindStringSubmatch(string(gen))
	if m == nil {
		t.Fatal("generate-manifests.sh no longer pins CHART_VERSION")
	}
	want := m[1]

	contract, err := os.ReadFile(filepath.Join(dir, "adhar-package.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if c := regexp.MustCompile(`(?m)^version: "([^"]+)"$`).FindStringSubmatch(string(contract)); c == nil || c[1] != want {
		t.Errorf("adhar-package.yaml version %v, generator pins %s", c, want)
	}

	install := esoInstallManifest(t)
	charts := regexp.MustCompile(`helm\.sh/chart: external-secrets-(\S+)`).FindAllStringSubmatch(install, -1)
	images := regexp.MustCompile(`image: \S*external-secrets/external-secrets:v(\S+)`).FindAllStringSubmatch(install, -1)
	if len(charts) == 0 || len(images) != 3 {
		t.Fatalf("install.yaml: %d chart labels and %d operator images (want controller, webhook and cert-controller)", len(charts), len(images))
	}
	for _, c := range charts {
		if c[1] != want {
			t.Errorf("install.yaml was rendered from chart %s, generator pins %s — re-run generate-manifests.sh", c[1], want)
			break
		}
	}
	for _, i := range images {
		if i[1] != want {
			t.Errorf("install.yaml runs image v%s, generator pins %s — re-run generate-manifests.sh", i[1], want)
		}
	}
}

// esoAPIVersionRef finds an External Secrets `apiVersion` in every syntax the
// stack writes one in. YAML (`apiVersion: external-secrets.io/v1`) is most of
// them, but not all: the secrets composition is KCL
// (`apiVersion = "external-secrets.io/v1"`) and the weekly rotation Operation
// builds its ExternalSecret as a Python dict
// (`"apiVersion": "external-secrets.io/v1"`). A scan that only knew the YAML
// form passed with either of those two moved to an unserved version.
var esoAPIVersionRef = regexp.MustCompile(`["']?apiVersion["']?\s*[:=]\s*["']?((?:generators\.)?external-secrets\.io/[a-z0-9]+)`)

func TestTheAPIVersionScanSeesEverySyntaxTheStackWrites(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{`apiVersion: external-secrets.io/v1`, "external-secrets.io/v1"},
		{`  generatorRef: {apiVersion: generators.external-secrets.io/v1alpha1, kind: Password, name: x}`, "generators.external-secrets.io/v1alpha1"},
		{`    apiVersion: "external-secrets.io/v1"`, "external-secrets.io/v1"},
		{`    apiVersion = "external-secrets.io/v1beta1"`, "external-secrets.io/v1beta1"},
		{`    "apiVersion": "external-secrets.io/v1beta1",`, "external-secrets.io/v1beta1"},
		{`# see https://external-secrets.io/v0.4.1/spec/`, ""},
		{`  - apiGroups: ["external-secrets.io"]`, ""},
	} {
		got := ""
		if m := esoAPIVersionRef.FindStringSubmatch(tc.line); m != nil {
			got = m[1]
		}
		if got != tc.want {
			t.Errorf("%q: found %q, want %q", tc.line, got, tc.want)
		}
	}
}

// Every `apiVersion` any consumer writes must be one the installed operator
// SERVES. This is a text scan on purpose: compositions emit ExternalSecrets
// from Go templates, KCL and Python, and reference generators inline
// (`generatorRef: {apiVersion: generators.external-secrets.io/v1alpha1, …}`),
// and none of that parses as a Kubernetes object. An unserved version is
// refused at apply time for objects, and for a generatorRef it fails later and
// quieter — the ExternalSecret is accepted and never produces its Secret.
func TestTheStackOnlyUsesExternalSecretsAPIVersionsTheOperatorServes(t *testing.T) {
	servedVersions := map[string]bool{} // "group/version"
	for key := range esoServedAPIs(t) {
		servedVersions[key[:strings.LastIndex(key, "/")]] = true
	}
	ref := esoAPIVersionRef
	seen := 0
	for _, f := range esoConsumerFiles(t) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ref.FindAllStringSubmatch(string(raw), -1) {
			seen++
			if !servedVersions[m[1]] {
				t.Errorf("%s uses %s, which the installed External Secrets Operator does not serve", rel(t, f), m[1])
			}
		}
	}
	if seen < 200 {
		t.Fatalf("found only %d External Secrets apiVersion references; the scan is not seeing the stack", seen)
	}
}

// Every ESO object the stack ships as plain YAML must be one the installed
// operator's CRD accepts: a served kind, no field the schema does not define,
// no value outside an enum, nothing required left out. The API server prunes
// or rejects exactly these, so a field an upstream release removed shows up
// here instead of as a Secret that silently stops being produced.
func TestExternalSecretsObjectsMatchTheInstalledCRDs(t *testing.T) {
	served := esoServedAPIs(t)
	checked := map[string]int{}
	for _, f := range esoConsumerFiles(t) {
		for _, doc := range yamlDocs(t, f) {
			apiVersion, _ := doc["apiVersion"].(string)
			if !strings.HasSuffix(strings.SplitN(apiVersion, "/", 2)[0], "external-secrets.io") {
				continue
			}
			kind, _ := doc["kind"].(string)
			schema, ok := served[apiVersion+"/"+kind]
			if !ok {
				t.Errorf("%s: %s %v is %s, which the installed operator does not serve", rel(t, f), kind, metaName(doc), apiVersion)
				continue
			}
			// Round-trip through JSON types: what the API server would decode.
			var obj map[string]interface{}
			raw, err := sigsyaml.Marshal(doc)
			if err == nil {
				err = sigsyaml.Unmarshal(raw, &obj)
			}
			if err != nil {
				t.Fatalf("%s: %s %v: %v", f, kind, metaName(doc), err)
			}
			// apiVersion, kind and metadata belong to the API machinery.
			for _, section := range []string{"spec", "status"} {
				if obj[section] == nil {
					continue
				}
				sub, _ := dig(schema, "properties", section).(map[string]interface{})
				if sub == nil {
					t.Errorf("%s: %s %v sets .%s, which %s does not define", rel(t, f), kind, metaName(doc), section, apiVersion)
					continue
				}
				for _, p := range esoSchemaProblems("."+section, obj[section], sub) {
					t.Errorf("%s: %s %v: %s", rel(t, f), kind, metaName(doc), p)
				}
			}
			checked[kind]++
		}
	}
	if checked["ExternalSecret"] < 100 || checked["Password"] < 30 || checked["ClusterSecretStore"] < 5 {
		t.Fatalf("validated too few objects to mean anything: %v", checked)
	}
}

// esoExternalSecretBlocks returns the text of every ExternalSecret in a file,
// whether it is a plain document or an object emitted inside a composition's
// Go template: from its `kind:` line to the next line indented less than it.
func esoExternalSecretBlocks(text string) []string {
	lines := strings.Split(text, "\n")
	var blocks []string
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		// Quoted too: one composition writes `kind: "ExternalSecret"`.
		if trimmed != "kind: ExternalSecret" && trimmed != `kind: "ExternalSecret"` {
			continue
		}
		indent := len(line) - len(trimmed)
		end := i + 1
		for ; end < len(lines); end++ {
			l := lines[end]
			lt := strings.TrimLeft(l, " ")
			if lt == "" || strings.HasPrefix(lt, "#") || strings.HasPrefix(lt, "{{") {
				continue
			}
			if strings.HasPrefix(lt, "---") || len(l)-len(lt) < indent {
				break
			}
		}
		blocks = append(blocks, strings.Join(lines[i:end], "\n"))
	}
	return blocks
}

// The platform's whole identity chain relies on an ExternalSecret FAILING
// while its source does not exist yet: a consumer of `keycloak-clients` sits in
// SecretSyncedError until Keycloak's config Job writes that Secret, and only
// then produces its own. That is the behaviour of `deletionPolicy: Retain`,
// the default, and every ExternalSecret here uses it.
//
// ESO v2.15.0 (external-secrets#7223) made the Kubernetes provider report a
// missing source Secret as NoSecretError for `data[].remoteRef` too. Under
// Retain nothing changes. Under `Merge` or `Delete` a missing source is now
// SKIPPED rather than failed: the ExternalSecret reports success and the
// target is written without that key (Merge) or deleted (Delete) — an
// oauth2-proxy starting with no client secret instead of waiting for one.
// An ExternalSecret that genuinely needs another policy must be added to the
// allowlist below with the reason a missing source is safe for it.
func TestNoExternalSecretTreatsAMissingSourceAsSuccess(t *testing.T) {
	allowed := map[string]string{} // "<file relative to platform/stack>:<target Secret name as written>" → why it is safe
	blocks := 0
	for _, f := range esoConsumerFiles(t) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		blocks += len(esoExternalSecretBlocks(text))
		if !strings.Contains(text, "ExternalSecret") {
			continue // `target.deletionPolicy` is only ESO's where ESO objects are written
		}
		for _, p := range esoTargetDeletionPolicies(text) {
			if p.value == "Retain" {
				continue
			}
			id := rel(t, f) + ":" + p.target
			if _, ok := allowed[id]; ok {
				continue
			}
			t.Errorf("%s (line %d): an ExternalSecret sets deletionPolicy: %s — since ESO v2.15.0 a source Secret that does not exist yet is then skipped instead of failing, so the target is written incomplete (or deleted) and its consumer starts without the credential. Keep the default (Retain), or allowlist it here with the reason", id, p.line, p.value)
		}
	}
	if blocks < 130 {
		t.Fatalf("found only %d ExternalSecrets; the scan is not seeing the stack", blocks)
	}
}

type esoDeletionPolicy struct {
	line   int    // 1-based
	value  string // as written, unquoted; a template expression reads "<tmpl>"
	target string // the sibling `name`, as written ("" when there is none)
}

var (
	esoTemplateExpr      = regexp.MustCompile(`\{\{.*?\}\}`)
	esoDeletionPolicyKey = regexp.MustCompile(`["']?deletionPolicy["']?\s*[:=]\s*["']?([^\s"',}]+)`)
	esoNameInFlow        = regexp.MustCompile(`[\s{,]["']?name["']?\s*[:=]\s*["']?([^"',}]+)`)
	esoNameLine          = regexp.MustCompile(`^["']?name["']?\s*[:=]\s*["']?([^"',}]+)`)
	// `target: {name: x, deletionPolicy: …` — the key opens a flow mapping on
	// this line and nothing has closed or nested since.
	esoFlowTargetPrefix = regexp.MustCompile(`["']?target["']?\s*[:=]\s*\{[^{}]*$`)
	// `target:` / `target = {` / `"target": {` alone on its line, the children below.
	esoBlockTargetLine = regexp.MustCompile(`^["']?target["']?\s*[:=]\s*\{?\s*(#.*)?$`)
)

// esoTargetDeletionPolicies returns every `deletionPolicy` whose parent key is
// `target` — which is what makes it External Secrets' and not Crossplane's
// (`spec.deletionPolicy: Orphan` on a managed resource sits in the same files).
//
// It reads structure, not a fixed layout, because the stack writes
// ExternalSecrets four ways and the first version of this scan only saw one:
// block YAML; flow YAML, the compositions' house style
// (`target: {name: x, deletionPolicy: Merge}`); KCL, where the spec is a
// variable assigned ABOVE the `kind: "ExternalSecret"` line that uses it
// (secretrotation/aws-secrets-manager.yaml — the one explicit policy in the
// stack); and a JSON/Python literal inside a script.
func esoTargetDeletionPolicies(text string) []esoDeletionPolicy {
	lines := strings.Split(text, "\n")
	for i := range lines {
		// A Go-template expression is a value, never structure; its braces
		// must not be read as a flow mapping.
		lines[i] = esoTemplateExpr.ReplaceAllString(lines[i], "<tmpl>")
	}
	indentOf := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	skippable := func(l string) bool {
		lt := strings.TrimSpace(l)
		return lt == "" || strings.HasPrefix(lt, "#") || strings.HasPrefix(lt, "<tmpl>") || strings.HasPrefix(lt, "{{")
	}
	var found []esoDeletionPolicy
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, loc := range esoDeletionPolicyKey.FindAllStringSubmatchIndex(line, -1) {
			p := esoDeletionPolicy{line: i + 1, value: line[loc[2]:loc[3]]}
			prefix := line[:loc[0]]
			switch {
			case esoFlowTargetPrefix.MatchString(prefix):
				// Flow mapping on one line: the siblings are on it too.
				rest := line[strings.LastIndex(prefix, "{"):]
				if end := strings.Index(rest, "}"); end >= 0 {
					rest = rest[:end]
				}
				if m := esoNameInFlow.FindStringSubmatch(rest); m != nil {
					p.target = strings.TrimSpace(m[1])
				}
			case strings.Count(prefix, "{") > strings.Count(prefix, "}"):
				continue // inside some other key's flow mapping on this line
			default:
				// Block layout: the parent is the nearest line above that is
				// indented less.
				indent := indentOf(line)
				parent := -1
				for j := i - 1; j >= 0; j-- {
					if skippable(lines[j]) {
						continue
					}
					if indentOf(lines[j]) < indent {
						parent = j
						break
					}
				}
				if parent < 0 || !esoBlockTargetLine.MatchString(strings.TrimSpace(lines[parent])) {
					continue
				}
				for j := parent + 1; j < len(lines); j++ {
					if skippable(lines[j]) {
						continue
					}
					if indentOf(lines[j]) < indent {
						break
					}
					if indentOf(lines[j]) != indent {
						continue
					}
					if m := esoNameLine.FindStringSubmatch(strings.TrimSpace(lines[j])); m != nil {
						p.target = strings.TrimSpace(m[1])
						break
					}
				}
			}
			found = append(found, p)
		}
	}
	return found
}

// The scan above is only worth its allowlist if it sees the policy however it
// is written. Each case here is a layout that exists in the stack (or, for the
// script literal, in the rotation Operation); the last three are the look-alikes
// it must leave alone.
func TestTheDeletionPolicyScanSeesEverySyntaxTheStackWrites(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []esoDeletionPolicy
	}{
		{"block YAML", "spec:\n  target:\n    name: app-secret\n    deletionPolicy: Merge\n", []esoDeletionPolicy{{4, "Merge", "app-secret"}}},
		{"block YAML, policy first", "  target:\n    deletionPolicy: \"Delete\"\n    name: app-secret\n", []esoDeletionPolicy{{2, "Delete", "app-secret"}}},
		{"flow YAML", "              target: {name: x, deletionPolicy: Delete}\n", []esoDeletionPolicy{{1, "Delete", "x"}}},
		{"flow YAML in a Go template", "              target: {name: {{ $name }}-broker, deletionPolicy: Merge}\n", []esoDeletionPolicy{{1, "Merge", "<tmpl>-broker"}}},
		{"KCL dict", "_spec = {\n    target: {\n        name: targetSecretName\n        creationPolicy: \"Owner\"\n        deletionPolicy: \"Merge\"\n        template: {\n            type: \"Opaque\"\n        }\n    }\n}\n", []esoDeletionPolicy{{5, "Merge", "targetSecretName"}}},
		{"KCL assignment", "    target = {\n        name = name\n        deletionPolicy = \"Delete\"\n    }\n", []esoDeletionPolicy{{3, "Delete", "name"}}},
		{"JSON literal in a script", `    {"kind":"ExternalSecret","spec":{"target":{"name":"m","deletionPolicy":"Merge"}}}` + "\n", []esoDeletionPolicy{{1, "Merge", "m"}}},
		{"templated value cannot be proven Retain", "  target:\n    name: a\n    deletionPolicy: {{ $policy }}\n", []esoDeletionPolicy{{3, "<tmpl>", "a"}}},
		{"default stays visible as Retain", "  target:\n    name: a\n    deletionPolicy: Retain\n", []esoDeletionPolicy{{3, "Retain", "a"}}},
		{"Crossplane managed resource", "spec:\n  deletionPolicy: Orphan\n  forProvider:\n    target: x\n", nil},
		{"Crossplane, flow", "  spec: {deletionPolicy: Delete, providerConfigRef: {name: default}}\n", nil},
		{"a comment", "  target:\n    name: a\n    # deletionPolicy: Merge would skip a missing source\n", nil},
	} {
		got := esoTargetDeletionPolicies(tc.text)
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%s: found %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Two properties of the rendered operator that are not chart defaults, and
// that a chart restructure could drop without any error at generation time.
//
//   - The admission webhooks fail OPEN (values.yaml). With the chart default,
//     every ExternalSecret apply is rejected while the webhook is briefly
//     unreachable — which is the whole of bootstrap — and keycloak's secrets
//     never apply.
//   - The aggregated `external-secrets-edit` role carries no cluster-scoped
//     resource (patch-rbac.py). `platform-developer` is bound to `edit`
//     cluster-wide, so leaving them in lets any developer create an
//     unrestricted ClusterSecretStore and read every secret the backend holds.
func TestExternalSecretsKeepsItsPlatformCustomisations(t *testing.T) {
	webhooks, editRole := 0, false
	for _, chunk := range strings.Split(esoInstallManifest(t), "\n---") {
		if strings.Contains(chunk, "kind: CustomResourceDefinition") {
			continue
		}
		var doc map[string]interface{}
		if err := sigsyaml.Unmarshal([]byte(chunk), &doc); err != nil || doc == nil {
			continue
		}
		meta, _ := doc["metadata"].(map[string]interface{})
		switch doc["kind"] {
		case "ValidatingWebhookConfiguration":
			hooks, _ := doc["webhooks"].([]interface{})
			for _, h := range hooks {
				hook, _ := h.(map[string]interface{})
				webhooks++
				if hook["failurePolicy"] != "Ignore" {
					t.Errorf("webhook %v in %v has failurePolicy %v, want Ignore (values.yaml webhook.failurePolicy)", hook["name"], meta["name"], hook["failurePolicy"])
				}
			}
		case "ClusterRole":
			if meta["name"] != "external-secrets-edit" {
				continue
			}
			editRole = true
			rules, _ := doc["rules"].([]interface{})
			var granted []string
			for _, r := range rules {
				rule, _ := r.(map[string]interface{})
				res, _ := rule["resources"].([]interface{})
				for _, x := range res {
					granted = append(granted, fmt.Sprint(x))
				}
			}
			sort.Strings(granted)
			if len(granted) == 0 {
				t.Error("external-secrets-edit grants nothing; namespaced self-service (ExternalSecret, SecretStore, generators) is gone")
			}
			for _, g := range granted {
				if strings.HasPrefix(g, "cluster") {
					t.Errorf("external-secrets-edit grants %s — cluster-wide `edit` holders could create it (patch-rbac.py did not run, or the chart renamed the resource)", g)
				}
			}
		}
	}
	if webhooks < 2 {
		t.Errorf("found %d External Secrets validating webhooks, want the secretstore and externalsecret ones", webhooks)
	}
	if !editRole {
		t.Error("ClusterRole external-secrets-edit is gone from install.yaml; review what the chart now aggregates into `edit`")
	}
}
