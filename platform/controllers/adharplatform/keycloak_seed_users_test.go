package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The Keycloak test users user1@noreply.com (platform-admin) and
// user2@noreply.com (platform-developer) are a LOCAL-profile convenience. Every
// cluster used to get them, so every production platform carried a
// platform-admin account named in the public docs whose never-rotated password
// sits in Secret/keycloak-config. The config Job now seeds them only when the
// cluster runs the local profile, and on any other cluster disables an account
// an earlier release created while it still holds a seeded password.
//
// The decision and the retirement are shell functions in configure.sh, between
// `# >>> seed-users` and `# <<< seed-users`; these tests run that block under
// bash against stubbed kubectl / kc / curl, and pin where configure.sh calls it.

func keycloakConfigureScript(t *testing.T) string {
	t.Helper()
	for _, doc := range strings.Split(keycloakConfigSource(t), "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			continue
		}
		if m["kind"] != "ConfigMap" {
			continue
		}
		if s, ok := dig(m, "data", "configure.sh").(string); ok {
			return s
		}
	}
	t.Fatal("keycloak-config.yaml has no ConfigMap carrying configure.sh")
	return ""
}

func seedUsersBlock(t *testing.T) string {
	t.Helper()
	s := keycloakConfigureScript(t)
	start := strings.Index(s, "# >>> seed-users")
	end := strings.Index(s, "# <<< seed-users")
	if start < 0 || end < start {
		t.Fatal("configure.sh has no `# >>> seed-users` … `# <<< seed-users` block")
	}
	return s[start:end]
}

// seedHarness is bash that stubs what the seed-users block calls. State lives in
// files under $DIR so the stubs (run in subshells by $(…)) can share it.
const seedHarness = `
set -u
REALM_URL=http://kc/admin/realms/adhar
KEYCLOAK_URL=http://kc
: > "$DIR/log"
echo "${ENABLED:-true}" > "$DIR/enabled"
kubectl() {
  [ -n "${KUBECTL_FAIL:-}" ] && return 1
  printf '%b' "${APPSETS:-}"
}
kc() {
  echo "kc $*" >> "$DIR/log"
  local last="${@: -1}"
  case "$*" in
    *"-X PUT"*)
      cp /tmp/seed-retire.json "$DIR/put.json"
      [ "${PUT_OK:-1}" = 1 ] && jq -r '.enabled' "$DIR/put.json" > "$DIR/enabled"
      ;;
    *"-X POST"*"/logout") echo logout >> "$DIR/log" ;;
    *"users?username="*)
      if [ "${USER_EXISTS:-1}" = 1 ]; then echo '[{"id":"u1"}]'; else echo '[]'; fi ;;
    *) [ "${last}" = "${REALM_URL}/users/u1" ] && \
         echo "{\"id\":\"u1\",\"username\":\"user1@noreply.com\",\"enabled\":$(cat "$DIR/enabled"),\"attributes\":{\"keep\":[\"me\"]}}" ;;
  esac
}
curl() {
  echo "curl $*" >> "$DIR/log"
  local a pass="" next=""
  for a in "$@"; do
    if [ "${next}" = 1 ]; then case "${a}" in password=*) pass="${a#password=}";; esac; fi
    next=""; [ "${a}" = "--data-urlencode" ] && next=1
  done
  if [ -n "${GOOD_PASS:-}" ] && [ "${pass}" = "${GOOD_PASS}" ]; then
    if [ -n "${NOT_SET_UP:-}" ]; then
      echo '{"error":"invalid_grant","error_description":"Account is not fully set up"}'
    else
      echo '{"access_token":"t","token_type":"Bearer"}'
    fi
  else
    echo '{"error":"invalid_grant","error_description":"Invalid user credentials"}'
  fi
}
`

func runSeedBlock(t *testing.T, env map[string]string, call string) (stdout, log, put string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available (the Job's image ships it; the stubs need it too)")
	}
	dir := t.TempDir()
	script := seedHarness + "\n" + seedUsersBlock(t) + "\n" + call + "\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(call, "echo rc=") {
		t.Fatalf("seed-users block failed: %v\n%s", err, out)
	}
	logB, _ := os.ReadFile(filepath.Join(dir, "log"))
	putB, _ := os.ReadFile(filepath.Join(dir, "put.json"))
	return string(out), string(logB), string(putB)
}

func TestTestUsersAreSeededOnlyOnTheLocalProfile(t *testing.T) {
	for _, tc := range []struct {
		name, appsets string
		kubectlFails  bool
		want          string
	}{
		{"local profile", `applicationset.argoproj.io/helm-charts-local\n`, false, "rc=0"},
		{"production profile", `applicationset.argoproj.io/helm-charts-production\n`, false, "rc=1"},
		{"both (mid-switch)", `applicationset.argoproj.io/helm-charts-local\napplicationset.argoproj.io/helm-charts-production\n`, false, "rc=1"},
		{"no platform ApplicationSet", `applicationset.argoproj.io/preview-environments\n`, false, "rc=1"},
		{"a name that only contains -local", `applicationset.argoproj.io/helm-charts-local-copy\n`, false, "rc=1"},
		{"the list cannot be read", "", true, "rc=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"APPSETS": tc.appsets}
			if tc.kubectlFails {
				env["KUBECTL_FAIL"] = "1"
			}
			out, _, _ := runSeedBlock(t, env, `seed_test_users_wanted; echo "rc=$?"`)
			if !strings.Contains(out, tc.want) {
				t.Errorf("seed_test_users_wanted: got %q, want %s (only a clear local profile seeds the test users)", strings.TrimSpace(out), tc.want)
			}
		})
	}
}

func TestSeededTestUsersAreRetiredWhereTheyDoNotBelong(t *testing.T) {
	call := `retire_seed_user user1@noreply.com seeded-1 seeded-2`
	t.Run("still on a seeded password: disabled, stamped, signed out", func(t *testing.T) {
		out, log, put := runSeedBlock(t, map[string]string{"GOOD_PASS": "seeded-1"}, call)
		var rep map[string]any
		if err := yaml.Unmarshal([]byte(put), &rep); err != nil || rep["enabled"] != false {
			t.Fatalf("the account was not disabled (PUT body %q)\n%s", put, out)
		}
		attrs, _ := rep["attributes"].(map[string]any)
		if attrs["adhar.io/seed-retired"] == nil || attrs["keep"] == nil {
			t.Errorf("the PUT must stamp adhar.io/seed-retired AND keep the account's other attributes: %v", attrs)
		}
		if !strings.Contains(log, "logout") {
			t.Errorf("a disabled account's sessions must be ended:\n%s", log)
		}
	})
	t.Run("on the legacy shared password: disabled", func(t *testing.T) {
		_, _, put := runSeedBlock(t, map[string]string{"GOOD_PASS": "seeded-2"}, call)
		if !strings.Contains(put, `"enabled":false`) {
			t.Errorf("an account still on the second candidate password was not disabled: %q", put)
		}
	})
	t.Run("password accepted but a required action pending: disabled", func(t *testing.T) {
		_, _, put := runSeedBlock(t, map[string]string{"GOOD_PASS": "seeded-1", "NOT_SET_UP": "1"}, call)
		if !strings.Contains(put, `"enabled":false`) {
			t.Errorf("'Account is not fully set up' means the password was right; the account must be disabled: %q", put)
		}
	})
	t.Run("the owner changed the password: left alone", func(t *testing.T) {
		out, log, put := runSeedBlock(t, map[string]string{"GOOD_PASS": "something-else"}, call)
		if put != "" || strings.Contains(log, "-X PUT") || strings.Contains(log, "logout") {
			t.Errorf("an account with an operator-chosen password must not be touched:\n%s\n%s", log, out)
		}
	})
	t.Run("already disabled: no password is even tried", func(t *testing.T) {
		_, log, put := runSeedBlock(t, map[string]string{"GOOD_PASS": "seeded-1", "ENABLED": "false"}, call)
		if put != "" || strings.Contains(log, "curl ") {
			t.Errorf("a disabled account must not be probed (each failed try counts towards brute-force lockout):\n%s", log)
		}
	})
	t.Run("no such account: nothing happens", func(t *testing.T) {
		_, log, put := runSeedBlock(t, map[string]string{"GOOD_PASS": "seeded-1", "USER_EXISTS": "0"}, call)
		if put != "" || strings.Contains(log, "curl ") {
			t.Errorf("a missing account needs nothing:\n%s", log)
		}
	})
	t.Run("the PUT is refused: a warning, not a claim", func(t *testing.T) {
		out, log, _ := runSeedBlock(t, map[string]string{"GOOD_PASS": "seeded-1", "PUT_OK": "0"}, call)
		if !strings.Contains(out, "WARNING: could not disable") || strings.Contains(out, "disabled test user") || strings.Contains(log, "logout") {
			t.Errorf("a refused update must be reported as such:\n%s", out)
		}
	})
}

// Where configure.sh uses the two functions: the realm's first provisioning
// creates the users only on the local profile, the one-time user2 password
// migration (a reset to the seeded password) runs only there, and everywhere
// else both accounts are retired.
func TestConfigureSeedsAndRetiresTestUsersByProfile(t *testing.T) {
	s := keycloakConfigureScript(t)
	decide := strings.Index(s, "if seed_test_users_wanted; then SEED_TEST_USERS=1; fi")
	if decide < 0 {
		t.Fatal("configure.sh no longer sets SEED_TEST_USERS from seed_test_users_wanted")
	}

	gate := regexp.MustCompile(`(?s)if \[ "\$\{SEED_TEST_USERS\}" = "1" \]; then\n\s*echo "creating test users"(.*?)\n\s*fi\n`)
	m := gate.FindStringSubmatchIndex(s)
	if m == nil {
		t.Fatal("the test users are no longer created inside `if [ \"${SEED_TEST_USERS}\" = \"1\" ]`")
	}
	body := s[m[2]:m[3]]
	for _, want := range []string{"@/var/config/user-user1.json", "@/var/config/user-user2.json", "USER1ID}/reset-password", "USER2ID}/reset-password"} {
		if !strings.Contains(body, want) {
			t.Errorf("%s is not inside the local-profile gate", want)
		}
		if strings.Count(s, want) != 1 {
			t.Errorf("%s appears %d times in configure.sh; a copy outside the gate seeds every cluster", want, strings.Count(s, want))
		}
	}
	if m[0] < decide {
		t.Error("the users are created before SEED_TEST_USERS is decided")
	}

	mig := regexp.MustCompile(`if \[ "\$\{SEED_TEST_USERS\}" = "1" \]; then\n\s*U2ID=\$\(kc `)
	if !mig.MatchString(s) || strings.Count(s, "U2ID=$(kc ") != 1 {
		t.Error("user2's one-time password migration must look the account up only on the local profile: " +
			"elsewhere it would reset a retired account to its seeded password")
	}

	retire := regexp.MustCompile(`if \[ "\$\{SEED_TEST_USERS\}" != "1" \]; then\n\s*retire_seed_user user1@noreply\.com "\$\{USER1_PASSWORD\}"\n\s*retire_seed_user user2@noreply\.com "\$\{USER2_PASSWORD\}" "\$\{USER1_PASSWORD\}"\n\s*fi`)
	if !retire.MatchString(s) {
		t.Error("configure.sh no longer retires user1 and user2 (user2 against both passwords) off the local profile")
	}
}

// seed_test_users_wanted lists ApplicationSets as the config Job's
// ServiceAccount. Without the grant the list fails, which reads as production
// (fail-safe), and a LOCAL platform silently comes up with no test users.
func TestKeycloakConfigJobMayReadTheProfile(t *testing.T) {
	for _, doc := range strings.Split(keycloakConfigSource(t), "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil || m["kind"] != "Role" || dig(m, "metadata", "name") != "keycloak-config" {
			continue
		}
		for _, g := range kyvernoGrantsOf(m) {
			if g.allows("argoproj.io", "applicationsets", "list") {
				return
			}
		}
		t.Fatal("Role keycloak-config does not grant list on argoproj.io applicationsets")
	}
	t.Fatal("keycloak-config.yaml has no Role keycloak-config")
}
