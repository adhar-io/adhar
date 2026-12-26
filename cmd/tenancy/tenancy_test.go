/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package tenancy

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

/* ── an in-memory API server ── */

type fakeStore struct {
	objs    map[string]map[string]*unstructured.Unstructured // kind → name → object
	listErr error
	applied []string // kind/name, in order
}

func newFake(objs ...*unstructured.Unstructured) *fakeStore {
	f := &fakeStore{objs: map[string]map[string]*unstructured.Unstructured{}}
	for _, o := range objs {
		f.put(o)
	}
	return f
}

func (f *fakeStore) put(o *unstructured.Unstructured) {
	if f.objs[o.GetKind()] == nil {
		f.objs[o.GetKind()] = map[string]*unstructured.Unstructured{}
	}
	f.objs[o.GetKind()][o.GetName()] = o
}

func (f *fakeStore) List(_ context.Context, kind string) ([]unstructured.Unstructured, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := []unstructured.Unstructured{}
	for _, o := range f.objs[kind] {
		out = append(out, *o.DeepCopy())
	}
	return out, nil
}

func (f *fakeStore) Get(_ context.Context, kind, name string) (*unstructured.Unstructured, error) {
	if o, ok := f.objs[kind][name]; ok {
		return o.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Group: "platform.adhar.io", Resource: plurals[kind]}, name)
}

func (f *fakeStore) Apply(_ context.Context, o *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	f.applied = append(f.applied, o.GetKind()+"/"+o.GetName())
	f.put(o.DeepCopy())
	return o, nil
}

// declared is an XR someone already declared, with the given manager label
// ("" = the platform, which sets none).
func declared(kind, name, manager string, params map[string]interface{}) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": kind,
		"metadata": map[string]interface{}{"name": name, "namespace": Namespace},
		"spec":     map[string]interface{}{"parameters": params},
	}}
	if manager != "" {
		o.SetLabels(map[string]string{managedByLabel: manager})
	}
	return o
}

/* ── what is declared ── */

// The Console adopts a declared tenancy XR — creates its Keycloak groups and
// directory entry — unless it carries the Console's own label. An organisation
// labelled adhar-console would therefore get no groups and nobody could open
// it; one naming a provider-derived composition would compose nothing on a
// cloud platform.
func TestEveryTenancyXRIsTheCLIsAndNamesNoComposition(t *testing.T) {
	for _, xr := range []*unstructured.Unstructured{
		OrganisationXR(OrganisationParams{Slug: "acme"}),
		TeamXR(TeamParams{Slug: "payments", Organisation: "acme"}),
		DefaultProjectXR("acme", "", ""),
	} {
		if got := xr.GetLabels()[managedByLabel]; got != FieldManager {
			t.Errorf("%s/%s is labelled managed-by %q; the Console adopts only XRs that are not its own, so it must be %q",
				xr.GetKind(), xr.GetName(), got, FieldManager)
		}
		if xr.GetNamespace() != "adhar-system" {
			t.Errorf("%s/%s is in %q; the compositions refuse tenancy outside adhar-system", xr.GetKind(), xr.GetName(), xr.GetNamespace())
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(xr.Object, "spec", "crossplane"); found {
			t.Errorf("%s/%s names a composition; it must use the XRD's defaultCompositionRef", xr.GetKind(), xr.GetName())
		}
		if xr.GetLabels()["adhar.io/organisation"] != "acme" {
			t.Errorf("%s/%s lacks the adhar.io/organisation label the Console stamps", xr.GetKind(), xr.GetName())
		}
	}
}

func TestTheOrganisationAndTeamCarryTheConsolesParameters(t *testing.T) {
	o := paramsOf(OrganisationXR(OrganisationParams{Slug: "acme", DisplayName: "Acme Corp", Description: " sells things "}))
	if o["name"] != "acme" || o["displayName"] != "Acme Corp" || o["createGiteaOrganisation"] != true || o["description"] != "sells things" {
		t.Errorf("organisation parameters = %v", o)
	}
	for _, k := range []string{"cpuQuota", "memoryQuota", "podQuota"} {
		if _, ok := o[k]; ok {
			t.Errorf("%s set without being asked for: the XRD default must stay the default", k)
		}
	}
	if n := paramsOf(OrganisationXR(OrganisationParams{Slug: "acme"}))["displayName"]; n != "acme" {
		t.Errorf("displayName defaults to %v; the Console always sets one, the slug when nothing else", n)
	}
	team := TeamXR(TeamParams{Slug: "payments", Organisation: "acme"})
	if team.GetName() != "acme-payments" {
		t.Errorf("team object name %q; the Console names it <org>-<team>", team.GetName())
	}
	if p := paramsOf(team); p["name"] != "payments" || p["organisation"] != "acme" {
		t.Errorf("team parameters = %v", p)
	}
}

// An organisation made here must start where the Console's onboarding starts
// it: its Platform Team (not the retired `core`) and a default project named
// after it, owned by that team.
func TestCreatingAnOrganisationDeclaresTheConsolesJourney(t *testing.T) {
	f := runCreate(t, newFake(), "acme", "--display-name", "Acme Corp")
	want := []string{"Organisation/acme", "Team/acme-platform", "Project/acme"}
	if strings.Join(f.applied, ",") != strings.Join(want, ",") {
		t.Fatalf("applied %v, want %v", f.applied, want)
	}
	team := paramsOf(f.objs[kindTeam]["acme-platform"])
	if team["name"] != DefaultTeamSlug || team["displayName"] != DefaultTeamName || team["organisation"] != "acme" {
		t.Errorf("first team = %v, want the Platform Team of acme", team)
	}
	proj := paramsOf(f.objs[kindProject]["acme"])
	if proj["name"] != "acme" || proj["organisation"] != "acme" || proj["team"] != DefaultTeamSlug {
		t.Errorf("default project = %v", proj)
	}
	if !strings.Contains(proj["description"].(string), "Acme Corp") {
		t.Errorf("default project description %q should name the organisation", proj["description"])
	}

	f = runCreate(t, newFake(), "beta", "--no-default-project")
	if strings.Join(f.applied, ",") != "Organisation/beta,Team/beta-platform" {
		t.Errorf("--no-default-project applied %v", f.applied)
	}
}

func TestRecreatingAnOrganisationIsANoOpForWhatOthersDeclare(t *testing.T) {
	// The platform stack declares its own organisation, team and project
	// through Argo CD, with no managed-by label.
	stack := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		o.SetAnnotations(map[string]string{argoTrackingAnnotation: "adhar-supply-chain:platform.adhar.io/" + o.GetKind() + ":adhar-system/" + o.GetName()})
		return o
	}
	f := newFake(
		stack(declared(kindOrganisation, "adhar", "", map[string]interface{}{"name": "adhar"})),
		stack(declared(kindTeam, "platform", "", map[string]interface{}{"name": "platform", "organisation": "adhar"})),
		stack(declared(kindProject, "adhar", "", map[string]interface{}{"name": "adhar", "organisation": "adhar", "team": "platform"})),
	)
	out := runCreateOut(t, f, "adhar")
	if len(f.applied) != 0 {
		t.Fatalf("wrote %v over what the platform declares", f.applied)
	}
	if !strings.Contains(out, "already declared by Argo CD (adhar-supply-chain)") {
		t.Errorf("output should say Argo CD declares it:\n%s", out)
	}

	// One applied by hand (no label, no tracking annotation) is left alone too.
	f = newFake(declared(kindOrganisation, "anvita", "", map[string]interface{}{"name": "anvita"}))
	out = runCreateOut(t, f, "anvita", "--no-default-project")
	if strings.Join(f.applied, ",") != "Team/anvita-platform" || !strings.Contains(out, "already declared by kubectl or another tool") {
		t.Errorf("hand-applied organisation: applied %v\n%s", f.applied, out)
	}
}

/* ── which object composes which subject ── */

func TestATeamsNameIsDisambiguatedExactlyAsTheConsoleDoes(t *testing.T) {
	// Computed with adhar-console's disambiguatedTeamName (control-plane.ts).
	for _, v := range []struct{ org, team, want string }{
		{"acme", "x-y", "acme-x-y-2ded06"},
		{"acme-x", "y", "acme-x-y-529365"},
		{"acme", "platform", "acme-platform-b07afd"},
		{"a-very-long-organisation-name-of-forty", "a-very-long-team-name-that-is-forty-ch", "a-very-long-organisation-name-of-forty-a-very-long-team-b0e537"},
		{"org1", "payments", "org1-payments-dcacdc"},
	} {
		if got := DisambiguatedTeamName(v.org, v.team); got != v.want {
			t.Errorf("DisambiguatedTeamName(%q, %q) = %q, want %q (the Console's)", v.org, v.team, got, v.want)
		}
	}
	if got := TeamXR(TeamParams{Slug: "a-very-long-team-name-that-is-forty-ch", Organisation: "a-very-long-organisation-name-of-forty"}).GetName(); got != "a-very-long-organisation-name-of-forty-a-very-long-team-name-th" {
		t.Errorf("long team object name %q, want the Console's 63-character cut", got)
	}
}

func TestResolveNeverWritesOverAnotherSubject(t *testing.T) {
	ctx := context.Background()
	acmeXY := TeamXR(TeamParams{Slug: "x-y", Organisation: "acme"})

	// (acme-x, y) already holds acme-x-y: (acme, x-y) goes to the Console's alternative.
	f := newFake(declared(kindTeam, "acme-x-y", FieldManager, map[string]interface{}{"name": "y", "organisation": "acme-x"}))
	if tg := Resolve(ctx, f, acmeXY); tg.Action != ActionApply || tg.Name != "acme-x-y-2ded06" {
		t.Errorf("colliding team resolved to %+v, want apply at acme-x-y-2ded06", tg)
	}
	// Both taken: refused.
	f.put(declared(kindTeam, "acme-x-y-2ded06", FieldManager, map[string]interface{}{"name": "other", "organisation": "zzz"}))
	if tg := Resolve(ctx, f, acmeXY); tg.Action != ActionRefuse {
		t.Errorf("team whose name and alternative are both taken resolved to %+v, want refuse", tg)
	}
	// An organisation has no alternative name.
	f = newFake(declared(kindOrganisation, "acme", FieldManager, map[string]interface{}{"name": "something-else"}))
	if tg := Resolve(ctx, f, OrganisationXR(OrganisationParams{Slug: "acme"})); tg.Action != ActionRefuse {
		t.Errorf("organisation whose name holds another subject resolved to %+v, want refuse", tg)
	}
	// The same subject declared by the Console, under another name: left alone.
	f = newFake(declared(kindTeam, "acme-payments-old", consoleManager, map[string]interface{}{"name": "payments", "organisation": "acme"}))
	if tg := Resolve(ctx, f, TeamXR(TeamParams{Slug: "payments", Organisation: "acme"})); tg.Action != ActionSkip || !strings.Contains(tg.Reason, "the Console") {
		t.Errorf("a team the Console declares resolved to %+v, want skip naming the Console", tg)
	}
	// The same subject this CLI declared under another name: re-applied there.
	f = newFake(declared(kindTeam, "acme-payments-2", FieldManager, map[string]interface{}{"name": "payments", "organisation": "acme"}))
	if tg := Resolve(ctx, f, TeamXR(TeamParams{Slug: "payments", Organisation: "acme"})); tg.Action != ActionApply || tg.Name != "acme-payments-2" || !tg.Adopted {
		t.Errorf("own team under another name resolved to %+v, want apply there", tg)
	}
	// Same team name in another organisation is a different subject.
	f = newFake(declared(kindTeam, "beta-payments", FieldManager, map[string]interface{}{"name": "payments", "organisation": "beta"}))
	if tg := Resolve(ctx, f, TeamXR(TeamParams{Slug: "payments", Organisation: "acme"})); tg.Action != ActionApply || tg.Name != "acme-payments" {
		t.Errorf("team of another organisation with the same name resolved to %+v", tg)
	}
}

func TestWhenTheCollectionCannotBeListedTheObjectAtOurNameIsStillChecked(t *testing.T) {
	ctx := context.Background()
	f := newFake(declared(kindOrganisation, "acme", FieldManager, map[string]interface{}{"name": "other"}))
	f.listErr = errors.New("forbidden")
	if tg := Resolve(ctx, f, OrganisationXR(OrganisationParams{Slug: "acme"})); tg.Action != ActionRefuse {
		t.Errorf("unlisted collection with a different subject at our name resolved to %+v, want refuse", tg)
	}
	f = newFake()
	f.listErr = errors.New("forbidden")
	if tg := Resolve(ctx, f, OrganisationXR(OrganisationParams{Slug: "acme"})); tg.Action != ActionApply || tg.Name != "acme" {
		t.Errorf("unlisted, empty name resolved to %+v, want apply", tg)
	}
}

/* ── names the control plane would refuse, refused first ── */

// The composition's own lists, read from the files, so a name it starts
// refusing is refused here too.
func TestEveryNameTheCompositionsRefuseIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	root := filepath.Join("..", "..", "platform", "controlplane", "configuration", "compositions")
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	listOf := func(src, anchor string) []string {
		m := regexp.MustCompile(anchor + `\s*list\s+((?:"[^"]+"\s*)+)`).FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("no %s list found", anchor)
		}
		var out []string
		for _, q := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
			out = append(out, q[1])
		}
		return out
	}
	for _, n := range listOf(read("organisation/local.yaml"), `\$reserved\s*:=`) {
		if ValidateOrganisationSlug(n) == nil {
			t.Errorf("the Organisation composition refuses %q, the CLI accepts it", n)
		}
	}
	for _, n := range []string{"kube-anything", "adhar-ci-sandbox-x", "acme-admin", "Acme", "1acme", "acme-", strings.Repeat("a", 41)} {
		if ValidateOrganisationSlug(n) == nil {
			t.Errorf("organisation name %q accepted", n)
		}
	}
	teamSrc := read("team/local.yaml")
	m := regexp.MustCompile(`has \(lower \$name\) \(list ((?:"[^"]+"\s*)+)\)`).FindStringSubmatch(teamSrc)
	if m == nil {
		t.Fatal("no reserved team list found in team/local.yaml")
	}
	for _, q := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
		if ValidateTeamSlug(q[1]) == nil {
			t.Errorf("the Team composition refuses %q, the CLI accepts it", q[1])
		}
	}
	for _, ok := range []string{"acme", "a", "acme-corp", "a1"} {
		if err := ValidateOrganisationSlug(ok); err != nil {
			t.Errorf("valid organisation name %q refused: %v", ok, err)
		}
	}
	if err := ValidateTeamSlug("payments"); err != nil {
		t.Errorf("valid team refused: %v", err)
	}
}

/* ── readiness ── */

func withConditions(kind string, conds ...map[string]interface{}) *unstructured.Unstructured {
	o := declared(kind, "x", FieldManager, map[string]interface{}{"name": "x"})
	list := make([]interface{}, len(conds))
	for i, c := range conds {
		list[i] = c
	}
	_ = unstructured.SetNestedSlice(o.Object, list, "status", "conditions")
	return o
}

func cond(t, s, reason, msg string) map[string]interface{} {
	return map[string]interface{}{"type": t, "status": s, "reason": reason, "message": msg}
}

func TestReadinessIsReadAsTheConsoleReadsIt(t *testing.T) {
	cases := []struct {
		name   string
		kind   string
		obj    *unstructured.Unstructured
		state  State
		detail string
	}{
		{"absent", kindOrganisation, nil, StateMissing, "does not exist"},
		{"refused", kindOrganisation, withConditions(kindOrganisation, cond("Synced", "False", "ReconcileError", "organisation \"dev\" is a reserved namespace name"), cond("Ready", "True", "", "")), StateFailed, "reserved namespace"},
		{"ready but setup Job retrying", kindOrganisation, withConditions(kindOrganisation, cond("Synced", "True", "", ""), cond("Ready", "True", "", ""), cond("CredentialsReady", "False", "Retrying", "setup Job has failed 3 time(s)")), StateWaiting, "Retrying (failed 3 times)"},
		{"ready and set up", kindOrganisation, withConditions(kindOrganisation, cond("Ready", "True", "", ""), cond("CredentialsReady", "True", "Provisioned", "delivery credentials published")), StateReady, "delivery credentials published"},
		{"team waiting for Gitea", kindTeam, withConditions(kindTeam, cond("Ready", "True", "", ""), cond("GiteaTeamReady", "False", "Creating", "")), StateWaiting, "Creating"},
		{"older control plane without the gate", kindTeam, withConditions(kindTeam, cond("Ready", "True", "Available", "")), StateReady, "is ready"},
		{"not ready yet", kindProject, withConditions(kindProject, cond("Ready", "False", "Creating", "")), StateWaiting, "Creating"},
	}
	for _, c := range cases {
		r := ReadinessOf(c.kind, "x", c.obj)
		if r.State != c.state || !strings.Contains(r.Detail, c.detail) {
			t.Errorf("%s: got %s %q, want %s containing %q", c.name, r.State, r.Detail, c.state, c.detail)
		}
	}
}

func TestWaitStopsAtARefusalAndFinishesWhenAllAreReady(t *testing.T) {
	ctx := context.Background()
	ready := withConditions(kindOrganisation, cond("Ready", "True", "", ""), cond("CredentialsReady", "True", "", "ok"))
	ready.SetName("acme")
	f := newFake(ready)
	if err := Wait(ctx, f, []Waiting{{kindOrganisation, "acme"}}, time.Second, time.Millisecond, func(Waiting, Readiness) {}); err != nil {
		t.Errorf("all ready: %v", err)
	}
	refused := withConditions(kindTeam, cond("Synced", "False", "ReconcileError", "team \"owners\" is reserved"))
	refused.SetName("acme-owners")
	f.put(refused)
	err := Wait(ctx, f, []Waiting{{kindOrganisation, "acme"}, {kindTeam, "acme-owners"}}, time.Minute, time.Millisecond, func(Waiting, Readiness) {})
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("a refused XR must end the wait at once, got %v", err)
	}
	err = Wait(ctx, newFake(), []Waiting{{kindTeam, "nope"}}, 5*time.Millisecond, time.Millisecond, func(Waiting, Readiness) {})
	if err == nil || !strings.Contains(err.Error(), "still converging") {
		t.Errorf("timeout: got %v", err)
	}
}

/* ── the commands ── */

func useFake(t *testing.T, f *fakeStore) {
	t.Helper()
	prev := NewStore
	NewStore = func() (Store, error) { return f, nil }
	t.Cleanup(func() { NewStore = prev })
}

func resetFlags() {
	orgDisplayName, orgDescription, orgCPU, orgMemory, orgPods, orgNoProject = "", "", "", "", 0, false
	teamOrg, teamDisplayName, teamDescription, teamGiteaPerm = "", "", "", ""
	wait, waitTimeout, outputFormat = false, 10*time.Minute, "table"
}

func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	resetFlags()
	t.Cleanup(resetFlags)
	var buf bytes.Buffer
	root := OrganisationCmd
	if args[0] == "team" {
		root = TeamCmd
	}
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(args[1:])
	err := root.Execute()
	return buf.String(), err
}

func runCreateOut(t *testing.T, f *fakeStore, args ...string) string {
	t.Helper()
	useFake(t, f)
	out, err := execute(t, append([]string{"organisation", "create"}, args...)...)
	if err != nil {
		t.Fatalf("organisation create %v: %v\n%s", args, err, out)
	}
	return out
}

func runCreate(t *testing.T, f *fakeStore, args ...string) *fakeStore {
	t.Helper()
	runCreateOut(t, f, args...)
	return f
}

func TestATeamNeedsAnOrganisationThatExists(t *testing.T) {
	useFake(t, newFake())
	if _, err := execute(t, "team", "create", "payments"); err == nil || !strings.Contains(err.Error(), "--org is required") {
		t.Errorf("no --org: %v", err)
	}
	f := newFake()
	useFake(t, f)
	_, err := execute(t, "team", "create", "payments", "--org", "acme")
	if err == nil || !strings.Contains(err.Error(), "adhar organisation create acme") {
		t.Errorf("missing organisation: %v", err)
	}
	if len(f.applied) != 0 {
		t.Errorf("wrote %v for an organisation that does not exist", f.applied)
	}

	f = newFake(declared(kindOrganisation, "acme", consoleManager, map[string]interface{}{"name": "acme"}))
	useFake(t, f)
	if out, err := execute(t, "team", "create", "payments", "--org", "acme", "--gitea-permission", "read"); err != nil {
		t.Fatalf("team create: %v\n%s", err, out)
	}
	if strings.Join(f.applied, ",") != "Team/acme-payments" {
		t.Errorf("applied %v", f.applied)
	}
	if p := paramsOf(f.objs[kindTeam]["acme-payments"]); p["giteaPermission"] != "read" {
		t.Errorf("giteaPermission = %v", p["giteaPermission"])
	}
	if _, err := execute(t, "team", "create", "owners", "--org", "acme"); err == nil {
		t.Error("a reserved team name was accepted")
	}
}

func TestAnInvalidOrganisationNameWritesNothing(t *testing.T) {
	f := newFake()
	useFake(t, f)
	for _, n := range []string{"dev", "acme-admin", "Acme"} {
		if _, err := execute(t, "organisation", "create", n); err == nil {
			t.Errorf("organisation %q accepted", n)
		}
	}
	if len(f.applied) != 0 {
		t.Errorf("wrote %v", f.applied)
	}
}

func TestStatusAndListFindTenancyByWhatItComposes(t *testing.T) {
	org := withConditions(kindOrganisation, cond("Ready", "True", "", ""), cond("CredentialsReady", "True", "", "ok"))
	org.SetName("acme")
	_ = unstructured.SetNestedMap(org.Object, map[string]interface{}{"name": "acme", "displayName": "Acme Corp"}, "spec", "parameters")
	_ = unstructured.SetNestedField(org.Object, "acme", "status", "namespace")
	team := declared(kindTeam, "acme-x-y-2ded06", FieldManager, map[string]interface{}{"name": "x-y", "organisation": "acme"})
	other := declared(kindTeam, "acme-x-y", FieldManager, map[string]interface{}{"name": "y", "organisation": "acme-x"})
	useFake(t, newFake(org, team, other))

	out, err := execute(t, "organisation", "status", "acme")
	if err != nil || !strings.Contains(out, "org-acme-admin") || !strings.Contains(out, "x-y") {
		t.Errorf("organisation status: %v\n%s", err, out)
	}
	out, err = execute(t, "team", "status", "x-y", "--org", "acme")
	if err != nil || !strings.Contains(out, "ws-team-acme.x-y") || !strings.Contains(out, "acme-x-y-2ded06") {
		t.Errorf("team status of a disambiguated team: %v\n%s", err, out)
	}
	out, err = execute(t, "team", "list", "--org", "acme")
	if err != nil || strings.Contains(out, "acme-x ") || !strings.Contains(out, "x-y") {
		t.Errorf("team list --org acme: %v\n%s", err, out)
	}
	if _, err := execute(t, "organisation", "status", "nope"); err == nil {
		t.Error("status of a missing organisation succeeded")
	}
}
