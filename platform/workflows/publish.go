/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

// GitOps publishing (design 0026 §4.5, §6.4; W3): a workflow definition reaches
// a test or prod namespace only through Git, so "publish" is a commit — usually
// a pull request — into the definition's HOME:
//
//	app      <org>/<repo>   deploy/base/workflows/<file>, listed by
//	                        deploy/base/workflows/kustomization.yaml, which
//	                        deploy/base/kustomization.yaml includes once;
//	                        Kargo carries it through the environments
//	project  <org>/<project> automation/workflows/<file>; the Project's
//	                        `<project>-automation` Application syncs it into
//	                        the home namespace (merge is deploy)
//
// This file is the part of publishing that is not transport: which kinds may
// be published, where each lands, what is stripped and stamped, and when a
// publish is a no-op. The CLI (cmd/workflow) and the console's publish route
// apply the same rules; the file names below are the contract between them.

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"adhar-io/adhar/platform/workflows/durable"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// HomeKind is where a published definition lives.
type HomeKind string

const (
	HomeApp     HomeKind = "app"
	HomeProject HomeKind = "project"
)

// Home is a publish target. Owner is empty for `project:NAME` until the
// caller resolves the project's organisation.
type Home struct {
	Kind    HomeKind
	Owner   string // Gitea organisation (or user)
	Repo    string // repository name; the project name for a project home
	Project string // the project, for a project home
}

// FullName is owner/repo.
func (h Home) FullName() string { return h.Owner + "/" + h.Repo }

// String is the --home spelling.
func (h Home) String() string {
	if h.Kind == HomeProject {
		if h.Owner != "" {
			return "project:" + h.Owner + "/" + h.Project
		}
		return "project:" + h.Project
	}
	return "app:" + h.FullName()
}

var repoSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ParseHome reads `app:ORG/REPO`, `project:NAME` or `project:ORG/NAME`.
func ParseHome(s string) (Home, error) {
	kind, rest, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || rest == "" {
		return Home{}, fmt.Errorf("--home %q: expected app:ORG/REPO or project:NAME", s)
	}
	owner, name, hasOwner := strings.Cut(rest, "/")
	if !hasOwner {
		owner, name = "", rest
	}
	for _, seg := range []string{owner, name} {
		if seg != "" && (!repoSegment.MatchString(seg) || strings.Contains(seg, "..")) {
			return Home{}, fmt.Errorf("--home %q: %q is not a repository or organisation name", s, seg)
		}
	}
	switch HomeKind(kind) {
	case HomeApp:
		if !hasOwner || owner == "" || name == "" {
			return Home{}, fmt.Errorf("--home %q: an app home is app:ORG/REPO (the application's repository)", s)
		}
		return Home{Kind: HomeApp, Owner: owner, Repo: name}, nil
	case HomeProject:
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			return Home{}, fmt.Errorf("--home %q: %q is not a project name", s, name)
		}
		return Home{Kind: HomeProject, Owner: owner, Repo: name, Project: name}, nil
	}
	return Home{}, fmt.Errorf("--home %q: expected app:ORG/REPO or project:NAME", s)
}

// HomeDir is the directory a home keeps its workflow definitions in.
func HomeDir(h Home) string {
	if h.Kind == HomeProject {
		return "automation/workflows"
	}
	return "deploy/base/workflows"
}

// The kinds a publish carries, and the suffix of each one's file. A
// WorkflowTemplate is `<name>.yaml` — the common case reads naturally — and the
// others carry their kind, so a template and the schedule that wraps it can
// share a name without sharing a file. DurableWorkflow is design 0029's
// Temporal definition, which publishes through the same homes (0029 T3).
var publishSuffix = map[string]string{
	"WorkflowTemplate":     "",
	"CronWorkflow":         ".cron",
	"WorkflowEventBinding": ".trigger",
	"DurableWorkflow":      ".durable",
}

// publishAPIVersion is the one apiVersion each kind is published under.
var publishAPIVersion = map[string]string{
	"WorkflowTemplate":     Group + "/" + Version,
	"CronWorkflow":         Group + "/" + Version,
	"WorkflowEventBinding": Group + "/" + Version,
	"DurableWorkflow":      durable.Group + "/v1alpha1",
}

// PublishableKinds lists the kinds publish accepts, sorted.
func PublishableKinds() []string {
	out := make([]string, 0, len(publishSuffix))
	for k := range publishSuffix {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// KindFromFlag maps a CLI --kind value (template, cron, trigger, durable, or
// the kind itself) to a publishable kind.
func KindFromFlag(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "template", "workflowtemplate", "wt":
		return "WorkflowTemplate", nil
	case "cron", "cronworkflow", "schedule":
		return "CronWorkflow", nil
	case "trigger", "workfloweventbinding", "binding", "webhook":
		return "WorkflowEventBinding", nil
	case "durable", "durableworkflow":
		return "DurableWorkflow", nil
	}
	return "", fmt.Errorf("--kind %q: expected template, cron, trigger or durable", s)
}

// PublishPath is where a definition of kind and name lives in its home.
func PublishPath(h Home, kind, name string) string {
	return HomeDir(h) + "/" + name + publishSuffix[kind] + ".yaml"
}

// ciPath is a file a CI system executes. A publish never writes one: a
// workflow author's commit must not change how the repository is built.
var ciPath = regexp.MustCompile(`(?i)^(\.gitea|\.github|\.forgejo|\.tekton|\.woodpecker|\.circleci)/|^(\.drone\.yml|\.gitlab-ci\.yml|\.woodpecker\.yml|Jenkinsfile)$`)

// AllowedPublishPath is whether a publish may write path in home h: inside
// the home's directory (or, for an app home, the base kustomization that
// includes it), never a CI file, never outside the repository.
func AllowedPublishPath(h Home, path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || strings.Contains(path, "..") || strings.Contains(path, "\\") || ciPath.MatchString(path) {
		return false
	}
	if h.Kind == HomeApp && path == "deploy/base/kustomization.yaml" {
		return true
	}
	if !strings.HasPrefix(path, HomeDir(h)+"/") {
		return false
	}
	rest := strings.TrimPrefix(path, HomeDir(h)+"/")
	return rest != "" && !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".yaml")
}

// ErrNotPublishable is returned for an object publish refuses.
var ErrNotPublishable = errors.New("not publishable")

// Metadata publish never carries: what the API server, Argo or a draft wrote.
var (
	strippedMetadata = []string{"namespace", "resourceVersion", "uid", "creationTimestamp", "generation", "managedFields", "ownerReferences", "selfLink", "deletionTimestamp", "deletionGracePeriodSeconds", "finalizers"}
	strippedLabels   = []string{"adhar.io/workflow-draft", LabelSubmitter}
	strippedAnns     = []string{"adhar.io/draft-expires", "kubectl.kubernetes.io/last-applied-configuration", AnnotationSubmittedBy}
)

// PreparedDefinition is one object ready to be committed.
type PreparedDefinition struct {
	Kind     string
	Name     string
	Path     string
	SpecHash string
	Content  []byte   // the YAML committed
	Warnings []string // what was dropped, for the person publishing
}

// PrepareDefinition validates one object and returns it as it is committed:
// cluster and draft metadata stripped, the namespace dropped (the home's sync
// decides where it lands, and an app's templates must reach every environment),
// and two annotations stamped — adhar.io/source (`<owner>/<repo>@<path>`) and
// adhar.io/spec-hash (durable.SpecHash of spec, the one codec both engines
// use).
func PrepareDefinition(h Home, obj map[string]any) (*PreparedDefinition, error) {
	kind, _ := obj["kind"].(string)
	if _, ok := publishSuffix[kind]; !ok {
		return nil, fmt.Errorf("%w: kind %q (publish carries %s)", ErrNotPublishable, kind, strings.Join(PublishableKinds(), ", "))
	}
	if av, _ := obj["apiVersion"].(string); av != publishAPIVersion[kind] {
		return nil, fmt.Errorf("%w: %s has apiVersion %q; want %s", ErrNotPublishable, kind, av, publishAPIVersion[kind])
	}
	meta, _ := obj["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	if name == "" {
		if gn, _ := meta["generateName"].(string); gn != "" {
			return nil, fmt.Errorf("%w: %s uses generateName %q; a definition in Git needs a fixed name", ErrNotPublishable, kind, gn)
		}
		return nil, fmt.Errorf("%w: %s has no metadata.name", ErrNotPublishable, kind)
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 || len(name) > 63 {
		return nil, fmt.Errorf("%w: %s name %q is not a DNS-1123 name of at most 63 characters", ErrNotPublishable, kind, name)
	}
	spec, _ := obj["spec"].(map[string]any)
	if len(spec) == 0 {
		return nil, fmt.Errorf("%w: %s %s has no spec", ErrNotPublishable, kind, name)
	}
	switch kind {
	case "WorkflowTemplate":
		if t, _ := spec["templates"].([]any); len(t) == 0 && spec["workflowTemplateRef"] == nil {
			return nil, fmt.Errorf("%w: WorkflowTemplate %s defines no templates", ErrNotPublishable, name)
		}
	case "CronWorkflow":
		if _, has := spec["schedule"]; has {
			return nil, fmt.Errorf("%w: CronWorkflow %s sets spec.schedule, which Argo Workflows v4 removed; use spec.schedules: [ ... ]", ErrNotPublishable, name)
		}
		if s, _ := spec["schedules"].([]any); len(s) == 0 {
			return nil, fmt.Errorf("%w: CronWorkflow %s has no spec.schedules", ErrNotPublishable, name)
		}
		if ws, _ := spec["workflowSpec"].(map[string]any); ws == nil || ws["workflowTemplateRef"] == nil {
			// Policy #5 refuses this shape in every team namespace.
			return nil, fmt.Errorf("%w: CronWorkflow %s must start a saved template (spec.workflowSpec.workflowTemplateRef); team namespaces refuse inline schedules (docs/WORKFLOWS.md#saved-templates)", ErrNotPublishable, name)
		}
	case "WorkflowEventBinding":
		if sub, _ := spec["submit"].(map[string]any); sub == nil || sub["workflowTemplateRef"] == nil {
			return nil, fmt.Errorf("%w: WorkflowEventBinding %s must submit a saved template (spec.submit.workflowTemplateRef)", ErrNotPublishable, name)
		}
	}

	out := runtime.DeepCopyJSON(obj)
	delete(out, "status")
	m, _ := out["metadata"].(map[string]any)
	var warnings []string
	if ns, _ := m["namespace"].(string); ns != "" {
		warnings = append(warnings, fmt.Sprintf("dropped metadata.namespace %q: the home's sync places it", ns))
	}
	for _, k := range strippedMetadata {
		delete(m, k)
	}
	labels, _ := m["labels"].(map[string]any)
	for _, k := range strippedLabels {
		if _, had := labels[k]; had {
			if k == "adhar.io/workflow-draft" {
				warnings = append(warnings, "dropped the draft label: the published copy is the reviewed definition")
			}
			delete(labels, k)
		}
	}
	if len(labels) == 0 {
		delete(m, "labels")
	}
	anns, _ := m["annotations"].(map[string]any)
	if anns == nil {
		anns = map[string]any{}
	}
	for _, k := range strippedAnns {
		delete(anns, k)
	}
	path := PublishPath(h, kind, name)
	hash, err := durable.SpecHash(spec)
	if err != nil {
		return nil, fmt.Errorf("hashing %s %s: %w", kind, name, err)
	}
	anns["adhar.io/source"] = h.FullName() + "@" + path
	anns[AnnotationSpecHash] = hash
	m["annotations"] = anns
	if strings.Contains(name, "-draft-") {
		warnings = append(warnings, fmt.Sprintf("the name %q looks like a draft's; the published template keeps it — rename it first if that is not the name you want in Git", name))
	}
	b, err := yaml.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &PreparedDefinition{Kind: kind, Name: name, Path: path, SpecHash: hash, Content: b, Warnings: warnings}, nil
}

// SameDefinition is whether two committed files hold the same object — parsed,
// so formatting, key order and comments never make a commit (W3 acceptance 4:
// re-saving unchanged creates no commit).
func SameDefinition(a, b []byte) bool {
	var x, y any
	if yaml.Unmarshal(a, &x) != nil || yaml.Unmarshal(b, &y) != nil {
		return false
	}
	jx, err1 := durable.CanonicalJSON(x)
	jy, err2 := durable.CanonicalJSON(y)
	return err1 == nil && err2 == nil && bytes.Equal(jx, jy)
}

// EnsureKustomizationResources returns kustomization.yaml (existing, possibly
// empty) listing every resource in add, and whether that changed anything.
// Existing entries and fields are kept; new ones are appended in order.
func EnsureKustomizationResources(existing []byte, add ...string) ([]byte, bool, error) {
	k := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := yaml.Unmarshal(existing, &k); err != nil {
			return nil, false, fmt.Errorf("kustomization.yaml does not parse: %w", err)
		}
	}
	if len(k) == 0 {
		k["apiVersion"] = "kustomize.config.k8s.io/v1beta1"
		k["kind"] = "Kustomization"
	}
	res, _ := k["resources"].([]any)
	have := map[string]bool{}
	for _, r := range res {
		have[fmt.Sprint(r)] = true
	}
	changed := len(existing) == 0
	for _, a := range add {
		if !have[a] {
			res = append(res, a)
			have[a] = true
			changed = true
		}
	}
	if !changed {
		return existing, false, nil
	}
	k["resources"] = res
	b, err := yaml.Marshal(k)
	return b, true, err
}
