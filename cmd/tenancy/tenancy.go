/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package tenancy provides `adhar organisation` and `adhar team`: the top two
// levels of the ownership hierarchy (ADR-0026), declared through the control
// plane exactly as the Console declares them.
//
// An organisation or a team is an XR in adhar-system (`Organisation`, `Team`,
// platform.adhar.io). The compositions grant everything that hangs off it — the
// home namespace and quota, role bindings, the Gitea organisation and team,
// Harbor, object storage, messaging and the delivery credentials. What they do
// NOT do is create the Keycloak groups those role bindings name
// (`org-<org>`, `org-<org>-admin`, `ws-team-<org>.<team>`): Keycloak is the only
// user store and the Console is its only writer. The Console adopts tenancy
// declared on the cluster (adhar-console tenancy/adopt-declared.ts): within a
// minute of an XR being Synced it creates the groups and its directory entry, so
// the organisation can be opened. That is why every XR this package writes is
// labelled `adhar.io/managed-by: adhar-cli` and never `adhar-console`: the
// Console skips XRs carrying its own label, assuming it already holds their
// record, and an organisation declared under that label would get no groups.
//
// The rules below are the Console's (control-plane.ts), ported rather than
// approximated, because the two must agree on which object composes which
// subject:
//
//   - an XR is identified by what it composes (its `name` parameter, and for a
//     team its organisation), not by its object name;
//   - an XR declared by anyone else (the platform's `Organisation/adhar`, the
//     Console's own) is left alone: the subject exists, which is the goal;
//   - a name held by a DIFFERENT subject is refused, never written over;
//   - a team's object name is `<org>-<team>`, which collides ((acme, x-y) and
//     (acme-x, y)), so a taken name falls back to the same deterministic
//     `<org>-<team>-<fnv6>` the Console uses.
//
// Deleting an organisation or team is deliberately not here: the Console's
// delete also removes the Keycloak groups and the directory entry, refuses
// while other people are members, and reserves the name until a platform admin
// purges what the organisation left behind. Deleting only the XR would leave
// all of that orphaned.
package tenancy

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

const (
	// FieldManager is the server-side-apply manager and the managed-by label
	// value of every tenancy XR this CLI declares.
	FieldManager = "adhar-cli"
	// consoleManager is the Console's label value; the Console adopts any
	// tenancy XR NOT carrying it.
	consoleManager = "adhar-console"
	managedByLabel = "adhar.io/managed-by"

	kindOrganisation = "Organisation"
	kindTeam         = "Team"
	kindProject      = "Project"

	// DefaultTeamSlug and DefaultTeamName are every organisation's first team
	// (adhar-console tenancy/defaults.ts): its own Platform Team.
	DefaultTeamSlug = "platform"
	DefaultTeamName = "Platform Team"

	// PlatformOrg is the platform's own organisation, declared by the stack.
	PlatformOrg = "adhar"
)

// Namespace is where every tenancy XR lives; the compositions refuse any other.
var Namespace = globals.AdharSystemNamespace

var plurals = map[string]string{
	kindOrganisation: "organisations",
	kindTeam:         "teams",
	kindProject:      "projects",
}

// newSlugRe is the Organisation/Team XRD pattern with its 40-character limit.
var newSlugRe = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

// reservedOrgNames are the names the Organisation composition refuses
// (compositions/organisation/local.yaml): an organisation composes and OWNS its
// home namespace, so one named after a system namespace would adopt it and
// delete it with itself.
var reservedOrgNames = map[string]bool{
	"default": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
	"adhar-system": true, "kube-root-ca.crt": true, "dev": true, "test": true, "prod": true,
	"local-path-storage": true, "adhar-environments": true, "library": true,
}

// reservedTeamNames already exist in every organisation's Gitea.
var reservedTeamNames = map[string]bool{"owners": true, "members": true, "delivery": true}

// ValidateOrganisationSlug refuses, before anything is written, every name the
// XRD or the composition would refuse after it was accepted.
func ValidateOrganisationSlug(slug string) error {
	if !newSlugRe.MatchString(slug) {
		return fmt.Errorf("organisation name %q is not valid: start with a letter, then lowercase letters, digits and dashes, at most 40 characters, not ending in a dash", slug)
	}
	if strings.HasSuffix(slug, "-admin") {
		return fmt.Errorf("organisation name %q may not end in -admin: its member group org-%s would be the admin group of organisation %q", slug, slug, strings.TrimSuffix(slug, "-admin"))
	}
	if reservedOrgNames[slug] || strings.HasPrefix(slug, "kube-") || strings.HasPrefix(slug, "adhar-ci-sandbox") {
		return fmt.Errorf("organisation name %q is reserved: an organisation owns the namespace of its name, and %q is the platform's or Kubernetes'", slug, slug)
	}
	return nil
}

// ValidateTeamSlug refuses a team name the XRD or the composition would refuse.
func ValidateTeamSlug(slug string) error {
	if !newSlugRe.MatchString(slug) {
		return fmt.Errorf("team name %q is not valid: start with a letter, then lowercase letters, digits and dashes, at most 40 characters, not ending in a dash", slug)
	}
	if reservedTeamNames[slug] {
		return fmt.Errorf("team name %q is reserved in every organisation's Gitea (owners = its admins, members = all its members, delivery = its delivery bot); choose another", slug)
	}
	return nil
}

// OrgMemberGroup, OrgAdminGroup and TeamGroup are the Keycloak groups the
// compositions bind and the Console creates.
func OrgMemberGroup(org string) string  { return "org-" + org }
func OrgAdminGroup(org string) string   { return "org-" + org + "-admin" }
func TeamGroup(org, team string) string { return "ws-team-" + org + "." + team }
func teamObjectName(org, team string) string {
	n := org + "-" + team
	if len(n) > 63 {
		n = n[:63]
	}
	return strings.TrimRight(n, "-")
}

// OrganisationParams are the flags of `adhar organisation create`.
type OrganisationParams struct {
	Slug, DisplayName, Description string
	CPU, Memory                    string
	Pods                           int64
}

// OrganisationXR is the Organisation the Console's organisationManifest makes,
// labelled as this CLI's.
func OrganisationXR(p OrganisationParams) *unstructured.Unstructured {
	params := map[string]interface{}{
		"name":                    p.Slug,
		"displayName":             firstNonEmpty(p.DisplayName, p.Slug),
		"createGiteaOrganisation": true,
	}
	if d := strings.TrimSpace(p.Description); d != "" {
		params["description"] = d
	}
	// Quotas only when asked for: the XRD's defaults stay the defaults, and a
	// re-run does not take ownership of fields nobody set.
	if p.CPU != "" {
		params["cpuQuota"] = p.CPU
	}
	if p.Memory != "" {
		params["memoryQuota"] = p.Memory
	}
	if p.Pods > 0 {
		params["podQuota"] = p.Pods
	}
	xr := helpers.NewDefaultXR(kindOrganisation, p.Slug, Namespace, map[string]interface{}{"parameters": params})
	addLabels(xr, map[string]string{"adhar.io/organisation": p.Slug})
	return xr
}

// TeamParams are the flags of `adhar team create`.
type TeamParams struct {
	Slug, Organisation, DisplayName, Description, GiteaPermission string
}

// TeamXR is the Team the Console's teamManifest makes, labelled as this CLI's.
func TeamXR(p TeamParams) *unstructured.Unstructured {
	params := map[string]interface{}{
		"name":         p.Slug,
		"organisation": p.Organisation,
		"displayName":  firstNonEmpty(p.DisplayName, p.Slug),
	}
	if d := strings.TrimSpace(p.Description); d != "" {
		params["description"] = d
	}
	if p.GiteaPermission != "" {
		params["giteaPermission"] = p.GiteaPermission
	}
	xr := helpers.NewDefaultXR(kindTeam, teamObjectName(p.Organisation, p.Slug), Namespace, map[string]interface{}{"parameters": params})
	addLabels(xr, map[string]string{"adhar.io/organisation": p.Organisation, "adhar.io/team": p.Slug})
	return xr
}

// DefaultProjectXR is an organisation's first project, as the Console's
// onboarding journey declares it: named after the organisation, owned by its
// Platform Team, living in the organisation's home namespace with environments
// `<org>-dev|test|prod`.
func DefaultProjectXR(org, displayName, description string) *unstructured.Unstructured {
	params := map[string]interface{}{
		"name":         org,
		"organisation": org,
		"team":         DefaultTeamSlug,
		"description":  firstNonEmpty(strings.TrimSpace(description), fmt.Sprintf("The default project of %s.", firstNonEmpty(displayName, org))),
	}
	xr := helpers.NewDefaultXR(kindProject, org, Namespace, map[string]interface{}{"parameters": params})
	addLabels(xr, map[string]string{"adhar.io/organisation": org, "adhar.io/team": DefaultTeamSlug, "adhar.io/project": org})
	return xr
}

func addLabels(xr *unstructured.Unstructured, extra map[string]string) {
	l := xr.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	for k, v := range extra {
		l[k] = v
	}
	xr.SetLabels(l)
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// DisambiguatedTeamName is adhar-console's disambiguatedTeamName: FNV-1a (32
// bit) over `<org>\0<team>`, six hex digits appended to the object name cut to
// 56 characters. Byte for byte the same, so the Console and the CLI pick the
// same object for the same team.
func DisambiguatedTeamName(org, team string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(org + "\x00" + team))
	base := teamObjectName(org, team)
	if len(base) > 63-7 {
		base = base[:63-7]
	}
	base = strings.TrimRight(base, "-")
	return fmt.Sprintf("%s-%s", base, fmt.Sprintf("%08x", h.Sum32())[:6])
}

// Store is the slice of the Kubernetes API the commands need; the dynamic
// client in production, an in-memory map in tests.
type Store interface {
	List(ctx context.Context, kind string) ([]unstructured.Unstructured, error)
	Get(ctx context.Context, kind, name string) (*unstructured.Unstructured, error)
	Apply(ctx context.Context, obj *unstructured.Unstructured) (*unstructured.Unstructured, error)
}

// NewStore is swapped in tests.
var NewStore = func() (Store, error) {
	c, err := helpers.DynamicClient()
	if err != nil {
		return nil, err
	}
	return dynamicStore{c: c}, nil
}

// Action is what Resolve decided to do with a manifest.
type Action int

const (
	// ActionApply writes the manifest under Target.Name.
	ActionApply Action = iota
	// ActionSkip writes nothing: the subject is already declared by someone else.
	ActionSkip
	// ActionRefuse writes nothing: the name holds a different subject.
	ActionRefuse
)

// Target is where (and whether) a manifest is written.
type Target struct {
	Action  Action
	Name    string
	Reason  string
	Adopted bool
}

// sameSubject reports whether an existing XR's parameters compose what the
// manifest asks for: the same `name`, and for a team or project the same
// organisation.
func sameSubject(m *unstructured.Unstructured, existing map[string]interface{}) bool {
	if existing == nil {
		return false
	}
	want := param(m, "name")
	if want == "" || existing["name"] != want {
		return false
	}
	if m.GetKind() == kindTeam || m.GetKind() == kindProject {
		return existing["organisation"] == param(m, "organisation")
	}
	return true
}

func param(o *unstructured.Unstructured, key string) string {
	s, _, _ := unstructured.NestedString(o.Object, "spec", "parameters", key)
	return s
}

func paramsOf(o *unstructured.Unstructured) map[string]interface{} {
	p, _, _ := unstructured.NestedMap(o.Object, "spec", "parameters")
	return p
}

func differentSubject(m *unstructured.Unstructured, name string) Target {
	return Target{Action: ActionRefuse, Name: name,
		Reason: fmt.Sprintf("%s/%s belongs to a different %s", m.GetKind(), name, strings.ToLower(m.GetKind()))}
}

// Resolve decides where to write m (adhar-console resolveXrTarget).
func Resolve(ctx context.Context, s Store, m *unstructured.Unstructured) Target {
	own := m.GetName()
	items, err := s.List(ctx, m.GetKind())
	if err != nil {
		// The collection cannot be listed (no CRD, no permission): read the one
		// object at our name, and refuse it if it composes something else.
		got, gerr := s.Get(ctx, m.GetKind(), own)
		if gerr == nil && got != nil && !sameSubject(m, paramsOf(got)) {
			return differentSubject(m, own)
		}
		return Target{Action: ActionApply, Name: own}
	}
	for i := range items {
		it := &items[i]
		if !sameSubject(m, paramsOf(it)) {
			continue
		}
		if it.GetLabels()[managedByLabel] != FieldManager {
			return Target{Action: ActionSkip, Name: it.GetName(),
				Reason: fmt.Sprintf("%s/%s is already declared by %s", m.GetKind(), it.GetName(), declaredBy(it))}
		}
		return Target{Action: ActionApply, Name: it.GetName(), Adopted: it.GetName() != own}
	}
	taken := func(name string) bool {
		for i := range items {
			if items[i].GetName() == name {
				return true
			}
		}
		return false
	}
	if !taken(own) {
		return Target{Action: ActionApply, Name: own}
	}
	if m.GetKind() == kindTeam {
		if alt := DisambiguatedTeamName(param(m, "organisation"), param(m, "name")); !taken(alt) {
			return Target{Action: ActionApply, Name: alt}
		}
	}
	return differentSubject(m, own)
}

// argoTrackingAnnotation is how Argo CD marks what it applied:
// `<application>:<group>/<kind>:<namespace>/<name>`.
const argoTrackingAnnotation = "argocd.argoproj.io/tracking-id"

// declaredBy names who declared an XR, for people: the CLI or the Console by
// their label, Argo CD (the platform stack, or a team's GitOps repository) by
// its tracking annotation, and anything else as applied by hand.
func declaredBy(o *unstructured.Unstructured) string {
	switch m := o.GetLabels()[managedByLabel]; m {
	case FieldManager:
		return "the CLI"
	case consoleManager:
		return "the Console"
	case "":
	default:
		return m
	}
	if id := o.GetAnnotations()[argoTrackingAnnotation]; id != "" {
		if app, _, ok := strings.Cut(id, ":"); ok && app != "" {
			return "Argo CD (" + app + ")"
		}
		return "Argo CD"
	}
	return "kubectl or another tool"
}

// Outcome is what Declare did with one manifest.
type Outcome struct {
	Kind, Name string
	Target     Target
	Err        error
}

// Declare resolves and applies m. It never writes over a subject it does not
// own, and reports a skip as success: the subject exists.
func Declare(ctx context.Context, s Store, m *unstructured.Unstructured) Outcome {
	t := Resolve(ctx, s, m)
	out := Outcome{Kind: m.GetKind(), Name: t.Name, Target: t}
	switch t.Action {
	case ActionSkip:
		return out
	case ActionRefuse:
		out.Err = errors.New(t.Reason)
		return out
	}
	obj := m.DeepCopy()
	obj.SetName(t.Name)
	if _, err := s.Apply(ctx, obj); err != nil {
		out.Err = fmt.Errorf("applying %s/%s: %w", m.GetKind(), t.Name, err)
	}
	return out
}

// FindOrganisation returns the Organisation XR whose `name` parameter is org.
// The bool is false when the cluster could not be asked (no CRD, no
// permission): that is "unknown", not "absent".
func FindOrganisation(ctx context.Context, s Store, org string) (*unstructured.Unstructured, bool) {
	items, err := s.List(ctx, kindOrganisation)
	if err != nil {
		return nil, false
	}
	for i := range items {
		if paramsOf(&items[i])["name"] == org {
			return &items[i], true
		}
	}
	return nil, true
}

/* ── readiness: what the control plane says, as the Console reads it ── */

// State is an XR's readiness (adhar-console readinessOf).
type State string

const (
	StateReady   State = "ready"
	StateWaiting State = "waiting"
	StateFailed  State = "failed"
	StateMissing State = "missing"
)

// gateCondition is the condition, besides Ready, that says a tenancy XR has
// done its work: the Organisation's setup Job, the Team's Gitea team, the
// Project's organisation and team resolving. A control plane older than the
// condition does not report it, and Ready alone decides there.
var gateCondition = map[string]string{
	kindOrganisation: "CredentialsReady",
	kindTeam:         "GiteaTeamReady",
	kindProject:      "TenancyReady",
}

var conditionOrder = []string{"Synced", "TenancyReady", "CredentialsReady", "GiteaTeamReady", "Ready"}

// Condition is one status condition.
type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// Readiness is an XR's state, why, and its conditions in a stable order.
type Readiness struct {
	State      State       `json:"state"`
	Detail     string      `json:"detail"`
	Conditions []Condition `json:"conditions,omitempty"`
}

var failedTimes = regexp.MustCompile(`failed (\d+) time`)

// ReadinessOf reads an XR (nil = absent) the way the Console does.
func ReadinessOf(kind, name string, obj *unstructured.Unstructured) Readiness {
	if obj == nil {
		return Readiness{State: StateMissing, Detail: fmt.Sprintf("%s/%s does not exist yet", kind, name)}
	}
	raw, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	var conds []Condition
	for _, r := range raw {
		m, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		if t == "" {
			continue
		}
		c := Condition{Type: t, Status: "Unknown"}
		if s, ok := m["status"].(string); ok && s != "" {
			c.Status = s
		}
		c.Reason, _ = m["reason"].(string)
		c.Message, _ = m["message"].(string)
		conds = append(conds, c)
	}
	rank := func(t string) int {
		for i, o := range conditionOrder {
			if o == t {
				return i
			}
		}
		return 99
	}
	sort.SliceStable(conds, func(i, j int) bool { return rank(conds[i].Type) < rank(conds[j].Type) })
	find := func(t string) *Condition {
		for i := range conds {
			if conds[i].Type == t {
				return &conds[i]
			}
		}
		return nil
	}
	say := func(c *Condition) string {
		if c == nil {
			return ""
		}
		reason := c.Reason
		if c.Reason == "Retrying" {
			if m := failedTimes.FindStringSubmatch(c.Message); m != nil {
				reason = fmt.Sprintf("Retrying (failed %s time%s)", m[1], map[bool]string{true: "", false: "s"}[m[1] == "1"])
			}
		}
		parts := []string{}
		for _, p := range []string{reason, c.Message} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		return strings.Join(parts, ": ")
	}
	synced, ready := find("Synced"), find("Ready")
	var gate *Condition
	if g, ok := gateCondition[kind]; ok {
		gate = find(g)
	}
	// A composition that `fail`s (a reserved name, a namespace another
	// organisation holds) is Synced=False; waiting will not change that.
	if synced != nil && synced.Status == "False" {
		d := say(synced)
		if d == "" {
			d = fmt.Sprintf("%s/%s could not be composed", kind, name)
		}
		return Readiness{State: StateFailed, Detail: d, Conditions: conds}
	}
	if ready != nil && ready.Status == "True" && (gate == nil || gate.Status == "True") {
		d := fmt.Sprintf("%s/%s is ready", kind, name)
		if gate != nil && gate.Message != "" {
			d = gate.Message
		}
		return Readiness{State: StateReady, Detail: d, Conditions: conds}
	}
	why := say(ready)
	if gate != nil && gate.Status != "True" {
		why = say(gate)
	}
	if why == "" {
		why = fmt.Sprintf("%s/%s accepted, waiting for the control plane", kind, name)
	}
	return Readiness{State: StateWaiting, Detail: why, Conditions: conds}
}

// ReadXR reads an XR's readiness; a read error other than "not found" is
// returned, because "cannot ask" is not "missing".
func ReadXR(ctx context.Context, s Store, kind, name string) (Readiness, *unstructured.Unstructured, error) {
	obj, err := s.Get(ctx, kind, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ReadinessOf(kind, name, nil), nil, nil
		}
		return Readiness{}, nil, err
	}
	return ReadinessOf(kind, name, obj), obj, nil
}

// Waiting is one XR Wait follows.
type Waiting struct{ Kind, Name string }

// Wait polls until every XR is ready, one fails, or the timeout passes. It
// reports each change of state through say. A failure is returned at once:
// the composition refused the object and waiting will not help.
func Wait(ctx context.Context, s Store, xrs []Waiting, timeout, every time.Duration, say func(Waiting, Readiness)) error {
	deadline := time.Now().Add(timeout)
	last := map[Waiting]string{}
	for {
		pending := 0
		for _, w := range xrs {
			r, _, err := ReadXR(ctx, s, w.Kind, w.Name)
			if err != nil {
				r = Readiness{State: StateWaiting, Detail: "the control plane could not be asked just now; trying again"}
			}
			if key := string(r.State) + "|" + r.Detail; last[w] != key {
				last[w] = key
				say(w, r)
			}
			switch r.State {
			case StateFailed:
				return fmt.Errorf("%s/%s was refused by the control plane: %s", w.Kind, w.Name, r.Detail)
			case StateReady:
			default:
				pending++
			}
		}
		if pending == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still converging after %s; follow it with the status command (the control plane keeps working)", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

/* ── the dynamic client ── */

type dynamicStore struct{ c dynamic.Interface }

func (d dynamicStore) res(kind string) dynamic.ResourceInterface {
	return d.c.Resource(helpers.XRGVR(plurals[kind])).Namespace(Namespace)
}

func (d dynamicStore) List(ctx context.Context, kind string) ([]unstructured.Unstructured, error) {
	l, err := d.res(kind).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

func (d dynamicStore) Get(ctx context.Context, kind, name string) (*unstructured.Unstructured, error) {
	return d.res(kind).Get(ctx, name, metav1.GetOptions{})
}

// Apply is server-side apply as adhar-cli WITHOUT force: a field someone else
// manages is reported as a conflict, not silently taken over.
func (d dynamicStore) Apply(ctx context.Context, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	return d.res(obj.GetKind()).Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: FieldManager})
}
