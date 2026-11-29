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

	"sigs.k8s.io/yaml"
)

// Kargo is upgraded by regenerating packages/application/kargo/manifests/
// install.yaml from the chart. What the platform asks of Kargo lives somewhere
// else entirely: the Project and Application compositions compose its Stages,
// Warehouses and ProjectConfigs, and the Stages carry promotion steps whose
// `config` Kargo checks only when a promotion RUNS. A field or step an upgrade
// renamed is therefore accepted by the API server, composed, reported Ready,
// and fails at the first promotion. These tests hold the two halves together:
// they render what the compositions emit and check it against the CRDs in the
// manifest being shipped and against the step and subscription schemas of that
// exact Kargo version (testdata/kargo-schemas, copied from akuity/kargo
// pkg/promotion/runner/builtin/schemas and pkg/subscription/schemas).

const kargoSchemaDir = "testdata/kargo-schemas"

func kargoInstallManifest(t *testing.T) string {
	t.Helper()
	return readStackFile(t, "application/kargo/manifests/install.yaml")
}

func kargoChartVersion(t *testing.T) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^CHART_VERSION="([^"]+)"`).FindStringSubmatch(readStackFile(t, "application/kargo/generate-manifests.sh"))
	if m == nil {
		t.Fatal("kargo generate-manifests.sh no longer pins CHART_VERSION")
	}
	return m[1]
}

// kargoCRDSchemas returns kind -> openAPIV3Schema of the served v1alpha1
// version, from the manifest the package ships.
func kargoCRDSchemas(t *testing.T) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, doc := range strings.Split(kargoInstallManifest(t), "\n---") {
		if !strings.Contains(doc, "kind: CustomResourceDefinition") {
			continue
		}
		var crd map[string]any
		if err := yaml.Unmarshal([]byte(doc), &crd); err != nil {
			t.Fatalf("kargo install.yaml holds a CRD that does not parse: %v", err)
		}
		if dig(crd, "spec", "group") != "kargo.akuity.io" {
			continue
		}
		kind, _ := dig(crd, "spec", "names", "kind").(string)
		versions, _ := dig(crd, "spec", "versions").([]any)
		for _, v := range versions {
			vm, _ := v.(map[string]any)
			if vm["name"] == "v1alpha1" {
				schema, _ := dig(vm, "schema", "openAPIV3Schema").(map[string]any)
				out[kind] = schema
			}
		}
	}
	return out
}

// kargoSchemaSet resolves `$ref`s across one directory of JSON schemas.
type kargoSchemaSet struct {
	dir   string
	files map[string]map[string]any
}

func (s *kargoSchemaSet) load(t *testing.T, file string) map[string]any {
	t.Helper()
	if s.files == nil {
		s.files = map[string]map[string]any{}
	}
	if doc, ok := s.files[file]; ok {
		return doc
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, file))
	if err != nil {
		t.Fatalf("no schema for it in %s: %v", s.dir, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s/%s does not parse: %v", s.dir, file, err)
	}
	s.files[file] = doc
	return doc
}

// resolve follows a `$ref` of the forms these schemas use: `#/definitions/x`
// and `other.json#/definitions/x`.
func (s *kargoSchemaSet) resolve(t *testing.T, file string, schema map[string]any) (string, map[string]any) {
	t.Helper()
	for {
		ref, _ := schema["$ref"].(string)
		if ref == "" {
			return file, schema
		}
		target, pointer, _ := strings.Cut(ref, "#")
		if target != "" {
			file = target
		}
		var cur any = s.load(t, file)
		for _, seg := range strings.Split(strings.Trim(pointer, "/"), "/") {
			if seg == "" {
				continue
			}
			m, _ := cur.(map[string]any)
			cur = m[seg]
		}
		next, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("%s: $ref %q resolves to nothing", file, ref)
		}
		schema = next
	}
}

// violations lists the ways value does not fit schema that an upgrade can
// introduce: a field the schema does not know, and a required field that is
// absent. Types are deliberately not checked — the composed values are
// `${{ … }}` expressions, which Kargo evaluates before it validates.
//
// crd selects Kubernetes structural-schema rules (an object with `properties`
// and no `x-kubernetes-preserve-unknown-fields` rejects anything else — the API
// server PRUNES it, silently); otherwise JSON Schema rules apply (unknown
// fields are refused only under `additionalProperties: false`).
func (s *kargoSchemaSet) violations(t *testing.T, file string, schema map[string]any, value any, path string, crd bool) []string {
	t.Helper()
	file, schema = s.resolve(t, file, schema)
	var out []string
	switch v := value.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		extra, hasExtra := schema["additionalProperties"]
		extraSchema, _ := extra.(map[string]any)
		open := schema["x-kubernetes-preserve-unknown-fields"] == true
		closed := false
		if crd {
			closed = props != nil && !open && !hasExtra
		} else {
			closed = hasExtra && extra == false
		}
		for _, req := range kargoStrings(schema["required"]) {
			// The API server fills a defaulted field in before it validates.
			if p, _ := props[req].(map[string]any); p != nil && p["default"] != nil {
				continue
			}
			if _, ok := v[req]; !ok {
				out = append(out, fmt.Sprintf("%s: required field %q is missing", path, req))
			}
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child, known := props[k].(map[string]any)
			switch {
			case known:
				out = append(out, s.violations(t, file, child, v[k], path+"."+k, crd)...)
			case extraSchema != nil:
				out = append(out, s.violations(t, file, extraSchema, v[k], path+"."+k, crd)...)
			case closed:
				out = append(out, fmt.Sprintf("%s: unknown field %q", path, k))
			}
		}
	case []any:
		items, _ := schema["items"].(map[string]any)
		if items == nil {
			return nil
		}
		for i, e := range v {
			out = append(out, s.violations(t, file, items, e, fmt.Sprintf("%s[%d]", path, i), crd)...)
		}
	}
	return out
}

func kargoStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// kargoObjects is every Kargo object the platform creates: what the Project and
// Application compositions compose for a project with two applications, and the
// platform's own environments pipeline.
func kargoObjects(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	add := func(docs []map[string]any) {
		for _, d := range docs {
			m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any)
			if m == nil {
				m = d
			}
			if apiVersion, _ := m["apiVersion"].(string); strings.HasPrefix(apiVersion, "kargo.akuity.io/") {
				out = append(out, m)
			}
		}
	}
	add(renderGoTemplate(t, projectRequest(t,
		deliveredApplication(t, "cart", "team-payments", "shop", ""),
		deliveredApplication(t, "api", "team-payments", "shop", "    soakTime: 10m\n"),
	), "compositions", "project", "local.yaml"))
	add(renderGoTemplate(t, applicationRequest(t, "cart", ""), "compositions", "apps", "argocd-multienv.yaml"))

	var pipeline []map[string]any
	for _, doc := range strings.Split(readStackFile(t, "application/kargo/manifests/promotion-pipeline.yaml"), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("promotion-pipeline.yaml does not parse: %v", err)
		}
		if m != nil {
			pipeline = append(pipeline, m)
		}
	}
	add(pipeline)

	seen := map[string]int{}
	for _, m := range out {
		kind, _ := m["kind"].(string)
		seen[kind]++
	}
	for _, kind := range []string{"Project", "ProjectConfig", "Stage", "Warehouse"} {
		if seen[kind] == 0 {
			t.Fatalf("found no Kargo %s among the composed objects (%v); this guard no longer sees what the platform creates", kind, seen)
		}
	}
	return out
}

func kargoObjectName(m map[string]any) string {
	return fmt.Sprintf("%v %v/%v", m["kind"], dig(m, "metadata", "namespace"), dig(m, "metadata", "name"))
}

// The pins that name the Kargo version agree, and the schemas the tests below
// check against are the ones of that version. A bump that forgets one of them
// either ships a manifest the contract misdescribes or leaves these guards
// checking the PREVIOUS Kargo's step configuration.
func TestKargoVersionPinsAgree(t *testing.T) {
	chart := kargoChartVersion(t)
	app := "v" + chart

	contract := readStackFile(t, "application/kargo/adhar-package.yaml")
	for _, want := range []string{"\nversion: " + chart + " ", "\nappVersion: " + app + " "} {
		if !strings.Contains(contract, want) {
			t.Errorf("kargo adhar-package.yaml lacks %q; generate-manifests.sh pins chart %s", strings.TrimSpace(want), chart)
		}
	}

	manifest := kargoInstallManifest(t)
	images := regexp.MustCompile(`(?m)^\s*image: (\S+)$`).FindAllStringSubmatch(manifest, -1)
	if len(images) == 0 {
		t.Fatal("kargo install.yaml names no image")
	}
	for _, m := range images {
		if m[1] != "ghcr.io/akuity/kargo:"+app {
			t.Errorf("kargo install.yaml runs %s, generate-manifests.sh pins %s: the manifest was not regenerated", m[1], app)
		}
	}

	vendored, err := os.ReadFile(filepath.Join(kargoSchemaDir, "VERSION"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(vendored)); got != app {
		t.Errorf("%s holds the schemas of Kargo %s but the package installs %s: copy the new version's "+
			"pkg/promotion/runner/builtin/schemas and pkg/subscription/schemas, then update VERSION", kargoSchemaDir, got, app)
	}
}

// Helm 4 prints "Pulled: …" and "Digest: …" on stdout when it templates an
// oci:// chart, and the generator appended stdout to install.yaml: a YAML
// document with no kind, which Argo CD refuses for the whole package.
func TestKargoManifestHoldsOnlyKubernetesObjects(t *testing.T) {
	docs := 0
	for i, doc := range strings.Split(kargoInstallManifest(t), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("kargo install.yaml document %d does not parse: %v", i, err)
		}
		if m == nil {
			continue
		}
		docs++
		if m["kind"] == nil || m["apiVersion"] == nil {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			t.Errorf("kargo install.yaml document %d is not a Kubernetes object (keys %v)", i, keys)
		}
	}
	if docs < 50 {
		t.Fatalf("kargo install.yaml holds %d objects; the manifest was not rendered", docs)
	}
}

// Every field of every Kargo object the platform creates exists in the CRD the
// package installs. The API server prunes a field it does not know without a
// word, so a renamed one is simply gone: a Stage without its verification, a
// ProjectConfig without its promotion policy.
func TestComposedKargoObjectsOnlyUseFieldsTheInstalledCRDsDefine(t *testing.T) {
	crds := kargoCRDSchemas(t)
	set := &kargoSchemaSet{}
	for _, m := range kargoObjects(t) {
		kind, _ := m["kind"].(string)
		schema := crds[kind]
		if schema == nil {
			t.Errorf("%s: kargo install.yaml defines no %s CRD", kargoObjectName(m), kind)
			continue
		}
		for _, top := range []string{"spec"} {
			sub, _ := dig(schema, "properties", top).(map[string]any)
			if m[top] == nil {
				continue
			}
			if sub == nil {
				t.Errorf("%s: the %s CRD has no %s", kargoObjectName(m), kind, top)
				continue
			}
			for _, v := range set.violations(t, "", sub, m[top], top, true) {
				t.Errorf("%s: %s", kargoObjectName(m), v)
			}
		}
	}
	// The Release composition creates its Promotion from a shell here-document,
	// which nothing above can render.
	release := readConfigurationFile(t, "compositions", "release", "kargo.yaml")
	for _, field := range []string{"stage", "freight"} {
		if !strings.Contains(release, "\n                                  "+field+": ") {
			t.Fatalf("the Release composition no longer sets Promotion spec.%s; update this guard", field)
		}
		if dig(crds["Promotion"], "properties", "spec", "properties", field) == nil {
			t.Errorf("the Promotion CRD has no spec.%s, which the Release composition sets", field)
		}
	}
}

// Every promotion step the platform's Stages run exists in the installed Kargo
// and is configured with fields that version accepts. Kargo validates a step's
// config when the step runs, so the first sign of a removed field (`author` on
// git-commit and `createTargetBranch` on git-open-pr both went in 1.12) is a
// failed promotion.
func TestPromotionStepsFitTheInstalledKargo(t *testing.T) {
	set := &kargoSchemaSet{dir: filepath.Join(kargoSchemaDir, "steps")}
	used := map[string]int{}
	for _, m := range kargoObjects(t) {
		if m["kind"] != "Stage" {
			continue
		}
		steps, _ := dig(m, "spec", "promotionTemplate", "spec", "steps").([]any)
		if len(steps) == 0 {
			t.Errorf("%s has no promotion steps", kargoObjectName(m))
		}
		for i, s := range steps {
			step, _ := s.(map[string]any)
			uses, _ := step["uses"].(string)
			used[uses]++
			file := uses + "-config.json"
			if _, err := os.Stat(filepath.Join(set.dir, file)); err != nil {
				t.Errorf("%s step %d uses %q, which Kargo %s has no schema for in %s (a step that was removed or renamed, or one whose schema must be copied in)",
					kargoObjectName(m), i, uses, kargoChartVersion(t), set.dir)
				continue
			}
			config, _ := step["config"].(map[string]any)
			if config == nil {
				config = map[string]any{}
			}
			for _, v := range set.violations(t, file, set.load(t, file), config, "config", false) {
				t.Errorf("%s step %d (%s): %s", kargoObjectName(m), i, uses, v)
			}
		}
	}
	for _, step := range []string{"git-clone", "kustomize-set-image", "git-clear", "kustomize-build", "git-commit", "git-push", "argocd-update", "copy"} {
		if used[step] == 0 {
			t.Errorf("no composed Stage uses %q any more; this guard no longer sees the promotion the platform runs (saw %v)", step, used)
		}
	}
}

// Since Kargo 1.12.6 the Warehouse webhook validates each subscription against
// its type's schema and REJECTS unknown fields, where it used to ignore them.
// A rejected Warehouse is a provider-kubernetes Object that never applies, so
// the application has no freight and nothing is ever promoted.
func TestWarehouseSubscriptionsFitTheInstalledKargo(t *testing.T) {
	set := &kargoSchemaSet{dir: filepath.Join(kargoSchemaDir, "subscriptions")}
	seen := map[string]int{}
	for _, m := range kargoObjects(t) {
		if m["kind"] != "Warehouse" {
			continue
		}
		subs, _ := dig(m, "spec", "subscriptions").([]any)
		if len(subs) == 0 {
			t.Errorf("%s has no subscriptions", kargoObjectName(m))
		}
		for i, s := range subs {
			sub, _ := s.(map[string]any)
			for typ, body := range sub {
				seen[typ]++
				file := typ + ".json"
				if _, err := os.Stat(filepath.Join(set.dir, file)); err != nil {
					t.Errorf("%s subscription %d is of type %q, which has no schema in %s", kargoObjectName(m), i, typ, set.dir)
					continue
				}
				for _, v := range set.violations(t, file, set.load(t, file), body, typ, false) {
					t.Errorf("%s subscription %d: %s", kargoObjectName(m), i, v)
				}
				// The schema's one conditional: a Digest subscription must name
				// the mutable tag it follows.
				if b, _ := body.(map[string]any); typ == "image" && b["imageSelectionStrategy"] == "Digest" {
					if c, _ := b["constraint"].(string); c == "" {
						t.Errorf("%s subscription %d selects by Digest without a constraint, which Kargo refuses", kargoObjectName(m), i)
					}
				}
			}
		}
	}
	for _, typ := range []string{"image", "git"} {
		if seen[typ] == 0 {
			t.Errorf("no composed Warehouse has a %s subscription any more; update this guard (saw %v)", typ, seen)
		}
	}
}

// Chart 1.12.0 changed controller.gitClient.pushIntegrationPolicy from
// AlwaysRebase to RebaseOrMerge, which may answer a moved remote with a merge
// commit. The branches promotions push are the ones Argo CD syncs
// (`stage/<env>`) and the platform's own environments repo, and nothing here
// signs commits, which is what RebaseOrMerge protects. The value is set in
// values.yaml and reaches a cluster only through the generated manifest, so
// both are pinned: a value changed in one and not the other is a setting that
// reads as applied and is not.
func TestKargoKeepsPromotionBranchesLinear(t *testing.T) {
	var values map[string]any
	if err := yaml.Unmarshal([]byte(readStackFile(t, "application/kargo/values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	if got := dig(values, "controller", "gitClient", "pushIntegrationPolicy"); got != "AlwaysRebase" {
		t.Errorf("kargo values.yaml controller.gitClient.pushIntegrationPolicy = %v, want AlwaysRebase", got)
	}
	m := regexp.MustCompile(`(?m)^\s*GIT_PUSH_INTEGRATION_POLICY: "?([A-Za-z]+)"?$`).FindStringSubmatch(kargoInstallManifest(t))
	if m == nil {
		t.Fatal("kargo install.yaml no longer sets GIT_PUSH_INTEGRATION_POLICY; the chart changed how the policy reaches the controller")
	}
	if m[1] != "AlwaysRebase" {
		t.Errorf("kargo install.yaml runs the controller with GIT_PUSH_INTEGRATION_POLICY=%s while values.yaml says AlwaysRebase: regenerate the manifest", m[1])
	}
}

// Kargo 1.12 removed its Connect (gRPC) API. The click-free sign-in page read
// the OIDC settings from it (…KargoService/GetPublicConfig); against 1.12 that
// POST is a 404, the page falls back to Kargo's login screen, and single
// sign-on quietly costs a click again with nothing reporting an error. The REST
// route is the one Kargo's own UI reads, and it is exempt from authentication.
func TestKargoSignInPageReadsTheRESTAPI(t *testing.T) {
	page := withoutComments(readStackFile(t, "security/keycloak/manifests/sso-start.yaml"))
	if !strings.Contains(page, "fetch('/v1beta1/system/public-server-config'") {
		t.Error("the Kargo start page does not read /v1beta1/system/public-server-config")
	}
	if strings.Contains(page, "akuity.io.kargo.service") {
		t.Error("the Kargo start page still calls the Connect API (akuity.io.kargo.service…), which Kargo 1.12 removed")
	}
}

// The chart stopped creating kargo-cluster-secrets in 1.12.0. The two
// namespaces it still creates must carry the plane label namespace-governance
// requires, and a namespace the chart adds later must not arrive without one.
func TestEveryKargoNamespaceCarriesItsPlane(t *testing.T) {
	manifest := kargoInstallManifest(t)
	var names []string
	for _, doc := range strings.Split(manifest, "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil || m == nil || m["kind"] != "Namespace" {
			continue
		}
		name, _ := dig(m, "metadata", "name").(string)
		names = append(names, name)
		if dig(m, "metadata", "labels", "adhar.io/plane") != "control" {
			t.Errorf("Kargo namespace %s has no adhar.io/plane: control (post-render.py did not label it)", name)
		}
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "kargo-shared-resources,kargo-system-resources" {
		t.Errorf("kargo install.yaml creates namespaces [%s]; post-render.py and this guard know kargo-shared-resources and kargo-system-resources", got)
	}
}
