package adharplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// The Tekton release manifests do not carry what this platform needs from
// them; generate-manifests.sh adds it after every download. Two of these
// settings (the default pod template and set-security-context) lived only as
// hand-edits of install.yaml until the v0.65.0 -> v1.18.0 move of 2026-11-27,
// where a plain regeneration would have dropped them without a word. This
// reads the OUTPUT, so a generator that stops applying one fails here and not
// on a cluster.
func TestTektonInstallCarriesThePlatformSettings(t *testing.T) {
	docs := docsOf(t, "application/tekton/manifests/install.yaml")

	// Every TaskRun pod gets fsGroup 1000, re-applied on every mount: the Tasks
	// run as uid 1000 and must be able to write the shared workspace
	// (java.nio.file.AccessDeniedException: /workspace/source/.m2 otherwise).
	var tpl map[string]any
	raw, _ := sgDig(findDoc(t, docs, "ConfigMap", "config-defaults"), "data", "default-pod-template").(string)
	if err := sigsyaml.Unmarshal([]byte(raw), &tpl); err != nil || tpl == nil {
		t.Fatalf("config-defaults carries no default-pod-template (%q, %v); regenerating dropped it", raw, err)
	}
	if fmt.Sprint(sgDig(tpl, "securityContext", "fsGroup")) != "1000" || sgDig(tpl, "securityContext", "fsGroupChangePolicy") != "Always" {
		t.Errorf("default-pod-template must set fsGroup 1000 with fsGroupChangePolicy Always, got %v", tpl)
	}

	flags := findDoc(t, docs, "ConfigMap", "feature-flags")
	// Tekton stamps a securityContext on the containers it injects; without it
	// every TaskRun pod is refused where Pod Security `restricted` applies.
	if sgDig(flags, "data", "set-security-context") != "true" {
		t.Errorf("feature-flags set-security-context is %v, want \"true\"", sgDig(flags, "data", "set-security-context"))
	}

	// Metrics stay on a Prometheus endpoint: the ServiceMonitors scrape
	// http-metrics. Since v1.10.0 the key is `metrics-protocol`, and any other
	// value (grpc, none) turns the endpoint off while the scrape target stays.
	for _, cm := range []string{"config-observability", "config-observability-triggers"} {
		if v := sgDig(findDoc(t, docs, "ConfigMap", cm), "data", "metrics-protocol"); v != "prometheus" {
			t.Errorf("%s metrics-protocol is %v, want prometheus (the tekton ServiceMonitors scrape it)", cm, v)
		}
	}

	workloads := 0
	seen := map[string]bool{}
	for _, d := range docs {
		kind, name := fmt.Sprint(d["kind"]), fmt.Sprint(sgDig(d, "metadata", "name"))
		switch kind {
		case "Namespace":
			// Rebased onto adhar-system it would stamp Pod Security
			// `restricted` on the platform namespace.
			t.Errorf("install.yaml ships Namespace/%s; the generator must drop Tekton's Namespace objects", name)
		case "Deployment", "StatefulSet":
			workloads++
			// One namespace means a <NAME>_PORT env var per Service; the
			// triggers webhook parses WEBHOOK_PORT as an integer and panics.
			if sgDig(d, "spec", "template", "spec", "enableServiceLinks") != false {
				t.Errorf("%s/%s must set enableServiceLinks: false", kind, name)
			}
		case "Secret":
			// policy-controller owns Secret/webhook-certs by a compiled-in name.
			if name == "webhook-certs" {
				t.Error("install.yaml ships Secret/webhook-certs; the generator must rename it tekton-webhook-certs")
			}
		}
		if ns := sgDig(d, "metadata", "namespace"); ns != nil && ns != "adhar-system" {
			t.Errorf("%s/%s is in namespace %v; every package installs into adhar-system (ADR-0011)", kind, name, ns)
		}
		key := fmt.Sprintf("%v|%s|%s", d["apiVersion"], kind, name)
		if seen[key] {
			t.Errorf("%s/%s appears twice in install.yaml (Argo CD RepeatedResourceWarning; the last copy wins)", kind, name)
		}
		seen[key] = true
	}
	if workloads < 8 {
		t.Fatalf("found %d Tekton workloads in install.yaml, expected the eight of pipelines, triggers and dashboard", workloads)
	}
}

// tektonRemovedMetrics are the series Tekton stopped exporting between
// v0.65.0 and v1.18.0. A panel or alert that still reads one is not an error
// anywhere: it shows "No data", which on an alert reads as "healthy".
var tektonRemovedMetrics = []struct {
	re  *regexp.Regexp
	why string
}{
	{regexp.MustCompile(`tekton_pipelines_controller_(work_queue|workqueue)_\w+`),
		"work-queue metrics are knative's kn_workqueue_* since Pipelines v1.10.0 (label `name`)"},
	{regexp.MustCompile(`tekton_pipelines_controller_reconcile_(count|latency)\w*`),
		"removed in Pipelines v1.10.0; use kn_workqueue_adds_total / kn_workqueue_process_duration_seconds"},
	{regexp.MustCompile(`tekton_pipelines_controller_(client_(latency|results)|go_)\w*`),
		"client and Go runtime metrics lost the tekton_pipelines_controller_ prefix in Pipelines v1.10.0"},
	{regexp.MustCompile(`tekton_pipelines_controller_(pipelinerun_count|taskrun_count|running_pipelineruns_count|running_taskruns_count|running_taskruns_throttled_by_(quota|node)_count|running_pipelineruns_waiting_on_(pipeline|task)_resolution_count)\b`),
		"the deprecated *_count names were removed in Pipelines v1.3.0; the same series without _count remain " +
			"(running_TASKRUNS_waiting_on_task_resolution_count is the one that kept its _count)"},
	{regexp.MustCompile(`tekton_pipelines_controller_taskruns_pod_latency_milliseconds(\{|\)|\s|$|[^_\w])`),
		"a histogram since Pipelines v1.11.0: read _bucket through histogram_quantile, the bare name has no series"},
	{regexp.MustCompile(`\bcontroller_reconcile_(count|latency)\w*`),
		"the Triggers controller dropped knative's OpenCensus reconcile metrics with its OpenTelemetry migration; use kn_workqueue_*"},
	// Triggers v0.36.0 (OpenCensus -> OpenTelemetry): the infrastructure metrics
	// lost their prefix, and the EventListener SINK's two counters were renamed.
	// The sink's are the ones a "pushes received / runs created" panel reads.
	{regexp.MustCompile(`tekton_triggers_controller_(workqueue|client)_\w+`),
		"Triggers v0.36.0 renamed its work-queue and client metrics to knative's kn_workqueue_* / http_client_* / kn_k8s_client_*"},
	{regexp.MustCompile(`\beventlistener_event_received_count\b`),
		"renamed eventlistener_event_received_total in Triggers v0.36.0"},
	{regexp.MustCompile(`\beventlistener_triggered_resources($|[^_\w])`),
		"renamed eventlistener_triggered_resources_total in Triggers v0.36.0"},
}

// tektonMetricMention is what makes a file worth scanning: any series either
// Tekton component exports, under its old name or its new one.
var tektonMetricMention = regexp.MustCompile(`tekton_pipelines_controller_|tekton_triggers_controller_|controller_reconcile_|\beventlistener_`)

// Each removed-metric pattern must catch the name it was written for and spare
// the name that replaced it: a pattern that also matches the replacement
// would push a correct dashboard back onto a dead series to quiet the guard.
func TestRemovedTektonMetricPatternsSpareTheirReplacements(t *testing.T) {
	removed := []string{
		"tekton_pipelines_controller_workqueue_depth",
		"tekton_pipelines_controller_reconcile_latency_bucket",
		"tekton_pipelines_controller_client_latency",
		"tekton_pipelines_controller_go_goroutines",
		"tekton_pipelines_controller_pipelinerun_count",
		"tekton_pipelines_controller_running_pipelineruns_waiting_on_task_resolution_count",
		"max(tekton_pipelines_controller_taskruns_pod_latency_milliseconds{job=\"x\"})",
		"controller_reconcile_count",
		"tekton_triggers_controller_workqueue_depth",
		"rate(eventlistener_event_received_count[5m])",
		"sum(eventlistener_triggered_resources{kind=\"PipelineRun\"})",
	}
	current := []string{
		"kn_workqueue_depth",
		"tekton_pipelines_controller_pipelinerun_total",
		"tekton_pipelines_controller_running_pipelineruns_waiting_on_task_resolution",
		"tekton_pipelines_controller_running_taskruns_waiting_on_task_resolution_count",
		"tekton_pipelines_controller_taskruns_pod_latency_milliseconds_bucket",
		"controller_eventlistener_count",
		"rate(eventlistener_event_received_total[5m])",
		"sum(eventlistener_triggered_resources_total{kind=\"PipelineRun\"})",
		"eventlistener_http_duration_seconds_bucket",
	}
	hits := func(s string) []string {
		var out []string
		for _, m := range tektonRemovedMetrics {
			if m.re.MatchString(s) {
				out = append(out, m.re.String())
			}
		}
		return out
	}
	for _, s := range removed {
		if len(hits(s)) == 0 {
			t.Errorf("%s is no longer exported, but no pattern catches it", s)
		}
		if !tektonMetricMention.MatchString(s) {
			t.Errorf("%s would not even get its file scanned", s)
		}
	}
	for _, s := range current {
		if h := hits(s); len(h) != 0 {
			t.Errorf("%s is exported by the pinned release, but %v flags it", s, h)
		}
	}
}

// No dashboard, alert or recording rule in the stack reads a Tekton metric the
// pinned release no longer exports (the dashboards' builders included, so the
// next rebuild cannot bring one back).
func TestNothingReadsATektonMetricTheReleaseNoLongerExports(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")
	read := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch filepath.Ext(path) {
		case ".yaml", ".yml", ".py", ".json", ".tmpl":
		default:
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		s := string(b)
		if !tektonMetricMention.MatchString(s) {
			return nil
		}
		read++
		rel, _ := filepath.Rel(root, path)
		for _, m := range tektonRemovedMetrics {
			if hit := m.re.FindString(s); hit != "" {
				t.Errorf("%s reads %s: %s", rel, strings.TrimSpace(hit), m.why)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The delivery dashboard, the platform front page and their two builders.
	if read < 4 {
		t.Fatalf("only %d files mention a Tekton metric; this guard is not reading the dashboards", read)
	}
}
