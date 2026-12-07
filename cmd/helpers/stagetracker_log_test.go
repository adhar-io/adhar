package helpers

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// Log must leave the tracker ready for the next animated redraw: a block on
// screen and lastLines describing it.
//
// render() repositions by moving the cursor up lastLines and clearing to the
// end of the screen, and that move is guarded by `lastLines > 0`. Log clears
// the block and zeroes lastLines before writing its line, so if it returned
// without redrawing, the very next 100ms tick would see 0, skip the move, and
// APPEND a second checklist below the first.
//
// Log also holds the mutex across the whole clear → print → redraw sequence.
// Releasing it in the middle let the animation goroutine land in that window
// and render with lastLines == 0, which is the same append. That window is real
// but was NOT what produced the duplicate block seen on 2026-10-03: a test
// hammering Log against the ticker passes against the racy version too, so it
// proves nothing and is not kept here. The actual cause was code printing to
// stdout from inside the provisioning loop while the tracker animated stderr —
// guarded by TestNothingPrintsWhileTheStageTrackerIsLive in cmd/up.
func TestTrackerLogLeavesLastLinesConsistent(t *testing.T) {
	tr := NewStageTracker(io.Discard, "Provisioning prod",
		[]StageDef{{Label: "Preflight"}, {Label: "Cloud cluster"}}, true)
	// NewStageTracker only enables rendering for an *os.File; force it so the
	// redraw path runs against a writer the test can throw away.
	tr.isTTY = true

	// Not started, so no animation goroutine competes: this isolates Log's own
	// bookkeeping. Nothing is drawn, so nothing may be claimed to be on screen.
	tr.Log("a line")
	tr.mu.Lock()
	last := tr.lastLines
	tr.mu.Unlock()
	if last != 0 {
		t.Errorf("before Start, Log must not claim a block is on screen; lastLines=%d", last)
	}

	tr.Start()
	tr.Log("another line")
	tr.mu.Lock()
	last = tr.lastLines
	tr.mu.Unlock()
	tr.Stop()

	// blank line + title + 2 stages = 4 lines.
	if last != 4 {
		t.Errorf("after Log while running, lastLines must describe the redrawn block (want 4, got %d) — "+
			"a stale 0 makes the next tick append a duplicate instead of repositioning", last)
	}
}

// A log line printed while the checklist runs (the WARN about an unstaged AI
// key, 2026-12-07) must not sit flush against the title: the block opens with
// a blank line on EVERY draw, and that line is counted, so the redraw still
// lands exactly on the block it replaces.
func TestTheChecklistTitleIsSeparatedFromTheLogAboveIt(t *testing.T) {
	var buf bytes.Buffer
	tr := NewStageTracker(&buf, "Provisioning Adhar Platform", []StageDef{{Label: "Preflight"}}, true)
	tr.isTTY = true
	tr.Start()
	tr.Log("WARN: something to say")
	tr.Stop()
	out := buf.String()
	i := strings.LastIndex(out, "WARN: something to say\n")
	if i < 0 {
		t.Fatalf("log line not printed: %q", out)
	}
	after := out[i+len("WARN: something to say\n"):]
	if !strings.HasPrefix(after, "\n  ") || !strings.Contains(after[:strings.Index(after+"\x00", "Preflight")+1], "Provisioning Adhar Platform") {
		t.Errorf("the title does not follow the log line after one blank line: %q", after)
	}
	if strings.Contains(out, "\n\n\n") {
		t.Errorf("two blank lines somewhere (Start must not add its own as well): %q", out)
	}
}
