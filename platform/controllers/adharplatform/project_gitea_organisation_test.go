package adharplatform

import (
	"strings"
	"testing"
)

// A Project created from 2026-12-31 gets a Gitea organisation of its own name,
// holding its repository and its applications' repositories, while everything
// built and deployed stays the tenancy organisation's. A project that already
// has a repository keeps it where it is: the owner is read back from the XR's
// status, so nothing an existing project has is moved.

func renderProjectGitea(t *testing.T, name, org string, status map[string]any, extras map[string][]map[string]any) []map[string]any {
	t.Helper()
	req := tenancyRequest("Project", name, map[string]any{"name": name, "organisation": org, "team": "web"})
	if status != nil {
		req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["status"] = status
	}
	if extras == nil {
		extras = map[string][]map[string]any{}
	}
	if _, ok := extras["applications"]; !ok {
		extras["applications"] = nil
	}
	docs, err := tryRenderGoTemplate(t, withExtras(req, extras), "compositions", "project", "local.yaml")
	if err != nil {
		t.Fatalf("Project %s/%s does not render: %v", org, name, err)
	}
	return docs
}

var withTriggers = map[string][]map[string]any{
	"tektonTriggersCRD": {{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "triggers.triggers.tekton.dev"}}},
}

func projectStatus(docs []map[string]any) map[string]any {
	for _, d := range docs {
		if d["kind"] == "Project" {
			if s, ok := d["status"].(map[string]any); ok {
				return s
			}
		}
	}
	return nil
}

func jobsNamed(docs []map[string]any, prefix string) []map[string]any {
	var out []map[string]any
	for _, j := range manifestsOfKind(docs, "Job") {
		if strings.HasPrefix(toString(dig(j, "metadata", "name")), prefix) {
			out = append(out, j)
		}
	}
	return out
}

func jobEnv(j map[string]any) map[string]string {
	env := map[string]string{}
	for _, c := range toSlice(dig(j, "spec", "template", "spec", "containers")) {
		for _, e := range toSlice(dig(c.(map[string]any), "env")) {
			m := e.(map[string]any)
			if v, ok := m["value"].(string); ok {
				env[toString(m["name"])] = v
			}
		}
	}
	return env
}

func TestANewProjectGetsAGiteaOrganisationOfItsOwnName(t *testing.T) {
	docs := renderProjectGitea(t, "shop", "acme", nil, withTriggers)

	jobs := jobsNamed(docs, "project-gitea-shop-")
	if len(jobs) != 1 {
		t.Fatalf("a new Project composes %d Gitea organisation Job(s); want 1", len(jobs))
	}
	env := jobEnv(jobs[0])
	for k, want := range map[string]string{"OWNER": "shop", "ORG": "acme", "PROJECT": "shop", "TEAM": "web", "BOT": "delivery-acme", "REPO_ON": "true", "CI_ON": "true",
		"GITEA_DESCRIPTION": "Adhar project shop of organisation acme"} {
		if env[k] != want {
			t.Errorf("Gitea organisation Job %s=%q; want %q", k, env[k], want)
		}
	}
	if !strings.Contains(env["ORG_PAYLOAD"], `"username":"shop"`) || !strings.Contains(env["ORG_PAYLOAD"], `"visibility":"private"`) {
		t.Errorf("the Gitea organisation is not created as private `shop`: %s", env["ORG_PAYLOAD"])
	}
	if !strings.Contains(env["TEAM_PAYLOAD"], `"includes_all_repositories":true`) || strings.Contains(env["TEAM_PAYLOAD"], `"units"`) {
		t.Errorf("the project team must hold every repository and carry units_map only (Gitea 28): %s", env["TEAM_PAYLOAD"])
	}
	if len(jobsNamed(docs, "project-repo-")) != 0 {
		t.Error("a new Project still composes the old <organisation>/<project> repository Job")
	}

	st := projectStatus(docs)
	if st["giteaOrganisation"] != "shop" {
		t.Errorf("status.giteaOrganisation = %v; want shop", st["giteaOrganisation"])
	}
	if !strings.HasSuffix(toString(st["repository"]), "/shop/shop.git") {
		t.Errorf("status.repository = %v; want …/shop/shop.git", st["repository"])
	}
	if st["organisation"] != "acme" {
		t.Errorf("status.organisation = %v; the tenancy organisation must stay acme", st["organisation"])
	}

	ap := composedManifest(docs, "AppProject", "shop")
	if ap == nil {
		t.Fatal("no AppProject")
	}
	var repos []string
	for _, r := range toSlice(dig(ap, "spec", "sourceRepos")) {
		repos = append(repos, toString(r))
	}
	joined := strings.Join(repos, " ")
	if !strings.Contains(joined, "/shop/*") || !strings.Contains(joined, "/acme/*") {
		t.Errorf("the AppProject must allow the project's Gitea organisation and the organisation's: %v", repos)
	}

	es := composedManifest(docs, "ExternalSecret", "kargo-git")
	if re := toString(dig(es, "spec", "target", "template", "data", "repoURL")); !strings.Contains(re, "/(acme|shop)/") {
		t.Errorf("Kargo's git credential covers %q; it must also cover the project's Gitea organisation", re)
	}

	tr := composedManifest(docs, "Trigger", "app-push-project-shop")
	if tr == nil {
		t.Fatal("no app-ci Trigger for the project's Gitea organisation: its pushes would build nothing")
	}
	filter := ""
	for _, ic := range toSlice(dig(tr, "spec", "interceptors")) {
		for _, p := range toSlice(dig(ic.(map[string]any), "params")) {
			filter += toString(p.(map[string]any)["value"])
		}
	}
	if !strings.Contains(filter, "body.repository.owner.login == 'shop'") {
		t.Errorf("the Trigger must take only pushes owned by shop: %s", filter)
	}
	bindings := map[string]string{}
	for _, b := range toSlice(dig(tr, "spec", "bindings")) {
		m := b.(map[string]any)
		if n, ok := m["name"].(string); ok {
			bindings[n] = toString(m["value"])
		}
	}
	if bindings["organisation"] != "acme" || bindings["repo-owner"] != "shop" {
		t.Errorf("Trigger bindings %v; organisation must be acme (from the platform's object) and repo-owner shop", bindings)
	}
	if ref := dig(tr, "spec", "template", "ref"); ref != "run-app-ci-tenant" {
		t.Errorf("a tenant project's pushes build with %v; want run-app-ci-tenant", ref)
	}
	if l := dig(tr, "metadata", "labels", "adhar.io/repo-owner"); l != "shop" {
		t.Errorf("the Trigger's adhar.io/repo-owner label is %v; app-ci-catchup reads the Gitea owner from it", l)
	}
}

func TestAnExistingProjectKeepsItsRepositoryWhereItIs(t *testing.T) {
	for what, status := range map[string]map[string]any{
		"repository recorded": {"repository": "http://gitea-http.adhar-system.svc.cluster.local:3000/acme/shop.git"},
		"owner recorded":      {"giteaOrganisation": "acme", "repository": "http://gitea-http.adhar-system.svc.cluster.local:3000/acme/shop.git"},
	} {
		docs := renderProjectGitea(t, "shop", "acme", status, withTriggers)
		if n := len(jobsNamed(docs, "project-gitea-")); n != 0 {
			t.Errorf("%s: an existing project composes %d Gitea organisation Job(s); it must keep its repository", what, n)
		}
		if n := len(jobsNamed(docs, "project-repo-shop-")); n != 1 {
			t.Errorf("%s: the existing repository Job is gone (%d)", what, n)
		}
		if st := projectStatus(docs); st["giteaOrganisation"] != "acme" || !strings.HasSuffix(toString(st["repository"]), "/acme/shop.git") {
			t.Errorf("%s: status %v moved the project", what, st)
		}
		if composedManifest(docs, "Trigger", "app-push-project-shop") != nil {
			t.Errorf("%s: an existing project needs no Trigger of its own (its organisation's builds it)", what)
		}
	}
	// Recorded owner wins over the repository URL.
	docs := renderProjectGitea(t, "shop", "acme", map[string]any{"giteaOrganisation": "shop", "repository": "http://x/acme/shop.git"}, nil)
	if projectStatus(docs)["giteaOrganisation"] != "shop" {
		t.Error("status.giteaOrganisation is not sticky")
	}
}

func TestProjectsThatCannotOwnAGiteaOrganisationKeepTheOrganisations(t *testing.T) {
	for _, c := range []struct{ name, org string }{
		{"adhar", "adhar"}, // named after its own organisation
		{"api", "acme"},    // a name Gitea reserves for its routes
		{"explore", "acme"},
	} {
		docs := renderProjectGitea(t, c.name, c.org, nil, withTriggers)
		if st := projectStatus(docs); st["giteaOrganisation"] != c.org {
			t.Errorf("Project %s/%s: giteaOrganisation %v; want %s", c.org, c.name, st["giteaOrganisation"], c.org)
		}
		if n := len(jobsNamed(docs, "project-gitea-")); n != 0 {
			t.Errorf("Project %s/%s composes a Gitea organisation Job", c.org, c.name)
		}
	}
}

func TestAPlatformProjectsGiteaOrganisationBuildsWithThePlatformTemplate(t *testing.T) {
	docs := renderProjectGitea(t, "billing", "adhar", nil, withTriggers)
	tr := composedManifest(docs, "Trigger", "app-push-project-billing")
	if tr == nil {
		t.Fatal("no Trigger for the platform project's Gitea organisation")
	}
	if ref := dig(tr, "spec", "template", "ref"); ref != "run-app-ci" {
		t.Errorf("template %v; the platform organisation's projects build with run-app-ci", ref)
	}
	for _, b := range toSlice(dig(tr, "spec", "bindings")) {
		if b.(map[string]any)["name"] == "organisation" {
			t.Error("run-app-ci takes no organisation parameter")
		}
	}
	// Without Tekton Triggers there is no webhook and no Trigger.
	docs = renderProjectGitea(t, "billing", "adhar", nil, nil)
	if composedManifest(docs, "Trigger", "app-push-project-billing") != nil {
		t.Error("a Trigger is composed where Tekton Triggers is not installed")
	}
	if env := jobEnv(jobsNamed(docs, "project-gitea-billing-")[0]); env["CI_ON"] != "false" {
		t.Errorf("CI_ON=%q without Tekton Triggers", env["CI_ON"])
	}
}

func projectObj(name, org, giteaOwner string) map[string]any {
	return map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Project",
		"metadata": map[string]any{"name": name, "namespace": "adhar-system"},
		"spec":     map[string]any{"parameters": map[string]any{"name": name, "organisation": org}},
		"status":   map[string]any{"organisation": org, "giteaOrganisation": giteaOwner}}
}

// An Application whose source is in its project's Gitea organisation composes a
// Repository naming that organisation. It is created there, while everything
// else stays the tenancy organisation's; another organisation cannot reach a
// project's Gitea organisation that way.
func TestARepositoryInAProjectsGiteaOrganisation(t *testing.T) {
	extras := map[string][]map[string]any{
		"tenantNamespace": {nsObj("shop-dev", orgLabel("acme"))},
		"giteaProject":    {projectObj("shop", "acme", "shop")},
	}
	docs, err := tryRenderGoTemplate(t, withExtras(hxReq("Repository", "storefront", "shop-dev", map[string]any{"organisation": "shop", "name": "storefront"}), extras), hxComposition("Repository")...)
	if err != nil {
		t.Fatalf("a Repository in its project's Gitea organisation is refused: %v", err)
	}
	env := envOf(hxJobContainer(t, docs))
	if env["ORG"] != "shop" || env["ORG_IS_PROJECT"] != "true" {
		t.Errorf("ORG=%q ORG_IS_PROJECT=%q; want the project's Gitea organisation shop, waited for, never created", env["ORG"], env["ORG_IS_PROJECT"])
	}
	if env["HARBOR_PROJECT"] != "acme" {
		t.Errorf("the image goes to Harbor project %q; it must stay the organisation's acme", env["HARBOR_PROJECT"])
	}
	es := composedManifestAny(docs, "ExternalSecret")
	for _, e := range es {
		if s := toString(dig(e, "spec", "secretStoreRef", "name")); s != "tenant-acme" {
			t.Errorf("ExternalSecret reads through %q; it must be the organisation's tenant-acme", s)
		}
	}

	// globex's namespace naming acme's project organisation is refused.
	extras["tenantNamespace"] = []map[string]any{nsObj("web-dev", orgLabel("globex"))}
	_, err = tryRenderGoTemplate(t, withExtras(hxReq("Repository", "storefront", "web-dev", map[string]any{"organisation": "shop"}), extras), hxComposition("Repository")...)
	requireRefusal(t, "globex naming acme's project organisation", err, "acme")

	// A name that is no project's own organisation is judged as before.
	extras = map[string][]map[string]any{
		"tenantNamespace": {nsObj("shop-dev", orgLabel("acme"))},
		"giteaProject":    {projectObj("shop", "acme", "acme")},
	}
	_, err = tryRenderGoTemplate(t, withExtras(hxReq("Repository", "storefront", "shop-dev", map[string]any{"organisation": "shop"}), extras), hxComposition("Repository")...)
	requireRefusal(t, "a project without a Gitea organisation of its own", err, `"shop"`)
}

func composedManifestAny(docs []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, d := range docs {
		if d["kind"] == kind {
			out = append(out, d)
		}
		if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && m["kind"] == kind {
			out = append(out, m)
		}
	}
	return out
}
