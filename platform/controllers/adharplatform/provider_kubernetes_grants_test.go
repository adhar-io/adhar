package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Every kind a composition creates through a provider-kubernetes Object must be
// granted to provider-kubernetes. A server-side dry run as a cluster admin passes
// either way; the Object then fails at runtime with "... is forbidden", which is
// how the Organisation's per-tenant ClusterSecretStore never appeared on the
// DigitalOcean cluster (2026-11-29) and the Organisation never went Ready.
var objectManifestKind = regexp.MustCompile(`manifest:\s*\n\s+apiVersion:\s*["']?([A-Za-z0-9./-]+)["']?\s*\n\s+kind:\s*["']?([A-Za-z]+)`)

// The same, for a KCL composition that wraps each manifest in a helper,
// `_object("<resource name>", {apiVersion: ..., kind: ...})` (backup/velero.yaml):
// the YAML pattern above cannot see those, and until 2026-12-25 that hid a
// BackupPolicy whose Velero objects provider-kubernetes could not create.
var kclObjectHelperKind = regexp.MustCompile(`_object\("[^"]+",\s*\{\s*\n\s+apiVersion:\s*"([A-Za-z0-9./-]+)"\s*\n\s+kind:\s*"([A-Za-z]+)"`)

func pluralOf(kind string) string {
	k := strings.ToLower(kind)
	switch {
	case strings.HasSuffix(k, "y") && !strings.HasSuffix(k, "ay") && !strings.HasSuffix(k, "ey") && !strings.HasSuffix(k, "oy"):
		return k[:len(k)-1] + "ies"
	case strings.HasSuffix(k, "s"), strings.HasSuffix(k, "x"):
		return k + "es"
	}
	return k + "s"
}

func TestProviderKubernetesMayComposeEveryObjectKind(t *testing.T) {
	var role map[string]any
	for _, doc := range strings.Split(readConfigurationFile(t, "providers", "provider-runtime-rbac.yaml"), "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(doc), &m) == nil && m["kind"] == "ClusterRole" && dig(m, "metadata", "name") == "crossplane-provider-kubernetes-compose" {
			role = m
		}
	}
	if role == nil {
		t.Fatal("no ClusterRole crossplane-provider-kubernetes-compose in provider-runtime-rbac.yaml")
	}
	grants := kyvernoGrantsOf(role)
	// An Object with managementPolicies [Observe] only reads its resource.
	allowed := func(group, resource string, observeOnly bool) bool {
		for _, g := range grants {
			if g.allows(group, resource, "get") && (observeOnly || g.allows(group, resource, "create")) {
				return true
			}
		}
		return false
	}
	missing := map[string][]string{}
	seen := 0
	dir := filepath.Join(controlPlaneDir(t), "compositions")
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return nil
		}
		raw, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		src := string(raw)
		matches := append(objectManifestKind.FindAllStringSubmatchIndex(src, -1), kclObjectHelperKind.FindAllStringSubmatchIndex(src, -1)...)
		for _, idx := range matches {
			m := []string{src[idx[0]:idx[1]], src[idx[2]:idx[3]], src[idx[4]:idx[5]]}
			obj := strings.LastIndex(src[:idx[0]], "kind: Object")
			observeOnly := obj >= 0 && strings.Contains(src[obj:idx[0]], `managementPolicies: ["Observe"]`)
			group := ""
			if i := strings.LastIndex(m[1], "/"); i >= 0 {
				group = m[1][:i]
			}
			seen++
			if !allowed(group, pluralOf(m[2]), observeOnly) {
				key := group + "/" + pluralOf(m[2])
				missing[key] = append(missing[key], rel)
			}
		}
		return nil
	})
	if seen < 50 {
		t.Fatalf("found only %d Object manifests; the scan is not reading the compositions", seen)
	}
	keys := make([]string, 0, len(missing))
	for k := range missing {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Errorf("%s is composed through an Object (%s) but provider-kubernetes may not create it: add it to crossplane-provider-kubernetes-compose", k, strings.Join(missing[k], ", "))
	}
}
