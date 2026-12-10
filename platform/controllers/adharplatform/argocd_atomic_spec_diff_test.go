package adharplatform

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"
)

// atomicSchemalessKinds returns every kind a shipped CRD declares with a
// top-level field that is BOTH x-kubernetes-map-type: atomic and
// x-kubernetes-preserve-unknown-fields. Argo CD 3.6 owns such a field as one
// path, while its server-side diff enumerates what is inside it, so
// removeWebhookMutation reverts every change inside to the live value: a
// changed object of that kind reads Synced and never deploys (AWS, 2026-12-10).
func atomicSchemalessKinds(t *testing.T) map[string]bool {
	t.Helper()
	kinds := map[string]bool{}
	err := filepath.Walk(stackPackagesDir(t), func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return err
		}
		b, _ := os.ReadFile(p)
		if !bytes.Contains(b, []byte("kind: CustomResourceDefinition")) || !bytes.Contains(b, []byte("x-kubernetes-map-type: atomic")) {
			return nil
		}
		for _, d := range strings.Split(string(b), "\n---\n") {
			var crd map[string]any
			if yaml.Unmarshal([]byte(d), &crd) != nil || crd["kind"] != "CustomResourceDefinition" {
				continue
			}
			kind, _ := dig(crd, "spec", "names", "kind").(string)
			for _, v := range asList(dig(crd, "spec", "versions")) {
				vm, _ := v.(map[string]any)
				props, _ := dig(vm, "schema", "openAPIV3Schema", "properties").(map[string]any)
				for _, f := range props {
					fm, _ := f.(map[string]any)
					if fm["x-kubernetes-map-type"] == "atomic" && fm["x-kubernetes-preserve-unknown-fields"] == true {
						kinds[kind] = true
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return kinds
}

// shipsKinds reports which of kinds the kustomization rooted at dir deploys,
// following its local resource directories (files are matched by their
// top-level `kind:` line, so seed-time templates count).
func shipsKinds(t *testing.T, dir string, kinds map[string]bool, seen map[string]bool) []string {
	t.Helper()
	if seen[dir] {
		return nil
	}
	seen[dir] = true
	var found []string
	kindLine := regexp.MustCompile(`(?m)^kind: (\w+)\s*$`)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !(strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yaml.tmpl")) {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(dir, name))
		for _, m := range kindLine.FindAllStringSubmatch(string(b), -1) {
			if kinds[m[1]] {
				found = append(found, name+":"+m[1])
			}
		}
		if name == "kustomization.yaml" {
			var k map[string]any
			_ = yaml.Unmarshal(b, &k)
			for _, r := range toStrings(asList(k["resources"])) {
				if sub := filepath.Join(dir, r); !strings.Contains(r, "://") {
					if st, err := os.Stat(sub); err == nil && st.IsDir() {
						found = append(found, shipsKinds(t, sub, kinds, seen)...)
					}
				}
			}
		}
	}
	return found
}

const compareInFull = "IncludeMutationWebhook=true"

func TestArgoWorkflowsDefinitionsAreComparedInFull(t *testing.T) {
	kinds := atomicSchemalessKinds(t)
	for _, k := range []string{"ClusterWorkflowTemplate", "WorkflowTemplate", "CronWorkflow"} {
		if !kinds[k] {
			t.Fatalf("no shipped CRD declares %s with an atomic schemaless field; this guard no longer finds what it protects (found %v)", k, kinds)
		}
	}
	// Platform packages: every ApplicationSet element whose source deploys such
	// a kind carries the compare option, through the templatePatch.
	for _, appset := range []string{"adhar-appset-production.yaml", "adhar-appset-local.yaml"} {
		var as map[string]any
		b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "..", appset))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(b, &as); err != nil {
			t.Fatal(err)
		}
		patch, _ := dig(as, "spec", "templatePatch").(string)
		tpl, err := template.New(appset).Funcs(sprig.TxtFuncMap()).Option("missingkey=error").Parse(patch)
		if err != nil {
			t.Fatalf("%s: templatePatch: %v", appset, err)
		}
		checked := 0
		for _, g := range asList(dig(as, "spec", "generators")) {
			gm, _ := g.(map[string]any)
			for _, el := range asList(dig(gm, "list", "elements")) {
				em, _ := el.(map[string]any)
				path, _ := em["manifestPath"].(string)
				shipped := shipsKinds(t, filepath.Join(stackPackagesDir(t), path), kinds, map[string]bool{})
				if len(shipped) == 0 {
					continue
				}
				checked++
				var out bytes.Buffer
				if err := tpl.Execute(&out, em); err != nil {
					t.Fatalf("%s: templatePatch for %v: %v", appset, em["name"], err)
				}
				var rendered map[string]any
				_ = yaml.Unmarshal(out.Bytes(), &rendered)
				if got, _ := dig(rendered, "metadata", "annotations", "argocd.argoproj.io/compare-options").(string); !strings.Contains(got, compareInFull) {
					sort.Strings(shipped)
					t.Errorf("%s: element %v deploys %v but its Application is not compared with %s: a change inside their spec reads Synced and never deploys",
						appset, em["name"], shipped, compareInFull)
				}
			}
		}
		if checked == 0 {
			t.Errorf("%s: no element deploys an atomic-spec kind; the scan is broken", appset)
		}
	}
	// Team sources: every Argo CD Application a composition makes can carry
	// WorkflowTemplates (deploy/base/workflows, automation/workflows).
	comps := filepath.Join("..", "..", "controlplane", "configuration", "compositions")
	appStart := regexp.MustCompile(`(?m)^(\s*)apiVersion: argoproj\.io/v1alpha1\n\s*kind: Application\n`)
	n := 0
	_ = filepath.Walk(comps, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return err
		}
		b, _ := os.ReadFile(p)
		s := string(b)
		for _, loc := range appStart.FindAllStringIndex(s, -1) {
			n++
			rest := s[loc[1]:]
			if i := strings.Index(rest, "\n"+strings.Repeat(" ", len(appStart.FindStringSubmatch(s[loc[0]:loc[1]])[1]))+"spec:"); i > 0 {
				rest = rest[:i]
			}
			if !strings.Contains(rest, "argocd.argoproj.io/compare-options: "+compareInFull) {
				t.Errorf("%s: a composed Argo CD Application is not compared with %s", p, compareInFull)
			}
		}
		return nil
	})
	if n < 4 {
		t.Errorf("found %d composed Applications; want at least the project automation app and the three application compositions", n)
	}
}
