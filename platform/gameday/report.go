package gameday

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Run verdicts (design 0026 §8.7).
const (
	VerdictPassed  = "Passed"
	VerdictFailed  = "Failed"
	VerdictAborted = "Aborted"
	VerdictError   = "Error"
)

// HistoryLength is how many runs gameday-results-<plan> keeps.
const HistoryLength = 10

// MaxReportBytes bounds the report (an Argo output parameter and a ConfigMap value).
const MaxReportBytes = 64 << 10

// Report is one run's report: the `collect` step's output, one entry of
// gameday-results-<plan> history.json, and the data of
// io.adhar.resilience.report.finalized. The console and the scorer read it;
// docs/GAMEDAYS.md#the-report is its contract.
type Report struct {
	Run          string          `json:"run"`
	Plan         string          `json:"plan"`
	Project      string          `json:"project"`
	Organisation string          `json:"organisation,omitempty"`
	Team         string          `json:"team,omitempty"`
	Environment  string          `json:"environment"`
	Namespace    string          `json:"namespace"`
	Program      string          `json:"program,omitempty"`
	Generation   int64           `json:"generation"`
	DryRun       bool            `json:"dryRun,omitempty"`
	Verdict      string          `json:"verdict"`
	Score        int             `json:"score"`
	ScoreParts   []ScorePart     `json:"scoreParts"`
	StartedAt    string          `json:"startedAt"`
	FinishedAt   string          `json:"finishedAt"`
	Reason       string          `json:"reason,omitempty"`
	Parent       string          `json:"parent,omitempty"`
	Stages       []StageReport   `json:"stages"`
	Faults       []FaultReport   `json:"faults"`
	Checkpoints  []CheckpointLog `json:"checkpoints,omitempty"`
	Leftovers    []string        `json:"leftovers,omitempty"`
}

type StageReport struct {
	Name            string `json:"name"`
	Verdict         string `json:"verdict"` // Pass, Fail, Skipped
	RecoverySeconds int    `json:"recoverySeconds"`
}

type FaultReport struct {
	Stage           string `json:"stage"`
	Index           int    `json:"index"`
	Scenario        string `json:"scenario"`
	Fault           string `json:"fault"`
	App             string `json:"app"`
	Blast           string `json:"blast"`
	Engine          string `json:"engine"`
	Verdict         string `json:"verdict"` // Pass, Fail, Error, Skipped
	ProbeSuccess    string `json:"probeSuccess"`
	RecoverySeconds int    `json:"recoverySeconds"`
	RecoveryWithin  int    `json:"recoveryWithin,omitempty"`
	StartedAt       string `json:"startedAt,omitempty"`
	EndedAt         string `json:"endedAt,omitempty"`
}

type CheckpointLog struct {
	Stage    string `json:"stage"`
	Decision string `json:"decision"`
	Approver string `json:"approver,omitempty"`
	Note     string `json:"note,omitempty"`
}

// ScorePart is one explained part of the score; Weight 0 = not applicable.
type ScorePart struct {
	Name    string  `json:"name"`
	Weight  int     `json:"weight"`
	Value   float64 `json:"value"`
	Applies bool    `json:"applies"`
	Why     string  `json:"why"`
}

// Detection is what the collect step measured about alerts.
type Detection struct {
	Expected, Fired    int
	UnexpectedCritical int
}

// RunVerdict aggregates the faults: an abort wins, then an infrastructure error
// with no broken hypothesis, then a broken hypothesis.
func RunVerdict(faults []FaultReport, aborted bool) string {
	if aborted {
		return VerdictAborted
	}
	ran, failed, errored := 0, false, false
	for _, f := range faults {
		switch f.Verdict {
		case "Pass":
			ran++
		case "Fail":
			ran++
			failed = true
		case "Error":
			errored = true
		}
	}
	switch {
	case failed:
		return VerdictFailed
	case errored || ran == 0:
		return VerdictError
	}
	return VerdictPassed
}

var blastWeight = map[string]float64{"low": 1, "medium": 2, "high": 3}

// Score computes the automatic parts of §8.7 (Hypotheses 40, Detection 20,
// Recovery 20, SLO impact 10); Process (10) is the console's at finalize and
// does not apply here. Weights of parts that do not apply are re-normalised.
func Score(faults []FaultReport, det *Detection, sloBudgetRatio *float64) (int, []ScorePart) {
	var parts []ScorePart
	var num, den float64
	for _, f := range faults {
		if f.Verdict != "Pass" && f.Verdict != "Fail" {
			continue
		}
		w := blastWeight[f.Blast]
		if w == 0 {
			w = 1
		}
		den += w
		if f.Verdict == "Pass" {
			num += w
		}
	}
	h := ScorePart{Name: "hypotheses", Weight: 40, Applies: den > 0, Why: "blast-weighted share of hypotheses that held"}
	if den > 0 {
		h.Value = num / den
	}
	parts = append(parts, h)

	d := ScorePart{Name: "detection", Weight: 20, Why: "expected alerts fired in their window, -0.1 per unexpected critical page"}
	if det != nil && det.Expected > 0 {
		d.Applies = true
		d.Value = math.Max(0, float64(det.Fired)/float64(det.Expected)-0.1*float64(det.UnexpectedCritical))
	}
	parts = append(parts, d)

	r := ScorePart{Name: "recovery", Weight: 20, Why: "share of faults recovered within their objective"}
	var within, judged float64
	for _, f := range faults {
		if f.RecoveryWithin <= 0 || f.RecoverySeconds < 0 || f.Verdict == "Skipped" || f.Verdict == "Error" {
			continue
		}
		judged++
		if f.RecoverySeconds <= f.RecoveryWithin {
			within++
		}
	}
	if judged > 0 {
		r.Applies, r.Value = true, within/judged
	}
	parts = append(parts, r)

	s := ScorePart{Name: "slo-impact", Weight: 10, Why: "1 when the error budget consumed is within the allowance, linear to 0 at twice it"}
	if sloBudgetRatio != nil {
		s.Applies = true
		s.Value = math.Max(0, math.Min(1, 2-*sloBudgetRatio))
	}
	parts = append(parts, s)
	parts = append(parts, ScorePart{Name: "process", Weight: 10, Why: "decided by the console at finalize"})

	var total, weights float64
	for _, p := range parts {
		if p.Applies {
			total += float64(p.Weight) * p.Value
			weights += float64(p.Weight)
		}
	}
	if weights == 0 {
		return 0, parts
	}
	return int(math.Round(100 * total / weights)), parts
}

// ResultsConfigMapName is the plan's evidence ConfigMap in the environment namespace.
func ResultsConfigMapName(plan string) string {
	name := "gameday-results-" + plan
	if len(name) > 253 {
		name = name[:253]
	}
	return name
}

// MergeHistory appends a report to history.json (newest last), keeping the
// last HistoryLength runs and replacing an earlier entry of the same run (a
// retried collect must not count a run twice).
func MergeHistory(existing string, r Report) (string, error) {
	var hist []Report
	if existing != "" {
		if err := json.Unmarshal([]byte(existing), &hist); err != nil {
			hist = nil // an unreadable history is replaced, not appended to
		}
	}
	out := hist[:0]
	for _, h := range hist {
		if h.Run != r.Run {
			out = append(out, h)
		}
	}
	out = append(out, r)
	sort.SliceStable(out, func(i, j int) bool { return out[i].FinishedAt < out[j].FinishedAt })
	if len(out) > HistoryLength {
		out = out[len(out)-HistoryLength:]
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// ResultsConfigMap is gameday-results-<plan>: history.json and latest.json,
// labelled for the scorer (adhar.io/gameday-results "true").
func ResultsConfigMap(s *Snapshot, existing *corev1.ConfigMap, r Report) (*corev1.ConfigMap, error) {
	prev := ""
	if existing != nil {
		prev = existing.Data["history.json"]
	}
	hist, err := MergeHistory(prev, r)
	if err != nil {
		return nil, err
	}
	latest, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      ResultsConfigMapName(s.Plan),
			Namespace: s.EnvironmentNamespace,
			Labels: map[string]string{
				LabelResults: "true", LabelPlan: s.Plan, LabelProject: s.Project,
				LabelEnvironment: s.Environment, LabelManagedBy: ManagedBy,
			},
			Annotations: map[string]string{"adhar.io/gameday-namespace": s.Namespace},
		},
		Data: map[string]string{"history.json": hist, "latest.json": string(latest)},
	}
	if existing != nil {
		cm.ResourceVersion = existing.ResourceVersion
	}
	return cm, nil
}

// Trim keeps a report under MaxReportBytes by dropping detail, never the verdict.
func (r Report) Trim() Report {
	b, _ := json.Marshal(r)
	if len(b) <= MaxReportBytes {
		return r
	}
	r.Checkpoints = nil
	for i := range r.Faults {
		r.Faults[i].StartedAt, r.Faults[i].EndedAt = "", ""
	}
	b, _ = json.Marshal(r)
	if len(b) > MaxReportBytes {
		r.Reason = fmt.Sprintf("%s (report trimmed: %d faults)", r.Reason, len(r.Faults))
		r.Faults = r.Faults[:0]
	}
	return r
}

// Timestamp formats t for a report.
func Timestamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
