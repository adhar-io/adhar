package adharplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ── TenancyReady: a project's organisation and team must exist and agree ──
//
// The Project composition binds ws-team-<org>.<team> and org-<org>-admin by
// convention. A project naming a team its organisation does not have (or an
// organisation that does not exist) composed namespaces bound to groups nobody
// is in, and read Ready. It is now held unready, with a condition naming what
// is missing, until both resolve (2026-12-01).

func orgXR(name, namespace string) map[string]any {
	return map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Organisation",
		"metadata": map[string]any{"name": name, "namespace": namespace}, "spec": map[string]any{"parameters": map[string]any{"name": name}}}
}

func teamXR(metaName, namespace, slug, org string) map[string]any {
	return map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Team",
		"metadata": map[string]any{"name": metaName, "namespace": namespace},
		"spec":     map[string]any{"parameters": map[string]any{"name": slug, "organisation": org}}}
}

func tenancyReady(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, d := range docs {
		if d["kind"] != "ClaimConditions" {
			continue
		}
		for _, c := range toSlice(d["conditions"]) {
			if m := c.(map[string]any); m["type"] == "TenancyReady" {
				return m
			}
		}
	}
	t.Fatal("the Project sets no TenancyReady condition")
	return nil
}

// appProjectHeldUnready reports whether the composed AppProject Object is
// marked not ready, which is what holds the Project's Ready (function-auto-ready
// keeps a readiness the template set).
func appProjectHeldUnready(docs []map[string]any) bool {
	for _, d := range docs {
		if dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name") == "appproject" {
			return dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") == "False"
		}
	}
	return false
}

func TestAProjectIsHeldUnreadyUntilItsOrganisationAndTeamResolve(t *testing.T) {
	acme := orgXR("acme", "adhar-system")
	for _, c := range []struct {
		why             string
		orgs, teams     []map[string]any
		status, reason  string
		messageContains string
	}{
		{"both exist, the team in the organisation", []map[string]any{acme}, []map[string]any{teamXR("acme-web", "adhar-system", "web", "acme")}, "True", "Resolved", ""},
		{"no organisation", nil, []map[string]any{teamXR("acme-web", "adhar-system", "web", "acme")}, "False", "OrganisationNotFound", `"acme"`},
		{"no team", []map[string]any{acme}, nil, "False", "TeamNotFound", `"web"`},
		{"a team of that slug in ANOTHER organisation", []map[string]any{acme}, []map[string]any{teamXR("globex-web", "adhar-system", "web", "globex")}, "False", "TeamNotFound", "globex"},
		// Organisations and Teams are the platform's, created in adhar-system; one a
		// tenant's GitOps made in its own namespace is not a team.
		{"a team outside adhar-system", []map[string]any{acme}, []map[string]any{teamXR("acme-web", "acme", "web", "acme")}, "False", "TeamNotFound", ""},
		{"an organisation outside adhar-system", []map[string]any{orgXR("acme", "acme")}, []map[string]any{teamXR("acme-web", "adhar-system", "web", "acme")}, "False", "OrganisationNotFound", ""},
	} {
		docs, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web"),
			map[string][]map[string]any{"organisations": c.orgs, "teams": c.teams})
		if err != nil {
			t.Fatalf("%s: %v", c.why, err)
		}
		cond := tenancyReady(t, docs)
		if cond["status"] != c.status || cond["reason"] != c.reason || !strings.Contains(toString(cond["message"]), c.messageContains) {
			t.Errorf("%s: TenancyReady = %v; want %s/%s mentioning %q", c.why, cond, c.status, c.reason, c.messageContains)
		}
		if held := appProjectHeldUnready(docs); held != (c.status == "False") {
			t.Errorf("%s: the AppProject is held unready = %v; the Project must be unready exactly while TenancyReady is False", c.why, held)
		}
	}
	// The platform team, as the default tenancy declares it (metadata.name `platform`).
	docs, err := renderProjectWith(t, "adhar-system", platformProjectParams(), map[string][]map[string]any{
		"organisations": {orgXR("adhar", "adhar-system")}, "teams": {teamXR("platform", "adhar-system", "platform", "adhar")}})
	if err != nil {
		t.Fatal(err)
	}
	if cond := tenancyReady(t, docs); cond["status"] != "True" {
		t.Errorf("Project/adhar: TenancyReady = %v; the platform's own tenancy must resolve", cond)
	}
}

// ── Argo CD: tenants see and operate their own applications ──
//
// argocd-rbac-cm maps only the platform groups and its default policy is empty,
// so an organisation's people signed in to Argo CD and saw none of their own
// applications. The AppProject now carries project roles (2026-12-01).

func composedAppProject(t *testing.T, docs []map[string]any, name string) map[string]any {
	t.Helper()
	ap := composedManifest(docs, "AppProject", name)
	if ap == nil {
		t.Fatalf("no composed AppProject %s", name)
	}
	return ap
}

// validateArgoProjectPolicy is Argo CD's own check of a project-role policy
// (pkg/apis/application/v1alpha1/types.go validatePolicy, v2.14 — unchanged in
// v3): Argo CD refuses an AppProject whose role carries a policy that fails it,
// which would take every application of the project down with it.
func validateArgoProjectPolicy(proj, role, policy string) error {
	parts := strings.Split(policy, ",")
	if len(parts) != 6 || strings.TrimSpace(parts[0]) != "p" {
		return fmt.Errorf("not of the form 'p, sub, res, act, obj, eft'")
	}
	if sub := strings.TrimSpace(parts[1]); sub != fmt.Sprintf("proj:%s:%s", proj, role) {
		return fmt.Errorf("subject %q, must be proj:%s:%s", sub, proj, role)
	}
	switch strings.TrimSpace(parts[2]) {
	case "applications", "applicationsets", "repositories", "exec", "logs", "clusters":
	default:
		return fmt.Errorf("resource %q is not project-scoped", strings.TrimSpace(parts[2]))
	}
	act := strings.TrimSpace(parts[3])
	if !map[string]bool{"get": true, "create": true, "update": true, "delete": true, "sync": true, "override": true, "*": true}[act] &&
		!regexp.MustCompile(`action/.*|update/.*|delete/.*`).MatchString(act) {
		return fmt.Errorf("invalid action %q", act)
	}
	if obj := strings.TrimSpace(parts[4]); !regexp.MustCompile(fmt.Sprintf(`^%s(/[*\w-.]+)?/[*\w-.]+$`, regexp.QuoteMeta(proj))).MatchString(obj) {
		return fmt.Errorf("object %q is not this project's", obj)
	}
	if eft := strings.TrimSpace(parts[5]); eft != "allow" && eft != "deny" {
		return fmt.Errorf("effect %q", eft)
	}
	return nil
}

func TestAppProjectGivesTheOrganisationsGroupsTheirOwnApplications(t *testing.T) {
	docs := renderShopProject(t) // acme / platform / shop, default dev, test, prod
	ap := composedAppProject(t, docs, "shop")
	roles := map[string]map[string]any{}
	for _, r := range toSlice(dig(ap, "spec", "roles")) {
		m := r.(map[string]any)
		roles[toString(m["name"])] = m
	}
	wantGroups := map[string]string{
		"team":      "ws-team-acme.platform", // the organisation-qualified team group, never ws-team-platform
		"org-admin": "org-acme-admin",
		"member":    "org-acme",
	}
	for role, group := range wantGroups {
		r := roles[role]
		if r == nil {
			t.Errorf("AppProject shop has no role %q", role)
			continue
		}
		if g := strings.Join(toStrings(r["groups"]), ","); g != group {
			t.Errorf("role %s maps groups %q; want exactly %q (Keycloak emits bare group names)", role, g, group)
		}
		for _, p := range toStrings(r["policies"]) {
			if err := validateArgoProjectPolicy("shop", role, p); err != nil {
				t.Errorf("role %s policy %q would make Argo CD refuse the AppProject: %v", role, p, err)
			}
		}
	}
	if len(roles) != len(wantGroups) {
		t.Errorf("AppProject roles %v; want exactly %v", roles, wantGroups)
	}

	grants := func(role string) map[string]bool {
		out := map[string]bool{}
		for _, p := range toStrings(roles[role]["policies"]) {
			parts := strings.Split(p, ",")
			out[strings.TrimSpace(parts[2])+" "+strings.TrimSpace(parts[3])+" "+strings.TrimSpace(parts[4])] = true
		}
		return out
	}
	team := grants("team")
	for _, g := range []string{"applications get shop/*", "logs get shop/*",
		"applications sync shop/shop-*-dev", "applications action/* shop/shop-*-dev",
		"applications sync shop/shop-*-test", "applications action/* shop/shop-*-test"} {
		if !team[g] {
			t.Errorf("the team lacks %q", g)
		}
	}
	// prod is `view` for the team in Kubernetes; its Argo CD role must agree.
	for g := range team {
		if strings.HasSuffix(g, "-prod") || (!strings.HasPrefix(g, "applications get") && !strings.HasPrefix(g, "logs get") && strings.HasSuffix(g, "shop/*")) {
			t.Errorf("the team may %q; it changes prod only through a Release", g)
		}
	}
	admin := grants("org-admin")
	for _, g := range []string{"applications get shop/*", "applications sync shop/*", "applications action/* shop/*", "logs get shop/*"} {
		if !admin[g] {
			t.Errorf("the organisation's admins lack %q", g)
		}
	}
	member := grants("member")
	if len(member) != 1 || !member["applications get shop/*"] {
		t.Errorf("members may %v; they only look (applications get shop/*)", member)
	}

	// An environment the team administers in prod gets sync there too.
	docs, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web",
		map[string]any{"name": "prod", "access": "edit"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	ap = composedAppProject(t, docs, "shop")
	found := false
	for _, r := range toSlice(dig(ap, "spec", "roles")) {
		for _, p := range toStrings(r.(map[string]any)["policies"]) {
			found = found || strings.Contains(p, "proj:shop:team, applications, sync, shop/shop-*-prod")
		}
	}
	if !found {
		t.Error("a team with edit in prod may not sync prod in Argo CD; the role must follow `access`")
	}
}

// ── The AppProject's public source URL is this cluster's ──
//
// The single-environment Application compositions pass the console's public
// clone URL straight to Argo CD, so the AppProject admits the organisation's
// repositories by that URL as well. It was the literal
// https://gitea.adhar.localtest.me:8443/<org>/*, under a comment promising a
// seed-time rewrite — but compositions are applied verbatim, so every cloud
// cluster admitted the laptop's host and refused its own (2026-12-01).
func TestAppProjectAdmitsThisClustersPublicGitea(t *testing.T) {
	sources := func(url string) []string {
		extras := map[string][]map[string]any{}
		if url != "" {
			extras["platformURL"] = []map[string]any{{"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]any{"name": "argocd-cm", "namespace": "adhar-system"}, "data": map[string]any{"url": url}}}
		}
		docs, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web"), extras)
		if err != nil {
			t.Fatal(err)
		}
		return toStrings(dig(composedAppProject(t, docs, "shop"), "spec", "sourceRepos"))
	}
	// A new project admits its own Gitea organisation (shop) beside its organisation's (acme).
	internal := "http://gitea-http.adhar-system.svc.cluster.local:3000/acme/*"
	own := "http://gitea-http.adhar-system.svc.cluster.local:3000/shop/*"
	for url, want := range map[string]string{
		"https://argocd.adhar.localtest.me:8443": internal + "," + own + ",https://gitea.adhar.localtest.me:8443/acme/*,https://gitea.adhar.localtest.me:8443/shop/*",
		"https://argocd.example.com":             internal + "," + own + ",https://gitea.example.com/acme/*,https://gitea.example.com/shop/*",
		"https://argocd.dev.example.com:443/":    internal + "," + own + ",https://gitea.dev.example.com:443/acme/*,https://gitea.dev.example.com:443/shop/*",
		"":                                       internal + "," + own, // not published yet: no guess
	} {
		if got := strings.Join(sources(url), ","); got != want {
			t.Errorf("argocd-cm url %q: sourceRepos %s; want %s", url, got, want)
		}
	}
	// No hierarchy composition may carry the laptop's host as a literal.
	for _, dir := range []string{"project", "env", "organisation", "team"} {
		files, _ := filepath.Glob(filepath.Join("..", "..", "controlplane", "configuration", "compositions", dir, "*.yaml"))
		if len(files) == 0 {
			t.Fatalf("no compositions found under %s; the check below would see nothing", dir)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(b), "\n") {
				if strings.Contains(line, "localtest.me") && !strings.HasPrefix(strings.TrimSpace(line), "#") && !strings.Contains(line, "This was a literal") {
					t.Errorf("%s:%d carries the local host literally: %s", f, i+1, strings.TrimSpace(line))
				}
			}
		}
	}
}
