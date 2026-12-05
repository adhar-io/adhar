package adharplatform

import (
	"regexp"
	"strings"
	"testing"
)

// The organisation's credentials must not wait for Harbor's sign-in mode
// (GCP, 2026-12-05).
//
// Harbor resolves a project member GROUP by name only in OIDC mode; in db_auth
// it answers 404 "<group> not found: not supported". Harbor is switched to OIDC
// by its package's harbor-oidc-config Sync hook, which waits for Keycloak, so on
// a fresh platform the Organisation setup Job reaches Harbor first. The group
// step used to come BEFORE the Secret was written: the Job failed 18 times (of a
// backoffLimit of 20), tenant-adhar-delivery did not exist for 75 minutes, and
// the organisation's dapr-state server sat in CreateContainerConfigError.
func TestTheOrganisationWritesItsCredentialsBeforeWaitingForHarborOIDC(t *testing.T) {
	_, job := organisationSetupJob(t, renderOrganisation(t, nil))
	script := strings.Join(toStrings(firstContainer(t, job)["args"]), "\n")

	secret := strings.Index(script, `kubectl -n adhar-system create secret generic "$SECRET"`)
	members := strings.Index(script, `"$HARBOR/projects/$ORG/members"`)
	if secret < 0 || members < 0 {
		t.Fatalf("the setup script has no Secret write (%d) or no Harbor member step (%d)", secret, members)
	}
	if strings.Count(script, `/projects/$ORG/members`) != 1 {
		t.Error("the Harbor member step appears more than once")
	}
	if members < secret {
		t.Error("the org groups are added to the Harbor project before tenant-<org>-delivery is written; Harbor refuses group members until its OIDC hook runs, and every consumer of the Secret waits on that")
	}
	// Between the Secret and the members: a bounded wait for Harbor's OIDC mode.
	wait := script[secret:members]
	if !strings.Contains(wait, `"$HARBOR/systeminfo"`) || !regexp.MustCompile(`\.auth_mode[^\n]*\)" = oidc_auth`).MatchString(wait) {
		t.Error("the setup Job does not wait for Harbor auth_mode=oidc_auth before adding the org groups; in db_auth Harbor answers 404 'not supported' and the attempt is spent")
	}
	if !regexp.MustCompile(`until [^\n]*= oidc_auth \]; do`).MatchString(wait) || !strings.Contains(wait, "sleep 10") {
		t.Error("the OIDC wait is not a polling loop; one check per attempt burns the Job's backoffLimit in minutes")
	}
	if !regexp.MustCompile(`if \[ "\$i" -ge \d+ \]; then[^\n]*\n[^\n]*\n\s*exit 1`).MatchString(wait) {
		t.Error("the OIDC wait has no bound that fails the attempt; an unbounded wait hides a Harbor that never switches")
	}
}
