package adharplatform

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// RustFS 1.1.0 strips its own `rustfs_oidc_state` Set-Cookie from admin
// responses while its OIDC callback still requires the cookie, so every
// console sign-in ended in "OIDC login was not started by this browser"
// (rustfs/rustfs#10666; fixed on main by #10670, in no release). The edge
// proxy's sidecar restores exactly that cookie. This test holds the
// workaround in place for as long as an affected release is pinned, and
// fails on a version bump so whoever bumps it re-checks whether the release
// carries #10670 and can drop the sidecar.
func TestRustFSConsoleRestoresTheOIDCStateCookie(t *testing.T) {
	install := readStackFile(t, "data/rustfs/manifests/install.yaml")
	m := regexp.MustCompile(`image:\s*\S*rustfs/rustfs:(\S+)`).FindStringSubmatch(install)
	if m == nil {
		t.Fatal("no rustfs/rustfs image found in data/rustfs/manifests/install.yaml")
	}
	affected := map[string]bool{"1.1.0": true, "1.1.0-glibc": true}
	if !affected[m[1]] {
		t.Fatalf("RustFS is now %s. 1.1.0 dropped its own OIDC state cookie and console-sso.yaml carries "+
			"an nginx sidecar that puts it back. If this release contains rustfs/rustfs#10670 "+
			"(78e86a873) — check that `/rustfs/admin/v3/oidc/authorize/default` answers with "+
			"Set-Cookie: rustfs_oidc_state — remove the sidecar, point --upstream back at "+
			"rustfs-console:9001 and add the new version to this test as fixed; otherwise add it "+
			"to `affected`", m[1])
	}

	var cm struct {
		Data map[string]string `json:"data"`
	}
	var upstream string
	var sidecarMountsConfig bool
	for _, doc := range strings.Split(readStackFile(t, "data/rustfs/manifests/console-sso.yaml"), "\n---\n") {
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
			t.Fatalf("parse console-sso.yaml: %v", err)
		}
		switch {
		case head.Kind == "ConfigMap" && head.Metadata.Name == "rustfs-console-oidc-cookie":
			if err := yaml.Unmarshal([]byte(doc), &cm); err != nil {
				t.Fatal(err)
			}
		case head.Kind == "Deployment" && head.Metadata.Name == "rustfs-oauth2-proxy":
			var d struct {
				Spec struct {
					Template struct {
						Spec struct {
							Containers []struct {
								Name         string   `json:"name"`
								Args         []string `json:"args"`
								VolumeMounts []struct {
									Name      string `json:"name"`
									MountPath string `json:"mountPath"`
								} `json:"volumeMounts"`
							} `json:"containers"`
							Volumes []struct {
								Name      string `json:"name"`
								ConfigMap struct {
									Name string `json:"name"`
								} `json:"configMap"`
							} `json:"volumes"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			}
			if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
				t.Fatal(err)
			}
			vols := map[string]string{}
			for _, v := range d.Spec.Template.Spec.Volumes {
				vols[v.Name] = v.ConfigMap.Name
			}
			for _, c := range d.Spec.Template.Spec.Containers {
				for _, a := range c.Args {
					if strings.HasPrefix(a, "--upstream=") {
						upstream = strings.TrimPrefix(a, "--upstream=")
					}
				}
				for _, vm := range c.VolumeMounts {
					if vols[vm.Name] == "rustfs-console-oidc-cookie" && vm.MountPath == "/etc/nginx/conf.d" {
						sidecarMountsConfig = true
					}
				}
			}
		}
	}

	conf := cm.Data["default.conf"]
	if conf == "" {
		t.Fatal("ConfigMap rustfs-console-oidc-cookie (key default.conf) is missing from console-sso.yaml")
	}
	if !sidecarMountsConfig {
		t.Error("no container of rustfs-oauth2-proxy mounts rustfs-console-oidc-cookie at /etc/nginx/conf.d")
	}
	listen := regexp.MustCompile(`listen\s+127\.0\.0\.1:(\d+);`).FindStringSubmatch(conf)
	if listen == nil || upstream != "http://127.0.0.1:"+listen[1] {
		t.Errorf("oauth2-proxy --upstream = %q, want the sidecar's listener (%v): a proxy that still goes "+
			"straight to rustfs-console never gets the cookie restored", upstream, listen)
	}
	for _, want := range []struct{ re, why string }{
		{`map \$upstream_http_location \$rustfs_oidc_state \{[^}]*\[\?&\]state=`,
			"the cookie's value must be the state of RustFS's own authorize redirect"},
		{`rustfs_oidc_state=\$rustfs_oidc_state; Path=/rustfs/admin/v3/oidc/callback/\$rustfs_oidc_provider;[^"]*HttpOnly; SameSite=Lax; Secure`,
			"the cookie must carry RustFS's attributes, scoped to the callback path, Secure behind the https edge"},
		{`location ~ \^/rustfs/admin/v3/oidc/authorize/[^{]*\{[^}]*add_header Set-Cookie \$rustfs_oidc_state_cookie;`,
			"only the authorize response may set it"},
		{`client_max_body_size 0;`, "object uploads from the console pass through this proxy"},
		{`proxy_set_header Host \$http_host;`, "SigV4 signs the Host header; a rewritten Host breaks every console S3 call"},
		{`proxy_pass http://rustfs-console\.adhar-system\.svc\.cluster\.local:9001;`, "the sidecar must reach the console listener"},
	} {
		if !regexp.MustCompile(want.re).MatchString(conf) {
			t.Errorf("rustfs-console-oidc-cookie default.conf does not match %q: %s", want.re, want.why)
		}
	}
}
