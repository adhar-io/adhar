package adharplatform

import (
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// TestArgoCDVolcanoHealthChecksJudgeEveryPhase and TestVolcanoQueueAlertsPassTheirRuleTests
// execute what they check (lua, promtool) and SKIP where the tool is missing — which
// is exactly where every alert defect of Phase 2 would have shipped unseen. The unit
// test job must install both tools and set ADHAR_REQUIRE_RULE_TOOLS=1 on the step
// that runs the tests, so a missing tool fails CI instead of skipping.
func TestTheUnitTestJobRequiresTheRuleTools(t *testing.T) {
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `json:"name"`
				Run  string            `json:"run"`
				Env  map[string]string `json:"env"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "test.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	job, ok := wf.Jobs["test"]
	if !ok {
		t.Fatal(".github/workflows/test.yml has no `test` job; the workflow layout changed")
	}
	installedAt, testsAt := -1, -1
	for i, s := range job.Steps {
		if strings.Contains(s.Run, "apt-get install -y lua5.1") && strings.Contains(s.Run, "prometheus-3.5.0.linux-amd64/promtool") {
			installedAt = i
		}
		if strings.Contains(s.Run, "make test") {
			testsAt = i
			if s.Env[ruleToolsRequired] != "1" {
				t.Errorf("the step running `make test` does not set %s=1, so a missing lua or promtool skips its guard", ruleToolsRequired)
			}
		}
	}
	if installedAt < 0 {
		t.Error("no step installs both lua5.1 and promtool")
	}
	if testsAt < 0 {
		t.Fatal("no step runs `make test`")
	}
	if installedAt > testsAt {
		t.Error("the rule tools are installed after the tests run")
	}
}

// The lint job must not fail on time alone. golangci-lint analyses the whole
// module before `new-from-rev` filters anything, and on a 4-core GitHub runner
// with a cold cache that takes 6-7 minutes: at the old `timeout: 5m` every run
// that missed the cache failed, including commits that touched only the README
// (2026-12-31). The job's own limit must leave room for building the linter.
func TestTheLintTimeoutFitsAColdRunner(t *testing.T) {
	var cfg struct {
		Run struct {
			Timeout string `json:"timeout"`
		} `json:"run"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".golangci.yml")), &cfg); err != nil {
		t.Fatal(err)
	}
	d, err := time.ParseDuration(cfg.Run.Timeout)
	if err != nil || d < 15*time.Minute {
		t.Errorf(".golangci.yml run.timeout is %q; below 15m a cold 4-core runner times out", cfg.Run.Timeout)
	}
	var wf struct {
		Jobs map[string]struct {
			TimeoutMinutes int `json:"timeout-minutes"`
			Steps          []struct {
				Name string `json:"name"`
				If   string `json:"if"`
				Run  string `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "lint.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	job, ok := wf.Jobs["lint"]
	if !ok {
		t.Fatal(".github/workflows/lint.yml has no `lint` job; the workflow layout changed")
	}
	if job.TimeoutMinutes != 0 && time.Duration(job.TimeoutMinutes)*time.Minute < d+10*time.Minute {
		t.Errorf("the lint job's timeout-minutes (%d) leaves no room for building golangci-lint before its %s run", job.TimeoutMinutes, d)
	}
	surfaced := false
	for _, s := range job.Steps {
		if strings.Contains(s.If, "failure()") && strings.Contains(s.Run, "::error::") {
			surfaced = true
		}
	}
	if !surfaced {
		t.Error("no step turns a lint failure into annotations; without one a failure is readable only from the signed-in job log")
	}
}
