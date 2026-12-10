package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// envValue returns the value of name in the first container of the named
// Deployment among docs.
func deploymentEnv(docs []map[string]any, deployment, name string) (string, bool) {
	for _, d := range docs {
		if d["kind"] != "Deployment" || dig(d, "metadata", "name") != deployment {
			continue
		}
		for _, c := range asList(dig(d, "spec", "template", "spec", "containers")) {
			cm, _ := c.(map[string]any)
			for _, e := range asList(cm["env"]) {
				em, _ := e.(map[string]any)
				if em["name"] == name {
					v, _ := em["value"].(string)
					return v, true
				}
			}
		}
	}
	return "", false
}

// The console publishes io.adhar.workflow.run.* and reads durable approvals
// back off the bus, both only while ADHAR_EVENTS_BRIDGE_URL is set; on AWS
// (2026-12-10) it was not, so no run.failed event existed and no approver was
// notified. It names the same bridge the manager publishes to.
func TestTheConsolePublishesToTheManagersEventBridge(t *testing.T) {
	const key = "ADHAR_EVENTS_BRIDGE_URL"
	// manager.yaml is a Go template; read the value as text.
	raw, err := os.ReadFile(filepath.Join("..", "resources", "manager", "manager.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`- name: ` + key + `\s+value: (\S+)`).FindSubmatch(raw)
	if m == nil {
		t.Fatalf("the manager sets no %s", key)
	}
	manager := string(m[1])
	console, ok := deploymentEnv(readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "core", "adhar-console", "manifests", "install.yaml")), "adhar-console", key)
	if !ok {
		t.Fatalf("the console sets no %s: its event publisher and approval consumer are off", key)
	}
	if console != manager {
		t.Errorf("the console publishes to %q, the manager to %q", console, manager)
	}
}
