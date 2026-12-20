package webhooks

// ProjectValidator enforces the hierarchical tenant quota on Project.
//
// Per-namespace ResourceQuotas (which the project composition already creates)
// stop one project exhausting the cluster. They do nothing about a team creating
// thirty individually-reasonable projects. This validator is the ceiling: on every
// create or update it sums what the owning team already holds and refuses the
// request if the total would exceed the team's declared allowance. A team is the
// pair (organisation, team): see TeamRef. The same request is then held to the
// ceiling of the whole organisation (organisationquota.go).
//
// It fails OPEN in three situations, each deliberate:
//   - no allowance ConfigMap, or no entry for the team and no `default` → nothing
//     is enforced. Shipping this must not start rejecting projects on clusters
//     that never opted in.
//   - the ConfigMap exists but the team's entry does not parse → admit, and say so
//     in the log. A typo in one team's ceiling must not block every other team.
//   - the API read fails → admit. An admission webhook that denies on its own
//     transient errors takes self-service down with it.
//
// It fails CLOSED on exactly one thing: a request whose own quota strings are
// unparseable. That is the caller's input, and accepting it would let a typo buy
// unlimited capacity.

import (
	"context"
	"fmt"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// projectListGVK is the XRD in configuration/xrd/project.xrd.yaml.
// Listed as unstructured because the XR has no generated Go type — Crossplane
// creates the CRD from the XRD at install time.
var projectListGVK = schema.GroupVersionKind{
	Group:   "platform.adhar.io",
	Version: "v1alpha1",
	Kind:    "ProjectList",
}

// ProjectValidator needs a reader because a ceiling is a property of the TEAM —
// the (organisation, team) pair — which cannot be known from the object under
// admission alone.
type ProjectValidator struct {
	Client    client.Client
	Namespace string
}

func (v *ProjectValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	log := ctrllog.FromContext(ctx).WithName("tenant-quota")

	obj, old, err := decodePair(req)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if obj.GetDeletionTimestamp() != nil {
		// Crossplane removes its finalizer with an UPDATE: a project over a ceiling
		// that was lowered since could otherwise never finish being deleted.
		return admission.Allowed("being deleted")
	}

	incoming, team, err := projectRequestFrom(obj)
	if err != nil {
		// The caller's own numbers. Fail closed.
		return admission.Denied(err.Error())
	}
	if refusal := organisationVerdict(ctx, v.Client, v.Namespace, obj, old); refusal != "" {
		return admission.Denied(refusal)
	}
	if team.Team == "" {
		// A project with no team has no tenant to charge; the composition's own
		// required-field validation owns that complaint, not this one.
		return admission.Allowed("no team declared; tenant quota not applicable")
	}

	tenants := newTenancy(v.Client, v.Namespace)
	if team.Organisation, err = tenants.organisationOf(ctx, obj); err != nil {
		log.Info("tenant quota not enforced: could not read the project's namespace", "team", team.String(), "error", err.Error())
		return admission.Allowed("tenant quota unavailable")
	}
	allow, found, err := v.allowanceFor(ctx, team)
	if err != nil {
		log.Info("tenant quota not enforced: could not read the allowance", "team", team.String(), "error", err.Error())
		return admission.Allowed("tenant quota unavailable")
	}
	if !found {
		return admission.Allowed(fmt.Sprintf("no tenant quota declared for team %q", team.String()))
	}

	existing, err := v.projectsOfTeam(ctx, tenants, team)
	if err != nil {
		log.Info("tenant quota not enforced: could not list the team's projects", "team", team.String(), "error", err.Error())
		return admission.Allowed("tenant usage unavailable")
	}

	usage, err := SumUsage(existing, incoming.Name)
	if err != nil {
		// One malformed sibling must not block a well-formed request, but it does
		// mean the total is unknown — so say which project is at fault.
		log.Info("tenant quota not enforced: a sibling project has an unparseable quota", "team", team.String(), "error", err.Error())
		return admission.Allowed("tenant usage unparseable")
	}

	if old != nil {
		if was, itsTeam, err := projectRequestFrom(old); err == nil && itsTeam.Team == team.Team {
			allow = allow.forChange(was, incoming)
		}
	}
	verdict, err := Check(allow, usage, incoming)
	if err != nil {
		return admission.Denied(err.Error())
	}
	if !verdict.Allowed {
		return admission.Denied(DenyMessage(team, verdict))
	}
	return admission.Allowed("within the team's tenant quota")
}

// allowanceFor resolves a team's ceiling from the first of AllowanceKeys that the
// ConfigMap declares: `<organisation>.<team>`, the legacy bare `<team>` for the
// platform organisation only, then `default`.
func (v *ProjectValidator) allowanceFor(ctx context.Context, team TeamRef) (Allowance, bool, error) {
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: v.Namespace, Name: TenantQuotaConfigMap}
	if err := v.Client.Get(ctx, key, &cm); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return Allowance{}, false, nil // not opted in
		}
		return Allowance{}, false, err
	}
	if _, legacy := cm.Data[team.Team]; legacy && team.Organisation != PlatformOrganisation {
		// Before 2026-12-01 a bare slug was every organisation's team of that name.
		// It is the platform organisation's now; say so where an operator looks.
		ctrllog.FromContext(ctx).WithName("tenant-quota").Info("a bare team entry no longer applies to a tenant team; key it by organisation",
			"entry", team.Team, "team", team.String(), "use", team.Key())
	}
	for _, k := range AllowanceKeys(team) {
		raw, ok := cm.Data[k]
		if !ok {
			continue
		}
		a, err := ParseAllowance(raw)
		if err != nil {
			// A typo in one entry must not deny every team.
			return Allowance{}, false, fmt.Errorf("parsing the allowance %q for %s: %w", k, team.String(), err)
		}
		return a, true, nil
	}
	return Allowance{}, false, nil
}

// projectsOfTeam lists the Projects of this team OF THIS ORGANISATION: another
// organisation's team with the same slug is another tenant, and summing its
// projects here charged one tenant for the other's usage.
func (v *ProjectValidator) projectsOfTeam(ctx context.Context, tenants *tenancy, team TeamRef) ([]ProjectRequest, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(projectListGVK)
	if err := v.Client.List(ctx, list); err != nil {
		return nil, err
	}
	var out []ProjectRequest
	for i := range list.Items {
		pr, t, err := projectRequestFrom(&list.Items[i])
		if t.Team == team.Team {
			org, oerr := tenants.organisationOf(ctx, &list.Items[i])
			if oerr != nil {
				return nil, oerr
			}
			t.Organisation = org
		}
		if err != nil || t != team {
			// A sibling we cannot parse is surfaced by SumUsage only if it belongs
			// to this team; one that fails to parse AND has no readable team is
			// not attributable to anyone, so it is skipped rather than guessed at.
			if err != nil && t == team {
				out = append(out, pr) // keep it so SumUsage reports the real problem
			}
			continue
		}
		out = append(out, pr)
	}
	return out, nil
}

// projectRequestFrom pulls the quota-relevant fields off a Project.
func projectRequestFrom(obj *unstructured.Unstructured) (ProjectRequest, TeamRef, error) {
	params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	if params == nil {
		return ProjectRequest{}, TeamRef{}, fmt.Errorf("spec.parameters is missing")
	}
	str := func(k string) string {
		s, _, _ := unstructured.NestedString(params, k)
		return s
	}
	name := str("name")
	if name == "" {
		name = obj.GetName()
	}
	pods, _, _ := unstructured.NestedInt64(params, "podQuota")
	return ProjectRequest{
		Name:        name,
		CPUQuota:    str("cpuQuota"),
		MemoryQuota: str("memoryQuota"),
		PodQuota:    pods,
	}, NewTeamRef(str("organisation"), str("team")), nil
}
