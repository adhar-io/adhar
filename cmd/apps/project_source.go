package apps

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// repoExistsFunc reports whether owner/repo exists in the platform Gitea.
type repoExistsFunc func(owner, repo string) (bool, error)

// projectSourceRepo puts an Application's source in its project's own Gitea
// organisation. A project created since 2026-12-31 holds its repositories in a
// Gitea organisation named after it (status.giteaOrganisation), but a source
// written as <gitea>/<the project's organisation>/<repo> (the platform's
// `adhar` for most) made the Application compose its repository there, beside
// every other project's: `adhar application deploy -f` of pariksha's services
// put 22 repositories in `adhar` and none in `pariksha` (2027-01-01).
//
// Only a repository that does not exist yet is moved: one that already holds
// code in the organisation's Gitea stays where it is, and so does a source on
// another host, in another owner, or of a project without an organisation of
// its own. It returns the source to use and whether it changed.
func projectSourceRepo(ctx context.Context, dc dynamic.Interface, exists repoExistsFunc, project, repoURL string) (string, bool, error) {
	if project == "" || repoURL == "" {
		return repoURL, false, nil
	}
	u, err := url.Parse(repoURL)
	if err != nil || u.Host == "" || !isPlatformGiteaHost(u.Hostname()) {
		return repoURL, false, nil
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return repoURL, false, nil
	}
	owner, repo := parts[0], strings.TrimSuffix(parts[1], ".git")

	obj, err := dc.Resource(projectGVR).Namespace(globals.AdharSystemNamespace).Get(ctx, project, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return repoURL, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading which Gitea organisation holds project %q: %w", project, err)
	}
	giteaOrg, _, _ := unstructured.NestedString(obj.Object, "status", "giteaOrganisation")
	org, _, _ := unstructured.NestedString(obj.Object, "status", "organisation")
	if org == "" {
		org, _, _ = unstructured.NestedString(obj.Object, "spec", "parameters", "organisation")
	}
	if org == "" {
		org = globals.GiteaPlatformOrg
	}
	if giteaOrg == "" || owner == giteaOrg || owner != org {
		return repoURL, false, nil
	}
	found, err := exists(owner, repo)
	if err != nil {
		return "", false, fmt.Errorf("checking whether %s/%s already exists in the platform Gitea before putting it in project %s's organisation %s: %w", owner, repo, project, giteaOrg, err)
	}
	if found {
		return repoURL, false, nil
	}
	u.Path = "/" + giteaOrg + "/" + parts[1]
	return u.String(), true, nil
}

// isPlatformGiteaHost: the platform Gitea's public host (gitea.<domain>) or its
// in-cluster Service.
func isPlatformGiteaHost(host string) bool {
	return strings.HasPrefix(host, "gitea.") || host == "gitea-http.adhar-system.svc.cluster.local"
}

// giteaRepoExists asks the platform Gitea, as its admin, whether owner/repo
// exists.
func giteaRepoExists(ctx context.Context) repoExistsFunc {
	return func(owner, repo string) (bool, error) {
		gc, err := newGiteaClient(ctx)
		if err != nil {
			return false, err
		}
		_, resp, err := gc.GetRepo(owner, repo)
		if err == nil {
			return true, nil
		}
		if resp != nil && resp.StatusCode == 404 {
			return false, nil
		}
		return false, err
	}
}

// placeInProjectGitea rewrites an Application's spec.parameters.source.repoURL
// with projectSourceRepo and says so.
func placeInProjectGitea(ctx context.Context, dc dynamic.Interface, exists repoExistsFunc, app *unstructured.Unstructured) error {
	project, _, _ := unstructured.NestedString(app.Object, "spec", "parameters", "project")
	src, _, _ := unstructured.NestedString(app.Object, "spec", "parameters", "source", "repoURL")
	moved, changed, err := projectSourceRepo(ctx, dc, exists, project, src)
	if err != nil || !changed {
		return err
	}
	if err := unstructured.SetNestedField(app.Object, moved, "spec", "parameters", "source", "repoURL"); err != nil {
		return err
	}
	logger.Info(fmt.Sprintf("▸ Source %s goes in project %s's own Gitea organisation: %s", src, project, moved))
	return nil
}
