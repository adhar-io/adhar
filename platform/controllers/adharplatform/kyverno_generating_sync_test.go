package adharplatform

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A synchronized GeneratingPolicy deletes what it generated when its trigger
// stops matching — but only when a matchCondition says so. Found on a live
// Kyverno 1.20 admission controller (throwaway Kind, 2026-12-01): removing
// adhar.io/environment from a namespace left sync-harbor-pull-secret's two
// copies in place for hours, because the API server still sends that UPDATE
// (the OLD namespace matched the webhook's objectSelector) and the generator
// then treats a new object outside the objectSelector as unmatched, not as a
// trigger that no longer matches. preview-namespace-guardrails, whose
// matchCondition re-checks adhar.io/preview on the new object, deleted its
// ResourceQuota and LimitRange the moment the label became "false". The legacy
// generate rules (synchronize: true) deleted downstream in both cases.
//
// So every synchronized GeneratingPolicy that selects its trigger by label
// re-checks each selector key in a matchCondition. The CLI fixtures cannot see
// this: `kyverno test` evaluates one admission, not the controller's reaction
// to the next one.
func TestSynchronizedGeneratingPoliciesRecheckTheirSelector(t *testing.T) {
	root := stackPackagesDir(t)
	found := 0
	var failures []string
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() && (info.Name() == "policy-tests" || info.Name() == "tests") {
			return filepath.SkipDir
		}
		if info.IsDir() || !(strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".tmpl")) {
			return nil
		}
		raw, _ := os.ReadFile(p)
		if !strings.Contains(string(raw), "GeneratingPolicy") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		for _, doc := range strings.Split(string(raw), "\n---") {
			var m map[string]any
			if yaml.Unmarshal([]byte(doc), &m) != nil || m == nil {
				continue
			}
			if toString(m["kind"]) != "GeneratingPolicy" || !strings.HasPrefix(toString(m["apiVersion"]), "policies.kyverno.io/") {
				continue
			}
			found++
			name := toString(dig(m, "metadata", "name"))
			if dig(m, "spec", "evaluation", "synchronize", "enabled") != true {
				continue
			}
			sel, _ := dig(m, "spec", "matchConstraints", "objectSelector").(map[string]any)
			var keys []string
			if ml, ok := sel["matchLabels"].(map[string]any); ok {
				for k := range ml {
					keys = append(keys, k)
				}
			}
			for _, e := range toSlice(sel["matchExpressions"]) {
				if em, ok := e.(map[string]any); ok {
					keys = append(keys, toString(em["key"]))
				}
			}
			sort.Strings(keys)
			var conds []string
			for _, c := range toSlice(dig(m, "spec", "matchConditions")) {
				if cm, ok := c.(map[string]any); ok {
					conds = append(conds, toString(cm["expression"]))
				}
			}
			for _, k := range keys {
				rechecked := false
				for _, e := range conds {
					if strings.Contains(e, "'"+k+"'") || strings.Contains(e, `"`+k+`"`) {
						rechecked = true
					}
				}
				if !rechecked {
					failures = append(failures, rel+": GeneratingPolicy "+name+" selects its trigger on label "+k+
						" but no matchCondition re-checks it on the new object; a trigger that LOSES the label keeps everything generated for it")
				}
			}
		}
		return nil
	})
	if found < 2 {
		t.Fatalf("found %d GeneratingPolicies under %s; expected at least sync-harbor-pull-secret and preview-namespace-guardrails", found, root)
	}
	for _, f := range failures {
		t.Error(f)
	}
}
