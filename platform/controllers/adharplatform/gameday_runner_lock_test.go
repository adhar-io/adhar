package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The resilience runner's chaos_blocked, extracted from the shipped run.sh and
// run under bash with a fake kubectl (design 0026 §8.6, G1-7).
func runChaosBlocked(t *testing.T, ns string, env map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	run := configMapData(t, scorecardsDir+"resilience-runner.yaml", "adhar-resilience-script")["run.sh"]
	start := strings.Index(run, "\nchaos_blocked() {")
	if start < 0 {
		t.Fatal("run.sh no longer defines chaos_blocked")
	}
	end := strings.Index(run[start+1:], "\n}\n")
	if end < 0 {
		t.Fatal("cannot find the end of chaos_blocked")
	}
	fn := run[start+1 : start+1+end+len("\n}\n")]

	dir := t.TempDir()
	// The fake answers the three reads chaos_blocked makes, from env vars:
	// FAKE_CRD=1 (Litmus installed), FAKE_SETTINGS (JSON; unset = missing),
	// FAKE_LEASE (JSON; unset = NotFound; ERR = forbidden).
	fake := `#!/usr/bin/env bash
case "$*" in
  *"get crd chaosengines.litmuschaos.io"*) [ "${FAKE_CRD:-}" = 1 ] && exit 0; exit 1 ;;
  *"get configmap adhar-chaos-settings"*) [ -n "${FAKE_SETTINGS:-}" ] || { echo 'NotFound' >&2; exit 1; }; printf '%s' "$FAKE_SETTINGS" ;;
  *"get lease adhar-chaos-lock"*)
    [ "${FAKE_LEASE:-}" = ERR ] && { echo 'Forbidden' >&2; exit 1; }
    printf '%s' "${FAKE_LEASE:-}" ;;
  *) echo "unexpected kubectl $*" >&2; exit 3 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -uo pipefail\n" + fn + "chaos_blocked " + ns + "\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chaos_blocked: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func leaseJSON(holder string, renewed time.Time, seconds int) string {
	b, _ := json.Marshal(map[string]any{"spec": map[string]any{
		"holderIdentity": holder, "leaseDurationSeconds": seconds,
		"renewTime": renewed.UTC().Format("2006-01-02T15:04:05.000000Z07:00"),
	}})
	return string(b)
}

func TestTheResilienceRunnerHonoursTheChaosLockAndTheLever(t *testing.T) {
	released := `{"data":{"safetyLever":"released"}}`
	engaged := `{"data":{"safetyLever":"engaged","reason":"INC-42"}}`
	fresh := leaseJSON("gameday/shop/checkout-basics-x7k2p", time.Now().Add(-5*time.Second), 120)
	stale := leaseJSON("gameday/shop/checkout-basics-x7k2p", time.Now().Add(-10*time.Minute), 120)
	cases := []struct {
		name string
		env  map[string]string
		want string // substring; "" = not blocked
	}{
		{"no Litmus: nothing to honour, the load test still runs", map[string]string{"FAKE_SETTINGS": engaged, "FAKE_LEASE": fresh}, ""},
		{"lever released, no lock", map[string]string{"FAKE_CRD": "1", "FAKE_SETTINGS": released}, ""},
		{"lever engaged", map[string]string{"FAKE_CRD": "1", "FAKE_SETTINGS": engaged}, "safety lever is engaged (INC-42)"},
		{"settings missing read as engaged", map[string]string{"FAKE_CRD": "1"}, "safety lever is engaged"},
		{"a game day holds the environment", map[string]string{"FAKE_CRD": "1", "FAKE_SETTINGS": released, "FAKE_LEASE": fresh}, "environment shop-test under game day checkout-basics-x7k2p"},
		{"an expired lock is not a lock", map[string]string{"FAKE_CRD": "1", "FAKE_SETTINGS": released, "FAKE_LEASE": stale}, ""},
		{"a released lock (no holder) is not a lock", map[string]string{"FAKE_CRD": "1", "FAKE_SETTINGS": released, "FAKE_LEASE": leaseJSON("", time.Now(), 120)}, ""},
		{"an unreadable lock is a lock", map[string]string{"FAKE_CRD": "1", "FAKE_SETTINGS": released, "FAKE_LEASE": "ERR"}, "could not be read"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := runChaosBlocked(t, "shop-test", c.env)
			if c.want == "" && got != "" {
				t.Errorf("blocked (%q), want free", got)
			}
			if c.want != "" && !strings.Contains(got, c.want) {
				t.Errorf("got %q, want it to contain %q", got, c.want)
			}
		})
	}
}

// Where the check sits and what each mode does with it.
func TestTheRunnerAndTheGateActOnTheChaosLock(t *testing.T) {
	run := configMapData(t, scorecardsDir+"resilience-runner.yaml", "adhar-resilience-script")["run.sh"]
	check := strings.Index(run, `held="$(chaos_blocked "$ns")"`)
	chaos := strings.Index(run, `run_chaos "$app"`)
	perf := strings.Index(run, `run_perf "$app"`)
	if check < 0 || !(check < chaos && check < perf) {
		t.Fatalf("the chaos lock must be checked before any fault or load (check %d, chaos %d, perf %d)", check, chaos, perf)
	}
	block := run[check:chaos]
	for _, want := range []string{
		`while [ -n "$held" ] && [ "$waited" -lt "$LOCK_WAIT" ]`, // the gate waits
		`echo fail >"$W/gate.verdict"`,                           // then fails closed
		`.[$a].skipped = {namespace: $ns, reason: $r, at: $at}`,  // the hourly run records the skip
		"continue",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("the chaos-lock block lacks %s", want)
		}
	}
	if strings.Contains(block, `echo pass >"$W/gate.verdict"`) || strings.Contains(block, `echo skipped >"$W/gate.verdict"`) {
		t.Error("a gate blocked by a game day or the lever must fail closed, never pass or skip")
	}
	if !strings.Contains(run, `LOCK_WAIT="$(readcfg chaos_lock_wait_seconds 1200)"`) {
		t.Error("the gate's wait for a game day is no longer 20 min by default (design 0026 §8.6)")
	}
	if !strings.Contains(run, `del(.pending, .skipped)`) || !strings.Contains(run, `{skipped: $o[$a].skipped}`) {
		t.Error("a skip must survive the merge and be dropped once the app is tested again")
	}
	role := stackObject(t, scorecardsDir+"resilience-runner.yaml", "ClusterRole", "adhar-resilience-runner")
	b, _ := json.Marshal(role["rules"])
	if !strings.Contains(string(b), `"coordination.k8s.io"`) || !strings.Contains(string(b), `"leases"`) {
		t.Error("the runner cannot read adhar-chaos-lock, so every environment would read as locked")
	}
	if strings.Contains(string(b), `"leases"],"verbs":["get","create"`) || strings.Contains(string(b), `"update"`) {
		t.Error("the runner only READS the chaos lock")
	}
}
