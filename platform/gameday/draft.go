package gameday

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// G3: `adhar gameday draft --from-incident` asks the platform model (through
// agentgateway, as the person) to turn a post-mortem into a plan that would
// have caught it. The model only CHOOSES from the catalogue; everything it
// returns is checked here, and the result is a file to review — it is never
// applied, let alone run.

// DraftRequest is what the model is given.
type DraftRequest struct {
	Incident    string
	App         string
	Environment string
	Catalogue   *Catalogue
}

// DraftSystemPrompt states the contract the model must answer in.
func DraftSystemPrompt(c *Catalogue) string {
	var b strings.Builder
	b.WriteString("You draft chaos-engineering game-day plans for the Adhar platform from incident post-mortems.\n")
	b.WriteString("Choose ONLY scenarios from this list (id: hypothesis):\n")
	for _, s := range c.Scenarios {
		if s.NodeLevel {
			continue
		}
		fmt.Fprintf(&b, "- %s (%s, blast %s, target %s): %s\n", s.ID, s.Family, s.Blast, s.Target, s.Hypothesis)
	}
	b.WriteString(`Answer with ONE JSON object and nothing else:
{"objective": "<what the plan proves, one sentence>",
 "title": "<short title>",
 "stages": [{"name": "<a-z0-9- name>", "faults": [{"scenario": "<id from the list>", "why": "<which part of the incident this reproduces>"}]}]}
At most 3 stages, at most 2 faults per stage, the least disruptive stage first.`)
	return b.String()
}

// DraftUserPrompt is the incident, bounded.
func DraftUserPrompt(r DraftRequest) string {
	text := r.Incident
	if len(text) > 12000 {
		text = text[:12000] + "\n[truncated]"
	}
	return fmt.Sprintf("Application: %s\nEnvironment: %s\n\nIncident post-mortem:\n%s", r.App, r.Environment, text)
}

var draftName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,28}[a-z0-9])?$`)

// ParseDraft turns the model's answer into a GameDay object, keeping only what
// the catalogue allows. It refuses an answer with no usable fault rather than
// inventing one. Always attended, never production, always a dry run first.
func ParseDraft(answer string, r DraftRequest, name, namespace, incidentID string) (map[string]any, []string, error) {
	start, end := strings.Index(answer, "{"), strings.LastIndex(answer, "}")
	if start < 0 || end <= start {
		return nil, nil, fmt.Errorf("the model did not answer with a JSON object")
	}
	var d struct {
		Objective string `json:"objective"`
		Title     string `json:"title"`
		Stages    []struct {
			Name   string `json:"name"`
			Faults []struct {
				Scenario string `json:"scenario"`
				Why      string `json:"why"`
			} `json:"faults"`
		} `json:"stages"`
	}
	if err := json.Unmarshal([]byte(answer[start:end+1]), &d); err != nil {
		return nil, nil, fmt.Errorf("the model's answer is not the agreed JSON: %w", err)
	}
	var notes []string
	var stages []any
	for i, st := range d.Stages {
		if len(stages) == 3 {
			notes = append(notes, "dropped stages beyond the third")
			break
		}
		sname := strings.ToLower(strings.TrimSpace(st.Name))
		if !draftName.MatchString(sname) {
			sname = fmt.Sprintf("stage-%d", i+1)
		}
		var faults []any
		for _, f := range st.Faults {
			sc, ok := r.Catalogue.Scenario(f.Scenario)
			switch {
			case !ok:
				notes = append(notes, fmt.Sprintf("dropped unknown scenario %q", f.Scenario))
				continue
			case sc.NodeLevel:
				notes = append(notes, fmt.Sprintf("dropped node scenario %q (platform game days only)", f.Scenario))
				continue
			case sc.Target != "" && sc.Target != "app":
				notes = append(notes, fmt.Sprintf("scenario %q needs a %s: fill it in before applying", f.Scenario, sc.Target))
			case len(faults) == 2:
				notes = append(notes, "dropped faults beyond the second in a stage")
				continue
			}
			fault := map[string]any{"scenario": sc.ID, "app": r.App, "duration": "60s"}
			if sc.Target == "database" {
				fault["database"] = "FILL-IN"
			}
			if sc.Target == "batchjob" {
				fault["batchJob"] = "FILL-IN"
			}
			faults = append(faults, fault)
			if f.Why != "" {
				notes = append(notes, fmt.Sprintf("%s/%s: %s", sname, sc.ID, f.Why))
			}
		}
		if len(faults) == 0 {
			continue
		}
		stage := map[string]any{"name": sname, "faults": faults, "onHypothesisFailure": "stop"}
		if len(stages) > 0 {
			stage["checkpoint"] = map[string]any{"question": "Previous stage held. Continue?", "timeout": "15m"}
		}
		stages = append(stages, stage)
	}
	if len(stages) == 0 {
		return nil, notes, fmt.Errorf("the model chose no scenario from the catalogue; nothing to draft")
	}
	env := r.Environment
	if env == "" || env == "prod" {
		env = "test"
		notes = append(notes, "drafted for test: a production game day is decided by a person, not a draft")
	}
	objective := strings.TrimSpace(d.Objective)
	if len(objective) > 500 {
		objective = objective[:500]
	}
	title := strings.TrimSpace(d.Title)
	if len(title) > 80 {
		title = title[:80]
	}
	annotations := map[string]any{"adhar.io/drafted-by": "adhar-ai", "adhar.io/draft": "true"}
	if incidentID != "" {
		annotations["adhar.io/from-incident"] = incidentID
	}
	return map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1",
		"kind":       "GameDay",
		"metadata":   map[string]any{"name": name, "namespace": namespace, "annotations": annotations},
		"spec": map[string]any{"parameters": map[string]any{
			"displayName": title,
			"type":        "validate-past-outage",
			"objective":   firstNonEmpty(objective, "Reproduce "+incidentID),
			"environment": env,
			"mode":        "attended",
			"dryRun":      true,
			"steadyState": map[string]any{"holdFor": "5m", "slis": []any{map[string]any{
				"name": "availability", "app": r.App, "kind": "http-availability", "objective": ">= 99%"}}},
			"abortWhen": []any{map[string]any{"sli": "availability", "below": 95, "for": "1m"}, map[string]any{"alerts": map[string]any{"severity": "critical"}}},
			"stages":    stages,
		}},
	}, notes, nil
}
