package adharplatform

import (
	"strings"
	"testing"
)

// Onboarding (2026-12-02): the Console creates Organisation -> default Team ->
// default Project and WAITS on their conditions, so each must reach Ready once
// and stay there, and say in words where it stands while it does not.

func renderTeamWith(t *testing.T, params map[string]any, observed map[string]any) ([]map[string]any, error) {
	t.Helper()
	req := tenancyRequest("Team", params["name"].(string), params)
	if observed != nil {
		req["observed"].(map[string]any)["resources"] = observed
	}
	return tryRenderGoTemplate(t, req, "compositions", "team", "local.yaml")
}

func teamGiteaObject(t *testing.T, docs []map[string]any) (name string, obj, job map[string]any) {
	t.Helper()
	for _, d := range docs {
		if d["kind"] == "Job" {
			t.Fatal("the Team composes a raw Job: TTL-deleted, recreated and re-run every ten minutes, flapping the Team unready")
		}
		if d["kind"] == "Object" {
			if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m["kind"] == "Job" && strings.Contains(toString(dig(m, "metadata", "name")), "-gitea-") {
				n, _ := dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name").(string)
				return n, d, m
			}
		}
	}
	t.Fatal("the Team composes no Gitea-team Job")
	return "", nil, nil
}

func condition(docs []map[string]any, typ string) map[string]any {
	for _, d := range docs {
		if d["kind"] == "ClaimConditions" {
			for _, c := range toSlice(d["conditions"]) {
				if m, ok := c.(map[string]any); ok && m["type"] == typ {
					return m
				}
			}
		}
	}
	return nil
}

func TestTheTeamsGiteaTeamRunsOnceAndReportsHonestly(t *testing.T) {
	params := map[string]any{"name": "payments", "organisation": "acme"}
	docs, err := renderTeamWith(t, params, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, obj, job := teamGiteaObject(t, docs)
	if _, ok := dig(job, "spec", "ttlSecondsAfterFinished").(float64); ok || dig(job, "spec", "ttlSecondsAfterFinished") != nil {
		t.Error("the Gitea-team Job is TTL-deleted; the provider recreates it and the Team flaps unready")
	}
	if !strings.HasPrefix(res, "gitea-team-") || len(res) <= len("gitea-team-") {
		t.Errorf("composition resource %q is not named by a hash of the declaration", res)
	}
	if dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "False" {
		t.Error("the Gitea-team Object is Ready before its Job succeeded")
	}
	if c := condition(docs, "GiteaTeamReady"); c == nil || c["status"] != "False" || c["reason"] != "Creating" {
		t.Errorf("GiteaTeamReady while the Job runs = %v, want False/Creating", c)
	}
	// Failed attempts are said, not hidden.
	failed := map[string]any{res: map[string]any{"resource": map[string]any{"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": map[string]any{"failed": 2}}}}}}}
	docs, _ = renderTeamWith(t, params, failed)
	if c := condition(docs, "GiteaTeamReady"); c == nil || c["reason"] != "Retrying" {
		t.Errorf("GiteaTeamReady after failed attempts = %v, want Retrying", c)
	}
	done := map[string]any{res: map[string]any{"resource": map[string]any{"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": map[string]any{"succeeded": 1}}}}}}}
	docs, _ = renderTeamWith(t, params, done)
	_, obj, _ = teamGiteaObject(t, docs)
	if dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "True" {
		t.Error("the Gitea-team Object is not Ready after its Job succeeded")
	}
	if c := condition(docs, "GiteaTeamReady"); c == nil || c["status"] != "True" {
		t.Errorf("GiteaTeamReady after success = %v, want True", c)
	}
}

// `owners` and `delivery` are Gitea teams every organisation already has, and
// they are not for a people team: one is the org admins, one the delivery bot.
func TestATeamCannotTakeAReservedGiteaTeamName(t *testing.T) {
	for _, n := range []string{"delivery", "owners", "members"} {
		_, err := renderTeamWith(t, map[string]any{"name": n, "organisation": "acme"}, nil)
		requireRefusal(t, "team "+n, err, `"`+n+`"`, "reserved")
	}
	if _, err := renderTeamWith(t, map[string]any{"name": "deliveryops", "organisation": "acme"}, nil); err != nil {
		t.Errorf("a team merely starting with a reserved word is refused: %v", err)
	}
}

func TestAnOrganisationSaysWhereItsSetupStands(t *testing.T) {
	docs := renderOrganisationWith(t, "acme", nil)
	c := condition(docs, "CredentialsReady")
	if c == nil || c["status"] != "False" || c["reason"] != "Provisioning" {
		t.Fatalf("CredentialsReady before the setup Job ran = %v, want False/Provisioning", c)
	}
	obj, _ := organisationSetupJob(t, docs)
	res := toString(dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name"))
	observed := func(status map[string]any) map[string]any {
		return map[string]any{res: map[string]any{"resource": map[string]any{"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": status}}}}}}
	}
	docs = renderOrganisation(t, observed(map[string]any{"failed": 3}))
	if c := condition(docs, "CredentialsReady"); c == nil || c["reason"] != "Retrying" || !strings.Contains(toString(c["message"]), "3 time") {
		t.Errorf("CredentialsReady after three failed runs = %v, want Retrying with the count", c)
	}
	docs = renderOrganisation(t, observed(map[string]any{"succeeded": 1}))
	if c := condition(docs, "CredentialsReady"); c == nil || c["status"] != "True" {
		t.Errorf("CredentialsReady after the setup succeeded = %v, want True", c)
	}
}

// A tenant's home namespace admits only itself and the platform plane, like
// every environment namespace; the platform's own `adhar` is left as it was.
func TestATenantHomeNamespaceIsNotOpenToOtherTenants(t *testing.T) {
	np := composedManifest(renderOrganisationWith(t, "acme", nil), "NetworkPolicy", "acme-default-deny")
	if np == nil {
		t.Fatal("organisation acme composes no default-deny NetworkPolicy for its home namespace")
	}
	if dig(np, "metadata", "namespace") != "acme" {
		t.Errorf("the NetworkPolicy is in %v, want the home namespace acme", dig(np, "metadata", "namespace"))
	}
	var from []string
	for _, r := range toSlice(dig(np, "spec", "ingress")) {
		for _, f := range toSlice(dig(r.(map[string]any), "from")) {
			from = append(from, toString(dig(f.(map[string]any), "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name")))
		}
	}
	if strings.Join(from, ",") != "acme,adhar-system" {
		t.Errorf("the home namespace admits %v; only itself and adhar-system", from)
	}
	if composedManifest(renderOrganisationWith(t, "adhar", map[string][]map[string]any{"homeNamespace": {nsObj("adhar", nil)}}), "NetworkPolicy", "adhar-default-deny") != nil {
		t.Error("the platform organisation's home namespace gained a NetworkPolicy; it must render as before")
	}
}

// A NEW Organisation that takes a deleted one's slug must not inherit its Gitea
// organisation, Harbor project, object-store user or vhost: the setup Job stops
// when the credential Secret was made for another Organisation (by uid), before
// it adopts anything, and stamps its own uid when it writes the Secret.
func TestANewOrganisationNeverInheritsADeletedOnesData(t *testing.T) {
	req := tenancyRequest("Organisation", "acme", map[string]any{"name": "acme"})
	req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["uid"] = "uid-123"
	docs, err := tryRenderGoTemplate(t, req, "compositions", "organisation", "local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, job := organisationSetupJob(t, docs)
	var script string
	env := map[string]string{}
	for _, c := range toSlice(dig(job, "spec", "template", "spec", "containers")) {
		cm := c.(map[string]any)
		for _, a := range toSlice(cm["args"]) {
			script += toString(a)
		}
		for _, e := range toSlice(cm["env"]) {
			em := e.(map[string]any)
			env[toString(em["name"])] = toString(em["value"])
		}
	}
	if env["ORG_UID"] != "uid-123" {
		t.Errorf("ORG_UID = %q, want the Organisation's own uid", env["ORG_UID"])
	}
	guard := strings.Index(script, `[ "$OWNER_UID" != "$ORG_UID" ]`)
	firstAdopt := strings.Index(script, `gadmin "$API/orgs/$ORG"`)
	if guard < 0 || firstAdopt < 0 || guard > firstAdopt || !strings.Contains(script[guard:firstAdopt], "exit 1") {
		t.Error("the setup Job does not refuse a slug whose credential Secret belongs to another Organisation before it adopts the Gitea organisation")
	}
	if !strings.Contains(script, `.metadata.annotations = {"adhar.io/organisation-uid": $u}`) {
		t.Error("the credential Secret is not stamped with the Organisation's uid")
	}
	// The members team: org-<org> maps onto it, and it holds no repositories.
	members := ""
	if i := strings.Index(script, `{"name":"members"`); i >= 0 {
		members = script[i : i+strings.Index(script[i:], "}'")]
	}
	if members == "" || !strings.Contains(members, `"includes_all_repositories":false`) {
		t.Error("the setup Job does not create the organisation's `members` team without repositories")
	}
}

// What the Console's onboarding sends (2026-12-02): the default Project named
// after the organisation (so it lives in the organisation's home namespace), its
// default team `core`, and environments given only as {name, tier, autoPromote}.
// It must be accepted, resolve its tenancy, and claim no namespace it does not own.
func TestTheConsolesDefaultProjectIsAccepted(t *testing.T) {
	org := map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Organisation",
		"metadata": map[string]any{"name": "acme", "namespace": "adhar-system"},
		"spec":     map[string]any{"parameters": map[string]any{"name": "acme"}}}
	team := map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Team",
		"metadata": map[string]any{"name": "acme-core", "namespace": "adhar-system"},
		"spec":     map[string]any{"parameters": map[string]any{"name": "core", "organisation": "acme"}}}
	params := map[string]any{"name": "acme", "organisation": "acme", "team": "core", "environments": []any{
		map[string]any{"name": "dev", "tier": "dev", "autoPromote": true},
		map[string]any{"name": "test", "tier": "test", "autoPromote": true},
		map[string]any{"name": "prod", "tier": "prod", "autoPromote": false},
	}}
	docs, err := renderProjectWith(t, "adhar-system", params, map[string][]map[string]any{
		"projectNamespace": {nsObj("adhar-system", nil)},
		"organisations":    {org},
		"teams":            {team},
	})
	if err != nil {
		t.Fatalf("the Console's default project is refused: %v", err)
	}
	if c := condition(docs, "TenancyReady"); c == nil || c["status"] != "True" {
		t.Errorf("TenancyReady = %v; organisation acme and its team core both exist", c)
	}
	for _, env := range []string{"acme-dev", "acme-test", "acme-prod"} {
		found := false
		for _, d := range docs {
			if d["kind"] == "Environment" && toString(dig(d, "spec", "parameters", "name")) == env {
				found = true
			}
		}
		if !found {
			t.Errorf("no Environment for namespace %s", env)
		}
	}
	// The home namespace is the organisation's: the project must not compose it.
	if composedManifest(docs, "Namespace", "acme") != nil {
		t.Error("the default project composes the organisation's home namespace; two owners of one namespace")
	}
}
