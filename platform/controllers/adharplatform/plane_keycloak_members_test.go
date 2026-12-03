package adharplatform

import (
	"regexp"
	"strings"
	"testing"
)

// Plane's workspace membership follows Keycloak (2026-12-03). A person reached
// Plane only by signing in once, so someone who had never opened it did not
// exist there and the console's "assigned to me" widgets were empty ("No Plane
// member has your console email"). plane-project-access now pre-creates every
// platform-organisation person from ConfigMap/keycloak-directory and keeps their
// workspace role on their groups. Live-proven against plane-backend 1.4.2-4's
// own models (new account, demotion capping project roles, a removed Keycloak
// user, mixed-case email, break-glass/tenant/deactivated untouched, idempotent).
func TestPlaneMembershipFollowsKeycloak(t *testing.T) {
	access := readStackFile(t, "application/plane/manifests/project-access.yaml")
	setup := readStackFile(t, "application/plane/manifests/instance-setup.yaml")

	// The sync and the fork's sign-in must apply the SAME groups, or a sign-in
	// and the next run pull the role in opposite directions every five minutes.
	for _, k := range []string{"KEYCLOAK_ADMIN_GROUPS", "KEYCLOAK_GUEST_GROUPS"} {
		signIn := regexp.MustCompile(`cfg\("` + k + `", "([^"]*)"`).FindStringSubmatch(setup)
		sync := regexp.MustCompile(`name: ` + k + `\n\s+value: (\S+)`).FindStringSubmatch(access)
		if signIn == nil || sync == nil || signIn[1] != sync[1] {
			t.Errorf("%s: sign-in applies %v, the membership sync %v; they must be identical", k, signIn, sync)
		}
	}

	for _, want := range []struct{ needle, why string }{
		{"configMap: {name: keycloak-directory, optional: true}", "the directory is mounted (the pod has no API token) and optional"},
		{"mountPath: /opt/keycloak-directory", "the script reads the mounted directory"},
		{"value: /opt/keycloak-directory/users.json", "KEYCLOAK_DIRECTORY_FILE points at the mounted file"},
		{"password=make_password(None)", "a pre-created account has no usable password: Keycloak is its only way in"},
		{`last_login_medium="keycloak"`, "the first Keycloak sign-in links to the pre-created account"},
		{`Lower("email")`, "an account stored with different case must not get a duplicate"},
		{"WorkspaceMember.objects.bulk_create(add", "new members are added"},
		{"role__gt=role).update(role=role)", "a lowered workspace role caps the person's project roles"},
		{"if any(r == ADMIN for r, _, _ in wanted.values()):", "removals only from a directory that names an admin"},
		{`member__last_login_medium="keycloak"`, "only accounts that came from Keycloak are removed"},
		{"exclude(member_id__in=keep)", "never the owner or the console key's user"},
		{"u.last_logout_time is not None", "an account deactivated inside Plane stays deactivated"},
		{`any(g.startswith(f"ws-team-{ORG}.") for g in groups)`, "platform teams' members are workspace members"},
	} {
		if !strings.Contains(access, want.needle) {
			t.Errorf("plane-project-access lacks %q: %s", want.needle, want.why)
		}
	}
	// The pod must not gain API access just to read the directory.
	if !strings.Contains(access, "automountServiceAccountToken: false") {
		t.Error("plane-project-access must keep automountServiceAccountToken: false")
	}
}
