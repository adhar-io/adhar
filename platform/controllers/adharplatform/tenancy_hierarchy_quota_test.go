package adharplatform

import (
	"fmt"
	"slices"
	"testing"

	"adhar-io/adhar/platform/webhooks"
)

// A team's allowance is keyed by (organisation, team) (2026-12-01), and two
// readers must agree on which entry that is: the quota webhook, which admits or
// refuses a Project, and the Team composition, which caps the team's Volcano
// leaves. Keyed by the bare slug, a tenant team called `platform` took the
// platform team's allowance in both. This test asks both the same question —
// for every candidate key, alone and all together — and requires the same
// answer, so neither can drift back on its own.
func TestTeamQueueAllowanceIsKeyedByOrganisationAndTeam(t *testing.T) {
	ceiling := map[string]any{"apiVersion": "scheduling.volcano.sh/v1beta1", "kind": "Queue",
		"metadata": map[string]any{"name": "adhar-batch"}, "spec": map[string]any{"capability": map[string]any{"cpu": "22", "memory": "24Gi"}}}
	quotas := func(data map[string]any) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "adhar-tenant-quotas", "namespace": "adhar-system"}, "data": data}
	}
	capCPU := func(org, team string, data map[string]any) any {
		xr := map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Team",
			"metadata": map[string]any{"name": org + "-" + team, "namespace": "adhar-system"},
			"spec":     map[string]any{"parameters": map[string]any{"name": team, "organisation": org}}}
		docs, _ := tqRender(t, xr, tqCluster(t, []string{"adhar-tenant-quotas", "adhar-batch"}, quotas(data), ceiling), nil)
		leaf := tqQueues(docs)[fmt.Sprintf("%s-%s-dev", org, team)]
		if leaf == nil {
			t.Fatalf("%s/%s: no dev leaf composed", org, team)
		}
		return dig(leaf, "spec", "capability", "cpu")
	}
	for _, ref := range []webhooks.TeamRef{
		webhooks.NewTeamRef("acme", "payments"),
		webhooks.NewTeamRef("acme", "platform"), // a tenant team with the platform team's slug
		webhooks.NewTeamRef("adhar", "platform"),
	} {
		keys := webhooks.AllowanceKeys(ref)
		candidates := []string{ref.Key(), ref.Team, "default", "globex." + ref.Team}
		// Each key alone: honoured exactly when the webhook would honour it.
		for _, k := range candidates {
			got := capCPU(ref.Organisation, ref.Team, map[string]any{k: "cpu: 3\n"})
			if want := slices.Contains(keys, k); (got == "3") != want {
				t.Errorf("%s with only entry %q: leaf cpu %v; the webhook %s that entry (AllowanceKeys %v)",
					ref, k, got, map[bool]string{true: "applies", false: "ignores"}[want], keys)
			}
		}
		// All together: the webhook's first key wins.
		all := map[string]any{}
		for i, k := range candidates {
			all[k] = fmt.Sprintf("cpu: %d\n", i+1)
		}
		want := fmt.Sprint(slices.Index(candidates, keys[0]) + 1)
		if got := capCPU(ref.Organisation, ref.Team, all); got != want {
			t.Errorf("%s with every candidate entry: leaf cpu %v, want %s (entry %q, the webhook's first)", ref, got, want, keys[0])
		}
	}
}
