package adharplatform

import (
	"encoding/json"
	"strings"
	"testing"
)

// Tenant-facing compositions take the organisation from the NAMESPACE (label
// adhar.io/organisation), which arrives as an extra resource on the function's
// SECOND call. Two failure modes are pinned here (2026-12-02):
//
//   - a refusal judged on the FIRST call, before the namespace is known, judges
//     every request as if it came from organisation `adhar`: a correctly named
//     `<org>.<name>` Bucket was refused, and every tenant Queue (whose XRD
//     default vhost is "/") was refused too;
//   - a Repository's Job holds the Gitea and Harbor ADMIN credentials, so a
//     Repository in a tenant namespace that names another organisation — or
//     another organisation's Harbor project — would create things there.

func tenantNS(org string) map[string][]map[string]any {
	return map[string][]map[string]any{"tenantNamespace": {nsObj("shop-dev", orgLabel(org))}}
}

func tenantXR(kind string, params map[string]any) map[string]any {
	return map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": kind,
			"metadata": map[string]any{"name": "data1", "namespace": "shop-dev"},
			"spec":     map[string]any{"parameters": params},
		}}, "resources": map[string]any{}},
		"desired": map[string]any{"resources": map[string]any{}},
	}
}

// On the first call there are no extra resources at all; a valid tenant
// declaration must not be refused there.
func TestTenantRefusalsWaitForTheNamespace(t *testing.T) {
	for _, c := range []struct {
		file, kind string
		params     map[string]any
	}{
		{"bucket/local-rustfs.yaml", "Bucket", map[string]any{"bucketName": "acme.data1", "organisation": "adhar"}},
		{"queue/local-rabbitmq.yaml", "Queue", map[string]any{"vhost": "acme", "organisation": "adhar"}},
		{"repository/local.yaml", "Repository", map[string]any{"container": map[string]any{"enabled": true, "project": "acme"}}},
	} {
		first := tenantXR(c.kind, c.params)
		if _, err := tryRenderGoTemplate(t, first, append([]string{"compositions"}, strings.Split(c.file, "/")...)...); err != nil {
			t.Errorf("%s: refused on the first call, before the namespace (and so the organisation) is known:\n%v", c.file, err)
		}
		second := withExtras(tenantXR(c.kind, c.params), tenantNS("acme"))
		if _, err := tryRenderGoTemplate(t, second, append([]string{"compositions"}, strings.Split(c.file, "/")...)...); err != nil {
			t.Errorf("%s: a valid declaration of organisation acme in acme's namespace is refused:\n%v", c.file, err)
		}
	}
}

// The XRD writes vhost "/" into every Queue that names none; that is "not
// chosen", not a request for the platform's vhost.
func TestATenantQueueWithTheDefaultVhostIsAccepted(t *testing.T) {
	docs, err := tryRenderGoTemplate(t, withExtras(tenantXR("Queue", map[string]any{"vhost": "/"}), tenantNS("acme")), "compositions", "queue", "local-rabbitmq.yaml")
	if err != nil {
		t.Fatalf("a tenant Queue with the schema-default vhost is refused: %v", err)
	}
	raw, _ := json.Marshal(docs)
	if !strings.Contains(string(raw), "vhosts/acme") && !strings.Contains(string(raw), `"acme"`) {
		t.Error("the tenant Queue is not declared in its organisation's vhost")
	}
	_, err = tryRenderGoTemplate(t, withExtras(tenantXR("Queue", map[string]any{"vhost": "globex"}), tenantNS("acme")), "compositions", "queue", "local-rabbitmq.yaml")
	requireRefusal(t, "a tenant Queue asking for another vhost", err, `"globex"`)
}

func TestARepositoryStaysInsideItsOrganisation(t *testing.T) {
	render := func(params map[string]any) ([]map[string]any, error) {
		return tryRenderGoTemplate(t, withExtras(tenantXR("Repository", params), tenantNS("acme")), "compositions", "repository", "local.yaml")
	}
	// Omitted organisation: the namespace's.
	docs, err := render(map[string]any{"team": "payments"})
	if err != nil {
		t.Fatalf("a tenant Repository naming no organisation is refused: %v", err)
	}
	obj, job := repositoryJobObject(t, docs)
	env := map[string]string{}
	for _, c := range dig(job, "spec", "template", "spec", "containers").([]any) {
		for _, e := range dig(c.(map[string]any), "env").([]any) {
			em := e.(map[string]any)
			if v, ok := em["value"].(string); ok {
				env[em["name"].(string)] = v
			}
		}
	}
	if env["ORG"] != "acme" {
		t.Errorf("Gitea organisation = %q, want the namespace's (acme)", env["ORG"])
	}
	if lbl := dig(obj, "metadata", "labels", "adhar.io/organisation"); lbl != "acme" {
		t.Errorf("the Job is labelled organisation %v, want acme", lbl)
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(env["REPO_PAYLOAD"]), &payload)
	if payload["private"] != true {
		t.Errorf("a repository is created %v-private by default; an organisation's code must not be readable by every Gitea user", payload["private"])
	}
	if env["TEAM"] != "payments" {
		t.Errorf("TEAM = %q; the owning team must be granted its repository", env["TEAM"])
	}
	script := ""
	for _, c := range dig(job, "spec", "template", "spec", "containers").([]any) {
		for _, a := range dig(c.(map[string]any), "args").([]any) {
			script += a.(string)
		}
	}
	if !strings.Contains(script, `"$API/teams/$OWN_ID/repos/$ORG/$REPO"`) {
		t.Error("the owning team is never granted the repository; its members reach the organisation's repositories only through their team")
	}
	// Tenant git credentials: the organisation's delivery bot, through its own store.
	var conn, es map[string]any
	for _, d := range docs {
		switch {
		case d["kind"] == "Secret":
			conn = d
		case d["kind"] == "ExternalSecret":
			es = d
		}
	}
	if conn == nil || dig(conn, "stringData", "gitCredentialsSecret") == "gitea-ci-creds" {
		t.Error("a tenant Repository's connection Secret points at the platform's CI identity")
	}
	if es == nil || dig(es, "spec", "secretStoreRef", "name") != "tenant-acme" {
		t.Errorf("a tenant Repository's git credentials must come from the organisation's own store tenant-acme, got %v", es)
	}

	// Another organisation, by name: refused.
	_, err = render(map[string]any{"organisation": "adhar"})
	requireRefusal(t, "a tenant Repository naming the platform's organisation", err, `"adhar"`, `organisation "acme"`)
	_, err = render(map[string]any{"organisation": "globex"})
	requireRefusal(t, "a tenant Repository naming another organisation", err, `"globex"`)
	// Another organisation's Harbor project: refused; its own and library: fine.
	_, err = render(map[string]any{"container": map[string]any{"enabled": true, "project": "globex"}})
	requireRefusal(t, "a tenant Repository asking for another organisation's Harbor project", err, `"globex"`)
	for _, ok := range []string{"acme", "acme-images", "library"} {
		if _, err := render(map[string]any{"container": map[string]any{"enabled": true, "project": ok}}); err != nil {
			t.Errorf("Harbor project %q refused for organisation acme: %v", ok, err)
		}
	}
}

// The platform's own Repository (adhar-system) keeps the platform CI identity.
func TestThePlatformRepositoryKeepsThePlatformCredentials(t *testing.T) {
	req := tenantXR("Repository", map[string]any{"organisation": "adhar"})
	req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["namespace"] = "adhar-system"
	docs, err := tryRenderGoTemplate(t, withExtras(req, map[string][]map[string]any{"tenantNamespace": {nsObj("adhar-system", nil)}}), "compositions", "repository", "local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if d["kind"] == "Secret" && dig(d, "stringData", "gitCredentialsSecret") != "gitea-ci-creds" {
			t.Errorf("the platform Repository's git credentials changed: %v", dig(d, "stringData", "gitCredentialsSecret"))
		}
		if d["kind"] == "ExternalSecret" {
			t.Error("the platform Repository composes a tenant ExternalSecret")
		}
	}
}

// A Release promotes through a Job in the PROJECT's namespace with
// provider-kubernetes, which can write anywhere: outside adhar-system it may name
// only a project of its own namespace's organisation.
func TestAReleasePromotesOnlyItsOwnOrganisationsProjects(t *testing.T) {
	render := func(xrns, project string, nss ...map[string]any) error {
		req := tenantXR("Release", map[string]any{"project": project, "application": "web", "environment": "prod", "freight": "f1"})
		req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["namespace"] = xrns
		extras := map[string][]map[string]any{"releaseNamespace": {}, "projectNamespace": {}}
		for _, ns := range nss {
			name := toString(dig(ns, "metadata", "name"))
			if name == xrns {
				extras["releaseNamespace"] = append(extras["releaseNamespace"], ns)
			}
			if name == project {
				extras["projectNamespace"] = append(extras["projectNamespace"], ns)
			}
		}
		_, err := tryRenderGoTemplate(t, withExtras(req, extras), "compositions", "release", "kargo.yaml")
		return err
	}
	shop, globex := nsObj("shop", orgLabel("acme")), nsObj("globexapp", orgLabel("globex"))
	if err := render("shop", "shop", shop); err != nil {
		t.Errorf("a release of its own organisation's project is refused: %v", err)
	}
	requireRefusal(t, "a release of another organisation's project", render("shop", "globexapp", shop, globex), `"globex"`, `"acme"`)
	requireRefusal(t, "a release of a project with no namespace", render("shop", "ghost", shop), `"ghost"`)
	if err := render("adhar-system", "globexapp", nsObj("adhar-system", nil), globex); err != nil {
		t.Errorf("the platform (adhar-system) may release any project: %v", err)
	}
	// First call: no extra resources yet, nothing refused.
	req := tenantXR("Release", map[string]any{"project": "globexapp", "application": "web", "environment": "prod", "freight": "f1"})
	if _, err := tryRenderGoTemplate(t, req, "compositions", "release", "kargo.yaml"); err != nil {
		t.Errorf("refused on the first call, before the namespaces are known: %v", err)
	}
}

// An AgentWorkload's budget alerts read the AI gateway's series, scraped in
// adhar-system, and Prometheus enforces the namespace label on every rule
// namespace but adhar-system (design 0030): the rule lives in adhar-system, one
// per XR, and every alert carries the organisation OF THE XR'S NAMESPACE so
// Alertmanager can route it to that tenant.
func TestAgentBudgetAlertsFireAndReachTheirOrganisation(t *testing.T) {
	render := func(name string) []map[string]any {
		req := tenantXR("AgentWorkload", map[string]any{"name": "triage", "environment": "dev", "organisation": "globex"})
		req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["name"] = name
		docs, err := tryRenderGoTemplate(t, withExtras(req, tenantNS("acme")), "compositions", "agent", "kubernetes.yaml")
		if err != nil {
			t.Fatal(err)
		}
		return docs
	}
	rules := manifestsOfKind(render("a"), "PrometheusRule")
	if len(rules) != 1 {
		t.Fatalf("%d PrometheusRules, want 1", len(rules))
	}
	r := rules[0]
	if dig(r, "metadata", "namespace") != "adhar-system" {
		t.Errorf("the rule is in %v; under the namespace-enforced ruler only adhar-system sees the gateway series", dig(r, "metadata", "namespace"))
	}
	if dig(r, "metadata", "labels", "adhar.io/organisation") != "acme" {
		t.Errorf("rule organisation label %v, want the namespace's (acme), not the parameter", dig(r, "metadata", "labels", "adhar.io/organisation"))
	}
	n := 0
	for _, g := range toSlice(dig(r, "spec", "groups")) {
		for _, rule := range toSlice(dig(g.(map[string]any), "rules")) {
			n++
			if l := dig(rule.(map[string]any), "labels", "organisation"); l != "acme" {
				t.Errorf("alert %v carries organisation %v, want acme", dig(rule.(map[string]any), "alert"), l)
			}
		}
	}
	if n == 0 {
		t.Fatal("the rule has no alerts")
	}
	other := manifestsOfKind(render("b"), "PrometheusRule")[0]
	if dig(other, "metadata", "name") == dig(r, "metadata", "name") {
		t.Errorf("two AgentWorkloads write the same PrometheusRule %v", dig(r, "metadata", "name"))
	}
}
