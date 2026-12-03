package get

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"testing"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// `adhar get secrets` prints the Keycloak test users only where they exist: on
// a cluster running the local profile. Elsewhere the config Job never creates
// them (and disables any an older release created), but their passwords are
// still in keycloak-config / keycloak-user2, so printing them would advertise a
// platform-admin credential for an account that must not be usable. The rule is
// the Job's seed_test_users_wanted, read from the same ApplicationSet names.
func TestSeedUsersAreShownOnlyOnTheLocalProfile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		appsets string // the ApplicationSet list the API server returns; "" = unreachable
		want    bool
	}{
		{"local profile", `{"items":[{"metadata":{"name":"helm-charts-local"}}]}`, true},
		{"production profile", `{"items":[{"metadata":{"name":"helm-charts-production"}}]}`, false},
		{"both (mid-switch)", `{"items":[{"metadata":{"name":"helm-charts-local"}},{"metadata":{"name":"helm-charts-production"}}]}`, false},
		{"no platform ApplicationSet", `{"items":[{"metadata":{"name":"preview-environments"}}]}`, false},
		{"only contains -local", `{"items":[{"metadata":{"name":"helm-charts-local-copy"}}]}`, false},
		{"API unreachable", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.appsets == "" || r.URL.Path != "/apis/argoproj.io/v1alpha1/namespaces/adhar-system/applicationsets" {
					http.Error(w, "nope", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.appsets))
			}))
			defer srv.Close()
			cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			in := []SecretEntry{
				{Service: "Keycloak (admin)", Username: "adhar-admin", Password: "a"},
				{Service: "Keycloak user1 (admin)", Username: keycloakSeedUser1, Password: "b"},
				{Service: "Keycloak user2 (developer)", Username: keycloakSeedUser2, Password: "c"},
			}
			out := hideAbsentSeedUsers(cs, in)
			seed := 0
			for _, e := range out {
				if isSeedUserEntry(e) {
					seed++
				}
			}
			if tc.want && seed != 2 {
				t.Errorf("local profile: the test users must be listed, got %v", out)
			}
			if !tc.want && seed != 0 {
				t.Errorf("not the local profile: the test users must not be listed, got %v", out)
			}
			if out[0].Username != "adhar-admin" {
				t.Errorf("the Keycloak admin row must always stay: %v", out)
			}
		})
	}
}

// Both ways the command prints credentials (`-p <provider>` and the default /
// --all listing) must pass through the filter.
func TestEverySecretsListingHidesAbsentSeedUsers(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "secrets.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fn := range []string{"getProviderSecrets", "getAllPlatformSecrets"} {
		called := false
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "hideAbsentSeedUsers" {
						called = true
					}
				}
				return true
			})
		}
		if !called {
			t.Errorf("%s does not call hideAbsentSeedUsers: it would print the test users' credentials on a production cluster", fn)
		}
	}
}
