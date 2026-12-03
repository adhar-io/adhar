package adharplatform

import (
	"encoding/json"
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

// Kyverno 1.20's CEL yaml.parse refuses inputs over ~4,882 bytes (a compiled-in
// cost limit with no flag), and a BatchJob's run template is 5–12 KB. The
// run-integrity policies (failurePolicy: Fail) therefore read the run
// ConfigMap's template.json, which json.unmarshal reads up to 78,125 bytes;
// with only template.yaml composed, every manual run would be refused. The
// composition must carry template.json, and it must be the SAME template.
func TestTheRunTemplateIsComposedAsJSONForKyverno(t *testing.T) {
	cm := bjMustResource(t, bjMustRender(t, bjXR(t, "xr-scheduled.yaml"), bjCluster(t), nil), "run-template")
	raw, _ := dig(cm, "data", "template.json").(string)
	if raw == "" {
		t.Fatal("ConfigMap <job>-run has no template.json; on Kyverno 1.20 the fail-closed run-integrity policy cannot read a 5–12 KB template.yaml and refuses every manual run")
	}
	var fromJSON, fromYAML map[string]any
	if err := json.Unmarshal([]byte(raw), &fromJSON); err != nil {
		t.Fatalf("template.json is not JSON: %v", err)
	}
	if err := yaml.Unmarshal([]byte(dig(cm, "data", "template.yaml").(string)), &fromYAML); err != nil {
		t.Fatalf("template.yaml does not parse: %v", err)
	}
	if !reflect.DeepEqual(fromJSON, fromYAML) {
		t.Error("template.json and template.yaml describe different run templates; Kyverno would check a run against one and people read the other")
	}
	if len(dig(cm, "data", "template.yaml").(string)) <= 4882 {
		t.Logf("note: this fixture's template.yaml is %d bytes, under the 1.20 yaml.parse cap; real templates are 5-12 KB", len(dig(cm, "data", "template.yaml").(string)))
	}
}
