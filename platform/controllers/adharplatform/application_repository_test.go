package adharplatform

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"
)

// Every Application composes a Repository for what it is built and deployed
// from (2026-11-27): live, four Applications existed and not one Repository, so
// the Gitea repo, the app-ci org webhook and the Harbor project were whatever
// the console scaffolder happened to have made — an Application written by hand
// or pointing at another organisation got none of them, and its first push
// built nothing.

func TestTheRepositoryStepIsIdenticalInEveryApplicationComposition(t *testing.T) {
	ref := compositionStepTemplate(t, appCompositions[0], "repository")
	if ref == "" {
		t.Fatalf("%s has no `repository` step", appCompositions[0])
	}
	for _, f := range appCompositions[1:] {
		got := compositionStepTemplate(t, f, "repository")
		if got == "" {
			t.Errorf("%s has no `repository` step: an Application selecting it would never get its Repository", f)
		} else if got != ref {
			t.Errorf("%s's `repository` step differs from %s's; the copies must stay identical", f, appCompositions[0])
		}
	}
}

// executeTemplate renders a go-templating source the way the function does
// (protojson numbers are float64) and splits the documents.
func executeTemplate(t *testing.T, src string, req map[string]any) []map[string]any {
	t.Helper()
	tpl, err := template.New("step").Funcs(sprig.TxtFuncMap()).Parse(src)
	if err != nil {
		t.Fatalf("template does not parse: %v", err)
	}
	raw, _ := json.Marshal(req)
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	var out bytes.Buffer
	if err := tpl.Execute(&out, in); err != nil {
		t.Fatalf("template does not render: %v", err)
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
	return docs
}

// renderAppRepository runs the `repository` step for an Application with the
// given source and parameters; projectRegistry != "" means a multienv
// Application whose Project has been observed with that image registry, and
// "-" one whose Project has not been observed yet.
func renderAppRepository(t *testing.T, file, repoURL, extra, projectRegistry string) (repo map[string]any, cond map[string]any) {
	t.Helper()
	xr := fromYAML(t, `
apiVersion: platform.adhar.io/v1alpha1
kind: Application
metadata: {name: shopfront, namespace: adhar-system}
spec:
  parameters:
    project: shop
    source: {repoURL: "`+repoURL+`"}
`+extra)
	observed, desired := map[string]any{}, map[string]any{}
	if projectRegistry != "" {
		desired["project"] = map[string]any{"resource": map[string]any{}}
		if projectRegistry != "-" {
			observed["project"] = map[string]any{"resource": map[string]any{"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": map[string]any{
				"organisation": "acme", "team": "payments", "imageRegistry": projectRegistry,
			}}}}}}
		}
	}
	docs := executeTemplate(t, compositionStepTemplate(t, file, "repository"), map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": xr}, "resources": observed},
		"desired":  map[string]any{"resources": desired},
	})
	for _, d := range docs {
		switch d["kind"] {
		case "Repository":
			repo = d
		case "ClaimConditions":
			cs, _ := d["conditions"].([]any)
			for _, c := range cs {
				if m, _ := c.(map[string]any); m["type"] == "RepositoryReady" {
					cond = m
				}
			}
		}
	}
	if cond == nil {
		t.Errorf("%s: the repository step reports no RepositoryReady condition", file)
	}
	return repo, cond
}

func TestEveryApplicationComposesARepositoryForItsSource(t *testing.T) {
	for _, f := range appCompositions {
		registry := ""
		if f == "argocd-multienv.yaml" {
			registry = "harbor-core.adhar-system.svc.cluster.local/library"
		}
		// The console hands over the PUBLIC clone URL; the CLI may hand the in-cluster one.
		for _, url := range []string{
			"https://gitea.platform.example.io/acme/shop-frontend.git",
			"http://gitea-http.adhar-system.svc.cluster.local:3000/acme/shop-frontend",
		} {
			repo, _ := renderAppRepository(t, f, url, "", registry)
			if repo == nil {
				t.Fatalf("%s: an Application on the platform's Gitea (%s) composes no Repository", f, url)
			}
			if dig(repo, "metadata", "name") != "shopfront" || dig(repo, "metadata", "namespace") != "adhar-system" {
				t.Errorf("%s: Repository is %v/%v, want the Application's own name and namespace", f, dig(repo, "metadata", "namespace"), dig(repo, "metadata", "name"))
			}
			p, _ := dig(repo, "spec", "parameters").(map[string]any)
			if p["name"] != "shop-frontend" || p["organisation"] != "acme" {
				t.Errorf("%s: Repository names %v/%v; the Gitea repository is the one in source.repoURL (%s), not the application's name", f, p["organisation"], p["name"], url)
			}
			if dig(p, "git", "enabled") != true || dig(p, "ci", "webhook") != true {
				t.Errorf("%s: git=%v webhook=%v; a platform-hosted source needs both", f, dig(p, "git"), dig(p, "ci"))
			}
			if dig(p, "container", "enabled") != true || dig(p, "container", "project") != "library" || dig(p, "container", "image") != "shopfront" {
				t.Errorf("%s: container = %v; the image is <registry>/library/shopfront", f, p["container"])
			}
			if dig(p, "container", "public") != true {
				t.Error("the Harbor project must be created public: nodes pull platform images without credentials")
			}
			ann, _ := dig(repo, "metadata", "annotations").(map[string]any)
			if ann["gotemplating.fn.crossplane.io/ready"] != "True" {
				t.Errorf("%s: the Repository would hold the Application unready while Harbor is down", f)
			}
		}

		// Source elsewhere: no Gitea half, but the image still needs its project.
		repo, _ := renderAppRepository(t, f, "https://github.com/acme/shop-frontend.git", "", registry)
		if repo == nil || dig(repo, "spec", "parameters", "git", "enabled") != false || dig(repo, "spec", "parameters", "container", "enabled") != true {
			t.Errorf("%s: a GitHub source with a platform image renders %v; want git disabled, Harbor enabled", f, repo)
		}
		// Neither on the platform: nothing to provision.
		if repo, cond := renderAppRepository(t, f, "https://github.com/acme/shop-frontend.git",
			"    image: {repository: ghcr.io/acme/shopfront}\n", registry); repo != nil || cond["status"] != "True" {
			t.Errorf("%s: an all-external application renders %v (condition %v); want no Repository and a True condition", f, repo, cond)
		}
	}
}

func TestAProjectsOwnRegistryNamesTheHarborProject(t *testing.T) {
	repo, _ := renderAppRepository(t, "argocd-multienv.yaml", "https://gitea.example.io/acme/shopfront.git", "",
		"harbor-core.adhar-system.svc.cluster.local/team-payments")
	if dig(repo, "spec", "parameters", "container", "project") != "team-payments" {
		t.Errorf("Harbor project %v; the project's imageRegistry names it", dig(repo, "spec", "parameters", "container", "project"))
	}
	if dig(repo, "spec", "parameters", "organisationLabel") != "acme" || dig(repo, "spec", "parameters", "team") != "payments" {
		t.Errorf("ownership labels %v/%v; they come from the project", dig(repo, "spec", "parameters", "organisationLabel"), dig(repo, "spec", "parameters", "team"))
	}
	// Before the project is observed its registry is unknown: rendering then would
	// create a `library` project for an application that pushes somewhere else.
	repo, cond := renderAppRepository(t, "argocd-multienv.yaml", "https://gitea.example.io/acme/shopfront.git", "", "-")
	if repo != nil || cond["reason"] != "WaitingForProject" {
		t.Errorf("rendered %v (condition %v) before the project published its registry", repo, cond)
	}
}

// ── the Repository composition ──

func renderRepository(t *testing.T, params string, observed map[string]any) []map[string]any {
	t.Helper()
	xr := fromYAML(t, `
apiVersion: platform.adhar.io/v1alpha1
kind: Repository
metadata: {name: payments-api, namespace: team-payments}
spec:
  parameters:
`+params)
	if observed == nil {
		observed = map[string]any{}
	}
	return renderGoTemplate(t, map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": xr}, "resources": observed},
		"desired":  map[string]any{"resources": map[string]any{}},
	}, "compositions", "repository", "local.yaml")
}

const repositoryParams = `    organisation: acme
    description: "Payment's API"
    container: {enabled: true, quotaGB: -1}
    packages: {enabled: true, formats: [npm]}
`

func repositoryJobObject(t *testing.T, docs []map[string]any) (obj, job map[string]any) {
	t.Helper()
	for _, d := range docs {
		if d["kind"] == "Object" {
			if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m["kind"] == "Job" {
				if obj != nil {
					t.Fatal("more than one provisioning Job")
				}
				obj, job = d, m
			}
		}
	}
	if obj == nil {
		t.Fatal("the Repository composes no provisioning Job")
	}
	return obj, job
}

func TestTheRepositoryJobRunsWhereItsCredentialsAre(t *testing.T) {
	_, job := repositoryJobObject(t, renderRepository(t, repositoryParams, nil))
	if dig(job, "metadata", "namespace") != "adhar-system" {
		t.Errorf("the Job runs in %v; gitea-credential, harbor-core and nexus-credentials exist only in adhar-system, so beside a team's Repository it could never start", dig(job, "metadata", "namespace"))
	}
	if _, ttl := dig(job, "spec").(map[string]any)["ttlSecondsAfterFinished"]; ttl {
		t.Error("the Job is TTL-deleted; Crossplane would recreate it and run it again every time")
	}
}

func TestTheRepositoryProvisionsOnlyWhatIsMissing(t *testing.T) {
	_, job := repositoryJobObject(t, renderRepository(t, repositoryParams, nil))
	c := firstContainer(t, job)
	script := strings.Join(toStrings(c["args"]), "\n")
	f := filepath.Join(t.TempDir(), "provision.sh")
	if err := os.WriteFile(f, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", f).CombinedOutput(); err != nil {
		t.Fatalf("the provisioning script is not valid sh: %v\n%s", err, out)
	}
	// Each create is preceded by the lookup that decides whether it is needed.
	for _, pair := range [][2]string{
		{`status $GAUTH "$API/orgs/$ORG")`, `-X POST "$API/orgs"`},
		{`status $GAUTH "$API/repos/$ORG/$REPO")`, `-X POST "$API/orgs/$ORG/repos"`},
		{`"$API/orgs/$ORG/hooks?limit=50")`, `-X POST "$API/orgs/$ORG/hooks"`},
		{`-I "https://harbor-core.adhar-system.svc.cluster.local/api/v2.0/projects?project_name=$HARBOR_PROJECT"`, `-X POST "https://harbor-core.adhar-system.svc.cluster.local/api/v2.0/projects"`},
		{`/service/rest/v1/repositories/$PACKAGES-npm")`, `/service/rest/v1/repositories/npm/hosted"`},
	} {
		look, create := strings.Index(script, pair[0]), strings.Index(script, pair[1])
		if look < 0 || create < 0 || look > create {
			t.Errorf("the script does not look up before creating: %q (at %d) must precede %q (at %d)", pair[0], look, pair[1], create)
		}
	}
	// The one PUT allowed is the additive, idempotent grant of THIS repository to
	// its organisation's delivery team (the Kargo bot's only way to reach it);
	// everything else may only be created.
	const grant = `-X PUT "$API/teams/$TEAM_ID/repos/$ORG/$REPO"`
	if !strings.Contains(script, grant) {
		t.Error("the repository is not granted to its organisation's delivery team; Kargo's bot (which holds no repositories by default) could not push its promotions")
	}
	// The second additive grant: the OWNING team's Gitea team gets this repository
	// too (2026-12-02), or the team's members could not reach their own code.
	rest := strings.Replace(strings.Replace(script, grant, "", 1), `-X PUT "$API/teams/$OWN_ID/repos/$ORG/$REPO"`, "", 1)
	if strings.Contains(rest, "DELETE") || strings.Contains(rest, "-X PUT") || strings.Contains(rest, "-X PATCH") {
		t.Error("the script changes or deletes something that exists; it may only create what is missing")
	}
	env := envOf(c)
	var harbor struct {
		StorageLimit float64 `json:"storage_limit"`
	}
	if err := json.Unmarshal([]byte(env["HARBOR_PAYLOAD"]), &harbor); err != nil || harbor.StorageLimit != -1 {
		t.Errorf("quotaGB -1 renders %s; Harbor's unlimited is -1 bytes, not -1 GiB", env["HARBOR_PAYLOAD"])
	}
	if env["ORG"] != "acme" || env["REPO"] != "payments-api" || env["HARBOR_PROJECT"] != "acme" {
		t.Errorf("ORG=%q REPO=%q HARBOR_PROJECT=%q", env["ORG"], env["REPO"], env["HARBOR_PROJECT"])
	}
}

// The webhook is the one app-ci listens on: the supply-chain package registers it
// on `adhar` only, so the Repository is what gives every other organisation a build.
func TestTheRepositoryRegistersTheAppCIListener(t *testing.T) {
	_, job := repositoryJobObject(t, renderRepository(t, repositoryParams, nil))
	got := envOf(firstContainer(t, job))["CI_LISTENER"]
	appCI := readStackFile(t, "application/adhar-supply-chain/manifests/70-app-ci.yaml")
	if got == "" || !strings.Contains(appCI, "EL="+got+"\n") {
		t.Errorf("the Repository registers %q, which is not the EL the app-ci package registers", got)
	}
	if !strings.Contains(envOf(firstContainer(t, job))["HOOK_PAYLOAD"], `"push"`) {
		t.Error("the webhook does not deliver push events")
	}
	// Disabled git means no Gitea calls at all.
	_, job = repositoryJobObject(t, renderRepository(t, "    git: {enabled: false}\n", nil))
	if s := strings.Join(toStrings(firstContainer(t, job)["args"]), "\n"); strings.Contains(s, "$API/orgs") {
		t.Error("git.enabled: false still talks to Gitea")
	}
}

func TestTheRepositoryIsReadyOnlyOnceItsJobSucceeded(t *testing.T) {
	obj, _ := repositoryJobObject(t, renderRepository(t, repositoryParams, nil))
	ann, _ := dig(obj, "metadata", "annotations").(map[string]any)
	if ann["gotemplating.fn.crossplane.io/ready"] != "False" {
		t.Errorf("before the Job ran the Object reads ready=%v", ann["gotemplating.fn.crossplane.io/ready"])
	}
	res, _ := ann["gotemplating.fn.crossplane.io/composition-resource-name"].(string)
	done := renderRepository(t, repositoryParams, map[string]any{
		res: map[string]any{"resource": map[string]any{"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": map[string]any{"succeeded": 1}}}}}},
	})
	obj, _ = repositoryJobObject(t, done)
	if dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "True" {
		t.Error("the Object stays unready after its Job succeeded; a Job has no Ready condition, so the Repository would never be Ready")
	}
	for _, d := range done {
		if d["kind"] == "Secret" && dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "True" {
			t.Error("the connection Secret has no ready annotation; a Secret has no Ready condition and would hold the Repository unready for ever")
		}
	}
}

func TestTheRepositoryJobIsNamedByItsDeclaration(t *testing.T) {
	name := func(params string) (string, string) {
		obj, job := repositoryJobObject(t, renderRepository(t, params, nil))
		return toStr(dig(job, "metadata", "name")), toStr(dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name"))
	}
	a, ra := name(repositoryParams)
	if b, _ := name(repositoryParams); a != b {
		t.Errorf("the same declaration renders %q and %q; an unchanged declaration must run once", a, b)
	}
	c, rc := name(repositoryParams + "    ci: {webhook: false}\n")
	if c == a || rc == ra {
		t.Error("a changed declaration keeps the Job (or its resource) name: the Job is immutable and would never run the change, and the old one would not be garbage-collected")
	}
	if len(a) > 63 {
		t.Errorf("Job name %q is longer than 63 characters", a)
	}
}
