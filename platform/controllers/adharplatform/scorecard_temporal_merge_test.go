package adharplatform

import (
	"strings"
	"testing"
	"time"
)

// The durable-workflow signals (design 0029 §11.7) are computed apart, by
// adhar-scorecards-temporal (temporal-signals.yaml), into ConfigMap
// adhar-scorecards-temporal as {byNs: {<namespace>: [signal...]}}. They reach
// a scorecard only if the main scorer reads that ConfigMap, hands it to score.jq
// and appends the application's environment namespace's entry to its signals —
// until 2026-12-10 none of the three happened, so the signals were computed
// every run and shown nowhere. A namespace with no entry gets NOTHING added:
// "null when the project uses no Temporal, never 0".
func TestTheScorerAppendsTheDurableWorkflowSignals(t *testing.T) {
	script := scorerScript(t)
	sh := script["score.sh"]
	if !strings.Contains(sh, "get configmap adhar-scorecards-temporal") || !strings.Contains(sh, `{.data.temporal\.json}`) {
		t.Error("score.sh does not read ConfigMap adhar-scorecards-temporal's temporal.json")
	}
	if !strings.Contains(sh, `--slurpfile temporalf "$WORKDIR/temporal.json"`) {
		t.Error("score.sh does not hand temporal.json to score.jq as temporalf")
	}
	if !strings.Contains(sh, `|| echo '{}' >"$WORKDIR/temporal.json"`) {
		t.Error("score.sh does not fall back to {} when the ConfigMap is absent or not an object: --slurpfile of an empty file fails the whole run")
	}

	now := time.Now().Unix()
	files := scorerInputs(batchApps, `{}`, `{}`)
	files["temporalf"] = `{"generatedAt":"now","prometheus":true,"byNs":{"prod":[` +
		`{"name":"durable_failure_ratio","category":"reliability","applicable":true,"score":0,"detail":"12% of closed runs failed"},` +
		`{"name":"durable_replay_tested","category":"operations","applicable":true,"score":1}]}}`
	by := gradeScorerInputs(t, script, files, now, nil)

	// shop runs in prod: it gets prod's durable signals, exactly as computed.
	if s := signalOf(by["shop"], "durable_failure_ratio"); s == nil || !s.Applicable || s.Score != 0 || s.Detail != "12% of closed runs failed" {
		t.Errorf("shop (prod) should carry prod's durable_failure_ratio as computed; got %+v", s)
	}
	if s := signalOf(by["shop"], "durable_replay_tested"); s == nil || s.Score != 1 {
		t.Errorf("shop (prod) should carry prod's durable_replay_tested; got %+v", s)
	}
	// reports runs only in test, which has no entry: nothing is added.
	for _, n := range []string{"durable_failure_ratio", "durable_replay_tested"} {
		if s := signalOf(by["reports"], n); s != nil {
			t.Errorf("reports (test, no Temporal) carries %s %+v; a namespace with no entry adds nothing", n, s)
		}
	}

	// No temporalf at all (an older score.sh, a fixture): no durable signals, no error.
	by = gradeScorerInputs(t, script, scorerInputs(batchApps, `{}`, `{}`), now, nil)
	if s := signalOf(by["shop"], "durable_failure_ratio"); s != nil {
		t.Errorf("without temporal.json shop still carries %+v", s)
	}
}
