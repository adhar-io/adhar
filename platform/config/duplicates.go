package config

import (
	"fmt"
	"sort"
	"strings"
)

// One setting, one place.
//
// A YAML parser refuses the same key twice in one mapping (LoadConfig fails on
// it), but the configuration can still say one thing twice in ways no parser
// sees: two spellings of one key in a provider's `config:` section
// (`resource_group` and `resourceGroup` — which one Azure reads is decided by Go
// map order), a provider-level field restated under `config:` (GCP `projectId`
// and `config.project_id`; the top-level one wins, while the edge-DNS Secret
// reads only `projectId`), a cloud-specific alias that shadows the common field
// (Azure `config.location` beats `region`, so an environment's `region:` was
// silently ignored), a legacy size key the role keys leave nothing to size, a
// disk setting in both the provider block and an environment (AWS takes the
// environment's, GCP's `disk_size_gb` beats the environment's, Azure ignores the
// environment's), and one clusterConfig list naming a setting twice (the last
// entry wins). Each is refused here when the two places DISAGREE, naming both,
// because that is when the file says something the cluster will not be.

// LegacySizeKeys are, per provider type, the single size key that predates the
// controlPlaneMachineType/workerMachineType split and still sizes every role
// those do not (platform/providers/sizing.go reads it from here).
var LegacySizeKeys = map[string][]string{
	"azure":        {"vmSize", "machineType"},
	"gcp":          {"machineType", "machine_type"},
	"digitalocean": {"droplet_size"},
	"civo":         {"size"},
}

// settingAliases groups the spellings the readers accept for ONE setting, as
// folded keys (foldKey). A key in no group is its own setting.
var settingAliases = [][]string{
	{"disksizegb", "disksize", "rootvolumesize"},
	{"disktype", "volumetype", "rootvolumetype"},
	{"controlplanemachinetype", "controlplanevmsize", "controlplaneinstancetype", "mastermachinetype"},
	{"workermachinetype", "workervmsize", "workerinstancetype"},
	{"subscriptionid", "subscription"},
	{"resourcegroup", "rg"},
	{"location", "region"},
	{"vnetcidr"},
	{"subnetcidr"},
	{"projectid"},
	{"ami", "amiid", "imageid"},
	{"imagenamefilter", "imagefilter"},
	{"imagearchitecture", "arch"},
}

// clusterConfigAliases are the clusterConfig spellings buildClusterSpec treats
// as one setting.
var clusterConfigAliases = [][]string{
	{"nodecount", "numnodes", "workerreplicas"},
	{"machinetype", "nodesize", "instancetype", "nodeinstancetype", "workermachinetype"},
	{"controlplanemachinetype", "controlplaneinstancetype", "mastermachinetype"},
	{"kubeversion", "version"},
	{"disksizegb", "disksize", "rootvolumesize"},
	{"disktype", "volumetype", "rootvolumetype"},
	{"podcidr", "podnetworkcidr"},
}

// settingOf returns the canonical (first) folded name of key's alias group.
func settingOf(key string, groups [][]string) string {
	k := foldKey(key)
	for _, g := range groups {
		for _, alias := range g {
			if alias == k {
				return g[0]
			}
		}
	}
	return k
}

type setting struct {
	path  string
	value string
}

// sectionSettings indexes a `config:` section by setting.
func sectionSettings(prefix string, section map[string]interface{}) map[string][]setting {
	out := map[string][]setting{}
	keys := make([]string, 0, len(section))
	for k := range section {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := settingOf(k, settingAliases)
		out[s] = append(out[s], setting{path: prefix + "." + k, value: strings.TrimSpace(fmt.Sprint(section[k]))})
	}
	return out
}

// providerLevelSettings are the provider-level fields a `config:` key can
// restate, by setting.
func providerLevelSettings(name string, p ConfigProviderConfig) map[string]setting {
	out := map[string]setting{}
	add := func(field, value string) {
		if v := strings.TrimSpace(value); v != "" {
			out[settingOf(field, settingAliases)] = setting{path: fmt.Sprintf("providers.%s.%s", name, field), value: v}
		}
	}
	add("region", p.Region)
	add("projectId", p.ProjectID)
	add("clusterMode", p.ClusterMode)
	add("kubeconfig", p.Kubeconfig)
	add("kubeContext", p.KubeContext)
	add("clientId", p.ClientID)
	add("tenantId", p.TenantID)
	add("profile", p.Profile)
	return out
}

// validateDuplicateSettings refuses a setting stated twice with different values.
func (v *SchemaValidator) validateDuplicateSettings(config *Config) {
	names := make([]string, 0, len(config.Providers))
	for n := range config.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		p := config.Providers[name]
		prefix := fmt.Sprintf("providers.%s.config", name)
		section := sectionSettings(prefix, p.Config)
		settings := make([]string, 0, len(section))
		for s := range section {
			settings = append(settings, s)
		}
		sort.Strings(settings)

		// 1. Two spellings of one setting inside `config:`.
		for _, s := range settings {
			if ss := section[s]; len(ss) > 1 && disagree(ss) {
				v.addError(ss[1].path, ss[1].value, fmt.Sprintf("the same setting is also given as %s=%q; which one is read is undefined — keep one", ss[0].path, ss[0].value))
			}
		}

		// 2. A provider-level field restated under `config:`.
		for s, top := range providerLevelSettings(name, p) {
			for _, inner := range section[s] {
				if inner.value != top.value {
					v.addError(inner.path, inner.value, fmt.Sprintf("disagrees with %s=%q; the provider reads one and ignores the other — keep %s only", top.path, top.value, top.path))
				}
			}
		}

		// 3. A legacy single size with nothing left to size.
		_, hasCP := section[settingOf("controlPlaneMachineType", settingAliases)]
		_, hasWorker := section[settingOf("workerMachineType", settingAliases)]
		if hasCP && hasWorker {
			for _, legacy := range LegacySizeKeys[p.Type] {
				for _, ss := range section[settingOf(legacy, settingAliases)] {
					v.addError(ss.path, ss.value, "is never used: controlPlaneMachineType and workerMachineType size every node; remove it")
				}
			}
		}

		// 4. Azure: config.location/region shadows every environment's region.
		if p.Type == "azure" {
			for _, loc := range section["location"] {
				for _, envName := range sortedEnvNames(config) {
					env := config.Environments[envName]
					if env.Provider != name && !(env.Provider == "" && len(config.Providers) == 1) {
						continue
					}
					if r := strings.TrimSpace(env.Region); r != "" && !strings.EqualFold(r, loc.value) {
						v.addError(fmt.Sprintf("environments.%s.region", envName), r,
							fmt.Sprintf("is ignored on Azure: %s=%q decides where every VM goes — set the region in one place (providers.%s.region)", loc.path, loc.value, name))
					}
				}
			}
		}

		// 5. Disk settings in the provider block AND an environment.
		for _, s := range []string{"disksizegb", "disktype"} {
			provided := section[s]
			for _, envName := range sortedEnvNames(config) {
				env := config.Environments[envName]
				if env.Provider != name && !(env.Provider == "" && len(config.Providers) == 1) {
					continue
				}
				for _, kv := range resolvedClusterConfig(config, env) {
					if settingOf(kv.Key, clusterConfigAliases) != s {
						continue
					}
					where := fmt.Sprintf("environments.%s.clusterConfig (%s)", envName, kv.Key)
					switch {
					case p.Type == "azure":
						v.addError(where, kv.Value, fmt.Sprintf("is ignored on Azure, which reads disk settings from providers.%s.config only — move it there", name))
					case len(provided) > 0 && provided[0].value != strings.TrimSpace(kv.Value):
						v.addError(where, kv.Value, fmt.Sprintf("disagrees with %s=%q, and which of the two a cloud honours differs by provider — set it in one place", provided[0].path, provided[0].value))
					}
				}
			}
		}
	}

	// 6. One clusterConfig list naming a setting twice (the last entry wins).
	for _, name := range sortedTemplateNames(config) {
		v.validateClusterConfigOnce(fmt.Sprintf("environmentTemplates.%s.clusterConfig", name), config.EnvironmentTemplates[name].ClusterConfig)
	}
	for _, name := range sortedEnvNames(config) {
		v.validateClusterConfigOnce(fmt.Sprintf("environments.%s.clusterConfig", name), config.Environments[name].ClusterConfig)
	}
}

func (v *SchemaValidator) validateClusterConfigOnce(field string, kvs []KeyValueConfig) {
	first := map[string]KeyValueConfig{}
	for _, kv := range kvs {
		s := settingOf(kv.Key, clusterConfigAliases)
		if prev, ok := first[s]; ok {
			v.addError(field, kv.Key, fmt.Sprintf("states the same setting twice (%s=%q and %s=%q); the last entry wins — keep one", prev.Key, prev.Value, kv.Key, kv.Value))
			continue
		}
		first[s] = kv
	}
}

// resolvedClusterConfig is the environment's template entries followed by its
// own, as resolveEnvironment builds them.
func resolvedClusterConfig(config *Config, env EnvironmentConfig) []KeyValueConfig {
	var out []KeyValueConfig
	if t, ok := config.EnvironmentTemplates[env.Template]; ok {
		out = append(out, t.ClusterConfig...)
	}
	return append(out, env.ClusterConfig...)
}

func disagree(ss []setting) bool {
	for _, s := range ss[1:] {
		if s.value != ss[0].value {
			return true
		}
	}
	return false
}

func sortedEnvNames(config *Config) []string {
	out := make([]string, 0, len(config.Environments))
	for n := range config.Environments {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func sortedTemplateNames(config *Config) []string {
	out := make([]string, 0, len(config.EnvironmentTemplates))
	for n := range config.EnvironmentTemplates {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
