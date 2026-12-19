package adharplatform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	sigyaml "sigs.k8s.io/yaml"
)

// Pull-request previews for organisations other than the platform's.
//
// Until 2026-12-19 the one preview ApplicationSet listed the platform
// organisation's repositories, so a tenant's pull request labelled `preview` was
// neither built nor deployed. Each Organisation now composes the build Trigger
// and two ApplicationSets of its own. What a pull request deploys is unreviewed
// code of one tenant, so these tests pin the boundary as much as the function.

func previewExtras(url string) map[string][]map[string]any {
	return map[string][]map[string]any{
		"tektonTriggersCRD": {tektonTriggersCRD},
		"previewEnvironments": {{"apiVersion": "argoproj.io/v1alpha1", "kind": "ApplicationSet",
			"metadata": map[string]any{"name": "preview-environments", "namespace": "adhar-system"}}},
		"platformURL": {{"apiVersion": "v1", "kind": "ConfigMap", "data": map[string]any{"url": url}}},
	}
}

func renderOrganisationWithPreviews(t *testing.T, org string) []map[string]any {
	t.Helper()
	return renderOrganisationWith(t, org, previewExtras("https://argocd.hub.example.com"))
}

func prTriggers(docs []map[string]any) []map[string]any {
	var out []map[string]any
	for _, tr := range manifestsOfKind(docs, "Trigger") {
		if sgDig(tr, "metadata", "labels", "adhar.io/app-ci-previews") == "true" {
			out = append(out, tr)
		}
	}
	return out
}

func tenantPRFilter(t *testing.T, org string) string {
	t.Helper()
	tr := prTriggers(renderOrganisationWithPreviews(t, org))
	if len(tr) != 1 {
		t.Fatalf("Organisation %s composes %d pull-request Triggers, want 1", org, len(tr))
	}
	return fmt.Sprint(sgDig(tr[0], "spec", "interceptors", 0, "params", 0, "value"))
}

// previewApp is the Application an ApplicationSet makes for one pull request,
// rendered as the controller renders it: Go templates with sprig, and an error
// for a key the generators do not give.
func previewApp(t *testing.T, org, appset, repo, number string) map[string]any {
	t.Helper()
	for _, as := range manifestsOfKind(renderOrganisationWithPreviews(t, org), "ApplicationSet") {
		if sgDig(as, "metadata", "name") == appset {
			return renderAppSetTemplate(t, as, repo, number)
		}
	}
	t.Fatalf("Organisation %s composes no ApplicationSet %s", org, appset)
	return nil
}

func renderAppSetTemplate(t *testing.T, as map[string]any, repo, number string) map[string]any {
	t.Helper()
	params := map[string]any{"repository": repo, "number": number, "head_sha": strings.Repeat("ab", 20)}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			tpl, err := template.New("").Funcs(sprig.TxtFuncMap()).Option("missingkey=error").Parse(x)
			if err != nil {
				t.Fatalf("%q: %v", x, err)
			}
			var b bytes.Buffer
			if err := tpl.Execute(&b, params); err != nil {
				t.Fatalf("%q: %v", x, err)
			}
			return b.String()
		case map[string]any:
			out := map[string]any{}
			for k, e := range x {
				out[k] = walk(e)
			}
			return out
		case []any:
			var out []any
			for _, e := range x {
				out = append(out, walk(e))
			}
			return out
		}
		return v
	}
	return walk(sgDig(as, "spec", "template")).(map[string]any)
}

// buildPreview builds dir with the Application's kustomize settings written into
// its kustomization.yaml, as Argo CD writes them.
func buildPreview(t *testing.T, dir string, k map[string]any) map[string]k8sObject {
	t.Helper()
	p := filepath.Join(dir, "kustomization.yaml")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var kz map[string]any
	if err := sigyaml.Unmarshal(raw, &kz); err != nil {
		t.Fatal(err)
	}
	kz["namespace"] = k["namespace"]
	if l, ok := k["commonLabels"]; ok {
		if k["labelWithoutSelector"] != true {
			t.Error("commonLabels without labelWithoutSelector also rewrites selectors")
		}
		kz["labels"] = []any{map[string]any{"pairs": l, "includeSelectors": false}}
	}
	if a, ok := k["commonAnnotations"]; ok {
		kz["commonAnnotations"] = a
	}
	if ps := sgList(k["patches"]); len(ps) > 0 {
		kz["patches"] = append(sgList(kz["patches"]), ps...)
	}
	var images []any
	for _, s := range strList(k["images"]) {
		from, to, renamed := strings.Cut(s, "=")
		if !renamed {
			to = from
		}
		i := strings.LastIndex(to, ":")
		img := map[string]any{"name": from, "newName": to[:i], "newTag": to[i+1:]}
		if !renamed {
			img["name"] = to[:i]
		}
		images = append(images, img)
	}
	if images != nil {
		kz["images"] = images
	}
	out, _ := sigyaml.Marshal(kz)
	mustWrite(t, p, string(out))
	return kustomizeBuild(t, dir)
}

func TestEveryOrganisationGetsPreviewsWhereThePlatformRunsThem(t *testing.T) {
	names := func(docs []map[string]any) (out []string) {
		for _, as := range manifestsOfKind(docs, "ApplicationSet") {
			out = append(out, fmt.Sprint(sgDig(as, "metadata", "name")))
		}
		return
	}
	docs := renderOrganisationWithPreviews(t, "acme")
	if got := names(docs); !reflect.DeepEqual(got, []string{"preview-namespaces-acme", "previews-acme"}) {
		t.Errorf("acme composes ApplicationSets %v", got)
	}
	for _, as := range manifestsOfKind(docs, "ApplicationSet") {
		gens := sgList(sgDig(as, "spec", "generators", 0, "matrix", "generators"))
		scm, pr := sgDig(gens[0], "scmProvider"), sgDig(gens[1], "pullRequest")
		if sgDig(scm, "gitea", "owner") != "acme" || sgDig(pr, "gitea", "owner") != "acme" {
			t.Errorf("%v lists the repositories of %v and the pull requests of %v", sgDig(as, "metadata", "name"), sgDig(scm, "gitea", "owner"), sgDig(pr, "gitea", "owner"))
		}
		if !reflect.DeepEqual(strList(sgDig(pr, "gitea", "labels")), []string{"preview"}) {
			t.Error("a preview is opt-in per pull request")
		}
		sp := sgDig(as, "spec", "template", "spec", "syncPolicy")
		if n, _ := num(sgDig(sp, "retry", "limit")); n != -1 || sgDig(sp, "retry", "backoff", "maxDuration") == nil {
			t.Error("a preview waits for its signed image: retry without limit, with a capped backoff")
		}
		if !sgHas(strList(sgDig(as, "spec", "template", "metadata", "finalizers")), "resources-finalizer.argocd.argoproj.io") {
			t.Error("closing the pull request must take the preview's objects with it")
		}
	}

	none := func(what string, docs []map[string]any) {
		t.Helper()
		if n := len(names(docs)) + len(prTriggers(docs)); n != 0 {
			t.Errorf("%s: composes %d preview objects, want none", what, n)
		}
	}
	none("the platform's own organisation, which the package serves", renderOrganisationWithPreviews(t, "adhar"))
	none("a name holding the separator", renderOrganisationWithPreviews(t, "acme--eu"))
	for _, missing := range []string{"previewEnvironments", "platformURL", "tektonTriggersCRD"} {
		x := previewExtras("https://argocd.hub.example.com")
		delete(x, missing)
		none("without "+missing, renderOrganisationWith(t, "acme", x))
	}
	// Both reads are asked for, or the gate never opens.
	raw := readConfigurationFile(t, "compositions", "organisation", "local.yaml")
	for _, r := range []string{"previewEnvironments:\n                apiVersion: argoproj.io/v1alpha1\n                kind: ApplicationSet\n                matchName: preview-environments",
		"platformURL:\n                apiVersion: v1\n                kind: ConfigMap\n                matchName: argocd-cm"} {
		if !strings.Contains(raw, r) {
			t.Errorf("the composition does not request\n%s", r)
		}
	}
	rbac := readConfigurationFile(t, "rbac", "local-compose-rbac.yaml")
	if !strings.Contains(rbac, `resources: ["applicationsets"]`) {
		t.Error("Crossplane may not read ApplicationSets: every Organisation would fail on the request")
	}
	if b := read(t, filepath.Join(stackPackagesDir(t), "application", "adhar-preview-environments", "manifests", "20-preview-appset.yaml")); !strings.Contains(b, "name: preview-environments\n") {
		t.Error("the ApplicationSet the gate looks for has another name")
	}
	grants, _ := providerComposeRole(t)
	for _, res := range []string{"applicationsets", "appprojects"} {
		for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
			ok := false
			for _, g := range grants {
				ok = ok || g.allows("argoproj.io", res, verb)
			}
			if !ok {
				t.Errorf("provider-kubernetes may not %s %s", verb, res)
			}
		}
	}
}

// One pull request: the namespace, its Application and its URL agree, name one
// organisation only, and stay inside what Kubernetes and DNS hold.
func TestAPreviewsNamesAreItsOrganisationsAlone(t *testing.T) {
	label := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	seen := map[string]string{}
	long := strings.Repeat("r", 90)
	for _, org := range []string{"a", "acme", "ac-me", strings.Repeat("o", 34), strings.Repeat("o", 40)} {
		for _, repo := range []string{"web", "a--b", "Web", "w.e_b", "-x-", "---", long, long + "x"} {
			app := previewApp(t, org, "previews-"+org, repo, "12345")
			ns := previewApp(t, org, "preview-namespaces-"+org, repo, "12345")
			name := fmt.Sprint(sgDig(app, "spec", "destination", "namespace"))
			if sgDig(app, "metadata", "name") != name || sgDig(app, "spec", "source", "kustomize", "namespace") != name ||
				sgDig(ns, "spec", "source", "kustomize", "namespace") != name || sgDig(ns, "spec", "destination", "namespace") != name ||
				sgDig(ns, "metadata", "name") != name+"-ns" {
				t.Fatalf("%s/%s: the two Applications disagree about the namespace", org, repo)
			}
			host := strings.TrimPrefix(fmt.Sprint(sgDig(app, "metadata", "annotations", "adhar.io/preview-url")), "https://")
			first, domain, _ := strings.Cut(host, ".")
			if domain != "hub.example.com" || first != strings.TrimSuffix(strings.TrimPrefix(name, "preview-"), "-12345")+"-pr-12345" {
				t.Errorf("%s/%s: %s is served at %s; tenant-route-hostnames admits <x>-pr-<n> from preview-<x>-<n>", org, repo, name, host)
			}
			if len(name) > 63 || len(first) > 63 || !label.MatchString(name) || !label.MatchString(first) {
				t.Errorf("%s/%s: %s (%d) or %s (%d) is no DNS label", org, repo, name, len(name), first, len(first))
			}
			// The organisation ends at the first `--`.
			if o, _, _ := strings.Cut(strings.TrimPrefix(name, "preview-"), "--"); o != org {
				t.Errorf("%s/%s previews in %s, which reads as %q's", org, repo, name, o)
			}
			if prev, dup := seen[name]; dup {
				t.Errorf("%s is both %s and %s/%s", name, prev, org, repo)
			}
			seen[name] = org + "/" + repo
		}
	}
	if app := previewApp(t, "acme", "previews-acme", "web", "7"); sgDig(app, "metadata", "name") != "preview-acme--web-7" {
		t.Errorf("acme/web#7 is %v", sgDig(app, "metadata", "name"))
	}
	// A local platform's port is part of the URL, never of the route's hostname.
	local := renderOrganisationWith(t, "acme", previewExtras("https://argocd.adhar.localtest.me:8443"))
	app := renderAppSetTemplate(t, manifestsOfKind(local, "ApplicationSet")[1], "web", "7")
	if u := sgDig(app, "metadata", "annotations", "adhar.io/preview-url"); u != "https://acme--web-pr-7.adhar.localtest.me:8443" {
		t.Errorf("locally the URL is %v", u)
	}
	if strings.Contains(fmt.Sprint(sgDig(app, "spec", "source", "kustomize", "patches")), ":8443") {
		t.Error("the HTTPRoute hostname carries a port")
	}

	// The platform's own previews keep out of those names.
	as := findDoc(t, docsOf(t, "application/adhar-preview-environments/manifests/20-preview-appset.yaml"), "ApplicationSet", "preview-environments")
	m := regexp.MustCompile(fmt.Sprint(sgDig(as, "spec", "generators", 0, "matrix", "generators", 0, "scmProvider", "filters", 0, "repositoryMatch")))
	for repo, want := range map[string]bool{"web": true, "my-web-app": true, "a-": true, "-a": true, "acme--web": false, "a--": false, "--a": false, "a---b": false} {
		if m.MatchString(repo) != want {
			t.Errorf("the platform previews adhar/%s: %v, want %v", repo, !want, want)
		}
	}
}

// Nobody else may hold a namespace that a preview deploys into.
func TestPreviewNamespacesCannotBeTakenByAnyoneElse(t *testing.T) {
	_, err := tryRenderGoTemplate(t, tenancyRequest("Organisation", "preview-acme--web", map[string]any{"name": "preview-acme--web"}), "compositions", "organisation", "local.yaml")
	requireRefusal(t, "an Organisation", err, "reserved")
	_, err = tryRenderEnvironment(t, "adhar-system", map[string]any{"name": "preview-acme--web-dev", "organisation": "globex", "environment": "dev", "tier": "dev"}, nil)
	requireRefusal(t, "an Environment", err, "reserved")
	_, err = tryRenderGoTemplate(t, tenancyRequest("Project", "preview-acme--web", map[string]any{"name": "preview-acme--web", "organisation": "globex", "team": "web"}), "compositions", "project", "local.yaml")
	requireRefusal(t, "a Project", err, "reserved")
	if _, err := tryRenderEnvironment(t, "adhar-system", map[string]any{"name": "preview-dev", "organisation": "globex", "environment": "dev", "tier": "dev"}, nil); err != nil {
		t.Errorf("a project called `preview` is refused: %v", err)
	}
}

func TestAPullRequestDeploysOnlyInsideItsOrganisationsProject(t *testing.T) {
	docs := renderOrganisationWithPreviews(t, "acme")
	var project map[string]any
	for _, p := range manifestsOfKind(docs, "AppProject") {
		if sgDig(p, "metadata", "name") == "acme.previews" {
			project = p
		}
	}
	if project == nil {
		t.Fatal("no AppProject acme.previews")
	}
	app := previewApp(t, "acme", "previews-acme", "web", "7")
	if sgDig(app, "spec", "project") != "acme.previews" {
		t.Errorf("a preview runs in project %v", sgDig(app, "spec", "project"))
	}
	spec := project["spec"]
	if got := strList(sgDig(spec, "sourceRepos")); !reflect.DeepEqual(got, []string{"http://gitea-http.adhar-system.svc.cluster.local:3000/acme/*"}) {
		t.Errorf("sources %v", got)
	}
	if got := sgList(sgDig(spec, "destinations")); len(got) != 1 || sgDig(got[0], "namespace") != "preview-acme--*" || sgDig(got[0], "server") != "https://kubernetes.default.svc" {
		t.Errorf("destinations %v", got)
	}
	// Absent means everything; empty means nothing.
	if l, ok := sgDig(spec, "clusterResourceWhitelist").([]any); !ok || len(l) != 0 {
		t.Error("a pull request may create cluster-scoped objects: a Namespace labelled for another organisation opens that organisation's credential store")
	}
	// What a project's own AppProject keeps out of a tenant's hands, this does too.
	projectDocs, err := tryRenderGoTemplate(t, tenancyRequest("Project", "shop", map[string]any{"name": "shop", "organisation": "acme", "team": "web"}), "compositions", "project", "local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := sgDig(manifestsOfKind(projectDocs, "AppProject")[0], "spec", "namespaceResourceBlacklist")
	if got := sgDig(spec, "namespaceResourceBlacklist"); want == nil || !reflect.DeepEqual(got, want) {
		t.Errorf("refused kinds %v\nwant the project's %v", got, want)
	}
	for _, raw := range sgList(sgDig(spec, "roles")) {
		for _, p := range strList(sgDig(raw, "policies")) {
			if !strings.Contains(p, ", acme.previews/*, allow") || !strings.HasPrefix(p, "p, proj:acme.previews:"+fmt.Sprint(sgDig(raw, "name"))+", ") {
				t.Errorf("policy %q", p)
			}
			if sgDig(raw, "name") == "member" && !strings.Contains(p, ", get, ") {
				t.Errorf("a member may do more than look: %q", p)
			}
		}
	}
	for _, o := range strList(sgDig(app, "spec", "syncPolicy", "syncOptions")) {
		if strings.HasPrefix(o, "CreateNamespace") {
			t.Error("the tenant's Application would create its namespace without the platform's labels")
		}
	}
}

func TestAPreviewNamespaceIsThePlatformsToDescribe(t *testing.T) {
	app := previewApp(t, "ac-me", "preview-namespaces-ac-me", "web", "7")
	if sgDig(app, "spec", "source", "repoURL") != "http://gitea-http.adhar-system.svc.cluster.local:3000/adhar/packages" {
		t.Errorf("the namespace comes from %v", sgDig(app, "spec", "source", "repoURL"))
	}
	src := filepath.Join(stackPackagesDir(t), filepath.FromSlash(fmt.Sprint(sgDig(app, "spec", "source", "path"))))
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	objs := buildPreview(t, dir, sgDig(app, "spec", "source", "kustomize").(map[string]any))
	ns := "preview-ac-me--web-7"
	l, _ := sgDig(objs["Namespace//"+ns], "metadata", "labels").(map[string]any)
	if !reflect.DeepEqual(l, map[string]any{"adhar.io/organisation": "ac-me", "adhar.io/plane": "preview", "adhar.io/preview": "true"}) {
		t.Errorf("namespace labels %v", l)
	}
	raw, _ := json.Marshal(objs)
	if strings.Contains(strings.ReplaceAll(string(raw), "adhar.io/organisation", ""), "organisation") {
		t.Errorf("a placeholder survived: %s", raw)
	}
	for _, o := range objs {
		if o["kind"] != "Namespace" && sgDig(o, "metadata", "namespace") != ns {
			t.Errorf("%v lands in %v", o["kind"], sgDig(o, "metadata", "namespace"))
		}
	}
	// The Secret an environment of the organisation pulls with, read the same way.
	es := objs["ExternalSecret/"+ns+"/harbor-dockercfg"]
	docs, err := tryRenderEnvironment(t, "adhar-system", map[string]any{"name": "shop-dev", "organisation": "ac-me", "project": "shop", "environment": "dev", "tier": "dev"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range manifestsOfKind(docs, "ExternalSecret") {
		if sgDig(e, "metadata", "name") == "harbor-dockercfg" {
			found = true
			a, _ := json.Marshal(e["spec"])
			b, _ := json.Marshal(es["spec"])
			if string(a) != string(b) {
				t.Errorf("a preview pulls with\n%s\nan environment with\n%s", b, a)
			}
		}
	}
	if !found {
		t.Fatal("the Environment composes no harbor-dockercfg to compare with")
	}
	for name, want := range map[string][2]string{"org-admin": {"admin", "oidc:org-ac-me-admin"}, "org-member": {"view", "oidc:org-ac-me"}} {
		rb := objs["RoleBinding/"+ns+"/"+name]
		if sgDig(rb, "roleRef", "name") != want[0] || sgDig(rb, "subjects", 0, "name") != want[1] {
			t.Errorf("%s binds %v to %v", name, sgDig(rb, "subjects", 0, "name"), sgDig(rb, "roleRef", "name"))
		}
	}
	if from := sgList(sgDig(objs["NetworkPolicy/"+ns+"/default-deny"], "spec", "ingress", 0, "from")); len(from) != 2 ||
		sgDig(from[1], "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "adhar-system" {
		t.Errorf("who may connect to a preview: %v", from)
	}
	if objs["CiliumNetworkPolicy/"+ns+"/allow-gateway"] == nil {
		t.Error("the Gateway cannot reach a preview: every URL answers 503")
	}
	// And the store answers there, for this organisation's namespaces only.
	for _, s := range manifestsOfKind(renderOrganisationWithPreviews(t, "ac-me"), "ClusterSecretStore") {
		ex := sgList(sgDig(s, "spec", "conditions", 0, "namespaceSelector", "matchExpressions"))
		got := map[string][]string{}
		for _, e := range ex {
			got[fmt.Sprint(sgDig(e, "key"))] = strList(sgDig(e, "values"))
		}
		if want := map[string][]string{"adhar.io/organisation": {"ac-me"}, "adhar.io/plane": {"workload", "preview"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("store %v answers namespaces with %v", sgDig(s, "metadata", "name"), got)
		}
	}
}

// What the organisation's overlay deploys: its own build of this commit, at this
// preview's hostname, and no Namespace.
func TestAPreviewDeploysThePullRequestsImage(t *testing.T) {
	const harbor = "harbor-core.adhar-system.svc.cluster.local/"
	sha := strings.Repeat("ab", 20)
	for _, c := range []struct{ image, want string }{
		{harbor + "acme/web:latest", harbor + "acme/web:" + sha},
		{harbor + "library/web:latest", harbor + "acme/web:" + sha},
		{harbor + "library/webhook:1", harbor + "library/webhook:1"},
	} {
		dir := t.TempDir()
		mustWrite(t, filepath.Join(dir, "kustomization.yaml"), "resources: [all.yaml]\n")
		mustWrite(t, filepath.Join(dir, "all.yaml"), `apiVersion: v1
kind: Namespace
metadata: {name: web, labels: {adhar.io/organisation: globex}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec: {template: {spec: {containers: [{name: web, image: "`+c.image+`"}]}}}
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: web}
spec: {hostnames: [web.adhar.localtest.me]}
`)
		app := previewApp(t, "acme", "previews-acme", "web", "7")
		objs := buildPreview(t, dir, sgDig(app, "spec", "source", "kustomize").(map[string]any))
		ns := "preview-acme--web-7"
		if len(objs) != 2 {
			t.Errorf("deploys %d objects; the overlay's Namespace must go, the rest stay", len(objs))
		}
		if got := sgDig(objs["Deployment/"+ns+"/web"], "spec", "template", "spec", "containers", 0, "image"); got != c.want {
			t.Errorf("%s deploys %v, want %s", c.image, got, c.want)
		}
		if got := strList(sgDig(objs["HTTPRoute/"+ns+"/web"], "spec", "hostnames")); !reflect.DeepEqual(got, []string{"acme--web-pr-7.hub.example.com"}) {
			t.Errorf("served at %v", got)
		}
		if sgDig(app, "spec", "source", "targetRevision") != sha || sgDig(app, "spec", "source", "path") != "preview" {
			t.Errorf("source %v", sgDig(app, "spec", "source"))
		}
	}
}

func TestATenantsPullRequestIsBuiltLikeItsPush(t *testing.T) {
	squash := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	platform := squash(listenerFilter(t, appCIManifest, "app-ci", "pr-preview-build"))
	i, j := strings.Index(platform, "!(body.repository.name in ["), strings.Index(platform, "body.pull_request.labels.exists")
	want := platform
	if i >= 0 && i < j {
		want = platform[:i] + platform[j:]
	}
	want = strings.Replace(want, "== 'adhar'", "== 'acme'", 1)
	if got := squash(tenantPRFilter(t, "acme")); got != want {
		t.Errorf("the tenant filter is\n  %s\nand pr-preview-build's, for that owner and without the platform's exclusions,\n  %s", got, want)
	}

	tr := prTriggers(renderOrganisationWithPreviews(t, "acme"))[0]
	el := findDoc(t, docsOf(t, appCIManifest), "EventListener", "app-ci")
	for k, v := range sgDig(el, "spec", "labelSelector", "matchLabels").(map[string]any) {
		if sgDig(tr, "metadata", "labels", k) != v {
			t.Errorf("el-app-ci does not see the Trigger: %s", k)
		}
	}
	bound := map[string]bool{}
	for _, raw := range sgList(sgDig(tr, "spec", "bindings")) {
		b := raw.(map[string]any)
		if b["ref"] != nil {
			for _, p := range sgList(sgDig(findDoc(t, docsOf(t, appCIManifest), "TriggerBinding", fmt.Sprint(b["ref"])), "spec", "params")) {
				bound[fmt.Sprint(sgDig(p, "name"))] = true
			}
			continue
		}
		bound[fmt.Sprint(b["name"])] = true
		if b["name"] == "organisation" && b["value"] != "acme" {
			t.Errorf("binding organisation = %v; it must be the literal name", b["value"])
		}
	}
	tt := findDoc(t, docsOf(t, tenantsManifest), "TriggerTemplate", fmt.Sprint(sgDig(tr, "spec", "template", "ref")))
	declared := map[string]bool{}
	for _, p := range sgList(sgDig(tt, "spec", "params")) {
		declared[fmt.Sprint(sgDig(p, "name"))] = true
	}
	if !reflect.DeepEqual(bound, declared) {
		t.Errorf("the Trigger binds %v, the template declares %v", bound, declared)
	}

	// The run is a tenant push's run, plus the branch, minus every release step.
	run := sgDig(tt, "spec", "resourcetemplates", 0).(map[string]any)
	params := map[string]string{}
	for _, raw := range sgList(sgDig(run, "spec", "params")) {
		params[fmt.Sprint(sgDig(raw, "name"))] = fmt.Sprint(sgDig(raw, "value"))
	}
	for k, v := range map[string]string{"git-ref": "$(tt.params.git-ref)", "writeback": "false", "tag-latest": "false"} {
		if params[k] != v {
			t.Errorf("param %s = %q, want %q", k, params[k], v)
		}
		delete(params, k)
	}
	push := tenantRunSpec(t)
	for _, raw := range sgList(push["params"]) {
		if params[fmt.Sprint(sgDig(raw, "name"))] != fmt.Sprint(sgDig(raw, "value")) {
			t.Errorf("param %v = %q; a push's run has %v", sgDig(raw, "name"), params[fmt.Sprint(sgDig(raw, "name"))], sgDig(raw, "value"))
		}
		delete(params, fmt.Sprint(sgDig(raw, "name")))
	}
	if len(params) != 0 {
		t.Errorf("params a push's run does not have: %v", params)
	}
	for _, k := range []string{"taskRunTemplate", "taskRunSpecs", "pipelineRef", "timeouts", "workspaces"} {
		if !reflect.DeepEqual(sgDig(run, "spec", k), push[k]) {
			t.Errorf("%s differs from a push's run: unreviewed code must not run with more", k)
		}
	}
	labels := sgDig(run, "metadata", "labels").(map[string]any)
	if labels["adhar.io/app-ci"] != "tenant" || labels["adhar.io/preview"] != "true" || labels["adhar.io/organisation"] != "$(tt.params.organisation)" {
		t.Errorf("run labels %v: the network policy, the catch-up and the Console read them", labels)
	}
	if n := fmt.Sprint(sgDig(prTriggers(renderOrganisationWithPreviews(t, strings.Repeat("a", 40)))[0], "metadata", "name")); len(n) > 63 {
		t.Errorf("Trigger name %s is %d characters", n, len(n))
	}
}
