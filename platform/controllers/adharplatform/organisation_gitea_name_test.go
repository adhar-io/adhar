package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Users and organisations share ONE name space in Gitea, and a person's Gitea
// username is their email's local part. An Organisation whose slug a Gitea
// ACCOUNT already holds got 404 from GET /orgs/<slug> and 422 from POST /orgs,
// and the setup Job took 422 as "exists" — then failed a step later on a teams
// call with an unrelated-looking 404. It must stop at the org step and say why,
// while still accepting the race where another run created the org in between.

func organisationGiteaOrgStep(t *testing.T) string {
	t.Helper()
	req := tenancyRequest("Organisation", "acme", map[string]any{"name": "acme"})
	docs, err := tryRenderGoTemplate(t, req, "compositions", "organisation", "local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, job := organisationSetupJob(t, docs)
	var script string
	for _, c := range toSlice(dig(job, "spec", "template", "spec", "containers")) {
		for _, a := range toSlice(c.(map[string]any)["args"]) {
			script += toString(a)
		}
	}
	start := strings.Index(script, "# ── Gitea: the organisation (only if absent) ──")
	end := strings.Index(script, "# ── the delivery team")
	if start < 0 || end < start {
		t.Fatal("the setup Job has no Gitea organisation step")
	}
	return script[start:end]
}

// runGiteaOrgStep answers GET /orgs/acme from getCodes in order and POST /orgs
// with postCode; it returns the output and whether the step got through.
func runGiteaOrgStep(t *testing.T, getCodes []string, postCode string) (string, bool) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gets"), []byte(strings.Join(getCodes, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	harness := `set -eu
API=http://gitea/api/v1; ORG=acme; ORG_PAYLOAD='{}'
gadmin() {
  echo "gadmin $*" >> "$DIR/log"; : > "$DIR/out"
  case "$*" in
    *"-X POST"*) echo "` + postCode + `" ;;
    *) head -n1 "$DIR/gets"; sed -i.bak 1d "$DIR/gets" ;;
  esac
}
` + strings.ReplaceAll(organisationGiteaOrgStep(t), "/tmp/out", "$DIR/out") + `
echo STEP-PASSED
`
	cmd := exec.Command(sh, "-c", harness)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, _ := cmd.CombinedOutput()
	return string(out), strings.Contains(string(out), "STEP-PASSED")
}

func TestAnOrganisationIsNeverHandedAGiteaAccountsName(t *testing.T) {
	// A Gitea user called acme: the org lookup is 404 before AND after the refused POST.
	out, passed := runGiteaOrgStep(t, []string{"404", "404"}, "422")
	if passed {
		t.Errorf("the setup Job went on when POST /orgs said 422 and acme is not an organisation:\n%s", out)
	}
	if !strings.Contains(out, "held in Gitea by a user account") {
		t.Errorf("the refusal does not say a Gitea account holds the name:\n%s", out)
	}
}

func TestAnOrganisationCreatedByAnotherRunIsAdopted(t *testing.T) {
	for _, code := range []string{"409", "422"} {
		if out, passed := runGiteaOrgStep(t, []string{"404", "200"}, code); !passed {
			t.Errorf("POST /orgs -> %s, then the org exists: the step must go on (a concurrent run made it)\n%s", code, out)
		}
	}
	if out, passed := runGiteaOrgStep(t, []string{"404"}, "201"); !passed {
		t.Errorf("a created organisation must pass:\n%s", out)
	}
	if out, passed := runGiteaOrgStep(t, []string{"200"}, "500"); !passed {
		t.Errorf("an existing organisation must pass without a POST:\n%s", out)
	}
	if _, passed := runGiteaOrgStep(t, []string{"404"}, "500"); passed {
		t.Error("a failed POST /orgs must stop the step")
	}
}
