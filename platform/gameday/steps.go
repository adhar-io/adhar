package gameday

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"adhar-io/adhar/platform/events"
)

// GVRs the steps touch.
var (
	EngineGVR   = schema.GroupVersionResource{Group: "litmuschaos.io", Version: "v1alpha1", Resource: "chaosengines"}
	ResultGVR   = schema.GroupVersionResource{Group: "litmuschaos.io", Version: "v1alpha1", Resource: "chaosresults"}
	WorkflowGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}
	GameDayGVR  = schema.GroupVersionResource{Group: "platform.adhar.io", Version: "v1alpha1", Resource: "gamedays"}
)

// Exit codes of a step (the step library's contract).
const (
	ExitOK      = 0
	ExitRefused = 1
	ExitError   = 2
)

// StepError carries the exit code a step ends with.
type StepError struct {
	Code   int
	Reason string
}

func (e *StepError) Error() string { return e.Reason }

func refused(format string, a ...any) error {
	return &StepError{Code: ExitRefused, Reason: fmt.Sprintf(format, a...)}
}
func infra(format string, a ...any) error {
	return &StepError{Code: ExitError, Reason: fmt.Sprintf(format, a...)}
}

// Runtime is what every step runs with: the run's snapshot and the clients of
// the workflow's identity (adhar-gameday).
type Runtime struct {
	Snapshot  *Snapshot
	Run       string // workflow name
	RunUID    string
	HomeNS    string // the workflow's namespace (the project's home)
	DryRun    bool
	Kube      kubernetes.Interface
	Dyn       dynamic.Interface
	Prom      Querier
	Events    *events.Publisher
	OutDir    string
	Now       func() time.Time
	Sleep     func(ctx context.Context, d time.Duration) error
	PollEvery time.Duration
}

func (rt *Runtime) now() time.Time {
	if rt.Now != nil {
		return rt.Now()
	}
	return time.Now()
}

func (rt *Runtime) sleep(ctx context.Context, d time.Duration) error {
	if rt.Sleep != nil {
		return rt.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (rt *Runtime) poll() time.Duration {
	if rt.PollEvery > 0 {
		return rt.PollEvery
	}
	return 5 * time.Second
}

// Output writes one output parameter (Argo reads /tmp/out/<name>).
func (rt *Runtime) Output(name, value string) error {
	if rt.OutDir == "" {
		return nil
	}
	if err := os.MkdirAll(rt.OutDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(rt.OutDir, name), []byte(value), 0o644)
}

// Settings reads adhar-chaos-settings; an unreadable ConfigMap reads as engaged.
func (rt *Runtime) Settings(ctx context.Context) Settings {
	cm, err := rt.Kube.CoreV1().ConfigMaps(PlatformNamespace).Get(ctx, SettingsConfigMap, metav1.GetOptions{})
	if err != nil {
		s := ParseSettings(nil, false)
		if !apierrors.IsNotFound(err) {
			s.Reason = "adhar-chaos-settings is unreadable (" + err.Error() + "), which reads as engaged"
		}
		return s
	}
	return ParseSettings(cm.Data, true)
}

// Catalogue reads the live catalogue (knob validation only).
func (rt *Runtime) Catalogue(ctx context.Context) (*Catalogue, error) {
	cm, err := rt.Kube.CoreV1().ConfigMaps(PlatformNamespace).Get(ctx, CatalogueConfigMap, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading the scenario catalogue: %w", err)
	}
	return ParseCatalogue(cm.Data)
}

func (rt *Runtime) publish(ctx context.Context, typ string, data any) {
	if rt.Events == nil {
		return
	}
	s := rt.Snapshot
	raw, _ := json.Marshal(data)
	rt.Events.Publish(ctx, events.Event{
		Type: typ, Subject: fmt.Sprintf("gameday/%s/%s/%s", s.Namespace, s.Plan, rt.Run),
		Organisation: s.Organisation, Team: s.Team, Project: s.Project, Environment: s.Environment, Plane: "workload",
		DataContentType: "application/json", Data: raw,
	})
}

// ── the chaos lock ───────────────────────────────────────────────────────────

// AcquireLock takes Lease adhar-chaos-lock in the target namespace for this
// run. The resilience runner and the promotion gate skip chaos while another
// holder's lease is fresh; another game day is queued earlier by the Argo mutex.
func (rt *Runtime) AcquireLock(ctx context.Context, ttl time.Duration) error {
	leases := rt.Kube.CoordinationV1().Leases(rt.Snapshot.EnvironmentNamespace)
	now := metav1.NewMicroTime(rt.now())
	secs := int32(ttl.Seconds())
	holder := "gameday/" + rt.HomeNS + "/" + rt.Run
	l, err := leases.Get(ctx, ChaosLockLease, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = leases.Create(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: ChaosLockLease, Labels: map[string]string{LabelRun: rt.Run, LabelManagedBy: ManagedBy}},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &secs, AcquireTime: &now, RenewTime: &now},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if h := deref(l.Spec.HolderIdentity); h != "" && h != holder && leaseFresh(l, rt.now()) {
		return refused("the environment %s is locked for chaos by %s", rt.Snapshot.EnvironmentNamespace, h)
	}
	l.Spec.HolderIdentity, l.Spec.LeaseDurationSeconds, l.Spec.AcquireTime, l.Spec.RenewTime = &holder, &secs, &now, &now
	_, err = leases.Update(ctx, l, metav1.UpdateOptions{})
	return err
}

// ReleaseLock gives the lease up if this run holds it.
func (rt *Runtime) ReleaseLock(ctx context.Context) error {
	leases := rt.Kube.CoordinationV1().Leases(rt.Snapshot.EnvironmentNamespace)
	l, err := leases.Get(ctx, ChaosLockLease, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if deref(l.Spec.HolderIdentity) != "gameday/"+rt.HomeNS+"/"+rt.Run {
		return nil
	}
	return leases.Delete(ctx, ChaosLockLease, metav1.DeleteOptions{})
}

func guardLease(run string) string { return strings.TrimRight(("gameday-" + run + "-guard"), "-") }

func leaseFresh(l *coordinationv1.Lease, now time.Time) bool {
	if l.Spec.RenewTime == nil {
		return false
	}
	ttl := 15 * time.Second
	if l.Spec.LeaseDurationSeconds != nil {
		ttl = time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
	}
	return now.Sub(l.Spec.RenewTime.Time) < ttl
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// GuardFresh reports whether the run's guard heartbeat is younger than 15 s.
func (rt *Runtime) GuardFresh(ctx context.Context) bool {
	l, err := rt.Kube.CoordinationV1().Leases(rt.Snapshot.EnvironmentNamespace).Get(ctx, guardLease(rt.Run), metav1.GetOptions{})
	if err != nil || l.Spec.RenewTime == nil {
		return false
	}
	return rt.now().Sub(l.Spec.RenewTime.Time) < 15*time.Second
}

func (rt *Runtime) heartbeat(ctx context.Context) error {
	leases := rt.Kube.CoordinationV1().Leases(rt.Snapshot.EnvironmentNamespace)
	now := metav1.NewMicroTime(rt.now())
	secs := int32(15)
	holder := rt.Run
	l, err := leases.Get(ctx, guardLease(rt.Run), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = leases.Create(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: guardLease(rt.Run), Labels: map[string]string{LabelRun: rt.Run, LabelManagedBy: ManagedBy}},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &secs, RenewTime: &now},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	l.Spec.RenewTime = &now
	_, err = leases.Update(ctx, l, metav1.UpdateOptions{})
	return err
}

// ── targets ──────────────────────────────────────────────────────────────────

// TargetState is what preflight records about one target.
type TargetState struct {
	Target
	Ready  int               `json:"ready"`
	Pods   int               `json:"pods"`
	Images map[string]string `json:"images"` // pod/container → imageID
}

func (rt *Runtime) observe(ctx context.Context, t Target) (TargetState, error) {
	st := TargetState{Target: t, Images: map[string]string{}}
	pods, err := rt.Kube.CoreV1().Pods(t.Namespace).List(ctx, metav1.ListOptions{LabelSelector: t.Selector})
	if err != nil {
		return st, err
	}
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		st.Pods++
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				st.Ready++
			}
		}
		for _, c := range p.Status.ContainerStatuses {
			st.Images[c.Name] = c.ImageID
		}
	}
	return st, nil
}

// targetKind resolves the Litmus appkind of a target from its live pods.
func (rt *Runtime) targetKind(ctx context.Context, t Target) (string, error) {
	pods, err := rt.Kube.CoreV1().Pods(t.Namespace).List(ctx, metav1.ListOptions{LabelSelector: t.Selector})
	if err != nil {
		return "", infra("listing the pods of %s in %s: %v", t.Selector, t.Namespace, err)
	}
	live := pods.Items[:0]
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return "", infra("no pod in %s matches %s: nothing to fault", t.Namespace, t.Selector)
	}
	kind := AppKindOfPods(live)
	if kind == "" {
		return "", refused("the pods of %s in %s are not owned by one workload Litmus can fault (%s)",
			t.Selector, t.Namespace, strings.Join(LitmusAppKinds, ", "))
	}
	return kind, nil
}

// ── preflight ────────────────────────────────────────────────────────────────

// Preflight refuses (ExitRefused) unless every precondition of §8.4 holds.
func (rt *Runtime) Preflight(ctx context.Context) error {
	s := rt.Snapshot
	set := rt.Settings(ctx)
	checks := map[string]string{}
	if set.Engaged() {
		return refused("the chaos safety lever is engaged: %s", set.Reason)
	}
	checks["lever"] = "released"
	if in, why := set.InBlackout(rt.now(), s.Environment); in {
		return refused("%s", why)
	}
	if s.Production() && !set.AllowProductionGameDays {
		return refused("production game days are disabled on this platform")
	}
	// Concurrency: distinct runs with active engines in adhar-system (the one
	// place every game day's engines live; a project identity cannot list
	// other projects' Workflows).
	engines, err := rt.Dyn.Resource(EngineGVR).Namespace(PlatformNamespace).List(ctx, metav1.ListOptions{LabelSelector: LabelGameDay})
	if err != nil {
		return infra("listing game-day engines: %v", err)
	}
	runs := map[string]bool{}
	for _, e := range engines.Items {
		if st, _, _ := unstructured.NestedString(e.Object, "spec", "engineState"); st != "stop" && e.GetLabels()[LabelRun] != rt.Run {
			runs[e.GetLabels()[LabelRun]] = true
		}
	}
	if len(runs) >= set.MaxConcurrentGameDays {
		return refused("%d game days are injecting faults already (maxConcurrentGameDays %d)", len(runs), set.MaxConcurrentGameDays)
	}
	ttl := time.Duration(set.MaxRunMinutes)*time.Minute + 10*time.Minute
	if err := rt.AcquireLock(ctx, ttl); err != nil {
		var se *StepError
		if errors.As(err, &se) {
			return err
		}
		return infra("taking the chaos lock: %v", err)
	}
	checks["lock"] = ChaosLockLease + " held"
	if rt.Prom != nil {
		if n, ok, err := rt.Prom.Query(ctx, CriticalAlertsQuery(s.EnvironmentNamespace)); err == nil && ok && n > 0 {
			return refused("%v critical alert(s) are firing in %s", n, s.EnvironmentNamespace)
		}
		hold := Duration(s.Parameters.SteadyState.HoldFor, 5*time.Minute)
		deadline := rt.now().Add(hold)
		for {
			if ok, why := HoldsSteadyState(ctx, rt.Prom, s.Parameters.SteadyState.SLIs, s.EnvironmentNamespace); !ok {
				return refused("the steady state does not hold: %s", why)
			}
			if !rt.now().Before(deadline) {
				break
			}
			if err := rt.sleep(ctx, 15*time.Second); err != nil {
				return infra("%v", err)
			}
		}
		checks["steadyState"] = "held for " + hold.String()
	}
	var states []TargetState
	for _, t := range sortedTargets(s.Targets) {
		st, err := rt.observe(ctx, t)
		if err != nil {
			return infra("resolving %s: %v", t.Selector, err)
		}
		min := 1
		if sc, ok := s.Scenarios[t.Scenario]; ok && sc.MinReplicas > min {
			min = sc.MinReplicas
		}
		if st.Ready < min {
			return refused("%s in %s has %d ready pod(s); scenario %s needs at least %d", t.Selector, t.Namespace, st.Ready, t.Scenario, min)
		}
		states = append(states, st)
	}
	tj, _ := json.Marshal(states)
	cj, _ := json.Marshal(checks)
	_ = rt.Output("targets", string(tj))
	_ = rt.Output("preflight", string(cj))
	rt.publish(ctx, events.TypeGameDayStarted, map[string]any{"run": rt.Run, "plan": s.Plan, "environment": s.Environment, "namespace": s.EnvironmentNamespace, "dryRun": rt.DryRun})
	return nil
}

// ── guard ────────────────────────────────────────────────────────────────────

// Guard watches the run until ctx ends. ready is closed once every condition
// has been evaluated once (the readiness probe that makes it Daemoned).
func (rt *Runtime) Guard(ctx context.Context, ready chan<- struct{}) error {
	s := rt.Snapshot
	breachSince := map[int]time.Time{}
	images := map[string]map[string]string{}
	once := sync.Once{}
	for {
		if err := rt.heartbeat(ctx); err != nil && ctx.Err() == nil {
			// A guard that cannot beat lets the faults refuse; keep trying.
			fmt.Fprintf(os.Stderr, "guard heartbeat: %v\n", err)
		}
		if reason := rt.guardCheck(ctx, breachSince, images); reason != "" {
			return rt.Abort(ctx, "guard: "+reason)
		}
		once.Do(func() { close(ready) })
		if err := rt.sleep(ctx, rt.poll()); err != nil {
			return nil
		}
		_ = s
	}
}

func (rt *Runtime) guardCheck(ctx context.Context, breachSince map[int]time.Time, images map[string]map[string]string) string {
	s := rt.Snapshot
	if set := rt.Settings(ctx); set.Engaged() {
		return "the chaos safety lever was engaged: " + set.Reason
	}
	slis := map[string]SLI{}
	for _, x := range s.Parameters.SteadyState.SLIs {
		slis[x.Name] = x
	}
	for i, a := range s.Parameters.AbortWhen {
		switch {
		case a.Alerts != nil && rt.Prom != nil:
			q := CriticalAlertsQuery(s.EnvironmentNamespace)
			if a.Alerts.Severity == "warning" {
				q = strings.Replace(q, `severity="critical"`, `severity=~"critical|warning"`, 1)
			}
			if n, ok, err := rt.Prom.Query(ctx, q); err == nil && ok && n > 0 {
				return fmt.Sprintf("%v alert(s) of severity %s firing in %s", n, a.Alerts.Severity, s.EnvironmentNamespace)
			}
		case a.SLI != "" && rt.Prom != nil:
			sli, ok := slis[a.SLI]
			if !ok {
				continue
			}
			q, err := SLIQuery(sli, s.EnvironmentNamespace)
			if err != nil {
				continue
			}
			v, ok, err := rt.Prom.Query(ctx, q)
			breach := err == nil && ok && ((a.Below != nil && v < *a.Below) || (a.Above != nil && v > *a.Above))
			if !breach {
				delete(breachSince, i)
				continue
			}
			if _, seen := breachSince[i]; !seen {
				breachSince[i] = rt.now()
			}
			if rt.now().Sub(breachSince[i]) >= Duration(a.For, 0) {
				return fmt.Sprintf("SLI %s is %.4g (abort below %v / above %v for %s)", a.SLI, v, fptr(a.Below), fptr(a.Above), a.For)
			}
		case a.Deploy:
			for _, t := range s.Targets {
				st, err := rt.observe(ctx, t)
				if err != nil {
					continue
				}
				key := t.Selector
				if prev, ok := images[key]; ok {
					for c, id := range st.Images {
						if p, had := prev[c]; had && p != "" && id != "" && p != id {
							return fmt.Sprintf("container %s of %s changed image during the run (a deploy)", c, t.Selector)
						}
					}
				}
				images[key] = st.Images
			}
		}
	}
	return ""
}

func fptr(f *float64) string {
	if f == nil {
		return "-"
	}
	return strconv.FormatFloat(*f, 'g', -1, 64)
}

// Abort stops the run's engines, records why, and Stops the workflow (its
// onExit handler still reverts and collects). Used by the guard, `adhar
// gameday abort` and the sweeper's shape.
func (rt *Runtime) Abort(ctx context.Context, reason string) error {
	if err := StopEngines(ctx, rt.Dyn, rt.Run); err != nil {
		fmt.Fprintf(os.Stderr, "stopping engines: %v\n", err)
	}
	if err := StopWorkflow(ctx, rt.Dyn, rt.HomeNS, rt.Run, reason); err != nil {
		return infra("stopping workflow %s: %v", rt.Run, err)
	}
	rt.publish(ctx, events.TypeGameDayAborted, map[string]any{"run": rt.Run, "plan": rt.Snapshot.Plan, "reason": reason})
	return nil
}

// StopEngines sets engineState stop on every engine of a run.
func StopEngines(ctx context.Context, dyn dynamic.Interface, run string) error {
	list, err := dyn.Resource(EngineGVR).Namespace(PlatformNamespace).List(ctx, metav1.ListOptions{LabelSelector: EngineSelector(run)})
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range list.Items {
		_, err := dyn.Resource(EngineGVR).Namespace(PlatformNamespace).Patch(ctx, e.GetName(), types.MergePatchType,
			[]byte(`{"spec":{"engineState":"stop"}}`), metav1.PatchOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// StopWorkflow annotates the reason and sets spec.shutdown Stop (never
// Terminate: Terminate skips onExit, and the revert lives there).
func StopWorkflow(ctx context.Context, dyn dynamic.Interface, ns, name, reason string) error {
	patch, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]string{AnnotationAbort: reason}},
		"spec":     map[string]any{"shutdown": "Stop"},
	})
	_, err := dyn.Resource(WorkflowGVR).Namespace(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// ── fault ────────────────────────────────────────────────────────────────────

// Fault injects stage/index and waits for its verdict.
func (rt *Runtime) Fault(ctx context.Context, stage, index int) error {
	s := rt.Snapshot
	f, t, sc, err := s.FaultAt(stage, index)
	if err != nil {
		return infra("%v", err)
	}
	if set := rt.Settings(ctx); set.Engaged() {
		return refused("the chaos safety lever is engaged: %s", set.Reason)
	}
	if !rt.GuardFresh(ctx) {
		return infra("no guard: the heartbeat Lease %s is missing or older than 15 s, and no fault runs unwatched", guardLease(rt.Run))
	}
	started := rt.now()
	if rt.DryRun {
		_ = rt.Output("verdict", "Pass")
		_ = rt.Output("probeSuccess", "")
		_ = rt.Output("startedAt", Timestamp(started))
		_ = rt.Output("endedAt", Timestamp(rt.now()))
		return nil
	}
	cat, err := rt.Catalogue(ctx)
	if err != nil {
		return infra("%v", err)
	}
	probeURL, code := "", 0
	if sc.Probe != "none" && f.App != "" {
		probeURL = rt.serviceURL(ctx, t.Namespace, f.App, f)
		if f.Probe != nil {
			code = f.Probe.Status
		}
	}
	kind, err := rt.targetKind(ctx, t)
	if err != nil {
		return err
	}
	engine, err := BuildEngine(EngineInput{Snapshot: s, Catalogue: cat, Stage: stage, Index: index, Run: rt.Run,
		ProbeURL: probeURL, ProbeCode: code, Attended: s.Attended(), AppKind: kind})
	if err != nil {
		return infra("%v", err)
	}
	engines := rt.Dyn.Resource(EngineGVR).Namespace(PlatformNamespace)
	if _, err := engines.Create(ctx, engine, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return infra("creating ChaosEngine %s: %v", engine.GetName(), err)
	}
	_ = rt.Output("engine", engine.GetName())
	_ = rt.Output("startedAt", Timestamp(started))
	rt.publish(ctx, events.TypeFaultInjected, map[string]any{"run": rt.Run, "engine": engine.GetName(), "scenario": sc.ID, "fault": sc.Fault, "app": f.App, "namespace": t.Namespace})
	resultName := engine.GetName() + "-" + sc.Fault
	deadline := started.Add(Duration(f.Duration, time.Minute) + 10*time.Minute)
	for {
		res, err := rt.Dyn.Resource(ResultGVR).Namespace(PlatformNamespace).Get(ctx, resultName, metav1.GetOptions{})
		if err == nil {
			if v, probe, done := ResultVerdict(res); done {
				_ = rt.Output("verdict", v)
				_ = rt.Output("probeSuccess", probe)
				_ = rt.Output("endedAt", Timestamp(rt.now()))
				return nil
			}
		}
		if rt.now().After(deadline) {
			_ = StopEngines(context.Background(), rt.Dyn, rt.Run)
			return infra("ChaosResult %s did not complete by %s", resultName, Timestamp(deadline))
		}
		if err := rt.sleep(ctx, rt.poll()); err != nil {
			// SIGTERM (a Stop): stop this engine before going.
			_, _ = engines.Patch(context.Background(), engine.GetName(), types.MergePatchType, []byte(`{"spec":{"engineState":"stop"}}`), metav1.PatchOptions{})
			return infra("interrupted: %v", err)
		}
	}
}

// serviceURL is the in-cluster URL of the application's Service (first port).
func (rt *Runtime) serviceURL(ctx context.Context, ns, app string, f Fault) string {
	svc, err := rt.Kube.CoreV1().Services(ns).Get(ctx, app, metav1.GetOptions{})
	if err != nil || len(svc.Spec.Ports) == 0 {
		return ""
	}
	path := "/"
	if f.Probe != nil && f.Probe.Path != "" {
		path = f.Probe.Path
	}
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", app, ns, svc.Spec.Ports[0].Port, path)
}

// ── load ─────────────────────────────────────────────────────────────────────

// LoadSummary is the load step's output.
type LoadSummary struct {
	URL      string  `json:"url"`
	Rate     int     `json:"rate"`
	Requests int     `json:"requests"`
	Errors   int     `json:"errors"`
	P95ms    float64 `json:"p95ms"`
	Test     string  `json:"test,omitempty"`
}

// Load drives constant-rate GETs for the stage's longest fault.
func (rt *Runtime) Load(ctx context.Context, stage, index int) error {
	s := rt.Snapshot
	if index < 0 || index >= len(s.Parameters.Load) || stage < 0 || stage >= len(s.Parameters.Stages) {
		return infra("no load %d for stage %d", index, stage)
	}
	l := s.Parameters.Load[index]
	rate, _ := strconv.Atoi(strings.TrimSuffix(l.Rate, "/s"))
	if rate <= 0 || rate > 200 {
		return infra("load rate %q must be 1–200/s", l.Rate)
	}
	var dur time.Duration
	for _, f := range s.Parameters.Stages[stage].Faults {
		if d := Duration(f.Duration, time.Minute); d > dur {
			dur = d
		}
	}
	url := rt.serviceURL(ctx, s.EnvironmentNamespace, l.App, Fault{Probe: &struct {
		Path   string `json:"path,omitempty"`
		Status int    `json:"status,omitempty"`
	}{Path: l.Path}})
	if url == "" {
		return infra("application %s has no Service in %s", l.App, s.EnvironmentNamespace)
	}
	sum := LoadSummary{URL: url, Rate: rate, Test: l.Test}
	if !rt.DryRun {
		sum = RunConstantLoad(ctx, &http.Client{Timeout: 5 * time.Second}, url, rate, dur)
		sum.Test = l.Test
	}
	b, _ := json.Marshal(sum)
	_ = rt.Output("summary", string(b))
	passed := sum.Requests == 0 || float64(sum.Errors) <= 0.05*float64(sum.Requests)
	_ = rt.Output("thresholdsPassed", strconv.FormatBool(passed))
	return nil
}

// RunConstantLoad issues rate GETs per second for d and summarises them.
func RunConstantLoad(ctx context.Context, c *http.Client, url string, rate int, d time.Duration) LoadSummary {
	sum := LoadSummary{URL: url, Rate: rate}
	var mu sync.Mutex
	var lat []float64
	var wg sync.WaitGroup
	tick := time.NewTicker(time.Second / time.Duration(rate))
	defer tick.Stop()
	end := time.After(d)
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-end:
			break loop
		case <-tick.C:
			wg.Add(1)
			go func() {
				defer wg.Done()
				t0 := time.Now()
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
				resp, err := c.Do(req)
				ms := float64(time.Since(t0).Milliseconds())
				mu.Lock()
				defer mu.Unlock()
				sum.Requests++
				lat = append(lat, ms)
				if err != nil {
					sum.Errors++
					return
				}
				resp.Body.Close()
				if resp.StatusCode >= 500 {
					sum.Errors++
				}
			}()
		}
	}
	wg.Wait()
	sort.Float64s(lat)
	if len(lat) > 0 {
		sum.P95ms = lat[int(float64(len(lat)-1)*0.95)]
	}
	return sum
}

// ── recover ──────────────────────────────────────────────────────────────────

// StageVerdict is Pass only when every fault passed (a dry run's faults pass)
// and recovery finished within every fault's objective.
func StageVerdict(verdicts []string, recovered bool, recoverySeconds int, within []int) string {
	if !recovered || len(verdicts) == 0 {
		return "Fail"
	}
	for _, v := range verdicts {
		if v != "Pass" {
			return "Fail"
		}
	}
	for _, w := range within {
		if w > 0 && recoverySeconds > w {
			return "Fail"
		}
	}
	return "Pass"
}

// Recover waits recovery.between, then until every target of the stage is
// ready and the steady state holds for steadyStateFor.
func (rt *Runtime) Recover(ctx context.Context, stage int, verdicts []string) error {
	s := rt.Snapshot
	if stage < 0 || stage >= len(s.Parameters.Stages) {
		return infra("no stage %d", stage)
	}
	st := s.Parameters.Stages[stage]
	start := rt.now()
	if err := rt.sleep(ctx, Duration(s.Parameters.Recovery.Between, time.Minute)); err != nil {
		return infra("%v", err)
	}
	hold := Duration(s.Parameters.Recovery.SteadyStateFor, 2*time.Minute)
	deadline := rt.now().Add(15 * time.Minute)
	var since time.Time
	recovered := false
	for !rt.now().After(deadline) {
		ok := true
		for _, t := range s.Targets {
			if t.Stage != st.Name {
				continue
			}
			ts, err := rt.observe(ctx, t)
			if err != nil || ts.Pods == 0 || ts.Ready < ts.Pods {
				ok = false
			}
		}
		if ok && rt.Prom != nil {
			ok, _ = HoldsSteadyState(ctx, rt.Prom, s.Parameters.SteadyState.SLIs, s.EnvironmentNamespace)
		}
		switch {
		case !ok:
			since = time.Time{}
		case since.IsZero():
			since = rt.now()
		}
		if !since.IsZero() && rt.now().Sub(since) >= hold {
			recovered = true
			break
		}
		if err := rt.sleep(ctx, rt.poll()); err != nil {
			return infra("%v", err)
		}
	}
	secs := -1
	if recovered {
		secs = int(since.Sub(start).Seconds())
	}
	var within []int
	for _, f := range st.Faults {
		if f.Expect != nil {
			within = append(within, int(Duration(f.Expect.RecoveryWithin, 0).Seconds()))
		}
	}
	_ = rt.Output("recoverySeconds", strconv.Itoa(secs))
	_ = rt.Output("verdict", StageVerdict(verdicts, recovered, secs, within))
	rt.publish(ctx, events.TypeFaultReverted, map[string]any{"run": rt.Run, "stage": st.Name, "recoverySeconds": secs, "by": "recover"})
	return nil
}

// ── revert ───────────────────────────────────────────────────────────────────

// Revert stops and deletes the run's engines, lists leftovers and releases the
// locks. It never fails the exit handler: what it could not do is reported.
func (rt *Runtime) Revert(ctx context.Context) error {
	var leftovers []string
	if err := StopEngines(ctx, rt.Dyn, rt.Run); err != nil {
		leftovers = append(leftovers, "could not stop every engine: "+err.Error())
	}
	_ = rt.sleep(ctx, 10*time.Second)
	engines := rt.Dyn.Resource(EngineGVR).Namespace(PlatformNamespace)
	if list, err := engines.List(ctx, metav1.ListOptions{LabelSelector: EngineSelector(rt.Run)}); err == nil {
		for _, e := range list.Items {
			if err := engines.Delete(ctx, e.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				leftovers = append(leftovers, "ChaosEngine "+e.GetName()+": "+err.Error())
			}
		}
	}
	// What Litmus should have removed: the partition fault's NetworkPolicies.
	if nps, err := rt.Kube.NetworkingV1().NetworkPolicies(rt.Snapshot.EnvironmentNamespace).List(ctx, metav1.ListOptions{}); err == nil {
		for _, np := range nps.Items {
			if strings.Contains(np.Name, "pod-network-partition") || np.Labels["chaosUID"] != "" {
				leftovers = append(leftovers, "NetworkPolicy "+np.Namespace+"/"+np.Name)
			}
		}
	}
	if err := rt.ReleaseLock(ctx); err != nil {
		leftovers = append(leftovers, "Lease "+ChaosLockLease+": "+err.Error())
	}
	_ = rt.Kube.CoordinationV1().Leases(rt.Snapshot.EnvironmentNamespace).Delete(ctx, guardLease(rt.Run), metav1.DeleteOptions{})
	b, _ := json.Marshal(leftovers)
	if leftovers == nil {
		b = []byte("[]")
	}
	_ = rt.Output("leftovers", string(b))
	return nil
}
