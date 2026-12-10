package adharplatform

import (
	"fmt"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// providerComposeRole returns the rules of provider-kubernetes's compose role
// and the names it may `bind`, per kind (Role / ClusterRole).
func providerComposeRole(t *testing.T) ([]kyvernoGrant, map[string]map[string]bool) {
	t.Helper()
	bindable := map[string]map[string]bool{"Role": {}, "ClusterRole": {}}
	for _, doc := range strings.Split(readConfigurationFile(t, "providers", "provider-runtime-rbac.yaml"), "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(doc), &m) != nil || m["kind"] != "ClusterRole" || dig(m, "metadata", "name") != "crossplane-provider-kubernetes-compose" {
			continue
		}
		for _, r := range asSlice(m["rules"]) {
			rm, _ := r.(map[string]any)
			if !strings.Contains(fmt.Sprint(rm["verbs"]), "bind") {
				continue
			}
			for _, res := range asSlice(rm["resources"]) {
				kind := map[string]string{"roles": "Role", "clusterroles": "ClusterRole"}[fmt.Sprint(res)]
				for _, n := range asSlice(rm["resourceNames"]) {
					if kind != "" {
						bindable[kind][fmt.Sprint(n)] = true
					}
				}
			}
		}
		return kyvernoGrantsOf(m), bindable
	}
	t.Fatal("no ClusterRole crossplane-provider-kubernetes-compose in provider-runtime-rbac.yaml")
	return nil, nil
}

// The API server refuses a Role whose rules its creator does not hold, and a
// RoleBinding to a role its creator neither holds nor may `bind` ("attempting
// to grant RBAC permissions not currently held"). provider-kubernetes creates
// every game-day grant the Project composes, so each must be within what it
// holds or may bind — otherwise the Object sits forbidden and a project's game
// days fail at their first step. This is how the target Role's ConfigMap grant
// (collect writes gameday-results-<plan>) and the Lease grants were caught.
func TestTheProviderMayComposeEveryGameDayGrant(t *testing.T) {
	grants, bindable := providerComposeRole(t)
	holds := func(group, resource, verb string) bool {
		for _, g := range grants {
			if g.allows(group, resource, verb) {
				return true
			}
		}
		return false
	}
	docs := renderGoTemplate(t, automationProjectRequest(true, nil), "compositions", "project", "local.yaml")
	bound, roles := gamedayGrants(t, docs)
	if len(roles) == 0 || len(bound) == 0 {
		t.Fatal("the project rendered no game-day roles or bindings; the guard would see nothing")
	}
	composedRole := map[string]bool{}
	for key, rules := range roles {
		if !strings.Contains(key, "/adhar-gameday") {
			continue
		}
		composedRole[key] = true
		for _, r := range rules {
			rm, _ := r.(map[string]any)
			for _, g := range asSlice(rm["apiGroups"]) {
				for _, res := range asSlice(rm["resources"]) {
					for _, v := range asSlice(rm["verbs"]) {
						if !holds(fmt.Sprint(g), fmt.Sprint(res), fmt.Sprint(v)) {
							t.Errorf("Role %s grants %v %v/%v, which provider-kubernetes does not hold: the API server refuses the Role", key, v, g, res)
						}
					}
				}
			}
		}
	}
	for ns, refs := range bound {
		for _, ref := range refs {
			kind, name, _ := strings.Cut(ref, "/")
			if kind == "Role" && composedRole[ns+"/"+name] {
				continue // composed above, so within what the provider holds
			}
			if !bindable[kind][name] && name != "view" {
				t.Errorf("the project binds adhar-gameday to %s in %s, which provider-kubernetes may not bind", ref, ns)
			}
		}
	}
}
