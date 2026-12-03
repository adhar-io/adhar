package adharplatform

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A Tekton step script with no shebang runs under the image's /bin/sh, and on
// the alpine/busybox images CI uses that is ash, not bash — even in the
// `bash:5.2` image. detect-toolchain used `compgen -G` that way (found on GCP,
// 2026-12-04): the step logged "compgen: not found", `set -e` does not stop on
// a failed `&&` list, so e2e stayed false and NO build ever ran its Playwright
// suite, silently. The behavioural test cannot catch it on a laptop, because
// macOS's /bin/sh is bash and has compgen. So: a script without a shebang may
// not use a bash-only builtin or construct.
var (
	bashOnly = regexp.MustCompile(`(^|[\s;&|(])(compgen|shopt|mapfile|readarray|declare|typeset|pushd|popd)\s|<\(|\$\{[A-Za-z_][A-Za-z0-9_]*\[|\[\[\s`)
	shQuoted = regexp.MustCompile(`'[^']*'`) // awk/sed programs carry [[:space:]] and the like
)

// stepScripts yields every step that carries a script, at any depth: Tasks,
// Pipelines' inline taskSpecs, and the PipelineRuns TriggerTemplates stamp out.
func stepScripts(o any, yield func(name, script string)) {
	switch v := o.(type) {
	case map[string]any:
		for k, c := range v {
			if steps, ok := c.([]any); ok && k == "steps" {
				for _, s := range steps {
					if m, ok := s.(map[string]any); ok {
						if script, _ := m["script"].(string); script != "" {
							name, _ := m["name"].(string)
							yield(name, script)
						}
					}
				}
				continue
			}
			stepScripts(c, yield)
		}
	case []any:
		for _, c := range v {
			stepScripts(c, yield)
		}
	}
}

func TestTektonStepScriptsWithoutAShebangArePOSIX(t *testing.T) {
	root := stackPackagesDir(t)
	seen := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return nil
		}
		b, _ := os.ReadFile(path)
		if !strings.Contains(string(b), "tekton.dev/") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		for {
			var doc map[string]any
			if dec.Decode(&doc) != nil {
				break
			}
			if api, _ := doc["apiVersion"].(string); !strings.Contains(api, "tekton.dev/") {
				continue
			}
			kind, _ := doc["kind"].(string)
			name, _ := dig(doc, "metadata", "name").(string)
			stepScripts(doc, func(step, script string) {
				seen++
				if strings.HasPrefix(strings.TrimSpace(script), "#!") {
					return
				}
				for _, line := range strings.Split(script, "\n") {
					code := strings.TrimSpace(line)
					if strings.HasPrefix(code, "#") {
						continue
					}
					if m := bashOnly.FindString(shQuoted.ReplaceAllString(code, "''")); m != "" {
						t.Errorf("%s %s/%s step %q uses %q with no shebang; /bin/sh there is not bash — add `#!/usr/bin/env bash` or write it in POSIX sh:\n  %s",
							rel, kind, name, step, strings.TrimSpace(m), code)
					}
				}
			})
		}
		return nil
	})
	if seen < 30 {
		t.Fatalf("only %d Tekton step scripts found; the walk is not reading the stack", seen)
	}
}
