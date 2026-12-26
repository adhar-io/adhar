package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// An application declares realm groups with attributes in its keycloak-client
// ConfigMap (`groups.json`); configure.sh's `# >>> app-groups` block creates and
// reconciles them. A user-attribute mapper falls back to the user's groups, so a
// group can hand an application attribute (a tenant) to the people an
// administrator puts in it. These tests run the block under bash with Keycloak
// and kubectl stubbed.

const appGroupsHarness = `
set -u
REALM_URL=http://kc/admin/realms/adhar
: > "$DIR/log"
kubectl() { printf '%s' "$CMS"; }
kc() {
  echo "kc $*" >> "$DIR/log"
  case "$*" in
    *"groups?search="*) printf '%s' "${FOUND:-[]}" ;;
    *"-X POST"*) : ;;
    *"-X PUT"*) cp /tmp/app-group.json "$DIR/put.json" ;;
    *"/groups/g1") printf '%s' "${REP:-{\}}" ;;
    *) : ;;
  esac
}
`

func appGroupsConfigMaps(t *testing.T, byName map[string]string) string {
	t.Helper()
	var items []map[string]any
	for name, groups := range byName {
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": name},
			"data":     map[string]any{"groups.json": groups, "client.json": "{}"},
		})
	}
	b, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func runAppGroupsBlock(t *testing.T, env map[string]string) (out, log, put string) {
	t.Helper()
	for _, b := range []string{"bash", "jq", "base64"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not available", b)
		}
	}
	s := keycloakConfigureScript(t)
	a, b := strings.Index(s, "# >>> app-groups"), strings.Index(s, "# <<< app-groups")
	if a < 0 || b < a {
		t.Fatal("configure.sh has no `# >>> app-groups` block")
	}
	dir := t.TempDir()
	cmd := exec.Command("bash", "-c", appGroupsHarness+s[a:b]+"\nreconcile_app_groups\n")
	cmd.Env = append(os.Environ(), "DIR="+dir)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	o, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("app-groups block failed: %v\n%s", err, o)
	}
	l, _ := os.ReadFile(filepath.Join(dir, "log"))
	p, _ := os.ReadFile(filepath.Join(dir, "put.json"))
	return string(o), string(l), string(p)
}

func TestAnAppGroupIsCreatedWithItsAttributesAndItsMarker(t *testing.T) {
	out, log, _ := runAppGroupsBlock(t, map[string]string{
		"CMS": appGroupsConfigMaps(t, map[string]string{
			"pariksha-web-keycloak-client": `[{"name":"pariksha-tenant-anvita","attributes":{"tenant_id":["anvita"]}}]`,
		}),
	})
	want := `-X POST --data {"name":"pariksha-tenant-anvita","attributes":{"tenant_id":["anvita"],"adhar.io/declared-by":["pariksha-web-keycloak-client"]}} http://kc/admin/realms/adhar/groups`
	if !strings.Contains(log, want) {
		t.Errorf("the missing group is not created with its attributes and marker:\n%s", log)
	}
	if strings.Contains(out, "reconciled") || strings.Contains(log, "-X PUT") {
		t.Error("a group that did not exist was updated rather than created")
	}
}

func TestAnAppGroupItDeclaredIsReconciledAndKeepsOtherAttributes(t *testing.T) {
	_, _, put := runAppGroupsBlock(t, map[string]string{
		"CMS": appGroupsConfigMaps(t, map[string]string{
			"pariksha-web-keycloak-client": `[{"name":"pariksha-tenant-anvita","attributes":{"tenant_id":"anvita"}}]`,
		}),
		"FOUND": `[{"id":"g1","name":"pariksha-tenant-anvita"}]`,
		"REP":   `{"id":"g1","name":"pariksha-tenant-anvita","attributes":{"tenant_id":["old"],"note":["kept"],"adhar.io/declared-by":["pariksha-web-keycloak-client"]}}`,
	})
	var rep struct {
		Attributes map[string][]string `json:"attributes"`
	}
	if err := json.Unmarshal([]byte(put), &rep); err != nil {
		t.Fatalf("no group was PUT, or not JSON: %v (%q)", err, put)
	}
	if got := rep.Attributes["tenant_id"]; len(got) != 1 || got[0] != "anvita" {
		t.Errorf("the declared attribute is not authoritative (a bare string becomes a list): %v", got)
	}
	if got := rep.Attributes["note"]; len(got) != 1 || got[0] != "kept" {
		t.Errorf("an attribute the app did not declare was dropped: %v", rep.Attributes)
	}
	if got := rep.Attributes["adhar.io/declared-by"]; len(got) != 1 || got[0] != "pariksha-web-keycloak-client" {
		t.Errorf("the marker is lost: %v", got)
	}
}

func TestAGroupNotDeclaredByThisConfigMapIsLeftAlone(t *testing.T) {
	for owner, rep := range map[string]string{
		"made by hand":  `{"id":"g1","name":"shared","attributes":{}}`,
		"another app's": `{"id":"g1","name":"shared","attributes":{"adhar.io/declared-by":["other-keycloak-client"]}}`,
		"no attributes": `{"id":"g1","name":"shared"}`,
	} {
		out, log, _ := runAppGroupsBlock(t, map[string]string{
			"CMS":   appGroupsConfigMaps(t, map[string]string{"mine": `[{"name":"shared","attributes":{"tenant_id":["x"]}}]`}),
			"FOUND": `[{"id":"g1","name":"shared"}]`,
			"REP":   rep,
		})
		if strings.Contains(log, "-X PUT") || strings.Contains(log, "-X POST") {
			t.Errorf("%s: a group this ConfigMap did not declare was changed:\n%s", owner, log)
		}
		if !strings.Contains(out, "left alone") {
			t.Errorf("%s: no warning that the group was left alone: %s", owner, out)
		}
	}
}

func TestPlatformGroupNamesAndOddNamesAreRefused(t *testing.T) {
	for _, name := range []string{"platform-admin", "ws-team-adhar.pariksha", "Admins", "../x", ""} {
		groups, _ := json.Marshal([]map[string]any{{"name": name, "attributes": map[string]any{"tenant_id": []string{"x"}}}})
		_, log, _ := runAppGroupsBlock(t, map[string]string{
			"CMS": appGroupsConfigMaps(t, map[string]string{"app": string(groups)}),
		})
		if strings.Contains(log, "-X POST") || strings.Contains(log, "-X PUT") {
			t.Errorf("group %q was written", name)
		}
	}
}

func TestAnAppCannotSetTheMarkerItself(t *testing.T) {
	_, log, _ := runAppGroupsBlock(t, map[string]string{
		"CMS": appGroupsConfigMaps(t, map[string]string{
			"sneaky": `[{"name":"g","attributes":{"adhar.io/declared-by":["victim"],"k":["v"]}}]`,
		}),
	})
	if strings.Contains(log, `"victim"`) || !strings.Contains(log, `"adhar.io/declared-by":["sneaky"]`) {
		t.Errorf("the declared marker was taken from the payload, not the ConfigMap:\n%s", log)
	}
}

func TestAConfigMapWithoutGroupsDeclaresNone(t *testing.T) {
	cms, _ := json.Marshal(map[string]any{"items": []any{map[string]any{
		"metadata": map[string]any{"name": "plain"},
		"data":     map[string]any{"client.json": "{}"},
	}}})
	_, log, _ := runAppGroupsBlock(t, map[string]string{"CMS": string(cms)})
	if strings.TrimSpace(log) != "" {
		t.Errorf("a client ConfigMap without groups.json reached Keycloak:\n%s", log)
	}
}

// Declared on a fresh realm (the Sync-hook Job) and on every CronJob run, so a
// ConfigMap applied later is picked up without re-syncing Keycloak.
func TestAppGroupsAreReconciledOnBothPaths(t *testing.T) {
	s := keycloakConfigureScript(t)
	if n := strings.Count(s, "\n  reconcile_app_groups\n") + strings.Count(s, "\nreconcile_app_groups\n"); n != 2 {
		t.Errorf("reconcile_app_groups runs on %d path(s); want the full run AND the CronJob", n)
	}
}
