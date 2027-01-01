package apps

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func sourceProject(name, org, giteaOrg string) *unstructured.Unstructured {
	status := map[string]interface{}{"organisation": org}
	if giteaOrg != "" {
		status["giteaOrganisation"] = giteaOrg
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "platform.adhar.io/v1alpha1",
		"kind":       "Project",
		"metadata":   map[string]interface{}{"name": name, "namespace": "adhar-system"},
		"spec":       map[string]interface{}{"parameters": map[string]interface{}{"organisation": org}},
		"status":     status,
	}}
}

// pariksha (organisation adhar, Gitea organisation pariksha) had its services'
// files name https://gitea.<host>/adhar/<svc>.git; every one of them composed
// its repository in `adhar` (2027-01-01).
func TestAnApplicationSourceGoesInItsProjectsGiteaOrganisation(t *testing.T) {
	dc := fakeCluster(sourceProject("pariksha", "adhar", "pariksha"), sourceProject("legacy", "adhar", ""),
		sourceProject("shop", "acme", "shop"))
	existing := map[string]bool{"adhar/billing": true}
	exists := func(owner, repo string) (bool, error) { return existing[owner+"/"+repo], nil }

	for _, c := range []struct {
		name, project, in, want string
		changed                 bool
	}{
		{"new repository in the organisation's Gitea moves to the project's", "pariksha",
			"https://gitea.hub.adhar.io/adhar/question-bank.git", "https://gitea.hub.adhar.io/pariksha/question-bank.git", true},
		{"the in-cluster Service host too", "pariksha",
			"http://gitea-http.adhar-system.svc.cluster.local:3000/adhar/taxonomy", "http://gitea-http.adhar-system.svc.cluster.local:3000/pariksha/taxonomy", true},
		{"a tenant project's organisation too", "shop",
			"https://gitea.hub.adhar.io/acme/cart.git", "https://gitea.hub.adhar.io/shop/cart.git", true},
		{"a repository that already holds code stays", "pariksha",
			"https://gitea.hub.adhar.io/adhar/billing.git", "https://gitea.hub.adhar.io/adhar/billing.git", false},
		{"already in the project's organisation", "pariksha",
			"https://gitea.hub.adhar.io/pariksha/web.git", "https://gitea.hub.adhar.io/pariksha/web.git", false},
		{"another owner is the author's choice", "pariksha",
			"https://gitea.hub.adhar.io/someone/web.git", "https://gitea.hub.adhar.io/someone/web.git", false},
		{"another host", "pariksha",
			"https://github.com/adhar/web.git", "https://github.com/adhar/web.git", false},
		{"a project without a Gitea organisation of its own", "legacy",
			"https://gitea.hub.adhar.io/adhar/web.git", "https://gitea.hub.adhar.io/adhar/web.git", false},
		{"a project that does not exist yet", "missing",
			"https://gitea.hub.adhar.io/adhar/web.git", "https://gitea.hub.adhar.io/adhar/web.git", false},
	} {
		got, changed, err := projectSourceRepo(context.Background(), dc, exists, c.project, c.in)
		if err != nil || got != c.want || changed != c.changed {
			t.Errorf("%s: projectSourceRepo(%s, %s) = %q, %v, %v; want %q, %v", c.name, c.project, c.in, got, changed, err, c.want, c.changed)
		}
	}

	// An unanswerable existence check must not guess: moving a repository that
	// does hold code would point Argo CD at an empty one.
	failing := func(string, string) (bool, error) { return false, errors.New("gitea down") }
	if _, _, err := projectSourceRepo(context.Background(), dc, failing, "pariksha", "https://gitea.hub.adhar.io/adhar/x.git"); err == nil {
		t.Error("a failed existence check was treated as 'absent'")
	}

	// And the Application object itself is rewritten.
	app := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"parameters": map[string]interface{}{
		"project": "pariksha",
		"source":  map[string]interface{}{"repoURL": "https://gitea.hub.adhar.io/adhar/question-bank.git", "path": "deploy"},
	}}}}
	if err := placeInProjectGitea(context.Background(), dc, exists, app); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(app.Object, "spec", "parameters", "source", "repoURL"); got != "https://gitea.hub.adhar.io/pariksha/question-bank.git" {
		t.Errorf("Application source after placement = %q", got)
	}
}
