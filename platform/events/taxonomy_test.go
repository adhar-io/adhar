package events

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// Every event type constant in taxonomy.go routes to a declared topic. Read
// from the source rather than from a hand-kept list, so a type added without
// its topic (or with a typo in its domain) fails here and not on a cluster,
// where the broker would auto-create the topic with one partition.
func TestEveryDeclaredEventTypeRoutesToATopic(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "taxonomy.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	types := 0
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if !strings.HasPrefix(name.Name, "Type") || i >= len(vs.Values) {
				continue
			}
			lit, ok := vs.Values[i].(*ast.BasicLit)
			if !ok {
				continue
			}
			v, _ := strconv.Unquote(lit.Value)
			types++
			if _, ok := TopicFor(v); !ok {
				t.Errorf("%s = %q routes to no declared topic", name.Name, v)
			}
			if parts := strings.Split(strings.TrimPrefix(v, TypePrefix), "."); len(parts) != 3 {
				t.Errorf("%s = %q is not io.adhar.<domain>.<object>.<verb>", name.Name, v)
			}
		}
		return true
	})
	if types < 50 {
		t.Errorf("found %d event types in taxonomy.go; the parse missed them", types)
	}
	for _, typ := range []string{TypeWorkflowRunCancelled, TypeWorkflowApprovalDecided} {
		if topic, _ := TopicFor(typ); topic != TopicWorkflow {
			t.Errorf("%s routes to %q; want %s", typ, topic, TopicWorkflow)
		}
	}
	if topic, _ := TopicFor(TypeReportFinalized); topic != TopicResilience {
		t.Errorf("%s routes to %q; want %s", TypeReportFinalized, topic, TopicResilience)
	}
}

// The engine extension is a top-level attribute named exactly `engine` (design
// 0029 §11.6), and absent from events of every other domain.
func TestTheEngineExtensionIsATopLevelAttribute(t *testing.T) {
	b, _ := json.Marshal(Event{SpecVersion: SpecVersion, ID: "1", Source: "/adhar/x/y", Type: TypeWorkflowRunTerminated, Time: "t", Engine: EngineTemporal})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m["engine"] != "temporal" {
		t.Errorf("a Temporal run event marshals as %s; want a top-level engine attribute", b)
	}
	b, _ = json.Marshal(Event{SpecVersion: SpecVersion, ID: "1", Source: "/adhar/x/y", Type: TypeNodeAdded, Time: "t"})
	if strings.Contains(string(b), "engine") {
		t.Errorf("an event with no engine carries one: %s", b)
	}
}
