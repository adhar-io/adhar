package adharplatform

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// DurableWorkerTaskFailures read `temporal_workflow_task_execution_failed`,
// which the Java SDK (Micrometer) exports as `..._total`, so the alert could
// never fire for a Java worker (found building the springboot-temporal-worker
// template, 2026-12-07). The rule must match both spellings: workers are
// written in any SDK.
func TestDurableWorkerTaskFailureAlertMatchesEverySDK(t *testing.T) {
	raw, err := os.ReadFile("../../controlplane/configuration/compositions/durableworker/local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `temporal_workflow_task_execution_failed(_total)?`) {
		t.Error("DurableWorkerTaskFailures does not match the Java SDK's _total counter")
	}
	if regexp.MustCompile(`rate\(temporal_workflow_task_execution_failed\{`).MatchString(s) {
		t.Error("DurableWorkerTaskFailures still reads only the bare counter name")
	}
}
