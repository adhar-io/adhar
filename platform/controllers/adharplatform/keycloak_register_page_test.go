package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The sign-up page (2026-12-16). keycloak.v2's register page said "Sign in to
// adhar" in the tab while asking someone to CREATE an account, headed itself
// "Register", carried a "* Required fields" note over a form whose every field
// is required, and left with "« Back to Login". The wording lives in the
// theme's messages bundle, the note is hidden by adhar.css, and the realm's
// display name is "Adhar" on a fresh realm and an existing one.

const keycloakPkg = "../../stack/packages/security/keycloak"

func readKeycloakPkg(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(keycloakPkg, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func themeMessages(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, line := range strings.Split(readKeycloakPkg(t, "theme/adhar/login/messages/messages_en.properties"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("messages_en.properties: %q is not key=value", line)
		}
		m[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return m
}

func TestTheRegisterPageSpeaksAboutCreatingAnAccount(t *testing.T) {
	m := themeMessages(t)
	// loginTitle is the tab title of every login page, register included.
	if v, ok := m["loginTitle"]; !ok || strings.Contains(strings.ToLower(v), "sign in") || !strings.Contains(v, "{0}") {
		t.Errorf("loginTitle = %q; the register page's tab must not say it is signing in, and must still name the realm ({0})", v)
	}
	if v := m["registerTitle"]; v == "" || strings.EqualFold(v, "Register") {
		t.Errorf("registerTitle = %q; the heading must say what the page does (\"Create your account\")", v)
	}
	if v := m["backToLogin"]; v == "" || strings.Contains(v, "«") || !strings.Contains(strings.ToLower(v), "sign in") {
		t.Errorf("backToLogin = %q; the way back must offer to sign in, not step backwards", v)
	}
}

func TestTheRegisterPageHidesTheRequiredFieldsNote(t *testing.T) {
	css := readKeycloakPkg(t, "theme/adhar/login/resources/css/adhar.css")
	rule := regexp.MustCompile(`body\[data-page-id='login-register'\] \.subtitle\s*\{\s*display:\s*none;\s*\}`)
	if !rule.MatchString(css) {
		t.Error("adhar.css does not hide the register page's \"* Required fields\" note (body[data-page-id='login-register'] .subtitle { display: none; })")
	}
	// Only there: on update-profile the note separates required attributes from optional ones.
	if regexp.MustCompile(`(?m)^\.subtitle\s*\{[^}]*display:\s*none`).MatchString(css) {
		t.Error("adhar.css hides .subtitle on every page; hide it on the register page only")
	}
}

// Every key the theme ConfigMap carries must be mounted, or the file does not
// exist in the pod and Keycloak silently uses the parent's.
func TestEveryThemeFileIsMountedIntoKeycloak(t *testing.T) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal([]byte(readKeycloakPkg(t, "manifests/theme-configmap.yaml")), &cm); err != nil {
		t.Fatal(err)
	}
	if got, want := cm.Data["messages_en.properties"], readKeycloakPkg(t, "theme/adhar/login/messages/messages_en.properties"); got != want {
		t.Error("theme-configmap.yaml's messages_en.properties differs from the theme source; run hack/gen-keycloak-theme-configmap.sh")
	}
	tmpl := readKeycloakPkg(t, "manifests/install.yaml.tmpl")
	for key := range cm.Data {
		item := regexp.MustCompile(`- key: ` + regexp.QuoteMeta(key) + `\n\s+path: login/(\S+)`)
		m := item.FindStringSubmatch(tmpl)
		if m == nil {
			t.Errorf("install.yaml.tmpl does not mount theme key %s", key)
			continue
		}
		src, err := os.ReadFile(filepath.Join(keycloakPkg, "theme/adhar/login", m[1]))
		if err != nil {
			t.Errorf("theme key %s is mounted at login/%s, which is not where the theme source keeps it", key, m[1])
			continue
		}
		// The ConfigMap is what Keycloak serves; an edit to the source that was
		// never regenerated reaches no browser.
		if string(src) != cm.Data[key] {
			t.Errorf("theme-configmap.yaml's %s differs from login/%s; run hack/gen-keycloak-theme-configmap.sh", key, m[1])
		}
	}
}

// The tab title is "{0}" — the realm's display name — so the realm must have
// one on both paths; without it Keycloak shows the realm id, lowercase.
func TestTheRealmIsNamedAdharOnBothPaths(t *testing.T) {
	s := keycloakConfigSource(t)
	pm := regexp.MustCompile(`(?m)^\s*realm-payload\.json: \|\n\s*(\{.*)$`).FindStringSubmatch(s)
	hm := regexp.MustCompile(`harden_realm\(\) \{\n\s*kc -X PUT --data '(\{.*?\})'`).FindStringSubmatch(s)
	if pm == nil || hm == nil {
		t.Fatal("realm-payload.json or harden_realm not found")
	}
	for route, raw := range map[string]string{"realm-payload.json": pm[1], "harden_realm": hm[1]} {
		if v := jsonObject(t, raw, route)["displayName"]; v != "Adhar" {
			t.Errorf("%s: displayName = %v, want \"Adhar\"", route, v)
		}
	}
}

// The register page centres its title and the "Already have an account? Sign
// in" link (2026-12-16). The link lives in #kc-form-options, a space-between
// row built for the sign-in page's remember-me | forgot-password pair, so the
// centring must stay scoped to the register page.
func TestTheRegisterPageCentresItsTitleAndSignInLink(t *testing.T) {
	css := readKeycloakPkg(t, "theme/adhar/login/resources/css/adhar.css")
	block := func(selector string) string {
		m := regexp.MustCompile(regexp.QuoteMeta(selector) + `\s*\{([^}]*)\}`).FindStringSubmatch(css)
		if m == nil {
			return ""
		}
		return m[1]
	}
	reg := "body[data-page-id='login-register'] "
	if !regexp.MustCompile(`text-align:\s*center`).MatchString(block(reg + "#kc-page-title")) {
		t.Error("the register page title is not centred (" + reg + "#kc-page-title { text-align: center })")
	}
	if !regexp.MustCompile(`grid-template-columns:\s*1fr;`).MatchString(block(reg + ".pf-v5-c-login__main-header")) {
		t.Error("the register header keeps PatternFly's title|actions columns, so the title centres in the first column only")
	}
	if !regexp.MustCompile(`justify-content:\s*center`).MatchString(block(reg + "#kc-form-options")) {
		t.Error("the register page's sign-in link is not centred (" + reg + "#kc-form-options { justify-content: center })")
	}
	if !regexp.MustCompile(`justify-content:\s*space-between`).MatchString(block("#kc-form-options,\n.pf-v5-c-form__group.kc-form-options")) {
		t.Error("the sign-in page's options row lost space-between; centre the register page only")
	}
}
