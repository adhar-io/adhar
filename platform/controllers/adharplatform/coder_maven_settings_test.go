package adharplatform

import (
	"strings"
	"testing"
)

// `mvn` in a cloud environment failed on adhar-kit-parent while app-ci passed
// (2026-12-06): Maven 3.8+ blocks every http:// repository through its global
// `maven-default-http-blocker` mirror, and the platform's Nexus is in-cluster
// http. app-ci neutralises that mirror in its own settings file; the
// environments must do the same, at start, without overwriting a settings.xml
// the person wrote.
func TestCloudEnvironmentsConfigureThePlatformMavenRegistry(t *testing.T) {
	for _, f := range []string{
		"application/coder/manifests/devcontainer-template.yaml",
		"application/coder/manifests/templates-seed.yaml",
	} {
		s := readStackFile(t, f)
		for _, want := range []string{
			// The GLOBAL settings carry the blocker override: a `*` mirror in a
			// repository's own settings.xml still loses to the distribution's
			// global blocker (reproduced in a workspace, 2026-12-06).
			`MAVEN_ARGS         = "-gs /home/coder/.m2/adhar-global-settings.xml"`,
			`'</settings>' > "$HOME/.m2/adhar-global-settings.xml"`,
			`MS="$HOME/.m2/settings.xml"`,
			`if [ ! -f "$MS" ] || grep -q 'adhar-platform-managed' "$MS"; then`,
			`<mirror><id>maven-default-http-blocker</id><mirrorOf>dummy</mirrorOf>`,
			`<mirror><id>nexus-public</id><mirrorOf>*</mirrorOf>`,
			`http://nexus.adhar-system.svc.cluster.local:8081/repository/maven-public/`,
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: the workspace start does not write the platform Maven settings (missing %q)", f, want)
			}
		}
		// The block lives inside a Terraform heredoc: a dollar-brace would be
		// interpolated by HCL and break the template.
		i := strings.Index(s, "# Maven: the platform's registry")
		j := strings.Index(s[i:], "\n        fi\n")
		if i < 0 || j < 0 || strings.Contains(s[i:i+j], "${") {
			t.Errorf("%s: the Maven block is missing or contains a dollar-brace HCL would interpolate", f)
		}
	}
}
