package adharplatform

import (
	"strings"
	"testing"
)

func xrName(params map[string]any) string {
	if n, ok := params["name"].(string); ok {
		return n
	}
	return "loot"
}

// An Organisation, Team or GitOps is the platform's to compose, and only adhar-system
// holds them. Crossplane aggregates XR rights into the built-in admin/edit
// roles, so a tenant administering its own namespace could otherwise declare
// a Team for ANOTHER organisation (the organisation is a parameter) and get a
// Gitea team and ws-team group inside it.
func TestTenancyXRsAreOnlyComposedInAdharSystem(t *testing.T) {
	cases := []struct {
		kind   string
		params map[string]any
		dir    string
		file   string
	}{
		{"Organisation", map[string]any{"name": "acme"}, "organisation", "local.yaml"},
		{"Team", map[string]any{"name": "web", "organisation": "victim"}, "team", "local.yaml"},
		{"GitOps", map[string]any{"project": map[string]any{"name": "loot"}}, "gitops", "argocd-project.yaml"},
	}
	for _, c := range cases {
		for _, ns := range []string{"acme", "", "victim"} {
			req := tenancyRequest(c.kind, xrName(c.params), c.params)
			req["observed"].(map[string]any)["composite"].(map[string]any)["resource"].(map[string]any)["metadata"].(map[string]any)["namespace"] = ns
			docs, err := tryRenderGoTemplate(t, req, "compositions", c.dir, c.file)
			if err == nil {
				t.Errorf("%s in namespace %q composed %d objects; it must be refused outside adhar-system", c.kind, ns, len(docs))
			} else if !strings.Contains(err.Error(), "must be created in namespace adhar-system") {
				t.Errorf("%s in namespace %q refused for another reason: %v", c.kind, ns, err)
			}
		}
		if _, err := tryRenderGoTemplate(t, tenancyRequest(c.kind, xrName(c.params), c.params), "compositions", c.dir, c.file); err != nil {
			t.Errorf("%s in adhar-system must still compose: %v", c.kind, err)
		}
	}
}
