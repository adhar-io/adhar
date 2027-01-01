package repo

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A Repository's Gitea repository is where its status says, once the
// composition wrote it there (2026-12-25).
func TestAPushGoesWhereTheRepositoryStatusSays(t *testing.T) {
	obj := repositoryXR("question-bank", "adhar-system", "http://gitea-http.adhar-system.svc.cluster.local:3000/anvita/question-bank.git")
	got, err := targetOf(obj)
	if err != nil {
		t.Fatal(err)
	}
	if got != (pushTarget{Org: "anvita", Repo: "question-bank", Branch: "main"}) {
		t.Errorf("target %+v", got)
	}

	_ = unstructured.SetNestedField(obj.Object, "trunk", "spec", "parameters", "defaultBranch")
	if got, _ := targetOf(obj); got.Branch != "trunk" {
		t.Errorf("branch %q: the repository's default branch is trunk", got.Branch)
	}

	pending := repositoryXR("web", "shop-dev", "")
	if _, err := targetOf(pending); err == nil || !strings.Contains(err.Error(), "not provisioned") {
		t.Errorf("a repository without a clone URL yet: %v", err)
	}
	provisioning := repositoryXR("api", "shop-dev", "http://gitea/acme/api.git")
	_ = unstructured.SetNestedSlice(provisioning.Object, []interface{}{map[string]interface{}{"type": "Ready", "status": "False"}}, "status", "conditions")
	if _, err := targetOf(provisioning); err == nil {
		t.Error("pushed while the repository's Job had not created it yet (clone URL known, not Ready)")
	}
	imagesOnly := repositoryXR("images", "shop-dev", "http://gitea/acme/images.git")
	_ = unstructured.SetNestedField(imagesOnly.Object, false, "spec", "parameters", "git", "enabled")
	if _, err := targetOf(imagesOnly); err == nil {
		t.Error("pushed to a repository that asked for no Git repository")
	}
	odd := repositoryXR("odd", "shop-dev", "http://gitea/odd.git")
	if _, err := targetOf(odd); err == nil {
		t.Error("accepted a clone URL that names no organisation")
	}
}

// Only who may read the organisation's delivery bot may push, and the
// platform's own repositories are not pushed to.
func TestThePushIsTheOrganisationsDeliveryBot(t *testing.T) {
	client := fakeClient(deliverySecret("anvita", "delivery-anvita", "s3cret"))
	user, pass, err := deliveryCredential(context.Background(), client, "anvita", "shop")
	if err != nil {
		t.Fatal(err)
	}
	if user != "delivery-anvita" || pass != "s3cret" {
		t.Errorf("credential %q/%q", user, pass)
	}
	if _, _, err := deliveryCredential(context.Background(), client, "globex", "shop"); err == nil || !strings.Contains(err.Error(), "tenant-globex-delivery") {
		t.Errorf("an organisation whose bot the caller cannot read: %v", err)
	}
	// The platform organisation has a delivery bot of its own for the applications requested in it
	// (their images go to library/<name>), but what adhar upgrade writes is never pushed to.
	platform := fakeClient(deliverySecret("adhar", "delivery-adhar", "p4ss"))
	if user, _, err := deliveryCredential(context.Background(), platform, "adhar", "question-bank"); err != nil || user != "delivery-adhar" {
		t.Errorf("an application requested in the platform organisation: %q, %v", user, err)
	}
	for _, repo := range []string{"packages", "environments", "adhar-templates", "templates", "adhar", "adhar-kit", "adhar-ui", "performance-tests"} {
		if _, _, err := deliveryCredential(context.Background(), platform, "adhar", repo); err == nil || !strings.Contains(err.Error(), "adhar upgrade") {
			t.Errorf("the platform's own repository %s: %v", repo, err)
		}
	}
	if _, _, err := deliveryCredential(context.Background(), client, "globex", "packages"); err == nil || strings.Contains(err.Error(), "adhar upgrade") {
		t.Errorf("a tenant's repository named like a platform one is the tenant's: %v", err)
	}
	empty := deliverySecret("acme", "", "x")
	if _, _, err := deliveryCredential(context.Background(), fakeClient(empty), "acme", "shop"); err == nil {
		t.Error("a secret without gitUsername was accepted")
	}
}

// A project's own Gitea organisation is pushed to by its tenancy organisation's
// bot, which the project composition put in that organisation's delivery team:
// it has no bot of its own (pariksha/<repo> of organisation adhar, 2027-01-01).
func TestAProjectsGiteaOrganisationIsPushedByItsOrganisationsBot(t *testing.T) {
	project := func(name, gitea, org string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Project",
			"metadata": map[string]interface{}{"name": name, "namespace": "adhar-system"},
			"spec":     map[string]interface{}{"parameters": map[string]interface{}{"organisation": org}},
		}}
		if gitea != "" {
			_ = unstructured.SetNestedField(obj.Object, gitea, "status", "giteaOrganisation")
		}
		return obj
	}
	client := fakeClient(
		project("pariksha", "pariksha", "adhar"), // its own Gitea organisation
		project("legacy", "adhar", "adhar"),      // created before 2026-12-31: repositories in adhar
		project("acme", "acme", "acme"),          // named after its organisation
		project("pending", "", "globex"),         // status not written yet
		deliverySecret("adhar", "delivery-adhar", "p4ss"),
	)
	for owner, want := range map[string]string{
		"pariksha": "adhar", "legacy": "legacy", "acme": "acme", "pending": "pending", "anvita": "anvita", "adhar": "adhar",
	} {
		got, err := deliveryOrganisation(context.Background(), client, owner)
		if err != nil || got != want {
			t.Errorf("owner %s: bot of %q (%v), want %q", owner, got, err, want)
		}
	}
	bot, _ := deliveryOrganisation(context.Background(), client, "pariksha")
	if user, _, err := deliveryCredential(context.Background(), client, bot, "question-bank"); err != nil || user != "delivery-adhar" {
		t.Errorf("pariksha/question-bank: %q, %v", user, err)
	}
}

// Gitea is reached on the platform's public host, dialled at the gateway's
// load balancer, as `adhar upgrade` does.
func TestGiteaIsTheSubdomainOfThePlatformHost(t *testing.T) {
	platform := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "AdharPlatform",
		"metadata": map[string]interface{}{"name": "adhar", "namespace": "adhar-system"},
		"spec": map[string]interface{}{"buildCustomization": map[string]interface{}{
			"protocol": "https", "host": "hub.example.io", "ingressHost": "hub.example.io", "port": "443",
			// The live object has more than strings in it.
			"usePathRouting": false, "staticPassword": true,
		}},
	}}
	gateway := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "cilium-gateway-adhar", "namespace": "adhar-system"},
		"spec":     map[string]interface{}{"type": "LoadBalancer"},
		"status":   map[string]interface{}{"loadBalancer": map[string]interface{}{"ingress": []interface{}{map[string]interface{}{"ip": "203.0.113.7"}}}},
	}}
	e, err := giteaEndpoint(context.Background(), fakeClient(platform, gateway))
	if err != nil {
		t.Fatal(err)
	}
	if u := e.repoURL("anvita", "taxonomy"); u != "https://gitea.hub.example.io:443/anvita/taxonomy.git" {
		t.Errorf("url %s", u)
	}
	if e.Resolve != "gitea.hub.example.io:443:203.0.113.7" {
		t.Errorf("resolve %q", e.Resolve)
	}

	// An older cluster's platform under another name, when it is the only one.
	platform.SetName("legacy")
	e, err = giteaEndpoint(context.Background(), fakeClient(platform))
	if err != nil || e.Resolve != "" || e.Host != "hub.example.io" {
		t.Errorf("only platform: %+v, %v", e, err)
	}
	if _, err := giteaEndpoint(context.Background(), fakeClient()); err == nil {
		t.Error("no platform on the context, and no error")
	}
}

func TestKeepPathsStayInsideTheRepository(t *testing.T) {
	got, err := cleanKeep([]string{"automation/", " docs/./adr "})
	if err != nil || strings.Join(got, ",") != "automation,docs/adr" {
		t.Errorf("%v %v", got, err)
	}
	for _, bad := range []string{"../x", "/etc", ".", ".git", ".git/hooks"} {
		if _, err := cleanKeep([]string{bad}); err == nil {
			t.Errorf("--keep %q accepted", bad)
		}
	}
}

// Kargo promotes by rewriting an overlay's images:. A push of the folder,
// which still says latest, must not undo a promotion, and must still bring
// every other change to the overlay.
func TestAPromotedImageSurvivesThePush(t *testing.T) {
	promoted := "namespace: shop-dev\nimages:\n  - name: harbor/acme/api\n    newTag: 1.4.2 # kargo\n    digest: sha256:abc\nresources:\n  - ../../base\n"
	folder := "namespace: shop-dev\nresources:\n  - ../../base\nimages:\n  - name: harbor/acme/api\n    newTag: latest\n\npatches:\n  - target: {kind: Rollout}\n"
	got := string(withImages([]byte(folder), imagesBlock([]byte(promoted))))
	want := "namespace: shop-dev\nresources:\n  - ../../base\nimages:\n  - name: harbor/acme/api\n    newTag: 1.4.2 # kargo\n    digest: sha256:abc\npatches:\n  - target: {kind: Rollout}\n"
	if got != want {
		t.Errorf("merged overlay:\n%s\nwant:\n%s", got, want)
	}
	if string(withImages([]byte("resources: []\n"), imagesBlock([]byte(promoted)))) != "resources: []\n" {
		t.Error("an overlay that dropped images: got it back")
	}
	if string(withImages([]byte(folder), nil)) != folder {
		t.Error("nothing promoted, and the overlay changed")
	}
	if b := imagesBlock([]byte("images:\n  - name: x\n    newTag: \"2\"")); len(b) != 3 {
		t.Errorf("a block at the end of a file without a newline: %q", b)
	}
}

// The credential is in a private config file, sent as a header, and the
// developer's own credential helpers are off for the push.
func TestTheCredentialIsAHeaderInAPrivateConfig(t *testing.T) {
	cfg := string(gitConfig(pushPlan{Username: "delivery-anvita", Password: "s3cret", Resolve: "gitea.h:443:1.2.3.4", Insecure: true}))
	basic := base64.StdEncoding.EncodeToString([]byte("delivery-anvita:s3cret"))
	for _, want := range []string{"extraHeader = Authorization: Basic " + basic, "[credential]\n\thelper =\n", "curloptResolve = gitea.h:443:1.2.3.4", "sslVerify = false"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(string(gitConfig(pushPlan{Username: "u", Password: "p"})), "sslVerify") {
		t.Error("TLS verification is off without --insecure")
	}
	if got := (gitRunner{secret: "s3cret"}).sanitize("fatal: s3cret rejected"); strings.Contains(got, "s3cret") {
		t.Errorf("sanitized output still has the secret: %s", got)
	}
	if verb([]string{"-c", "user.name=x", "commit", "-q"}) != "commit" {
		t.Error("the error names the wrong git command")
	}
}

// End to end against a local repository standing in for Gitea: the folder's
// tree replaces the branch's, ignored files stay behind, the repository's own
// paths and promoted images survive, and nothing is force-pushed.
func TestPushReplacesTheTreeInOneCommit(t *testing.T) {
	isolateGit(t)
	remote := bareRepo(t, map[string]string{
		"README.md":                          "old\n",
		"stale.txt":                          "gone after the push\n",
		"automation/workflow.yaml":           "written by the Console\n",
		"deploy/envs/dev/kustomization.yaml": "images:\n  - name: harbor/acme/api\n    newTag: 1.0.3\nresources:\n  - ../../base\n",
	})
	src := workingCopy(t, map[string]string{
		".gitignore":                         "target/\n",
		"README.md":                          "new\n",
		"target/app.jar":                     "build output\n",
		"automation/workflow.yaml":           "the monorepo's stale copy\n",
		"deploy/envs/dev/kustomization.yaml": "images:\n  - name: harbor/acme/api\n    newTag: latest\nresources:\n  - ../../base\n  - extra.yaml\n",
		"bin/run.sh":                         "#!/bin/sh\n",
	})
	if err := os.Chmod(filepath.Join(src, "bin/run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	plan := pushPlan{URL: "file://" + remote, Branch: "main", Username: "delivery-acme", Password: "s3cret",
		Source: src, Keep: []string{"automation"}, KeepImages: true, SkipCI: true, Destination: "acme/api"}

	dry := plan
	dry.DryRun = true
	res, err := runPush(context.Background(), dry)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Commit != "" || revCount(t, remote) != 1 {
		t.Errorf("dry run: %+v, %d commits", res, revCount(t, remote))
	}

	res, err = runPush(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Commit == "" || revCount(t, remote) != 2 {
		t.Fatalf("push: %+v, %d commits", res, revCount(t, remote))
	}
	files := strings.Fields(gitOut(t, remote, "ls-tree", "-r", "--name-only", "main"))
	if strings.Join(files, " ") != ".gitignore README.md automation/workflow.yaml bin/run.sh deploy/envs/dev/kustomization.yaml" {
		t.Errorf("tree after the push: %v", files)
	}
	if got := gitOut(t, remote, "show", "main:automation/workflow.yaml"); got != "written by the Console\n" {
		t.Errorf("--keep path: %q", got)
	}
	if got := gitOut(t, remote, "show", "main:deploy/envs/dev/kustomization.yaml"); !strings.Contains(got, "newTag: 1.0.3") || !strings.Contains(got, "extra.yaml") {
		t.Errorf("overlay: %s", got)
	}
	if mode := gitOut(t, remote, "ls-tree", "main", "bin/run.sh"); !strings.HasPrefix(mode, "100755") {
		t.Errorf("executable bit lost: %s", mode)
	}
	msg := gitOut(t, remote, "log", "-1", "--format=%an <%ae>|%s", "main")
	if !strings.HasPrefix(msg, "Dev Eloper <dev@example.com>|Publish ") || !strings.HasSuffix(strings.TrimSpace(msg), "[skip ci]") {
		t.Errorf("commit: %s", msg)
	}

	again, err := runPush(context.Background(), plan)
	if err != nil || again.Changed || revCount(t, remote) != 2 {
		t.Errorf("a second push of the same folder: %+v %v", again, err)
	}

	// --allow-empty: nothing changed, yet one commit, so CI runs again.
	rebuild := plan
	rebuild.AllowEmpty = true
	again, err = runPush(context.Background(), rebuild)
	if err != nil || again.Changed || again.Commit == "" || revCount(t, remote) != 3 {
		t.Errorf("--allow-empty: %+v %v, %d commits", again, err, revCount(t, remote))
	}
}

// A repository with no branch yet gets it from the push.
func TestPushToAnEmptyRepositoryCreatesTheBranch(t *testing.T) {
	isolateGit(t)
	remote := t.TempDir()
	run(t, remote, "git", "init", "-q", "--bare")
	src := t.TempDir() // not a working copy: every file but .git
	write(t, src, map[string]string{"main.go": "package main\n", ".git/config": "not copied\n"})
	res, err := runPush(context.Background(), pushPlan{URL: "file://" + remote, Branch: "main", Username: "bot", Password: "p", Source: src, KeepImages: true, Destination: "acme/new"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || strings.TrimSpace(gitOut(t, remote, "ls-tree", "-r", "--name-only", "main")) != "main.go" {
		t.Errorf("%+v", res)
	}
	if author := gitOut(t, remote, "log", "-1", "--format=%an <%ae>", "main"); strings.TrimSpace(author) != "bot <bot@noreply.adhar.local>" {
		t.Errorf("no developer identity, so the bot authors it: %s", author)
	}
}

// A push git reports as refused although the branch is at the commit it made
// (HTTPS sent it twice) is a push that landed; one the branch moved past is not.
func TestAPushThatLandedIsNotAFailure(t *testing.T) {
	isolateGit(t)
	remote := bareRepo(t, map[string]string{"README.md": "old\n"})
	work := t.TempDir()
	run(t, work, "git", "clone", "-q", "file://"+remote, ".")
	write(t, work, map[string]string{"README.md": "new\n"})
	run(t, work, "git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-am", "ours")
	g := gitRunner{secret: "p", config: filepath.Join(t.TempDir(), "gitconfig")}
	if err := os.WriteFile(g.config, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if pushLanded(context.Background(), g, work, "main") {
		t.Fatal("not pushed yet, yet it counts as landed")
	}
	run(t, work, "git", "push", "-q", "origin", "HEAD:refs/heads/main")
	if !pushLanded(context.Background(), g, work, "main") {
		t.Error("the branch is at our commit: the push landed")
	}
	run(t, work, "git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "not pushed")
	if pushLanded(context.Background(), g, work, "main") {
		t.Error("the branch is at another commit than ours: not landed")
	}
}

func TestAFailedPushNamesNoSecret(t *testing.T) {
	isolateGit(t)
	src := t.TempDir()
	write(t, src, map[string]string{"a": "b"})
	_, err := runPush(context.Background(), pushPlan{URL: "file:///nonexistent/s3cret.git", Branch: "main", Username: "bot", Password: "s3cret", Source: src, Destination: "acme/x"})
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error %v", err)
	}
}

// --- fixtures ---

func repositoryXR(name, namespace, cloneURL string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Repository",
		"metadata": map[string]interface{}{"name": name, "namespace": namespace},
		"spec":     map[string]interface{}{"parameters": map[string]interface{}{"git": map[string]interface{}{"enabled": true}}},
	}}
	if cloneURL != "" {
		_ = unstructured.SetNestedField(obj.Object, cloneURL, "status", "cloneURL")
		_ = unstructured.SetNestedSlice(obj.Object, []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}}, "status", "conditions")
	}
	return obj
}

func deliverySecret(org, user, pass string) *unstructured.Unstructured {
	data := map[string]interface{}{"gitPassword": base64.StdEncoding.EncodeToString([]byte(pass))}
	if user != "" {
		data["gitUsername"] = base64.StdEncoding.EncodeToString([]byte(user))
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "tenant-" + org + "-delivery", "namespace": "adhar-system"},
		"data":     data,
	}}
}

func fakeClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		adharPlatformGVR:          "AdharPlatformList",
		servicesGVR:               "ServiceList",
		secretsGVR:                "SecretList",
		helpers.XRGVR("projects"): "ProjectList",
	}, objs...)
}

// isolateGit keeps the developer's own git configuration out of the tests.
func isolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func bareRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	seed := workingCopy(t, files)
	run(t, seed, "git", "add", "-A")
	run(t, seed, "git", "commit", "-qm", "seed")
	bare := filepath.Join(t.TempDir(), "remote.git")
	run(t, "", "git", "clone", "-q", "--bare", seed, bare)
	return bare
}

func workingCopy(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q")
	run(t, dir, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	run(t, dir, "git", "config", "user.name", "Dev Eloper")
	run(t, dir, "git", "config", "user.email", "dev@example.com")
	write(t, dir, files)
	return dir
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func run(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func revCount(t *testing.T, dir string) int {
	return len(strings.Fields(gitOut(t, dir, "rev-list", "main")))
}
