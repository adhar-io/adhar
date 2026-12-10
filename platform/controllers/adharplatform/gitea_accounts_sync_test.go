package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sync_accounts acts on the plan: a created account that is an admin, and an
// existing one whose admin flag is wrong, are both PATCHed with admin; a created
// non-admin is not. The create→admin step was a `;&` case fall-through until
// 2026-12-10, which bash 3.2 cannot parse (the whole script failed there); it is
// a function both branches call now, and nothing else had ever exercised it.
func TestGiteaAccountSyncSetsAdminOnCreateAndOnChange(t *testing.T) {
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	s := giteaTeamMapScript(t)
	start, end := strings.Index(s, "# >>> accounts"), strings.Index(s, "# <<< accounts")
	if start < 0 || end < start {
		t.Fatal("sync.sh has no `# >>> accounts` … `# <<< accounts` block")
	}
	dir := t.TempDir()
	plan := strings.Join([]string{
		`{"action":"create","login":"new-admin","mail":"a@corp.test","name":"A","id":"kc-a","admin":true}`,
		`{"action":"create","login":"new-dev","mail":"d@corp.test","name":"D","id":"kc-d","admin":false}`,
		`{"action":"set-admin","login":"demoted","id":"kc-x","admin":false}`,
		`{"action":"skip","mail":"s@corp.test","why":"taken"}`,
	}, "\n") + "\n"
	_ = os.WriteFile(filepath.Join(dir, "plan.jsonl"), []byte(plan), 0o600)
	calls := filepath.Join(dir, "calls")
	stubs := `
gitea_users() { if [ -e "$DIR/listed" ]; then return 1; fi; : > "$DIR/listed"; : > "$1"; }
plan_accounts() { cat "$DIR/plan.jsonl"; }
gitea_api() { printf '%s %s %s\n' "$1" "$2" "$3" >> "$CALLS"; : > /tmp/api.out
  case "$1" in POST) echo 201 ;; PATCH) echo 200 ;; *) echo 200 ;; esac; }
`
	cmd := exec.Command("bash", "-c", s[start:end]+stubs+"\nsync_accounts \"$DIR\" 7 '{}'\n")
	cmd.Env = append(os.Environ(), "DIR="+dir, "CALLS="+calls)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sync_accounts failed: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(calls)
	got := string(b)
	for _, want := range []string{
		"POST /admin/users",
		`PATCH /admin/users/new-admin {"admin":true,"login_name":"kc-a","source_id":7}`,
		`PATCH /admin/users/demoted {"admin":false,"login_name":"kc-x","source_id":7}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("sync_accounts made no %q call; calls:\n%s\noutput:\n%s", want, got, out)
		}
	}
	if strings.Contains(got, "PATCH /admin/users/new-dev") {
		t.Errorf("a created non-admin was PATCHed; calls:\n%s", got)
	}
	if n := strings.Count(got, "POST /admin/users"); n != 2 {
		t.Errorf("want 2 accounts created, got %d; calls:\n%s", n, got)
	}
}
