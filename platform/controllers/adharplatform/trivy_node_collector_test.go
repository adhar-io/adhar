package adharplatform

import (
	"encoding/json"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"adhar-io/adhar/globals"
)

// TestTrivyNodeCollectorToleratesEveryNodePool: trivy-operator runs one
// node-collector Job per node (CIS/NSA node benchmark), pinned by
// kubernetes.io/hostname. A node whose taint the Job does not tolerate never
// gets assessed, and the Job sits Pending until the operator times it out and
// creates another — forever. That was the control plane on 2026-10-22, and the
// models pool (adhar.io/models=true:NoSchedule) on GCP on 2026-12-05. Every
// taint the platform puts on its own nodes must be tolerated by what the
// operator actually reads: the rendered `trivy-operator` ConfigMap.
func TestTrivyNodeCollectorToleratesEveryNodePool(t *testing.T) {
	install := readStackFile(t, "security/trivy/manifests/install.yaml")
	var raw string
	for _, doc := range strings.Split(install, "\n---") {
		var cm struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Data map[string]string `json:"data"`
		}
		if yaml.Unmarshal([]byte(doc), &cm) != nil || cm.Kind != "ConfigMap" || cm.Metadata.Name != "trivy-operator" {
			continue
		}
		raw = cm.Data["nodeCollector.tolerations"]
	}
	if raw == "" {
		t.Fatal("the trivy-operator ConfigMap carries no nodeCollector.tolerations: no tainted node is ever assessed")
	}
	var rendered []collectorToleration
	if err := json.Unmarshal([]byte(raw), &rendered); err != nil {
		t.Fatalf("nodeCollector.tolerations is not a toleration list: %v", err)
	}
	// values.yaml too: install.yaml is generated from it, so a toleration only
	// in the rendered file is dropped by the next generate-manifests.sh.
	var values struct {
		NodeCollector struct {
			Tolerations []collectorToleration `json:"tolerations"`
		} `json:"nodeCollector"`
	}
	if err := yaml.Unmarshal([]byte(readStackFile(t, "security/trivy/values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	for source, tolerations := range map[string][]collectorToleration{
		"the rendered trivy-operator ConfigMap": rendered,
		"security/trivy/values.yaml":            values.NodeCollector.Tolerations,
	} {
		checkPoolTolerations(t, "the node-collector", source, tolerations)
	}
}

type collectorToleration struct {
	Key, Operator, Value, Effect string
}

// checkPoolTolerations fails unless the tolerations admit every NoSchedule
// taint the platform puts on its own nodes.
func checkPoolTolerations(t *testing.T, what, source string, tolerations []collectorToleration) {
	t.Helper()

	taints := []struct{ key, value, effect string }{
		{"node-role.kubernetes.io/control-plane", "", "NoSchedule"},
		{globals.ModelNodePoolTaintKey, globals.ModelNodePoolTaintValue, "NoSchedule"},
		{globals.BatchNodePoolTaintKey, globals.BatchNodePoolTaintValue, "NoSchedule"},
	}
	for _, taint := range taints {
		tolerated := false
		for _, tol := range tolerations {
			if tol.Effect != "" && tol.Effect != taint.effect {
				continue
			}
			switch {
			case tol.Operator == "Exists" && (tol.Key == "" || tol.Key == taint.key):
				tolerated = true
			case (tol.Operator == "" || tol.Operator == "Equal") && tol.Key == taint.key && tol.Value == taint.value:
				tolerated = true
			}
		}
		if !tolerated {
			t.Errorf("%s: %s does not tolerate %s=%s:%s, so it never runs on the nodes carrying it",
				source, what, taint.key, taint.value, taint.effect)
		}
	}
}
