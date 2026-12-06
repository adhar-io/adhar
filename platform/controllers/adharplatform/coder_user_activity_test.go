package adharplatform

// A Coder workspace agent authenticates as the workspace's owner, and Coder
// 2.37 refuses it with `401 User is not active (status = "dormant")` while the
// owner is dormant — the environment builds, reports running, and never
// connects. Accounts are created dormant, and Coder's dormancy job (every 15
// minutes, 90 days, no setting) re-marks dormant any account whose
// last_seen_at is that old — which an account nobody ever used (0001-01-01)
// always is, so `PUT .../status/activate` alone is undone within a quarter of
// an hour (live, 2026-12-06: activated 13:11:11, dormant again 13:25:20).
//
// CronJob coder-user-activity (application/coder/manifests/user-activity.yaml)
// wakes every workspace owner that is dormant or unseen for a week the way a
// sign-in does: one request with the person's own, immediately deleted, key.
// Verified live on Coder v2.37.0: that request moved last_seen_at from
// 0001-01-01 to now for an active-but-unseen account.

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const coderUserActivityManifest = "application/coder/manifests/user-activity.yaml"

func coderUserActivityDoc(t *testing.T, kind, name string) map[string]any {
	t.Helper()
	for _, d := range manifestDocs(readStackFile(t, coderUserActivityManifest)) {
		if d["kind"] == kind && toString(metaName(d)) == name {
			return d
		}
	}
	t.Fatalf("%s: no %s %s", coderUserActivityManifest, kind, name)
	return nil
}

func coderUserActivityScript(t *testing.T) string {
	t.Helper()
	return toString(nestedMap(coderUserActivityDoc(t, "ConfigMap", "coder-user-activity"), "data")["run.sh"])
}

func TestCoderUserActivityWakesOnlyOwnersThatWouldGoDormant(t *testing.T) {
	needTools(t, "bash", "jq")
	dir := t.TempDir()
	const now = 1796565600 // 2026-12-06T14:00:00Z
	users := strings.Join([]string{
		`{"id":"dormant-owner","username":"d","status":"dormant","last_seen_at":"2026-12-06T13:59:00Z"}`,
		`{"id":"never-seen-owner","username":"n","status":"active","last_seen_at":"0001-01-01T00:00:00Z"}`,
		`{"id":"fresh-owner","username":"f","status":"active","last_seen_at":"2026-12-06T13:49:26.472718Z"}`,
		`{"id":"stale-owner","username":"s","status":"active","last_seen_at":"2026-11-28T13:59:59Z"}`,
		`{"id":"no-time-owner","username":"x","status":"active"}`,
		`{"id":"suspended-owner","username":"p","status":"suspended","last_seen_at":"0001-01-01T00:00:00Z"}`,
		`{"id":"dormant-nobody","username":"o","status":"dormant","last_seen_at":"0001-01-01T00:00:00Z"}`,
	}, "\n") + "\n"
	owners := "dormant-owner\nnever-seen-owner\nfresh-owner\nstale-owner\nno-time-owner\nsuspended-owner\n"
	_ = os.WriteFile(filepath.Join(dir, "users.jsonl"), []byte(users), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "owners.txt"), []byte(owners), 0o600)

	cmd := exec.Command("bash", "-c", "set -e -o pipefail\n"+scriptBlock(t, coderUserActivityScript(t), "plan")+
		"\nplan_wake \"$DIR/users.jsonl\" \"$DIR/owners.txt\" "+strconv.Itoa(now))
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("plan_wake failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	want := strings.Join([]string{
		"dormant-owner d dormant",
		"never-seen-owner n unseen",
		"stale-owner s unseen",
		"no-time-owner x unseen",
	}, "\n")
	if got != want {
		t.Errorf("plan_wake planned\n%s\nwant\n%s\n(dormant or unseen-for-a-week OWNERS only; never a suspended account, never one owning nothing)", got, want)
	}

	m := regexp.MustCompile(`STALE_SECONDS=\$\(\((\d+) \* 86400\)\)`).FindStringSubmatch(coderUserActivityScript(t))
	if m == nil {
		t.Fatal("run.sh sets no STALE_SECONDS=$((<days> * 86400))")
	}
	if d, _ := strconv.Atoi(m[1]); d < 1 || d > 30 {
		t.Errorf("STALE_SECONDS is %s days: keep it well inside Coder's 90-day dormancy threshold (and equal to the console's SEEN_REFRESH_MS, 7)", m[1])
	}
}

// Waking is a request with the person's OWN key (what moves last_seen_at),
// not only the admin's activate call (which leaves it at 0001-01-01), and no
// key outlives the run.
func TestCoderUserActivityWakesAsASignInDoes(t *testing.T) {
	s := withoutComments(coderUserActivityScript(t))
	for _, want := range []struct{ needle, why string }{
		{`api POST "/api/v2/users/$1/keys" '{}'`, "a key is minted FOR the person"},
		{`"${CODER_URL}/api/v2/users/me"`, "and used once, as the person: that request is what activates them and sets last_seen_at"},
		{`<<<"header = \"Coder-Session-Token: ${key}\""`, "the person's key goes to curl on stdin, never on a command line"},
		{`api DELETE "/api/v2/users/$1/keys/${key%%-*}"`, "and the key is deleted whatever the answer"},
		{`trap 'api POST /api/v2/users/logout`, "the owner's session ends with the run"},
		{`page /api/v2/workspaces workspaces '.owner_id'`, "only workspace owners are woken"},
	} {
		if !strings.Contains(s, want.needle) {
			t.Errorf("run.sh lacks %s: %s", want.needle, want.why)
		}
	}
	start := strings.Index(s, "wake() {")
	if start < 0 {
		t.Fatal("run.sh defines no wake()")
	}
	wake := s[start:]
	if end := strings.Index(wake, "\n}\n"); end > 0 {
		wake = wake[:end]
	}
	if strings.Index(wake, `/api/v2/users/me`) > strings.Index(wake, `api DELETE`) {
		t.Error("the key must be used before it is deleted")
	}
	if regexp.MustCompile(`(?m)^\s*set -[a-z]*x`).MatchString(s) {
		t.Error("run.sh must never trace: a session token and the people's keys pass through it")
	}
	if strings.Contains(s, "suspend") {
		t.Error("run.sh must never change a suspended account; that is an administrator's decision")
	}
}

func TestCoderUserActivityRunsWithoutKubernetesAccess(t *testing.T) {
	cron := coderUserActivityDoc(t, "CronJob", "coder-user-activity")
	spec := nestedMap(cron, "spec")
	if spec["schedule"] != "*/5 * * * *" {
		t.Errorf("schedule %v: a dormant owner's agent should wait at most five minutes", spec["schedule"])
	}
	if spec["concurrencyPolicy"] != "Forbid" {
		t.Error("two overlapping runs would mint two keys for the same person")
	}
	pod := nestedMap(cron, "spec", "jobTemplate", "spec", "template", "spec")
	if pod["automountServiceAccountToken"] != false {
		t.Error("the Job talks only to Coder; it must not hold a Kubernetes token")
	}
	refs := 0
	for _, c := range sliceOfMaps(pod["containers"]) {
		for _, e := range sliceOfMaps(c["env"]) {
			if toString(nestedMap(e, "valueFrom", "secretKeyRef")["name"]) == "coder-admin-credentials" {
				refs++
			}
		}
	}
	if refs != 2 {
		t.Errorf("the Job must sign in as the Coder bootstrap owner (coder-admin-credentials username+password), found %d refs", refs)
	}
}
