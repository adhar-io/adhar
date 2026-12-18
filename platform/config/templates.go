package config

// Environment templates.
//
// A template holds what several environments share — one `production` and one
// `non-production` template in every shipped config — and an environment names
// one in `template:` and states only what is its own. The merge is defined
// ONCE, here, and both validation (ValidateConfig) and resolution
// (resolveEnvironment) read environments through it, so `adhar config
// validate` judges exactly the environment `adhar up` will build.
//
// The environment always wins:
//
//   - type, provider, region, isolation: the template's fills an empty field.
//   - clusterConfig: the template's entries come first, minus every setting the
//     environment states itself (aliases count as one setting, so an
//     environment's `nodeSize` replaces a template's `machineType`). Dropping
//     them, rather than relying on "the last entry wins", keeps the merged list
//     free of a setting stated twice.
//   - addons: the template's, minus any the environment declares by name.
//   - autoscaling, nodeGroups, batchPool: the environment's whole block or
//     list replaces the template's; they are not merged field by field.
//
// effectiveEnvironment is idempotent — applying it to its own result changes
// nothing — because the validators may see an environment that has already
// been through it.

// effectiveEnvironment returns env with its template applied. An environment
// that names no template, or one that does not exist (refused by validation),
// is returned unchanged.
func (c *Config) effectiveEnvironment(env EnvironmentConfig) EnvironmentConfig {
	if env.Template == "" {
		return env
	}
	t, ok := c.EnvironmentTemplates[env.Template]
	if !ok {
		return env
	}
	out := env
	if out.Type == "" {
		out.Type = t.Type
	}
	if out.Provider == "" {
		out.Provider = t.Provider
	}
	if out.Region == "" {
		out.Region = t.Region
	}
	if out.Isolation == "" {
		out.Isolation = t.Isolation
	}
	out.ClusterConfig = mergeClusterConfig(t.ClusterConfig, env.ClusterConfig)
	out.Addons = mergeAddons(t.Addons, env.Addons)
	if out.Autoscaling == nil {
		out.Autoscaling = t.Autoscaling
	}
	if len(out.NodeGroups) == 0 {
		out.NodeGroups = t.NodeGroups
	}
	if out.BatchPool == nil {
		out.BatchPool = t.BatchPool
	}
	return out
}

// mergeClusterConfig is the template's entries for settings the environment
// does not state, followed by the environment's own.
func mergeClusterConfig(template, own []KeyValueConfig) []KeyValueConfig {
	stated := make(map[string]bool, len(own))
	for _, kv := range own {
		stated[settingOf(kv.Key, clusterConfigAliases)] = true
	}
	out := make([]KeyValueConfig, 0, len(template)+len(own))
	for _, kv := range template {
		if !stated[settingOf(kv.Key, clusterConfigAliases)] {
			out = append(out, kv)
		}
	}
	return append(out, own...)
}

// mergeAddons is the template's addons the environment does not declare by
// name, followed by the environment's own.
func mergeAddons(template, own []AddonConfig) []AddonConfig {
	if len(template) == 0 {
		return own
	}
	declared := make(map[string]bool, len(own))
	for _, a := range own {
		declared[a.Name] = true
	}
	out := make([]AddonConfig, 0, len(template)+len(own))
	for _, a := range template {
		if !declared[a.Name] {
			out = append(out, a)
		}
	}
	return append(out, own...)
}

// withTemplatesApplied returns a shallow copy of c whose environments carry
// their templates. c itself is not changed, so a command that saves the
// configuration afterwards (`adhar config set`) writes the file as it was
// written, not with every inherited value spelled out.
func (c *Config) withTemplatesApplied() *Config {
	if c == nil || len(c.EnvironmentTemplates) == 0 {
		return c
	}
	cp := *c
	cp.Environments = make(map[string]EnvironmentConfig, len(c.Environments))
	for name, env := range c.Environments {
		cp.Environments[name] = c.effectiveEnvironment(env)
	}
	return &cp
}
