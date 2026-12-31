package adharplatform

// A project's automation home and its game-day identity (docs/design/0026
// §4.5, §5.6, §8.5; W3-1 and G1-2). The Project composition composes, only
// where Argo Workflows runs:
//
//   - the Argo CD Application `<project>-automation`, which applies
//     automation/**.yaml of the project's repository to the HOME namespace
//     under the project's AppProject (merge is deploy);
//   - the `adhar-gameday` ServiceAccount in the home namespace, bound to the
//     executor role and a Role over its own Workflows and Leases, given `view`,
//     Leases and Jobs in every NON-prod environment namespace and nothing in
//     prod, and bound to the litmus package's Role adhar-gameday-engines in
//     adhar-system;
//
// and the repository Job seeds automation/README.md once, so the Application
// never compares against a path that does not exist.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

func automationProjectRequest(argo bool, params map[string]any) map[string]any {
	p := map[string]any{"organisation": "acme", "team": "payments"}
	for k, v := range params {
		p[k] = v
	}
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Project",
		"metadata": map[string]any{"name": "shop", "namespace": "team-payments"},
		"spec":     map[string]any{"parameters": p},
	}}}}
	if argo {
		req["extraResources"] = argoWorkflowsCRDPresent()
	}
	return req
}

// repoJob returns the project's repository Job, composed through an Object
// (project_repo_job_test.go says why).
func repoJob(docs []map[string]any) map[string]any {
	for _, d := range docs {
		m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any)
		if d["kind"] == "Object" && m != nil && m["kind"] == "Job" && (strings.HasPrefix(fmt.Sprint(dig(m, "metadata", "name")), "project-repo-shop-") || strings.HasPrefix(fmt.Sprint(dig(m, "metadata", "name")), "project-gitea-shop-")) {
			return m
		}
	}
	return nil
}

func TestTheProjectComposesItsAutomationHome(t *testing.T) {
	without := renderGoTemplate(t, automationProjectRequest(false, nil), "compositions", "project", "local.yaml")
	if app := composedManifest(without, "Application", "shop-automation"); app != nil {
		t.Error("a project on a cluster without Argo Workflows composes shop-automation; WorkflowTemplate is a kind only the engine defines, so that Application could never sync")
	}

	with := renderGoTemplate(t, automationProjectRequest(true, nil), "compositions", "project", "local.yaml")
	app := composedManifest(with, "Application", "shop-automation")
	if app == nil {
		t.Fatal("a project where Argo Workflows runs composes no Argo CD Application shop-automation (§4.5): published project templates would never reach the cluster")
	}
	want := map[string]any{
		"project":              "shop",
		"repoURL":              "http://gitea-http.adhar-system.svc.cluster.local:3000/shop/shop.git", // a new project's own Gitea organisation
		"targetRevision":       "main",
		"path":                 "automation",
		"recurse":              true,
		"include":              "*.yaml",
		"destinationNamespace": "shop",
		"destinationServer":    "https://kubernetes.default.svc",
		"namespace":            "adhar-system",
	}
	got := map[string]any{
		"project":              dig(app, "spec", "project"),
		"repoURL":              dig(app, "spec", "source", "repoURL"),
		"targetRevision":       dig(app, "spec", "source", "targetRevision"),
		"path":                 dig(app, "spec", "source", "path"),
		"recurse":              dig(app, "spec", "source", "directory", "recurse"),
		"include":              dig(app, "spec", "source", "directory", "include"),
		"destinationNamespace": dig(app, "spec", "destination", "namespace"),
		"destinationServer":    dig(app, "spec", "destination", "server"),
		"namespace":            dig(app, "metadata", "namespace"),
	}
	for k, w := range want {
		if fmt.Sprint(got[k]) != fmt.Sprint(w) {
			t.Errorf("shop-automation %s = %v; want %v", k, got[k], w)
		}
	}
	if dig(app, "spec", "syncPolicy", "automated", "prune") != true || dig(app, "spec", "syncPolicy", "automated", "selfHeal") != true {
		t.Errorf("shop-automation syncPolicy = %v; merge is deploy, so it must be automated with prune and selfHeal", dig(app, "spec", "syncPolicy"))
	}
	// The destination must be one the project's AppProject admits.
	ap := composedManifest(with, "AppProject", "shop")
	admitted := false
	for _, d := range asSlice(dig(ap, "spec", "destinations")) {
		if dm, _ := d.(map[string]any); dm["namespace"] == "shop" {
			admitted = true
		}
	}
	if !admitted {
		t.Error("AppProject shop does not admit the home namespace shop; the automation Application would be refused")
	}

	// An existing project's repository stays in the organisation's Gitea organisation.
	legacy := renderGoTemplate(t, withLegacyRepository(automationProjectRequest(true, nil)), "compositions", "project", "local.yaml")
	if got := dig(composedManifest(legacy, "Application", "shop-automation"), "spec", "source", "repoURL"); got != "http://gitea-http.adhar-system.svc.cluster.local:3000/acme/shop.git" {
		t.Errorf("an existing project's shop-automation reads %v; its repository is acme/shop and was never moved", got)
	}

	// No repository, no automation home.
	norepo := renderGoTemplate(t, automationProjectRequest(true, map[string]any{"createRepository": false}), "compositions", "project", "local.yaml")
	if composedManifest(norepo, "Application", "shop-automation") != nil {
		t.Error("createRepository: false still composes shop-automation, pointing at a repository nobody created")
	}
}

func TestTheRepositoryJobSeedsTheAutomationHomeOnce(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		repositoryJobSeedsTheAutomationHomeOnce(t, automationProjectRequest(true, nil), `"$API/orgs/$OWNER/repos"`)
	})
	t.Run("existing", func(t *testing.T) {
		repositoryJobSeedsTheAutomationHomeOnce(t, withLegacyRepository(automationProjectRequest(true, nil)), "/orgs/acme/repos")
	})
}

func repositoryJobSeedsTheAutomationHomeOnce(t *testing.T, req map[string]any, createsRepo string) {
	docs := renderGoTemplate(t, req, "compositions", "project", "local.yaml")
	job := repoJob(docs)
	if job == nil {
		t.Fatal("no project-repo-shop Job rendered")
	}
	c, _ := asSlice(dig(job, "spec", "template", "spec", "containers"))[0].(map[string]any)
	script := fmt.Sprint(asSlice(c["args"])[0])
	var payload string
	for _, e := range asSlice(c["env"]) {
		em, _ := e.(map[string]any)
		if em["name"] == "SEED_PAYLOAD" {
			payload = fmt.Sprint(em["value"])
		}
	}
	if payload == "" {
		t.Fatal("the repository Job carries no SEED_PAYLOAD: automation/README.md is never written and shop-automation compares against a missing path")
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		t.Fatalf("SEED_PAYLOAD is not JSON: %v", err)
	}
	if p["branch"] != "main" {
		t.Errorf("the seed commits to %v; the Application tracks main", p["branch"])
	}
	// The project's repository is no application: app-ci builds every push to main of the organisation
	// unless the message says [skip ci], and a build of documents fails detection.
	if !strings.Contains(fmt.Sprint(p["message"]), "[skip ci]") {
		t.Errorf("the seed commit %q starts an app-ci build of the project's repository, which fails", p["message"])
	}
	readme, err := base64.StdEncoding.DecodeString(fmt.Sprint(p["content"]))
	if err != nil {
		t.Fatalf("seed content is not base64: %v", err)
	}
	for _, s := range []string{"automation/workflows/", "automation/gamedays/", "shop-automation", "adhar-workflow"} {
		if !strings.Contains(string(readme), s) {
			t.Errorf("the seeded README does not mention %q", s)
		}
	}
	// Seeded ONCE: only when automation/ is absent, and the seed path is the README.
	for _, s := range []string{
		`/contents/automation?ref=main`,
		`200) echo "automation/ already present"; exit 0`,
		`/contents/automation/README.md" -d "$SEED_PAYLOAD"`,
	} {
		if !strings.Contains(script, s) {
			t.Errorf("the repository Job script lacks %q; the seed must run only while automation/ is absent and must never overwrite a team's file", s)
		}
	}
	if !strings.Contains(script, createsRepo) {
		t.Fatalf("the repository Job never creates the repository (%s)", createsRepo)
	}
	if strings.Index(script, "/contents/automation?ref=main") < strings.Index(script, createsRepo) {
		t.Error("the seed runs before the repository exists")
	}
	if strings.Contains(script, `case "$rcode" in 201|409) echo "repository acme/shop ready"; exit 0`) {
		t.Error("the repository step exits 0 on success, so the automation home is never seeded")
	}
}

// gamedayGrants returns, per namespace, the roles bound to adhar-gameday of
// project shop and the rules of every Role it is bound to that the render
// itself composes.
func gamedayGrants(t *testing.T, docs []map[string]any) (map[string][]string, map[string][]any) {
	t.Helper()
	roles := map[string][]any{}
	for _, r := range manifestsOfKind(docs, "Role") {
		roles[fmt.Sprintf("%v/%v", dig(r, "metadata", "namespace"), dig(r, "metadata", "name"))] = asSlice(r["rules"])
	}
	bound := map[string][]string{}
	for _, rb := range manifestsOfKind(docs, "RoleBinding") {
		for _, s := range asSlice(rb["subjects"]) {
			sm, _ := s.(map[string]any)
			if sm["kind"] != "ServiceAccount" || sm["name"] != "adhar-gameday" {
				continue
			}
			if sm["namespace"] != "shop" {
				t.Errorf("RoleBinding %v binds adhar-gameday of namespace %v; the identity lives in the home namespace shop", dig(rb, "metadata", "name"), sm["namespace"])
			}
			ns := fmt.Sprint(dig(rb, "metadata", "namespace"))
			bound[ns] = append(bound[ns], fmt.Sprintf("%v/%v", dig(rb, "roleRef", "kind"), dig(rb, "roleRef", "name")))
		}
	}
	for ns := range bound {
		sort.Strings(bound[ns])
	}
	return bound, roles
}

func TestEveryProjectHasAGameDayIdentityScopedToItsNonProdEnvironments(t *testing.T) {
	without := renderGoTemplate(t, automationProjectRequest(false, nil), "compositions", "project", "local.yaml")
	if b, _ := gamedayGrants(t, without); len(b) > 0 {
		t.Errorf("without Argo Workflows the project binds adhar-gameday anyway: %v", b)
	}
	with := renderGoTemplate(t, automationProjectRequest(true, nil), "compositions", "project", "local.yaml")
	sa := false
	for _, m := range manifestsOfKind(with, "ServiceAccount") {
		if dig(m, "metadata", "name") == "adhar-gameday" && dig(m, "metadata", "namespace") == "shop" {
			sa = true
		}
	}
	if !sa {
		t.Fatal("no ServiceAccount shop/adhar-gameday; game-day step pods have no identity to run as")
	}
	bound, roles := gamedayGrants(t, with)
	want := map[string][]string{
		"shop":         {"ClusterRole/adhar-workflow-executor", "Role/adhar-gameday"},
		"shop-dev":     {"ClusterRole/view", "Role/adhar-gameday-target"},
		"shop-test":    {"ClusterRole/view", "Role/adhar-gameday-target"},
		"adhar-system": {"Role/adhar-gameday-engines"},
	}
	if fmt.Sprint(bound) != fmt.Sprint(want) {
		t.Errorf("adhar-gameday is bound to\n  %v\nwant exactly\n  %v\n(prod gets nothing: production game days are the platform's, D-14)", bound, want)
	}
	// What the composed Roles grant: nothing beyond §8.5.
	allowed := map[string]map[string]string{
		"shop/adhar-gameday":             {"argoproj.io/workflows": "get,list,watch,patch", "coordination.k8s.io/leases": "create,delete,get,list,update,watch"},
		"shop-dev/adhar-gameday-target":  {"coordination.k8s.io/leases": "create,delete,get,list,update,watch", "batch/jobs": "create,delete,get,list,watch", "/configmaps": "create,get,patch,update"},
		"shop-test/adhar-gameday-target": {"coordination.k8s.io/leases": "create,delete,get,list,update,watch", "batch/jobs": "create,delete,get,list,watch", "/configmaps": "create,get,patch,update"},
	}
	for key, rules := range allowed {
		got, ok := roles[key]
		if !ok {
			t.Errorf("Role %s is not composed", key)
			continue
		}
		have := map[string]string{}
		for _, r := range got {
			rm, _ := r.(map[string]any)
			for _, g := range asSlice(rm["apiGroups"]) {
				for _, res := range asSlice(rm["resources"]) {
					var verbs []string
					for _, v := range asSlice(rm["verbs"]) {
						verbs = append(verbs, fmt.Sprint(v))
					}
					sort.Strings(verbs)
					have[fmt.Sprintf("%v/%v", g, res)] = strings.Join(verbs, ",")
				}
			}
		}
		for gr, v := range rules {
			if gr == "argoproj.io/workflows" {
				vs := strings.Split(v, ",")
				sort.Strings(vs)
				v = strings.Join(vs, ",")
			}
			if have[gr] != v {
				t.Errorf("Role %s grants %s %q; want %q", key, gr, have[gr], v)
			}
		}
		if len(have) != len(rules) {
			t.Errorf("Role %s grants %v; want exactly %v", key, have, rules)
		}
	}
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
