package adharplatform

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestFalcoModernProbeLoadsOnScalarSiginfoKernels pins the Falco agent at a
// version whose modern eBPF probe loads on current kernels.
//
// Kernel commit 77515ab12e49 ("bpf: Mark signal tracepoint siginfo arguments
// as scalar") exposes the `info` argument of signal_deliver to tp_btf programs
// as a scalar. Falco <= 0.44 (libs 0.25 / driver 10.x) dereferences it
// directly, the verifier refuses the program ("R9 invalid mem access
// 'scalar'"), and since the modern probe loads as one object every agent exits
// with "Initialization issues during scap_init": on the GCP cluster
// (7.0.0-1018-gcp, 2026-12-05) every node's agent crash-looped and Falco saw
// nothing. falcosecurity/libs#3119 (libs 0.26.1, driver 11.0.1, Falco 0.45.1)
// reads it through BPF_CORE_READ.
//
// Three places must agree, because install.yaml is generated: the rendered
// image, the chart version the generator renders from (a regeneration at the
// old pin would silently bring 0.44 back), and the contract's version.
func TestFalcoModernProbeLoadsOnScalarSiginfoKernels(t *testing.T) {
	const (
		minFalco = "0.45.1" // first release carrying libs 0.26.1 (falcosecurity/libs#3119)
		minChart = "9.2.1"  // falcosecurity/falco chart shipping Falco 0.45.1
	)

	var values struct {
		Driver struct {
			Kind string `json:"kind"`
		} `json:"driver"`
	}
	if err := yaml.Unmarshal([]byte(readStackFile(t, "security/falco/values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	if values.Driver.Kind != "modern_ebpf" {
		t.Fatalf("security/falco driver.kind = %q; this guard assumes modern_ebpf (kmod needs a module build per cloud kernel) — revisit it if the driver changes", values.Driver.Kind)
	}

	install := readStackFile(t, "security/falco/manifests/install.yaml")
	images := regexp.MustCompile(`image:\s*"?docker\.io/falcosecurity/falco:([0-9][^"\s]*)`).FindAllStringSubmatch(install, -1)
	if len(images) == 0 {
		t.Fatal("security/falco/manifests/install.yaml renders no docker.io/falcosecurity/falco image")
	}
	for _, m := range images {
		if versionLess(m[1], minFalco) {
			t.Errorf("Falco agent image is %s; below %s its modern eBPF signal_deliver program fails the verifier on kernels with scalar siginfo (77515ab12e49) and every agent crash-loops", m[1], minFalco)
		}
	}

	gen := readStackFile(t, "security/falco/generate-manifests.sh")
	cm := regexp.MustCompile(`(?m)^CHART_VERSION="([^"]+)"`).FindStringSubmatch(gen)
	if cm == nil {
		t.Fatal("security/falco/generate-manifests.sh sets no CHART_VERSION")
	}
	chart := cm[1]
	if versionLess(chart, minChart) {
		t.Errorf("generate-manifests.sh renders chart %s; a regeneration would bring back a Falco older than %s (needs chart >= %s)", chart, minFalco, minChart)
	}
	if !strings.Contains(install, "helm.sh/chart: falco-"+chart+"\n") {
		t.Errorf("install.yaml was not rendered from chart %s (the generator's pin): regenerate it with generate-manifests.sh", chart)
	}

	var contract struct {
		Version string `json:"version"`
	}
	if err := yaml.Unmarshal([]byte(readStackFile(t, "security/falco/adhar-package.yaml")), &contract); err != nil {
		t.Fatal(err)
	}
	if contract.Version != chart {
		t.Errorf("security/falco/adhar-package.yaml version = %q, generator renders chart %q", contract.Version, chart)
	}
}

// versionLess compares dotted numeric versions ("0.44.1" < "0.45.1"); a
// pre-release or build suffix on a component is ignored.
func versionLess(a, b string) bool {
	num := func(parts []string, i int) int {
		if i >= len(parts) {
			return 0
		}
		n, _ := strconv.Atoi(strings.FieldsFunc(parts[i], func(r rune) bool { return r == '-' || r == '+' })[0])
		return n
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		if x, y := num(pa, i), num(pb, i); x != y {
			return x < y
		}
	}
	return false
}

// TestFalcoWatchesEveryNodePool: the chart tolerates only the control plane,
// so the platform's NoSchedule-tainted pools (models, batch) ran with no Falco
// agent at all — 5 agents on a 6-node GCP cluster (2026-12-05), the missing one
// on the node serving models. Checked in the rendered DaemonSet and in
// values.yaml, which the next generate-manifests.sh renders from.
func TestFalcoWatchesEveryNodePool(t *testing.T) {
	var values struct {
		Tolerations []collectorToleration `json:"tolerations"`
	}
	if err := yaml.Unmarshal([]byte(readStackFile(t, "security/falco/values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	checkPoolTolerations(t, "the Falco agent", "security/falco/values.yaml", values.Tolerations)

	found := false
	for _, doc := range strings.Split(readStackFile(t, "security/falco/manifests/install.yaml"), "\n---") {
		var ds struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Tolerations []collectorToleration `json:"tolerations"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &ds) != nil || ds.Kind != "DaemonSet" || ds.Metadata.Name != "falco" {
			continue
		}
		found = true
		checkPoolTolerations(t, "the Falco agent", "DaemonSet/falco", ds.Spec.Template.Spec.Tolerations)
	}
	if !found {
		t.Fatal("security/falco/manifests/install.yaml renders no DaemonSet/falco")
	}
}
