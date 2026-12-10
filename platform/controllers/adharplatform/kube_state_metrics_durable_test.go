package adharplatform

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A sleeping interpreter (KEDA min 0, design 0029 D-40) is woken by the
// recording rule adhar_durable_requests_pending, which reads one kube-state-
// metrics series per durable REQUEST object and counts those not yet carried
// out (phase empty or Pending). kube-state-metrics publishes those series only
// through custom-resource state: without it the rule evaluates to nothing, KEDA
// sees no backlog, and a DurableRun created while the interpreter sleeps waits
// until something else wakes it. This pins the three resources, the label the
// rule reads, the version the CRDs serve, the RBAC, and the rule itself.
func TestKubeStateMetricsPublishesDurableRequests(t *testing.T) {
	values, cfg := ksmCRSValuesFile(t)
	byKind := map[string]ksmCRSResource{}
	for _, r := range cfg.Spec.Resources {
		byKind[r.GVK.Group+"/"+r.GVK.Kind] = r
	}

	// What the temporal package's CRDs serve: kind -> (plural, storage version, has status.phase).
	type crd struct {
		plural, version string
		phase           bool
	}
	crds := map[string]crd{}
	for _, chunk := range strings.Split(readStackFile(t, "application/temporal/manifests/platform/crds.yaml"), "\n---") {
		var doc map[string]any
		if yaml.Unmarshal([]byte(chunk), &doc) != nil || doc["kind"] != "CustomResourceDefinition" {
			continue
		}
		kind, _ := dig(doc, "spec", "names", "kind").(string)
		plural, _ := dig(doc, "spec", "names", "plural").(string)
		for _, v := range anyList(dig(doc, "spec", "versions")) {
			ver := asMap(v)
			if ver["storage"] == true && ver["served"] == true {
				name, _ := ver["name"].(string)
				crds[kind] = crd{plural, name, schemaHas(dig(ver, "schema", "openAPIV3Schema"), []string{"status", "phase"})}
			}
		}
	}

	series := map[string]bool{}
	for _, kind := range []string{"DurableRun", "DurableApproval", "DurableRunAction"} {
		gk := "workflows.adhar.io/" + kind
		r, ok := byKind[gk]
		if !ok {
			t.Errorf("no custom-resource state for %s: adhar_durable_requests_pending never counts it", gk)
			continue
		}
		c, served := crds[kind]
		if !served {
			t.Errorf("the temporal package serves no CRD for %s", kind)
			continue
		}
		if r.GVK.Version != c.version {
			t.Errorf("%s is read at %s but the CRD stores %s", gk, r.GVK.Version, c.version)
		}
		if want := "kube_" + strings.ToLower(kind); r.Prefix != want {
			t.Errorf("%s publishes under %q; the recording rule reads %s_info", gk, r.Prefix, want)
		}
		if p := strings.Join(r.LabelsFromPath["phase"], "."); p != "status.phase" || !c.phase {
			t.Errorf("%s carries phase from %q (CRD has status.phase: %v); the rule selects phase=~\"|Pending\"", gk, p, c.phase)
		}
		if strings.Join(r.LabelsFromPath["namespace"], ".") != "metadata.namespace" {
			t.Errorf("%s has no namespace label; the rule sums by namespace", gk)
		}
		for _, m := range r.Metrics {
			if m.Name == "info" && m.Each.Type == "Info" {
				series[r.Prefix+"_info"] = true
			}
		}
		if !series[r.Prefix+"_info"] {
			t.Errorf("%s publishes no Info metric named info", gk)
		}
		granted := false
		for _, rule := range values.KSM.RBAC.ExtraRules {
			if containsString(rule.APIGroups, "workflows.adhar.io") && containsString(rule.Resources, c.plural) &&
				containsString(rule.Verbs, "list") && containsString(rule.Verbs, "watch") {
				granted = true
			}
		}
		if !granted {
			t.Errorf("kube-state-metrics.rbac.extraRules grants no list/watch on %s.workflows.adhar.io", c.plural)
		}
	}

	// The rule reads exactly these series, by phase.
	rules := readStackFile(t, "application/temporal/manifests/platform/rules.yaml")
	m := regexp.MustCompile(`record: adhar_durable_requests_pending\s+expr: >-\s+(.+)`).FindStringSubmatch(rules)
	if m == nil {
		t.Fatal("the temporal rules no longer record adhar_durable_requests_pending; update this guard")
	}
	re := regexp.MustCompile(`__name__=~"([^"]+)"`).FindStringSubmatch(m[1])
	if re == nil || !strings.Contains(m[1], `phase=~"|Pending"`) {
		t.Fatalf("adhar_durable_requests_pending no longer selects by __name__ and phase: %s", m[1])
	}
	nameRE := regexp.MustCompile("^(?:" + re[1] + ")$")
	for s := range series {
		if !nameRE.MatchString(s) {
			t.Errorf("kube-state-metrics publishes %s, which adhar_durable_requests_pending does not read", s)
		}
	}
	if len(series) != 3 {
		t.Errorf("want the three request kinds' info series, have %v", series)
	}
}
