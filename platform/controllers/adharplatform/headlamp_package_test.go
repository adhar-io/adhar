package adharplatform

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Headlamp (observability/headlamp) is rendered with `helm template`, which is
// always a fresh install. Two things a regeneration could silently undo:
//
//   - the ServiceAccount holds NO cluster-wide role. Every call Headlamp makes
//     carries the signed-in user's own Keycloak token, so the cluster-admin
//     binding the chart created until 0.47.0 only meant that anything reading
//     the pod's token was cluster-admin;
//   - every plugin, and pluginctl itself, is pinned: unpinned, the sidecar
//     installs whatever ArtifactHub and npm hold when each pod starts, so two
//     pods of one release can run different plugins.
func TestHeadlampHasNoClusterAdminAndPinsItsPlugins(t *testing.T) {
	const dir = "observability/headlamp/"
	docs := obsDocs(t, dir+"manifests/install.yaml")
	for _, d := range docs {
		if d["kind"] != "ClusterRoleBinding" && d["kind"] != "RoleBinding" {
			continue
		}
		for _, s := range toSlice(d["subjects"]) {
			if sm, _ := s.(map[string]any); sm["kind"] == "ServiceAccount" && sm["name"] == "headlamp" {
				meta, _ := d["metadata"].(map[string]any)
				t.Errorf("%s %v binds Headlamp's ServiceAccount to %v; users' own tokens carry their RBAC", d["kind"], meta["name"], d["roleRef"])
			}
		}
	}

	cm := obsDocNamed(t, docs, "ConfigMap", "headlamp-plugin-config")
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["plugin.yml"].(string)
	var cfg struct {
		Plugins []struct{ Name, Source, Version string }
	}
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil || len(cfg.Plugins) == 0 {
		t.Fatalf("no plugins in headlamp-plugin-config (%v)", err)
	}
	for _, p := range cfg.Plugins {
		if p.Version == "" {
			t.Errorf("plugin %s is not pinned to a version", p.Name)
		}
	}

	dep := obsDocNamed(t, docs, "Deployment", "headlamp")
	var images []string
	var pluginctl string
	spec, _ := dep["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	for _, c := range toSlice(podSpec["containers"]) {
		cm, _ := c.(map[string]any)
		images = append(images, cm["image"].(string))
		for _, a := range append(toStrings(cm["args"]), toStrings(cm["command"])...) {
			if m := regexp.MustCompile(`@headlamp-k8s/pluginctl@(\S+)`).FindStringSubmatch(a); m != nil {
				pluginctl = m[1]
			}
		}
	}
	if pluginctl == "" || pluginctl == "latest" {
		t.Errorf("pluginctl runs as %q; pin pluginsManager.version", pluginctl)
	}

	// The chart, the image and the marketplace contract name one release.
	gen := readStackFile(t, dir+"generate-manifests.sh")
	chart := regexp.MustCompile(`CHART_VERSION="([^"]+)"`).FindStringSubmatch(gen)
	if chart == nil {
		t.Fatal("no CHART_VERSION in generate-manifests.sh")
	}
	if !strings.Contains(strings.Join(images, " "), "ghcr.io/headlamp-k8s/headlamp:v"+chart[1]) {
		t.Errorf("chart %s but the images are %v: regenerate install.yaml", chart[1], images)
	}
	contract := readStackFile(t, dir+"adhar-package.yaml")
	if !strings.Contains(contract, `version: "`+chart[1]+`"`) {
		t.Errorf("adhar-package.yaml does not carry version %s", chart[1])
	}
}
