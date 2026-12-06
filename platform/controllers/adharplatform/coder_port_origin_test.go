package adharplatform

// A dev server in a cloud development environment must open from the browser
// with one click. Reproduced on the GCP cluster (2026-12-07) with the react
// template's own `npm run dev` in workspace tapasjena/reactapp: the URL people
// were given, code-server's path proxy
//
//	https://coder.<host>/@<owner>/<ws>.main/apps/code-server/proxy/5173/
//
// failed three ways at once — code-server dials 0.0.0.0:5173 while Vite binds
// [::1]:5173 (`500 connect ECONNREFUSED 0.0.0.0:5173`); bound on IPv4, Vite 6
// refuses the coder.<host> Host header (`403 Blocked request`); and the page's
// absolute `/@vite/client` is requested from Coder's root, which answers with
// the dashboard HTML. A Coder SUBDOMAIN app has none of those faults: the
// agent's tunnel reached the ::1-bound server, the page and every asset are at
// the root of their own origin, and the HMR client (`importMetaUrl.hostname`,
// wss on https) connects to that same origin — verified with the public Host
// header through `coder port-forward`: 200 for the page, /@vite/client and
// /src/main.tsx, 101 + {"type":"connected"} for the HMR socket.
//
// Four places must agree on one name, `*.coder.<host>`, and nothing but these
// guards ties them together before a person clicks a link:
//
//   - Coder's CODER_WILDCARD_ACCESS_URL, `*.` + the host of CODER_ACCESS_URL
//     (values.yaml and the generated install.yaml);
//   - the HTTPRoute that sends those hosts to Coder (and from which
//     external-dns publishes the record);
//   - the Gateway listener that puts `*.coder.<host>` on the edge
//     certificate (`*.<host>` covers one label only);
//   - the workspaces' Vite allowed host, derived from the access URL.

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/utils/files"
)

const (
	coderValuesFile  = "application/coder/values.yaml"
	coderInstallFile = "application/coder/manifests/install.yaml"
	coderSeedFile    = "application/coder/manifests/templates-seed.yaml"
	// The one expression both templates use: `.` + the access URL's host.
	viteAllowedHostsLine = `"__VITE_ADDITIONAL_SERVER_ALLOWED_HOSTS" = ".${lower(regex("^[a-zA-Z][a-zA-Z0-9+.-]*://([^/:]+)", data.coder_workspace.me.access_url)[0])}"`
)

// urlHost is the host of an absolute URL, without scheme, port or path.
func urlHost(u string) string {
	m := regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://([^/:]+)`).FindStringSubmatch(u)
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1])
}

// coderValuesEnv is name -> value of the literal env entries in values.yaml.
func coderValuesEnv(t *testing.T) map[string]string {
	t.Helper()
	var v struct {
		Coder struct {
			Env []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"env"`
		} `json:"coder"`
	}
	if err := yaml.Unmarshal([]byte(readStackFile(t, coderValuesFile)), &v); err != nil {
		t.Fatalf("%s: %v", coderValuesFile, err)
	}
	out := map[string]string{}
	for _, e := range v.Coder.Env {
		out[e.Name] = e.Value
	}
	return out
}

func TestCoderPortsAreServedOnTheirOwnOrigin(t *testing.T) {
	values := coderValuesEnv(t)
	access, wildcard := values["CODER_ACCESS_URL"], values["CODER_WILDCARD_ACCESS_URL"]
	if access == "" {
		t.Fatalf("%s: no CODER_ACCESS_URL; this guard is checking nothing", coderValuesFile)
	}
	want := "*." + urlHost(access)
	if wildcard != want {
		t.Fatalf("%s: CODER_WILDCARD_ACCESS_URL = %q, want %q (`*.` + the access URL's host). Without it "+
			"Coder has no subdomain apps and the only browser URL for a dev server is code-server's "+
			"/proxy/<port>/ path, where its absolute asset paths escape the prefix", coderValuesFile, wildcard, want)
	}

	// The generated manifest is what reaches the cluster; it was hand-edited
	// once and lost on regeneration, so the two must carry the same value.
	env, _ := containerEnv(t, readStackFile(t, coderInstallFile), "Deployment", "coder")
	if env["CODER_WILDCARD_ACCESS_URL"] != wildcard || env["CODER_ACCESS_URL"] != access {
		t.Errorf("%s: CODER_ACCESS_URL/CODER_WILDCARD_ACCESS_URL = %q/%q, values.yaml says %q/%q",
			coderInstallFile, env["CODER_ACCESS_URL"], env["CODER_WILDCARD_ACCESS_URL"], access, wildcard)
	}

	// The route: every path of those hosts straight to Coder, which runs the
	// app's own auth redirect. The coder-sso edge turns a navigation into a
	// dashboard sign-in, which a dev server's page must never become.
	route := strings.ReplaceAll(readStackFile(t, coderRouteFile), "{{ .Port }}", "443")
	var found bool
	for _, d := range manifestDocs(route) {
		if d["kind"] != "HTTPRoute" {
			continue
		}
		hosts, _ := nestedMap(d, "spec")["hostnames"].([]any)
		var ours bool
		for _, h := range hosts {
			ours = ours || toString(h) == wildcard
		}
		if !ours {
			continue
		}
		found = true
		parents, _ := nestedMap(d, "spec")["parentRefs"].([]any)
		if len(parents) != 1 || toString(parents[0].(map[string]any)["name"]) != "adhar-gateway" {
			t.Errorf("%s: route %s must attach to adhar-gateway", coderRouteFile, toString(metaName(d)))
		}
		rules, _ := nestedMap(d, "spec")["rules"].([]any)
		var rootPrefix bool
		for _, r := range rules {
			rm, _ := r.(map[string]any)
			for _, b := range toSlice(rm["backendRefs"]) {
				bm, _ := b.(map[string]any)
				if toString(bm["name"]) != "coder" || fmt.Sprint(bm["port"]) != "80" {
					t.Errorf("%s: route %s sends %v to %v:%v; every request on a port host belongs to Coder",
						coderRouteFile, toString(metaName(d)), wildcard, bm["name"], bm["port"])
				}
			}
			for _, m := range toSlice(rm["matches"]) {
				p := nestedMap(m.(map[string]any), "path")
				rootPrefix = rootPrefix || (toString(p["type"]) == "PathPrefix" && toString(p["value"]) == "/")
			}
		}
		if !rootPrefix {
			t.Errorf("%s: route %s must match PathPrefix / (a dev server serves its assets anywhere)", coderRouteFile, toString(metaName(d)))
		}
	}
	if !found {
		t.Errorf("%s: no HTTPRoute for %s: the port hosts resolve nowhere and external-dns publishes no record", coderRouteFile, wildcard)
	}

	// The edge certificate: the Gateway listener is its source. Rendered for
	// the default host, the listener zone must be exactly the wildcard's.
	if got := "*." + (v1alpha1.BuildCustomizationSpec{Host: globals.DefaultHostName}).CoderAppsHost(); got != wildcard {
		t.Errorf("the Gateway's coder listener would be %q but Coder serves ports on %q", got, wildcard)
	}
	raw, err := gatewayFS.ReadFile("resources/gateway/gateway-cloud.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const host = "example.test"
	out, err := files.ApplyTemplate(raw, v1alpha1.BuildCustomizationSpec{Host: host, DNSProvider: "gcp"})
	if err != nil {
		t.Fatalf("rendering the cloud gateway: %v", err)
	}
	listener := gatewayListener(t, string(out), "*.coder."+host)
	if listener == nil {
		t.Fatalf("the cloud Gateway has no listener for *.coder.%s: a port URL would serve the *.%s certificate, "+
			"which does not cover it (a TLS wildcard matches one label)", host, host)
	}
	refs := toSlice(nestedMap(listener, "tls")["certificateRefs"])
	if toString(listener["protocol"]) != "HTTPS" || len(refs) != 1 || toString(refs[0].(map[string]any)["name"]) != "adhar-cert" {
		t.Errorf("the *.coder.%s listener must terminate HTTPS with adhar-cert, the certificate cert-manager "+
			"builds from the listener names: %v", host, listener)
	}
}

// A host whose first label is already `coder` gets no listener: the recursive
// `*.coder.coder.<zone>` is refused by Let's Encrypt and would fail the whole
// certificate order, every platform URL with it.
func TestTheCoderListenerNeverMakesTheCertificateRecursive(t *testing.T) {
	raw, err := gatewayFS.ReadFile("resources/gateway/gateway-cloud.yaml")
	if err != nil {
		t.Fatal(err)
	}
	out, err := files.ApplyTemplate(raw, v1alpha1.BuildCustomizationSpec{Host: "coder.example.test", DNSProvider: "gcp"})
	if err != nil {
		t.Fatalf("rendering the cloud gateway: %v", err)
	}
	if strings.Contains(string(out), "*.coder.coder.") {
		t.Error("host coder.example.test rendered a *.coder.coder.example.test listener; Let's Encrypt refuses it and the whole order fails")
	}
	if strings.Contains(string(out), "name: https-coder") {
		t.Error("host coder.example.test still renders the https-coder listener")
	}
}

// Every workspace accepts the platform's port hosts in Vite, derived from the
// access URL so it can never name a host the wildcard does not serve.
func TestWorkspacesLetViteServeThePortHosts(t *testing.T) {
	devcontainer, _, _ := coderDevcontainerTemplate(t)
	seed := readStackFile(t, coderSeedFile)
	for name, body := range map[string]string{
		"devcontainer main.tf": devcontainer,
		// Inside the git-credentials block: the snippet the seed patches into
		// coder_agent.main (TestCoderStarterPatchLandsInTheRightBlocks).
		"kubernetes agent-env.snip": scriptBlock(t, seed, "git-credentials"),
	} {
		if !strings.Contains(body, viteAllowedHostsLine) {
			t.Errorf("%s: the agent env no longer sets %s; every Vite dev server answers "+
				"\"Blocked request. This host is not allowed\" on its port URL", name, viteAllowedHostsLine)
		}
	}
	i := strings.Index(devcontainer, `resource "coder_agent" "main"`)
	j := strings.Index(devcontainer, "metadata {")
	if i < 0 || j < i || !strings.Contains(devcontainer[i:j], viteAllowedHostsLine) {
		t.Error("devcontainer main.tf: the Vite allowed host must be in coder_agent.main's env, which every session inherits")
	}

	// Evaluate the expression the way Coder's provisioner will, where a
	// Terraform is at hand: the result must be the wildcard minus its `*`.
	bin := ""
	for _, b := range []string{"tofu", "terraform"} {
		if p, err := exec.LookPath(b); err == nil {
			bin = p
			break
		}
	}
	if bin == "" {
		t.Log("no tofu/terraform: the expression was checked as text only")
		return
	}
	expr := strings.TrimSpace(strings.SplitN(viteAllowedHostsLine, "=", 2)[1])
	for access, want := range map[string]string{
		"https://coder.cloud.example.org":       ".coder.cloud.example.org",
		"https://coder.adhar.localtest.me:8443": ".coder.adhar.localtest.me",
		"https://Coder.Example.org/":            ".coder.example.org",
	} {
		cmd := exec.Command(bin, "console")
		cmd.Dir = t.TempDir()
		cmd.Stdin = strings.NewReader(strings.ReplaceAll(expr, "data.coder_workspace.me.access_url", `"`+access+`"`) + "\n")
		got, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s console: %v", bin, err)
		}
		if strings.Trim(strings.TrimSpace(string(got)), `"`) != want {
			t.Errorf("access URL %s: Vite allowed host %s, want %s", access, strings.TrimSpace(string(got)), want)
		}
	}
}

// The person is told where a dev server opens, in both templates.
func TestTemplateReadmesPointAtThePortURL(t *testing.T) {
	devcontainer := readStackFile(t, coderDevcontainerManifest)
	seed := readStackFile(t, coderSeedFile)
	for name, body := range map[string]string{"devcontainer README": devcontainer, "kubernetes README (seed 5c)": seed} {
		if !strings.Contains(body, "<port>--main--<workspace>--<you>.coder.<platform host>") {
			t.Errorf("%s: no word on where a dev server opens; people fall back to code-server's /proxy/<port>/", name)
		}
	}
	if !strings.Contains(seed, "cat >> /tmp/tpl/${TEMPLATE_NAME}/README.md <<'MD'") {
		t.Error("the kubernetes seed no longer appends the dev-server section to the starter's README")
	}
}

func gatewayListener(t *testing.T, rendered, hostname string) map[string]any {
	t.Helper()
	for _, d := range manifestDocs(rendered) {
		if d["kind"] != "Gateway" {
			continue
		}
		for _, l := range toSlice(nestedMap(d, "spec")["listeners"]) {
			lm, _ := l.(map[string]any)
			if toString(lm["hostname"]) == hostname {
				return lm
			}
		}
	}
	return nil
}
