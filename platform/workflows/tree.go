/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import "sort"

// Node types that shape the tree.
const (
	TypeDAG       = "DAG"
	TypeSteps     = "Steps"
	TypeStepGroup = "StepGroup"
	TypeTaskGroup = "TaskGroup"
	TypeRetry     = "Retry"
)

// Row is one line of a run's tree: the node, how deep it sits and the
// box-drawing prefix that places it.
type Row struct {
	Node   Node
	Depth  int
	Prefix string
}

// Tree lays a run's graph out as the tree a person reads, the way `argo get`
// does it rather than the way status.nodes links it.
//
// The links Argo records are execution edges, not containment: in a DAG a
// task's `children` are the tasks that depend on it, and in steps a step's
// `children` is the NEXT step group. Followed literally, every DAG becomes a
// staircase and every steps template a chain of `[0]`, `[1]` groups. So:
//
//   - a DAG lists its tasks flat — every node in its boundary that is not an
//     attempt of a retry or a member of a fan-out (those sit under the retry
//     node or the fan-out group they belong to);
//   - a steps template lists its steps in group order, with the groups hidden;
//   - any other node lists its own children, minus what a DAG or steps
//     template already placed and minus step groups.
//
// Nodes nothing points to besides the run itself — the exit handler,
// `<run>.onExit` — follow the run's own tree at the top level.
func Tree(nodes map[string]Node, runName string) []Row {
	placed := placedByScope(nodes)
	referenced := map[string]bool{}
	for _, n := range nodes {
		for _, c := range n.Children {
			referenced[c] = true
		}
	}
	var roots []Node
	for id, n := range nodes {
		if !referenced[id] && !placed[id] {
			roots = append(roots, n)
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		if (roots[i].ID == runName) != (roots[j].ID == runName) {
			return roots[i].ID == runName
		}
		return byStart(roots[i], roots[j])
	})

	var rows []Row
	seen := map[string]bool{}
	var walk func(n Node, depth int, prefix, childPrefix string)
	walk = func(n Node, depth int, prefix, childPrefix string) {
		if seen[n.ID] {
			return
		}
		seen[n.ID] = true
		rows = append(rows, Row{Node: n, Depth: depth, Prefix: prefix})
		kids := treeChildren(nodes, n, placed, seen)
		for i, k := range kids {
			last := i == len(kids)-1
			p, cp := childPrefix+"├─ ", childPrefix+"│  "
			if last {
				p, cp = childPrefix+"└─ ", childPrefix+"   "
			}
			walk(k, depth+1, p, cp)
		}
	}
	for _, r := range roots {
		walk(r, 0, "", "")
	}
	return rows
}

// placedByScope is every node a DAG or a steps template lists as its own
// direct member; following any other node's execution edges must skip them.
func placedByScope(nodes map[string]Node) map[string]bool {
	placed := map[string]bool{}
	for _, n := range nodes {
		switch n.Type {
		case TypeDAG:
			for _, m := range dagMembers(nodes, n.ID) {
				placed[m.ID] = true
			}
		case TypeSteps:
			for _, m := range stepMembers(nodes, n.ID) {
				placed[m.ID] = true
			}
		}
	}
	return placed
}

func treeChildren(nodes map[string]Node, n Node, placed, seen map[string]bool) []Node {
	var kids []Node
	switch n.Type {
	case TypeDAG:
		kids = dagMembers(nodes, n.ID)
	case TypeSteps:
		kids = stepMembers(nodes, n.ID)
	default:
		for _, id := range n.Children {
			c, ok := nodes[id]
			if !ok || placed[id] || c.Type == TypeStepGroup {
				continue
			}
			kids = append(kids, c)
		}
		sort.SliceStable(kids, func(i, j int) bool { return byStart(kids[i], kids[j]) })
	}
	out := kids[:0]
	for _, k := range kids {
		if !seen[k.ID] {
			out = append(out, k)
		}
	}
	return out
}

// dagMembers are a DAG's tasks: its boundary, minus retry attempts and
// fan-out members, which nest under their retry or group node.
func dagMembers(nodes map[string]Node, dagID string) []Node {
	nested := map[string]bool{}
	var members []Node
	for _, n := range nodes {
		if n.BoundaryID != dagID {
			continue
		}
		members = append(members, n)
		if n.Type == TypeRetry || n.Type == TypeTaskGroup {
			for _, c := range n.Children {
				nested[c] = true
			}
		}
	}
	out := members[:0]
	for _, m := range members {
		if !nested[m.ID] {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return byStart(out[i], out[j]) })
	return out
}

// stepMembers are a steps template's steps in group order ([0], [1], …),
// with the groups themselves left out.
func stepMembers(nodes map[string]Node, stepsID string) []Node {
	var groups []Node
	for _, n := range nodes {
		if n.BoundaryID == stepsID && n.Type == TypeStepGroup {
			groups = append(groups, n)
		}
	}
	sort.Slice(groups, func(i, j int) bool { return byStart(groups[i], groups[j]) })
	var out []Node
	for _, g := range groups {
		var step []Node
		for _, id := range g.Children {
			if c, ok := nodes[id]; ok && c.Type != TypeStepGroup {
				step = append(step, c)
			}
		}
		sort.SliceStable(step, func(i, j int) bool { return step[i].Label() < step[j].Label() })
		out = append(out, step...)
	}
	return out
}

// byStart orders nodes by start time, then by name, so a tree drawn twice
// from the same status is drawn the same way.
func byStart(a, b Node) bool {
	if a.StartedAt != b.StartedAt {
		if a.StartedAt == "" {
			return false
		}
		if b.StartedAt == "" {
			return true
		}
		return a.StartedAt < b.StartedAt
	}
	if a.Label() != b.Label() {
		return a.Label() < b.Label()
	}
	return a.ID < b.ID
}
