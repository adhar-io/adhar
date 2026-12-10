/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The shared vectors (testdata/validate-v1.json) are the source of truth the
// console's TypeScript validator is held to (§7.7, INV-T9). A rule the Go
// validator has and no vector exercises is a rule the console can silently
// lack: the designer then offers a definition the start activity refuses. So
// every error the validator can raise, and every Argo field it refuses by
// name (§7.2's stated differences), must be produced by at least one vector.

type sharedVector struct {
	Name   string         `json:"name"`
	Spec   map[string]any `json:"spec"`
	OK     bool           `json:"ok"`
	Errors []string       `json:"errors"`
}

func sharedVectors(t *testing.T) []sharedVector {
	t.Helper()
	b, err := os.ReadFile("testdata/validate-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Validate []sharedVector `json:"validate"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Validate
}

func verdictOf(t *testing.T, spec map[string]any) Verdict {
	t.Helper()
	raw, _ := json.Marshal(spec)
	s, m, err := ParseSpec(raw)
	if err != nil {
		return Verdict{Errors: []Diagnostic{{Message: err.Error()}}}
	}
	return Validate(s, m)
}

// validatorRules returns every format string the validator passes to errf,
// as a pattern over the rendered message, keyed by its source line.
func validatorRules(t *testing.T) map[string]*regexp.Regexp {
	t.Helper()
	fs := token.NewFileSet()
	verb := regexp.MustCompile(`%[qdvs]`)
	rules := map[string]*regexp.Regexp{}
	// Every file holding a part of Validate.
	for _, file := range []string{"validate.go", "schedules.go"} {
		f, err := parser.ParseFile(fs, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "errf" || len(call.Args) < 2 {
				return true
			}
			lit, ok := call.Args[1].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				t.Errorf("%s: errf with a non-literal format cannot be checked for coverage", fs.Position(call.Pos()))
				return true
			}
			format, _ := strconv.Unquote(lit.Value)
			if format == "%v" {
				return true // a parser's error passed through; its own vectors are the parser's
			}
			parts := verb.Split(format, -1)
			for i := range parts {
				parts[i] = regexp.QuoteMeta(parts[i])
			}
			pos := fs.Position(call.Pos())
			rules[pos.Filename+":"+strconv.Itoa(pos.Line)+": "+format] = regexp.MustCompile("^" + strings.Join(parts, "(?s:.*)") + "$")
			return true
		})
	}
	if len(rules) < 40 {
		t.Fatalf("found only %d validator rules; the parser of validate.go is broken", len(rules))
	}
	return rules
}

func TestEveryValidatorRuleHasASharedVector(t *testing.T) {
	var messages []string
	for _, v := range sharedVectors(t) {
		for _, d := range verdictOf(t, v.Spec).Errors {
			messages = append(messages, d.Message)
		}
	}
	var missing []string
	for key, re := range validatorRules(t) {
		hit := false
		for _, m := range messages {
			if re.MatchString(m) {
				hit = true
				break
			}
		}
		if !hit {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Errorf("%s — no vector in testdata/validate-v1.json raises it", m)
	}
}

func TestEveryArgoOnlyFieldHasASharedVector(t *testing.T) {
	var messages []string
	for _, v := range sharedVectors(t) {
		for _, d := range verdictOf(t, v.Spec).Errors {
			messages = append(messages, d.Message)
		}
	}
	whys := map[string]bool{}
	for _, why := range argoOnly {
		whys[why] = true
	}
	for why := range whys {
		want := "Argo only: " + why + " cannot run"
		found := false
		for _, m := range messages {
			if strings.HasPrefix(m, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no shared vector refuses %q (Argo only)", why)
		}
	}
}

// A vector states the substrings it expects; one whose expectation is empty
// while it fails says nothing to the console and is refused.
func TestEverySharedVectorSaysWhatItExpects(t *testing.T) {
	names := map[string]bool{}
	for _, v := range sharedVectors(t) {
		if names[v.Name] {
			t.Errorf("duplicate vector name %q", v.Name)
		}
		names[v.Name] = true
		if !v.OK && len(v.Errors) == 0 {
			t.Errorf("%s: an invalid vector names no expected error", v.Name)
		}
		if v.OK && len(v.Errors) != 0 {
			t.Errorf("%s: a valid vector lists errors", v.Name)
		}
	}
}
