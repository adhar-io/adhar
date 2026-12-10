/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"errors"
	"strings"
	"testing"

	"adhar-io/adhar/platform/workflows/durable"

	"sigs.k8s.io/yaml"
)

func mustYAML(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseHomeReadsBothHomesAndRefusesTheRest(t *testing.T) {
	for in, want := range map[string]Home{
		"app:acme/ledger":       {Kind: HomeApp, Owner: "acme", Repo: "ledger"},
		"project:shop":          {Kind: HomeProject, Repo: "shop", Project: "shop"},
		"project:acme/shop":     {Kind: HomeProject, Owner: "acme", Repo: "shop", Project: "shop"},
		" app:acme/ledger.web ": {Kind: HomeApp, Owner: "acme", Repo: "ledger.web"},
	} {
		got, err := ParseHome(in)
		if err != nil || got != want {
			t.Errorf("ParseHome(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "acme/ledger", "app:ledger", "app:/ledger", "app:acme/", "app:acme/../x", "project:Shop_1", "repo:acme/x", "app:acme/le dger"} {
		if _, err := ParseHome(bad); err == nil {
			t.Errorf("ParseHome(%q) accepted a home that names no repository", bad)
		}
	}
}

func TestEachKindLandsAtItsOwnFileInItsHome(t *testing.T) {
	app := Home{Kind: HomeApp, Owner: "acme", Repo: "ledger"}
	proj := Home{Kind: HomeProject, Owner: "acme", Repo: "shop", Project: "shop"}
	for _, c := range []struct {
		h          Home
		kind, want string
	}{
		{app, "WorkflowTemplate", "deploy/base/workflows/check.yaml"},
		{app, "CronWorkflow", "deploy/base/workflows/check.cron.yaml"},
		{app, "WorkflowEventBinding", "deploy/base/workflows/check.trigger.yaml"},
		{app, "DurableWorkflow", "deploy/base/workflows/check.durable.yaml"},
		{proj, "WorkflowTemplate", "automation/workflows/check.yaml"},
		{proj, "CronWorkflow", "automation/workflows/check.cron.yaml"},
	} {
		if got := PublishPath(c.h, c.kind, "check"); got != c.want {
			t.Errorf("%s %s lands at %s; want %s", c.h, c.kind, got, c.want)
		}
		if !AllowedPublishPath(c.h, c.want) {
			t.Errorf("%s refuses its own path %s", c.h, c.want)
		}
	}
	for _, p := range []string{
		".gitea/workflows/ci.yaml", ".tekton/pipeline.yaml", "Jenkinsfile", "deploy/envs/prod/kustomization.yaml",
		"deploy/base/workflows/../../../.gitea/x.yaml", "deploy/base/workflows/sub/x.yaml", "/deploy/base/workflows/x.yaml",
		"automation/workflows/x.yaml", "deploy/base/workflows/x.json",
	} {
		if AllowedPublishPath(app, p) {
			t.Errorf("an app publish may write %s; it writes only deploy/base/workflows/*.yaml and the base kustomization", p)
		}
	}
	if AllowedPublishPath(proj, "deploy/base/kustomization.yaml") {
		t.Error("a project publish may write an app's base kustomization")
	}
}

const wtYAML = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: ledger-check
  namespace: shop-dev
  uid: 7d6c
  resourceVersion: "42"
  creationTimestamp: "2026-12-01T00:00:00Z"
  generation: 3
  managedFields: [{manager: kubectl}]
  labels:
    adhar.io/workflow-draft: "true"
    team: payments
  annotations:
    adhar.io/draft-expires: "2026-12-11T00:00:00Z"
    kubectl.kubernetes.io/last-applied-configuration: "{}"
    workflows.argoproj.io/title: Ledger check
spec:
  entrypoint: main
  templates:
    - name: main
      container: {image: docker.io/library/busybox:1.36, args: ["<&>"]}
status: {stored: true}
`

func TestPublishStripsTheClusterAndStampsSourceAndHash(t *testing.T) {
	h := Home{Kind: HomeApp, Owner: "acme", Repo: "ledger"}
	d, err := PrepareDefinition(h, mustYAML(t, wtYAML))
	if err != nil {
		t.Fatal(err)
	}
	got := mustYAML(t, string(d.Content))
	meta := got["metadata"].(map[string]any)
	for _, k := range []string{"namespace", "uid", "resourceVersion", "creationTimestamp", "generation", "managedFields"} {
		if _, has := meta[k]; has {
			t.Errorf("published metadata keeps %s", k)
		}
	}
	if _, has := got["status"]; has {
		t.Error("published object keeps status")
	}
	labels, _ := meta["labels"].(map[string]any)
	if _, has := labels["adhar.io/workflow-draft"]; has || labels["team"] != "payments" {
		t.Errorf("labels = %v; want the draft marker dropped and the author's labels kept", labels)
	}
	anns := meta["annotations"].(map[string]any)
	if _, has := anns["adhar.io/draft-expires"]; has {
		t.Error("published object keeps the draft expiry")
	}
	if anns["workflows.argoproj.io/title"] != "Ledger check" {
		t.Error("published object lost the author's annotation")
	}
	if anns["adhar.io/source"] != "acme/ledger@deploy/base/workflows/ledger-check.yaml" {
		t.Errorf("adhar.io/source = %v", anns["adhar.io/source"])
	}
	want, _ := durable.SpecHash(mustYAML(t, wtYAML)["spec"].(map[string]any))
	if anns[AnnotationSpecHash] != want || d.SpecHash != want || !strings.HasPrefix(want, "sha256:") {
		t.Errorf("adhar.io/spec-hash = %v; want durable.SpecHash of spec (%s), the codec both engines share", anns[AnnotationSpecHash], want)
	}
	if len(d.Warnings) == 0 {
		t.Error("dropping the namespace and the draft label said nothing to the person publishing")
	}
}

func TestPublishRefusesWhatCannotLiveInGit(t *testing.T) {
	h := Home{Kind: HomeProject, Owner: "acme", Repo: "shop", Project: "shop"}
	for name, doc := range map[string]string{
		"a run":              "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: x}\nspec: {workflowTemplateRef: {name: y}}",
		"a catalogue step":   "apiVersion: argoproj.io/v1alpha1\nkind: ClusterWorkflowTemplate\nmetadata: {name: x}\nspec: {templates: [{name: m}]}",
		"a wrong version":    "apiVersion: argoproj.io/v1beta1\nkind: WorkflowTemplate\nmetadata: {name: x}\nspec: {templates: [{name: m}]}",
		"generateName":       "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {generateName: x-}\nspec: {templates: [{name: m}]}",
		"no templates":       "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: x}\nspec: {entrypoint: m}",
		"a v3 schedule":      "apiVersion: argoproj.io/v1alpha1\nkind: CronWorkflow\nmetadata: {name: x}\nspec: {schedule: '0 2 * * *', workflowSpec: {workflowTemplateRef: {name: y}}}",
		"an inline schedule": "apiVersion: argoproj.io/v1alpha1\nkind: CronWorkflow\nmetadata: {name: x}\nspec: {schedules: ['0 2 * * *'], workflowSpec: {templates: [{name: m}]}}",
		"an inline trigger":  "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowEventBinding\nmetadata: {name: x}\nspec: {event: {selector: 'true'}, submit: {}}",
		"an uppercase name":  "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: Ledger}\nspec: {templates: [{name: m}]}",
	} {
		if _, err := PrepareDefinition(h, mustYAML(t, doc)); !errors.Is(err, ErrNotPublishable) {
			t.Errorf("%s: PrepareDefinition = %v; want ErrNotPublishable", name, err)
		}
	}
	// A DurableWorkflow publishes through the same homes (design 0029 T3).
	dw := "apiVersion: workflows.adhar.io/v1alpha1\nkind: DurableWorkflow\nmetadata: {name: refund, namespace: shop-dev}\nspec: {steps: [{name: a}]}"
	d, err := PrepareDefinition(h, mustYAML(t, dw))
	if err != nil || d.Path != "automation/workflows/refund.durable.yaml" {
		t.Errorf("DurableWorkflow: %v, %v; want it published to automation/workflows/refund.durable.yaml", d, err)
	}
}

func TestAnUnchangedDefinitionIsTheSameWhateverItsFormatting(t *testing.T) {
	a := []byte("kind: X\nspec:\n  b: 1\n  a: [1, 2]\n")
	b := []byte("# a comment\nspec: {a: [1, 2], b: 1}\nkind: X\n")
	if !SameDefinition(a, b) {
		t.Error("key order, flow style and comments made two identical definitions differ; re-publishing would commit nothing but noise")
	}
	if SameDefinition(a, []byte("kind: X\nspec: {a: [2, 1], b: 1}\n")) {
		t.Error("a reordered list is a different definition")
	}
	if SameDefinition(a, []byte("{not yaml")) {
		t.Error("an unreadable file is never the same")
	}
}

func TestTheKustomizationGainsOnlyWhatIsMissing(t *testing.T) {
	b, changed, err := EnsureKustomizationResources(nil, "a.yaml", "b.cron.yaml")
	if err != nil || !changed {
		t.Fatalf("new kustomization: %v %v", changed, err)
	}
	k := mustYAML(t, string(b))
	if k["kind"] != "Kustomization" || len(k["resources"].([]any)) != 2 {
		t.Errorf("new kustomization = %s", b)
	}
	existing := []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: x\nresources:\n  - deployment.yaml\n  - workflows\n")
	if out, changed, _ := EnsureKustomizationResources(existing, "workflows"); changed || string(out) != string(existing) {
		t.Errorf("an entry already listed changed the file: %s", out)
	}
	out, changed, _ := EnsureKustomizationResources(existing, "workflows", "extra")
	k = mustYAML(t, string(out))
	if !changed || k["namespace"] != "x" || len(k["resources"].([]any)) != 3 {
		t.Errorf("adding an entry lost the file's other fields or entries: %s", out)
	}
}
