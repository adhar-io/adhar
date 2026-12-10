package adharplatform

import (
	"path/filepath"
	"strings"
	"testing"
)

// Alloy's annotated_pods scrape keeps every pod annotated
// prometheus.io/scrape: "true" — and pod discovery yields one target PER
// DECLARED CONTAINER PORT, or one on :80 for a pod that declares none. Until
// 2026-12-11 the relabel rules never read prometheus.io/port, path or scheme,
// so on the AWS cluster 78 of the job's 114 targets were down for ever: the
// adhar manager was scraped over HTTP on its webhook port (a TLS handshake
// error in its log every minute), the hostNetwork Cilium agents on :80, the
// kourier gateway on its admin ports. This evaluates the rules the way
// Prometheus does, over targets shaped like the ones discovery produced there.
func TestAlloyScrapesOnlyThePortAPodAdvertises(t *testing.T) {
	cfg, _ := alloyConfig(t)
	rules := parseRelabelRules(t, alloyBlock(t, cfg, `discovery.relabel "scrape_pods"`))

	const port, path, scheme, scrape = "__meta_kubernetes_pod_annotation_prometheus_io_port",
		"__meta_kubernetes_pod_annotation_prometheus_io_path",
		"__meta_kubernetes_pod_annotation_prometheus_io_scheme",
		"__meta_kubernetes_pod_annotation_prometheus_io_scrape"
	cases := []struct {
		name               string
		in                 map[string]string
		addr, mpath, schem string // "" = the label is not set by the rules
	}{
		{"the manager's webhook port becomes its metrics port",
			map[string]string{"__address__": "10.244.0.23:9443", scrape: "true", port: "8080"}, "10.244.0.23:8080", "", ""},
		{"the manager's metrics port stays",
			map[string]string{"__address__": "10.244.0.23:8080", scrape: "true", port: "8080"}, "10.244.0.23:8080", "", ""},
		{"a hostNetwork pod with no declared port gets the advertised one",
			map[string]string{"__address__": "10.0.8.26", scrape: "true", port: "9962"}, "10.0.8.26:9962", "", ""},
		{"a pod that advertises no port keeps the discovered one",
			map[string]string{"__address__": "10.244.2.25:8090", scrape: "true"}, "10.244.2.25:8090", "", ""},
		{"path and scheme are honoured",
			map[string]string{"__address__": "10.244.1.9:15020", scrape: "true", port: "15020", path: "/stats/prometheus", scheme: "https"},
			"10.244.1.9:15020", "/stats/prometheus", "https"},
	}
	for _, c := range cases {
		out := relabelFull(t, rules, c.in)
		if out == nil {
			t.Errorf("%s: the target was dropped", c.name)
			continue
		}
		if out["__address__"] != c.addr {
			t.Errorf("%s: __address__ = %q, want %q", c.name, out["__address__"], c.addr)
		}
		if out["__metrics_path__"] != c.mpath {
			t.Errorf("%s: __metrics_path__ = %q, want %q", c.name, out["__metrics_path__"], c.mpath)
		}
		if out["__scheme__"] != c.schem {
			t.Errorf("%s: __scheme__ = %q, want %q", c.name, out["__scheme__"], c.schem)
		}
	}
	if relabelFull(t, rules, map[string]string{"__address__": "10.244.3.3:8080"}) != nil {
		t.Error("a pod without prometheus.io/scrape: \"true\" is scraped")
	}
}

// The Temporal package scrapes its servers through its own ServiceMonitor
// (manifests/platform/metrics.yaml, with the namespace relabelling), and the
// temporal-internal CiliumNetworkPolicy admits only that path. Chart 1.8.0
// stamps prometheus.io/scrape on every server pod unless EACH component turns
// it off — the global server.metrics.annotations.enabled: false is overridden
// by the per-component default — so Alloy scraped all ten pods a second time
// and every one of those targets timed out (AWS, 2026-12-11).
func TestTemporalServersDoNotAdvertiseASecondScrape(t *testing.T) {
	for _, d := range readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "application/temporal/manifests/base/install.yaml")) {
		name, _ := dig(d, "metadata", "name").(string)
		for _, where := range [][]string{{"metadata", "annotations"}, {"spec", "template", "metadata", "annotations"}} {
			if ann, ok := dig(d, where...).(map[string]interface{}); ok {
				if _, has := ann["prometheus.io/scrape"]; has {
					t.Errorf("%v %s carries prometheus.io/scrape at %s: Alloy scrapes it past the network policy that admits only Prometheus; "+
						"set server.<component>.metrics.annotations.enabled: false in values.yaml and regenerate",
						d["kind"], name, strings.Join(where, "."))
				}
			}
		}
	}
}
