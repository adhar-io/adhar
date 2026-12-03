package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// `application-developer` (2026-12-03) is the realm group for people who build
// and ship applications. Two things are pinned:
//
//   - every realm gets it, EXISTING ones included: the realm-creation block runs
//     only when the realm is created, so a group introduced later is ensured in
//     the idempotent every-run loop or upgraded clusters never have it;
//   - it carries no Kubernetes authority of its own. A developer's namespaces
//     come from their team (`ws-team-<org>.<team>`, bound per namespace by the
//     Project composition); a binding on the realm group would hand every
//     application developer every tenant's namespaces, the hole that the empty
//     adhar-oidc-application-admin binding closed.
func TestApplicationDeveloperRoleExistsAndGrantsNoClusterAuthority(t *testing.T) {
	stack := filepath.Join("..", "..", "stack")
	cfg, err := os.ReadFile(filepath.Join(stack, "packages", "security", "keycloak", "manifests", "keycloak-config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(cfg)
	if !strings.Contains(src, "group-application-developer-payload.json: |\n    {\"name\":\"application-developer\"}") {
		t.Error("keycloak-config.yaml has no application-developer group payload")
	}
	ensure := regexp.MustCompile(`(?m)^    for g in ([^;]*); do\n      if \[ -z "\$\(kc "\$\{REALM_URL\}/groups\?search=\$\{g\}&exact=true"`).FindStringSubmatch(src)
	if ensure == nil || !strings.Contains(" "+ensure[1]+" ", " application-developer ") {
		t.Error("application-developer is not in the every-run group loop; realms that already exist would never get it")
	}

	var bound []string
	_ = filepath.WalkDir(filepath.Join("..", ".."), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !(strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yaml.tmpl")) {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(raw), "application-developer") {
			return nil
		}
		for _, doc := range strings.Split(string(raw), "\n---") {
			var o struct {
				Kind     string `yaml:"kind"`
				Subjects []struct {
					Name string `yaml:"name"`
				} `yaml:"subjects"`
			}
			if yaml.Unmarshal([]byte(doc), &o) != nil || o.Kind != "ClusterRoleBinding" {
				continue
			}
			for _, s := range o.Subjects {
				if s.Name == "oidc:application-developer" {
					bound = append(bound, p)
				}
			}
		}
		return nil
	})
	if len(bound) > 0 {
		t.Errorf("oidc:application-developer is bound cluster-wide in %v; a developer's authority belongs to their team's namespaces", bound)
	}
}
