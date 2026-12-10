package adharplatform

import (
	"regexp"
	"strings"
	"testing"
)

// The per-template service-level alerts (design 0026 W5) are a TEAM's alerts:
// they are routed by the template's namespace, so every series they read must
// be a namespaced template's (cluster_scope="false") and never a platform
// template in adhar-system, which the engine alerts already own. They read only
// the two template series Argo Workflows v4.1.6 exports
// (argo_workflows_workflowtemplate_triggered_total and the
// argo_workflows_workflowtemplate_runtime histogram); a misspelt series reads
// as a template that never fails. And "failing" needs a floor on the run count,
// or one failed run of a template that runs once a day pages its team.
func TestTemplateServiceLevelAlertsReadOnlyTeamTemplates(t *testing.T) {
	var group map[string]any
	for _, d := range argoDocs(t, "manifests/platform/rules.yaml") {
		if d["kind"] != "PrometheusRule" {
			continue
		}
		for _, g := range asList(dig(d, "spec", "groups")) {
			gm, _ := g.(map[string]any)
			if gm["name"] == "adhar.delivery.argo-workflows.templates" {
				group = gm
			}
		}
	}
	if group == nil {
		t.Fatal("rules.yaml has no group adhar.delivery.argo-workflows.templates")
	}

	series := regexp.MustCompile(`(argo_workflows_[a-z_]+|adhar:[a-z_:0-9]+)\{([^}]*)\}`)
	exported := map[string]bool{
		"argo_workflows_workflowtemplate_triggered_total": true,
		"argo_workflows_workflowtemplate_runtime_bucket":  true,
	}
	recorded := map[string]bool{}
	alerts := map[string]string{}
	for _, r := range asList(group["rules"]) {
		rm, _ := r.(map[string]any)
		expr, _ := rm["expr"].(string)
		name, _ := rm["record"].(string)
		if a, ok := rm["alert"].(string); ok {
			name = a
			alerts[a] = expr
		} else {
			recorded[name] = true
		}
		matches := series.FindAllStringSubmatch(expr, -1)
		if len(matches) == 0 {
			t.Errorf("%s reads no selector-qualified series: %q", name, expr)
		}
		for _, m := range matches {
			metric, sel := m[1], m[2]
			switch {
			case strings.HasPrefix(metric, "argo_workflows_"):
				if !exported[metric] {
					t.Errorf("%s reads %s, which Argo Workflows v4.1.6 does not export for templates", name, metric)
				}
				if !strings.Contains(sel, `cluster_scope="false"`) {
					t.Errorf("%s reads %s without cluster_scope=\"false\": ClusterWorkflowTemplates are the platform's", name, metric)
				}
			case !recorded[metric]:
				t.Errorf("%s reads %s, which no earlier rule in the group records", name, metric)
			}
			if rm["alert"] != nil && !strings.Contains(sel, `namespace!="adhar-system"`) {
				t.Errorf("alert %s reads %s{%s} without namespace!=\"adhar-system\": platform templates would page the teams' route", name, metric, sel)
			}
		}
	}

	for _, want := range []string{"ArgoWorkflowTemplateFailing", "ArgoWorkflowTemplateSlow"} {
		if _, ok := alerts[want]; !ok {
			t.Errorf("the template group has no alert %s", want)
		}
	}
	if !regexp.MustCompile(`and\s+sum by \(namespace, name\) \(adhar:workflowtemplate_runs:increase1h\{[^}]*\}\)\s*>=\s*3`).MatchString(alerts["ArgoWorkflowTemplateFailing"]) {
		t.Errorf("ArgoWorkflowTemplateFailing has no floor of three runs: %q", alerts["ArgoWorkflowTemplateFailing"])
	}
}
