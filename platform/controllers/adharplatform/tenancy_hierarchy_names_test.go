package adharplatform

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"
)

// Whose names a tenancy object may take (2026-12-01).
//
// A Project takes cluster-wide names that carry no organisation: its home
// namespace and Kargo Project `<project>`, one namespace per environment
// (`<project>-<env>`, or an explicit `namespace:` such as the platform's own
// dev/test/prod), and the Argo CD AppProject `<project>`. Each is composed by a
// provider-kubernetes Object, which applied over an existing object ADOPTS it —
// relabels it as its own organisation's (so the other tenant's credential store
// and RBAC follow the label), binds its team, lists it as a deploy destination,
// and deletes it with the project. Nothing stopped organisation A naming a
// project after organisation B's namespace, or pinning an environment to `dev`.
//
// The rule, in the Project, Environment and Organisation compositions alike: a
// name may be FREE, or held by the same organisation (adhar.io/organisation; the
// console's fallback writes adhar.io/org or adhar.io/tenant) and by no other
// project; an existing object with no owner only the platform organisation may
// adopt (`adhar up` creates dev/test/prod unlabelled); system names never.
// Refused with `fail`, so nothing is applied.

// tryRenderGoTemplate is renderGoTemplate that returns the template's error
// (a `fail`) instead of failing the test.
func tryRenderGoTemplate(t *testing.T, req map[string]any, parts ...string) ([]map[string]any, error) {
	t.Helper()
	var comp struct {
		Spec struct {
			Pipeline []struct {
				FunctionRef struct {
					Name string `json:"name"`
				} `json:"functionRef"`
				Input struct {
					Inline struct {
						Template string `json:"template"`
					} `json:"inline"`
				} `json:"input"`
			} `json:"pipeline"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, parts...)), &comp); err != nil {
		t.Fatalf("%s does not parse: %v", strings.Join(parts, "/"), err)
	}
	src := ""
	for _, s := range comp.Spec.Pipeline {
		if s.FunctionRef.Name == "function-go-templating" {
			src = s.Input.Inline.Template
			break
		}
	}
	funcs := template.FuncMap{
		"getExtraResources": func(r map[string]any, name string) []any {
			for _, key := range []string{"requiredResources", "extraResources"} {
				if m, ok := r[key].(map[string]any); ok {
					if rs, ok := m[name].(map[string]any); ok {
						items, _ := rs["items"].([]any)
						return items
					}
				}
			}
			return nil
		},
		"toYaml": func(v any) (string, error) { b, err := yaml.Marshal(v); return string(b), err },
		// Sprig's merge as function-go-templating ships it (the Queue composition uses it).
		"merge": func(dst map[string]any, srcs ...map[string]any) map[string]any {
			for _, s := range srcs {
				for k, v := range s {
					if _, set := dst[k]; !set {
						dst[k] = v
					}
				}
			}
			return dst
		},
	}
	tpl, err := template.New("manifests").Funcs(sprig.TxtFuncMap()).Funcs(funcs).Parse(src)
	if err != nil {
		t.Fatalf("template does not parse: %v", err)
	}
	raw, _ := json.Marshal(req)
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	var out bytes.Buffer
	if err := tpl.Execute(&out, in); err != nil {
		return nil, err
	}
	var docs []map[string]any
	for _, d := range strings.Split(out.String(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("a rendered document is not YAML: %v\n%s", err, d)
		}
		if len(m) > 0 {
			docs = append(docs, m)
		}
	}
	return docs, nil
}

// withExtras attaches required resources (requirement key -> objects).
func withExtras(req map[string]any, extras map[string][]map[string]any) map[string]any {
	m := map[string]any{}
	for k, objs := range extras {
		var items []any
		for _, o := range objs {
			items = append(items, map[string]any{"resource": o})
		}
		m[k] = map[string]any{"items": items}
	}
	req["extraResources"] = m
	return req
}

func nsObj(name string, labels map[string]any) map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name, "labels": labels}}
}

func appProjectObj(name string, labels map[string]any) map[string]any {
	return map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
		"metadata": map[string]any{"name": name, "namespace": "adhar-system", "labels": labels}}
}

func orgLabel(org string) map[string]any { return map[string]any{"adhar.io/organisation": org} }

func projectParams(name, org, team string, envs ...map[string]any) map[string]any {
	p := map[string]any{"name": name, "organisation": org, "team": team, "createRepository": false}
	if len(envs) > 0 {
		var l []any
		for _, e := range envs {
			l = append(l, e)
		}
		p["environments"] = l
	}
	return p
}

func renderProjectWith(t *testing.T, xrNamespace string, params map[string]any, extras map[string][]map[string]any) ([]map[string]any, error) {
	t.Helper()
	req := tenancyRequest("Project", params["name"].(string), params)
	req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["namespace"] = xrNamespace
	if extras == nil {
		extras = map[string][]map[string]any{}
	}
	if _, ok := extras["applications"]; !ok {
		extras["applications"] = nil
	}
	return tryRenderGoTemplate(t, withExtras(req, extras), "compositions", "project", "local.yaml")
}

func requireRefusal(t *testing.T, what string, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: rendered; it must be refused", what)
		return
	}
	for _, w := range wants {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%s: refused, but the reason does not say %q:\n%v", what, w, err)
		}
	}
}

// platformProjectParams is Project/adhar as adhar-supply-chain's default tenancy declares it.
func platformProjectParams() map[string]any {
	return projectParams("adhar", "adhar", "platform",
		map[string]any{"name": "dev", "tier": "dev", "namespace": "dev", "autoPromote": true, "access": "admin"},
		map[string]any{"name": "test", "tier": "test", "namespace": "test", "autoPromote": true, "access": "admin"},
		map[string]any{"name": "prod", "tier": "prod", "namespace": "prod", "autoPromote": false, "access": "view"})
}

func TestProjectRefusesANamespaceAnotherOrganisationHolds(t *testing.T) {
	// The home namespace: acme names a project after globex's organisation namespace.
	_, err := renderProjectWith(t, "adhar-system", projectParams("globex", "acme", "web"),
		map[string][]map[string]any{"namespace-home": {nsObj("globex", orgLabel("globex"))}})
	requireRefusal(t, "home namespace of another organisation", err, `"globex"`, `belongs to organisation "globex"`)

	// An environment namespace: acme's project `shop` pins dev to globex's `shop-dev`.
	_, err = renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web", map[string]any{"name": "dev", "namespace": "shop-dev"}),
		map[string][]map[string]any{"namespace-env-dev": {nsObj("shop-dev", map[string]any{"adhar.io/organisation": "globex", "adhar.io/project": "shop"})}})
	requireRefusal(t, "environment namespace of another organisation", err, `"shop-dev"`, `belongs to organisation "globex"`)

	// The console's fallback path labels a tenant namespace adhar.io/org.
	_, err = renderProjectWith(t, "adhar-system", projectParams("globex", "acme", "web"),
		map[string][]map[string]any{"namespace-home": {nsObj("globex", map[string]any{"adhar.io/org": "globex", "adhar.io/tenant": "globex"})}})
	requireRefusal(t, "a namespace the console's fallback made for another organisation", err, `belongs to organisation "globex"`)
}

func TestATenantProjectCannotTakeThePlatformsEnvironments(t *testing.T) {
	for _, labels := range []map[string]any{
		// As `adhar up` creates it, before Project/adhar adopts it.
		{"adhar.io/environment": "dev", "adhar.io/plane": "workload", "app.kubernetes.io/managed-by": "adhar"},
		// After.
		{"adhar.io/organisation": "adhar", "adhar.io/project": "adhar", "adhar.io/environment": "dev"},
	} {
		_, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web", map[string]any{"name": "dev", "namespace": "dev"}),
			map[string][]map[string]any{"namespace-env-dev": {nsObj("dev", labels)}})
		requireRefusal(t, "acme pinning an environment to the platform's dev", err, `"dev"`)
	}
	// Any existing namespace with no owner (a chart's, an operator's) is not a tenant's.
	_, err := renderProjectWith(t, "adhar-system", projectParams("cilium-secrets", "acme", "web"),
		map[string][]map[string]any{"namespace-home": {nsObj("cilium-secrets", nil)}})
	requireRefusal(t, "an unowned existing namespace", err, "already exists")
}

func TestThePlatformProjectStillAdoptsItsEnvironments(t *testing.T) {
	unlabelled := func(env string) map[string]any {
		return nsObj(env, map[string]any{"adhar.io/environment": env, "adhar.io/plane": "workload", "app.kubernetes.io/managed-by": "adhar"})
	}
	adopted := func(env string) map[string]any {
		return nsObj(env, map[string]any{"adhar.io/organisation": "adhar", "adhar.io/project": "adhar", "adhar.io/environment": env})
	}
	for what, mk := range map[string]func(string) map[string]any{"fresh `adhar up`": unlabelled, "already adopted": adopted} {
		_, err := renderProjectWith(t, "adhar-system", platformProjectParams(), map[string][]map[string]any{
			"projectNamespace":  {nsObj("adhar-system", nil)},
			"namespace-env-dev": {mk("dev")}, "namespace-env-test": {mk("test")}, "namespace-env-prod": {mk("prod")},
			"appProject": {appProjectObj("adhar", map[string]any{"adhar.io/organisation": "adhar", "adhar.io/project": "adhar"})},
		})
		if err != nil {
			t.Errorf("Project/adhar with its environments %s is refused: %v", what, err)
		}
	}
	// A tenant's own namespaces, already composed, are its own to keep.
	_, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web"), map[string][]map[string]any{
		"namespace-home":    {nsObj("shop", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "shop"})},
		"namespace-env-dev": {nsObj("shop-dev", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "shop"})},
		"appProject":        {appProjectObj("shop", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "shop"})},
	})
	if err != nil {
		t.Errorf("a tenant project re-rendering over its own namespaces is refused: %v", err)
	}
}

func TestProjectRefusesReservedNamespaces(t *testing.T) {
	for _, ns := range []string{"default", "kube-system", "kube-node-lease", "kube-anything", "adhar-system", "local-path-storage", "adhar-environments"} {
		_, err := renderProjectWith(t, "adhar-system", projectParams("shop", "adhar", "platform", map[string]any{"name": "dev", "namespace": ns}), nil)
		requireRefusal(t, "environment namespace "+ns, err, "reserved")
	}
	_, err := renderProjectWith(t, "adhar-system", projectParams("kube-tools", "acme", "web"), nil)
	requireRefusal(t, "a project named kube-tools", err, "reserved")
	_, err = renderProjectWith(t, "adhar-system", projectParams("default", "acme", "web"), nil)
	requireRefusal(t, "a project named default", err, "reserved")
}

func TestProjectRefusesAnotherProjectsNamespaceInItsOwnOrganisation(t *testing.T) {
	_, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web", map[string]any{"name": "dev", "namespace": "billing"}),
		map[string][]map[string]any{"namespace-env-dev": {nsObj("billing", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "billing"})}})
	requireRefusal(t, "acme/shop pinning dev to acme/billing's home", err, `project "billing"`)
}

func TestProjectRefusesAnAppProjectItDoesNotOwn(t *testing.T) {
	for what, labels := range map[string]map[string]any{
		"another organisation's":           {"adhar.io/organisation": "globex", "adhar.io/project": "shop"},
		"the console's for another tenant": {"adhar.io/tenant": "globex"},
		"an unlabelled (platform) one":     nil,
	} {
		_, err := renderProjectWith(t, "adhar-system", projectParams("shop", "acme", "web"),
			map[string][]map[string]any{"appProject": {appProjectObj("shop", labels)}})
		requireRefusal(t, "AppProject shop, "+what, err, "AppProject")
	}
}

func TestAProjectInATenantNamespaceBelongsToThatOrganisation(t *testing.T) {
	_, err := renderProjectWith(t, "acme-tools", projectParams("shop", "globex", "ops"),
		map[string][]map[string]any{"projectNamespace": {nsObj("acme-tools", orgLabel("acme"))}})
	requireRefusal(t, "a Project in acme's namespace declaring globex", err, `"globex"`, `"acme"`)
	if _, err := renderProjectWith(t, "acme-tools", projectParams("shop", "acme", "web"),
		map[string][]map[string]any{"projectNamespace": {nsObj("acme-tools", orgLabel("acme"))}}); err != nil {
		t.Errorf("a Project in acme's namespace declaring acme is refused: %v", err)
	}
}

// The checks above read objects the template asks Crossplane for. A check whose
// requirement is never emitted reads nothing, never fires, and still passes every
// test that hands it the object directly — so the requests are pinned too.
func TestTenancyChecksRequestWhatTheyRead(t *testing.T) {
	requirements := func(docs []map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, d := range docs {
			if d["kind"] == "ExtraResources" {
				for k, v := range d["requirements"].(map[string]any) {
					out[k] = v.(map[string]any)
				}
			}
		}
		return out
	}
	want := func(what string, reqs map[string]map[string]any, key, kind, name, ns string) {
		t.Helper()
		r := reqs[key]
		if r == nil {
			t.Errorf("%s requests no %q", what, key)
			return
		}
		if r["kind"] != kind || toString(r["matchName"]) != name || toString(r["namespace"]) != ns {
			t.Errorf("%s requests %q as %v; want %s %q in namespace %q", what, key, r, kind, name, ns)
		}
	}
	docs, err := renderProjectWith(t, "acme-tools", projectParams("shop", "acme", "web",
		map[string]any{"name": "dev"}, map[string]any{"name": "prod", "namespace": "shop-live"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	reqs := requirements(docs)
	want("Project", reqs, "projectNamespace", "Namespace", "acme-tools", "")
	want("Project", reqs, "namespace-home", "Namespace", "shop", "")
	want("Project", reqs, "namespace-env-dev", "Namespace", "shop-dev", "")
	want("Project", reqs, "namespace-env-prod", "Namespace", "shop-live", "")
	want("Project", reqs, "appProject", "AppProject", "shop", "adhar-system")
	want("Project", reqs, "platformURL", "ConfigMap", "argocd-cm", "adhar-system")
	for _, k := range []string{"organisations", "teams"} {
		if r := reqs[k]; r == nil || toString(r["namespace"]) != "adhar-system" {
			t.Errorf("Project requests %q as %v; want them listed from adhar-system", k, r)
		}
	}

	env := renderEnvironmentWith(t, "adhar-system", map[string]any{"name": "shop-dev", "organisation": "acme", "team": "web", "project": "shop"}, nil)
	ereqs := requirements(env)
	want("Environment", ereqs, "environmentNamespace", "Namespace", "shop-dev", "")
	want("Environment", ereqs, "environmentXRNamespace", "Namespace", "adhar-system", "")

	org := renderOrganisationWith(t, "acme", nil)
	want("Organisation", requirements(org), "homeNamespace", "Namespace", "acme", "")
}

func renderEnvironmentWith(t *testing.T, xrNamespace string, params map[string]any, extras map[string][]map[string]any) []map[string]any {
	t.Helper()
	docs, err := tryRenderEnvironment(t, xrNamespace, params, extras)
	if err != nil {
		t.Fatalf("the Environment does not render: %v", err)
	}
	return docs
}

func tryRenderEnvironment(t *testing.T, xrNamespace string, params map[string]any, extras map[string][]map[string]any) ([]map[string]any, error) {
	t.Helper()
	req := tenancyRequest("Environment", params["name"].(string), params)
	req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["namespace"] = xrNamespace
	return tryRenderGoTemplate(t, withExtras(req, extras), "compositions", "env", "local.yaml")
}

func renderOrganisationWith(t *testing.T, name string, extras map[string][]map[string]any) []map[string]any {
	t.Helper()
	docs, err := tryRenderGoTemplate(t, withExtras(tenancyRequest("Organisation", name, map[string]any{"name": name}), extras),
		"compositions", "organisation", "local.yaml")
	if err != nil {
		t.Fatalf("Organisation %s does not render: %v", name, err)
	}
	return docs
}

func TestEnvironmentRefusesANamespaceItDoesNotOwn(t *testing.T) {
	params := func(ns, org, project string) map[string]any {
		return map[string]any{"name": ns, "organisation": org, "team": "web", "project": project, "environment": "dev", "tier": "dev"}
	}
	for _, c := range []struct {
		what   string
		params map[string]any
		ns     map[string]any
		want   string
	}{
		{"another organisation's", params("shop-dev", "acme", "shop"), nsObj("shop-dev", map[string]any{"adhar.io/organisation": "globex"}), `organisation "globex"`},
		{"the platform's dev, as adhar up made it", params("dev", "acme", "shop"), nsObj("dev", map[string]any{"adhar.io/environment": "dev"}), "already exists"},
		{"the platform's dev, adopted", params("dev", "acme", "shop"), nsObj("dev", map[string]any{"adhar.io/organisation": "adhar", "adhar.io/project": "adhar"}), `organisation "adhar"`},
		{"another project's of the same organisation", params("billing", "acme", "shop"), nsObj("billing", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "billing"}), `project "billing"`},
		{"a project's, by a standalone environment", params("shop-dev", "acme", ""), nsObj("shop-dev", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "shop"}), `project "shop"`},
	} {
		_, err := tryRenderEnvironment(t, "adhar-system", c.params, map[string][]map[string]any{"environmentNamespace": {c.ns}})
		requireRefusal(t, "Environment over "+c.what+" namespace", err, c.want)
	}
	for _, ns := range []string{"kube-system", "kube-x", "adhar-system", "default"} {
		_, err := tryRenderEnvironment(t, "adhar-system", params(ns, "adhar", "adhar"), nil)
		requireRefusal(t, "Environment namespace "+ns, err, "reserved")
	}
	// A standalone Environment in acme's namespace takes the XRD's default
	// organisation (adhar) unless it says otherwise: refused, not handed the
	// platform's labels.
	_, err := tryRenderEnvironment(t, "acme-tools", params("acme-sandbox", "adhar", ""),
		map[string][]map[string]any{"environmentXRNamespace": {nsObj("acme-tools", orgLabel("acme"))}})
	requireRefusal(t, "an Environment in acme's namespace claiming adhar", err, `"acme"`)

	// The platform's own environments are adopted, fresh or already labelled.
	for _, labels := range []map[string]any{
		{"adhar.io/environment": "test", "app.kubernetes.io/managed-by": "adhar"},
		{"adhar.io/organisation": "adhar", "adhar.io/project": "adhar"},
	} {
		if _, err := tryRenderEnvironment(t, "adhar-system", params("test", "adhar", "adhar"),
			map[string][]map[string]any{"environmentNamespace": {nsObj("test", labels)}}); err != nil {
			t.Errorf("the platform's test environment (%v) is refused: %v", labels, err)
		}
	}
}

func TestOrganisationRefusesThePlatformsNamespacesAndOthersOwned(t *testing.T) {
	for _, name := range []string{"dev", "test", "prod", "kube-system", "kube-anything", "local-path-storage", "adhar-environments", "default", "adhar-system"} {
		_, err := tryRenderGoTemplate(t, withExtras(tenancyRequest("Organisation", name, map[string]any{"name": name}), nil),
			"compositions", "organisation", "local.yaml")
		requireRefusal(t, "Organisation "+name, err, "reserved")
	}
	for what, c := range map[string]struct {
		name string
		ns   map[string]any
	}{
		"a project namespace of another organisation": {"shop", nsObj("shop", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "shop"})},
		"an unowned existing namespace":               {"cilium-secrets", nsObj("cilium-secrets", nil)},
	} {
		_, err := tryRenderGoTemplate(t, withExtras(tenancyRequest("Organisation", c.name, map[string]any{"name": c.name}),
			map[string][]map[string]any{"homeNamespace": {c.ns}}), "compositions", "organisation", "local.yaml")
		requireRefusal(t, "Organisation over "+what, err, c.name)
	}
	// Its own namespace — composed, or made by the console's fallback — and the
	// platform's unlabelled `adhar` are fine.
	renderOrganisationWith(t, "acme", map[string][]map[string]any{"homeNamespace": {nsObj("acme", orgLabel("acme"))}})
	renderOrganisationWith(t, "acme", map[string][]map[string]any{"homeNamespace": {nsObj("acme", map[string]any{"adhar.io/org": "acme"})}})
	renderOrganisationWith(t, "adhar", map[string][]map[string]any{"homeNamespace": {nsObj("adhar", nil)}})
}
