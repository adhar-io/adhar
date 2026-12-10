package adharplatform

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A CronWorkflow step that calls a WorkflowTemplate through templateRef must
// pass every input the called template declares without a value or default:
// the WorkflowTemplate's own spec.arguments never reach a templateRef call.
// harbor-garbage-collect-weekly failed every run with "untagged-retention-hours
// was not supplied" until the W0 live acceptance ran it (EKS, 2026-12-10).
func TestEveryCronStepSuppliesItsTemplatesInputs(t *testing.T) {
	const path = "../../stack/packages/application/argo-workflows/manifests/platform-tasks/platform-tasks.yaml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type param struct {
		Name    string  `json:"name"`
		Value   *string `json:"value"`
		Default *string `json:"default"`
	}
	type call struct {
		Name        string `json:"name"`
		TemplateRef *struct {
			Name     string `json:"name"`
			Template string `json:"template"`
		} `json:"templateRef"`
		Arguments struct {
			Parameters []param `json:"parameters"`
		} `json:"arguments"`
	}
	type tmpl struct {
		Name   string `json:"name"`
		Inputs struct {
			Parameters []param `json:"parameters"`
		} `json:"inputs"`
		Steps [][]call `json:"steps"`
		DAG   *struct {
			Tasks []call `json:"tasks"`
		} `json:"dag"`
	}
	type doc struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Templates    []tmpl `json:"templates"`
			WorkflowSpec struct {
				Templates []tmpl `json:"templates"`
			} `json:"workflowSpec"`
		} `json:"spec"`
	}
	required := map[string][]string{} // "wft/template" → inputs with no value
	var crons []doc
	for _, part := range strings.Split(string(raw), "\n---") {
		var d doc
		if err := yaml.Unmarshal([]byte(part), &d); err != nil || d.Kind == "" {
			continue
		}
		switch d.Kind {
		case "WorkflowTemplate", "ClusterWorkflowTemplate":
			for _, tp := range d.Spec.Templates {
				for _, p := range tp.Inputs.Parameters {
					if p.Value == nil && p.Default == nil {
						required[d.Metadata.Name+"/"+tp.Name] = append(required[d.Metadata.Name+"/"+tp.Name], p.Name)
					}
				}
			}
		case "CronWorkflow":
			crons = append(crons, d)
		}
	}
	checked := 0
	for _, c := range crons {
		for _, tp := range c.Spec.WorkflowSpec.Templates {
			var calls []call
			for _, group := range tp.Steps {
				calls = append(calls, group...)
			}
			if tp.DAG != nil {
				calls = append(calls, tp.DAG.Tasks...)
			}
			for _, cl := range calls {
				if cl.TemplateRef == nil {
					continue
				}
				checked++
				given := map[string]bool{}
				for _, a := range cl.Arguments.Parameters {
					given[a.Name] = true
				}
				for _, need := range required[cl.TemplateRef.Name+"/"+cl.TemplateRef.Template] {
					if !given[need] {
						t.Errorf("CronWorkflow %s step %s calls %s/%s without its input %q: every scheduled run fails \"not supplied\"",
							c.Metadata.Name, cl.Name, cl.TemplateRef.Name, cl.TemplateRef.Template, need)
					}
				}
			}
		}
	}
	if len(crons) < 5 || checked < 5 {
		t.Fatalf("checked %d templateRef steps in %d CronWorkflows; the manifest's shape changed", checked, len(crons))
	}
}
