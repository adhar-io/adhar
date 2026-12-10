package adharplatform

import "testing"

// Production runs Temporal from its HA overlay (design 0029 T6-5): every server
// service at two replicas, spread over nodes, each behind a disruption budget,
// so a node drain takes no Temporal service away. Local stays on the
// single-replica base. The overlay itself is pinned by
// TestTheTemporalHAProfileRunsEveryServerServiceTwice (platform/workflows/durable);
// this pins that production actually SELECTS it, in the ApplicationSet and in
// environments/prod/config.yaml alike.
func TestProductionRunsTemporalFromItsHAOverlay(t *testing.T) {
	want := map[string]string{
		"adhar-appset-production.yaml": "application/temporal/manifests/ha",
		"adhar-appset-local.yaml":      "application/temporal/manifests/platform",
	}
	for file, path := range want {
		found := false
		for _, e := range loadAppSetElements(t, file) {
			if e.Name != "temporal" {
				continue
			}
			found = true
			if e.ManifestPath != path {
				t.Errorf("%s deploys temporal from %s, want %s", file, e.ManifestPath, path)
			}
		}
		if !found {
			t.Errorf("%s wires no temporal element", file)
		}
	}
	for _, e := range loadEnvPackages(t, "prod") {
		if e.Name == "temporal" && e.ManifestPath != want["adhar-appset-production.yaml"] {
			t.Errorf("environments/prod/config.yaml deploys temporal from %s, want %s", e.ManifestPath, want["adhar-appset-production.yaml"])
		}
	}
}
