package durable

import "testing"

// The console's Logs tab for a durable run (adhar-console
// modules/platform/src/workflows/data/temporal-logs.ts and its test) finds a
// step's pod by the labels BuildJob stamps, recomputing the same SHA-256 prefixes
// in the browser. These vectors are pinned byte for byte in BOTH repositories:
// change a hash, a label name or the Job naming here and the console's copy must
// follow, or the tab silently finds no pod for any step.
func TestConsoleLogTabVectors(t *testing.T) {
	const wid, node = "adhar-deploy-7f3a", "main/build"
	for _, c := range []struct{ name, got, want string }{
		{"ShortHash(run)", ShortHash(wid, 10), "0b35ed7b4b"},
		{"ShortHash(node)", ShortHash(node, 10), "adedf0f623"},
		{"JobName", JobName(wid, node, 1), "d-d06636c9e9"},
		{"ArgoWorkflowName", ArgoWorkflowName(wid, "main/ci"), "da-938b7a6698"},
		{"LabelRun", LabelRun, "adhar.io/durable-run"},
		{"LabelNode", LabelNode, "adhar.io/durable-node"},
		{"LabelAttempt", LabelAttempt, "adhar.io/durable-attempt"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, the console's pinned copy says %q", c.name, c.got, c.want)
		}
	}

	j, err := BuildJob("shop-dev", "ghcr.io/adhar-io/adhar:test", JobStep{WorkflowID: wid, NodePath: node, Template: "build",
		UserAttempt: 2, Kind: "container", Image: "busybox:1.36", Command: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []map[string]string{j.Labels, j.Spec.Template.Labels} {
		if l[LabelRun] != "0b35ed7b4b" || l[LabelNode] != "adedf0f623" || l[LabelAttempt] != "2" {
			t.Errorf("BuildJob stamps %v; the console selects pods by run 0b35ed7b4b, node adedf0f623, attempt 2", l)
		}
	}
}
