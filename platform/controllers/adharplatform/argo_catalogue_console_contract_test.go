package adharplatform

// The step catalogue, the draft policies and the console are halves of one
// contract (docs/design/0026 §5.7, §6.4, §6.6; W2 integration). Each drift
// here is silent where it lands:
//   - a step library the console does not recognise as one is offered in its
//     catalogue with a Run button that submits a workflow with no entrypoint,
//     which argo-server refuses (drift 43);
//   - a catalogue template without adhar.io/node-kind is invisible to the
//     designer's palette, or lands in it with no kind to compile;
//   - a console that labels drafts with a key policy #7 and the janitor do not
//     match writes drafts that are admitted anywhere and never cleaned up.
// Every guard here was mutation-tested (the behaviour reverted, the test seen
// failing, the behaviour restored).

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"adhar-io/adhar/platform/utils/files"
)

// catalogueNodeKinds is the adhar.io/node-kind vocabulary the palette knows
// (§4.7 plus wait-healthy, which W2 added; drift 43; durable-run, 0029 §7.10).
var catalogueNodeKinds = map[string]bool{
	"approval": true, "http-check": true, "wait-healthy": true, "k6": true, "gameday": true, "batch-job": true,
	"durable-run": true,
}

// Every ClusterWorkflowTemplate the catalogue ships is a STEP LIBRARY: no
// entrypoint (the console's isStepLibrary keeps it out of the runnable
// catalogue, modules/platform/src/workflows/data/catalog.ts) and a palette
// entry per template.
func TestCatalogueStepLibrariesAreCalledNeverRun(t *testing.T) {
	dir := filepath.Join(stackPackagesDir(t), filepath.FromSlash(argoPkg), "manifests", "catalog")
	tmpls, err := filepath.Glob(filepath.Join(dir, "*.yaml.tmpl"))
	if err != nil || len(tmpls) == 0 {
		t.Fatalf("no catalogue templates under %s: %v", dir, err)
	}
	sort.Strings(tmpls)
	data := argoStageData()
	data.platformImage = platformStepsImage
	var seen []string
	for _, p := range tmpls {
		rel := "manifests/catalog/" + filepath.Base(p)
		out, err := files.ApplyTemplate([]byte(readStackFile(t, argoPkg+"/"+rel)), data)
		if err != nil {
			t.Fatalf("rendering %s: %v", rel, err)
		}
		for _, doc := range parseDocs(t, rel, string(out)) {
			if doc["kind"] != "ClusterWorkflowTemplate" {
				continue
			}
			name := argoStr(dig(doc, "metadata", "name"))
			seen = append(seen, name)
			if dig(doc, "metadata", "labels", "adhar.io/catalog") != "true" {
				t.Errorf("%s: %s is not labelled adhar.io/catalog: \"true\"; the palette will not offer it", rel, name)
			}
			if ep := argoStr(dig(doc, "spec", "entrypoint")); ep != "" {
				t.Errorf("%s: %s has entrypoint %q; a catalogue step library is called by templateRef, and the console offers a template with an entrypoint as a run of its own", rel, name, ep)
			}
			for _, raw := range asList(dig(doc, "spec", "templates")) {
				tm, _ := raw.(map[string]any)
				if tm == nil {
					continue
				}
				kind := argoStr(dig(tm, "metadata", "annotations", "adhar.io/node-kind"))
				if !catalogueNodeKinds[kind] {
					t.Errorf("%s: %s/%v has adhar.io/node-kind %q; the palette knows %v", rel, name, tm["name"], kind, sortedKeys(catalogueNodeKinds))
				}
				if argoStr(dig(tm, "metadata", "annotations", "workflows.argoproj.io/title")) == "" {
					t.Errorf("%s: %s/%v has no workflows.argoproj.io/title; the palette shows it", rel, name, tm["name"])
				}
			}
		}
	}
	if !strings.Contains(","+strings.Join(seen, ",")+",", ",adhar-steps,") {
		t.Errorf("the catalogue ships %v, without adhar-steps", seen)
	}
}

// The console's draft and catalogue label keys
// (modules/platform/src/workflows/data/gvr.ts) are the ones policy #7, the
// draft janitor and the catalogue match. Skipped without a checkout of
// adhar-console ($ADHAR_CONSOLE_DIR, else the workspace layout), as
// TestEveryConsoleBFFRouteHasACLIVerb is.
func TestConsoleDraftAndCatalogueKeysAreThePlatforms(t *testing.T) {
	b := consoleFile(t, "modules/platform/src/workflows/data/gvr.ts")
	key := func(field string) string {
		m := regexp.MustCompile(`(?m)^\s*` + field + `:\s*'([^']+)'`).FindSubmatch(b)
		if m == nil {
			t.Fatalf("gvr.ts names no %s key; update this test's parser", field)
		}
		return string(m[1])
	}
	draft, catalog := key("draft"), key("catalog")

	policy := argoFind(argoDocs(t, "manifests/platform/policies.yaml"), "ValidatingPolicy", "adhar-workflow-drafts-dev-only")
	if policy == nil {
		t.Fatal("policy #7 adhar-workflow-drafts-dev-only not found")
	}
	// The objectSelector selects drafts by the label, and a matchCondition
	// re-reads it on the new object (an objectSelector also matches an UPDATE
	// whose OLD object had it).
	var matched []string
	for _, e := range asList(dig(policy, "spec", "matchConstraints", "objectSelector", "matchExpressions")) {
		if em, _ := e.(map[string]any); em != nil {
			matched = append(matched, argoStr(em["key"]))
		}
	}
	for _, mc := range asList(dig(policy, "spec", "matchConditions")) {
		mcm, _ := mc.(map[string]any)
		if m := regexp.MustCompile(`'([^']+)' in object\.metadata\.\?labels`).FindStringSubmatch(argoStr(mcm["expression"])); m != nil {
			matched = append(matched, m[1])
		}
	}
	if len(matched) == 0 {
		t.Fatal("policy #7 has no label selector; update this test's parser")
	}
	for _, k := range matched {
		if k != draft {
			t.Errorf("policy #7 matches drafts by %q; the console labels them %q", k, draft)
		}
	}
	janitor := argoFind(argoDocs(t, "manifests/platform/cleanup.yaml"), "DeletingPolicy", "adhar-workflow-draft-expiry")
	if janitor == nil {
		t.Fatal("DeletingPolicy adhar-workflow-draft-expiry not found")
	}
	if got := dig(janitor, "spec", "matchConstraints", "objectSelector", "matchLabels", draft); got != "true" {
		t.Errorf("the draft janitor does not select %s: \"true\" (got %v); the console's drafts would never expire", draft, got)
	}
	cwt, _, _ := platformSteps(t)
	if dig(cwt, "metadata", "labels", catalog) != "true" {
		t.Errorf("adhar-steps is not labelled with the console's catalogue key %q", catalog)
	}
}

// consoleFile reads a file of the adhar-console checkout ($ADHAR_CONSOLE_DIR,
// else the workspace layout), and skips the test when there is none.
func consoleFile(t *testing.T, rel string) []byte {
	t.Helper()
	for _, d := range []string{os.Getenv("ADHAR_CONSOLE_DIR"), "../../../../../Anication/AdharWS/adhar-console"} {
		if d == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(d, "modules/platform/src/workflows")); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("the adhar-console checkout at %s has no %s: %v", d, rel, err)
		}
		return b
	}
	t.Skip("adhar-console checkout not found; set ADHAR_CONSOLE_DIR to cross-check the console")
	return nil
}

// tsConst reads a top-level `[export] const NAME = '<string>'` from a console
// source file.
func tsConst(t *testing.T, src []byte, file, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^(?:export )?const ` + name + `\s*=\s*'([^']+)'`).FindSubmatch(src)
	if m == nil {
		t.Fatalf("%s has no string constant %s; update this test's parser", file, name)
	}
	return string(m[1])
}

// tsTTLDays reads `export const DRAFT_TTL_MS = <n> * 86_400_000` (days).
func tsTTLDays(t *testing.T, src []byte, file string) int {
	t.Helper()
	m := regexp.MustCompile(`(?m)^export const DRAFT_TTL_MS\s*=\s*(\d+)\s*\*\s*86_?400_?000\s*$`).FindSubmatch(src)
	if m == nil {
		t.Fatalf("%s's DRAFT_TTL_MS is not `<days> * 86_400_000`; update this test's parser", file)
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The designer (W2-C1..C3) is the other half of the step catalogue and of the
// draft policies (W2 integration, 2026-11-28; design 0026 drift 45):
//   - its node-kind vocabulary (model/kinds.ts CATALOGUE_NODE_KINDS) is the one
//     the catalogue is held to above: a kind the console lacks drops that
//     step from the palette without a word, and one the catalogue cannot
//     carry is dead code in the designer;
//   - the library names it hard-codes (STEPS_LIBRARY, BATCH_STEPS_LIBRARY) are
//     ClusterWorkflowTemplates the catalogue ships, or every reference the
//     designer writes is a templateRef argo-server cannot resolve;
//   - the draft keys and the 7-day TTL the BFF stamps on a test-run draft
//     (apps/console/app/server/workflows/drafts.ts — the copy that reaches the
//     cluster) and the browser's copy (model/ops.ts) are the ones policy #7
//     and the janitor read. A TTL longer than #7's window is refused at
//     admission on every test run; a shorter one only shortens the week, but
//     the two would no longer say the same thing;
//   - the tier the BFF checks before applying a draft is the one #7 and the
//     janitor check.
func TestConsoleDesignerSpeaksThePlatformsCatalogueAndDraftContract(t *testing.T) {
	const kindsTS, opsTS, serverTS = "modules/platform/src/workflows/model/kinds.ts", "modules/platform/src/workflows/model/ops.ts", "apps/console/app/server/workflows/drafts.ts"
	kinds := consoleFile(t, kindsTS)

	// The node-kind vocabulary.
	block := regexp.MustCompile(`(?s)export const CATALOGUE_NODE_KINDS[^{]*\{(.*?)\n\}`).FindSubmatch(kinds)
	if block == nil {
		t.Fatalf("%s has no CATALOGUE_NODE_KINDS map; update this test's parser", kindsTS)
	}
	console := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*'?([a-z0-9-]+)'?\s*:`).FindAllSubmatch(block[1], -1) {
		console[string(m[1])] = true
	}
	if strings.Join(sortedKeys(console), ",") != strings.Join(sortedKeys(catalogueNodeKinds), ",") {
		t.Errorf("the designer knows node kinds %v, the catalogue is held to %v; a step whose kind the designer lacks never reaches the palette", sortedKeys(console), sortedKeys(catalogueNodeKinds))
	}

	// The libraries the designer references by name.
	shipped := map[string]bool{}
	dir := filepath.Join(stackPackagesDir(t), filepath.FromSlash(argoPkg), "manifests", "catalog")
	tmpls, _ := filepath.Glob(filepath.Join(dir, "*.yaml.tmpl"))
	data := argoStageData()
	data.platformImage = platformStepsImage
	for _, p := range tmpls {
		rel := "manifests/catalog/" + filepath.Base(p)
		out, err := files.ApplyTemplate([]byte(readStackFile(t, argoPkg+"/"+rel)), data)
		if err != nil {
			t.Fatalf("rendering %s: %v", rel, err)
		}
		for _, doc := range parseDocs(t, rel, string(out)) {
			if doc["kind"] == "ClusterWorkflowTemplate" {
				shipped[argoStr(dig(doc, "metadata", "name"))] = true
			}
		}
	}
	for _, c := range []string{"STEPS_LIBRARY", "BATCH_STEPS_LIBRARY"} {
		if lib := tsConst(t, kinds, kindsTS, c); !shipped[lib] {
			t.Errorf("%s %s = %q, which the catalogue does not ship (it ships %v)", kindsTS, c, lib, sortedKeys(shipped))
		}
	}

	// The draft keys and TTL, on both console copies.
	policyText := readStackFile(t, argoPkg+"/manifests/platform/policies.yaml")
	janitorText := readStackFile(t, argoPkg+"/manifests/platform/cleanup.yaml")
	gvrDraft := regexp.MustCompile(`(?m)^\s*draft:\s*'([^']+)'`).FindSubmatch(consoleFile(t, "modules/platform/src/workflows/data/gvr.ts"))
	if gvrDraft == nil {
		t.Fatal("gvr.ts names no draft key; update this test's parser")
	}
	for _, f := range []string{serverTS, opsTS} {
		src := consoleFile(t, f)
		if l := tsConst(t, src, f, "DRAFT_LABEL"); l != string(gvrDraft[1]) {
			t.Errorf("%s DRAFT_LABEL = %q, the label policy #7 and the janitor match is %q", f, l, gvrDraft[1])
		}
		ann := tsConst(t, src, f, "DRAFT_EXPIRES_ANNOTATION")
		if !strings.Contains(policyText, `annotations[?'`+ann+`']`) {
			t.Errorf("%s DRAFT_EXPIRES_ANNOTATION = %q, which policy #7 does not read; every test run would be refused for a missing expiry", f, ann)
		}
		if !strings.Contains(janitorText, `['`+ann+`']`) {
			t.Errorf("%s DRAFT_EXPIRES_ANNOTATION = %q, which the janitor does not read; drafts would live 7 days from creation, not from their last save", f, ann)
		}
		days := tsTTLDays(t, src, f)
		hours := strconv.Itoa(days * 24)
		if !strings.Contains(policyText, `'`+hours+`h5m'`) {
			t.Errorf("%s stamps a %d-day expiry, but policy #7's window is not %sh (+5m skew)", f, days, hours)
		}
		if !strings.Contains(janitorText, `duration('`+hours+`h')`) {
			t.Errorf("%s stamps a %d-day expiry, but the janitor's fallback week is not %sh", f, days, hours)
		}
	}

	// The tier the BFF checks before it applies a draft.
	handler := consoleFile(t, "apps/console/app/server/workflows/handler.ts")
	tier := tsConst(t, handler, "handler.ts", "TIER_LABEL")
	if !strings.Contains(policyText, `namespaceObject.metadata.?labels[?'`+tier+`'].orValue('') == 'dev'`) || !strings.Contains(janitorText, `[?'`+tier+`'].orValue('') == 'dev'`) {
		t.Errorf("the BFF checks namespace label %q for the dev tier; policy #7 and the janitor do not both check that label for dev", tier)
	}
}
