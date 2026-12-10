/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"
)

// T6-5: the temporal package's HA overlay (manifests/ha) builds on the same
// set ../platform deploys and only adds: two replicas and a node spread for
// each server service, and a PodDisruptionBudget each. The web UI stays at one.
func TestTheTemporalHAProfileRunsEveryServerServiceTwice(t *testing.T) {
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
			// Rendered at staging (stageStack); the overlay never touches it.
			dst = strings.TrimSuffix(dst, ".tmpl")
			b = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: " + strings.TrimSuffix(filepath.Base(dst), ".yaml") + "-placeholder, namespace: adhar-system}\n")
		}
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	build := func(overlay string) map[string]map[string]any {
		t.Helper()
		k := krusty.MakeKustomizer(krusty.MakeDefaultOptions())
		res, err := k.Run(filesys.MakeFsOnDisk(), filepath.Join(dir, overlay))
		if err != nil {
			t.Fatalf("kustomize build %s: %v", overlay, err)
		}
		out := map[string]map[string]any{}
		for _, r := range res.Resources() {
			m, err := r.Map()
			if err != nil {
				t.Fatal(err)
			}
			out[r.GetKind()+"/"+r.GetName()] = m
		}
		return out
	}
	base, ha := build("platform"), build("ha")
	for k := range base {
		if _, ok := ha[k]; !ok {
			t.Errorf("the HA profile drops %s", k)
		}
	}
	server := []string{"frontend", "internal-frontend", "history", "matching", "worker"}
	for _, c := range server {
		d := ha["Deployment/temporal-"+c]
		if d == nil {
			t.Fatalf("no Deployment temporal-%s", c)
		}
		spec := d["spec"].(map[string]any)
		if r, _ := spec["replicas"].(int); r != 2 {
			t.Errorf("temporal-%s: replicas %v, want 2", c, spec["replicas"])
		}
		tsc, _ := spec["template"].(map[string]any)["spec"].(map[string]any)["topologySpreadConstraints"].([]any)
		if len(tsc) != 1 || !strings.Contains(strings.ReplaceAll(toYAML(t, tsc), " ", ""), "app.kubernetes.io/component:"+c+"\n") {
			t.Errorf("temporal-%s: spread %v, want one hostname spread on its own pods", c, tsc)
		}
		pdb := ha["PodDisruptionBudget/temporal-"+c]
		if pdb == nil {
			t.Errorf("no PodDisruptionBudget for temporal-%s", c)
			continue
		}
		sel := pdb["spec"].(map[string]any)["selector"].(map[string]any)["matchLabels"].(map[string]any)
		if sel["app.kubernetes.io/component"] != c || sel["app.kubernetes.io/instance"] != "temporal" {
			t.Errorf("PodDisruptionBudget temporal-%s selects %v", c, sel)
		}
	}
	if r := ha["Deployment/temporal-web"]["spec"].(map[string]any)["replicas"]; r != 1 {
		t.Errorf("the staff-only UI must stay at one replica, got %v", r)
	}
	// Everything else is byte-for-byte what ../platform deploys.
	for k, v := range ha {
		if strings.HasPrefix(k, "PodDisruptionBudget/") {
			continue
		}
		if strings.HasPrefix(k, "Deployment/temporal-") && k != "Deployment/temporal-web" {
			continue
		}
		if toYAML(t, v) != toYAML(t, base[k]) {
			t.Errorf("the HA profile changes %s", k)
		}
	}
}

func toYAML(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
