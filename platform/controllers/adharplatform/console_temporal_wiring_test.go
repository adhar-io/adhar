package adharplatform

import (
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"testing"
)

// The console's Temporal reads (design 0029 §8.9, T2) need two things from its
// Deployment, and the console's code cannot ask for either: the frontend's HTTP
// address and the frontend's CA. Without the address every durable view
// reports "not configured"; without the CA every read fails TLS against the
// package's private CA. Both shipped missing — T2's console half was built
// against an env nobody set.
//
// The names the BFF reads live in ANOTHER repository, so they are pinned here:
// adhar-console apps/console/app/server/workflows/temporal.ts, temporalConfig()
// and DEFAULT_CA_FILE. Rename one there and this constant must follow.
const (
	consoleTemporalURLEnv         = "TEMPORAL_HTTP_URL"
	consoleTemporalCAEnv          = "TEMPORAL_CA_FILE"
	consoleTemporalDefaultCA      = "/etc/adhar/temporal-ca/ca.crt"
	temporalInstallManifest       = "application/temporal/manifests/base/install.yaml"
	temporalTLSManifest           = "application/temporal/manifests/platform/tls.yaml"
	temporalDescriptorManifest    = "application/temporal/manifests/platform/descriptor.yaml"
	temporalNetworkPolicyManifest = "application/temporal/manifests/platform/networkpolicy.yaml"
)

// TestTheConsoleReachesTheTemporalFrontend: the URL names the frontend's HTTP
// port (not gRPC 7233, not the internal frontend's 7246, which bypasses the
// authorizer), it is the address the descriptor publishes, its host is a SAN of
// the serving certificate, the frontend's policy admits the console's pods on
// that port, and the CA the BFF reads is the package's ca.crt-only Secret,
// mounted read-only and optional so the console starts without Temporal.
func TestTheConsoleReachesTheTemporalFrontend(t *testing.T) {
	for _, p := range consoleTemporalWiringProblems(t) {
		t.Error(p)
	}
}

func consoleTemporalWiringProblems(t *testing.T) []string {
	t.Helper()
	var out []string
	dep := stackObject(t, consoleManifest, "Deployment", "adhar-console")
	podSpec := nestedMap(dep, "spec", "template", "spec")
	c := consoleContainer(t, podSpec)
	if nestedMap(dep, "spec", "template", "metadata", "labels")["app"] != "console" {
		out = append(out, "the console's pods are not labelled app: console, the label the temporal frontend's policy admits")
	}
	env := map[string]map[string]any{}
	for _, e := range sliceOfMaps(c["env"]) {
		env[fmt.Sprint(e["name"])] = e
	}

	// ── the address ──
	raw, _ := env[consoleTemporalURLEnv]["value"].(string)
	if raw == "" {
		out = append(out, fmt.Sprintf("container adhar-console sets no %s: the BFF answers 503 temporal_not_configured and every durable view is hidden", consoleTemporalURLEnv))
	} else {
		desc := stackObject(t, temporalDescriptorManifest, "ConfigMap", "adhar-temporal")
		if want := fmt.Sprint(nestedMap(desc, "data")["httpAddress"]); raw != want {
			out = append(out, fmt.Sprintf("%s = %q, but the temporal descriptor publishes httpAddress %q: two answers to where the frontend is", consoleTemporalURLEnv, raw, want))
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" {
			out = append(out, fmt.Sprintf("%s = %q is not an https URL: the frontend's HTTP port serves TLS only", consoleTemporalURLEnv, raw))
		} else {
			out = append(out, temporalFrontendTargetProblems(t, u)...)
		}
	}

	// ── the CA ──
	caFile := consoleTemporalDefaultCA
	if e, ok := env[consoleTemporalCAEnv]; ok {
		caFile, _ = e["value"].(string)
	}
	var mount map[string]any
	for _, m := range sliceOfMaps(c["volumeMounts"]) {
		if fmt.Sprint(m["mountPath"]) == path.Dir(caFile) {
			mount = m
		}
	}
	if mount == nil {
		return append(out, fmt.Sprintf("nothing is mounted at %s, where the BFF reads the Temporal CA (%s): every read fails x509 unknown authority against the package's private CA", path.Dir(caFile), caFile))
	}
	if mount["readOnly"] != true {
		out = append(out, fmt.Sprintf("the Temporal CA mount %s is not readOnly", path.Dir(caFile)))
	}
	if sub, ok := mount["subPath"]; ok {
		out = append(out, fmt.Sprintf("the Temporal CA mount uses subPath %v: a subPath mount never receives the Secret once it appears, or a rotated CA", sub))
	}
	var vol map[string]any
	for _, v := range sliceOfMaps(podSpec["volumes"]) {
		if v["name"] == mount["name"] {
			vol = v
		}
	}
	secret := nestedMap(vol, "secret")
	wantSecret := fmt.Sprint(nestedMap(stackObject(t, temporalDescriptorManifest, "ConfigMap", "adhar-temporal"), "data")["caSecret"])
	if secret == nil || secret["secretName"] != wantSecret {
		return append(out, fmt.Sprintf("the Temporal CA mount must come from Secret %s (the descriptor's caSecret, ca.crt only), got volume %v", wantSecret, vol))
	}
	// The Secret the descriptor names is the ExternalSecret's target, which copies ca.crt alone.
	es := stackObject(t, temporalTLSManifest, "ExternalSecret", wantSecret)
	if fmt.Sprint(nestedMap(es, "spec", "target")["name"]) != wantSecret {
		out = append(out, fmt.Sprintf("ExternalSecret %s does not write Secret %s", wantSecret, wantSecret))
	}
	keys := map[string]bool{}
	for _, d := range sliceOfMaps(nestedMap(es, "spec")["data"]) {
		keys[fmt.Sprint(d["secretKey"])] = true
	}
	if !keys[path.Base(caFile)] || len(keys) != 1 {
		out = append(out, fmt.Sprintf("Secret %s must hold %s alone, it holds %v", wantSecret, path.Base(caFile), keys))
	}
	if secret["optional"] != true {
		out = append(out, fmt.Sprintf("the Temporal CA volume (Secret %s) is not optional: the console Pod cannot start on a cluster without the temporal package", wantSecret))
	}
	if items := sliceOfMaps(secret["items"]); len(items) > 0 {
		found := false
		for _, it := range items {
			if it["path"] == path.Base(caFile) && it["key"] == path.Base(caFile) {
				found = true
			}
		}
		if !found {
			out = append(out, fmt.Sprintf("the Temporal CA volume's items do not project key %s to %s", path.Base(caFile), path.Base(caFile)))
		}
	}
	return out
}

// temporalFrontendTargetProblems checks the URL against the frontend's Service,
// its certificate and its network policy.
func temporalFrontendTargetProblems(t *testing.T, u *url.URL) []string {
	t.Helper()
	var out []string
	svcName, ns := hostService(u.Hostname())
	if ns != "adhar-system" {
		return []string{fmt.Sprintf("%s host %q is not a Service in adhar-system", consoleTemporalURLEnv, u.Hostname())}
	}
	port, _ := strconv.Atoi(u.Port())
	svc := stackObject(t, temporalInstallManifest, "Service", svcName)
	var sp map[string]any
	for _, p := range sliceOfMaps(nestedMap(svc, "spec")["ports"]) {
		if n, ok := p["port"].(float64); ok && int(n) == port {
			sp = p
		}
	}
	if sp == nil {
		return append(out, fmt.Sprintf("Service %s has no port %d (%s)", svcName, port, u))
	}
	if sp["targetPort"] != "http" {
		out = append(out, fmt.Sprintf("%s names Service %s port %d, whose target is %v, not the frontend's HTTP API", consoleTemporalURLEnv, svcName, port, sp["targetPort"]))
	}
	if svcName != "temporal-frontend" {
		out = append(out, fmt.Sprintf("%s names Service %s: only the PUBLIC frontend authorises with the JWT (the internal frontend grants admin without it, F-5)", consoleTemporalURLEnv, svcName))
	}
	cert := stackObject(t, temporalTLSManifest, "Certificate", "temporal-frontend")
	san := false
	for _, d := range nestedMap(cert, "spec")["dnsNames"].([]any) {
		if d == u.Hostname() {
			san = true
		}
	}
	if !san {
		out = append(out, fmt.Sprintf("%s host %s is not a SAN of Certificate temporal-frontend: TLS verification fails", consoleTemporalURLEnv, u.Hostname()))
	}
	pol := stackObject(t, temporalNetworkPolicyManifest, "CiliumNetworkPolicy", "temporal-frontend")
	admitted := false
	for _, rule := range sliceOfMaps(nestedMap(pol, "spec")["ingress"]) {
		console := false
		for _, from := range sliceOfMaps(rule["fromEndpoints"]) {
			ml := nestedMap(from, "matchLabels")
			if ml["app"] == "console" && ml["k8s:io.kubernetes.pod.namespace"] == "adhar-system" {
				console = true
			}
		}
		for _, tp := range sliceOfMaps(rule["toPorts"]) {
			for _, p := range sliceOfMaps(tp["ports"]) {
				if console && p["port"] == strconv.Itoa(port) {
					admitted = true
				}
			}
		}
	}
	if !admitted {
		out = append(out, fmt.Sprintf("CiliumNetworkPolicy temporal-frontend does not admit the console's pods (app: console) on %d: every read times out", port))
	}
	return out
}

// hostService splits `<svc>.<ns>.svc[.cluster.local]`.
func hostService(host string) (svc, ns string) {
	parts := strings.Split(host, ".")
	if len(parts) < 3 || parts[2] != "svc" {
		return host, ""
	}
	return parts[0], parts[1]
}
