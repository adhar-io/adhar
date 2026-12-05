package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// A Tolgee killed mid-migration must not crash-loop behind its own lock
// (GCP, 2026-12-05).
//
// The startup probe (10 minutes then) killed the first boot 771 changesets
// into Liquibase. Liquibase releases databasechangeloglock only on a clean
// exit, so every later start failed with "Could not acquire change log lock.
// Currently locked by tolgee-… since 3:41 AM" for twelve hours. The container
// now releases a lock whose holder cannot be alive, and the budget that killed
// the migration is three times larger.

func tolgeeStartScript(t *testing.T) (script string, c map[string]any) {
	t.Helper()
	dep := docNamed(tolgeeDocs(t, "install.yaml"), "Deployment", "tolgee")
	if dep == nil {
		t.Fatal("install.yaml has no Deployment tolgee")
	}
	c = firstContainer(t, dep)
	if strings.Join(toStrings(c["command"]), " ") != "/bin/bash -c" {
		t.Fatalf("tolgee command is %v; want [/bin/bash -c] running the lock check before the image's start script", c["command"])
	}
	return strings.Join(toStrings(c["args"]), "\n"), c
}

func TestTolgeeReleasesOnlyAStaleLiquibaseLock(t *testing.T) {
	script, c := tolgeeStartScript(t)

	// The budget that killed the first migration was 600s.
	sp, _ := c["startupProbe"].(map[string]any)
	budget := int(toFloat(sp["periodSeconds"]) * toFloat(sp["failureThreshold"]))
	if budget < 1800 {
		t.Errorf("startupProbe budget is %ds; a first start (JVM boot + ~800 changesets on a loaded node) needs 30 minutes — 10 killed the migration half-way", budget)
	}
	// "Stale" means older than any holder could legitimately be: the probe budget.
	m := regexp.MustCompile(`(?m)^STALE_AFTER=(\d+)$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("the start script does not set STALE_AFTER")
	}
	if n, _ := strconv.Atoi(m[1]); n != budget {
		t.Errorf("STALE_AFTER=%d but the startup budget is %ds; a younger lock may belong to a pod still migrating, an older one is stale", n, budget)
	}
	// The release is conditional: the lock must be held, and either by this
	// pod's own (killed) predecessor or for longer than the budget.
	sql := regexp.MustCompile(`\s+`).ReplaceAllString(script, " ")
	for _, want := range []string{
		"WHERE l.id = 1 AND was.id = l.id AND l.locked AND (",
		"l.lockedby LIKE '${HOSTNAME} %'",
		"OR l.lockgranted < (now() AT TIME ZONE 'UTC') - interval '${STALE_AFTER} seconds')",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("the lock release lacks the condition %q; only a lock whose holder cannot be alive may be released", want)
		}
	}
	if strings.Count(sql, "UPDATE databasechangeloglock") != 1 || strings.Contains(sql, "DELETE") {
		t.Error("the start script must touch the lock table with exactly one conditional UPDATE")
	}
	if !strings.HasSuffix(strings.TrimSpace(script), "exec /app/cmd.sh") {
		t.Error("the start script must end by exec'ing the image's own entrypoint, /app/cmd.sh")
	}
	// `password=` is libpq's conninfo spelling; a password there is on the
	// command line for anyone who can list processes.
	if strings.Contains(script, "set -x") || strings.Contains(script, "password=") || strings.Contains(script, "--password") {
		t.Error("the database password must reach psql through the environment, never a command line or a trace")
	}
}

// Run the script with a psql that fails (a fresh database has no lock table)
// and one that succeeds: Tolgee must start either way, and the password must
// not outlive the check.
func TestTolgeeStartsWhateverTheLockCheckSays(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	script, _ := tolgeeStartScript(t)
	for name, psql := range map[string]string{
		"check fails":   "#!/bin/sh\necho 'relation \"databasechangeloglock\" does not exist' >&2\nexit 1\n",
		"lock released": "#!/bin/sh\necho \"$@\" > \"$ARGS_OUT\"\necho 'released a stale Liquibase lock held by tolgee-x (10.0.0.1)'\n",
		"nothing to do": "#!/bin/sh\nexit 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "psql"), []byte(psql), 0o755); err != nil {
				t.Fatal(err)
			}
			started := filepath.Join(dir, "started")
			entry := filepath.Join(dir, "cmd.sh")
			if err := os.WriteFile(entry, []byte("#!/bin/sh\necho \"PGPASSWORD=${PGPASSWORD:-}\" > "+started+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", strings.Replace(script, "exec /app/cmd.sh", "exec "+entry, 1))
			cmd.Env = []string{
				"PATH=" + bin + ":/usr/bin:/bin",
				"HOSTNAME=tolgee-abc-123",
				"SPRING_DATASOURCE_USERNAME=tolgee",
				"SPRING_DATASOURCE_PASSWORD=s3cret",
				"ARGS_OUT=" + filepath.Join(dir, "args"),
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("start script failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(started)
			if err != nil {
				t.Fatalf("Tolgee was never started (%s)", out)
			}
			if strings.TrimSpace(string(got)) != "PGPASSWORD=" {
				t.Error("PGPASSWORD is still set when Tolgee starts; it is for the lock check only")
			}
			if strings.Contains(string(out), "s3cret") {
				t.Error("the start script printed the database password")
			}
			if args, err := os.ReadFile(filepath.Join(dir, "args")); err == nil && strings.Contains(string(args), "s3cret") {
				t.Error("the database password is on psql's command line")
			}
		})
	}
}
