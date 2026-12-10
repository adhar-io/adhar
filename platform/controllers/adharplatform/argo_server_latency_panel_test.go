package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// W5's acceptance is "the API latency panel has data" (design 0026 §5.10):
// argo-server's p95 is RECORDED in argo-workflows' rules.yaml, and a recording
// rule nobody draws is a number nobody reads. The delivery dashboard must chart
// the recorded series by method, and the rule must keep grpc_method, or the
// panel collapses every method into one line.
func TestTheDeliveryDashboardDrawsArgoServerLatency(t *testing.T) {
	const record = "adhar:argo_server_unary_latency_seconds:p95_5m"
	rules := readStackFile(t, argoPkg+"/manifests/platform/rules.yaml")
	m := regexp.MustCompile(`(?m)^\s*- record: ` + regexp.QuoteMeta(record) + `\s*\n\s*expr: (.*)$`).FindStringSubmatch(rules)
	if m == nil {
		t.Fatalf("argo-workflows rules.yaml no longer records %s", record)
	}
	if !strings.Contains(m[1], "grpc_method") {
		t.Errorf("%s is recorded without grpc_method (%s): the panel cannot split by method", record, m[1])
	}
	b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "observability", "kube-prometheus", "manifests", "dashboard-delivery-ci.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`by \(grpc_method\) \(` + regexp.QuoteMeta(record) + `\)`).Match(b) {
		t.Errorf("dashboard-delivery-ci.yaml draws no %s by grpc_method: the recorded argo-server latency is charted nowhere "+
			"(add it in dash_delivery.py and run build-service-dashboards.py)", record)
	}
}
