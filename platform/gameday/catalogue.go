package gameday

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The ConfigMaps the steps read, all in the platform namespace and readable by
// a project's adhar-gameday identity through Role adhar-gameday-engines.
const (
	PlatformNamespace   = "adhar-system"
	CatalogueConfigMap  = "adhar-gameday-catalogue"
	SettingsConfigMap   = "adhar-chaos-settings"
	ChaosLockLease      = "adhar-chaos-lock"
	ChaosRunnerIdentity = "k8s-chaos-admin"
	DefaultPrometheus   = "http://prometheus-kube-prometheus-prometheus.adhar-system.svc.cluster.local:9090"
)

// Labels every game-day object carries. adhar.io/chaos-gameday is the one the
// scorer and Kyverno read; Litmus copies an engine's labels to its ChaosResult.
const (
	LabelGameDay     = "adhar.io/chaos-gameday"
	LabelRun         = "adhar.io/gameday-run"
	LabelPlan        = "adhar.io/gameday-plan"
	LabelStage       = "adhar.io/gameday-stage"
	LabelProgram     = "adhar.io/gameday-program"
	LabelResults     = "adhar.io/gameday-results"
	LabelParent      = "adhar.io/parent-workflow"
	LabelProject     = "adhar.io/project"
	LabelEnvironment = "adhar.io/environment"
	LabelApplication = "adhar.io/application"
	LabelManagedBy   = "app.kubernetes.io/managed-by"
	ManagedBy        = "adhar-gameday"
	AnnotationAbort  = "adhar.io/abort-reason"
)

// Catalogue is ConfigMap adhar-gameday-catalogue's catalogue.json.
type Catalogue struct {
	Version   int        `json:"version"`
	Scenarios []Scenario `json:"scenarios"`
	Faults    []FaultDef `json:"faults"`
}

// Scenario is a vetted experiment: one installed fault, a hypothesis and the
// variables it runs with.
type Scenario struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	Family      string            `json:"family"`
	Fault       string            `json:"fault"`
	Blast       string            `json:"blast"`
	Hypothesis  string            `json:"hypothesis"`
	Rationale   string            `json:"rationale,omitempty"`
	Seconds     int               `json:"seconds"`
	Env         map[string]string `json:"env"`
	Target      string            `json:"target"`
	NodeLevel   bool              `json:"nodeLevel"`
	MinReplicas int               `json:"minReplicas"`
	Probe       string            `json:"probe"`
}

// FaultDef explains one installed ChaosExperiment and the knobs a plan may set.
type FaultDef struct {
	ID     string `json:"id"`
	Family string `json:"family"`
	Label  string `json:"label"`
	Blast  string `json:"blast"`
	Blurb  string `json:"blurb"`
	Node   bool   `json:"node"`
	Knobs  []Knob `json:"knobs"`
}

type Knob struct {
	Env     string `json:"env"`
	Label   string `json:"label"`
	Default string `json:"default"`
	Hint    string `json:"hint,omitempty"`
}

// PlanTemplate is one entry of planTemplates.json (G3): partial GameDay
// parameters with $APP / $DATABASE / $BATCHJOB placeholders.
type PlanTemplate struct {
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	Type        string          `json:"type"`
	Description string          `json:"description"`
	Needs       []string        `json:"needs"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ParseCatalogue reads the ConfigMap's data.
func ParseCatalogue(data map[string]string) (*Catalogue, error) {
	raw, ok := data["catalogue.json"]
	if !ok {
		return nil, fmt.Errorf("ConfigMap %s/%s has no catalogue.json", PlatformNamespace, CatalogueConfigMap)
	}
	var c Catalogue
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("catalogue.json: %w", err)
	}
	return &c, nil
}

// Scenario returns a scenario by id.
func (c *Catalogue) Scenario(id string) (Scenario, bool) {
	for _, s := range c.Scenarios {
		if s.ID == id {
			return s, true
		}
	}
	return Scenario{}, false
}

// Fault returns a fault definition by id.
func (c *Catalogue) Fault(id string) (FaultDef, bool) {
	for _, f := range c.Faults {
		if f.ID == id {
			return f, true
		}
	}
	return FaultDef{}, false
}

// ParsePlanTemplates reads planTemplates.json.
func ParsePlanTemplates(data map[string]string) ([]PlanTemplate, error) {
	raw, ok := data["planTemplates.json"]
	if !ok {
		return nil, fmt.Errorf("ConfigMap %s/%s has no planTemplates.json", PlatformNamespace, CatalogueConfigMap)
	}
	var doc struct {
		Templates []PlanTemplate `json:"templates"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("planTemplates.json: %w", err)
	}
	return doc.Templates, nil
}

// Instantiate fills a plan template's placeholders. Every name it `needs` must
// be given; values are DNS labels (the XRD's patterns), so a substitution
// cannot inject JSON.
func (t PlanTemplate) Instantiate(environment string, values map[string]string) (map[string]any, error) {
	s := string(t.Parameters)
	for _, need := range t.Needs {
		v := values[need]
		if v == "" {
			return nil, fmt.Errorf("template %s needs --%s", t.ID, strings.ToLower(need))
		}
		if !dnsLabel(v) {
			return nil, fmt.Errorf("%s %q is not a DNS label", need, v)
		}
		s = strings.ReplaceAll(s, "$"+strings.ToUpper(need), v)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return nil, err
	}
	p["environment"] = environment
	p["fromTemplate"] = t.ID
	if t.Type != "" {
		p["type"] = t.Type
	}
	return p, nil
}

func dnsLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// Settings is ConfigMap adhar-chaos-settings. A missing or unreadable
// ConfigMap reads as the lever ENGAGED (fail closed), for every reader.
type Settings struct {
	Found                   bool
	SafetyLever             string
	Reason, By, At          string
	AllowProductionGameDays bool
	MaxRunMinutes           int
	MaxConcurrentGameDays   int
	Blackouts               []Blackout
}

// Blackout is a window in which no game day may start (blackouts: JSON list).
type Blackout struct {
	Start  string `json:"start"`
	End    string `json:"end"`
	Reason string `json:"reason,omitempty"`
	// Environments limits it; empty is every environment.
	Environments []string `json:"environments,omitempty"`
}

// ParseSettings reads the ConfigMap's data; found=false is "missing".
func ParseSettings(data map[string]string, found bool) Settings {
	s := Settings{Found: found, SafetyLever: "engaged", MaxRunMinutes: 240, MaxConcurrentGameDays: 3}
	if !found {
		s.Reason = "adhar-chaos-settings is missing, which reads as engaged"
		return s
	}
	s.SafetyLever = strings.TrimSpace(data["safetyLever"])
	s.Reason, s.By, s.At = data["reason"], data["by"], data["at"]
	s.AllowProductionGameDays = data["allowProductionGameDays"] == "true"
	if n := atoiOr(data["maxRunMinutes"], 240); n > 0 {
		s.MaxRunMinutes = n
	}
	if n := atoiOr(data["maxConcurrentGameDays"], 3); n > 0 {
		s.MaxConcurrentGameDays = n
	}
	if b := strings.TrimSpace(data["blackouts"]); b != "" {
		if err := json.Unmarshal([]byte(b), &s.Blackouts); err != nil {
			// An unreadable blackout list is treated as a blackout: fail closed.
			s.Blackouts = []Blackout{{Start: "0001-01-01T00:00:00Z", End: "9999-12-31T23:59:59Z", Reason: "blackouts is not valid JSON"}}
		}
	}
	return s
}

// Engaged reports whether the safety lever stops game days.
func (s Settings) Engaged() bool { return s.SafetyLever != "released" }

// InBlackout reports the blackout covering now for an environment, if any.
func (s Settings) InBlackout(now time.Time, environment string) (bool, string) {
	for _, b := range s.Blackouts {
		start, err1 := time.Parse(time.RFC3339, b.Start)
		end, err2 := time.Parse(time.RFC3339, b.End)
		if err1 != nil || err2 != nil {
			return true, fmt.Sprintf("blackout %q has an unreadable window", b.Reason)
		}
		if len(b.Environments) > 0 && !contains(b.Environments, environment) {
			continue
		}
		if !now.Before(start) && now.Before(end) {
			return true, fmt.Sprintf("blackout until %s: %s", b.End, b.Reason)
		}
	}
	return false, ""
}

func atoiOr(s string, def int) int {
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &n); err != nil {
		return def
	}
	return n
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
