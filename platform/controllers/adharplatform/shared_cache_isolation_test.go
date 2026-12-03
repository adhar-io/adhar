package adharplatform

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// adhar-cache is anonymous by design, which is safe only while no tenant can
// connect to it (2026-12-01): a CiliumNetworkPolicy selects its pods and admits
// adhar-system and the node, nothing else — no other namespace, no `cluster`,
// `world` or `all` entity, no blanket fromEndpoints.
func TestTheSharedCacheAdmitsOnlyThePlatform(t *testing.T) {
	var cnp map[string]any
	for _, doc := range strings.Split(readStackFile(t, "data/valkey/manifests/networkpolicy.yaml"), "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(doc), &m) == nil && m["kind"] == "CiliumNetworkPolicy" {
			cnp = m
		}
	}
	if cnp == nil {
		t.Fatal("data/valkey ships no CiliumNetworkPolicy for adhar-cache; any tenant pod can read and write the platform's anonymous cache")
	}
	sel, _ := dig(cnp, "spec", "endpointSelector", "matchLabels").(map[string]any)
	if sel["app.kubernetes.io/instance"] != "adhar-cache" || sel["app.kubernetes.io/name"] != "valkey" {
		t.Errorf("the policy selects %v, not the adhar-cache pods", sel)
	}
	if dig(cnp, "metadata", "namespace") != "adhar-system" {
		t.Errorf("the policy is in %v; it must sit beside the cache in adhar-system", dig(cnp, "metadata", "namespace"))
	}
	rules := toSlice(dig(cnp, "spec", "ingress"))
	if len(rules) == 0 {
		t.Fatal("the policy has no ingress section, so it does not restrict ingress at all")
	}
	for _, r := range rules {
		rm := r.(map[string]any)
		for _, e := range toStrings(rm["fromEntities"]) {
			if e != "host" {
				t.Errorf("the cache admits entity %q; only the node (host) may reach it outside adhar-system", e)
			}
		}
		for _, ep := range toSlice(rm["fromEndpoints"]) {
			ml, _ := dig(ep.(map[string]any), "matchLabels").(map[string]any)
			if ml["k8s:io.kubernetes.pod.namespace"] != "adhar-system" {
				t.Errorf("the cache admits endpoints %v; only pods in adhar-system may connect", ml)
			}
		}
	}
}
