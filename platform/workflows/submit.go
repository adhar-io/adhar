/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package workflows

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Source is what a run is started from.
type Source struct {
	// Kind is "template", "cluster-template" or "cron".
	Kind string
	Name string
}

// ParseSource reads `template/NAME`, `cluster-template/NAME` or `cron/NAME`.
// A bare NAME is a WorkflowTemplate, the common case.
func ParseSource(ref string) (Source, error) {
	kind, name, ok := strings.Cut(strings.TrimSpace(ref), "/")
	if !ok {
		kind, name = "template", kind
	}
	switch kind {
	case "template", "workflowtemplate", "wftmpl":
		kind = "template"
	case "cluster-template", "clusterworkflowtemplate", "cwftmpl":
		kind = "cluster-template"
	case "cron", "cronworkflow", "cronwf":
		kind = "cron"
	default:
		return Source{}, fmt.Errorf("--from %q: expected template/NAME, cluster-template/NAME or cron/NAME", ref)
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return Source{}, fmt.Errorf("--from %q: %q is not a valid name: %s", ref, name, strings.Join(errs, "; "))
	}
	return Source{Kind: kind, Name: name}, nil
}

func (s Source) String() string { return s.Kind + "/" + s.Name }

// ParseParams reads repeated `-p key=value` flags. A key given twice is an
// error rather than last-one-wins: one of the two was a mistake, and the run
// would silently use the other.
func ParseParams(pairs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("-p %q: expected key=value", p)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("-p %s is given twice", k)
		}
		out[k] = v
	}
	return out, nil
}

// declaredArguments reads spec.arguments.parameters (a template's or a
// cron's workflowSpec's), in declaration order.
func declaredArguments(spec map[string]interface{}) []Parameter {
	raw, _, _ := unstructured.NestedSlice(spec, "arguments", "parameters")
	var out []Parameter
	for _, r := range raw {
		m, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		p := Parameter{}
		p.Name, _ = m["name"].(string)
		if v, ok := m["value"]; ok && v != nil {
			s := fmt.Sprint(v)
			p.Value = &s
		}
		if v, ok := m["default"]; ok && v != nil {
			s := fmt.Sprint(v)
			p.Default = &s
		}
		if e, ok := m["enum"].([]interface{}); ok {
			for _, x := range e {
				p.Enum = append(p.Enum, fmt.Sprint(x))
			}
		}
		p.Description, _ = m["description"].(string)
		if p.Name != "" {
			out = append(out, p)
		}
	}
	return out
}

// checkParams refuses a parameter the source does not declare and a value
// outside a declared enum, BEFORE anything reaches the cluster: Argo would
// accept the unknown name and the run would ignore it, which reads as a run
// that did not do what was asked.
func checkParams(declared []Parameter, given map[string]string) error {
	byName := map[string]Parameter{}
	var names []string
	for _, p := range declared {
		byName[p.Name] = p
		names = append(names, p.Name)
	}
	var keys []string
	for k := range given {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p, ok := byName[k]
		if !ok {
			if len(names) == 0 {
				return fmt.Errorf("-p %s: the source declares no parameters", k)
			}
			return fmt.Errorf("-p %s: not a parameter of the source (it declares %s)", k, strings.Join(names, ", "))
		}
		if len(p.Enum) > 0 && !contains(p.Enum, given[k]) {
			return fmt.Errorf("-p %s=%s: expected one of %s", k, given[k], strings.Join(p.Enum, ", "))
		}
	}
	return nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// paramList is given in the declared order first, then any others sorted,
// so the same submission always builds the same object.
func paramList(declared []Parameter, given map[string]string) []interface{} {
	var out []interface{}
	done := map[string]bool{}
	for _, p := range declared {
		if v, ok := given[p.Name]; ok {
			out = append(out, map[string]interface{}{"name": p.Name, "value": v})
			done[p.Name] = true
		}
	}
	var rest []string
	for k := range given {
		if !done[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		out = append(out, map[string]interface{}{"name": k, "value": given[k]})
	}
	return out
}

// BuildSubmission builds the Workflow that starts `src` in namespace with
// params. `source` is the WorkflowTemplate, ClusterWorkflowTemplate or
// CronWorkflow object, read by the caller AS THE CALLER (a template they
// cannot read is a template they cannot run).
//
// What it never does, and why (design 0026 INV-2, INV-3):
//   - it never sets a service account: the template's or the namespace's
//     default (`adhar-workflow`) applies, and choosing one is not the
//     submitter's call;
//   - it never inlines a template: templates and cluster templates are
//     referenced through workflowTemplateRef, which is the only shape Kyverno
//     admits in a workload namespace. A cron's workflowSpec is copied, the way
//     Argo's own `submit --from cron` does — it is itself GitOps-managed;
//   - it never writes adhar.io/submitted-by: Kyverno stamps that from the API
//     request, which is what makes it trustworthy for separation of duties.
func BuildSubmission(src Source, namespace string, source *unstructured.Unstructured, params map[string]string) (*unstructured.Unstructured, error) {
	var spec map[string]interface{}
	labels := map[string]interface{}{}
	switch src.Kind {
	case "template", "cluster-template":
		tspec, _, _ := unstructured.NestedMap(source.Object, "spec")
		if err := checkParams(declaredArguments(tspec), params); err != nil {
			return nil, err
		}
		ref := map[string]interface{}{"name": src.Name}
		if src.Kind == "cluster-template" {
			ref["clusterScope"] = true
			labels[LabelClusterWorkflowTemplate] = src.Name
		} else {
			labels[LabelWorkflowTemplate] = src.Name
		}
		spec = map[string]interface{}{"workflowTemplateRef": ref}
		if len(params) > 0 {
			spec["arguments"] = map[string]interface{}{"parameters": paramList(declaredArguments(tspec), params)}
		}
		if h := source.GetAnnotations()[AnnotationSpecHash]; h != "" && len(validation.IsValidLabelValue(h)) == 0 {
			labels[LabelTemplateSpecHash] = h
		}
	case "cron":
		ws, ok, _ := unstructured.NestedMap(source.Object, "spec", "workflowSpec")
		if !ok {
			return nil, fmt.Errorf("CronWorkflow %s has no spec.workflowSpec", src.Name)
		}
		if err := checkParams(declaredArguments(ws), params); err != nil {
			return nil, err
		}
		spec = runtime.DeepCopyJSON(ws)
		if len(params) > 0 {
			setParams(spec, params)
		}
		labels[LabelCronWorkflow] = src.Name
		if ref, ok, _ := unstructured.NestedMap(spec, "workflowTemplateRef"); ok {
			if n, _ := ref["name"].(string); n != "" {
				if cs, _ := ref["clusterScope"].(bool); cs {
					labels[LabelClusterWorkflowTemplate] = n
				} else {
					labels[LabelWorkflowTemplate] = n
				}
			}
		}
		// The cron's own workflowMetadata labels belong on the run too.
		if wm, ok, _ := unstructured.NestedStringMap(source.Object, "spec", "workflowMetadata", "labels"); ok {
			for k, v := range wm {
				if _, set := labels[k]; !set {
					labels[k] = v
				}
			}
		}
	default:
		return nil, fmt.Errorf("unknown source kind %q", src.Kind)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": Group + "/" + Version,
		"kind":       "Workflow",
		"metadata": map[string]interface{}{
			"generateName": generateNameFor(src.Name),
			"namespace":    namespace,
			"labels":       labels,
		},
		"spec": spec,
	}}, nil
}

// generateNameFor leaves room for the five random characters the API server
// appends, inside the 63 a pod-name-derived label value allows.
func generateNameFor(name string) string {
	const max = 63 - 5 - 1
	if len(name) > max {
		name = strings.TrimRight(name[:max], "-.")
	}
	return name + "-"
}

// setParams overrides spec.arguments.parameters by name, appending new ones.
func setParams(spec map[string]interface{}, params map[string]string) {
	declared := declaredArguments(spec)
	merged := map[string]string{}
	for _, p := range declared {
		if p.Value != nil {
			merged[p.Name] = *p.Value
		}
	}
	for k, v := range params {
		merged[k] = v
	}
	args, _ := spec["arguments"].(map[string]interface{})
	if args == nil {
		args = map[string]interface{}{}
		spec["arguments"] = args
	}
	args["parameters"] = paramList(declared, merged)
}

// CheckTemplateParams refuses -p values a template does not declare (or that
// fall outside a declared enum), for a resubmission of a run that references
// it: the run's own spec carries only the arguments it was given, so without
// the template an undeclared name would be accepted and silently ignored.
func CheckTemplateParams(template *unstructured.Unstructured, params map[string]string) error {
	spec, _, _ := unstructured.NestedMap(template.Object, "spec")
	return checkParams(declaredArguments(spec), params)
}

// BuildResubmission builds a new run with the same source and arguments as
// `prev`, with params overriding, labelled as resubmitted from it — the
// non-memoized resubmit, which needs nothing but `create workflows` and so
// goes through the caller's kubeconfig (design 0026 §4.4). A memoized
// resubmit reuses the old run's outputs and only argo-server can do it.
func BuildResubmission(prev *unstructured.Unstructured, params map[string]string) (*unstructured.Unstructured, error) {
	spec, ok, _ := unstructured.NestedMap(prev.Object, "spec")
	if !ok {
		return nil, fmt.Errorf("%s/%s has no spec", prev.GetNamespace(), prev.GetName())
	}
	spec = runtime.DeepCopyJSON(spec)
	// What made the old run stop or pause is not part of what it was asked to do.
	delete(spec, "shutdown")
	delete(spec, "suspend")
	if len(params) > 0 {
		declared := declaredArguments(spec)
		if _, hasRef := spec["workflowTemplateRef"]; !hasRef {
			if err := checkParams(declared, params); err != nil {
				return nil, err
			}
		}
		setParams(spec, params)
	}
	labels := map[string]interface{}{LabelResubmittedFrom: prev.GetName()}
	for k, v := range prev.GetLabels() {
		switch {
		case k == LabelWorkflowTemplate, k == LabelClusterWorkflowTemplate, k == LabelCronWorkflow:
			labels[k] = v
		case strings.HasPrefix(k, argoLabelPrefix):
			// phase, completed, creator, …: Argo's record of the OLD run.
		case k == LabelSubmitter, k == LabelTemplateSpecHash:
			// The submitter is whoever resubmits (Kyverno stamps it); the
			// hash belongs to the version the old run used.
		default:
			labels[k] = v
		}
	}
	base := prev.GetName()
	if from := prev.GetLabels()[LabelResubmittedFrom]; from != "" {
		base = from
	}
	if gn := prev.GetGenerateName(); gn != "" {
		base = strings.TrimSuffix(gn, "-")
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": Group + "/" + Version,
		"kind":       "Workflow",
		"metadata": map[string]interface{}{
			"generateName": generateNameFor(base),
			"namespace":    prev.GetNamespace(),
			"labels":       labels,
		},
		"spec": spec,
	}}, nil
}
