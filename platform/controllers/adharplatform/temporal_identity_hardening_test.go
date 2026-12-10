package adharplatform

// Temporal identity hardening (docs/design/0029 T6-8, T6-15): Keycloak's
// in-cluster HTTPS listener and the Temporal JWKS that uses it, and Keycloak
// clients for DurableWorkers that authenticate with the worker's own Kubernetes
// ServiceAccount token instead of a secret. The Keycloak mechanics these guards
// stand for were verified against quay.io/keycloak/keycloak:26.8.2 on a
// throw-away Kind cluster (§14 T6 row). Every guard here was mutation-tested.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func keycloakManifestsDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(stackRoot(t), "packages", "security", "keycloak", "manifests")
}

// keycloakDocs: every plain document of the keycloak package, keyed "Kind/name"
// (template documents that do not parse — the Database — are skipped).
func keycloakDocs(t *testing.T) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	files, _ := filepath.Glob(filepath.Join(keycloakManifestsDir(t), "*.yaml*"))
	for _, f := range files {
		for _, d := range yamlDocs(t, f) {
			out[fmt.Sprintf("%v/%v", d["kind"], dig(d, "metadata", "name"))] = d
		}
	}
	return out
}

func mustDoc(t *testing.T, docs map[string]map[string]any, key string) map[string]any {
	t.Helper()
	d, ok := docs[key]
	if !ok {
		t.Fatalf("no %s", key)
	}
	return d
}

func kcWave(d map[string]any) int {
	var w int
	fmt.Sscan(toString(dig(d, "metadata", "annotations", "argocd.argoproj.io/sync-wave")), &w)
	return w
}

func confValue(conf, key string) string {
	for _, l := range strings.Split(conf, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && k == key {
			return v
		}
	}
	return ""
}

/* ───────────────────────── T6-8: Keycloak serves in-cluster HTTPS ───────────────────────── */

// R-12: Keycloak serves HTTPS on 8443 with a certificate for its Service names,
// BESIDE the plain listener the edge and every unmoved client use; the
// management interface (probes, metrics) stays plain http on 9000; and the
// certificate is Ready, in an earlier wave, before the Deployment mounts it.
func TestKeycloakServesInClusterHTTPSBesideTheEdgeListener(t *testing.T) {
	docs := keycloakDocs(t)
	svc := mustDoc(t, docs, "Service/keycloak")
	ports := map[string]string{}
	for _, p := range asSlice(dig(svc, "spec", "ports")) {
		ports[toString(dig(asMap(p), "name"))] = fmt.Sprint(dig(asMap(p), "port"))
	}
	if ports["https"] != "8443" || ports["http"] != "8080" || ports["management"] != "9000" {
		t.Errorf("Service keycloak ports %v: want http 8080 (edge), https 8443 (in-cluster), management 9000", ports)
	}

	conf := toString(dig(mustDoc(t, docs, "ConfigMap/keycloak-config"), "data", "keycloak.conf"))
	if confValue(conf, "http-enabled") != "true" {
		t.Error("keycloak.conf: http-enabled must stay true — the edge Gateway and every unmoved client use http 8080")
	}
	if confValue(conf, "https-port") != "8443" {
		t.Errorf("keycloak.conf https-port %q, want 8443", confValue(conf, "https-port"))
	}
	// Keycloak 26.8.2 defaults http-management-scheme to `inherited`: once HTTPS
	// is configured the probes' port 9000 would speak TLS and every probe fail.
	if confValue(conf, "http-management-scheme") != "http" {
		t.Error("keycloak.conf: http-management-scheme must be http, or the management interface inherits TLS and the http probes on 9000 fail")
	}

	dep := mustDoc(t, docs, "Deployment/keycloak")
	pod, _ := dig(dep, "spec", "template", "spec").(map[string]any)
	tlsVolume := ""
	for _, v := range asSlice(pod["volumes"]) {
		if toString(dig(asMap(v), "secret", "secretName")) == "keycloak-internal-tls" {
			tlsVolume = toString(dig(asMap(v), "name"))
			if dig(asMap(v), "secret", "optional") == true {
				t.Error("the serving certificate volume is optional: Keycloak would start without its HTTPS listener's files")
			}
		}
	}
	c := asMap(asSlice(pod["containers"])[0])
	mount := ""
	for _, m := range asSlice(c["volumeMounts"]) {
		if toString(dig(asMap(m), "name")) == tlsVolume && tlsVolume != "" {
			mount = toString(dig(asMap(m), "mountPath"))
		}
	}
	if mount == "" {
		t.Fatal("the Deployment does not mount Secret keycloak-internal-tls")
	}
	for _, k := range []string{"https-certificate-file", "https-certificate-key-file"} {
		if v := confValue(conf, k); filepath.Dir(v) != mount {
			t.Errorf("keycloak.conf %s=%q is not in the mounted certificate %s", k, v, mount)
		}
	}
	var has8443 bool
	for _, p := range asSlice(c["ports"]) {
		has8443 = has8443 || fmt.Sprint(dig(asMap(p), "containerPort")) == "8443"
	}
	if !has8443 {
		t.Error("the keycloak container does not expose 8443")
	}
	for _, probe := range []string{"startupProbe", "readinessProbe", "livenessProbe"} {
		if p := dig(asMap(c), probe, "httpGet", "port"); fmt.Sprint(p) != "9000" || dig(asMap(c), probe, "httpGet", "scheme") != nil {
			t.Errorf("%s: want plain http on the management port 9000, got port %v scheme %v", probe, p, dig(asMap(c), probe, "httpGet", "scheme"))
		}
	}

	// The chain: selfSigned Issuer -> CA Certificate -> CA Issuer -> serving
	// Certificate, each link in a later wave, all before the Deployment.
	cert := mustDoc(t, docs, "Certificate/keycloak-internal-tls")
	dns := fmt.Sprint(dig(cert, "spec", "dnsNames"))
	for _, n := range []string{"keycloak.adhar-system.svc", "keycloak.adhar-system.svc.cluster.local"} {
		if !strings.Contains(dns, n) {
			t.Errorf("the serving certificate does not name %s: %v", n, dns)
		}
	}
	caIssuer := mustDoc(t, docs, "Issuer/"+toString(dig(cert, "spec", "issuerRef", "name")))
	caCert := mustDoc(t, docs, "Certificate/keycloak-internal-ca")
	if dig(caCert, "spec", "isCA") != true || dig(caIssuer, "spec", "ca", "secretName") != dig(caCert, "spec", "secretName") {
		t.Errorf("the serving certificate's issuer is not the package's own CA: issuer %v, CA %v", caIssuer["spec"], caCert["spec"])
	}
	selfSigned := mustDoc(t, docs, "Issuer/"+toString(dig(caCert, "spec", "issuerRef", "name")))
	if dig(selfSigned, "spec", "selfSigned") == nil {
		t.Error("the CA certificate is not signed by the package's selfSigned Issuer")
	}
	if !(kcWave(selfSigned) < kcWave(caCert) && kcWave(caIssuer) < kcWave(cert) && kcWave(cert) < kcWave(dep) &&
		keycloakDatabaseWave(t) < kcWave(selfSigned)) {
		t.Errorf("waves: selfSigned %d, CA %d, CA issuer %d, serving %d, Deployment %d — each link must precede the next, after the Database",
			kcWave(selfSigned), kcWave(caCert), kcWave(caIssuer), kcWave(cert), kcWave(dep))
	}
	// Clients get ca.crt ALONE, never a Secret that holds a private key.
	es := mustDoc(t, docs, "ExternalSecret/keycloak-internal-ca")
	data := fmt.Sprint(dig(es, "spec", "data"))
	if dig(es, "spec", "target", "name") != "keycloak-internal-ca" || !strings.Contains(data, "property:ca.crt") || strings.Contains(data, "tls.key") ||
		dig(es, "spec", "dataFrom") != nil {
		t.Errorf("Secret keycloak-internal-ca must carry ca.crt and nothing else: %v", es["spec"])
	}
}

// keycloakDatabaseWave reads the Database's wave from the template text (the
// document holds a Go template action and does not parse as YAML).
func keycloakDatabaseWave(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(keycloakManifestsDir(t), "install.yaml.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range strings.Split(string(b), "\n---") {
		if strings.Contains(chunk, "\nkind: Database\n") {
			if m := regexp.MustCompile(`argocd.argoproj.io/sync-wave: "?(\d+)"?`).FindStringSubmatch(chunk); m != nil {
				var w int
				fmt.Sscan(m[1], &w)
				return w
			}
		}
	}
	t.Fatal("install.yaml.tmpl declares no Database with a sync wave")
	return 0
}

/* ───────────────────────── T6-8: Temporal's JWKS over HTTPS ───────────────────────── */

// R-12 / F-2: the JWKS is the frontend's only trust anchor, so it is fetched over
// HTTPS from the listener above, verified against Keycloak's CA ADDED to the
// server image's roots (never replacing them), and the server pods may reach
// Keycloak's HTTPS port and not its plain one.
func TestTemporalVerifiesItsJWKSAgainstKeycloaksCA(t *testing.T) {
	kdocs := keycloakDocs(t)
	uris, _ := dig(temporalServerConfig(t), "global", "authorization", "jwtKeyProvider", "keySourceURIs").([]any)
	if len(uris) != 1 {
		t.Fatalf("keySourceURIs %v: want exactly one", uris)
	}
	u, err := url.Parse(toString(uris[0]))
	if err != nil || u.Scheme != "https" || u.Port() != "8443" || u.Path != "/realms/adhar/protocol/openid-connect/certs" {
		t.Fatalf("keySourceURIs %v: want https on Keycloak's in-cluster port 8443, realm adhar", uris)
	}
	if !strings.Contains(fmt.Sprint(dig(mustDoc(t, kdocs, "Certificate/keycloak-internal-tls"), "spec", "dnsNames")), u.Hostname()) {
		t.Errorf("the JWKS host %s is not a name on Keycloak's serving certificate", u.Hostname())
	}
	caSecret := toString(dig(mustDoc(t, kdocs, "ExternalSecret/keycloak-internal-ca"), "spec", "target", "name"))

	servers := 0
	for key, d := range temporalDocs(t) {
		component := toString(dig(d, "metadata", "labels", "app.kubernetes.io/component"))
		if !strings.HasPrefix(key, "Deployment/") || !contains([]string{"frontend", "internal-frontend", "history", "matching", "worker"}, component) {
			continue
		}
		servers++
		pod, _ := dig(d, "spec", "template", "spec").(map[string]any)
		vol := ""
		for _, v := range asSlice(pod["volumes"]) {
			if toString(dig(asMap(v), "secret", "secretName")) == caSecret {
				vol = toString(dig(asMap(v), "name"))
				if dig(asMap(v), "secret", "optional") == true {
					// Go loads its roots once: a pod started before the CA would
					// distrust Keycloak until restarted.
					t.Errorf("%s: Keycloak's CA volume is optional", key)
				}
			}
		}
		if vol == "" {
			t.Errorf("%s does not mount Secret %s", key, caSecret)
			continue
		}
		for _, c := range asSlice(pod["containers"]) {
			dir := ""
			for _, m := range asSlice(dig(asMap(c), "volumeMounts")) {
				if toString(dig(asMap(m), "name")) == vol {
					dir = toString(dig(asMap(m), "mountPath"))
				}
			}
			env := map[string]string{}
			for _, e := range asSlice(dig(asMap(c), "env")) {
				env[toString(dig(asMap(e), "name"))] = toString(dig(asMap(e), "value"))
			}
			if _, ok := env["SSL_CERT_FILE"]; ok {
				t.Errorf("%s: SSL_CERT_FILE replaces the image's roots; Keycloak's CA must be ADDED through SSL_CERT_DIR", key)
			}
			dirs := strings.Split(env["SSL_CERT_DIR"], ":")
			if dir == "" || !contains(dirs, dir) || !contains(dirs, "/etc/ssl/certs") {
				t.Errorf("%s: SSL_CERT_DIR %q must list the image's /etc/ssl/certs AND the mounted CA %q", key, env["SSL_CERT_DIR"], dir)
			}
		}
	}
	if servers != 5 {
		t.Errorf("found %d Temporal server Deployments, want 5", servers)
	}

	egress := fmt.Sprint(dig(temporalDoc(t, "CiliumNetworkPolicy/temporal-server-egress"), "spec", "egress"))
	var keycloakRule string
	for _, r := range asSlice(dig(temporalDoc(t, "CiliumNetworkPolicy/temporal-server-egress"), "spec", "egress")) {
		if strings.Contains(fmt.Sprint(dig(asMap(r), "toEndpoints")), "app:keycloak") {
			keycloakRule = fmt.Sprint(dig(asMap(r), "toPorts"))
		}
	}
	if !strings.Contains(keycloakRule, "port:8443") || strings.Contains(keycloakRule, "port:8080") {
		t.Errorf("temporal-server-egress to Keycloak %q: want 8443 only (egress %s)", keycloakRule, egress)
	}
}

/* ───────────────────────── T6-15: ServiceAccount worker clients ───────────────────────── */

// kcFederationStub extends kcTenancyHarness with the realm, its client
// authentication flows and the identity provider, as Keycloak 26.8.2 answers
// them: a built-in flow refuses edits, an added execution starts DISABLED, and
// an identity provider saved with a discovery URL comes back with the resolved
// issuer and JWKS (or without, when IDP_RESOLVES=no).
const kcFederationStub = `
eval "$(declare -f kc | sed '1s/^kc /kc_base /')"
# Keycloak's ?clientId= is an EXACT match; the base harness greps a regex, in
# which the dot of temporal-w-<ns>.<worker> would match the dash of the
# secret client temporal-w-<ns>-<worker>.
client_uuid() { grep -qxF -- "$1" "$DIR/clients" && echo "cid-$1"; return 0; }
mkdir -p "$DIR/flows"
[ -f "$DIR/bound" ] || echo clients > "$DIR/bound"
kc() {
  local method=GET data="" url="" all=("$@")
  while [ $# -gt 0 ]; do case "$1" in -X) method="$2"; shift 2 ;; --data) data="$2"; shift 2 ;; *) url="$1"; shift ;; esac; done
  case "${data}" in @*) data=$(cat "${data#@}") ;; esac
  local path="${url#http://kc/admin/realms/adhar}" f k
  case "${method} ${path}" in
    "GET /identity-provider/instances/kubernetes") if [ -f "$DIR/idp" ]; then cat "$DIR/idp"; else echo '{"error":"HTTP 404 Not Found"}'; fi ;;
    "POST /identity-provider/instances"|"PUT /identity-provider/instances/kubernetes")
      echo "IDP ${method} $(printf '%s' "$data" | jq -c .)" >> "$DIR/effects"
      if [ "${IDP_RESOLVES:-yes}" = yes ]; then printf '%s' "$data" | jq -c '.config += {issuer:"https://kubernetes.default.svc.cluster.local",jwksUrl:"https://10.0.0.1:6443/openid/v1/jwks"}' > "$DIR/idp"; else printf '%s' "$data" > "$DIR/idp"; fi ;;
    "GET ") jq -cn --arg f "$(cat "$DIR/bound")" '{realm:"adhar",clientAuthenticationFlow:$f}' ;;
    "PUT ") f=$(printf '%s' "$data" | jq -r '.clientAuthenticationFlow // empty'); if [ -n "$f" ]; then echo "$f" > "$DIR/bound"; echo "REALM BIND ${f}" >> "$DIR/effects"; fi ;;
    "GET /authentication/flows")
      for f in "$DIR"/flows/*.execs; do k=$(basename "$f" .execs); jq -cn --arg a "$(printf '%s' "$k" | sed 's/%20/ /g')" --argjson b "$(cat "$DIR/flows/$k.builtin")" '{alias:$a,id:("f-"+$a),builtIn:$b}'; done | jq -cs . ;;
    "POST /authentication/flows/"*"/copy")
      k="${path#/authentication/flows/}"; k="${k%/copy}"; f=$(printf '%s' "$data" | jq -r .newName | jq -Rr @uri)
      cp "$DIR/flows/$k.execs" "$DIR/flows/$f.execs"; echo false > "$DIR/flows/$f.builtin"; echo "FLOW COPY ${k} -> ${f}" >> "$DIR/effects" ;;
    "GET /authentication/flows/"*"/executions")
      k="${path#/authentication/flows/}"; k="${k%/executions}"
      jq -R 'split(" ") | {id:("e-"+.[0]),providerId:.[0],requirement:.[1]}' "$DIR/flows/$k.execs" | jq -cs . ;;
    "POST /authentication/flows/"*"/executions/execution")
      k="${path#/authentication/flows/}"; k="${k%/executions/execution}"
      if [ "$(cat "$DIR/flows/$k.builtin")" = true ]; then echo "REFUSED-BUILTIN ${k}" >> "$DIR/effects"; echo '{"errorMessage":"It is illegal to add execution to a built in flow"}'; return 0; fi
      echo "$(printf '%s' "$data" | jq -r .provider) DISABLED" >> "$DIR/flows/$k.execs"; echo "EXEC ADD ${k}" >> "$DIR/effects" ;;
    "PUT /authentication/flows/"*"/executions")
      k="${path#/authentication/flows/}"; k="${k%/executions}"
      if [ "$(cat "$DIR/flows/$k.builtin")" = true ]; then echo "REFUSED-BUILTIN ${k}" >> "$DIR/effects"; return 0; fi
      p=$(printf '%s' "$data" | jq -r .providerId); r=$(printf '%s' "$data" | jq -r .requirement)
      sed -i.bak "s/^${p} .*/${p} ${r}/" "$DIR/flows/$k.execs"; echo "EXEC ${k} ${p}=${r}" >> "$DIR/effects" ;;
    *) kc_base "${all[@]}" ;;
  esac
}
`

// fedRealm prepares dir's fake realm: the built-in `clients` flow, with or
// without federated-jwt (a realm created before Keycloak 26.6 has none).
func fedRealm(t *testing.T, dir string, federated bool) {
	t.Helper()
	execs := "client-secret ALTERNATIVE\nclient-jwt ALTERNATIVE\nclient-secret-jwt ALTERNATIVE\nclient-x509 ALTERNATIVE\n"
	if federated {
		execs += "federated-jwt ALTERNATIVE\n"
	}
	_ = os.MkdirAll(filepath.Join(dir, "flows"), 0o755)
	for name, content := range map[string]string{"flows/clients.execs": execs, "flows/clients.builtin": "true\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func runFederation(t *testing.T, dir, requests string, env ...string) kcRun {
	t.Helper()
	for _, bin := range []string{"bash", "jq", "base64"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "requests.json"), []byte(requests), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	if _, err := exec.LookPath("sha256sum"); err != nil {
		_ = os.WriteFile(filepath.Join(bin, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755)
	}
	script := kcTenancyHarness + "\n" + kcFederationStub + "\n" + temporalTenancyScript(t) + "\nreconcile_temporal_tenancy id-temporal\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(append(os.Environ(), "DIR="+dir, "TMPDIR="+dir, "PATH="+bin+":"+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the tenancy reconciler failed: %v\n%s", err, out)
	}
	return kcRun{dir: dir, out: string(out)}
}

func saWorkerRequest(ns, worker, sa string) map[string]any {
	r := workerRequest(ns, worker)
	r["serviceAccount"] = sa
	return r
}

func clientPayload(t *testing.T, r kcRun, clientID string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.read("client-"+clientID+".json")), &m); err != nil {
		t.Fatalf("client %s was not registered (%v)\neffects:\n%s\nout:\n%s", clientID, err, r.effects(), r.out)
	}
	return m
}

func effectLines(r kcRun, prefix string) []string {
	var out []string
	for _, l := range strings.Split(r.effects(), "\n") {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

// T6-15: a worker request naming its ServiceAccount gets a SECOND client,
// `temporal-w-<ns>.<worker>`, that authenticates with that ServiceAccount's token
// through the realm's Kubernetes identity provider: authenticator federated-jwt,
// subject system:serviceaccount:<ns>:temporal-w-<worker> DERIVED from the request's
// namespace and worker, no secret, and the same `<ns>:write` and nothing more.
// The secret client stays (the fallback while workers move over). The identity
// provider is created once — its issuer resolved by Keycloak from the API server,
// never written here — and not saved again on the next run.
func TestServiceAccountWorkerClientsAuthenticateWithTheirOwnToken(t *testing.T) {
	dir := t.TempDir()
	fedRealm(t, dir, true)
	reqs := kcRequests(nsRequest("shop-dev", "acme", "web", false), saWorkerRequest("shop-dev", "orders", "temporal-w-orders"))
	run := runFederation(t, dir, reqs)

	sec := clientPayload(t, run, "temporal-w-shop-dev-orders")
	if sec["clientAuthenticatorType"] != "client-secret" || sec["secret"] != "s3cr3t-worker-value" {
		t.Errorf("the secret client (the fallback) changed: %v", sec)
	}
	fed := clientPayload(t, run, "temporal-w-shop-dev.orders")
	if fed["clientAuthenticatorType"] != "federated-jwt" || fed["serviceAccountsEnabled"] != true || fed["publicClient"] != false ||
		fed["standardFlowEnabled"] != false || fed["directAccessGrantsEnabled"] != false || fed["fullScopeAllowed"] != false {
		t.Errorf("the ServiceAccount client must be a confidential client_credentials client authenticated by federated-jwt: %v", fed)
	}
	if _, ok := fed["secret"]; ok {
		t.Errorf("the ServiceAccount client carries a secret: %v", fed)
	}
	attrs, _ := fed["attributes"].(map[string]any)
	if attrs["jwt.credential.issuer"] != "kubernetes" || attrs["jwt.credential.sub"] != "system:serviceaccount:shop-dev:temporal-w-orders" ||
		attrs["access.token.lifespan"] != "300" {
		t.Errorf("the ServiceAccount client's binding %v: want identity provider kubernetes, subject system:serviceaccount:shop-dev:temporal-w-orders, 300 s tokens", attrs)
	}
	if got := run.permissions(t, "temporal-w-shop-dev.orders"); fmt.Sprint(got) != "[shop-dev:write]" {
		t.Errorf("the ServiceAccount client's permissions %v, want exactly [shop-dev:write] (never <ns>.adhar, D-36)", got)
	}

	idp := effectLines(run, "IDP ")
	if len(idp) != 1 || !strings.HasPrefix(idp[0], "IDP POST ") {
		t.Fatalf("want ONE identity provider creation, got %v", idp)
	}
	var p map[string]any
	_ = json.Unmarshal([]byte(strings.TrimPrefix(idp[0], "IDP POST ")), &p)
	if p["alias"] != "kubernetes" || p["providerId"] != "kubernetes" || dig(asMap(p), "config", "issuerDiscoveryUrl") != "https://kubernetes.default.svc" ||
		dig(asMap(p), "config", "issuer") != nil || dig(asMap(p), "config", "jwksUrl") != nil {
		t.Errorf("identity provider %v: want alias/provider kubernetes, discovery from the API server, and the issuer left for Keycloak to resolve", p)
	}
	// A realm whose flow already offers federated-jwt is not touched.
	if fl := append(effectLines(run, "FLOW"), append(effectLines(run, "EXEC"), effectLines(run, "REALM")...)...); len(fl) != 0 {
		t.Errorf("the client authentication flow was changed on a realm that already offers federated-jwt: %v", fl)
	}

	again := runFederation(t, dir, reqs)
	if n := len(effectLines(again, "IDP ")); n != 1 {
		t.Errorf("the identity provider was saved again on an unchanged run (%d saves): each save re-resolves the issuer", n)
	}
	if strings.Contains(again.effects(), "DELETED-CLIENT") {
		t.Errorf("a wanted client was removed:\n%s", again.effects())
	}
}

// The request may only CONFIRM the ServiceAccount the reconciler derives: any
// other name is refused (the secret client stays), and a request without one —
// from a DurableWorker composed before T6-15 — gets no ServiceAccount client and
// costs the realm nothing.
func TestAServiceAccountClientBindsOnlyTheWorkersOwnServiceAccount(t *testing.T) {
	for _, sa := range []string{"default", "temporal-w-payments", "orders", "temporal-w-orders-x"} {
		dir := t.TempDir()
		fedRealm(t, dir, true)
		run := runFederation(t, dir, kcRequests(nsRequest("shop-dev", "acme", "web", false), saWorkerRequest("shop-dev", "orders", sa)))
		if strings.Contains(run.read("clients"), "temporal-w-shop-dev.orders") || !strings.Contains(run.out, "REFUSED ServiceAccount") {
			t.Errorf("serviceAccount %q: a ServiceAccount client was registered for a ServiceAccount that is not temporal-w-orders\n%s", sa, run.out)
		}
		if !strings.Contains(run.read("clients"), "temporal-w-shop-dev-orders") {
			t.Errorf("serviceAccount %q: the secret client was not registered", sa)
		}
	}
	dir := t.TempDir()
	fedRealm(t, dir, false)
	run := runFederation(t, dir, kcRequests(nsRequest("shop-dev", "acme", "web", false), workerRequest("shop-dev", "orders")))
	if strings.Contains(run.read("clients"), "temporal-w-shop-dev.orders") {
		t.Error("a request with no serviceAccount registered a ServiceAccount client")
	}
	if fx := append(effectLines(run, "IDP"), append(effectLines(run, "FLOW"), effectLines(run, "REALM")...)...); len(fx) != 0 {
		t.Errorf("with no ServiceAccount client wanted the realm was changed: %v", fx)
	}
}

// A ServiceAccount client is registered only where it can authenticate: when the
// identity provider cannot resolve the cluster's issuer, or the alias belongs to
// someone else's provider, the client is deferred — and an existing one is NOT
// removed for it ("could not set up" is not "not wanted").
func TestAServiceAccountClientWaitsForTheIdentityProvider(t *testing.T) {
	reqs := kcRequests(nsRequest("shop-dev", "acme", "web", false), saWorkerRequest("shop-dev", "orders", "temporal-w-orders"))

	dir := t.TempDir()
	fedRealm(t, dir, true)
	run := runFederation(t, dir, reqs, "IDP_RESOLVES=no")
	if strings.Contains(run.read("clients"), "temporal-w-shop-dev.orders") || !strings.Contains(run.out, "no resolved JWKS") {
		t.Errorf("a ServiceAccount client was registered while the identity provider had no JWKS\n%s", run.out)
	}
	if !strings.Contains(run.read("clients"), "temporal-w-shop-dev-orders") {
		t.Error("the secret client was held back with the ServiceAccount client")
	}

	// Registered earlier; the provider then stops resolving: kept, run after run.
	dir = t.TempDir()
	fedRealm(t, dir, true)
	runFederation(t, dir, reqs)
	_ = os.Remove(filepath.Join(dir, "idp"))
	for i := 0; i < 3; i++ {
		run = runFederation(t, dir, reqs, "IDP_RESOLVES=no")
	}
	if strings.Contains(run.effects(), "DELETED-CLIENT temporal-w-shop-dev.orders") || !strings.Contains(run.read("clients"), "temporal-w-shop-dev.orders") {
		t.Errorf("a ServiceAccount client was removed because its identity provider could not be set up:\n%s", run.effects())
	}

	// Somebody else's provider under the alias is left alone.
	dir = t.TempDir()
	fedRealm(t, dir, true)
	if err := os.WriteFile(filepath.Join(dir, "idp"), []byte(`{"alias":"kubernetes","providerId":"oidc","config":{"issuer":"https://elsewhere"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run = runFederation(t, dir, reqs)
	if len(effectLines(run, "IDP ")) != 0 || strings.Contains(run.read("clients"), "temporal-w-shop-dev.orders") {
		t.Errorf("an oidc provider named kubernetes was overwritten, or a client bound to it: %v", effectLines(run, "IDP "))
	}
}

// A realm created before Keycloak 26.6 has no federated-jwt in its built-in
// `clients` flow, no Keycloak migration adds one, and a built-in flow refuses
// edits. The reconciler copies the bound flow to `adhar clients`, adds the
// execution as ALTERNATIVE (it is added DISABLED) and binds the copy — once.
// A non-built-in bound flow is extended in place.
func TestALegacyRealmGetsFederatedClientAuthentication(t *testing.T) {
	reqs := kcRequests(nsRequest("shop-dev", "acme", "web", false), saWorkerRequest("shop-dev", "orders", "temporal-w-orders"))
	dir := t.TempDir()
	fedRealm(t, dir, false)
	run := runFederation(t, dir, reqs)
	want := []string{"EXEC ADD adhar%20clients", "EXEC adhar%20clients federated-jwt=ALTERNATIVE", "FLOW COPY clients -> adhar%20clients", "REALM BIND adhar clients"}
	got := append(append(effectLines(run, "EXEC"), effectLines(run, "FLOW")...), effectLines(run, "REALM")...)
	sort.Strings(got)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("legacy realm: effects %v, want %v", got, want)
	}
	if strings.Contains(run.effects(), "REFUSED-BUILTIN") {
		t.Error("the reconciler tried to edit the built-in clients flow")
	}
	if !strings.Contains(run.read("clients"), "temporal-w-shop-dev.orders") {
		t.Errorf("no ServiceAccount client after the flow was fixed\n%s", run.out)
	}
	again := runFederation(t, dir, reqs)
	if n := len(effectLines(again, "EXEC")) + len(effectLines(again, "FLOW")) + len(effectLines(again, "REALM")); n != len(want) {
		t.Errorf("the second run changed the flow again:\n%s", again.effects())
	}

	// A custom (non-built-in) bound flow without federated-jwt: extended in place.
	dir = t.TempDir()
	fedRealm(t, dir, false)
	for name, content := range map[string]string{"flows/my%20clients.execs": "client-secret ALTERNATIVE\n", "flows/my%20clients.builtin": "false\n", "bound": "my clients\n"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	}
	run = runFederation(t, dir, reqs)
	got = append(append(effectLines(run, "EXEC"), effectLines(run, "FLOW")...), effectLines(run, "REALM")...)
	sort.Strings(got)
	if fmt.Sprint(got) != fmt.Sprint([]string{"EXEC ADD my%20clients", "EXEC my%20clients federated-jwt=ALTERNATIVE"}) {
		t.Errorf("custom flow: effects %v, want the execution added in place and nothing copied or rebound", got)
	}
}

/* ───────────────────────── T6-15: the DurableWorker's own identity ───────────────────────── */

func dwRenderWithRealm(t *testing.T, name, ns string, realm map[string]any) []map[string]any {
	t.Helper()
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "DurableWorker",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"parameters": map[string]any{"application": "orders"}},
	}}}}
	extras := map[string][]map[string]any{"workerNamespace": {nsObj(ns, map[string]any{"adhar.io/organisation": "acme", "adhar.io/temporal-namespace": ns})}}
	if realm != nil {
		extras["keycloakRealm"] = []map[string]any{realm}
	}
	docs, err := tryRenderGoTemplate(t, withExtras(req, extras), "compositions", "durableworker", "local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// T6-15: a DurableWorker composes the worker's own ServiceAccount (no token
// mounted by default), asks Keycloak for a client bound to exactly it, tells the
// app where to put the projected token and which audience it needs — the realm's
// PUBLIC issuer from the keycloak package's descriptor (Keycloak refuses any
// other audience) — and lets the app reach Keycloak's HTTPS port. End to end, the
// request it composes registers the ServiceAccount client.
func TestDurableWorkerHasItsOwnWorkloadIdentity(t *testing.T) {
	kdocs := keycloakDocs(t)
	realm := mustDoc(t, kdocs, "ConfigMap/keycloak-realm")
	issuer := toString(dig(realm, "data", "issuer"))
	if conf := toString(dig(mustDoc(t, kdocs, "ConfigMap/keycloak-config"), "data", "keycloak.conf")); issuer != confValue(conf, "hostname")+"/realms/"+toString(dig(realm, "data", "realm")) {
		t.Errorf("keycloak-realm issuer %q is not keycloak.conf's hostname + /realms/<realm>: Keycloak would refuse that audience", issuer)
	}
	if dig(realm, "data", "kubernetesIdentityProvider") != "kubernetes" {
		t.Error("keycloak-realm names a different identity provider than the reconciler creates")
	}

	docs := dwRenderWithRealm(t, "orders-worker", "shop-dev", realm)
	var sa, env, cnp map[string]any
	for _, d := range docs {
		switch fmt.Sprint(d["kind"], "/", dig(d, "metadata", "name")) {
		case "ServiceAccount/temporal-w-orders-worker":
			sa = d
		case "ConfigMap/orders-worker-temporal":
			env = d
		case "CiliumNetworkPolicy/orders-worker-temporal":
			cnp = d
		}
	}
	if sa == nil || dig(sa, "metadata", "namespace") != "shop-dev" || sa["automountServiceAccountToken"] != false {
		t.Errorf("want ServiceAccount temporal-w-orders-worker in shop-dev with no automounted token, got %v", sa)
	}
	req := dwRequest(t, docs)
	if req["serviceAccount"] != "temporal-w-orders-worker" {
		t.Errorf("the keycloak request %v does not ask for the ServiceAccount client", req)
	}
	data, _ := dig(env, "data").(map[string]any)
	if data["ADHAR_TEMPORAL_OIDC_SERVICE_ACCOUNT"] != "temporal-w-orders-worker" ||
		data["ADHAR_TEMPORAL_OIDC_CLIENT_ASSERTION_AUDIENCE"] != issuer ||
		!strings.HasPrefix(toString(data["ADHAR_TEMPORAL_OIDC_CLIENT_ASSERTION_FILE"]), "/var/run/secrets/") ||
		data["ADHAR_TEMPORAL_OIDC_CLIENT_SECRET_FILE"] == nil {
		t.Errorf("env %v: want the ServiceAccount, the assertion file and audience %q, and the secret file kept as the fallback", data, issuer)
	}
	if ports := fmt.Sprint(dig(cnp, "spec", "egress")); !strings.Contains(ports, "port:8443") || !strings.Contains(ports, "port:8080") {
		t.Errorf("the worker's egress to Keycloak %s: want 8080 and 8443", ports)
	}
	// No descriptor (a keycloak package that predates it): no audience is guessed.
	for _, d := range dwRenderWithRealm(t, "orders-worker", "shop-dev", nil) {
		if d["kind"] == "ConfigMap" {
			if _, ok := dig(d, "data").(map[string]any)["ADHAR_TEMPORAL_OIDC_CLIENT_ASSERTION_AUDIENCE"]; ok {
				t.Error("an assertion audience was published without the realm descriptor")
			}
		}
	}

	dir := t.TempDir()
	fedRealm(t, dir, true)
	run := runFederation(t, dir, kcRequests(nsRequest("shop-dev", "acme", "web", false), req))
	attrs, _ := clientPayload(t, run, "temporal-w-shop-dev.orders-worker")["attributes"].(map[string]any)
	if attrs["jwt.credential.sub"] != "system:serviceaccount:shop-dev:temporal-w-orders-worker" {
		t.Errorf("the composed request registered a client bound to %v, not the composed ServiceAccount", attrs["jwt.credential.sub"])
	}
}
