package adharplatform

// W5 (docs/design/0026 §14): argo-server's API metrics. v4.1.6 serves /metrics
// on the UI port and authenticates it like any API call
// (server/apiserver/argoserver.go): in client mode a bearer token passes once a
// SelfSubjectReview made with it succeeds, with no RBAC check after. The scrape
// identity therefore needs no grant at all, and is given none — its token can
// only say who it is, so a leak of it reads nothing.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const argoServerMetricsSA = "argo-server-metrics"

func TestArgoServerMetricsScrapeAuthenticates(t *testing.T) {
	docs := argoDocs(t, "manifests/platform/metrics.yaml")
	pm := argoFind(docs, "PodMonitor", "argo-workflows-server")
	if pm == nil {
		t.Fatal("metrics.yaml has no PodMonitor argo-workflows-server: the API latency has no data")
	}
	if dig(pm, "spec", "selector", "matchLabels", "app") != "argo-server" || dig(pm, "spec", "jobLabel") != "app" {
		t.Errorf("the PodMonitor selects %v with jobLabel %v; want app: argo-server, so job=\"argo-server\" (rules.yaml)",
			dig(pm, "spec", "selector"), dig(pm, "spec", "jobLabel"))
	}
	eps := asList(dig(pm, "spec", "podMetricsEndpoints"))
	if len(eps) != 1 {
		t.Fatalf("the PodMonitor has %d endpoints; want one", len(eps))
	}
	ep, _ := eps[0].(map[string]any)
	// The UI port, in the scheme the server speaks.
	if ep["port"] != "web" || ep["path"] != "/metrics" {
		t.Errorf("the PodMonitor scrapes %v%v; argo-server serves /metrics on its `web` port", ep["port"], ep["path"])
	}
	if !strings.Contains(readStackFile(t, argoPkg+"/manifests/base/install.yaml"), "containerPort: 2746\n          name: web") {
		t.Error("argo-server's container no longer names port 2746 `web`; the PodMonitor scrapes nothing")
	}
	patch := readStackFile(t, argoPkg+"/manifests/platform/server-patch.yaml")
	if want := map[bool]string{true: "http", false: "https"}[strings.Contains(patch, "--secure=false")]; ep["scheme"] != want {
		t.Errorf("the PodMonitor scrapes %v; argo-server serves %s", ep["scheme"], want)
	}
	// Auth stays ON: off, the endpoint would be public through the Gateway route.
	if strings.Contains(patch, "ARGO_SERVER_METRICS_AUTH") {
		t.Error("server-patch.yaml sets ARGO_SERVER_METRICS_AUTH; /metrics shares the UI port and route, so it must stay authenticated")
	}
	if !strings.Contains(patch, "--auth-mode=client") {
		t.Error("argo-server no longer runs --auth-mode=client; a Kubernetes token no longer authenticates the scrape")
	}
	if got := mustJSON(ep["authorization"]); got != `{"credentials":{"key":"token","name":"argo-server-metrics-token"},"type":"Bearer"}` {
		t.Errorf("the PodMonitor authorization = %s; want a Bearer token from Secret argo-server-metrics-token", got)
	}

	sec := argoFind(docs, "Secret", "argo-server-metrics-token")
	if sec == nil || sec["type"] != "kubernetes.io/service-account-token" ||
		dig(sec, "metadata", "annotations", "kubernetes.io/service-account.name") != argoServerMetricsSA {
		t.Errorf("Secret argo-server-metrics-token = %v; want the token of ServiceAccount %s", sec, argoServerMetricsSA)
	}
	sa := argoFind(docs, "ServiceAccount", argoServerMetricsSA)
	if sa == nil || sa["automountServiceAccountToken"] != false {
		t.Errorf("ServiceAccount %s = %v; want it declared, never mounted into a pod", argoServerMetricsSA, sa)
	}
}

// Nothing anywhere binds the scrape identity to a role: no grant is needed.
func TestArgoServerMetricsIdentityHoldsNothing(t *testing.T) {
	allowed := map[string]bool{
		filepath.FromSlash(argoPkg + "/manifests/platform/metrics.yaml"): true,
		filepath.FromSlash(argoPkg + "/manifests/platform/rules.yaml"):   true,
	}
	roots := map[string]string{stackPackagesDir(t): "", controlPlaneDir(t): "controlplane"}
	for root, label := range roots {
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if ext := filepath.Ext(p); ext != ".yaml" && ext != ".yml" && ext != ".tmpl" && ext != ".json" {
				return nil
			}
			raw, _ := os.ReadFile(p)
			if !strings.Contains(string(raw), argoServerMetricsSA) {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			if label == "" && allowed[rel] {
				return nil
			}
			t.Errorf("%s names %s; the argo-server scrape identity must hold no grant and appear nowhere else",
				filepath.Join(label, rel), argoServerMetricsSA)
			return nil
		})
	}
	for _, kind := range []string{"Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding"} {
		for _, d := range argoDocs(t, "manifests/platform/metrics.yaml") {
			if d["kind"] == kind {
				t.Errorf("metrics.yaml declares a %s; the scrape identity needs none", kind)
			}
		}
	}
	rules := readStackFile(t, argoPkg+"/manifests/platform/rules.yaml")
	for _, want := range []string{`grpc_server_handling_seconds_bucket{job="argo-server"`, `up{job="argo-server"`} {
		if !strings.Contains(rules, want) {
			t.Errorf("rules.yaml does not read %s… — the scrape would have no consumer, or a broken token no alert", want)
		}
	}
}
