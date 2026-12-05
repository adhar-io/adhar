package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// configFiles are every shipped platform config and the operator's root
// configs (gitignored; skipped when absent).
var configFiles = []string{
	"examples/config.yaml",
	"examples/aws-config.yaml", "examples/azure-config.yaml", "examples/gcp-config.yaml",
	"examples/digitalocean-config.yaml", "examples/civo-config.yaml", "examples/provided-config.yaml",
	"config.aws.yaml", "config.azure.yaml", "config.gcp.yaml", "config.digitalocean.yaml", "config.civo.yaml",
}

func existingConfigFiles(t *testing.T) []string {
	t.Helper()
	root := repoRoot(t)
	var out []string
	for _, f := range configFiles {
		if _, err := os.Stat(filepath.Join(root, f)); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// A YAML parser keeps the LAST of two equal keys in one mapping when it is
// lenient, which silently drops the first. Every config must decode strictly
// (yaml.v3 refuses a repeated mapping key), and LoadConfig must refuse one too.
func TestEveryConfigFileDecodesWithoutDuplicateKeys(t *testing.T) {
	root := repoRoot(t)
	for _, f := range existingConfigFiles(t) {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		var doc interface{}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if _, err := LoadConfig(filepath.Join(root, f)); err != nil {
			t.Errorf("%s does not load: %v", f, err)
		}
	}
	// The control: a repeated key IS refused by both, so the loop above proves
	// something.
	dup := filepath.Join(t.TempDir(), "dup.yaml")
	if err := os.WriteFile(dup, []byte("globalSettings:\n  email: a@b.c\n  email: d@e.f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var doc interface{}
	if err := yaml.Unmarshal([]byte("a: 1\na: 2\n"), &doc); err == nil {
		t.Error("yaml.v3 accepted a repeated key")
	}
	if _, err := LoadConfig(dup); err == nil || !strings.Contains(err.Error(), "already defined") {
		t.Errorf("LoadConfig accepted a repeated key: %v", err)
	}
}

// unreadKeys are provider `config:` keys nothing reads (audited 2026-12-05). A
// shipped config that carries one documents a setting that does nothing.
var unreadKeys = map[string][]string{
	"aws":          {"security_groups", "tags", "instance_types"},
	"azure":        {"network_security_group", "tags"},
	"gcp":          {"labels", "firewall_rules"},
	"digitalocean": {"reuse_existing_vpc", "ssh_keys", "firewall_rules"},
	"civo":         {"cidr", "disk_image", "default_node_count", "reuse_existing_network", "firewall_rules"},
}

// unreadClusterConfigKeys are clusterConfig keys nothing reads.
var unreadClusterConfigKeys = []string{"autoscale", "minnodes", "maxnodes", "projectid", "releasechannel", "enablenetworkpolicy", "enablepodsecuritypolicy"}

// No shipped config states one setting twice: the validator's disagreements
// (LoadConfig), a legacy size key beside the role keys, an environment
// restating its provider's region, or a key nothing reads.
func TestNoConfigFileSetsASettingTwice(t *testing.T) {
	root := repoRoot(t)
	for _, f := range existingConfigFiles(t) {
		cfg, err := LoadConfig(filepath.Join(root, f))
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		for _, problem := range restatedSettings(cfg) {
			t.Errorf("%s: %s", f, problem)
		}
	}
}

// restatedSettings is what the shipped-file guard refuses beyond the validator:
// duplicates that AGREE (harmless today, the next edit makes them disagree) and
// keys that are read by nothing.
func restatedSettings(cfg *Config) []string {
	var out []string
	for name, p := range cfg.Providers {
		for _, legacy := range LegacySizeKeys[p.Type] {
			if _, ok := lookupFolded(p.Config, legacy); ok {
				out = append(out, "providers."+name+".config."+legacy+" is the legacy single size; use controlPlaneMachineType / workerMachineType")
			}
		}
		for _, k := range unreadKeys[p.Type] {
			if _, ok := lookupFolded(p.Config, k); ok {
				out = append(out, "providers."+name+".config."+k+" is read by nothing")
			}
		}
		for s, top := range providerLevelSettings(name, p) {
			if inner := sectionSettings("providers."+name+".config", p.Config)[s]; len(inner) > 0 {
				out = append(out, inner[0].path+" restates "+top.path)
			}
		}
	}
	for envName, env := range cfg.Environments {
		if p, ok := cfg.Providers[env.Provider]; ok && env.Region != "" && strings.EqualFold(env.Region, p.Region) {
			out = append(out, "environments."+envName+".region restates providers."+env.Provider+".region")
		}
		for _, kv := range resolvedClusterConfig(cfg, env) {
			for _, dead := range unreadClusterConfigKeys {
				if foldKey(kv.Key) == dead {
					out = append(out, "environments."+envName+" clusterConfig "+kv.Key+" is read by nothing")
				}
			}
		}
	}
	return out
}

func TestRestatedSettingsCatchesEachKind(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ConfigProviderConfig{"gcp": {Type: "gcp", Region: "asia-southeast1", ProjectID: "p",
			Config: map[string]interface{}{"machine_type": "e2-standard-4", "labels": map[string]interface{}{}, "project_id": "p"}}},
		EnvironmentTemplates: map[string]EnvironmentTemplateConfig{"t": {ClusterConfig: []KeyValueConfig{{Key: "autoScale", Value: "true"}}}},
		Environments:         map[string]EnvironmentConfig{"dev": {Provider: "gcp", Region: "asia-southeast1", Template: "t"}},
	}
	got := strings.Join(restatedSettings(cfg), "\n")
	for _, want := range []string{"machine_type is the legacy single size", "labels is read by nothing", "project_id restates providers.gcp.projectId",
		"environments.dev.region restates", "clusterConfig autoScale is read by nothing"} {
		if !strings.Contains(got, want) {
			t.Errorf("not caught: %q in\n%s", want, got)
		}
	}
}

// Each kind of disagreement the validator refuses, and what it leaves alone.
func TestValidatorRefusesASettingStatedTwiceWithDifferentValues(t *testing.T) {
	base := func() *Config {
		return &Config{
			GlobalSettings: GlobalSettingsConfig{AdharContext: "a", DefaultHost: "h", DefaultHttpPort: 80, DefaultHttpsPort: 443, Email: "e@x.y"},
			EnvironmentTemplates: map[string]EnvironmentTemplateConfig{"t": {
				ClusterConfig: []KeyValueConfig{{Key: "nodeCount", Value: "3"}},
				CoreServices:  map[string]ServiceConfig{"cilium": {}}}},
		}
	}
	env := func(provider, region string, kvs ...KeyValueConfig) map[string]EnvironmentConfig {
		return map[string]EnvironmentConfig{"prod": {Type: "production", Provider: provider, Region: region, Template: "t",
			ClusterConfig: append([]KeyValueConfig{{Key: "name", Value: "p"}}, kvs...)}}
	}
	for _, c := range []struct {
		name      string
		providers map[string]ConfigProviderConfig
		envs      map[string]EnvironmentConfig
		want      string // "" = accepted
	}{
		{"two spellings in config:", map[string]ConfigProviderConfig{"azure": {Type: "azure", Region: "centralindia",
			Config: map[string]interface{}{"resource_group": "a", "resourcegroup": "b"}}}, env("azure", ""), "which one is read is undefined"},
		{"two spellings that agree", map[string]ConfigProviderConfig{"azure": {Type: "azure", Region: "centralindia",
			Config: map[string]interface{}{"resource_group": "a", "resourcegroup": "a"}}}, env("azure", ""), ""},
		{"gcp projectId vs config.project_id", map[string]ConfigProviderConfig{"gcp": {Type: "gcp", Region: "asia-southeast1", ProjectID: "one",
			Config: map[string]interface{}{"project_id": "two"}}}, env("gcp", ""), "keep providers.gcp.projectId only"},
		{"azure location vs region", map[string]ConfigProviderConfig{"azure": {Type: "azure", Region: "centralindia",
			Config: map[string]interface{}{"location": "eastus"}}}, env("azure", ""), "disagrees with providers.azure.region"},
		{"azure location shadows an environment region", map[string]ConfigProviderConfig{"azure": {Type: "azure", Region: "eastus",
			Config: map[string]interface{}{"location": "eastus"}}}, env("azure", "westeurope"), "is ignored on Azure"},
		{"legacy size beside both role keys", map[string]ConfigProviderConfig{"digitalocean": {Type: "digitalocean", Region: "blr1",
			Config: map[string]interface{}{"droplet_size": "s-8vcpu-16gb", "controlplanemachinetype": "m-4vcpu-32gb", "workermachinetype": "g-8vcpu-32gb"}}},
			env("digitalocean", ""), "is never used"},
		{"legacy size beside one role key still sizes the other", map[string]ConfigProviderConfig{"digitalocean": {Type: "digitalocean", Region: "blr1",
			Config: map[string]interface{}{"droplet_size": "s-8vcpu-16gb", "controlplanemachinetype": "m-4vcpu-32gb"}}}, env("digitalocean", ""), ""},
		{"azure disk in an environment", map[string]ConfigProviderConfig{"azure": {Type: "azure", Region: "centralindia"}},
			env("azure", "", KeyValueConfig{Key: "diskSizeGb", Value: "100"}), "reads disk settings from providers.azure.config only"},
		{"aws disk in both places, different", map[string]ConfigProviderConfig{"aws": {Type: "aws", Region: "ap-southeast-1",
			Config: map[string]interface{}{"disktype": "gp3"}}}, env("aws", "", KeyValueConfig{Key: "diskType", Value: "gp2"}), "set it in one place"},
		{"aws disk in both places, same", map[string]ConfigProviderConfig{"aws": {Type: "aws", Region: "ap-southeast-1",
			Config: map[string]interface{}{"disktype": "gp3"}}}, env("aws", "", KeyValueConfig{Key: "diskType", Value: "gp3"}), ""},
		{"one clusterConfig list, two spellings", map[string]ConfigProviderConfig{"aws": {Type: "aws", Region: "ap-southeast-1"}},
			env("aws", "", KeyValueConfig{Key: "nodeCount", Value: "2"}, KeyValueConfig{Key: "numNodes", Value: "4"}), "states the same setting twice"},
		{"environment overrides its template", map[string]ConfigProviderConfig{"aws": {Type: "aws", Region: "ap-southeast-1"}},
			env("aws", "", KeyValueConfig{Key: "nodeCount", Value: "5"}), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := base()
			cfg.Providers, cfg.Environments = c.providers, c.envs
			v := NewSchemaValidator()
			v.validateDuplicateSettings(cfg)
			got := v.errors.Error()
			switch {
			case c.want == "" && len(v.errors) > 0:
				t.Errorf("refused: %s", got)
			case c.want != "" && !strings.Contains(got, c.want):
				t.Errorf("want %q, got %q", c.want, got)
			}
		})
	}
}
