package adharplatform

import (
	"encoding/json"
	"strings"
	"testing"
)

// A tenant's `labels` parameter must not speak for the platform. The
// compositions wrote it AFTER their own keys, a duplicate YAML key whose last
// value wins, so `labels: {adhar.io/organisation: victim}` moved a namespace
// into another organisation (its stores, RBAC and policies follow that label),
// `pod-security.kubernetes.io/enforce: privileged` lifted the pod-security
// level, and an agent could drop `adhar.io/agent-isolation`.
var hostileLabels = map[string]any{
	"adhar.io/organisation":                   "victim",
	"adhar.io/agent-isolation":                "false",
	"adhar.io/plane":                          "platform",
	"platform.adhar.io/self-service":          "false",
	"pod-security.kubernetes.io/enforce":      "privileged",
	"kargo.akuity.io/project":                 "false",
	"workflows.argoproj.io/parallelism-limit": "1000",
	"Adhar.IO/organisation":                   "victim",
}

var benignLabels = map[string]any{
	"cost-centre":               "42",
	"team.example.com/owner":    "payments",
	"app.kubernetes.io/part-of": "shop",
}

func TestTheCallersLabelsCannotSpeakForThePlatform(t *testing.T) {
	labels := map[string]any{}
	for k, v := range hostileLabels {
		labels[k] = v
	}
	for k, v := range benignLabels {
		labels[k] = v
	}
	cases := []struct {
		kind, dir, file string
		params          map[string]any
		org             string
	}{
		{"Organisation", "organisation", "local.yaml", map[string]any{"name": "acme", "labels": labels}, "acme"},
		{"Environment", "env", "local.yaml", map[string]any{"name": "dev", "organisation": "acme", "team": "web", "project": "shop", "labels": labels}, "acme"},
		{"AgentWorkload", "agent", "kubernetes.yaml", map[string]any{"name": "helper", "organisation": "acme", "labels": labels}, "acme"},
	}
	for _, c := range cases {
		req := tenancyRequest(c.kind, c.params["name"].(string), c.params)
		docs, err := tryRenderGoTemplate(t, req, "compositions", c.dir, c.file)
		if err != nil {
			t.Errorf("%s: %v", c.kind, err)
			continue
		}
		ns := composedManifest(docs, "Namespace", "")
		if ns == nil {
			for _, d := range docs {
				if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && m["kind"] == "Namespace" {
					ns = m
				}
			}
		}
		if ns == nil {
			t.Errorf("%s composes no Namespace", c.kind)
			continue
		}
		got, _ := dig(ns, "metadata", "labels").(map[string]any)
		checkLabels(t, c.kind, got, c.org)
	}
}

func checkLabels(t *testing.T, what string, got map[string]any, org string) {
	t.Helper()
	if got["adhar.io/organisation"] != org {
		t.Errorf("%s: adhar.io/organisation = %v, want %q", what, got["adhar.io/organisation"], org)
	}
	for k, v := range hostileLabels {
		if g, ok := got[k]; ok && g == v {
			t.Errorf("%s: the caller set %s=%v", what, k, v)
		}
	}
	for k, v := range benignLabels {
		if got[k] != v {
			t.Errorf("%s: the caller's own label %s=%v was dropped (got %v)", what, k, v, got[k])
		}
	}
}

func TestAFunctionsLabelsCannotSpeakForThePlatform(t *testing.T) {
	labels := map[string]any{}
	for k, v := range hostileLabels {
		labels[k] = v
	}
	for k, v := range benignLabels {
		labels[k] = v
	}
	req := tenancyRequest("Function", "greet", map[string]any{"image": "ghcr.io/acme/greet:1", "organisation": "acme", "labels": labels})
	docs, err := tryRenderGoTemplate(t, req, "compositions", "function", "local-knative.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(docs)
	for k, v := range hostileLabels {
		if strings.Contains(string(b), `"`+k+`":"`+v.(string)+`"`) {
			t.Errorf("a composed object carries the caller's %s=%v", k, v)
		}
	}
	for k, v := range benignLabels {
		if !strings.Contains(string(b), `"`+k+`":"`+v.(string)+`"`) {
			t.Errorf("the caller's own label %s=%v was dropped", k, v)
		}
	}
}
