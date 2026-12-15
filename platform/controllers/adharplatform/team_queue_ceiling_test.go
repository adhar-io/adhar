package adharplatform

import "testing"

// A lowered batch ceiling wedged the volcano element: the seed had rendered the
// root queue at the reference 22 CPU, a later `adhar upgrade` rendered 9, and
// Volcano refused to shrink adhar-batch below leaves that copy only the LIVE
// root — which could not shrink (BYO, 2026-12-15). The descriptor now carries the
// ceiling the root is rendered with, and the leaves take it when it is smaller.
func TestTeamQueuesFollowALoweredCeiling(t *testing.T) {
	descriptor := func(extra map[string]any) map[string]any {
		desc := tqCluster(t, nil)[0]
		if desc["kind"] != "ConfigMap" || dig(desc, "metadata", "name") != "adhar-batch-scheduler" {
			t.Fatal("required-resources.yaml no longer starts with the scheduler descriptor")
		}
		data := map[string]any{}
		for k, v := range desc["data"].(map[string]any) {
			data[k] = v
		}
		for k, v := range extra {
			data[k] = v
		}
		return map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": desc["metadata"], "data": data}
	}
	quotas := func(entry string) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "adhar-tenant-quotas", "namespace": "adhar-system"},
			"data":     map[string]any{"acme.payments": entry}}
	}
	// The fixture's live root is 22 / 24Gi.
	for _, c := range []struct {
		why                   string
		target                map[string]any
		quotas                map[string]any
		capability, prodShare string
	}{
		{"a lowered ceiling shrinks the leaves before the root", map[string]any{"ceilingCPU": "9", "ceilingMemory": "21Gi"}, nil,
			`{"cpu":"9","memory":"21Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"one axis lowered, the other raised: each axis takes the smaller", map[string]any{"ceilingCPU": "9", "ceilingMemory": "64Gi"}, nil,
			`{"cpu":"9","memory":"24Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"a raised ceiling waits for the live root", map[string]any{"ceilingCPU": "30", "ceilingMemory": "40Gi"}, nil,
			`{"cpu":"22","memory":"24Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"an equal ceiling keeps the root's spelling", map[string]any{"ceilingCPU": "22000m", "ceilingMemory": "24Gi"}, nil,
			`{"cpu":"22","memory":"24Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"a descriptor seeded before the keys existed leaves the root's", nil, nil,
			`{"cpu":"22","memory":"24Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"an unreadable ceiling never undercuts the root", map[string]any{"ceilingCPU": "lots", "ceilingMemory": "0"}, nil,
			`{"cpu":"22","memory":"24Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"a smaller allowance still wins over a lowered ceiling", map[string]any{"ceilingCPU": "9", "ceilingMemory": "21Gi"}, quotas("cpu: 4\n"),
			`{"cpu":"4","memory":"21Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"a lowered ceiling below an allowance caps it", map[string]any{"ceilingCPU": "9"}, quotas("cpu: 12\n"),
			`{"cpu":"9","memory":"24Gi"}`, `{"cpu":"2","memory":"4Gi"}`},
		{"prod's deserved is clamped to the lowered ceiling", map[string]any{"ceilingCPU": "1500m", "ceilingMemory": "2Gi"}, nil,
			`{"cpu":"1500m","memory":"2Gi"}`, `{"cpu":"1500m","memory":"2Gi"}`},
	} {
		without := []string{"adhar-batch-scheduler", "adhar-tenant-quotas"}
		extra := []map[string]any{descriptor(c.target)}
		if c.quotas != nil {
			extra = append(extra, c.quotas)
		}
		docs, _ := tqRender(t, tqXR(t), tqCluster(t, without, extra...), nil)
		q := tqQueues(docs)
		for _, n := range []string{"acme-payments-dev", "acme-payments-test", "acme-payments-prod"} {
			if got := tqJSON(dig(q[n], "spec", "capability")); got != c.capability {
				t.Errorf("%s: %s capability = %s, want %s", c.why, n, got, c.capability)
			}
		}
		if got := tqJSON(dig(q["acme-payments-prod"], "spec", "deserved")); got != c.prodShare {
			t.Errorf("%s: prod deserved = %s, want %s", c.why, got, c.prodShare)
		}
	}
}
