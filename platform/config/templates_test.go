package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// templatedConfig: dev and test state only their name; prod its name and its
// own isolation. Everything else comes from the two templates.
func templatedConfig() *Config {
	return &Config{
		GlobalSettings: GlobalSettingsConfig{AdharContext: "c", DefaultHost: "h", DefaultHttpPort: 80, DefaultHttpsPort: 443, Email: "e@x"},
		Providers:      map[string]ConfigProviderConfig{"aws": {Type: "aws", Region: "ap-southeast-2", Primary: true}},
		EnvironmentTemplates: map[string]EnvironmentTemplateConfig{
			"non-production": {
				Type: EnvironmentTypeNonProduction, Provider: "aws", Isolation: EnvironmentIsolationNamespace,
				ClusterConfig: []KeyValueConfig{{Key: "nodeCount", Value: "2"}, {Key: "nodeSize", Value: "m6i.xlarge"}},
				Autoscaling:   &AutoscalingConfig{Enabled: true, MinWorkers: 2, MaxWorkers: 4},
				Addons:        []AddonConfig{{Name: "a"}, {Name: "b", TargetNamespace: "template"}},
			},
			"production": {
				Type: EnvironmentTypeProduction, Provider: "aws", Isolation: EnvironmentIsolationNamespace,
				ClusterConfig: []KeyValueConfig{{Key: "nodeCount", Value: "3"}},
				Autoscaling:   &AutoscalingConfig{Enabled: true, MinWorkers: 3, MaxWorkers: 6},
			},
		},
		Environments: map[string]EnvironmentConfig{
			"dev": {Template: "non-production", ClusterConfig: []KeyValueConfig{{Key: "name", Value: "adhar-dev"}}},
			"test": {Template: "non-production",
				ClusterConfig: []KeyValueConfig{{Key: "name", Value: "adhar-test"}, {Key: "machineType", Value: "m6i.2xlarge"}, {Key: "nodeCount", Value: "4"}},
				Autoscaling:   &AutoscalingConfig{Enabled: false},
				Addons:        []AddonConfig{{Name: "b", TargetNamespace: "own"}}},
			"prod": {Template: "production", Isolation: EnvironmentIsolationCluster,
				ClusterConfig: []KeyValueConfig{{Key: "name", Value: "adhar-prod"}}},
		},
	}
}

func resolved(t *testing.T, cfg *Config) map[string]*ResolvedEnvironmentConfig {
	t.Helper()
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("an environment that takes type/provider/isolation from its template is refused: %v", err)
	}
	if err := cfg.ResolveEnvironments(); err != nil {
		t.Fatal(err)
	}
	return cfg.ResolvedEnvironments
}

// An environment that states only its name is what its template says.
func TestAnEnvironmentInheritsEverythingItLeavesUnset(t *testing.T) {
	dev := resolved(t, templatedConfig())["dev"]
	if dev.ResolvedType != EnvironmentTypeNonProduction || dev.ResolvedProvider != "aws" || dev.ResolvedIsolation != EnvironmentIsolationNamespace {
		t.Errorf("dev = type %q provider %q isolation %q, want the non-production template's", dev.ResolvedType, dev.ResolvedProvider, dev.ResolvedIsolation)
	}
	want := []KeyValueConfig{{Key: "nodeCount", Value: "2"}, {Key: "nodeSize", Value: "m6i.xlarge"}, {Key: "name", Value: "adhar-dev"}}
	if !reflect.DeepEqual(dev.ResolvedClusterConfig, want) {
		t.Errorf("dev clusterConfig = %v, want %v", dev.ResolvedClusterConfig, want)
	}
	if dev.Autoscaling == nil || dev.Autoscaling.MaxWorkers != 4 {
		t.Errorf("dev autoscaling = %+v, want the template's", dev.Autoscaling)
	}
	if len(dev.ResolvedAddons) != 2 {
		t.Errorf("dev addons = %+v, want the template's two", dev.ResolvedAddons)
	}
}

// The environment's own entries win, and the merged list never states a
// setting twice — not even under another spelling of it.
func TestAnEnvironmentsOwnSettingsWin(t *testing.T) {
	envs := resolved(t, templatedConfig())
	test := envs["test"]
	want := []KeyValueConfig{{Key: "name", Value: "adhar-test"}, {Key: "machineType", Value: "m6i.2xlarge"}, {Key: "nodeCount", Value: "4"}}
	if !reflect.DeepEqual(test.ResolvedClusterConfig, want) {
		t.Errorf("test clusterConfig = %v, want only its own (machineType replaces the template's nodeSize)", test.ResolvedClusterConfig)
	}
	if test.Autoscaling == nil || test.Autoscaling.Enabled || test.Autoscaling.MaxWorkers != 0 {
		t.Errorf("test autoscaling = %+v, want its own block whole, not merged with the template's", test.Autoscaling)
	}
	if len(test.ResolvedAddons) != 2 || test.ResolvedAddons[0].Name != "a" || test.ResolvedAddons[1].TargetNamespace != "own" {
		t.Errorf("test addons = %+v, want the template's `a` and its own `b`", test.ResolvedAddons)
	}
	if prod := envs["prod"]; prod.ResolvedIsolation != EnvironmentIsolationCluster || prod.ResolvedType != EnvironmentTypeProduction {
		t.Errorf("prod = isolation %q type %q, want its own cluster isolation and the production template's type", prod.ResolvedIsolation, prod.ResolvedType)
	}
}

// Validation judges the environment with its template applied, but leaves the
// configuration as written: `adhar config set` saves it afterwards.
func TestValidationDoesNotWriteTheTemplateIntoTheEnvironment(t *testing.T) {
	cfg := templatedConfig()
	before := cfg.Environments["dev"]
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Environments["dev"], before) {
		t.Errorf("validation rewrote dev: %+v", cfg.Environments["dev"])
	}
	once := cfg.effectiveEnvironment(cfg.Environments["test"])
	if twice := cfg.effectiveEnvironment(once); !reflect.DeepEqual(once, twice) {
		t.Errorf("applying the template twice changes the environment:\n%+v\n%+v", once, twice)
	}
}

func TestATemplateThatIsWrongIsRefused(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		// Complete without its template, so only the misspelling is wrong.
		"misspelt template": func(c *Config) {
			c.Environments["dev"] = EnvironmentConfig{Template: "non-prod", Type: EnvironmentTypeNonProduction, Provider: "aws",
				ClusterConfig: []KeyValueConfig{{Key: "name", Value: "adhar-dev"}}}
		},
		"template type": func(c *Config) {
			tm := c.EnvironmentTemplates["production"]
			tm.Type = "prod"
			c.EnvironmentTemplates["production"] = tm
		},
		"template isolation": func(c *Config) {
			tm := c.EnvironmentTemplates["non-production"]
			tm.Isolation = "vcluster"
			c.EnvironmentTemplates["non-production"] = tm
		},
	} {
		cfg := templatedConfig()
		mutate(cfg)
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "environmentTemplates") {
			t.Errorf("%s: want an error naming environmentTemplates, got %v", name, err)
		}
	}
	// A template is optional: an environment stating everything itself is fine.
	cfg := templatedConfig()
	cfg.EnvironmentTemplates = nil
	cfg.Environments = map[string]EnvironmentConfig{"dev": {Type: EnvironmentTypeNonProduction, Provider: "aws",
		ClusterConfig: []KeyValueConfig{{Key: "name", Value: "adhar-dev"}}}}
	if err := ValidateConfig(cfg); err != nil {
		t.Errorf("a configuration without templates is refused: %v", err)
	}
}

// `coreServices` configured nothing (the foundation is embedded) and is gone;
// a file that still carries it loads, the key ignored.
func TestAFileStillCarryingCoreServicesLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`globalSettings: {adharContext: c, defaultHost: h, defaultHttpPort: 80, defaultHttpsPort: 443, email: e@x}
providers:
  aws: {type: aws, region: ap-southeast-2, primary: true}
environmentTemplates:
  defaults:
    coreServices:
      cilium: {chart: {repoURL: "https://helm.cilium.io/", name: cilium, version: 1.15.7}}
environments:
  dev:
    type: non-production
    template: defaults
    clusterConfig: [{key: name, value: adhar-dev}]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err != nil {
		t.Errorf("an existing config with coreServices no longer loads: %v", err)
	}
}

// Every shipped config describes its environments through a production and a
// non-production template, and each environment names the one of its type.
func TestShippedConfigsUseProductionAndNonProductionTemplates(t *testing.T) {
	root := repoRoot(t)
	for _, f := range existingConfigFiles(t) {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Templates    map[string]EnvironmentTemplateConfig `yaml:"environmentTemplates"`
			Environments map[string]struct {
				Template string `yaml:"template"`
				Type     string `yaml:"type"`
			} `yaml:"environments"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for name, tm := range doc.Templates {
			if name != tm.Type {
				t.Errorf("%s: template %s has type %q; name each template after its type", f, name, tm.Type)
			}
		}
		for name, env := range doc.Environments {
			want := EnvironmentTypeNonProduction
			if name == "prod" {
				want = EnvironmentTypeProduction
			}
			if env.Template != want || env.Type != "" {
				t.Errorf("%s: environments.%s names template %q and type %q; want template %q and the type from it",
					f, name, env.Template, env.Type, want)
			}
			if _, ok := doc.Templates[env.Template]; !ok {
				t.Errorf("%s: environments.%s names template %q, which the file does not define", f, name, env.Template)
			}
		}
		if strings.Contains(string(raw), "coreServices") {
			t.Errorf("%s still carries coreServices, which configures nothing", f)
		}
	}
}
