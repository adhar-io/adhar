package adharplatform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sync_teams compares a team's members with its Keycloak groups across EVERY
// page of members. It read one page of 50, so in a bigger team a person who had
// left the group but sat past the first page was never removed — Owners
// included — and the members past page one were re-added on every run.
func TestGiteaTeamSyncReadsEveryPageOfMembers(t *testing.T) {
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
	// 50 people in the mapped group, one platform admin (so removals are on),
	// and "leaver", a Keycloak-sourced account no longer in the group.
	var users, gusers, page1 []string
	for i := 1; i <= 50; i++ {
		users = append(users, fmt.Sprintf(`{"id":"k%d","groups":["/grp"]}`, i))
		gusers = append(gusers, fmt.Sprintf(`{"login":"m%d","source_id":7,"login_name":"k%d"}`, i, i))
		page1 = append(page1, fmt.Sprintf(`{"login":"m%d"}`, i))
	}
	users = append(users, `{"id":"kadmin","groups":["/platform-admin"]}`, `{"id":"kl","groups":[]}`)
	gusers = append(gusers, `{"login":"leaver","source_id":7,"login_name":"kl"}`)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("users.json", "["+strings.Join(users, ",")+"]")
	write("gusers.jsonl", strings.Join(gusers, "\n")+"\n")
	write("page1.json", "["+strings.Join(page1, ",")+"]")
	write("page2.json", `[{"login":"leaver"}]`)
	stubs := `
gitea_api() { printf '%s %s\n' "$1" "$2" >> "$DIR/calls"
  case "$1 $2" in
    "GET /orgs/acme/teams/search"*) echo '{"data":[{"name":"owners","id":9}]}' > /tmp/api.out; echo 200 ;;
    "GET /teams/9/members?limit=50&page=1") cp "$DIR/page1.json" /tmp/api.out; echo 200 ;;
    "GET /teams/9/members?limit=50&page=2") cp "$DIR/page2.json" /tmp/api.out; echo 200 ;;
    "GET /teams/9/members"*) echo '[]' > /tmp/api.out; echo 200 ;;
    DELETE*) : > /tmp/api.out; echo 204 ;;
    PUT*) : > /tmp/api.out; echo 204 ;;
    *) echo '[]' > /tmp/api.out; echo 200 ;;
  esac; }
`
	run := s[start:end] + stubs + "\ncp \"$DIR/gusers.jsonl\" /tmp/gusers.jsonl\nsync_teams \"$DIR/users.json\" 7 '{\"grp\":{\"acme\":[\"owners\"]}}'\n"
	cmd := exec.Command("bash", "-c", run)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sync_teams failed: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	calls := string(b)
	if !strings.Contains(calls, "DELETE /teams/9/members/leaver") {
		t.Errorf("the leaver on page two was not removed; calls:\n%s\noutput:\n%s", calls, out)
	}
	if strings.Contains(calls, "PUT /teams/9/members/") {
		t.Errorf("members already in the team were re-added; calls:\n%s", calls)
	}
}
