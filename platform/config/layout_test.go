package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// configSections is the ONE layout every example and root config follows: the
// top-level keys in this order, each introduced by exactly this header line as
// the first line of the comment block directly above it. A reader who knows one
// file finds everything in the same place in every other, and the root configs
// read as their example with real values filled in.
var configSections = []struct{ key, header string }{
	{"globalSettings", "# ─── 1. Global settings ─────────────────────────────────────────────────────"},
	{"providers", "# ─── 2. Providers ───────────────────────────────────────────────────────────"},
	{"environmentTemplates", "# ─── 3. Environment templates ───────────────────────────────────────────────"},
	{"environments", "# ─── 4. Environments ────────────────────────────────────────────────────────"},
}

var topLevelKey = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_]*):`)

// layoutProblems checks one file's text against configSections.
func layoutProblems(text string) []string {
	var out []string
	lines := strings.Split(text, "\n")
	if !strings.HasPrefix(lines[0], "# Adhar") {
		out = append(out, "does not open with the `# Adhar …` header saying what the file is for")
	}
	var keys []string
	headerAbove := map[string]string{}
	for i, line := range lines {
		m := topLevelKey.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		keys = append(keys, m[1])
		// The first line of the comment block directly above the key.
		j := i - 1
		for j >= 0 && strings.HasPrefix(lines[j], "#") {
			j--
		}
		if j+1 < i {
			headerAbove[m[1]] = lines[j+1]
		}
	}
	want := make([]string, len(configSections))
	for i, s := range configSections {
		want[i] = s.key
	}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		out = append(out, "top-level keys are "+strings.Join(keys, ", ")+"; want "+strings.Join(want, ", "))
	}
	for _, s := range configSections {
		if got := headerAbove[s.key]; got != s.header {
			out = append(out, s.key+" is introduced by "+quoteOrNone(got)+", want "+s.header)
		}
		if n := strings.Count(text, s.header); n != 1 {
			out = append(out, "the header for "+s.key+" appears "+string(rune('0'+n))+" times")
		}
	}
	return out
}

func quoteOrNone(s string) string {
	if s == "" {
		return "no comment"
	}
	return "\"" + s + "\""
}

func TestEveryConfigFileHasTheSameLayout(t *testing.T) {
	root := repoRoot(t)
	for _, f := range existingConfigFiles(t) {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range layoutProblems(string(raw)) {
			t.Errorf("%s: %s", f, p)
		}
	}
}

// The control: each kind of drift is caught.
func TestLayoutProblemsCatchesDrift(t *testing.T) {
	good := "# Adhar on X\n\n"
	for _, s := range configSections {
		good += s.header + "\n# what it is\n" + s.key + ":\n  a: 1\n\n"
	}
	if p := layoutProblems(good); len(p) != 0 {
		t.Fatalf("a good file is refused: %v", p)
	}
	for name, bad := range map[string]string{
		"no file header":   strings.Replace(good, "# Adhar on X", "# config", 1),
		"missing header":   strings.Replace(good, configSections[2].header+"\n", "", 1),
		"reordered":        strings.Replace(strings.Replace(good, "environmentTemplates:", "tmp:", 1), "environments:\n", "environmentTemplates:\n", 1),
		"extra top level":  good + "apiVersion: v1alpha1\n",
		"renamed header":   strings.Replace(good, "2. Providers", "2. Provider", 1),
		"header elsewhere": strings.Replace(good, configSections[1].header+"\n# what it is\n", "# what it is\n", 1) + configSections[1].header + "\n",
	} {
		if p := layoutProblems(bad); len(p) == 0 {
			t.Errorf("%s: not caught", name)
		}
	}
}
