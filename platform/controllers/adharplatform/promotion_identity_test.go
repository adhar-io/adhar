package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The platform's promotion pipeline copies one environment's config.yaml over the
// next one's, and each file names its environment. A bare copy left the
// environments repo's test/config.yaml saying `environment: dev` after the first
// dev -> test promotion (BYO, 2026-12-15), and prod would have inherited it. Every
// Stage that copies a config must set the target's identity back, after the copy
// and before the commit.
func TestPromotionKeepsEachEnvironmentsIdentity(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "application/kargo/manifests/promotion-pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	envOf := regexp.MustCompile(`^\./src/([a-z]+)/config\.yaml$`)
	copies := 0
	for _, doc := range strings.Split(string(b), "\n---") {
		var stage struct {
			Kind     string
			Metadata struct{ Name string }
			Spec     struct {
				PromotionTemplate struct {
					Spec struct {
						Steps []struct {
							Uses   string
							Config map[string]any
						}
					}
				} `json:"promotionTemplate"`
			}
		}
		if yaml.Unmarshal([]byte(doc), &stage) != nil || stage.Kind != "Stage" {
			continue
		}
		steps := stage.Spec.PromotionTemplate.Spec.Steps
		for i, st := range steps {
			if st.Uses != "copy" {
				continue
			}
			m := envOf.FindStringSubmatch(stringOf(st.Config["outPath"]))
			if m == nil {
				continue
			}
			copies++
			target := m[1]
			if target != stage.Metadata.Name {
				t.Errorf("Stage %s copies into %s's config", stage.Metadata.Name, target)
			}
			fixed := false
			for _, later := range steps[i+1:] {
				if later.Uses == "git-commit" {
					break
				}
				if later.Uses != "yaml-update" || stringOf(later.Config["path"]) != stringOf(st.Config["outPath"]) {
					continue
				}
				updates, _ := later.Config["updates"].([]any)
				for _, u := range updates {
					um, _ := u.(map[string]any)
					if stringOf(um["key"]) == "environment" && stringOf(um["value"]) == target {
						fixed = true
					}
				}
			}
			if !fixed {
				t.Errorf("Stage %s copies a config into %s but does not set `environment: %s` before committing: the promoted file names the source environment",
					stage.Metadata.Name, stringOf(st.Config["outPath"]), target)
			}
		}
	}
	if copies < 2 {
		t.Fatalf("found %d config copies; the promotion pipeline no longer looks the way this test reads it", copies)
	}
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}
