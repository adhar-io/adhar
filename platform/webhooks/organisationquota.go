package webhooks

// One ceiling over everything an organisation's projects may consume (2026-12-19).
//
// A team's ceiling (tenantquota.go) bounds one team. An organisation may have any
// number of teams, and its administrators create them, so the sum over an
// organisation had no limit at all. Two more entries of the same ConfigMap set one:
//
//   adhar-system/adhar-tenant-quotas
//     organisation_acme: |      # every project of organisation `acme` together
//       cpu: "256"
//       memory: 512Gi
//       pods: "1500"
//       projects: 20
//     organisation_default: |   # every tenant organisation without its own entry
//       cpu: "128"
//
// Neither a team's slug nor an organisation's can hold `_`, so these are no team's
// key. `organisation_default` leaves the platform's own organisation alone: its
// project is created by `adhar up`, before an operator has chosen any number.
//
// WHAT IS SUMMED is what the cluster will actually let the organisation use: the
// ResourceQuota of every namespace its Projects, Environments and AgentWorkloads
// hold. `cpuQuota: 16` on a Project is 16 for its home namespace and 16 for EACH of
// its environments, 64 in all, and it is counted as 64. (A team's ceiling counts a
// project's declared number once, whatever its environments; that is what existing
// entries were written against, so it stays.) One namespace is counted once however
// many objects name it: a Project and the Environment it composes are the same
// capacity. The organisation's home namespace, its CI sandbox and its pull-request
// previews are not projects and have their own limits.
//
// Which organisation an object belongs to is its NAMESPACE's, set by the platform,
// wherever the namespace has one. `organisation:` is the author's to write, and a
// tenant that named another there could use up the other's ceiling with objects the
// compositions then refuse.
//
// Everything that only lowers or keeps the total is admitted, over the ceiling or
// not: an operator who lowers a ceiling must not stop Crossplane from updating the
// projects that exist, or from finishing their deletion.

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// OrganisationQuotaPrefix starts an organisation's entry in TenantQuotaConfigMap.
const OrganisationQuotaPrefix = "organisation_"

const (
	kindProject       = "Project"
	kindEnvironment   = "Environment"
	kindAgentWorkload = "AgentWorkload"
)

// GrantingKinds compose a namespace with a ResourceQuota for an organisation
// (TestEveryTenantQuotaIsCountedInTheOrganisations).
var GrantingKinds = []string{kindProject, kindEnvironment, kindAgentWorkload}

// OrganisationAllowanceKeys lists the ConfigMap keys that may hold an
// organisation's ceiling, most specific first.
func OrganisationAllowanceKeys(org string) []string {
	keys := []string{OrganisationQuotaPrefix + org}
	if org != PlatformOrganisation {
		keys = append(keys, OrganisationQuotaPrefix+TenantQuotaDefaultKey)
	}
	return keys
}

// grant is what the ResourceQuota of one namespace allows.
type grant struct {
	cpu, memory resource.Quantity
	pods        int64
}

// commitment is what a set of objects grants: one grant per namespace.
type commitment struct {
	namespaces map[string]grant
	projects   map[string]bool
}

func newCommitment() commitment {
	return commitment{namespaces: map[string]grant{}, projects: map[string]bool{}}
}

func larger(a, b resource.Quantity) resource.Quantity {
	if a.Cmp(b) >= 0 {
		return a
	}
	return b
}

// with merges two commitments. A namespace both hold counts once, at the larger.
func (c commitment) with(o commitment) commitment {
	out := newCommitment()
	for _, from := range []commitment{c, o} {
		for ns, g := range from.namespaces {
			have := out.namespaces[ns]
			out.namespaces[ns] = grant{cpu: larger(have.cpu, g.cpu), memory: larger(have.memory, g.memory), pods: max(have.pods, g.pods)}
		}
		for p := range from.projects {
			out.projects[p] = true
		}
	}
	return out
}

func (c commitment) total() Usage {
	u := Usage{Projects: len(c.projects)}
	for _, g := range c.namespaces {
		u.CPU.Add(g.cpu)
		u.Memory.Add(g.memory)
		u.Pods += g.pods
	}
	return u
}

// commitmentOf reads what one object grants, as its composition renders it.
func commitmentOf(obj *unstructured.Unstructured) (commitment, error) {
	c := newCommitment()
	params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	name := str(params, "name")
	if name == "" {
		name = obj.GetName()
	}
	add := func(namespace string, quotas map[string]any, cpu, memory, pods string) error {
		var g grant
		for _, axis := range []struct {
			key  string
			into *resource.Quantity
		}{{cpu, &g.cpu}, {memory, &g.memory}} {
			raw := str(quotas, axis.key)
			if raw == "" {
				continue
			}
			q, err := resource.ParseQuantity(raw)
			if err != nil {
				return fmt.Errorf("%s %s %q: %w", obj.GetKind(), axis.key, raw, err)
			}
			*axis.into = q
		}
		g.pods, _, _ = unstructured.NestedInt64(quotas, pods)
		c.namespaces[namespace] = g
		return nil
	}
	switch obj.GetKind() {
	case kindProject:
		c.projects[name] = true
		org := str(params, "organisation")
		if org == "" {
			org = PlatformOrganisation
		}
		// A project named after its organisation lives in the organisation's home
		// namespace and composes no quota there.
		if name != org {
			if err := add(name, params, "cpuQuota", "memoryQuota", "podQuota"); err != nil {
				return c, err
			}
		}
		envs, _, _ := unstructured.NestedSlice(params, "environments")
		if len(envs) == 0 {
			envs = []any{map[string]any{"name": "dev"}, map[string]any{"name": "test"}, map[string]any{"name": "prod"}}
		}
		for _, raw := range envs {
			env, _ := raw.(map[string]any)
			own := map[string]any{}
			for _, k := range []string{"cpuQuota", "memoryQuota", "podQuota"} {
				// Empty and zero mean "the project's", as in the composition.
				if v, ok := env[k]; ok && v != "" && v != int64(0) {
					own[k] = v
				} else if v, ok := params[k]; ok {
					own[k] = v
				}
			}
			namespace := str(env, "namespace")
			if namespace == "" {
				namespace = name + "-" + str(env, "name")
			}
			if err := add(namespace, own, "cpuQuota", "memoryQuota", "podQuota"); err != nil {
				return c, err
			}
		}
	case kindEnvironment:
		return c, add(name, params, "cpuQuota", "memoryQuota", "podQuota")
	case kindAgentWorkload:
		// The schema's defaults sit under `resources` and are not filled in when the
		// whole block is left out; the composition then uses the same numbers.
		resources := map[string]any{"cpu": "2", "memory": "4Gi", "pods": int64(10)}
		declared, _, _ := unstructured.NestedMap(params, "resources")
		for k, v := range declared {
			resources[k] = v
		}
		environment := str(params, "environment")
		if environment == "" {
			environment = "dev"
		}
		return c, add(name+"-"+environment, resources, "cpu", "memory", "pods")
	}
	return c, nil
}

// QuotaGrantedBy is what one object adds to its organisation's total when nothing
// else of the organisation names the same namespaces.
func QuotaGrantedBy(obj *unstructured.Unstructured) (Usage, error) {
	c, err := commitmentOf(obj)
	return c.total(), err
}

func str(m map[string]any, key string) string {
	s, _, _ := unstructured.NestedString(m, key)
	return s
}

// tenancy answers which organisation objects belong to, reading each namespace once.
type tenancy struct {
	reader    client.Reader
	namespace string // the platform's own
	seen      map[string]string
}

func newTenancy(r client.Reader, namespace string) *tenancy {
	return &tenancy{reader: r, namespace: namespace, seen: map[string]string{}}
}

// organisationOf is the organisation of the object's namespace, and only where the
// platform put none on it (adhar-system) the object's own parameter.
func (t *tenancy) organisationOf(ctx context.Context, obj *unstructured.Unstructured) (string, error) {
	if ns := obj.GetNamespace(); ns != "" && ns != t.namespace {
		org, ok := t.seen[ns]
		if !ok {
			var n corev1.Namespace
			if err := t.reader.Get(ctx, client.ObjectKey{Name: ns}, &n); client.IgnoreNotFound(err) != nil {
				return "", err
			}
			for _, label := range []string{"adhar.io/organisation", "adhar.io/org", "adhar.io/tenant"} {
				if org == "" {
					org = n.Labels[label]
				}
			}
			t.seen[ns] = org
		}
		if org != "" {
			return org, nil
		}
	}
	org, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "organisation")
	if org == "" {
		org = PlatformOrganisation
	}
	return org, nil
}

// organisationVerdict decides whether `obj` (replacing `old` on an UPDATE, nil on a
// CREATE) keeps its organisation within the organisation's ceiling. The string is
// the refusal, empty when admitted. Like the team's check it admits when it cannot
// know: no entry, an unreadable one, or a failed read.
func organisationVerdict(ctx context.Context, c client.Client, namespace string, obj, old *unstructured.Unstructured) string {
	log := ctrllog.FromContext(ctx).WithName("organisation-quota")
	t := newTenancy(c, namespace)
	org, err := t.organisationOf(ctx, obj)
	if err != nil {
		log.Info("organisation quota not enforced: could not read the object's namespace", "namespace", obj.GetNamespace(), "error", err.Error())
		return ""
	}
	allow, key, found, err := readAllowance(ctx, c, namespace, OrganisationAllowanceKeys(org))
	if err != nil {
		log.Info("organisation quota not enforced: could not read the allowance", "organisation", org, "error", err.Error())
		return ""
	}
	if !found {
		return ""
	}
	mine, err := commitmentOf(obj)
	if err != nil {
		return err.Error() // the caller's own numbers: fail closed
	}

	others := newCommitment()
	for _, kind := range GrantingKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: "platform.adhar.io", Version: "v1alpha1", Kind: kind + "List"})
		if err := c.List(ctx, list); err != nil {
			if meta.IsNoMatchError(err) {
				continue // not installed on this cluster
			}
			log.Info("organisation quota not enforced: could not list its objects", "organisation", org, "kind", kind, "error", err.Error())
			return ""
		}
		for i := range list.Items {
			it := &list.Items[i]
			if kind == obj.GetKind() && it.GetNamespace() == obj.GetNamespace() && it.GetName() == obj.GetName() {
				continue
			}
			itsOrg, err := t.organisationOf(ctx, it)
			if err != nil {
				log.Info("organisation quota not enforced: could not read a namespace", "namespace", it.GetNamespace(), "error", err.Error())
				return ""
			}
			if itsOrg != org {
				continue
			}
			theirs, err := commitmentOf(it)
			if err != nil {
				// Its composition cannot render that quota either, so it grants
				// nothing. One such object must not switch the ceiling off.
				log.Info("not counted: unreadable quota", "organisation", org, "kind", kind, "name", it.GetName(), "error", err.Error())
				continue
			}
			others = others.with(theirs)
		}
	}
	before := others
	if old != nil {
		if had, err := commitmentOf(old); err == nil {
			before = others.with(had)
		}
	}
	reasons := overCeiling(allow, before.total(), others.with(mine).total())
	if len(reasons) == 0 {
		return ""
	}
	return fmt.Sprintf("organisation %q would exceed its quota over all its projects: %s. Lower the quotas, or have a platform administrator raise %q in ConfigMap %s/%s.",
		org, strings.Join(reasons, "; "), key, namespace, TenantQuotaConfigMap)
}

// overCeiling names every axis that goes over, or further over, the ceiling.
func overCeiling(allow Allowance, before, after Usage) []string {
	var reasons []string
	quantity := func(axis string, limit, was, is resource.Quantity) {
		if !limit.IsZero() && is.Cmp(limit) > 0 && is.Cmp(was) > 0 {
			reasons = append(reasons, fmt.Sprintf("%s: %s granted now, %s with this, limit %s", axis, was.String(), is.String(), limit.String()))
		}
	}
	count := func(axis string, limit, was, is int64) {
		if limit > 0 && is > limit && is > was {
			reasons = append(reasons, fmt.Sprintf("%s: %d now, %d with this, limit %d", axis, was, is, limit))
		}
	}
	quantity("cpu", allow.CPU, before.CPU, after.CPU)
	quantity("memory", allow.Memory, before.Memory, after.Memory)
	count("pods", allow.Pods, before.Pods, after.Pods)
	count("projects", int64(allow.Projects), int64(before.Projects), int64(after.Projects))
	sort.Strings(reasons)
	return reasons
}

// readAllowance returns the first of `keys` the ConfigMap declares.
func readAllowance(ctx context.Context, c client.Reader, namespace string, keys []string) (Allowance, string, bool, error) {
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: TenantQuotaConfigMap}, &cm); err != nil {
		return Allowance{}, "", false, client.IgnoreNotFound(err) // absent: not opted in
	}
	for _, k := range keys {
		raw, ok := cm.Data[k]
		if !ok {
			continue
		}
		a, err := ParseAllowance(raw)
		if err != nil {
			return Allowance{}, k, false, fmt.Errorf("parsing the allowance %q: %w", k, err)
		}
		return a, k, true, nil
	}
	return Allowance{}, "", false, nil
}

// decodePair returns the object under admission and, on an UPDATE, what it replaces.
func decodePair(req admission.Request) (obj, old *unstructured.Unstructured, err error) {
	obj = &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(req.Object.Raw); err != nil {
		return nil, nil, err
	}
	if len(req.OldObject.Raw) > 0 {
		old = &unstructured.Unstructured{}
		if err := old.UnmarshalJSON(req.OldObject.Raw); err != nil {
			return nil, nil, err
		}
	}
	return obj, old, nil
}

// OrganisationQuotaValidator holds the kinds that are not Projects to the ceiling.
// An Environment or an AgentWorkload can be declared on its own, so a limit on
// Projects alone would be walked around by not using one. What a Project composes
// itself is already counted in the Project and adds nothing.
type OrganisationQuotaValidator struct {
	Client    client.Client
	Namespace string
}

func (v *OrganisationQuotaValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	obj, old, err := decodePair(req)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if obj.GetDeletionTimestamp() != nil {
		return admission.Allowed("being deleted")
	}
	if refusal := organisationVerdict(ctx, v.Client, v.Namespace, obj, old); refusal != "" {
		return admission.Denied(refusal)
	}
	return admission.Allowed("within the organisation's quota")
}
