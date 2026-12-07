package provider

import (
	"testing"

	"adhar-io/adhar/platform/config"
)

// `placement: cpu` with no machineType made EnvironmentClusterMode recurse
// until the stack overflowed: EnvironmentClusterMode builds the provider
// config, whose overrides ask ModelPoolConfiguredType for the models type,
// which asked EnvironmentClusterMode whether the cluster is managed. Found
// 2026-12-07 while recording the pool placement for AI routing; any `adhar up`
// with that configuration would have crashed.
func TestPlacementCPUDoesNotRecurse(t *testing.T) {
	for _, c := range []struct {
		provider, mode string
		want           func(modelCloud) string
	}{
		{"gcp", "", func(m modelCloud) string { return m.CPU.Type }},
		{"aws", "compute", func(m modelCloud) string { return m.CPU.Type }},
		{"civo", "managed", func(m modelCloud) string { return m.ManagedCPU.Type }},
	} {
		env := &config.ResolvedEnvironmentConfig{
			Name: "prod", ResolvedProvider: c.provider,
			ProviderConfig: &config.ConfigProviderConfig{Type: c.provider, ClusterMode: c.mode},
			GlobalSettings: &config.GlobalSettings{AI: &config.AIConfig{Models: &config.AIModelsConfig{Placement: "cpu"}}},
		}
		mode, err := EnvironmentClusterMode(env)
		if err != nil {
			t.Fatalf("%s: %v", c.provider, err)
		}
		if c.mode != "" && mode != c.mode {
			t.Errorf("%s: mode %q, want %q", c.provider, mode, c.mode)
		}
		cloud, ok := modelCloudFor(c.provider)
		if !ok {
			t.Fatalf("%s has no models table", c.provider)
		}
		if got, want := ModelPoolConfiguredType(env), c.want(cloud); got != want || got == "" {
			t.Errorf("%s/%s: models type %q, want %q", c.provider, c.mode, got, want)
		}
	}
}
