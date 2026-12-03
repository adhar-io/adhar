package adharplatform

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Platform readers (the `view` aggregation adhar-platform-crd-view, bound
// cluster-wide to platform-viewer and below every edit/admin) must be able to
// read every Kyverno object the stack ships, and the policy reports. Since
// Kyverno 1.20 every policy is a policies.kyverno.io type, and the role still
// named only the legacy kyverno.io group, so no platform reader could see a
// single policy (2026-12-02). This pins the role against what the stack ACTUALLY
// ships: a new Kyverno group, or a new kind outside a wildcard rule, fails here.
func TestEveryShippedKyvernoGroupIsReadableByPlatformReaders(t *testing.T) {
	root := stackPackagesDir(t)

	// group -> kinds the stack ships (policy-test fixtures are CLI input, not
	// cluster objects, and cli.kyverno.io is the CLI's own test format).
	shipped := map[string]map[string]bool{}
	avRe := regexp.MustCompile(`(?m)^apiVersion:\s*([a-z0-9.-]+)/[a-z0-9]+\s*$`)
	kindRe := regexp.MustCompile(`(?m)^kind:\s*([A-Za-z]+)\s*$`)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "policy-tests" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".yaml") && !strings.HasSuffix(p, ".yml") && !strings.HasSuffix(p, ".tmpl") {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, doc := range strings.Split(string(b), "\n---") {
			av := avRe.FindStringSubmatch(doc)
			k := kindRe.FindStringSubmatch(doc)
			if av == nil || k == nil {
				continue
			}
			g := av[1]
			if g == "cli.kyverno.io" || !(strings.Contains(g, "kyverno") || g == "wgpolicyk8s.io") {
				continue
			}
			if shipped[g] == nil {
				shipped[g] = map[string]bool{}
			}
			shipped[g][k[1]] = true
		}
		return nil
	})
	if len(shipped["policies.kyverno.io"]) == 0 {
		t.Fatal("found no policies.kyverno.io objects in the stack; the scan is broken (every shipped policy is one)")
	}
	// Policy reports are what a reader looks at most; the stack ships none (the
	// controller writes them), so they are required explicitly.
	if shipped["wgpolicyk8s.io"] == nil {
		shipped["wgpolicyk8s.io"] = map[string]bool{}
	}
	shipped["wgpolicyk8s.io"]["PolicyReport"] = true
	shipped["wgpolicyk8s.io"]["ClusterPolicyReport"] = true

	b, err := os.ReadFile(filepath.Join(root, "security/keycloak/manifests/k8s-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var rules []any
	for _, doc := range strings.Split(string(b), "\n---\n") {
		var m map[string]any
		if yaml.Unmarshal([]byte(doc), &m) != nil || m == nil {
			continue
		}
		if m["kind"] == "ClusterRole" && dig(m, "metadata", "name") == "adhar-platform-crd-view" {
			if dig(m, "metadata", "labels", "rbac.authorization.k8s.io/aggregate-to-view") != "true" {
				t.Error("adhar-platform-crd-view no longer aggregates into view; platform readers would get none of it")
			}
			rules, _ = m["rules"].([]any)
		}
	}
	if rules == nil {
		t.Fatal("ClusterRole adhar-platform-crd-view not found in k8s-rbac.yaml")
	}

	plural := func(kind string) string {
		k := strings.ToLower(kind)
		if strings.HasSuffix(k, "y") {
			return k[:len(k)-1] + "ies"
		}
		return k + "s"
	}
	readable := func(group, resource string) bool {
		for _, r := range rules {
			rm, _ := r.(map[string]any)
			groups, _ := rm["apiGroups"].([]any)
			res, _ := rm["resources"].([]any)
			verbs, _ := rm["verbs"].([]any)
			has := func(list []any, v string) bool {
				for _, x := range list {
					if x == v || x == "*" {
						return true
					}
				}
				return false
			}
			if has(groups, group) && has(res, resource) && has(verbs, "get") && has(verbs, "list") && has(verbs, "watch") {
				return true
			}
		}
		return false
	}
	for g, kinds := range shipped {
		for k := range kinds {
			if !readable(g, plural(k)) {
				t.Errorf("platform readers cannot read %s.%s (kind %s, shipped by the stack); add it to adhar-platform-crd-view", plural(k), g, k)
			}
		}
	}
}
