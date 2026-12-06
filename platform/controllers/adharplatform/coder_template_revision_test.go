package adharplatform

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A Coder template seed decides "nothing to do" from the stamp in the
// template's description. While that stamp was a hand-bumped name, a fix to the
// template (envbuilder v1.3.0 -> 1.3.0, 2026-12-06) without a bump was reported
// "already at adhar-devcontainer-v2" and never reached Coder: every cloud
// environment kept pulling an image that does not exist. The stamp must carry a
// hash of the template's own content, and both the check and the stamp must use it.
func TestCoderTemplateSeedsStampTheTemplateContent(t *testing.T) {
	for _, c := range []struct{ file, cm, hashed string }{
		{"application/coder/manifests/templates-seed.yaml", "coder-templates-seed", "/opt/coder-templates-seed/run.sh"},
		{"application/coder/manifests/devcontainer-template.yaml", "coder-devcontainer-template-seed", "/opt/coder-devcontainer-template/main.tf"},
	} {
		run := ""
		for _, doc := range strings.Split(readStackFile(t, c.file), "\n---") {
			var m struct {
				Kind     string                `json:"kind"`
				Metadata struct{ Name string } `json:"metadata"`
				Data     map[string]string     `json:"data"`
			}
			if yaml.Unmarshal([]byte(doc), &m) == nil && m.Kind == "ConfigMap" && m.Metadata.Name == c.cm {
				run = m.Data["run.sh"]
			}
		}
		if run == "" {
			t.Fatalf("%s: ConfigMap %s has no run.sh", c.file, c.cm)
		}
		rev := regexp.MustCompile(`(?m)^\s*REV="\$\{[A-Z_]+\}\+\$\((.*)\)"`).FindStringSubmatch(run)
		if rev == nil || !strings.Contains(rev[1], "sha256sum") || !strings.Contains(rev[1], c.hashed) {
			t.Errorf("%s: REV is not the revision plus a sha256 of %s", c.file, c.hashed)
		}
		if !strings.Contains(run, `grep -qF "(${REV})"`) {
			t.Errorf("%s: the idempotency check does not compare the content-stamped REV", c.file)
		}
		stamped := regexp.MustCompile(`--description "[^"]*\(\$\{REV\}\)"`).MatchString(run) ||
			(strings.Contains(run, `STAMP="${REV}"`) && regexp.MustCompile(`--description "[^"]*\(\$\{STAMP\}\)"`).MatchString(run))
		if !stamped {
			t.Errorf("%s: the template description is not stamped with REV", c.file)
		}
	}
}
