package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Open sign-up (2026-12-02). Anyone can register in the `adhar` realm and the
// Console then asks for an invitation token, so the realm itself has to be safe
// to expose: mail that proves an address, a password policy, brute-force
// detection, and no way to claim an address that belongs to a platform account.
//
// The realm's mail follows Secret/adhar-smtp, which the Console's SMTP page
// writes. The keys are a CONTRACT between the two repositories; configure.sh's
// `# >>> smtp` … `# <<< smtp` block reads it, and these tests run that block
// under bash with Keycloak stubbed.

// smtpContract is the Secret's key set, as the Console writes it.
var smtpContract = []string{"enabled", "host", "port", "security", "from", "fromDisplayName", "username", "password"}

func smtpBlock(t *testing.T) string {
	t.Helper()
	s := keycloakConfigureScript(t)
	start := strings.Index(s, "# >>> smtp")
	end := strings.Index(s, "# <<< smtp")
	if start < 0 || end < start {
		t.Fatal("configure.sh has no `# >>> smtp` … `# <<< smtp` block")
	}
	return s[start:end]
}

// smtpHarness stubs kc: every call is logged, a PUT's @file body is copied to
// $DIR/put-<n>.json, and a GET of the realm answers $DIR/realm.json, which a
// PUT of smtpServer updates the way Keycloak does.
const smtpHarness = `
set -u
REALM_URL=http://kc/admin/realms/adhar
: > "$DIR/log"; echo 0 > "$DIR/n"
[ -f "$DIR/realm.json" ] || echo '{"realm":"adhar"}' > "$DIR/realm.json"
# No network here: the mail server is reachable unless $DIR/unreachable exists.
smtp_reachable() { echo "probe $1:$2" >> "$DIR/log"; [ ! -f "$DIR/unreachable" ]; }
# No DNS either: the domain's MX hosts are $DIR/mx, one per line (none when absent).
smtp_mx_hosts() { echo "mx $1" >> "$DIR/log"; [ ! -f "$DIR/mx" ] || cat "$DIR/mx"; }
kc() {
  echo "kc $*" >> "$DIR/log"
  local a body="" n
  for a in "$@"; do case "$a" in @*) body="${a#@}";; esac; done
  case "$*" in
    *"-X PUT"*)
      n=$(( $(cat "$DIR/n") + 1 )); echo "$n" > "$DIR/n"
      if [ -n "$body" ]; then cp "$body" "$DIR/put-$n.json"; else
        for a in "$@"; do case "$a" in '{'*) printf '%s' "$a" > "$DIR/put-$n.json";; esac; done
      fi
      jq -s '.[0] * .[1]' "$DIR/realm.json" "$DIR/put-$n.json" > "$DIR/realm.new" 2>/dev/null \
        && jq --slurpfile p "$DIR/put-$n.json" 'if ($p[0] | has("smtpServer")) then .smtpServer = $p[0].smtpServer else . end' "$DIR/realm.new" > "$DIR/realm.json"
      ;;
    *) cat "$DIR/realm.json" ;;
  esac
}
`

func runSMTPBlock(t *testing.T, secret map[string]string, call string) (stdout, log string, dir string) {
	t.Helper()
	return runSMTPBlockIn(t, t.TempDir(), secret, call)
}

// runSMTPBlockIn runs the block with $DIR = dir, so a test can seed it first
// (e.g. $DIR/unreachable, which the harness's smtp_reachable stub reads).
func runSMTPBlockIn(t *testing.T, dir string, secret map[string]string, call string) (stdout, log string, _ string) {
	t.Helper()
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available (the Job's image ships it; the harness needs it too)", bin)
		}
	}
	smtpDir := filepath.Join(dir, "smtp")
	if err := os.MkdirAll(smtpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range secret {
		if err := os.WriteFile(filepath.Join(smtpDir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := smtpHarness + "\n" + smtpBlock(t) + "\n" + call + "\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+dir, "SMTP_DIR="+smtpDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("smtp block failed: %v\n%s", err, out)
	}
	logB, _ := os.ReadFile(filepath.Join(dir, "log"))
	return string(out), string(logB), dir
}

// The block reads exactly the keys the Console writes: a key read here that
// the Console never writes is a setting nobody can make, and a key the Console
// writes that is never read is a setting that silently does nothing.
func TestSMTPReadsExactlyTheConsoleContract(t *testing.T) {
	b := smtpBlock(t)
	read := map[string]bool{}
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`smtp_val ([A-Za-z]+)`),
		regexp.MustCompile(`\$\{SMTP_DIR\}/([A-Za-z]+)`),
	} {
		for _, m := range re.FindAllStringSubmatch(b, -1) {
			read[m[1]] = true
		}
	}
	var got []string
	for k := range read {
		got = append(got, k)
	}
	sort.Strings(got)
	want := append([]string(nil), smtpContract...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("configure.sh reads Secret/adhar-smtp keys %v; the Console's contract is %v", got, want)
	}
}

// verifyEmail is true exactly when the Secret says enabled and the settings can
// actually send mail; the smtpServer follows the Secret's fields.
func TestVerifyEmailFollowsTheSMTPSecret(t *testing.T) {
	full := map[string]string{
		"enabled": "true", "host": "smtp.example.test\n", "port": "587", "security": "starttls",
		"from": "noreply@example.test", "fromDisplayName": "Adhar", "username": "mailer", "password": "pw",
	}
	with := func(over map[string]string, drop ...string) map[string]string {
		m := map[string]string{}
		for k, v := range full {
			m[k] = v
		}
		for k, v := range over {
			m[k] = v
		}
		for _, k := range drop {
			delete(m, k)
		}
		return m
	}
	for _, tc := range []struct {
		name       string
		secret     map[string]string
		verify     bool
		smtp       string // "keep" = no smtpServer key; "clear" = {}; else JSON subset
		wantFields map[string]string
	}{
		{name: "no Secret", secret: nil, verify: false, smtp: "keep"},
		{name: "enabled, starttls with auth", secret: full, verify: true, wantFields: map[string]string{
			"host": "smtp.example.test", "port": "587", "from": "noreply@example.test", "fromDisplayName": "Adhar",
			"starttls": "true", "ssl": "false", "auth": "true", "user": "mailer", "password": "pw"}},
		{name: "enabled, any case", secret: with(map[string]string{"enabled": "True\n"}), verify: true},
		{name: "ssl, no auth, port defaulted", secret: with(map[string]string{"security": "ssl"}, "port", "username", "password"),
			verify: true, wantFields: map[string]string{"port": "465", "ssl": "true", "starttls": "false", "auth": "false"}},
		{name: "none, port defaulted", secret: with(map[string]string{"security": "none"}, "port"),
			verify: true, wantFields: map[string]string{"port": "25", "ssl": "false", "starttls": "false"}},
		{name: "disabled", secret: with(map[string]string{"enabled": "false"}), verify: false, smtp: "clear"},
		{name: "enabled key missing", secret: with(nil, "enabled"), verify: false, smtp: "clear"},
		{name: "enabled but no host", secret: with(nil, "host"), verify: false, smtp: "keep"},
		{name: "enabled but no from", secret: with(map[string]string{"from": " "}), verify: false, smtp: "keep"},
		{name: "enabled but bad port", secret: with(map[string]string{"port": "25a"}), verify: false, smtp: "keep"},
		{name: "enabled but bad security", secret: with(map[string]string{"security": "tls"}), verify: false, smtp: "keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, dir := runSMTPBlock(t, tc.secret, `smtp_realm_patch "$DIR/patch.json"`)
			raw, err := os.ReadFile(filepath.Join(dir, "patch.json"))
			if err != nil {
				t.Fatal(err)
			}
			var patch map[string]any
			if err := json.Unmarshal(raw, &patch); err != nil {
				t.Fatalf("patch is not JSON: %v\n%s", err, raw)
			}
			if patch["verifyEmail"] != tc.verify {
				t.Errorf("verifyEmail = %v, want %v (patch %s)", patch["verifyEmail"], tc.verify, raw)
			}
			srv, has := patch["smtpServer"].(map[string]any)
			switch tc.smtp {
			case "keep":
				if _, present := patch["smtpServer"]; present {
					t.Errorf("smtpServer must be left as it is, patch sets it: %s", raw)
				}
			case "clear":
				if !has || len(srv) != 0 {
					t.Errorf("smtpServer must be cleared ({}), patch: %s", raw)
				}
			}
			for k, v := range tc.wantFields {
				if srv[k] != v {
					t.Errorf("smtpServer.%s = %v, want %q (patch %s)", k, srv[k], v, raw)
				}
			}
			if tc.verify && (srv["host"] == nil || srv["host"] == "") {
				t.Errorf("verification on with no mail host: %s", raw)
			}
		})
	}
}

// The SMTP password is delivered to Keycloak and appears nowhere else: not in
// the output (the pod log every platform-viewer can read and Loki keeps), not
// on a command line, and not in a file left behind.
func TestSMTPPasswordIsNeverEchoed(t *testing.T) {
	const sentinel = "PW-SENTINEL-7f3a"
	secret := map[string]string{
		"enabled": "true", "host": "smtp.example.test", "port": "587", "security": "starttls",
		"from": "noreply@example.test", "username": "mailer", "password": sentinel + "\n",
	}
	out, log, dir := runSMTPBlock(t, secret, `reconcile_smtp; ls /tmp/smtp-realm.json >/dev/null 2>&1 && echo LEFT-BEHIND || true`)
	if strings.Contains(out, sentinel) {
		t.Errorf("the SMTP password reached the job's output:\n%s", out)
	}
	if strings.Contains(log, sentinel) {
		t.Errorf("the SMTP password was passed on a command line:\n%s", log)
	}
	if strings.Contains(out, "LEFT-BEHIND") {
		t.Error("the realm patch carrying the password is left in /tmp after the update")
	}
	put, err := os.ReadFile(filepath.Join(dir, "put-1.json"))
	if err != nil || !strings.Contains(string(put), `"password":"`+sentinel+`"`) {
		t.Errorf("the password (without its trailing newline) must reach Keycloak in the realm update; got %s", put)
	}
	if strings.Contains(smtpBlock(t), "set -x") {
		t.Error("the smtp block turns on xtrace, which prints the password")
	}
}

// Password reset by email is offered exactly when the realm can send mail.
func TestPasswordResetFollowsWhetherTheRealmCanSendMail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret map[string]string
		want   string
	}{
		{"mail on", map[string]string{"enabled": "true", "host": "h", "from": "f@example.test"}, `{"resetPasswordAllowed":true}`},
		{"mail off", map[string]string{"enabled": "false", "host": "h"}, `{"resetPasswordAllowed":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, dir := runSMTPBlock(t, tc.secret, `reconcile_smtp`)
			got, _ := os.ReadFile(filepath.Join(dir, "put-2.json"))
			if strings.TrimSpace(string(got)) != tc.want {
				t.Errorf("second realm update = %s, want %s", got, tc.want)
			}
		})
	}
}

// Where it runs and what it reads: the CronJob (first, before the client pass
// can use up its deadline) and the full run, each with the Secret mounted from
// an OPTIONAL volume so a platform without one is unchanged. And harden_realm,
// which runs on every full sync, must not set what reconcile_smtp owns, or every
// keycloak sync would switch verification off again.
func TestSMTPReachesTheRealmOnBothPaths(t *testing.T) {
	s := keycloakConfigureScript(t)
	clients := s[strings.Index(s, `if [ "${MODE}" = "clients" ]; then`):]
	clients = clients[:strings.Index(clients, "\nfi\n")]
	si, ci := strings.Index(clients, "reconcile_smtp"), strings.Index(clients, "reconcile_clients_and_nudge")
	if si < 0 || ci < 0 || si > ci {
		t.Error("the CronJob's clients mode must call reconcile_smtp before the client pass")
	}
	full := s[strings.Index(s, "# --- full mode"):]
	if !regexp.MustCompile(`(?m)^reconcile_smtp$`).MatchString(full) {
		t.Error("the full run never calls reconcile_smtp")
	}
	hm := regexp.MustCompile(`harden_realm\(\) \{\n\s*kc -X PUT --data '(\{.*?\})'`).FindStringSubmatch(s)
	if hm == nil {
		t.Fatal("harden_realm not found")
	}
	for _, k := range []string{`"verifyEmail"`, `"resetPasswordAllowed"`, `"smtpServer"`} {
		if strings.Contains(hm[1], k) {
			t.Errorf("harden_realm sets %s, which reconcile_smtp owns; every keycloak sync would undo the Console's mail settings", k)
		}
	}

	for _, doc := range strings.Split(keycloakConfigSource(t), "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil || m == nil {
			continue
		}
		var pod map[string]any
		switch m["kind"] {
		case "Job":
			pod, _ = dig(m, "spec", "template", "spec").(map[string]any)
		case "CronJob":
			pod, _ = dig(m, "spec", "jobTemplate", "spec", "template", "spec").(map[string]any)
		default:
			continue
		}
		name, _ := dig(m, "metadata", "name").(string)
		vol := ""
		for _, v := range pod["volumes"].([]any) {
			vm := v.(map[string]any)
			if dig(vm, "secret", "secretName") == "adhar-smtp" {
				vol, _ = vm["name"].(string)
				if dig(vm, "secret", "optional") != true {
					t.Errorf("%s %s mounts Secret/adhar-smtp without optional: true; a platform with no mail configured could not run it", m["kind"], name)
				}
			}
		}
		if vol == "" {
			t.Errorf("%s %s does not mount Secret/adhar-smtp", m["kind"], name)
			continue
		}
		mounted := false
		for _, c := range pod["containers"].([]any) {
			for _, vm := range dig(c.(map[string]any), "volumeMounts").([]any) {
				mm := vm.(map[string]any)
				if mm["name"] == vol && strings.TrimSuffix(mm["mountPath"].(string), "/") == "/var/smtp" {
					mounted = true
				}
			}
		}
		if !mounted {
			t.Errorf("%s %s does not mount the adhar-smtp volume at /var/smtp, where reconcile_smtp reads it", m["kind"], name)
		}
	}
}

// The realm settings open sign-up depends on, on BOTH routes into a realm
// (realm-payload.json for a fresh one, harden_realm for an existing one).
func TestOpenSignUpRealmIsHardened(t *testing.T) {
	s := keycloakConfigSource(t)
	pm := regexp.MustCompile(`(?m)^\s*realm-payload\.json: \|\n\s*(\{.*)$`).FindStringSubmatch(s)
	hm := regexp.MustCompile(`harden_realm\(\) \{\n\s*kc -X PUT --data '(\{.*?\})'`).FindStringSubmatch(s)
	if pm == nil || hm == nil {
		t.Fatal("realm-payload.json or harden_realm not found")
	}
	policyLen := regexp.MustCompile(`(?:^|\s)length\((\d+)\)`)
	for route, raw := range map[string]string{"realm-payload.json": pm[1], "harden_realm": hm[1]} {
		r := jsonObject(t, raw, route)
		if r["registrationAllowed"] != true {
			t.Errorf("%s: registrationAllowed must stay true (open sign-up, then the invitation token)", route)
		}
		if v, _ := r["sslRequired"].(string); v == "" || strings.EqualFold(v, "none") {
			t.Errorf("%s: sslRequired = %q; a realm open to the internet must not accept plain HTTP", route, v)
		}
		if r["bruteForceProtected"] != true || r["permanentLockout"] != false {
			t.Errorf("%s: brute-force detection must be on and never permanent (got %v / %v)", route, r["bruteForceProtected"], r["permanentLockout"])
		}
		pol, _ := r["passwordPolicy"].(string)
		m := policyLen.FindStringSubmatch(pol)
		if n, _ := strconv.Atoi(m1(m)); n < 12 {
			t.Errorf("%s: passwordPolicy %q must require at least 12 characters", route, pol)
		}
		for _, rule := range []string{"notUsername", "notEmail"} {
			if !strings.Contains(pol, rule) {
				t.Errorf("%s: passwordPolicy %q lacks %s", route, pol, rule)
			}
		}
		if r["duplicateEmailsAllowed"] != false || r["registrationEmailAsUsername"] != true || r["editUsernameAllowed"] != false {
			t.Errorf("%s: one account per address, the address as the username, no renames: Gitea, Argo CD and the Console map people by email", route)
		}
	}
	// A fresh realm starts with no mail, so neither of these can be on yet.
	p := jsonObject(t, pm[1], "realm-payload.json")
	assertUserEventsSaved(t, pm[1], hm[1])
	if p["verifyEmail"] != false || p["resetPasswordAllowed"] != false {
		t.Errorf("realm-payload.json: verifyEmail/resetPasswordAllowed must start false (no mail yet); reconcile_smtp turns them on")
	}
}

// Gitea links a Keycloak login to an EXISTING Gitea account with the same
// email, so registering the address of one of Gitea's own accounts would sign
// in as it. The realm refuses those addresses; this pins that every such
// address the platform creates is covered by the rule.
func TestPlatformGiteaAccountAddressesCannotBeRegistered(t *testing.T) {
	s := keycloakConfigureScript(t)
	m := regexp.MustCompile(`RESERVED_EMAIL_PATTERN='\^\(\?!\.\*\(([^)]*)\)\$\)\.\+\$'`).FindStringSubmatch(s)
	if m == nil {
		t.Fatal("configure.sh sets no RESERVED_EMAIL_PATTERN of the form ^(?!.*(a|b)$).+$")
	}
	var suffixes []string
	for _, alt := range strings.Split(m[1], "|") {
		suffixes = append(suffixes, strings.ReplaceAll(alt, `\.`, "."))
	}
	covered := func(addr string) bool {
		for _, s := range suffixes {
			if strings.HasSuffix(strings.ToLower(addr), s) {
				return true
			}
		}
		return false
	}
	root, _ := filepath.Abs("../../..")
	var addrs []string
	if b, err := os.ReadFile(filepath.Join(root, "hack/gitea/values.yaml")); err == nil {
		if am := regexp.MustCompile(`(?m)^\s+email:\s*"?([^"\s]+@[^"\s]+)"?`).FindStringSubmatch(string(b)); am != nil {
			addrs = append(addrs, am[1])
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "platform/controlplane/configuration/compositions/organisation/local.yaml")); err == nil {
		if am := regexp.MustCompile(`email:\(\$u\+"(@[^"]+)"\)`).FindStringSubmatch(string(b)); am != nil {
			addrs = append(addrs, "delivery-acme"+am[1])
		}
	}
	if len(addrs) < 2 {
		t.Fatalf("could not find the Gitea admin's and the delivery bots' addresses to check (found %v)", addrs)
	}
	for _, a := range addrs {
		if !covered(a) {
			t.Errorf("%s is a platform Gitea account's address and can still be registered in Keycloak (rule covers %v)", a, suffixes)
		}
	}
	if !strings.Contains(s, `.validations.pattern = {"pattern": $p`) ||
		!regexp.MustCompile(`kc -X PUT --data @(\S+) "\$\{REALM_URL\}/users/profile"`).MatchString(s) {
		t.Error("the reserved-address pattern is not applied to the realm's user profile")
	}
}

func m1(m []string) string {
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// User events are saved on a fresh realm AND an existing one (Keycloak ships
// them off, so failed sign-ins and resets left nothing to read), and they
// EXPIRE: without eventsExpiration every login stays in Keycloak's database
// for ever.
func assertUserEventsSaved(t *testing.T, payload, harden string) {
	t.Helper()
	for route, raw := range map[string]string{"realm-payload.json": payload, "harden_realm": harden} {
		r := jsonObject(t, raw, route)
		if r["eventsEnabled"] != true {
			t.Errorf("%s: eventsEnabled must be true (Realm settings → Events → Save events)", route)
		}
		exp, _ := r["eventsExpiration"].(float64)
		if exp <= 0 || exp > 90*86400 {
			t.Errorf("%s: eventsExpiration = %v; user events must expire, within 90 days", route, r["eventsExpiration"])
		}
	}
}
