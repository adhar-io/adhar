package batch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// FU-13 landed the D7 descriptor and the seed-time root queue as *.yaml.tmpl:
// the root queue in core/volcano, the descriptor in the adhar-batch-volcano
// element (core/adhar-batch/manifests/volcano, moved 2026-12-15). The canary's preflight reads the descriptor's keys, its A2.10
// scenario removes the descriptor by switching off the element whose
// manifestPath holds it, and its leaves hang under the root queue it names:
// the shipped files must say what the canary reads.

var (
	volcanoManifests      = filepath.Join(repoStack, "packages", "core", "volcano", "manifests")
	batchVolcanoManifests = filepath.Join(repoStack, "packages", "core", "adhar-batch", "manifests", "volcano")
)

func readManifest(t *testing.T, dir, name string) map[string]interface{} {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("%s ships no %s (FU-13): %v", dir, name, err)
	}
	var m map[string]interface{}
	if err := yaml.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s does not parse as YAML before its seed-time render: %v", name, err)
	}
	return m
}

func TestTheShippedDescriptorIsWhatThePreflightReads(t *testing.T) {
	d := readManifest(t, batchVolcanoManifests, "scheduler-descriptor.yaml.tmpl")
	md, _ := d["metadata"].(map[string]interface{})
	if d["kind"] != "ConfigMap" || md["name"] != DescriptorName || md["namespace"] != "adhar-system" {
		t.Fatalf("the descriptor is %v %v/%v, the canary reads ConfigMap adhar-system/%s", d["kind"], md["namespace"], md["name"], DescriptorName)
	}
	data, _ := d["data"].(map[string]interface{})
	if data["scheduler"] != "volcano" || data["rootQueue"] != RootQueue {
		t.Errorf("descriptor scheduler %v rootQueue %v, the preflight wants volcano / %s", data["scheduler"], data["rootQueue"], RootQueue)
	}
	for _, k := range []string{"version", "gang", "prodDeservedCPU", "prodDeservedMemory"} {
		if v, _ := data[k].(string); v == "" {
			t.Errorf("descriptor has no %s, which the preflight requires", k)
		}
	}
	q := readManifest(t, volcanoManifests, "root-queue.yaml.tmpl")
	qmd, _ := q["metadata"].(map[string]interface{})
	if q["kind"] != "Queue" || qmd["name"] != RootQueue {
		t.Errorf("the root queue is %v %v, the canary's leaves hang under Queue %s", q["kind"], qmd["name"], RootQueue)
	}
}

// A2.10 finds the element by the descriptor's Argo CD tracking id; on a fresh
// cluster that is the element whose manifestPath holds the file. It must be
// adhar-batch-volcano, not volcano: switching the engine off wedges its cascade
// on the root queue's child queues (EKS, 2026-12-10), and RemovalUnsafe skips it.
func TestTheDescriptorShipsInTheElementA2_10SwitchesOff(t *testing.T) {
	_, declared, err := appsetElements(readLocalAppSet(t))
	if err != nil {
		t.Fatal(err)
	}
	if !declared["adhar-batch-volcano"] {
		t.Fatal("the local ApplicationSet declares no adhar-batch-volcano element")
	}
	appset := string(readLocalAppSet(t))
	i := strings.Index(appset, `name: "adhar-batch-volcano"`)
	if i < 0 {
		t.Fatal(`no name: "adhar-batch-volcano" in the local ApplicationSet`)
	}
	rest := appset[i:]
	if j := strings.Index(rest[1:], "- name: "); j > 0 {
		rest = rest[:j+1]
	}
	if !strings.Contains(rest, `manifestPath: "core/adhar-batch/manifests/volcano"`) {
		t.Errorf("the adhar-batch-volcano element does not sync core/adhar-batch/manifests/volcano, where the descriptor ships:\n%s", rest)
	}
	if RemovalUnsafe("adhar-batch-volcano", true) != "" {
		t.Error("A2.10 refuses to switch off adhar-batch-volcano on a cluster it was pointed at; that element carries nothing of the engine")
	}
}
