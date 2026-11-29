package adharplatform

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const certManagerPackage = "../../stack/packages/security/cert-manager/"

func readCertManagerFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(certManagerPackage + rel)
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(b)
}

// install.yaml is GENERATED: the version lives in generate-manifests.sh, and the
// contract and the rendered images must say the same thing. A bump that edits one
// of the three ships a marketplace card naming a version the cluster does not run,
// or a generator that silently downgrades on its next run.
func TestCertManagerVersionIsPinnedOnceAndAgreesEverywhere(t *testing.T) {
	gen := regexp.MustCompile(`(?m)^CHART_VERSION="(v[0-9.]+)"$`).FindStringSubmatch(readCertManagerFile(t, "generate-manifests.sh"))
	if gen == nil {
		t.Fatal("generate-manifests.sh no longer pins CHART_VERSION")
	}
	want := gen[1]

	contract := regexp.MustCompile(`(?m)^version: "([^"]+)"$`).FindStringSubmatch(readCertManagerFile(t, "adhar-package.yaml"))
	if contract == nil || contract[1] != want {
		t.Errorf("adhar-package.yaml version = %v, generator pins %s", contract, want)
	}

	install := readCertManagerFile(t, "manifests/install.yaml")
	images := regexp.MustCompile(`image: "quay\.io/jetstack/(cert-manager-[a-z]+):([^"]+)"`).FindAllStringSubmatch(install, -1)
	seen := map[string]bool{}
	for _, m := range images {
		seen[m[1]] = true
		if m[2] != want {
			t.Errorf("install.yaml runs %s:%s, generator pins %s — regenerate, do not hand-edit", m[1], m[2], want)
		}
	}
	for _, c := range []string{"cert-manager-controller", "cert-manager-webhook", "cert-manager-cainjector"} {
		if !seen[c] {
			t.Errorf("install.yaml carries no %s image (looked on quay.io/jetstack; a moved registry also needs a kind registry mirror)", c)
		}
	}
}

// Everything this platform changes about the chart must be in values.yaml, because
// install.yaml is overwritten by every regeneration. The webhook's probe timeout
// was once fixed by hand in install.yaml only (chart default 1s, which kills a
// healthy webhook on a loaded node); the next bump would have reverted it with no
// diff anyone would read among 14,000 lines. Each row is a values key AND the
// rendered line it must produce.
func TestCertManagerCustomisationsLiveInTheGeneratorValues(t *testing.T) {
	values := readCertManagerFile(t, "values.yaml")
	install := readCertManagerFile(t, "manifests/install.yaml")

	if !regexp.MustCompile(`(?m)^extraArgs:\n(?:\s+- .*\n)*?\s+- --enable-gateway-api$`).MatchString(values) {
		t.Error("values.yaml must set extraArgs --enable-gateway-api: without the gateway-shim no Certificate is created for the platform Gateway")
	}
	if !strings.Contains(install, "- --enable-gateway-api") {
		t.Error("install.yaml was rendered without --enable-gateway-api")
	}

	for _, probe := range []string{"livenessProbe", "readinessProbe"} {
		if !regexp.MustCompile(`(?m)^webhook:\n(?:(?:  .*|\s*)\n)*?  ` + probe + `:\n    timeoutSeconds: 5$`).MatchString(values) {
			t.Errorf("values.yaml must set webhook.%s.timeoutSeconds: 5 (chart default is 1)", probe)
		}
	}
	// The rendered webhook Deployment carries what values asked for.
	webhook := install[strings.LastIndex(install, "image: \"quay.io/jetstack/cert-manager-webhook:"):]
	if end := strings.Index(webhook, "\n---"); end > 0 {
		webhook = webhook[:end]
	}
	if got := strings.Count(webhook, "timeoutSeconds: 5"); got != 2 {
		t.Errorf("rendered webhook Deployment has %d probes at timeoutSeconds: 5, want 2 — regenerate with values.yaml", got)
	}
}

// What the package's hand-written manifests assume about the generated one. Each
// of these fails silently when the chart moves: a ServiceMonitor naming a port the
// Service does not have yields no scrape target and "No data" (2026-10-23), and a
// ClusterIssuer using a solver field the CRD dropped is rejected only on a real
// cluster, where it leaves the platform on a self-signed certificate.
func TestCertManagerHandWrittenManifestsMatchTheGeneratedChart(t *testing.T) {
	install := readCertManagerFile(t, "manifests/install.yaml")

	port := regexp.MustCompile(`(?m)^\s+- port: (\S+)$`).FindStringSubmatch(readCertManagerFile(t, "manifests/servicemonitor.yaml"))
	if port == nil {
		t.Fatal("servicemonitor.yaml names no endpoint port")
	}
	svc := install[strings.Index(install, "# Source: cert-manager/templates/service.yaml"):]
	svc = svc[:strings.Index(svc, "\n---")]
	if !strings.Contains(svc, "name: "+port[1]) || !strings.Contains(svc, "app.kubernetes.io/component: \"controller\"") {
		t.Errorf("the controller Service has no port named %q — the ServiceMonitor would scrape nothing", port[1])
	}

	crd := install[strings.Index(install, "name: \"clusterissuers.cert-manager.io\""):]
	crd = crd[:strings.Index(crd, "\n---")]
	issuers := readCertManagerFile(t, "manifests/cluster-issuers.yaml.tmpl")
	// Every provider branch of the template opens with the solver it selects.
	solvers := regexp.MustCompile(`(?m)^\{\{- (?:else )?if eq \.DNSProvider "\w+" \}\}\n(?:\s+#.*\n)*\s+(\w+):$`).FindAllStringSubmatch(issuers, -1)
	if len(solvers) < 6 {
		t.Fatalf("found %d DNS-01 solver branches in cluster-issuers.yaml.tmpl, want the six providers", len(solvers))
	}
	for _, solver := range solvers {
		if !regexp.MustCompile(`(?m)^\s+` + solver[1] + `:$`).MatchString(crd) {
			t.Errorf("cluster-issuers.yaml.tmpl uses dns01.%s, which the ClusterIssuer CRD in install.yaml does not define", solver[1])
		}
	}
	// The Civo solver is reached through dns01.webhook; its three fields are the
	// whole contract between cert-manager and the third-party webhook.
	for _, field := range []string{"webhook:", "groupName:", "solverName:"} {
		if !regexp.MustCompile(`(?m)^\s+` + field + `$`).MatchString(crd) {
			t.Errorf("the ClusterIssuer CRD no longer defines dns01 %s — the Civo webhook solver cannot be addressed", field)
		}
	}
	if !strings.Contains(issuers, "apiVersion: cert-manager.io/v1\n") || !regexp.MustCompile(`(?m)^\s+name: v1$`).MatchString(crd) {
		t.Error("cluster-issuers.yaml.tmpl and the ClusterIssuer CRD disagree on cert-manager.io/v1")
	}
}
