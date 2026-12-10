/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeSchedules is <ns>.adhar's schedules, in memory.
type fakeSchedules struct {
	m     map[string]client.ScheduleOptions
	calls []string
}

func newFakeSchedules(have ...client.ScheduleOptions) *fakeSchedules {
	f := &fakeSchedules{m: map[string]client.ScheduleOptions{}}
	for _, o := range have {
		f.m[o.ID] = o
	}
	return f
}

func (f *fakeSchedules) state(o client.ScheduleOptions) ScheduleState {
	st := ScheduleState{ID: o.ID, Note: o.Note}
	if a, ok := o.Action.(*client.ScheduleWorkflowAction); ok {
		st.Workflow, _ = a.Workflow.(string)
		st.TaskQueue = a.TaskQueue
		if len(a.Args) == 1 {
			// what Describe returns: the argument as Temporal stored it
			b, _ := json.Marshal(a.Args[0])
			var in RunInput
			if json.Unmarshal(b, &in) == nil {
				st.Input = &in
			}
		}
	}
	return st
}

func (f *fakeSchedules) List(context.Context) ([]ScheduleState, error) {
	var out []ScheduleState
	for _, o := range f.m {
		out = append(out, f.state(o))
	}
	return out, nil
}

func (f *fakeSchedules) Describe(_ context.Context, id string) (*ScheduleState, error) {
	o, ok := f.m[id]
	if !ok {
		return nil, fmt.Errorf("schedule %s not found", id)
	}
	st := f.state(o)
	return &st, nil
}

func (f *fakeSchedules) Create(_ context.Context, o client.ScheduleOptions) error {
	f.calls = append(f.calls, "create "+o.ID)
	f.m[o.ID] = o
	return nil
}

func (f *fakeSchedules) Update(_ context.Context, o client.ScheduleOptions) error {
	f.calls = append(f.calls, "update "+o.ID)
	f.m[o.ID] = o
	return nil
}

func (f *fakeSchedules) Delete(_ context.Context, id string) error {
	f.calls = append(f.calls, "delete "+id)
	delete(f.m, id)
	return nil
}

func scheduledSpec(schedules ...any) map[string]any {
	return jsonRoundTrip(map[string]any{"contract": 1, "entrypoint": "main",
		"arguments": map[string]any{"parameters": []any{map[string]any{"name": "env", "value": "dev"}}},
		"schedules": schedules,
		"templates": []any{map[string]any{"name": "main", "suspend": map[string]any{"duration": "1s"}}}})
}

func ids(f *fakeSchedules) []string {
	var out []string
	for id := range f.m {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// §4.5: one Temporal Schedule per declared entry — created when missing,
// updated when the definition's spec hash changes, deleted when no longer
// declared; a definition that does not validate keeps its schedules.
func TestSchedulesFollowTheirDeclarations(t *testing.T) {
	ctx := context.Background()
	nightly := map[string]any{"name": "nightly", "cron": []any{"0 2 * * *"}}
	hourly := map[string]any{"name": "hourly", "interval": []any{map[string]any{"every": "1h"}}}
	dyn := fakeDynamic(durableWorkflow("wf", scheduledSpec(nightly, hourly)))
	api := newFakeSchedules(client.ScheduleOptions{ID: "team-owned", Note: "not ours"})

	r := ReconcileSchedules(ctx, dyn, "shop-dev", api)
	if len(r.Errors) > 0 || !reflect.DeepEqual(r.Created, []string{"adhar-wf-hourly", "adhar-wf-nightly"}) {
		t.Fatalf("first pass: %+v", r)
	}
	if _, ok := api.m["team-owned"]; !ok {
		t.Fatal("a schedule outside adhar-* was touched")
	}
	delete(api.m, "team-owned") // the real List only returns adhar-*

	api.calls = nil
	r = ReconcileSchedules(ctx, dyn, "shop-dev", api)
	if len(api.calls) != 0 || len(r.Kept) != 2 {
		t.Fatalf("an unchanged definition caused %v", api.calls)
	}

	// The definition changes (a promotion): every schedule it declares is
	// re-rendered; one no longer declared goes.
	changed := map[string]any{"name": "nightly", "cron": []any{"30 3 * * *"}, "parameters": map[string]any{"env": "prod"}}
	set := func(spec map[string]any) {
		u, _ := dyn.Resource(GVRDurableWorkflow).Namespace("shop-dev").Get(ctx, "wf", metav1.GetOptions{})
		u.Object["spec"] = spec
		if _, err := dyn.Resource(GVRDurableWorkflow).Namespace("shop-dev").Update(ctx, u, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	set(scheduledSpec(changed))
	api.calls = nil
	r = ReconcileSchedules(ctx, dyn, "shop-dev", api)
	if !reflect.DeepEqual(api.calls, []string{"update adhar-wf-nightly", "delete adhar-wf-hourly"}) {
		t.Fatalf("after a change: %v (%+v)", api.calls, r)
	}
	if got := api.m["adhar-wf-nightly"].Spec.CronExpressions; !reflect.DeepEqual(got, []string{"30 3 * * *"}) {
		t.Errorf("updated spec %v", got)
	}

	// A broken push: the definition no longer validates. Its schedule stays,
	// fires, and is refused at start (DurableScheduleDefinitionChanged).
	broken := scheduledSpec(changed)
	broken["entrypoint"] = "nope"
	set(broken)
	api.calls = nil
	r = ReconcileSchedules(ctx, dyn, "shop-dev", api)
	if len(api.calls) != 0 || len(r.Errors) == 0 {
		t.Fatalf("an invalid definition's schedules were changed: %v", api.calls)
	}

	// The definition is deleted: its schedules go.
	if err := dyn.Resource(GVRDurableWorkflow).Namespace("shop-dev").Delete(ctx, "wf", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	ReconcileSchedules(ctx, dyn, "shop-dev", api)
	if len(api.m) != 0 {
		t.Errorf("schedules of a deleted definition remain: %v", ids(api))
	}
}

// adhar-<definition>-<schedule> is ambiguous across definitions ("a-b" +
// "c" and "a" + "b-c"): a collision reconciles neither.
func TestCollidingScheduleIDsAreNotReconciled(t *testing.T) {
	ctx := context.Background()
	dyn := fakeDynamic(
		durableWorkflow("a-b", scheduledSpec(map[string]any{"name": "c", "cron": []any{"0 2 * * *"}})),
		durableWorkflow("a", scheduledSpec(map[string]any{"name": "b-c", "cron": []any{"0 3 * * *"}})),
	)
	api := newFakeSchedules()
	r := ReconcileSchedules(ctx, dyn, "shop-dev", api)
	if len(api.calls) != 0 || len(r.Errors) == 0 {
		t.Fatalf("a colliding id was reconciled: %v %+v", api.calls, r)
	}
}

func TestScheduleOptionsRenderTheDeclaration(t *testing.T) {
	d := DesiredSchedule{ID: "adhar-wf-nightly", Definition: "wf", SpecHash: "sha256:abc", Decl: ScheduleDecl{
		Name:     "nightly",
		Calendar: []CalendarDecl{{Hour: "2", Minute: "0,30", DayOfWeek: "1-5", Month: "*/3"}},
		Timezone: "Asia/Singapore", Overlap: "BufferOne", Jitter: "30s", Paused: true,
		Parameters: map[string]string{"env": "prod"},
	}}
	o, err := d.Options()
	if err != nil {
		t.Fatal(err)
	}
	c := o.Spec.Calendars[0]
	if !reflect.DeepEqual(c.Hour, []client.ScheduleRange{{Start: 2}}) ||
		!reflect.DeepEqual(c.Minute, []client.ScheduleRange{{Start: 0}, {Start: 30}}) ||
		!reflect.DeepEqual(c.DayOfWeek, []client.ScheduleRange{{Start: 1, End: 5}}) ||
		!reflect.DeepEqual(c.Month, []client.ScheduleRange{{Start: 1, End: 12, Step: 3}}) {
		t.Errorf("calendar %+v", c)
	}
	if o.Spec.TimeZoneName != "Asia/Singapore" || o.Spec.Jitter != 30*time.Second || o.Overlap != enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE ||
		!o.Paused || o.CatchupWindow != DefaultCatchupWindow || o.Note != "adhar.io/spec-hash=sha256:abc" {
		t.Errorf("options %+v", o)
	}
	a := o.Action.(*client.ScheduleWorkflowAction)
	in := a.Args[0].(RunInput)
	if a.Workflow != WorkflowType || a.TaskQueue != TaskQueue || in.Trigger != TriggerSchedule || in.ScheduleID != d.ID ||
		in.Ref.Name != "wf" || in.Parameters != nil {
		t.Errorf("action %+v %+v: a firing carries no parameters (they come from the current declaration)", a, in)
	}
}

// The alert reads the series the interpreter publishes, under the label the
// interpreter PodMonitor gives it.
func TestScheduleAlertReadsTheRefusalCounter(t *testing.T) {
	b, err := os.ReadFile("../../stack/packages/application/temporal/manifests/platform/rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "alert: DurableScheduleDefinitionChanged")
	if i < 0 {
		t.Fatal("no DurableScheduleDefinitionChanged alert")
	}
	rule := s[i:]
	if j := strings.Index(rule[1:], "- alert:"); j > 0 {
		rule = rule[:j]
	}
	if !strings.Contains(rule, MetricScheduleStartsRefused+"[") || !strings.Contains(rule, "temporal_namespace") || strings.Contains(rule, "by (namespace") {
		t.Errorf("the alert does not read %s by temporal_namespace:\n%s", MetricScheduleStartsRefused, rule)
	}
}
