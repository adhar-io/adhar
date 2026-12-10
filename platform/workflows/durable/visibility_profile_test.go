/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"
)

// T6-2 (OpenSearch dual visibility in production) is NOT built, because the
// pinned server refuses it: Temporal 1.32.2 validates the persistence config at
// start-up (temporal/server_options.go:133 → common/config/persistence.go:61-70)
// and rejects a visibilityStore and a secondaryVisibilityStore of different
// types — "cannot set visibilityStore and secondaryVisibilityStore with different
// datastore types". SQL → Elasticsearch/OpenSearch dual visibility is listed
// there as invalid, and upstream main (2026-12-10) still says so. A profile that
// layered an OpenSearch secondary store over the SQL one would crash-loop every
// server pod.
//
// This guard keeps every profile the package ships (manifests/platform for the
// local profile, manifests/ha for production) on a configuration the server
// accepts: SQL visibility (D-8), and a secondary store, if one is ever added,
// of the SAME type, with dual-write configured only against a store that exists.
func TestTemporalVisibilityStoresAreOnesTheServerAccepts(t *testing.T) {
	// The rule itself, against the combinations upstream lists.
	sql := map[string]any{"sql": map[string]any{"pluginName": "postgres12_pgx"}}
	es := map[string]any{"elasticsearch": map[string]any{"version": "v8", "indices": map[string]any{"visibility": "temporal_visibility_v1"}}}
	for name, c := range map[string]struct {
		persistence map[string]any
		ok          bool
	}{
		"sql only":            {map[string]any{"visibilityStore": "v", "datastores": map[string]any{"v": sql}}, true},
		"sql + sql":           {map[string]any{"visibilityStore": "v", "secondaryVisibilityStore": "v2", "datastores": map[string]any{"v": sql, "v2": sql}}, true},
		"es + es":             {map[string]any{"visibilityStore": "v", "secondaryVisibilityStore": "v2", "datastores": map[string]any{"v": es, "v2": es}}, true},
		"sql + opensearch":    {map[string]any{"visibilityStore": "v", "secondaryVisibilityStore": "os", "datastores": map[string]any{"v": sql, "os": es}}, false},
		"opensearch + sql":    {map[string]any{"visibilityStore": "os", "secondaryVisibilityStore": "v", "datastores": map[string]any{"v": sql, "os": es}}, false},
		"missing secondary":   {map[string]any{"visibilityStore": "v", "secondaryVisibilityStore": "os", "datastores": map[string]any{"v": sql}}, false},
		"no visibility store": {map[string]any{"datastores": map[string]any{"v": sql}}, false},
	} {
		if err := visibilityStoresProblem(c.persistence); (err == "") != c.ok {
			t.Errorf("%s: problem %q, want accepted=%v", name, err, c.ok)
		}
	}

	for _, profile := range []string{"platform", "ha"} {
		cfg, dyn := temporalServerConfig(t, profile)
		p, _ := cfg["persistence"].(map[string]any)
		if msg := visibilityStoresProblem(p); msg != "" {
			t.Errorf("profile %s: the server would refuse to start: %s", profile, msg)
		}
		stores, _ := p["datastores"].(map[string]any)
		primary, _ := stores[toStr(p["visibilityStore"])].(map[string]any)
		if _, isSQL := primary["sql"]; !isSQL {
			t.Errorf("profile %s: primary visibility is not SQL (D-8): %v", profile, primary)
		}
		// Dual-write against no secondary store is a misconfiguration the server
		// reports on every write; read-from-secondary against none reads nothing.
		if toStr(p["secondaryVisibilityStore"]) == "" {
			for _, key := range []string{"system.secondaryVisibilityWritingMode", "system.enableReadFromSecondaryVisibility"} {
				for _, e := range asSlice(dyn[key]) {
					v := fmt.Sprint(e.(map[string]any)["value"])
					if v != "off" && v != "false" {
						t.Errorf("profile %s: dynamic config %s = %s with no secondary visibility store", profile, key, v)
					}
				}
			}
		}
	}
}

// visibilityStoresProblem is common/config/persistence.go Validate's
// visibility half @v1.32.2: "" when the server accepts p.
func visibilityStoresProblem(p map[string]any) string {
	stores, _ := p["datastores"].(map[string]any)
	primary, secondary := toStr(p["visibilityStore"]), toStr(p["secondaryVisibilityStore"])
	if primary == "" {
		return "visibilityStore must be specified"
	}
	kind := func(name string) (string, bool) {
		ds, ok := stores[name].(map[string]any)
		if !ok {
			return "", false
		}
		for _, k := range []string{"sql", "cassandra", "elasticsearch", "customDatastore"} {
			if _, ok := ds[k]; ok {
				return k, true
			}
		}
		return "", true
	}
	pk, ok := kind(primary)
	if !ok {
		return "missing config for datastore " + primary
	}
	if secondary == "" {
		return ""
	}
	sk, ok := kind(secondary)
	if !ok {
		return "missing config for datastore " + secondary
	}
	if pk == "customDatastore" || sk == "customDatastore" {
		return ""
	}
	if (pk == "elasticsearch") != (sk == "elasticsearch") {
		return "cannot set visibilityStore and secondaryVisibilityStore with different datastore types (" + pk + ", " + sk + ")"
	}
	return ""
}

// temporalServerConfig builds a profile of the temporal package with kustomize
// and returns the server config (its Go-template expressions blanked) and the
// dynamic config.
func temporalServerConfig(t *testing.T, profile string) (map[string]any, map[string]any) {
	t.Helper()
	src := "../../stack/packages/application/temporal/manifests"
	dir := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		dst := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".yaml.tmpl") {
			dst = strings.TrimSuffix(dst, ".tmpl")
			b = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: " + strings.TrimSuffix(filepath.Base(dst), ".yaml") + "-placeholder, namespace: adhar-system}\n")
		}
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), filepath.Join(dir, profile))
	if err != nil {
		t.Fatalf("kustomize build %s: %v", profile, err)
	}
	var cfg, dyn map[string]any
	tmpl := regexp.MustCompile(`\{\{.*?\}\}`)
	for _, r := range res.Resources() {
		if r.GetKind() != "ConfigMap" {
			continue
		}
		data := r.GetDataMap()
		switch r.GetName() {
		case "temporal-config":
			if err := yaml.Unmarshal([]byte(tmpl.ReplaceAllString(data["config_template.yaml"], "TEMPLATED")), &cfg); err != nil {
				t.Fatalf("profile %s: server config: %v", profile, err)
			}
		case "temporal-dynamic-config":
			if err := yaml.Unmarshal([]byte(data["dynamic_config.yaml"]), &dyn); err != nil {
				t.Fatalf("profile %s: dynamic config: %v", profile, err)
			}
		}
	}
	if cfg == nil || dyn == nil {
		t.Fatalf("profile %s renders no temporal-config / temporal-dynamic-config", profile)
	}
	return cfg, dyn
}

func toStr(v any) string {
	s, _ := v.(string)
	return s
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
