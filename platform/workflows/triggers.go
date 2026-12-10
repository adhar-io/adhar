/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Triggers (design 0026 §7.2–§7.3) are WorkflowEventBindings: argo-server
// answers POST /api/v1/events/<ns>/<discriminator> by evaluating every binding
// in <ns> whose selector matches and submitting the template it names, AS THE
// CALLER. Two kinds are made here:
//
//   - a WEBHOOK: discriminator = the binding's own name, plus the bundle a
//     sender needs — ServiceAccount <name>-webhook, a Role that may read that
//     one template and create workflows, its RoleBinding, and a
//     service-account-token Secret <name>-webhook-token (the API server mints
//     the token; nothing secret is written by anyone).
//   - a BUS SUBSCRIPTION: discriminator `adhar-bus`, selecting on the
//     CloudEvent's type (and optionally its subject). The platform's relay
//     (application/argo-workflows/manifests/triggers) posts every platform
//     event about a project to that project's home namespace, so a
//     subscription needs no token of its own.

// DiscriminatorBus is the discriminator the platform-event relay posts with.
const DiscriminatorBus = "adhar-bus"

// LabelTrigger marks a binding as made by the platform, with its kind.
const LabelTrigger = "adhar.io/trigger"

// Trigger kinds, the values of LabelTrigger.
const (
	TriggerWebhook = "webhook"
	TriggerBus     = "bus"
)

// HeaderEventID is the header the relay sets to the CloudEvent id; argo-server
// passes `X-` headers to bindings as metadata, lower-cased.
const HeaderEventID = "X-Adhar-Event-Id"

// TriggerSpec is what a person asks for.
type TriggerSpec struct {
	Namespace string
	Name      string
	// Template is the WorkflowTemplate (or, with ClusterTemplate, the
	// ClusterWorkflowTemplate) the binding submits.
	Template        string
	ClusterTemplate bool
	// Selector is an extra expr condition ANDed onto the binding's own.
	Selector string
	// Params maps a template parameter to the expression that fills it,
	// e.g. commit=payload.after or event-id=metadata["x-adhar-event-id"][0].
	Params map[string]string
	// EventType and Subject make a bus subscription.
	EventType string
	Subject   string
}

var (
	eventTypeRE = regexp.MustCompile(`^io\.adhar\.[a-z]+\.[a-z]+\.[a-z]+$`)
	paramNameRE = regexp.MustCompile(`^[A-Za-z0-9_][-A-Za-z0-9_.]*$`)
	discRE      = regexp.MustCompile(`discriminator\s*==\s*"((?:[^"\\]|\\.)*)"`)
	typeRE      = regexp.MustCompile(`payload\.type\s*==\s*"((?:[^"\\]|\\.)*)"`)
	subjectRE   = regexp.MustCompile(`payload\.subject\s*==\s*"((?:[^"\\]|\\.)*)"`)
)

// IsBus says whether the spec is a bus subscription rather than a webhook.
func (s TriggerSpec) IsBus() bool { return s.EventType != "" }

func (s TriggerSpec) validate() error {
	if errs := validation.IsDNS1123Label(s.Namespace); len(errs) > 0 {
		return fmt.Errorf("namespace %q: %s", s.Namespace, strings.Join(errs, "; "))
	}
	// The webhook's ServiceAccount, Role and Secret carry suffixes; keep every
	// derived name a valid label.
	if errs := validation.IsDNS1123Label(s.Name + "-webhook-token"); len(errs) > 0 {
		return fmt.Errorf("trigger name %q: must be a DNS label of at most %d characters", s.Name, 63-len("-webhook-token"))
	}
	if s.Name == DiscriminatorBus {
		return fmt.Errorf("%q is the platform relay's discriminator; name the trigger something else", s.Name)
	}
	if errs := validation.IsDNS1123Subdomain(s.Template); s.Template == "" || len(errs) > 0 {
		return fmt.Errorf("--template: a template name is required (%s)", strings.Join(errs, "; "))
	}
	if s.IsBus() && !eventTypeRE.MatchString(s.EventType) {
		return fmt.Errorf("--event %q is not a platform event type (io.adhar.<domain>.<object>.<verb>; `adhar events topics` lists the domains)", s.EventType)
	}
	if !s.IsBus() && s.Subject != "" {
		return fmt.Errorf("--subject selects platform events; a webhook selects with --selector")
	}
	for k, v := range s.Params {
		if !paramNameRE.MatchString(k) {
			return fmt.Errorf("--param %q: not a parameter name", k)
		}
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("--param %s: name the event field that fills it, e.g. %s=payload.after", k, k)
		}
	}
	return nil
}

// quote renders s as an expr string literal (expr-lang accepts Go's quoting).
func quote(s string) string { return strconv.Quote(s) }

// TriggerSelector is the binding's selector for the spec.
func TriggerSelector(s TriggerSpec) string {
	var parts []string
	if s.IsBus() {
		parts = append(parts, "discriminator == "+quote(DiscriminatorBus), "payload.type == "+quote(s.EventType))
		if s.Subject != "" {
			parts = append(parts, "payload.subject == "+quote(s.Subject))
		}
	} else {
		parts = append(parts, "discriminator == "+quote(s.Name))
	}
	if sel := strings.TrimSpace(s.Selector); sel != "" {
		parts = append(parts, "("+sel+")")
	}
	return strings.Join(parts, " && ")
}

// TriggerObjects builds what CreateTrigger applies, in order: the binding,
// then (for a webhook) its ServiceAccount, Role, RoleBinding and token Secret.
func TriggerObjects(s TriggerSpec) ([]*unstructured.Unstructured, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	kind := TriggerWebhook
	if s.IsBus() {
		kind = TriggerBus
	}
	labels := map[string]any{LabelTrigger: kind}
	ref := map[string]any{"name": s.Template}
	if s.ClusterTemplate {
		ref["clusterScope"] = true
	}
	submit := map[string]any{"workflowTemplateRef": ref}
	if len(s.Params) > 0 {
		names := make([]string, 0, len(s.Params))
		for k := range s.Params {
			names = append(names, k)
		}
		sort.Strings(names)
		var params []any
		for _, k := range names {
			params = append(params, map[string]any{"name": k, "valueFrom": map[string]any{"event": s.Params[k]}})
		}
		submit["arguments"] = map[string]any{"parameters": params}
	}
	web := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": Group + "/" + Version,
		"kind":       "WorkflowEventBinding",
		"metadata":   map[string]any{"name": s.Name, "namespace": s.Namespace, "labels": labels},
		"spec": map[string]any{
			"event":  map[string]any{"selector": TriggerSelector(s)},
			"submit": submit,
		},
	}}
	out := []*unstructured.Unstructured{web}
	if s.IsBus() {
		return out, nil
	}
	sa := s.Name + "-webhook"
	obj := func(apiVersion, kind, name string, rest map[string]any) *unstructured.Unstructured {
		m := map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata":   map[string]any{"name": name, "namespace": s.Namespace, "labels": map[string]any{LabelTrigger: TriggerWebhook}},
		}
		for k, v := range rest {
			m[k] = v
		}
		return &unstructured.Unstructured{Object: m}
	}
	templateRule := map[string]any{"apiGroups": []any{Group}, "resources": []any{"workflowtemplates"}, "resourceNames": []any{s.Template}, "verbs": []any{"get"}}
	if s.ClusterTemplate {
		// A Role cannot grant a cluster-scoped read; every authenticated
		// user already reads the catalogue (adhar-workflow-catalog-reader).
		templateRule = nil
	}
	rules := []any{
		map[string]any{"apiGroups": []any{Group}, "resources": []any{"workfloweventbindings"}, "verbs": []any{"get", "list"}},
		map[string]any{"apiGroups": []any{Group}, "resources": []any{"workflows"}, "verbs": []any{"create"}},
	}
	if templateRule != nil {
		rules = append([]any{templateRule}, rules...)
	}
	out = append(out,
		obj("v1", "ServiceAccount", sa, nil),
		obj("rbac.authorization.k8s.io/v1", "Role", sa, map[string]any{"rules": rules}),
		obj("rbac.authorization.k8s.io/v1", "RoleBinding", sa, map[string]any{
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": sa},
			"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": sa, "namespace": s.Namespace}},
		}),
		TokenSecret(s.Namespace, s.Name),
	)
	return out, nil
}

// TokenSecret is a webhook's token Secret: the API server fills `token`.
func TokenSecret(namespace, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "kubernetes.io/service-account-token",
		"metadata": map[string]any{
			"name":        name + "-webhook-token",
			"namespace":   namespace,
			"labels":      map[string]any{LabelTrigger: TriggerWebhook},
			"annotations": map[string]any{"kubernetes.io/service-account.name": name + "-webhook"},
		},
	}}
}

// TriggerRow is one binding as listed.
type TriggerRow struct {
	Namespace     string   `json:"namespace"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"` // webhook, bus, or other (made by hand)
	Discriminator string   `json:"discriminator,omitempty"`
	EventType     string   `json:"eventType,omitempty"`
	Subject       string   `json:"subject,omitempty"`
	Template      string   `json:"template,omitempty"`
	Selector      string   `json:"selector"`
	Parameters    []string `json:"parameters,omitempty"`
}

// TriggerRowOf reads a WorkflowEventBinding.
func TriggerRowOf(u *unstructured.Unstructured) TriggerRow {
	r := TriggerRow{Namespace: u.GetNamespace(), Name: u.GetName()}
	r.Selector, _, _ = unstructured.NestedString(u.Object, "spec", "event", "selector")
	if m := discRE.FindStringSubmatch(r.Selector); m != nil {
		r.Discriminator, _ = strconv.Unquote(`"` + m[1] + `"`)
	}
	if m := typeRE.FindStringSubmatch(r.Selector); m != nil {
		r.EventType, _ = strconv.Unquote(`"` + m[1] + `"`)
	}
	if m := subjectRE.FindStringSubmatch(r.Selector); m != nil {
		r.Subject, _ = strconv.Unquote(`"` + m[1] + `"`)
	}
	switch {
	case r.Discriminator == DiscriminatorBus:
		r.Kind = TriggerBus
	case u.GetLabels()[LabelTrigger] == TriggerWebhook:
		r.Kind = TriggerWebhook
	default:
		r.Kind = "other"
	}
	name, _, _ := unstructured.NestedString(u.Object, "spec", "submit", "workflowTemplateRef", "name")
	if cs, _, _ := unstructured.NestedBool(u.Object, "spec", "submit", "workflowTemplateRef", "clusterScope"); cs && name != "" {
		r.Template = "cluster-template/" + name
	} else if name != "" {
		r.Template = "template/" + name
	}
	params, _, _ := unstructured.NestedSlice(u.Object, "spec", "submit", "arguments", "parameters")
	for _, p := range params {
		pm, _ := p.(map[string]any)
		n, _ := pm["name"].(string)
		ev, _, _ := unstructured.NestedString(pm, "valueFrom", "event")
		r.Parameters = append(r.Parameters, n+"="+ev)
	}
	return r
}

// EventPath is the argo-server path a sender posts to.
func EventPath(namespace, discriminator string) string {
	return "/api/v1/events/" + url.PathEscape(namespace) + "/" + url.PathEscape(discriminator)
}
