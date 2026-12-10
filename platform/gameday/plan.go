// Package gameday is the code behind the game-day step library
// (ClusterWorkflowTemplate adhar-gameday-steps) and `adhar gameday`
// (docs/design/0026 §8, docs/GAMEDAYS.md).
//
// A GameDay plan is validated and rendered by the Crossplane composition
// compositions/gameday/argo.yaml; every run of it carries an immutable SNAPSHOT
// of the plan (the workflow parameter `plan`), and every step here reads that
// snapshot, never the live GameDay, so a plan edited mid-run cannot change the
// run. The snapshot's shape is the composition's: Snapshot mirrors it field for
// field (TestSnapshotMatchesTheComposition holds the two together).
package gameday

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Snapshot is the plan as one run sees it.
type Snapshot struct {
	Plan                 string              `json:"plan"`
	Namespace            string              `json:"namespace"`
	Generation           int64               `json:"generation"`
	Project              string              `json:"project"`
	Organisation         string              `json:"organisation"`
	Team                 string              `json:"team"`
	Environment          string              `json:"environment"`
	EnvironmentNamespace string              `json:"environmentNamespace"`
	Tier                 string              `json:"tier"`
	Parameters           Parameters          `json:"parameters"`
	Scenarios            map[string]Scenario `json:"scenarios"`
	Targets              []Target            `json:"targets"`
}

// Parameters is GameDay.spec.parameters (xrd/gameday.xrd.yaml).
type Parameters struct {
	DisplayName  string           `json:"displayName,omitempty"`
	Type         string           `json:"type,omitempty"`
	Objective    string           `json:"objective,omitempty"`
	Environment  string           `json:"environment,omitempty"`
	Mode         string           `json:"mode,omitempty"`
	DryRun       bool             `json:"dryRun,omitempty"`
	Program      string           `json:"program,omitempty"`
	FromTemplate string           `json:"fromTemplate,omitempty"`
	Participants []Participant    `json:"participants,omitempty"`
	Comms        *Comms           `json:"comms,omitempty"`
	Schedule     *Schedule        `json:"schedule,omitempty"`
	SteadyState  SteadyState      `json:"steadyState,omitempty"`
	AbortWhen    []AbortCondition `json:"abortWhen,omitempty"`
	Load         []Load           `json:"load,omitempty"`
	Stages       []Stage          `json:"stages"`
	Recovery     Recovery         `json:"recovery,omitempty"`
	Runbooks     []string         `json:"runbooks,omitempty"`
	Dashboards   []string         `json:"dashboards,omitempty"`
	ActionItems  *ActionItems     `json:"actionItems,omitempty"`
}

type Participant struct {
	Role    string `json:"role"`
	User    string `json:"user,omitempty"`
	Group   string `json:"group,omitempty"`
	Briefed *bool  `json:"briefed,omitempty"`
}

type Comms struct {
	Channels      []string `json:"channels,omitempty"`
	Announce      []string `json:"announce,omitempty"`
	SilencePaging bool     `json:"silencePaging,omitempty"`
}

type Schedule struct {
	At       string   `json:"at,omitempty"`
	Window   string   `json:"window,omitempty"`
	Cron     []string `json:"cron,omitempty"`
	Timezone string   `json:"timezone,omitempty"`
}

type SteadyState struct {
	HoldFor string `json:"holdFor,omitempty"`
	SLIs    []SLI  `json:"slis,omitempty"`
}

// SLI is one steady-state indicator. Kind decides the query (Query below).
type SLI struct {
	Name      string `json:"name"`
	App       string `json:"app,omitempty"`
	Kind      string `json:"kind"`
	Query     string `json:"query,omitempty"`
	Objective string `json:"objective"`
}

type AbortCondition struct {
	SLI    string   `json:"sli,omitempty"`
	Below  *float64 `json:"below,omitempty"`
	Above  *float64 `json:"above,omitempty"`
	For    string   `json:"for,omitempty"`
	Alerts *struct {
		Severity string `json:"severity,omitempty"`
	} `json:"alerts,omitempty"`
	CheckpointTimeout   string `json:"checkpointTimeout,omitempty"`
	ErrorBudgetConsumed string `json:"errorBudgetConsumed,omitempty"`
	Deploy              bool   `json:"deploy,omitempty"`
}

type Load struct {
	App  string `json:"app"`
	Via  string `json:"via,omitempty"`
	Test string `json:"test,omitempty"`
	Rate string `json:"rate"`
	Path string `json:"path,omitempty"`
}

type Stage struct {
	Name                string      `json:"name"`
	Checkpoint          *Checkpoint `json:"checkpoint,omitempty"`
	OnHypothesisFailure string      `json:"onHypothesisFailure,omitempty"`
	Faults              []Fault     `json:"faults"`
	Expect              *struct {
		Alerts []ExpectedAlert `json:"alerts,omitempty"`
	} `json:"expect,omitempty"`
}

type ExpectedAlert struct {
	Name   string `json:"name,omitempty"`
	Within string `json:"within,omitempty"`
}

type Checkpoint struct {
	Question string `json:"question,omitempty"`
	Timeout  string `json:"timeout,omitempty"`
}

// Fault is one fault of a stage: a catalogue scenario aimed at an application
// (or, for the G3 scenarios, at a Database or a BatchJob of the environment).
type Fault struct {
	Scenario string            `json:"scenario"`
	App      string            `json:"app"`
	Database string            `json:"database,omitempty"`
	BatchJob string            `json:"batchJob,omitempty"`
	Mode     string            `json:"mode,omitempty"`
	Percent  int               `json:"percent,omitempty"`
	Duration string            `json:"duration,omitempty"`
	Params   map[string]string `json:"params,omitempty"`
	Probe    *struct {
		Path   string `json:"path,omitempty"`
		Status int    `json:"status,omitempty"`
	} `json:"probe,omitempty"`
	Expect *struct {
		RecoveryWithin string `json:"recoveryWithin,omitempty"`
	} `json:"expect,omitempty"`
}

type Recovery struct {
	Between        string `json:"between,omitempty"`
	SteadyStateFor string `json:"steadyStateFor,omitempty"`
}

type ActionItems struct {
	Tracker string `json:"tracker,omitempty"`
	Repo    string `json:"repo,omitempty"`
}

// Target is one fault's resolved target, as the composition publishes it in
// status.targets and the snapshot.
type Target struct {
	Stage     string `json:"stage"`
	Index     int    `json:"index"`
	Scenario  string `json:"scenario"`
	Fault     string `json:"fault"`
	App       string `json:"app"`
	Namespace string `json:"namespace"`
	Selector  string `json:"selector"`
	Kind      string `json:"kind"`
	Blast     string `json:"blast"`
	Database  string `json:"database,omitempty"`
	BatchJob  string `json:"batchJob,omitempty"`
}

// ParseSnapshot decodes the `plan` workflow parameter and checks what every
// step relies on: a target namespace and at least one stage.
func ParseSnapshot(raw string) (*Snapshot, error) {
	var s Snapshot
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, fmt.Errorf("the plan snapshot is not valid JSON: %w", err)
	}
	if s.Plan == "" || s.EnvironmentNamespace == "" {
		return nil, fmt.Errorf("the plan snapshot names no plan or no environment namespace; was the run started from the plan's WorkflowTemplate?")
	}
	if len(s.Parameters.Stages) == 0 {
		return nil, fmt.Errorf("plan %s has no stages", s.Plan)
	}
	return &s, nil
}

// Attended reports whether a person runs the game day.
func (s *Snapshot) Attended() bool { return s.Parameters.Mode == "" || s.Parameters.Mode == "attended" }

// Production reports whether the plan aims at a production tier.
func (s *Snapshot) Production() bool {
	return s.Environment == "prod" || s.Tier == "prod" || s.Tier == "production"
}

// FaultAt returns stage i's fault k and its resolved target.
func (s *Snapshot) FaultAt(stage, index int) (Fault, Target, Scenario, error) {
	if stage < 0 || stage >= len(s.Parameters.Stages) {
		return Fault{}, Target{}, Scenario{}, fmt.Errorf("plan %s has no stage %d", s.Plan, stage)
	}
	st := s.Parameters.Stages[stage]
	if index < 0 || index >= len(st.Faults) {
		return Fault{}, Target{}, Scenario{}, fmt.Errorf("stage %s has no fault %d", st.Name, index)
	}
	f := st.Faults[index]
	sc, ok := s.Scenarios[f.Scenario]
	if !ok {
		return Fault{}, Target{}, Scenario{}, fmt.Errorf("scenario %s is not in the run's snapshot", f.Scenario)
	}
	for _, t := range s.Targets {
		if t.Stage == st.Name && t.Index == index {
			if t.Namespace != s.EnvironmentNamespace {
				// The composition never renders this; refuse rather than trust it.
				return Fault{}, Target{}, Scenario{}, fmt.Errorf("target %s/%d is in %s, not the plan's environment %s", st.Name, index, t.Namespace, s.EnvironmentNamespace)
			}
			return f, t, sc, nil
		}
	}
	return Fault{}, Target{}, Scenario{}, fmt.Errorf("stage %s fault %d has no resolved target", st.Name, index)
}

// Duration parses the plan's durations ("60s", "5m", "1h30m"); empty is def.
func Duration(s string, def time.Duration) time.Duration {
	if strings.TrimSpace(s) == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return def
	}
	return d
}

// AffectedPercent is PODS_AFFECTED_PERC for a fault's mode: Litmus reads 0 as
// "one pod".
func (f Fault) AffectedPercent() string {
	switch f.Mode {
	case "all":
		return "100"
	case "percent":
		if f.Percent > 0 {
			return fmt.Sprint(f.Percent)
		}
	}
	return "0"
}
