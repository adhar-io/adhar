package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The bridge forwarded every cookie to the app, the oauth2-proxy's own
// included. Once a Keycloak session outgrew one cookie the proxy split it
// (_adhar_sso_metabase_0, _1, …), the Cookie header passed Metabase's 8 KB
// limit, and every page answered 431 right after sign-in (2027-01-01). The app
// never reads the proxy's or the bridge's cookies; it must get only its own.
// Run against the real bridge and a fake app that records what reaches it.
func TestTheSSOBridgeKeepsTheProxysCookiesFromTheApp(t *testing.T) {
	python3, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	bridge, err := filepath.Abs(filepath.Join("..", "..", "..", "hack", "sso-bridge", "sso_bridge.py"))
	if err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(t.TempDir(), "harness.py")
	if err := os.WriteFile(harness, []byte(ssoBridgeCookieHarness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(python3, "-I", harness, bridge).CombinedOutput()
	if err != nil {
		t.Fatalf("harness: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	want := "metabase.SESSION=abc; theme=dark"
	if got != want {
		t.Errorf("the app received Cookie %q, want %q: the proxy's session, its CSRF cookie and the bridge's owner cookie must stay out", got, want)
	}
}

const ssoBridgeCookieHarness = `
import http.client, http.server, importlib.util, os, socket, sys, threading

def free_port():
    s = socket.socket(); s.bind(("127.0.0.1", 0)); p = s.getsockname()[1]; s.close(); return p

seen = {}
class App(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        seen["cookie"] = self.headers.get("cookie", "")
        self.send_response(200); self.send_header("Content-Length", "2"); self.end_headers(); self.wfile.write(b"{}")

app_port, bridge_port = free_port(), free_port()
threading.Thread(target=http.server.HTTPServer(("127.0.0.1", app_port), App).serve_forever, daemon=True).start()
os.environ.update(MODE="metabase", UPSTREAM=f"http://127.0.0.1:{app_port}", BRIDGE_SECRET="k")
spec = importlib.util.spec_from_file_location("bridge", sys.argv[1])
bridge = importlib.util.module_from_spec(spec); spec.loader.exec_module(bridge)
srv = http.server.ThreadingHTTPServer(("127.0.0.1", bridge_port), bridge.Handler)
threading.Thread(target=srv.serve_forever, daemon=True).start()

big = "x" * 4000
cookie = "; ".join([
    "_adhar_sso_metabase_0=" + big, "_adhar_sso_metabase_1=" + big,
    "_adhar_sso_metabase_abc123_csrf=t", "metabase.SESSION=abc",
    "adhar_sso_owner=o", "theme=dark"])
c = http.client.HTTPConnection("127.0.0.1", bridge_port, timeout=10)
c.request("GET", "/api/user/current", headers={"Cookie": cookie, "Accept": "application/json"})
c.getresponse().read()
print(seen.get("cookie", "<nothing reached the app>"))
`
