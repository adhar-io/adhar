package main

import "testing"

// The self-service kinds that had no CLI (2026-12-02) are reachable from it, in
// the Develop group beside bucket and cache.
func TestRepoAndReleaseAreRegisteredUnderDevelop(t *testing.T) {
	want := map[string][]string{"repo": {"create", "list", "status", "delete"}, "release": {"create", "list", "status"}}
	for _, c := range rootCmd.Commands() {
		verbs, ok := want[c.Name()]
		if !ok {
			continue
		}
		delete(want, c.Name())
		if c.GroupID != GroupDevelop {
			t.Errorf("adhar %s is in group %q, want %q", c.Name(), c.GroupID, GroupDevelop)
		}
		have := map[string]bool{}
		for _, s := range c.Commands() {
			have[s.Name()] = true
		}
		for _, v := range verbs {
			if !have[v] {
				t.Errorf("adhar %s lacks %q", c.Name(), v)
			}
		}
	}
	for n := range want {
		t.Errorf("adhar %s is not registered on the root command", n)
	}
}
