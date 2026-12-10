/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"fmt"
	"sort"
	"strings"
)

// Node phases, Argo's names (a DAG task's phase once it is settled).
const (
	NodeSucceeded = "Succeeded"
	NodeFailed    = "Failed"
	NodeErrored   = "Errored"
	NodeSkipped   = "Skipped" // `when` was false
	NodeOmitted   = "Omitted" // its depends can never be satisfied
	NodeRunning   = "Running" // continued as new: the next segment carries on
)

// TaskResult is what a depends expression reads of a settled task.
type TaskResult struct {
	Phase string
	// Items: per-item phases of a fan-out (withItems); empty otherwise.
	Items []string
}

// depExpr is a parsed depends expression (Argo's grammar: `a`, `a.Succeeded`,
// `a.Failed`, `a.Errored`, `a.Skipped`, `a.Omitted`, `a.Daemoned`,
// `a.AnySucceeded`, `a.AllFailed`, combined with &&, ||, ! and parentheses).
type depExpr interface {
	eval(r map[string]TaskResult) bool
	tasks(into map[string]bool)
}

type depAnd struct{ l, r depExpr }
type depOr struct{ l, r depExpr }
type depNot struct{ e depExpr }
type depRef struct{ task, result string }

func (e depAnd) eval(r map[string]TaskResult) bool { return e.l.eval(r) && e.r.eval(r) }
func (e depOr) eval(r map[string]TaskResult) bool  { return e.l.eval(r) || e.r.eval(r) }
func (e depNot) eval(r map[string]TaskResult) bool { return !e.e.eval(r) }
func (e depAnd) tasks(m map[string]bool)           { e.l.tasks(m); e.r.tasks(m) }
func (e depOr) tasks(m map[string]bool)            { e.l.tasks(m); e.r.tasks(m) }
func (e depNot) tasks(m map[string]bool)           { e.e.tasks(m) }
func (e depRef) tasks(m map[string]bool)           { m[e.task] = true }

func (e depRef) eval(r map[string]TaskResult) bool {
	t := r[e.task]
	switch e.result {
	case "":
		// A bare name: Argo's (Succeeded || Skipped || Daemoned).
		return t.Phase == NodeSucceeded || t.Phase == NodeSkipped
	case "Daemoned":
		return false // no daemons in contract 1
	case "AnySucceeded":
		for _, p := range t.Items {
			if p == NodeSucceeded {
				return true
			}
		}
		return false
	case "AllFailed":
		if len(t.Items) == 0 {
			return false
		}
		for _, p := range t.Items {
			if p != NodeFailed && p != NodeErrored {
				return false
			}
		}
		return true
	default:
		return t.Phase == e.result
	}
}

var depResults = map[string]bool{
	"Succeeded": true, "Failed": true, "Errored": true, "Skipped": true, "Omitted": true,
	"Daemoned": true, "AnySucceeded": true, "AllFailed": true,
}

// ParseDepends parses Argo's depends grammar. An empty string has no
// dependencies (nil).
func ParseDepends(s string) (depExpr, error) {
	p := &depParser{src: s}
	p.next()
	if p.tok == "" {
		return nil, nil
	}
	e, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.tok != "" {
		return nil, fmt.Errorf("depends %q: unexpected %q", s, p.tok)
	}
	return e, nil
}

// DependsOn are the tasks a depends expression (or a dependencies list) names,
// sorted.
func DependsOn(t Task) ([]string, error) {
	m := map[string]bool{}
	if t.Depends != "" {
		e, err := ParseDepends(t.Depends)
		if err != nil {
			return nil, err
		}
		if e != nil {
			e.tasks(m)
		}
	}
	for _, d := range t.Dependencies {
		m[d] = true
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// dependsExpr is the task's whole dependency condition: its depends, ANDed with
// each name of the legacy dependencies list.
func dependsExpr(t Task) (depExpr, error) {
	e, err := ParseDepends(t.Depends)
	if err != nil {
		return nil, err
	}
	for _, d := range t.Dependencies {
		var r depExpr = depRef{task: d}
		if e == nil {
			e = r
		} else {
			e = depAnd{e, r}
		}
	}
	return e, nil
}

type depParser struct {
	src string
	pos int
	tok string
}

func (p *depParser) next() {
	for p.pos < len(p.src) && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t' || p.src[p.pos] == '\n') {
		p.pos++
	}
	if p.pos >= len(p.src) {
		p.tok = ""
		return
	}
	rest := p.src[p.pos:]
	for _, op := range []string{"&&", "||"} {
		if strings.HasPrefix(rest, op) {
			p.tok, p.pos = op, p.pos+2
			return
		}
	}
	switch c := rest[0]; c {
	case '!', '(', ')', '.':
		p.tok, p.pos = string(c), p.pos+1
		return
	}
	end := p.pos
	for end < len(p.src) && isIdent(p.src[end]) {
		end++
	}
	if end == p.pos {
		p.tok, p.pos = string(p.src[p.pos]), p.pos+1 // an invalid character; the parser reports it
		return
	}
	p.tok, p.pos = p.src[p.pos:end], end
}

func isIdent(c byte) bool {
	return c == '-' || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func (p *depParser) or() (depExpr, error) {
	l, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.tok == "||" {
		p.next()
		r, err := p.and()
		if err != nil {
			return nil, err
		}
		l = depOr{l, r}
	}
	return l, nil
}

func (p *depParser) and() (depExpr, error) {
	l, err := p.unary()
	if err != nil {
		return nil, err
	}
	for p.tok == "&&" {
		p.next()
		r, err := p.unary()
		if err != nil {
			return nil, err
		}
		l = depAnd{l, r}
	}
	return l, nil
}

func (p *depParser) unary() (depExpr, error) {
	switch p.tok {
	case "!":
		p.next()
		e, err := p.unary()
		if err != nil {
			return nil, err
		}
		return depNot{e}, nil
	case "(":
		p.next()
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.tok != ")" {
			return nil, fmt.Errorf("depends %q: missing )", p.src)
		}
		p.next()
		return e, nil
	case "", "&&", "||", ")", ".":
		return nil, fmt.Errorf("depends %q: expected a task name, got %q", p.src, p.tok)
	}
	name := p.tok
	if !isIdent(name[0]) {
		return nil, fmt.Errorf("depends %q: unexpected %q", p.src, name)
	}
	p.next()
	ref := depRef{task: name}
	if p.tok == "." {
		p.next()
		if !depResults[p.tok] {
			return nil, fmt.Errorf("depends %q: %q is not a task result (Succeeded, Failed, Errored, Skipped, Omitted, AnySucceeded, AllFailed)", p.src, p.tok)
		}
		ref.result = p.tok
		p.next()
	}
	return ref, nil
}

// handlesFailure is true when a depends expression names a failure result of
// task t (t.Failed, t.Errored, t.AllFailed or t.AnySucceeded), which is Argo's
// way of saying the failure is expected and does not fail the DAG.
func handlesFailure(e depExpr, t string) bool {
	switch x := e.(type) {
	case depAnd:
		return handlesFailure(x.l, t) || handlesFailure(x.r, t)
	case depOr:
		return handlesFailure(x.l, t) || handlesFailure(x.r, t)
	case depNot:
		return handlesFailure(x.e, t)
	case depRef:
		return x.task == t && (x.result == "Failed" || x.result == "Errored" || x.result == "AllFailed" || x.result == "AnySucceeded")
	}
	return false
}
