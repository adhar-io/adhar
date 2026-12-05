package adharplatform

// Cloud Development Environments reach Gitea with a token the PLATFORM issues
// to each person (application/coder/manifests/git-credentials.yaml), not with
// a Coder external-auth link the person had to authorise in a browser first
// (2026-12-05). These guards hold the seams between the three halves that
// nothing else checks before a cluster does:
//
//   - the minter (CronJob coder-git-credentials) and the two workspace
//     templates must agree on the Secret's name, or every workspace mounts an
//     absent (optional) Secret and git says "no credential yet" forever;
//   - the token is the person's own, scoped to repositories, never an admin's
//     or `all`, and rotated/revoked by the Job because Gitea tokens never
//     expire and a blocked account's token keeps working;
//   - the helper answers only for the platform's Gitea and stops git with a
//     message — instead of an askpass prompt nobody sees — when it has nothing.
//
// Verified on Gitea 1.27.3 and a Kind 1.35 kubelet: an admin mints for a
// person with basic auth (POST /users/<login>/tokens), write:repository
// clones and pushes the person's private and collaborator repositories and
// gets "not found" on another's; a deleted token answers 401 at once while a
// prohibit_login account's token still answers 200; an optional Secret volume
// absent at pod start fills in ~5 s after the Secret is created and follows a
// replacement in ~90 s.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const coderGitCredentialsManifest = "application/coder/manifests/git-credentials.yaml"

func coderGitCredentialDocs(t *testing.T) []map[string]any {
	t.Helper()
	docs := manifestDocs(readStackFile(t, coderGitCredentialsManifest))
	if len(docs) == 0 {
		t.Fatalf("%s: no documents", coderGitCredentialsManifest)
	}
	return docs
}

func coderGitCredentialDoc(t *testing.T, kind, name string) map[string]any {
	t.Helper()
	for _, d := range coderGitCredentialDocs(t) {
		if d["kind"] == kind && toString(metaName(d)) == name {
			return d
		}
	}
	t.Fatalf("%s: no %s %s", coderGitCredentialsManifest, kind, name)
	return nil
}

// block returns the text between `# >>> <name>` and `# <<< <name>`.
func scriptBlock(t *testing.T, src, name string) string {
	t.Helper()
	start, end := strings.Index(src, "# >>> "+name), strings.Index(src, "# <<< "+name)
	if start < 0 || end < start {
		t.Fatalf("no `# >>> %s` … `# <<< %s` block", name, name)
	}
	return src[start:end]
}

func needTools(t *testing.T, bins ...string) {
	t.Helper()
	for _, bin := range bins {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
}

func minterScript(t *testing.T) string {
	t.Helper()
	return toString(nestedMap(coderGitCredentialDoc(t, "ConfigMap", "coder-git-credentials"), "data")["sync.sh"])
}

// runMinter runs the minter's tested block, then `call`, with DIR set to a
// temp directory holding `files`.
func runMinter(t *testing.T, files map[string]string, call string) string {
	t.Helper()
	needTools(t, "bash", "jq")
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// plan_credentials writes its intermediates under /tmp, as the Job does in
	// its emptyDir; point them at the temp directory.
	script := strings.ReplaceAll(scriptBlock(t, minterScript(t), "credentials"), "/tmp/", dir+"/")
	cmd := exec.Command("bash", "-c", "set -e -o pipefail\n"+script+"\n"+call)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", call, err, out)
	}
	return string(out)
}

// templateNameExpr is the HCL both templates use for the owner's Secret.
var templateNameExpr = regexp.MustCompile(`gitea_credential_secret\s*=\s*"(coder-git-)\$\{substr\(sha256\(lower\(data\.coder_workspace_owner\.me\.email\)\), 0, (\d+)\)\}"`)

func coderTemplateSources(t *testing.T) map[string]string {
	t.Helper()
	mainTF, _, _ := coderDevcontainerTemplate(t)
	return map[string]string{
		"kubernetes (templates-seed.yaml)":          readStackFile(t, "application/coder/manifests/templates-seed.yaml"),
		"devcontainer (devcontainer-template.yaml)": mainTF,
	}
}

func TestCoderGitCredentialNameAgreesBetweenMinterAndTemplates(t *testing.T) {
	email := "KAlice@Corp.Test"
	sum := sha256.Sum256([]byte(strings.ToLower(email)))
	for tpl, src := range coderTemplateSources(t) {
		m := templateNameExpr.FindStringSubmatch(withoutComments(src))
		if m == nil {
			t.Errorf("%s: no `gitea_credential_secret = \"coder-git-${substr(sha256(lower(data.coder_workspace_owner.me.email)), 0, N)}\"` — "+
				"the Secret must be named from the OWNER's email (a person cannot change it in Coder), never from a parameter", tpl)
			continue
		}
		n, err := strconv.Atoi(m[2])
		if err != nil || n < 16 || n > 64 {
			t.Errorf("%s: the name keeps %q hex characters of the hash; keep 16..64", tpl, m[2])
			continue
		}
		want := m[1] + hex.EncodeToString(sum[:])[:n]
		// The minter is handed the lowercased email (plan_credentials does it).
		got := strings.TrimSpace(runMinter(t, nil, `secret_name "`+strings.ToLower(email)+`"`))
		if got != want {
			t.Errorf("%s computes %s for %s but the minter writes %s: every workspace would mount a Secret that never exists", tpl, want, email, got)
		}
		tf := withoutComments(src)
		if !regexp.MustCompile(`secret_name\s*=\s*local\.gitea_credential_secret`).MatchString(tf) {
			t.Errorf("%s: the credential volume must mount local.gitea_credential_secret", tpl)
		}
	}
	// The minter lists only its own Secrets, by the same prefix and label.
	s := minterScript(t)
	for _, needle := range []string{"SECRET_PREFIX=coder-git-", `startswith("coder-git-")`, `SECRET_LABEL=adhar.io/coder-git-credential`, `get secrets -l "${SECRET_LABEL}=true"`} {
		if !strings.Contains(s, needle) {
			t.Errorf("sync.sh lacks %q", needle)
		}
	}
}

func TestCoderGitCredentialIsThePersonsOwnRepositoryToken(t *testing.T) {
	s := withoutComments(minterScript(t))
	if !strings.Contains(s, `TOKEN_SCOPES='["write:repository"]'`) {
		t.Error(`the token's scopes must be exactly ["write:repository"]: what git over HTTP needs, and for a person who is a Gitea admin, what keeps the token off the admin API`)
	}
	for _, bad := range []string{`"all"`, `admin:`, `:admin`, `sudo=`, `Sudo:`, `/user/tokens`} {
		if strings.Contains(s, bad) {
			t.Errorf("sync.sh contains %q: the token must be minted FOR the person (POST /users/<login>/tokens) with repository scope only", bad)
		}
	}
	if !strings.Contains(s, `gitea_api POST "/users/${login}/tokens"`) {
		t.Error("the token must be minted for the person's own account (POST /users/<login>/tokens)")
	}
	for _, needle := range []string{
		"curl -sS -K- ", // the admin credential goes on stdin, not argv
		"umask 077",
		`kubectl "${verb}" -f -`, // create or replace, never apply
	} {
		if !strings.Contains(s, needle) {
			t.Errorf("sync.sh lacks %q", needle)
		}
	}
	if regexp.MustCompile(`kubectl[^\n|]*\bapply\b`).MatchString(s) {
		t.Error("sync.sh applies a Secret: `kubectl apply` copies the token into the last-applied-configuration annotation")
	}
	if strings.Contains(s, "set -x") || strings.Contains(s, "set -o xtrace") {
		t.Error("sync.sh must not trace: tokens pass through it")
	}
	// A person is matched to the Gitea account LINKED to their Keycloak id, never
	// to a local account that merely shares an email (gitea_admin, a bot).
	if !strings.Contains(s, `(.source_id // 0) > 0 and (.login_name // "") != ""`) {
		t.Error("plan_credentials must match people by the Keycloak link (source_id + login_name), not by email")
	}

	// The minter's identity: Secrets in its own namespace, nothing else.
	role := coderGitCredentialDoc(t, "Role", "coder-git-credentials")
	for _, rule := range sliceOfMaps(role["rules"]) {
		res, _ := rule["resources"].([]any)
		verbs, _ := rule["verbs"].([]any)
		if len(res) != 1 || res[0] != "secrets" {
			t.Errorf("the coder-git-credentials Role grants %v; it needs Secrets only (no pods/exec, nothing else)", res)
		}
		for _, v := range verbs {
			if v == "*" || v == "patch" || v == "watch" || v == "escalate" || v == "impersonate" {
				t.Errorf("the coder-git-credentials Role grants verb %v", v)
			}
		}
	}
	cron := coderGitCredentialDoc(t, "CronJob", "coder-git-credentials")
	pod := nestedMap(cron, "spec", "jobTemplate", "spec", "template", "spec")
	if pod["serviceAccountName"] != "coder-git-credentials" {
		t.Errorf("the CronJob runs as %v, not its own ServiceAccount", pod["serviceAccountName"])
	}
	env := map[string]map[string]any{}
	for _, c := range sliceOfMaps(pod["containers"]) {
		for _, e := range sliceOfMaps(c["env"]) {
			env[toString(e["name"])] = e
		}
	}
	for _, k := range []string{"GITEA_ADMIN_USER", "GITEA_ADMIN_PASSWORD"} {
		ref := nestedMap(env[k], "valueFrom", "secretKeyRef")
		if ref["name"] != "gitea-credential" {
			t.Errorf("%s must come from Secret gitea-credential via the kubelet, got %v", k, env[k])
		}
	}
}

func TestCoderGitCredentialIsRotatedAndRevoked(t *testing.T) {
	directory := `[
	  {"id":"kc-new","email":"New@Corp.test","groups":["platform-developer"]},
	  {"id":"kc-fresh","email":"fresh@corp.test","groups":[]},
	  {"id":"kc-old","email":"old@corp.test","groups":["platform-admin"]},
	  {"id":"kc-blocked","email":"blocked@corp.test","groups":[]},
	  {"id":"kc-inactive","email":"inactive@corp.test","groups":[]},
	  {"id":"kc-renamed","email":"renamed@corp.test","groups":[]},
	  {"id":"kc-local","email":"gitea@local.domain","groups":[]},
	  {"id":"kc-bot","email":"bot@corp.test","groups":[]},
	  {"id":"kc-noacct","email":"noacct@corp.test","groups":[]}]`
	gitea := strings.Join([]string{
		`{"login":"gitea_admin","email":"gitea@local.domain","source_id":0,"login_name":""}`,
		`{"login":"bot","email":"bot@corp.test","source_id":0,"login_name":"kc-bot"}`, // local, whatever its login_name says
		`{"login":"new","email":"new@corp.test","source_id":7,"login_name":"kc-new"}`,
		`{"login":"fresh","email":"fresh@corp.test","source_id":7,"login_name":"kc-fresh"}`,
		`{"login":"old","email":"old@corp.test","source_id":7,"login_name":"kc-old","is_admin":true}`,
		`{"login":"blocked","email":"blocked@corp.test","source_id":7,"login_name":"kc-blocked","prohibit_login":true}`,
		`{"login":"inactive","email":"inactive@corp.test","source_id":7,"login_name":"kc-inactive","active":false}`,
		`{"login":"renamed2","email":"renamed@corp.test","source_id":7,"login_name":"kc-renamed"}`,
	}, "\n")
	name := func(mail string) string {
		return strings.TrimSpace(runMinter(t, nil, `secret_name "`+mail+`"`))
	}
	now := int64(10_000_000)
	day := int64(86400)
	secret := func(mail, login string, mintedAt int64) string {
		return `{"metadata":{"name":"` + name(mail) + `","annotations":{"adhar.io/gitea-login":"` + login +
			`","adhar.io/gitea-token-name":"adhar-cloud-env-1","adhar.io/minted-at":"` + strconv.FormatInt(mintedAt, 10) + `"}}}`
	}
	secrets := `{"items":[` + strings.Join([]string{
		secret("fresh@corp.test", "fresh", now-2*day),
		secret("old@corp.test", "old", now-31*day),
		secret("blocked@corp.test", "blocked", now-day),
		secret("inactive@corp.test", "inactive", now-day),
		secret("renamed@corp.test", "renamed", now-day),
		`{"metadata":{"name":"coder-git-0000000000000000gone","annotations":{"adhar.io/gitea-login":"leaver"}}}`,
	}, ",") + `]}`
	out := runMinter(t, map[string]string{"users.json": directory, "gitea.jsonl": gitea, "secrets.json": secrets},
		`plan_credentials "$DIR/users.json" "$DIR/gitea.jsonl" "$DIR/secrets.json" `+strconv.FormatInt(now, 10)+` $((30 * 86400))`)
	by := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("plan_credentials printed %q: %v", line, err)
		}
		by[toString(row["name"])] = row
	}
	want := map[string]string{
		name("new@corp.test"):            "mint",   // a linked account and no Secret yet
		name("fresh@corp.test"):          "check",  // issued two days ago
		name("old@corp.test"):            "rotate", // 31 days: Gitea tokens never expire, this Job is their lifetime
		name("blocked@corp.test"):        "revoke", // a blocked account's token still answers git
		name("inactive@corp.test"):       "revoke",
		name("renamed@corp.test"):        "rotate", // the Secret names another Gitea account now
		"coder-git-0000000000000000gone": "revoke", // left the realm, or disabled in Keycloak
	}
	for n, action := range want {
		if by[n] == nil {
			t.Errorf("%s: no plan row, want %s", n, action)
		} else if by[n]["action"] != action {
			t.Errorf("%s: planned %v, want %s", n, by[n]["action"], action)
		}
	}
	if len(by) != len(want) {
		t.Errorf("planned %d rows, want %d: a local account's email or a person with no Gitea account must get nothing\n%s", len(by), len(want), out)
	}
	if r := by[name("renamed@corp.test")]; r != nil && r["old_login"] != "renamed" {
		t.Errorf("a Secret moving to another Gitea account must name the old one, so its token is deleted: %v", r)
	}

	// Revocation only from a directory that names a platform-admin.
	if strings.TrimSpace(runMinter(t, map[string]string{"d.json": directory}, `may_revoke "$DIR/d.json" && echo yes || echo no`)) != "yes" {
		t.Error("may_revoke refused a directory naming a platform-admin")
	}
	for _, d := range []string{`[]`, `[{"id":"a","email":"a@x","groups":["platform-developer"]}]`} {
		if strings.TrimSpace(runMinter(t, map[string]string{"d.json": d}, `may_revoke "$DIR/d.json" && echo yes || echo no`)) != "no" {
			t.Errorf("may_revoke allowed revoking everyone from directory %s", d)
		}
	}

	s := withoutComments(minterScript(t))
	for _, needle := range []string{
		`if [ "${REVOKE}" != true ]`,            // the guard is consulted
		`prune "${login}" "${tname}"`,           // a check keeps the current token, drops the previous one
		`prune "${login}" "${ISSUED}"`,          // a first issue drops anything stale
		`[ -n "${login}" ] && prune "${login}"`, // revoking deletes the token, not just the Secret
		`withdrawing ${tname}`,                  // a token whose Secret was not written does not survive
	} {
		if !strings.Contains(s, needle) {
			t.Errorf("sync.sh lacks %q", needle)
		}
	}
	cron := coderGitCredentialDoc(t, "CronJob", "coder-git-credentials")
	for _, c := range sliceOfMaps(nestedMap(cron, "spec", "jobTemplate", "spec", "template", "spec")["containers"]) {
		for _, e := range sliceOfMaps(c["env"]) {
			if e["name"] == "ROTATE_AFTER_DAYS" {
				if d := toString(e["value"]); d == "" || len(d) > 2 || d == "0" {
					t.Errorf("ROTATE_AFTER_DAYS=%q: a token must be rotated within 99 days", d)
				}
				return
			}
		}
	}
	t.Error("the CronJob sets no ROTATE_AFTER_DAYS")
}

// The helper, run as git runs it: `<helper> get` with the request on stdin.
func runHelper(t *testing.T, credDir, op, request string) (stdout, stderr string) {
	t.Helper()
	needTools(t, "sh")
	cm := coderGitCredentialDoc(t, "ConfigMap", "coder-git-credential-helper")
	data := nestedMap(cm, "data")
	dir := t.TempDir()
	helper := filepath.Join(dir, "git-credential-adhar-gitea")
	hosts := filepath.Join(dir, "hosts")
	_ = os.WriteFile(helper, []byte(toString(data["git-credential-adhar-gitea"])), 0o700)
	_ = os.WriteFile(hosts, []byte(toString(data["hosts"])), 0o600)
	cmd := exec.Command("sh", helper, op)
	cmd.Env = append(os.Environ(), "ADHAR_GITEA_CREDENTIAL_DIR="+credDir, "ADHAR_GITEA_HOSTS_FILE="+hosts)
	cmd.Stdin = strings.NewReader(request)
	var o, e strings.Builder
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper %s failed: %v\n%s", op, err, e.String())
	}
	return o.String(), e.String()
}

func TestCoderGitHelperAnswersOnlyForThePlatformsGitea(t *testing.T) {
	cred := t.TempDir()
	_ = os.WriteFile(filepath.Join(cred, "token"), []byte("tok123"), 0o600)
	_ = os.WriteFile(filepath.Join(cred, "username"), []byte("kalice"), 0o600)
	req := func(proto, host string) string {
		return "protocol=" + proto + "\nhost=" + host + "\npath=adhar/repo.git\n\n"
	}

	for _, c := range []struct{ proto, host string }{
		{"http", "gitea-http.adhar-system.svc.cluster.local:3000"},
		{"http", "gitea-http.adhar-system.svc:3000"},
		{"http", "gitea-http:3000"},
		{"https", localGiteaPublicHost},
		{"https", strings.ToUpper(localGiteaPublicHost)},
	} {
		out, _ := runHelper(t, cred, "get", req(c.proto, c.host))
		if !strings.Contains(out, "username=kalice\n") || !strings.Contains(out, "password=tok123\n") {
			t.Errorf("%s://%s is the platform's Gitea, but the helper answered %q", c.proto, c.host, out)
		}
	}
	for _, c := range []struct{ proto, host string }{
		{"https", "github.com"},
		{"http", localGiteaPublicHost},                       // the public host only over TLS
		{"https", "gitea.adhar.localtest.me.evil.test:8443"}, // a look-alike
		{"https", "evil.test"},
		{"https", "gitea-http.adhar-system.svc.cluster.local:3000.x"}, // a suffix
		{"http", "gitea-http.adhar-system.svc.cluster.local:3000.evil.test"},
		{"https", localGiteaPublicHost + ".evil.test"},
		{"http", "gitea-http:30000"},
	} {
		if out, errOut := runHelper(t, cred, "get", req(c.proto, c.host)); out != "" || errOut != "" {
			t.Errorf("%s://%s is not the platform's Gitea; the helper must stay silent, got %q / %q", c.proto, c.host, out, errOut)
		}
	}
	for _, op := range []string{"store", "erase"} {
		if out, _ := runHelper(t, cred, op, req("http", "gitea-http:3000")+"password=x\n"); out != "" {
			t.Errorf("`%s` must do nothing (nothing is cached), got %q", op, out)
		}
	}

	// No credential yet: say so and stop git, rather than fall through to an
	// askpass prompt nobody sees (which hangs the clone and the IDE).
	out, errOut := runHelper(t, t.TempDir(), "get", req("http", "gitea-http:3000"))
	if strings.TrimSpace(out) != "quit=1" {
		t.Errorf("with no credential the helper must answer exactly quit=1, got %q", out)
	}
	if !strings.Contains(errOut, "no Gitea credential yet") || !strings.Contains(errOut, "coder-git-credentials") {
		t.Errorf("with no credential the helper must tell the person what is missing, got %q", errOut)
	}

	// The public host is written in the local convention so stageStack rewrites
	// it to the platform's domain.
	hosts := toString(nestedMap(coderGitCredentialDoc(t, "ConfigMap", "coder-git-credential-helper"), "data")["hosts"])
	if !strings.Contains(hosts, "https://gitea.adhar.localtest.me:8443\n") || !strings.Contains(hosts, "http://gitea-http.adhar-system.svc.cluster.local:3000\n") {
		t.Errorf("hosts must list the in-cluster Service and the public host (https://gitea.adhar.localtest.me:8443), got:\n%s", hosts)
	}
}

// localGiteaPublicHost is the public Gitea host in the stack's local
// convention, which stageStack rewrites to the platform's domain.
const localGiteaPublicHost = "gitea.adhar.localtest.me:8443"

// Both templates: the owner's Secret and the helper are mounted (optional),
// git is pointed at the helper through the agent's environment, and the pod
// carries no ServiceAccount token.
func TestCoderWorkspacesMountOnlyTheirOwnersCredential(t *testing.T) {
	for tpl, src := range coderTemplateSources(t) {
		tf := withoutComments(src)
		for _, want := range []struct{ re, why string }{
			{`automount_service_account_token = false`, "a shell in a workspace must not hold a token for the API every person's Secret lives behind"},
			{`secret \{\s*secret_name\s*=\s*local\.gitea_credential_secret\s*optional\s*=\s*true`, "the owner's Secret, optional so a workspace started before it is issued still starts"},
			{`config_map \{\s*name\s*=\s*"coder-git-credential-helper"\s*optional\s*=\s*true`, "the platform's credential helper"},
			{`mount_path = "/opt/adhar/gitea"`, "the helper reads the credential from /opt/adhar/gitea"},
			{`mount_path = "/opt/adhar/git"`, "git runs the helper from /opt/adhar/git"},
			{`GIT_CONFIG_KEY_0\s*=\s*"credential\.helper"`, "the agent's environment points git at the helper"},
			{`GIT_CONFIG_VALUE_0\s*=\s*"/opt/adhar/git/git-credential-adhar-gitea"`, "…at exactly the mounted helper"},
		} {
			if !regexp.MustCompile(want.re).MatchString(tf) {
				t.Errorf("%s lacks %s: %s", tpl, want.re, want.why)
			}
		}
		if strings.Contains(tf, `data "coder_external_auth"`) || strings.Contains(tf, "coder_external_auth.gitea") {
			t.Errorf("%s still names Coder's Gitea external auth: a workspace opened from Coder offers a link step again", tpl)
		}
		if regexp.MustCompile(`gitea_credential_secret\s*=[^\n]*coder_parameter`).MatchString(tf) {
			t.Errorf("%s: the credential's name must not depend on a parameter the person sets", tpl)
		}
	}
}

// The kubernetes template is Coder's embedded starter patched by the seed;
// run the seed's patch against a minimal starter with the three anchor lines
// and check every snippet lands where Terraform expects it.
func TestCoderStarterPatchLandsInTheRightBlocks(t *testing.T) {
	needTools(t, "sh", "awk")
	seed := toString(nestedMap(manifestDocs(readStackFile(t, "application/coder/manifests/templates-seed.yaml"))[0], "data")["run.sh"])
	patch := scriptBlock(t, seed, "git-credentials")
	starter := strings.Join([]string{
		`resource "coder_agent" "main" {`,
		`  os             = "linux"`,
		`  startup_script = <<-EOT`,
		`  EOT`,
		`}`,
		`resource "kubernetes_deployment_v1" "main" {`,
		`  spec {`,
		`    template {`,
		`      spec {`,
		`        security_context {`,
		`        }`,
		`        container {`,
		`          security_context {`,
		`          }`,
		`          volume_mount {`,
		`            mount_path = "/home/coder"`,
		`          }`,
		`        }`,
		`      }`,
		`    }`,
		`  }`,
		`}`,
	}, "\n") + "\n"
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "kubernetes"), 0o755)
	mainTF := filepath.Join(root, "kubernetes", "main.tf")
	_ = os.WriteFile(mainTF, []byte(starter), 0o644)
	// The YAML block is indented by four; the script runs de-indented.
	var lines []string
	for _, l := range strings.Split(patch, "\n") {
		lines = append(lines, strings.TrimPrefix(l, "    "))
	}
	cmd := exec.Command("sh", "-c", "set -eu\nTEMPLATE_NAME=kubernetes\n"+strings.Join(lines, "\n"))
	cmd.Env = append(os.Environ(), "TPL_ROOT="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the seed's git-credentials patch failed: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(mainTF)
	got := string(b)
	idx := func(s string) int { return strings.Index(got, s) }
	switch {
	case !(idx(`resource "coder_agent"`) < idx("GIT_CONFIG_COUNT") && idx("GIT_CONFIG_COUNT") < idx("startup_script")):
		t.Errorf("the agent env must land inside coder_agent.main:\n%s", got)
	case !(idx("automount_service_account_token") < idx("        security_context {") && idx("adhar-gitea-credential") < idx("container {")):
		t.Errorf("the volumes and automount must land in the pod spec, before the containers:\n%s", got)
	case !(idx("container {") < idx(`mount_path = "/opt/adhar/gitea"`) && idx(`mount_path = "/opt/adhar/gitea"`) < idx(`mount_path = "/home/coder"`)):
		t.Errorf("the mounts must land in the container:\n%s", got)
	}
	if tf, err := os.ReadFile(filepath.Join(root, "kubernetes", "adhar-git.tf")); err != nil || !templateNameExpr.Match(tf) {
		t.Errorf("the seed must write adhar-git.tf with the credential's name: %v\n%s", err, tf)
	}
	// A starter that changed shape fails the seed instead of shipping a template without credentials.
	_ = os.WriteFile(mainTF, []byte("resource \"coder_agent\" \"main\" {\n}\n"), 0o644)
	cmd = exec.Command("sh", "-c", "set -eu\nTEMPLATE_NAME=kubernetes\n"+strings.Join(lines, "\n"))
	cmd.Env = append(os.Environ(), "TPL_ROOT="+root)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "starter changed shape") {
		t.Errorf("a starter without the anchors must fail the seed loudly, got err=%v\n%s", err, out)
	}
}

// The minter runs after the account stage that creates the Gitea accounts, on
// the same cadence, and only ever on the directory of ENABLED people.
func TestCoderGitCredentialsFollowTheAccountStage(t *testing.T) {
	cron := coderGitCredentialDoc(t, "CronJob", "coder-git-credentials")
	if s := toString(nestedMap(cron, "spec")["schedule"]); s != "2-59/5 * * * *" {
		t.Errorf("schedule %q: run every five minutes, two after gitea-team-map (*/5) creates the accounts", s)
	}
	if nestedMap(cron, "spec")["concurrencyPolicy"] != "Forbid" {
		t.Error("two overlapping runs would each mint a token for the same person")
	}
	kc := readStackFile(t, "security/keycloak/manifests/keycloak-config.yaml")
	if !strings.Contains(kc, `select(.enabled != false)`) {
		t.Error("keycloak-directory must list enabled people only: a disabled person's absence is what revokes their credential")
	}
	if !strings.Contains(readStackFile(t, coderGitCredentialsManifest), "configMap: { name: keycloak-directory, optional: true }") {
		t.Error("the minter must read the keycloak-directory ConfigMap (optional)")
	}
}
