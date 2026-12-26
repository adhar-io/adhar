package adharplatform

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Plane's Caddy frontends must not rate-limit static files per client IP.
//
// Their Caddyfile limits static requests per {client_ip}. Behind the platform
// every request reaches Caddy from the SSO proxy and resolves to the load
// balancer's node address, so all users share one budget, and the onboarding
// page loads a few hundred JS chunks on a cold cache: the first visit after
// sign-in tripped the limit (then 300 a minute), Caddy held requests ~50 s, the
// proxy cancelled them and /onboarding/ never rendered (AWS, 2026-10-31).
//
// Since v1.5.3 the limit is read from WEB_ASSET_RATE_LIMIT / ADMIN_ASSET_RATE_LIMIT,
// so the package sets those out of reach of one shared address and keeps the
// image's own Caddyfile — which also caches hashed assets as immutable and
// answers a missing chunk with 404. The copy this package used to mount over it
// had neither.
func TestPlaneFrontendsServeStaticFilesWithoutAPerIPLimit(t *testing.T) {
	const floor = 100000 // requests a minute; upstream's default is 3000
	body := readStackFile(t, "application/plane/manifests/install.yaml")
	want := map[string]struct{ container, env string }{
		"plane-web-wl":   {"plane-web", "WEB_ASSET_RATE_LIMIT"},
		"plane-admin-wl": {"plane-admin", "ADMIN_ASSET_RATE_LIMIT"},
	}
	set := map[string]bool{}
	for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(body, -1) {
		var obj map[string]interface{}
		if yaml.Unmarshal([]byte(doc), &obj) != nil || obj == nil {
			continue
		}
		name, _ := dig(obj, "metadata", "name").(string)
		if obj["kind"] == "ConfigMap" && name == "plane-caddyfiles" {
			t.Error("ConfigMap plane-caddyfiles is back: a Caddyfile mounted over the image's drops its asset caching and 404s")
		}
		w, ok := want[name]
		if obj["kind"] != "Deployment" || !ok {
			continue
		}
		for _, c := range containersOf(dig(obj, "spec").(map[string]interface{})) {
			if c["name"] != w.container {
				continue
			}
			mounts, _ := c["volumeMounts"].([]interface{})
			for _, m := range mounts {
				if mm, _ := m.(map[string]interface{}); mm["mountPath"] == "/etc/caddy/Caddyfile" {
					t.Errorf("%s mounts a Caddyfile over the image's own", name)
				}
			}
			envs, _ := c["env"].([]interface{})
			for _, e := range envs {
				em, _ := e.(map[string]interface{})
				if em["name"] != w.env {
					continue
				}
				n, err := strconv.Atoi(toString(em["value"]))
				if err != nil || n < floor {
					t.Errorf("%s sets %s=%v; below %d a minute every user behind the proxy shares one budget", name, w.env, em["value"], floor)
				}
				set[name] = true
			}
		}
	}
	for deploy, w := range want {
		if !set[deploy] {
			t.Errorf("%s does not set %s; the image's per-IP limit throttles every user as one", deploy, w.env)
		}
	}
	gen := readStackFile(t, "application/plane/generate-manifests.sh")
	for _, v := range []string{"WEB_ASSET_RATE_LIMIT", "ADMIN_ASSET_RATE_LIMIT"} {
		if !strings.Contains(gen, v) {
			t.Errorf("generate-manifests.sh does not set %s; regenerating would bring the limit back", v)
		}
	}
}
