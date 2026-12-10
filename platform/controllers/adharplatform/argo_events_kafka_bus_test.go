package adharplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// The Argo Events bus is the shared `adhar-kafka` (application/argo-events/
// manifests/eventbus.yaml, KafkaUser adhar-argo-events in data/kafka-operator).
// An environment that enables argo-events without kafka-operator gets an
// EventBus that never connects: argo-events Degraded, every EventSource and
// Sensor (the platform-event relay included) dead. The legacy dev environment
// shipped exactly that until 2026-12-10.
func TestArgoEventsNeverRunsWithoutItsKafkaBus(t *testing.T) {
	files, err := filepath.Glob("../../stack/environments/*/config.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no environment configs under platform/stack/environments: %v", err)
	}
	checked := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Packages []struct {
				Name    string `json:"name"`
				Enabled any    `json:"enabled"`
			} `json:"packages"`
		}
		if err := sigsyaml.Unmarshal(b, &cfg); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		on := map[string]bool{}
		for _, p := range cfg.Packages {
			on[p.Name] = fmt.Sprint(p.Enabled) == "true"
		}
		if !on["argo-events"] {
			continue
		}
		checked++
		if !on["kafka-operator"] {
			t.Errorf("%s enables argo-events without kafka-operator: its EventBus is the shared adhar-kafka, so the bus never connects and argo-events stays Degraded", f)
		}
	}
	if checked == 0 {
		t.Fatal("no environment enables argo-events; this guard checks nothing (production does)")
	}
}
