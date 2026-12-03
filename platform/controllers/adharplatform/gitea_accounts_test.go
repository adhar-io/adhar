package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Every Keycloak person has a Gitea account before their first Gitea sign-in
// (2026-12-03). The console acts in Gitea AS the person (Sudo) and Gitea made
// OAuth accounts only at sign-in, so the console answered "You don't have a
// Gitea account yet — sign in to Gitea once" and showed no repositories.
// gitea-team-map's `# >>> accounts` block pre-creates them, tied to the keycloak
// auth source (source_id + login_name = the Keycloak id, which Gitea's OAuth
// callback looks up first), and keeps admin and mapped teams on their groups.
// Live-proven on Gitea 1.27.3: created without a password, admin set, teams
// added and a leaver removed, local bot and gitea_admin untouched, an email
// held by a local account skipped, second run a no-op.

func runPlanAccounts(t *testing.T, directory, giteaUsers string) []map[string]any {
	t.Helper()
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
	_ = os.WriteFile(filepath.Join(dir, "users.json"), []byte(directory), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "gitea.jsonl"), []byte(giteaUsers), 0o600)
	cmd := exec.Command("bash", "-c", s[start:end]+"\nplan_accounts \"$DIR/users.json\" \"$DIR/gitea.jsonl\" 7\n")
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("plan_accounts failed: %v\n%s", err, out)
	}
	var plan []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("plan_accounts printed %q: %v", line, err)
		}
		plan = append(plan, row)
	}
	return plan
}

func TestEveryKeycloakPersonGetsALinkedGiteaAccount(t *testing.T) {
	directory := `[
	  {"id":"kc-new","email":"New.Person@Corp.test","firstName":"New","lastName":"Person","groups":["platform-admin"]},
	  {"id":"kc-linked","email":"linked@corp.test","groups":["/platform-developer"]},
	  {"id":"kc-demoted","email":"demoted@corp.test","groups":[]},
	  {"id":"kc-local","email":"gitea@local.domain","groups":["platform-admin"]},
	  {"id":"kc-taken","email":"acme-bot@other.test","groups":[]},
	  {"id":"kc-plus","email":"a+b@corp.test","groups":[]},
	  {"id":"","email":"noid@corp.test","groups":[]},
	  {"id":"kc-nomail","email":"","groups":[]}]`
	gitea := strings.Join([]string{
		`{"login":"gitea_admin","email":"gitea@local.domain","source_id":0,"login_name":"","is_admin":true}`,
		`{"login":"acme-bot","email":"bot@acme.test","source_id":0,"login_name":"","is_admin":false}`,
		`{"login":"linked","email":"linked@corp.test","source_id":7,"login_name":"kc-linked","is_admin":false}`,
		`{"login":"demoted","email":"demoted@corp.test","source_id":7,"login_name":"kc-demoted","is_admin":true}`,
	}, "\n")
	by := map[string]map[string]any{}
	for _, row := range runPlanAccounts(t, directory, gitea) {
		by[row["id"].(string)] = row
	}
	want := map[string]struct{ action, login string }{
		"kc-new":     {"create", "new.person"},
		"kc-linked":  {"ok", "linked"},
		"kc-demoted": {"set-admin", "demoted"}, // left platform-admin: Gitea admin goes too
		"kc-local":   {"skip", ""},             // gitea_admin's email: never linked to a Keycloak person
		"kc-taken":   {"skip", ""},             // the name acme-bot belongs to a local bot
		"kc-plus":    {"create", "a-b"},        // Gitea's NormalizeUserName: + becomes -
	}
	for id, w := range want {
		row := by[id]
		if row == nil {
			t.Errorf("%s: no plan row", id)
			continue
		}
		if row["action"] != w.action || (w.login != "" && row["login"] != w.login) {
			t.Errorf("%s: planned %v %v, want %s %s", id, row["action"], row["login"], w.action, w.login)
		}
	}
	if by["kc-new"]["admin"] != true || by["kc-demoted"]["admin"] != false {
		t.Errorf("admin must follow platform-admin: new=%v demoted=%v", by["kc-new"]["admin"], by["kc-demoted"]["admin"])
	}
	if len(by) != len(want) {
		t.Errorf("a person with no id or no email must not be planned; got %d rows", len(by))
	}

	s := giteaTeamMapScript(t)
	for _, needle := range []string{
		"login_name: .id, source_id: $src, must_change_password: false", // the link Gitea's OAuth callback looks up
		"curl -sS -K- ", // the admin credential goes on stdin, not argv
		`select(.login == $l and .source_id == $src)`, // only Keycloak accounts leave a team
		`index("platform-admin"))] | length > 0`,      // removals need a directory that names an admin
		`[ "${removals}" = true ] || continue`,
	} {
		if !strings.Contains(s, needle) {
			t.Errorf("sync.sh lacks %q", needle)
		}
	}
	if strings.Contains(s, `"password"`) {
		t.Error("a pre-created account must have no password: Keycloak is its only way in")
	}

	// Wiring: the directory is mounted, the credential is env from the Secret,
	// and the ServiceAccount gains no Secret access.
	raw, _ := os.ReadFile(filepath.Join(stackPackagesDir(t), "security/keycloak/manifests/gitea-team-map.yaml"))
	m := string(raw)
	for _, needle := range []string{
		"configMap: { name: keycloak-directory, optional: true }",
		"mountPath: /var/keycloak-directory",
		"secretKeyRef: { name: gitea-credential, key: password, optional: true }",
	} {
		if !strings.Contains(m, needle) {
			t.Errorf("gitea-team-map.yaml lacks %q", needle)
		}
	}
	if strings.Contains(m, `resources: ["secrets"]`) {
		t.Error("the gitea-team-map Role must not grant Secret access; the kubelet injects the credential")
	}
	kc, _ := os.ReadFile(filepath.Join(stackPackagesDir(t), "security/keycloak/manifests/keycloak-config.yaml"))
	if !strings.Contains(string(kc), "{id, username, email: (.email") {
		t.Error("keycloak-directory must publish each user's id: it is the Gitea login_name")
	}
}
