package adharplatform

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Tekton substitutes $(params.x) into a step's script TEXT before the shell
// parses it, so a param carrying shell syntax runs as code. app-ci's revision
// is the pushed commit SHA from the webhook body, and gitops-writeback ran
// `REV="$(params.revision)"` holding the Gitea ADMIN credential: a POST to the
// (then unauthenticated) app-ci listener with `"after": "x\"; <command>; \""`
// was a shell in that step (found 2026-12-05). Every param now reaches a
// script as an environment variable — Tekton substitutes into an env VALUE,
// which nothing parses — and the script reads "${PARAM_X}".
//
// The guard covers every step script in the stack, and every step that runs a
// shell with `-c` over its args (the same paste, in another field).

// tektonVar is any Tekton variable reference: $(params.x), $(params["x"]),
// $(context.taskRun.name), $(tasks.t.results.r), … Shell command substitution
// — $(date), $(cat "$f") — never starts with one of these roots followed by a
// dot or a bracket.
var tektonVar = regexp.MustCompile(`\$\((?:params|tt\.params|context|tasks|steps|step|workspaces|results|inputs|outputs|resources)[.\[][^)]*\)`)

// The substitutions that may stay in a script: what Tekton itself decides — a
// path it mounts, whether a workspace is bound — never a value a caller supplies.
var tektonScriptSafe = []*regexp.Regexp{
	regexp.MustCompile(`^\$\(workspaces\.[A-Za-z0-9_-]+\.(path|bound)\)$`),
	regexp.MustCompile(`^\$\(results\.[A-Za-z0-9_-]+\.path\)$`),
}

var shellCommands = map[string]bool{"sh": true, "bash": true, "/bin/sh": true, "/bin/bash": true, "/usr/bin/env": true}

// stepShellArgs yields the args of every step whose command is a shell given
// `-c`: those args are a script too.
func stepShellArgs(o any, yield func(name, script string)) {
	switch v := o.(type) {
	case map[string]any:
		for k, c := range v {
			if steps, ok := c.([]any); ok && k == "steps" {
				for _, s := range steps {
					m, _ := s.(map[string]any)
					cmd := toSlice(m["command"])
					args := toSlice(m["args"])
					argv := append(append([]any{}, cmd...), args...)
					if len(cmd) == 0 || !shellCommands[toString(cmd[0])] {
						continue
					}
					for i, a := range argv {
						if toString(a) == "-c" {
							var rest []string
							for _, r := range argv[i+1:] {
								rest = append(rest, toString(r))
							}
							name, _ := m["name"].(string)
							yield(name, strings.Join(rest, "\n"))
							break
						}
					}
				}
				continue
			}
			stepShellArgs(c, yield)
		}
	case []any:
		for _, c := range v {
			stepShellArgs(c, yield)
		}
	}
}

// forEachTektonDoc decodes every Tekton (and Tekton Triggers) document in the
// stack's packages.
func forEachTektonDoc(t *testing.T, fn func(rel string, doc map[string]any)) {
	t.Helper()
	root := stackPackagesDir(t)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yaml.tmpl")) {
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
			if err := dec.Decode(&doc); err != nil {
				break
			}
			if api, _ := doc["apiVersion"].(string); strings.Contains(api, "tekton.dev/") {
				fn(rel, doc)
			}
		}
		return nil
	})
}

func TestNoTektonStepScriptSubstitutesIntoTheShell(t *testing.T) {
	scripts := 0
	check := func(rel, kind, name, step, field, script string) {
		scripts++
		for _, line := range strings.Split(script, "\n") {
			for _, m := range tektonVar.FindAllString(line, -1) {
				safe := false
				for _, re := range tektonScriptSafe {
					safe = safe || re.MatchString(m)
				}
				if !safe {
					t.Errorf("%s %s/%s step %q pastes %s into its %s, where the shell parses it; pass it as env "+
						"(stepTemplate.env: {name: PARAM_X, value: %q}) and read \"${PARAM_X}\":\n  %s",
						rel, kind, name, step, m, field, m, strings.TrimSpace(line))
				}
			}
		}
	}
	forEachTektonDoc(t, func(rel string, doc map[string]any) {
		kind, _ := doc["kind"].(string)
		name, _ := dig(doc, "metadata", "name").(string)
		stepScripts(doc, func(step, script string) { check(rel, kind, name, step, "script", script) })
		stepShellArgs(doc, func(step, script string) { check(rel, kind, name, step, "shell -c args", script) })
	})
	if scripts < 35 {
		t.Fatalf("read only %d step scripts; this guard is not reading the stack's Tasks", scripts)
	}
}

// paramEnvRef is a script reading a param through its environment.
var paramEnvRef = regexp.MustCompile(`\$\{?((?:PARAM|CONTEXT)_[A-Z0-9_]+)`)

// Every PARAM_/CONTEXT_ variable a script reads is declared on its step or its
// Task's stepTemplate, from the param of the same name: a misspelt variable
// expands to nothing, which reads as "no value given", never as an error.
func TestEveryParamEnvAStepReadsIsDeclared(t *testing.T) {
	checked := 0
	forEachTektonDoc(t, func(rel string, doc map[string]any) {
		if doc["kind"] != "Task" {
			return
		}
		name, _ := dig(doc, "metadata", "name").(string)
		spec, _ := doc["spec"].(map[string]any)
		params := map[string]bool{}
		for _, p := range toSlice(spec["params"]) {
			if m, ok := p.(map[string]any); ok {
				params[toString(m["name"])] = true
			}
		}
		envOf := func(o any) map[string]string {
			out := map[string]string{}
			m, _ := o.(map[string]any)
			for _, e := range toSlice(m["env"]) {
				m, _ := e.(map[string]any)
				if v, ok := m["value"].(string); ok {
					out[toString(m["name"])] = v
				}
			}
			return out
		}
		template := envOf(spec["stepTemplate"])
		for envName, v := range template {
			if !strings.HasPrefix(envName, "PARAM_") {
				continue
			}
			m := regexp.MustCompile(`^\$\(params\.([A-Za-z0-9_-]+)\)$`).FindStringSubmatch(v)
			if m == nil || !params[m[1]] {
				t.Errorf("%s Task/%s: stepTemplate env %s = %q is not one of the Task's params", rel, name, envName, v)
			}
		}
		for _, s := range toSlice(spec["steps"]) {
			step, _ := s.(map[string]any)
			script := toString(step["script"])
			for _, a := range toSlice(step["args"]) {
				script += "\n" + toString(a)
			}
			own := envOf(step)
			var missing []string
			for _, m := range paramEnvRef.FindAllStringSubmatch(script, -1) {
				checked++
				if _, ok := own[m[1]]; ok {
					continue
				}
				if _, ok := template[m[1]]; !ok {
					missing = append(missing, m[1])
				}
			}
			if len(missing) > 0 {
				sort.Strings(missing)
				t.Errorf("%s Task/%s step %q reads %v, which neither the step nor the stepTemplate declares", rel, name, step["name"], missing)
			}
		}
	})
	if checked < 80 {
		t.Fatalf("checked only %d PARAM_ references; the scripts no longer read params this way?", checked)
	}
}
