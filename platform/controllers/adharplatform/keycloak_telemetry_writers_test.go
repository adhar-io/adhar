package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The observability push proxies admit platform-telemetry-writer (design 0030);
// that group must hold exactly the service accounts of the clients mimir, loki
// and tempo. configure.sh's `# >>> telemetry-writers` block creates it and
// converges its membership; these tests run it under bash with Keycloak stubbed.

const telemetryHarness = `
set -u
REALM_URL=http://kc/admin/realms/adhar
: > "$DIR/log"
[ -f "$DIR/group" ] || : > "$DIR/group"
client_uuid() { case " ${CLIENTS:-} " in *" $1 "*) echo "cid-$1" ;; esac; }
kc() {
  echo "kc $*" >> "$DIR/log"
  case "$*" in
    *"groups?search="*) [ -s "$DIR/group" ] && echo '[{"id":"g1","name":"platform-telemetry-writer"}]' || echo '[]' ;;
    *"-X POST"*"/groups") echo g1 > "$DIR/group" ;;
    *"/clients/cid-"*"/service-account-user") c="${*##*/clients/cid-}"; c="${c%%/*}"; echo "{\"id\":\"sa-$c\"}" ;;
    *"/groups/g1/members"*) printf '%s' "${MEMBERS:-[]}" ;;
    *) : ;;
  esac
}
`

func runTelemetryBlock(t *testing.T, env map[string]string) (out, log string) {
	t.Helper()
	for _, b := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not available", b)
		}
	}
	s := keycloakConfigureScript(t)
	a, b := strings.Index(s, "# >>> telemetry-writers"), strings.Index(s, "# <<< telemetry-writers")
	if a < 0 || b < a {
		t.Fatal("configure.sh has no `# >>> telemetry-writers` block")
	}
	dir := t.TempDir()
	cmd := exec.Command("bash", "-c", telemetryHarness+s[a:b]+"\nreconcile_telemetry_writers\n")
	cmd.Env = append(os.Environ(), "DIR="+dir)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	o, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("telemetry-writers block failed: %v\n%s", err, o)
	}
	l, _ := os.ReadFile(filepath.Join(dir, "log"))
	return string(o), string(l)
}

func TestTelemetryWritersAreExactlyTheTelemetryClients(t *testing.T) {
	_, log := runTelemetryBlock(t, map[string]string{
		"CLIENTS": "mimir loki tempo",
		"MEMBERS": `[{"id":"sa-mimir"},{"id":"person-1"}]`,
	})
	if !strings.Contains(log, `-X POST --data {"name":"platform-telemetry-writer"}`) {
		t.Error("the group is not created when it is missing")
	}
	for _, c := range []string{"mimir", "loki", "tempo"} {
		if !strings.Contains(log, "-X PUT http://kc/admin/realms/adhar/users/sa-"+c+"/groups/g1") {
			t.Errorf("the service account of %s is not put in the group", c)
		}
	}
	if !strings.Contains(log, "-X DELETE http://kc/admin/realms/adhar/users/person-1/groups/g1") {
		t.Error("a member that is no telemetry client's service account is left in the group")
	}
	if strings.Contains(log, "users/sa-mimir/groups/g1") && strings.Contains(log, "-X DELETE http://kc/admin/realms/adhar/users/sa-mimir") {
		t.Error("a telemetry client's own service account is removed")
	}
	// A client not registered yet is skipped, not an error, and its absence
	// removes nobody who belongs.
	out, log := runTelemetryBlock(t, map[string]string{"CLIENTS": "mimir", "MEMBERS": `[{"id":"sa-mimir"}]`})
	if !strings.Contains(out, "client loki not registered yet") || strings.Contains(log, "-X DELETE") {
		t.Errorf("an unregistered client was not skipped cleanly:\n%s\n%s", out, log)
	}
}

func TestTelemetryWritersAreReconciledOnBothPaths(t *testing.T) {
	s := keycloakConfigureScript(t)
	m := regexp.MustCompile(`(?m)^TELEMETRY_WRITER_CLIENTS="([^"]*)"$`).FindStringSubmatch(s)
	if m == nil || m[1] != "mimir loki tempo" {
		t.Errorf("TELEMETRY_WRITER_CLIENTS = %v; the push proxies' writers are the mimir, loki and tempo clients", m)
	}
	if n := strings.Count(s, "\n  reconcile_telemetry_writers\n") + strings.Count(s, "\nreconcile_telemetry_writers\n"); n != 2 {
		t.Errorf("reconcile_telemetry_writers runs on %d path(s); want the full run AND the CronJob (a client registered later)", n)
	}
}
