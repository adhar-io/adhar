package adharplatform

// Langfuse on the first live GCP bring-up (2026-12-05): langfuse-web runs
// `prisma migrate deploy` (504 Postgres migrations on a fresh database) and the
// ClickHouse migrations in its entrypoint, BEFORE it listens. The chart's
// liveness probe (30 s + 6 × 10 s) killed it four times mid-migration; the
// fourth kill landed inside `CREATE INDEX CONCURRENTLY` (20240305100713_traces_add_index),
// Prisma's row stayed started-but-unfinished, and every start after that
// refused with P3009 — a CrashLoopBackOff no restart can clear.
//
// In the same bring-up the langfuse-s3-user hook met RustFS mid-restart
// (rustfs-oidc-activate) and got 503 on every admin call; left to the Job's
// pod backoff it held the whole langfuse sync for 23 minutes.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// langfuseWebStartupFloorSeconds must stay equal to WEB_STARTUP_BUDGET_SECONDS
// in observability/langfuse/generate-manifests.sh.
const langfuseWebStartupFloorSeconds = 1800

func TestLangfuseWebSurvivesItsMigrations(t *testing.T) {
	web := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/install.yaml"), "Deployment", "langfuse-web")
	var c map[string]any
	for _, cc := range modelPodContainers(web) {
		if cc["name"] == "langfuse-web" {
			c = cc
		}
	}
	if c == nil {
		t.Fatal("no langfuse-web container in the langfuse-web Deployment")
	}
	sp, _ := c["startupProbe"].(map[string]any)
	if sp == nil {
		t.Fatal("langfuse-web has no startupProbe: its liveness probe kills the container while the entrypoint is still " +
			"running the Prisma migrations, and a kill inside a CONCURRENTLY migration wedges every later start on P3009")
	}
	if p := fmt.Sprint(obsDig(sp, "httpGet", "path")); p != "/api/public/health" {
		t.Errorf("langfuse-web startupProbe path = %s, want /api/public/health (it answers only once the server listens, i.e. after the migrations)", p)
	}
	period, threshold := asInt(sp["periodSeconds"]), asInt(sp["failureThreshold"])
	if period*threshold < langfuseWebStartupFloorSeconds {
		t.Errorf("langfuse-web startup budget = %d s (%d × %d), want >= %d s: the migrations measured ~30 per 90 s on a loaded GCP worker",
			period*threshold, period, threshold, langfuseWebStartupFloorSeconds)
	}
	if asInt(sp["timeoutSeconds"]) < 2 {
		t.Error("langfuse-web startupProbe timeoutSeconds < 2 (TestNoProbeShipsAOneSecondTimeout)")
	}

	gen := readStackFile(t, langfuseDir+"generate-manifests.sh")
	if !strings.Contains(gen, fmt.Sprintf("WEB_STARTUP_BUDGET_SECONDS = %d", langfuseWebStartupFloorSeconds)) {
		t.Errorf("generate-manifests.sh no longer sets WEB_STARTUP_BUDGET_SECONDS = %d: the next regeneration drops or shrinks the startupProbe",
			langfuseWebStartupFloorSeconds)
	}
}

func TestLangfuseObjectStoreUserRetriesThroughARustFSRestart(t *testing.T) {
	job := obsDocNamed(t, obsDocs(t, langfuseDir+"manifests/storage.yaml"), "Job", "langfuse-s3-user")
	containers := modelPodContainers(job)
	if len(containers) != 1 {
		t.Fatalf("langfuse-s3-user has %d containers, want 1", len(containers))
	}
	args, _ := containers[0]["args"].([]any)
	if len(args) == 0 {
		t.Fatal("langfuse-s3-user has no script")
	}
	script := fmt.Sprint(args[len(args)-1])
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "rc admin ") {
			t.Errorf("langfuse-s3-user calls %q without retry: one 503 while RustFS restarts falls back to pod backoff and holds the sync", line)
		}
	}
	if !regexp.MustCompile(`(?m)^\s*retry rc admin user add `).MatchString(script) {
		t.Error("langfuse-s3-user no longer creates its RustFS user through retry")
	}
	if !regexp.MustCompile(`until "\$@"`).MatchString(script) || !strings.Contains(script, "sleep 10") {
		t.Error("langfuse-s3-user's retry() no longer loops on the failed call")
	}
}

func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}
