/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package durable

// Schedules (§4.5, T5-1). A DurableWorkflow declares its schedules in
// spec.schedules; the namespace's interpreter — the only writer of <ns>.adhar
// (D-36) — keeps exactly one Temporal Schedule adhar-<definition>-<schedule>
// per declared entry: it creates the missing ones, updates one when its
// definition's spec hash changes, and deletes the ones no longer declared.
// This file is worker-side code; nothing here runs in workflow code.
//
// A declaration:
//
//	schedules:
//	  - name: nightly                       # a DNS label; the schedule id is adhar-<definition>-<name>
//	    calendar: [{hour: "2", minute: "0"}] # second minute hour dayOfMonth month dayOfWeek year: "*", "N", "N-M", "*/S", "N-M/S", comma lists
//	    cron: ["0 2 * * 1-5"]               # or cron expressions (parsed by the Temporal server)
//	    interval: [{every: 6h, offset: 15m}]
//	    timezone: Asia/Singapore            # IANA name; default UTC
//	    overlap: Skip                       # Skip (default) | BufferOne | BufferAll | CancelOther | TerminateOther | AllowAll
//	    catchupWindow: 10m                  # default 10m: a firing missed by more is skipped
//	    jitter: 30s
//	    paused: false
//	    parameters: {env: prod}             # workflow parameters for every firing
//
// A firing is not trusted because Temporal says it came from a schedule
// (TemporalScheduledById is client-settable, F-11): the start activity
// describes the schedule with the interpreter's credential and checks that its
// action is this interpreter, this definition and this id, and that the
// CURRENT definition still declares it (§7.5). Parameters come from that
// current declaration, never from the firing's input.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // timezones resolve the same in a distroless interpreter as on a laptop

	"github.com/prometheus/client_golang/prometheus"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
)

// ScheduleID is the Temporal Schedule the interpreter keeps for one entry of
// DurableWorkflow.spec.schedules (§4.5): adhar-<definition>-<schedule>.
func ScheduleID(definition, schedule string) string {
	return "adhar-" + definition + "-" + schedule
}

// ScheduleIDPrefix marks the schedules the interpreter owns in <ns>.adhar.
const ScheduleIDPrefix = "adhar-"

// DefaultCatchupWindow bounds how late a missed firing may still run.
const DefaultCatchupWindow = 10 * time.Minute

// scheduleNoteKey prefixes the schedule's note, which carries the spec hash
// it was rendered from (a schedule's memo cannot be updated; its note can).
const scheduleNoteKey = "adhar.io/spec-hash="

// ScheduleDecl is one entry of spec.schedules.
type ScheduleDecl struct {
	Name          string            `json:"name"`
	Calendar      []CalendarDecl    `json:"calendar,omitempty"`
	Cron          []string          `json:"cron,omitempty"`
	Interval      []IntervalDecl    `json:"interval,omitempty"`
	Timezone      string            `json:"timezone,omitempty"`
	Overlap       string            `json:"overlap,omitempty"`
	CatchupWindow string            `json:"catchupWindow,omitempty"`
	Jitter        string            `json:"jitter,omitempty"`
	Paused        bool              `json:"paused,omitempty"`
	Parameters    map[string]string `json:"parameters,omitempty"`
}

// CalendarDecl is one calendar spec; an empty field means Temporal's default
// for it (0 for second, minute and hour; every value for the others).
type CalendarDecl struct {
	Second     string `json:"second,omitempty"`
	Minute     string `json:"minute,omitempty"`
	Hour       string `json:"hour,omitempty"`
	DayOfMonth string `json:"dayOfMonth,omitempty"`
	Month      string `json:"month,omitempty"`
	DayOfWeek  string `json:"dayOfWeek,omitempty"`
	Year       string `json:"year,omitempty"`
	Comment    string `json:"comment,omitempty"`
}

// IntervalDecl is one interval spec.
type IntervalDecl struct {
	Every  string `json:"every"`
	Offset string `json:"offset,omitempty"`
}

var overlapPolicies = map[string]enumspb.ScheduleOverlapPolicy{
	"":               enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
	"Skip":           enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
	"BufferOne":      enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE,
	"BufferAll":      enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL,
	"CancelOther":    enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER,
	"TerminateOther": enumspb.SCHEDULE_OVERLAP_POLICY_TERMINATE_OTHER,
	"AllowAll":       enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
}

// ParseScheduleDecl decodes one entry strictly: an unknown field is an error,
// so a misspelt `timeZone` is refused rather than silently ignored.
func ParseScheduleDecl(raw json.RawMessage) (ScheduleDecl, error) {
	var d ScheduleDecl
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return d, fmt.Errorf("not a schedule: %v", err)
	}
	// encoding/json matches field names case-insensitively, so `timeZone`
	// would decode as timezone here and be refused by the console's strict
	// validator: compare the keys exactly, as the console does.
	var m struct {
		Top      map[string]any   `json:"-"`
		Calendar []map[string]any `json:"calendar"`
		Interval []map[string]any `json:"interval"`
	}
	_ = json.Unmarshal(raw, &m.Top)
	_ = json.Unmarshal(raw, &m)
	if k := unknownKey(m.Top, scheduleKeys); k != "" {
		return d, fmt.Errorf("not a schedule: unknown field %q", k)
	}
	for _, c := range m.Calendar {
		if k := unknownKey(c, calendarKeys); k != "" {
			return d, fmt.Errorf("not a schedule: unknown calendar field %q", k)
		}
	}
	for _, c := range m.Interval {
		if k := unknownKey(c, set("every", "offset")); k != "" {
			return d, fmt.Errorf("not a schedule: unknown interval field %q", k)
		}
	}
	return d, nil
}

var (
	scheduleKeys = set("name", "calendar", "cron", "interval", "timezone", "overlap", "catchupWindow", "jitter", "paused", "parameters")
	calendarKeys = set("second", "minute", "hour", "dayOfMonth", "month", "dayOfWeek", "year", "comment")
)

func unknownKey(m map[string]any, allowed map[string]bool) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allowed[k] {
			return k
		}
	}
	return ""
}

// Schedules returns the spec's parsed schedule declarations (Validate has
// already refused a spec where any of them does not parse).
func (s *Spec) ScheduleDecls() []ScheduleDecl {
	out := make([]ScheduleDecl, 0, len(s.Schedules))
	for _, raw := range s.Schedules {
		if d, err := ParseScheduleDecl(raw); err == nil {
			out = append(out, d)
		}
	}
	return out
}

// calendarField bounds per field (Temporal's ScheduleCalendarSpec).
var calendarFields = []struct {
	name     string
	min, max int
	get      func(CalendarDecl) string
	set      func(*client.ScheduleCalendarSpec, []client.ScheduleRange)
}{
	{"second", 0, 59, func(c CalendarDecl) string { return c.Second }, func(s *client.ScheduleCalendarSpec, r []client.ScheduleRange) { s.Second = r }},
	{"minute", 0, 59, func(c CalendarDecl) string { return c.Minute }, func(s *client.ScheduleCalendarSpec, r []client.ScheduleRange) { s.Minute = r }},
	{"hour", 0, 23, func(c CalendarDecl) string { return c.Hour }, func(s *client.ScheduleCalendarSpec, r []client.ScheduleRange) { s.Hour = r }},
	{"dayOfMonth", 1, 31, func(c CalendarDecl) string { return c.DayOfMonth }, func(s *client.ScheduleCalendarSpec, r []client.ScheduleRange) { s.DayOfMonth = r }},
	{"month", 1, 12, func(c CalendarDecl) string { return c.Month }, func(s *client.ScheduleCalendarSpec, r []client.ScheduleRange) { s.Month = r }},
	{"dayOfWeek", 0, 6, func(c CalendarDecl) string { return c.DayOfWeek }, func(s *client.ScheduleCalendarSpec, r []client.ScheduleRange) { s.DayOfWeek = r }},
	{"year", 2000, 2200, func(c CalendarDecl) string { return c.Year }, func(s *client.ScheduleCalendarSpec, r []client.ScheduleRange) { s.Year = r }},
}

// parseRanges reads "*", "N", "N-M", "*/S", "N-M/S" and comma lists of them.
func parseRanges(v string, lo, hi int) ([]client.ScheduleRange, error) {
	var out []client.ScheduleRange
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		step := 0
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n < 1 {
				return nil, fmt.Errorf("%q: the step must be a positive number", part)
			}
			step, part = n, part[:i]
		}
		r := client.ScheduleRange{Step: step}
		switch {
		case part == "*":
			r.Start, r.End = lo, hi
		case strings.Contains(part, "-"):
			a, b, _ := strings.Cut(part, "-")
			s, e1 := strconv.Atoi(a)
			e, e2 := strconv.Atoi(b)
			if e1 != nil || e2 != nil || s > e {
				return nil, fmt.Errorf("%q is not a range", part)
			}
			r.Start, r.End = s, e
		default:
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("%q is not a number, a range or *", part)
			}
			if step != 0 {
				return nil, fmt.Errorf("%q: a step needs * or a range", part)
			}
			r.Start = n
		}
		if r.Start < lo || r.Start > hi || r.End > hi {
			return nil, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		out = append(out, r)
	}
	return out, nil
}

func positiveDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q is not a positive duration", s)
	}
	return d, nil
}

// ScheduleSpecOf renders a declaration as Temporal's ScheduleSpec.
func ScheduleSpecOf(d ScheduleDecl) (client.ScheduleSpec, error) {
	spec := client.ScheduleSpec{CronExpressions: d.Cron, TimeZoneName: d.Timezone}
	for _, c := range d.Calendar {
		cs := client.ScheduleCalendarSpec{Comment: c.Comment}
		for _, f := range calendarFields {
			v := f.get(c)
			if v == "" {
				continue
			}
			r, err := parseRanges(v, f.min, f.max)
			if err != nil {
				return spec, fmt.Errorf("calendar %s %v", f.name, err)
			}
			f.set(&cs, r)
		}
		spec.Calendars = append(spec.Calendars, cs)
	}
	for _, iv := range d.Interval {
		every, err := positiveDuration(iv.Every)
		if err != nil {
			return spec, fmt.Errorf("interval every %v", err)
		}
		is := client.ScheduleIntervalSpec{Every: every}
		if iv.Offset != "" {
			if is.Offset, err = time.ParseDuration(iv.Offset); err != nil || is.Offset < 0 || is.Offset >= every {
				return spec, fmt.Errorf("interval offset %q must be a duration below every", iv.Offset)
			}
		}
		spec.Intervals = append(spec.Intervals, is)
	}
	if d.Jitter != "" {
		j, err := positiveDuration(d.Jitter)
		if err != nil {
			return spec, fmt.Errorf("jitter %v", err)
		}
		spec.Jitter = j
	}
	return spec, nil
}

// schedules validates spec.schedules (called from Validate).
func (vc *validation) schedules(spec *Spec) {
	v := vc.v
	seen := map[string]bool{}
	for i, raw := range spec.Schedules {
		p := fmt.Sprintf("spec.schedules[%d]", i)
		d, err := ParseScheduleDecl(raw)
		if err != nil {
			v.errf(p, "%v", err)
			continue
		}
		if !labelRE.MatchString(d.Name) {
			v.errf(p+".name", "schedule name %q is not a DNS label (it becomes part of the schedule id)", d.Name)
		}
		if seen[d.Name] {
			v.errf(p+".name", "duplicate schedule %q", d.Name)
		}
		seen[d.Name] = true
		if len(d.Calendar)+len(d.Cron)+len(d.Interval) == 0 {
			v.errf(p, "a schedule names at least one of calendar, cron or interval")
		}
		for j, c := range d.Cron {
			if n := len(strings.Fields(c)); !strings.HasPrefix(c, "@") && (n < 5 || n > 7) {
				v.errf(fmt.Sprintf("%s.cron[%d]", p, j), "cron %q has %d fields; it has 5 (minute hour day month weekday), 6 or 7, or is an @-macro", c, n)
			}
		}
		if _, err := ScheduleSpecOf(d); err != nil {
			v.errf(p, "%v", err)
		}
		if d.Timezone != "" {
			if _, err := time.LoadLocation(d.Timezone); err != nil || d.Timezone == "Local" {
				v.errf(p+".timezone", "timezone %q is not an IANA time zone", d.Timezone)
			}
		}
		if _, ok := overlapPolicies[d.Overlap]; !ok {
			v.errf(p+".overlap", "overlap %q is not one of Skip, BufferOne, BufferAll, CancelOther, TerminateOther or AllowAll", d.Overlap)
		}
		if d.CatchupWindow != "" {
			if c, err := positiveDuration(d.CatchupWindow); err != nil || c < 10*time.Second {
				v.errf(p+".catchupWindow", "catchupWindow %q is not a duration of at least 10s (Temporal's minimum)", d.CatchupWindow)
			}
		}
		keys := make([]string, 0, len(d.Parameters))
		for k := range d.Parameters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, ok := vc.params[k]; !ok {
				v.errf(p+".parameters", "parameter %q is not a workflow parameter of this definition", k)
			}
		}
	}
}

// labelRE is a DNS-1123 label.
var labelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// DesiredSchedule is one schedule the definitions declare.
type DesiredSchedule struct {
	ID         string
	Definition string
	SpecHash   string
	Decl       ScheduleDecl
}

// Options renders the schedule Temporal is asked to keep.
func (d DesiredSchedule) Options() (client.ScheduleOptions, error) {
	spec, err := ScheduleSpecOf(d.Decl)
	if err != nil {
		return client.ScheduleOptions{}, err
	}
	catchup := DefaultCatchupWindow
	if d.Decl.CatchupWindow != "" {
		if catchup, err = positiveDuration(d.Decl.CatchupWindow); err != nil {
			return client.ScheduleOptions{}, err
		}
	}
	return client.ScheduleOptions{
		ID:            d.ID,
		Spec:          spec,
		Action:        d.action(),
		Overlap:       overlapPolicies[d.Decl.Overlap],
		CatchupWindow: catchup,
		Paused:        d.Decl.Paused,
		Note:          scheduleNoteKey + d.SpecHash,
	}, nil
}

// action starts the interpreter on this definition, as a schedule. It carries
// no parameters and no definition body: the start activity reads both from the
// current object (INV-T4).
func (d DesiredSchedule) action() *client.ScheduleWorkflowAction {
	return &client.ScheduleWorkflowAction{
		Workflow:  WorkflowType,
		TaskQueue: TaskQueue,
		Args:      []any{RunInput{Ref: DefinitionRef{Name: d.Definition}, Trigger: TriggerSchedule, ScheduleID: d.ID}},
	}
}

// ScheduleState is what the interpreter reads back from Temporal.
type ScheduleState struct {
	ID        string
	Note      string
	Workflow  string
	TaskQueue string
	Input     *RunInput
}

// SpecHash is the definition hash the schedule was rendered from.
func (s ScheduleState) SpecHash() string { return strings.TrimPrefix(s.Note, scheduleNoteKey) }

// ScheduleAPI is the part of Temporal's schedule client the interpreter uses.
type ScheduleAPI interface {
	List(ctx context.Context) ([]ScheduleState, error)
	Describe(ctx context.Context, id string) (*ScheduleState, error)
	Create(ctx context.Context, o client.ScheduleOptions) error
	Update(ctx context.Context, o client.ScheduleOptions) error
	Delete(ctx context.Context, id string) error
}

// TemporalSchedules is ScheduleAPI over the interpreter's <ns>.adhar client.
type TemporalSchedules struct{ C client.Client }

func (t TemporalSchedules) List(ctx context.Context) ([]ScheduleState, error) {
	it, err := t.C.ScheduleClient().List(ctx, client.ScheduleListOptions{PageSize: 200})
	if err != nil {
		return nil, err
	}
	var out []ScheduleState
	for it.HasNext() {
		e, err := it.Next()
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(e.ID, ScheduleIDPrefix) {
			out = append(out, ScheduleState{ID: e.ID, Note: e.Note, Workflow: e.WorkflowType.Name})
		}
	}
	return out, nil
}

func (t TemporalSchedules) Describe(ctx context.Context, id string) (*ScheduleState, error) {
	d, err := t.C.ScheduleClient().GetHandle(ctx, id).Describe(ctx)
	if err != nil {
		return nil, err
	}
	st := &ScheduleState{ID: id}
	if d.Schedule.State != nil {
		st.Note = d.Schedule.State.Note
	}
	a, ok := d.Schedule.Action.(*client.ScheduleWorkflowAction)
	if !ok {
		return st, nil
	}
	st.Workflow, _ = a.Workflow.(string)
	st.TaskQueue = a.TaskQueue
	if len(a.Args) == 1 {
		var in RunInput
		if p, ok := a.Args[0].(*commonpb.Payload); ok && converter.GetDefaultDataConverter().FromPayload(p, &in) == nil {
			st.Input = &in
		}
	}
	return st, nil
}

func (t TemporalSchedules) Create(ctx context.Context, o client.ScheduleOptions) error {
	_, err := t.C.ScheduleClient().Create(ctx, o)
	return err
}

// Update replaces the schedule's spec, action, policies and note with the
// declaration's. Paused follows the declaration too: a schedule paused by
// hand in <ns>.adhar would be a write nobody but the interpreter can make.
func (t TemporalSchedules) Update(ctx context.Context, o client.ScheduleOptions) error {
	return t.C.ScheduleClient().GetHandle(ctx, o.ID).Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			spec := o.Spec
			return &client.ScheduleUpdate{Schedule: &client.Schedule{
				Action: o.Action,
				Spec:   &spec,
				Policy: &client.SchedulePolicies{Overlap: o.Overlap, CatchupWindow: o.CatchupWindow},
				State:  &client.ScheduleState{Note: o.Note, Paused: o.Paused},
			}}, nil
		},
	})
}

func (t TemporalSchedules) Delete(ctx context.Context, id string) error {
	err := t.C.ScheduleClient().GetHandle(ctx, id).Delete(ctx)
	var nf *serviceerror.NotFound
	if errors.As(err, &nf) {
		return nil
	}
	return err
}

// ScheduleReconcile is what one pass did.
type ScheduleReconcile struct {
	Created, Updated, Deleted, Kept []string
	Errors                          []error
}

// DesiredSchedules reads every DurableWorkflow of the namespace and returns
// the schedules they declare. A definition that does not validate keeps its
// existing schedules untouched ("frozen"): they fire, the start activity
// refuses the definition, and DurableScheduleDefinitionChanged says so —
// deleting them would make a broken push silently stop a nightly job.
func DesiredSchedules(ctx context.Context, dyn dynamic.Interface, ns string) (desired map[string]DesiredSchedule, frozen map[string]bool, errs []error) {
	desired, frozen = map[string]DesiredSchedule{}, map[string]bool{}
	l, err := dyn.Resource(GVRDurableWorkflow).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, []error{err}
	}
	owner := map[string]string{}
	for _, u := range l.Items {
		name := u.GetName()
		rawSpec, _ := u.Object["spec"].(map[string]any)
		hash, err := SpecHash(rawSpec)
		if err != nil {
			errs = append(errs, fmt.Errorf("DurableWorkflow %s: %w", name, err))
			continue
		}
		b, _ := json.Marshal(rawSpec)
		spec, raw, err := ParseSpec(b)
		if err == nil {
			if v := Validate(spec, raw); !v.OK() {
				err = errors.New(v.Error())
			}
		}
		if err != nil {
			frozen[ScheduleID(name, "")] = true // prefix: every schedule of this definition
			errs = append(errs, fmt.Errorf("DurableWorkflow %s does not validate; its schedules are left as they are: %w", name, err))
			continue
		}
		for _, d := range spec.ScheduleDecls() {
			id := ScheduleID(name, d.Name)
			if prev, dup := owner[id]; dup {
				errs = append(errs, fmt.Errorf("schedule id %s is declared by both %s and %s; neither is reconciled — rename one", id, prev, name))
				frozen[id] = true
				delete(desired, id)
				continue
			}
			owner[id] = name
			desired[id] = DesiredSchedule{ID: id, Definition: name, SpecHash: hash, Decl: d}
		}
	}
	for id := range frozen {
		delete(desired, id)
	}
	return desired, frozen, errs
}

func isFrozen(id string, frozen map[string]bool) bool {
	for f := range frozen {
		if id == f || (strings.HasSuffix(f, "-") && strings.HasPrefix(id, f)) {
			return true
		}
	}
	return false
}

// ReconcileSchedules makes <ns>.adhar's adhar-* schedules equal what the
// namespace's DurableWorkflows declare.
func ReconcileSchedules(ctx context.Context, dyn dynamic.Interface, ns string, api ScheduleAPI) ScheduleReconcile {
	var r ScheduleReconcile
	desired, frozen, errs := DesiredSchedules(ctx, dyn, ns)
	r.Errors = append(r.Errors, errs...)
	if desired == nil {
		return r
	}
	existing, err := api.List(ctx)
	if err != nil {
		r.Errors = append(r.Errors, fmt.Errorf("listing schedules: %w", err))
		return r
	}
	have := map[string]ScheduleState{}
	for _, s := range existing {
		if strings.HasPrefix(s.ID, ScheduleIDPrefix) { // never another writer's schedule
			have[s.ID] = s
		}
	}
	ids := make([]string, 0, len(desired))
	for id := range desired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		d := desired[id]
		o, err := d.Options()
		if err != nil {
			r.Errors = append(r.Errors, fmt.Errorf("schedule %s: %w", id, err))
			continue
		}
		cur, ok := have[id]
		switch {
		case !ok:
			if err := api.Create(ctx, o); err != nil {
				r.Errors = append(r.Errors, fmt.Errorf("creating schedule %s: %w", id, err))
				continue
			}
			r.Created = append(r.Created, id)
		case cur.SpecHash() != d.SpecHash:
			if err := api.Update(ctx, o); err != nil {
				r.Errors = append(r.Errors, fmt.Errorf("updating schedule %s: %w", id, err))
				continue
			}
			r.Updated = append(r.Updated, id)
		default:
			r.Kept = append(r.Kept, id)
		}
	}
	gone := make([]string, 0)
	for id := range have {
		if _, ok := desired[id]; !ok && !isFrozen(id, frozen) {
			gone = append(gone, id)
		}
	}
	sort.Strings(gone)
	for _, id := range gone {
		if err := api.Delete(ctx, id); err != nil {
			r.Errors = append(r.Errors, fmt.Errorf("deleting schedule %s: %w", id, err))
			continue
		}
		r.Deleted = append(r.Deleted, id)
	}
	schedulesDeclared.WithLabelValues(ns).Set(float64(len(desired)))
	if len(r.Errors) > 0 {
		scheduleReconcileErrors.WithLabelValues(ns).Add(float64(len(r.Errors)))
	}
	return r
}

// RunScheduleReconciler reconciles every period until ctx ends.
func RunScheduleReconciler(ctx context.Context, dyn dynamic.Interface, ns string, api ScheduleAPI, period time.Duration, log *slog.Logger) {
	for {
		r := ReconcileSchedules(ctx, dyn, ns, api)
		if len(r.Created)+len(r.Updated)+len(r.Deleted) > 0 {
			log.Info("schedules reconciled", "created", r.Created, "updated", r.Updated, "deleted", r.Deleted)
		}
		for _, err := range r.Errors {
			log.Warn("schedule reconcile", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(period):
		}
	}
}

// verifySchedule is §7.5's schedule provenance: the schedule exists in
// <ns>.adhar, its action is this interpreter starting this definition as
// this schedule. Whether the CURRENT definition still declares it is checked
// against the snapshot (declaredSchedule).
func (a *Activities) verifySchedule(ctx context.Context, in RunInput) error {
	if in.ScheduleID == "" || !strings.HasPrefix(in.ScheduleID, ScheduleID(in.Ref.Name, "")) {
		return fmt.Errorf("schedule id %q is not one of definition %s's", in.ScheduleID, in.Ref.Name)
	}
	api := a.Schedules
	if api == nil {
		if a.Canvas == nil {
			return errors.New("no Temporal client to describe the schedule with")
		}
		api = TemporalSchedules{C: a.Canvas}
	}
	st, err := api.Describe(ctx, in.ScheduleID)
	if err != nil {
		return fmt.Errorf("describing schedule %s: %w", in.ScheduleID, err)
	}
	switch {
	case st.Workflow != WorkflowType || st.TaskQueue != TaskQueue:
		return fmt.Errorf("schedule %s does not start the interpreter (%s on %s)", in.ScheduleID, st.Workflow, st.TaskQueue)
	case st.Input == nil || st.Input.Trigger != TriggerSchedule || st.Input.Ref.Name != in.Ref.Name || st.Input.ScheduleID != in.ScheduleID:
		return fmt.Errorf("schedule %s does not start definition %s as itself", in.ScheduleID, in.Ref.Name)
	}
	return nil
}

// declaredSchedule finds the declaration of id in the current definition.
func declaredSchedule(snap *Snapshot, id string) (ScheduleDecl, bool) {
	for _, d := range snap.Spec.ScheduleDecls() {
		if ScheduleID(snap.Name, d.Name) == id {
			return d, true
		}
	}
	return ScheduleDecl{}, false
}

var (
	schedulesDeclared = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "adhar_durable_schedules_declared",
		Help: "Schedules the namespace's DurableWorkflows declare and the interpreter keeps.",
	}, []string{"namespace"})
	scheduleReconcileErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "adhar_durable_schedule_reconcile_errors_total",
		Help: "Schedule reconcile failures (a definition that does not validate, a Temporal error, a colliding id).",
	}, []string{"namespace"})
	// MetricScheduleStartsRefused feeds DurableScheduleDefinitionChanged.
	scheduleStartsRefused = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: MetricScheduleStartsRefused,
		Help: "Schedule firings the start activity refused, by reason (ProvenanceUnverified, InvalidDefinition, NotFound).",
	}, []string{"namespace", "schedule", "reason"})
)

// MetricScheduleStartsRefused is the counter DurableScheduleDefinitionChanged reads.
const MetricScheduleStartsRefused = "adhar_durable_schedule_starts_refused_total"

func init() {
	prometheus.MustRegister(schedulesDeclared, scheduleReconcileErrors, scheduleStartsRefused)
}
