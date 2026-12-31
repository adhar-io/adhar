package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The shipped example for each cloud must have the same SHAPE as the live config
// it was derived from.
//
// The two sets are deliberately separate: `config.<cloud>.yaml` at the repo root
// holds an operator's real hostnames, account ids and zone ids and is gitignored,
// while `examples/<cloud>-config.yaml` is the placeholder-only version that ships.
// Nothing links them, so a field added to the live file while debugging a cloud is
// invisible to the example — and the example is what the next person copies. That
// happened immediately: `dnsProvider` was added to the live DigitalOcean and Civo
// configs and neither example had it, so anyone starting from the shipped file got
// self-signed TLS and no DNS records with nothing to suggest why.
//
// Values are NOT compared — placeholders differ from real values by design. Only
// the set of key paths.
//
// An OPTIONAL block the example documents commented out (`smtp:` — shipping it
// live with placeholders would point a platform at a mail server that does not
// exist and turn on verification nobody can complete) counts as present when the
// live file sets it; it never counts as an extra the live file lacks.
//
// Skipped per-pair when the live file is absent, which is the normal case in CI and
// for any cloud an operator does not use. This catches drift where the live file
// exists, which is exactly where it is created.
func TestExamplesMatchTheLiveConfigShape(t *testing.T) {
	root := repoRoot(t)
	pairs := []struct{ live, example string }{
		{"config.aws.yaml", "examples/aws-config.yaml"},
		{"config.azure.yaml", "examples/azure-config.yaml"},
		{"config.gcp.yaml", "examples/gcp-config.yaml"},
		{"config.digitalocean.yaml", "examples/digitalocean-config.yaml"},
		{"config.civo.yaml", "examples/civo-config.yaml"},
	}

	for _, p := range pairs {
		t.Run(p.live, func(t *testing.T) {
			livePath := filepath.Join(root, p.live)
			if _, err := os.Stat(livePath); os.IsNotExist(err) {
				t.Skipf("%s is not present (gitignored; absent in CI and for unused clouds)", p.live)
			}
			live := keyPaths(t, livePath)
			example := keyPaths(t, filepath.Join(root, p.example))
			documented := documentedKeyPaths(t, filepath.Join(root, p.example))

			if missing := difference(live, documented); len(missing) > 0 {
				t.Errorf("%s has keys the shipped example lacks — the example is what people copy, so add them (with placeholder values):\n  %v",
					p.live, missing)
			}
			if extra := difference(example, live); len(extra) > 0 {
				t.Errorf("%s has keys the live config lacks. Either the live file has fallen behind, or the example documents something no longer supported:\n  %v",
					p.example, extra)
			}
		})
	}
}

// keyPaths is every key path in the document — shape without values.
func keyPaths(t *testing.T, path string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var doc interface{}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	applyTemplatesToShape(doc)
	out := map[string]bool{}
	walk(doc, "", out)
	return out
}

// commentedLine splits a comment line into the comment's own indent and its
// content (one space after `#` dropped); commentedHeader is a commented-out
// mapping key with no value right after the `#` — the start of a documented
// optional block at the indent the comment sits at (a header indented further,
// like `#   source:` under a commented-out `# - name: coder`, belongs to a
// commented list item and is left alone).
var (
	commentedLine   = regexp.MustCompile(`^(\s*)# ?(.*)$`)
	commentedHeader = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*:\s*$`)
	commentedEntry  = regexp.MustCompile(`^(\s*)(?:[A-Za-z_][A-Za-z0-9_-]*:(?:\s|$)|- )`)
)

// documentedKeyPaths is every key path of the example with its commented-out
// BLOCKS uncommented in place: a `# key:` header with no value and the
// commented lines indented under it (`#   host: …`), so an optional block the
// example documents has the shape it would have if someone filled it in.
// Prose comments — even ones that read like `word: text` — stay comments.
func documentedKeyPaths(t *testing.T, path string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	lines := strings.Split(string(raw), "\n")
	for i := 0; i < len(lines); i++ {
		m := commentedLine.FindStringSubmatch(lines[i])
		if m == nil || !commentedHeader.MatchString(m[2]) {
			continue
		}
		indent := m[1]
		lines[i] = indent + m[2]
		for i+1 < len(lines) {
			c := commentedLine.FindStringSubmatch(lines[i+1])
			if c == nil || c[1] != indent || !commentedEntry.MatchString(c[2]) || !strings.HasPrefix(c[2], " ") {
				break
			}
			i++
			lines[i] = indent + c[2]
		}
	}
	var doc interface{}
	if err := yaml.Unmarshal([]byte(strings.Join(lines, "\n")), &doc); err != nil {
		t.Fatalf("%s: its commented-out keys do not form valid YAML once uncommented, so they no longer document a block someone can fill in: %v", path, err)
	}
	applyTemplatesToShape(doc)
	out := map[string]bool{}
	walk(doc, "", out)
	return out
}

// applyTemplatesToShape gives every environment the keys its template supplies,
// as Config.effectiveEnvironment does, so that an environment stating a value
// itself and one inheriting it from its template have the same shape: the
// operator's dev starting larger than the example's is a value, not a key.
func applyTemplatesToShape(doc interface{}) {
	root, _ := doc.(map[string]interface{})
	templates, _ := root["environmentTemplates"].(map[string]interface{})
	envs, _ := root["environments"].(map[string]interface{})
	for _, e := range envs {
		env, _ := e.(map[string]interface{})
		name, _ := env["template"].(string)
		tmpl, _ := templates[name].(map[string]interface{})
		for k, v := range tmpl {
			if k == "clusterConfig" {
				own, _ := env[k].([]interface{})
				stated := map[interface{}]bool{}
				for _, item := range own {
					if m, ok := item.(map[string]interface{}); ok {
						stated[m["key"]] = true
					}
				}
				tl, _ := v.([]interface{})
				for _, item := range tl {
					if m, ok := item.(map[string]interface{}); ok && !stated[m["key"]] {
						own = append(own, item)
					}
				}
				env[k] = own
				continue
			}
			if _, ok := env[k]; !ok {
				env[k] = v
			}
		}
	}
}

func walk(node interface{}, prefix string, out map[string]bool) {
	switch v := node.(type) {
	case map[string]interface{}:
		for k, child := range v {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			out[p] = true
			walk(child, p, out)
		}
	case []interface{}:
		for _, item := range v {
			// clusterConfig is a list of {key,value} pairs; a new tuning knob is a
			// new `key`, so index them by it rather than by position.
			if m, ok := item.(map[string]interface{}); ok {
				if key, ok := m["key"]; ok {
					out[fmt.Sprintf("%s[%v]", prefix, key)] = true
					continue
				}
			}
			walk(item, prefix+"[]", out)
		}
	}
}

func difference(a, b map[string]bool) []string {
	var only []string
	for k := range a {
		if !b[k] {
			only = append(only, k)
		}
	}
	sort.Strings(only)
	return only
}

// repoRoot walks up until it finds go.mod, so the test does not depend on where it
// is run from.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find the repository root (no go.mod above the test)")
		}
		dir = parent
	}
}
