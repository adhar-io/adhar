// Package chaos holds the controller manager's game-day duties (design 0026
// §8.5): the sweeper that stops stranded faults and enforces the chaos safety
// lever cluster-wide even when every guard pod is gone.
package chaos

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"adhar-io/adhar/platform/events"
	"adhar-io/adhar/platform/gameday"
)

// Defaults. The design's worst case for the lever is 60 s; polling at half
// that leaves a missed tick inside the budget.
const (
	DefaultInterval = 30 * time.Second
	// DefaultGrace is added to an engine's TOTAL_CHAOS_DURATION before an
	// engine whose run still looks alive counts as stranded.
	DefaultGrace = 5 * time.Minute
	// fallbackFault is the duration assumed for an engine that states none
	// or states one that does not parse: the longest fault a plan may ask for
	// (the composition's 600 s cap), so the sweeper never stops one early.
	fallbackFault = 600 * time.Second
)

// Who stopped something, as carried by the event and the metric.
const (
	BySweeper = "sweeper"
	ByLever   = "lever"
)

// AnnotationGameDayNamespace is where an engine records its run's namespace
// (gameday.BuildEngine).
const AnnotationGameDayNamespace = "adhar.io/gameday-namespace"

var (
	stoppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "adhar_chaos_sweeper_stopped_total",
		Help: "Game-day ChaosEngines and Workflows the chaos sweeper stopped, by kind (engine|workflow) and by (sweeper = stranded, lever = the safety lever was engaged).",
	}, []string{"kind", "by"})
	registerMetrics sync.Once
)

// Sweeper is a leader-elected manager.Runnable. It POLLS with a dynamic client
// and starts no informer, so an absent Litmus or Argo CRD cannot fail the
// manager's cache sync (design 0026 F-16).
type Sweeper struct {
	Dyn       dynamic.Interface
	Kube      kubernetes.Interface
	Discovery discovery.DiscoveryInterface
	Events    *events.Publisher
	Interval  time.Duration
	Grace     time.Duration
	Now       func() time.Time
}

// Result is what one sweep did.
type Result struct {
	Engaged          bool
	EnginesStopped   []string // <namespace>/<name> (by)
	WorkflowsStopped []string // <namespace>/<name> (by)
}

// SetupWithManager registers the sweeper and gives it its own publisher,
// closed (bounded) when the manager stops.
func SetupWithManager(mgr ctrl.Manager, bus *events.Publisher) error {
	cfg := mgr.GetConfig()
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	return mgr.Add(&Sweeper{Dyn: dyn, Kube: kube, Discovery: kube.Discovery(), Events: bus})
}

// NeedLeaderElection: two sweepers would stop the same things twice and
// double-count the metric.
func (s *Sweeper) NeedLeaderElection() bool { return true }

// Start sweeps every Interval until the context ends.
func (s *Sweeper) Start(ctx context.Context) error {
	registerMetrics.Do(func() { ctrlmetrics.Registry.MustRegister(stoppedTotal) })
	logger := log.FromContext(ctx).WithName("chaos-sweeper")
	if s.Events != nil {
		defer func() {
			flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			s.Events.Close(flush)
		}()
	}
	interval := s.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		res, err := s.Sweep(ctx)
		if err != nil {
			logger.Error(err, "sweep")
		}
		if n := len(res.EnginesStopped) + len(res.WorkflowsStopped); n > 0 {
			logger.Info("stopped game-day chaos", "engines", res.EnginesStopped, "workflows", res.WorkflowsStopped, "leverEngaged", res.Engaged)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (s *Sweeper) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// served reports whether the API server serves a resource; a missing group
// is not an error, it is "Litmus/Argo is not installed".
func (s *Sweeper) served(gvr schema.GroupVersionResource) bool {
	if s.Discovery == nil {
		return false
	}
	list, err := s.Discovery.ServerResourcesForGroupVersion(gvr.GroupVersion().String())
	if err != nil || list == nil {
		return false
	}
	for _, r := range list.APIResources {
		if r.Name == gvr.Resource {
			return true
		}
	}
	return false
}

// Sweep is one pass. With the lever engaged (or adhar-chaos-settings missing,
// which reads as engaged) it stops every active game-day engine and Stops every
// running game-day Workflow. Otherwise it stops only stranded engines: their
// run is gone or finished, or they have outlived their fault + Grace.
func (s *Sweeper) Sweep(ctx context.Context) (Result, error) {
	var res Result
	if !s.served(gameday.EngineGVR) {
		return res, nil // no Litmus, no game days: nothing to do (§8.5)
	}
	cm, err := s.Kube.CoreV1().ConfigMaps(gameday.PlatformNamespace).Get(ctx, gameday.SettingsConfigMap, metav1.GetOptions{})
	var settings gameday.Settings
	switch {
	case err == nil:
		settings = gameday.ParseSettings(cm.Data, true)
	case apierrors.IsNotFound(err):
		settings = gameday.ParseSettings(nil, false)
	default:
		// The API is struggling; do not read a transient error as "engaged"
		// and Stop every game day in the cluster. The next tick decides.
		return res, fmt.Errorf("reading %s: %w", gameday.SettingsConfigMap, err)
	}
	res.Engaged = settings.Engaged()
	leverReason := "safety lever engaged"
	if settings.Reason != "" {
		leverReason += ": " + settings.Reason
	}

	var errs []string
	engines, err := s.Dyn.Resource(gameday.EngineGVR).Namespace(gameday.PlatformNamespace).List(ctx, metav1.ListOptions{LabelSelector: gameday.LabelGameDay})
	if err != nil {
		return res, fmt.Errorf("listing game-day engines: %w", err)
	}
	argo := s.served(gameday.WorkflowGVR)
	for i := range engines.Items {
		e := &engines.Items[i]
		if state, _, _ := unstructured.NestedString(e.Object, "spec", "engineState"); state == "stop" {
			continue
		}
		by, reason := ByLever, leverReason
		if !res.Engaged {
			stranded, why := s.stranded(ctx, e, argo)
			if !stranded {
				continue
			}
			by, reason = BySweeper, why
		}
		if err := s.stopEngine(ctx, e); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		res.EnginesStopped = append(res.EnginesStopped, e.GetNamespace()+"/"+e.GetName()+" ("+by+")")
		stoppedTotal.WithLabelValues("engine", by).Inc()
		s.publishReverted(ctx, e, by, reason)
	}

	if res.Engaged && argo {
		wfs, err := s.Dyn.Resource(gameday.WorkflowGVR).List(ctx, metav1.ListOptions{LabelSelector: gameday.LabelGameDay})
		if err != nil {
			errs = append(errs, "listing game-day workflows: "+err.Error())
		} else {
			for i := range wfs.Items {
				w := &wfs.Items[i]
				if finished(w) {
					continue
				}
				if sd, _, _ := unstructured.NestedString(w.Object, "spec", "shutdown"); sd != "" {
					continue // already stopping (or terminated by hand)
				}
				if err := gameday.StopWorkflow(ctx, s.Dyn, w.GetNamespace(), w.GetName(), leverReason); err != nil && !apierrors.IsNotFound(err) {
					errs = append(errs, err.Error())
					continue
				}
				res.WorkflowsStopped = append(res.WorkflowsStopped, w.GetNamespace()+"/"+w.GetName()+" ("+ByLever+")")
				stoppedTotal.WithLabelValues("workflow", ByLever).Inc()
			}
		}
	}
	if len(errs) > 0 {
		return res, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return res, nil
}

// stranded decides whether an active engine has lost its run.
func (s *Sweeper) stranded(ctx context.Context, e *unstructured.Unstructured, argo bool) (bool, string) {
	run := e.GetLabels()[gameday.LabelRun]
	ns := e.GetAnnotations()[AnnotationGameDayNamespace]
	if argo && run != "" && ns != "" {
		w, err := s.Dyn.Resource(gameday.WorkflowGVR).Namespace(ns).Get(ctx, run, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return true, fmt.Sprintf("its run %s/%s no longer exists", ns, run)
		case err == nil && finished(w):
			phase, _, _ := unstructured.NestedString(w.Object, "status", "phase")
			return true, fmt.Sprintf("its run %s/%s has finished (%s)", ns, run, phase)
		}
		// Any other error: fall through to the age rule, never guess.
	}
	limit := faultDuration(e) + s.grace()
	if age := s.now().Sub(e.GetCreationTimestamp().Time); age > limit {
		return true, fmt.Sprintf("it has run %s, longer than its fault plus %s", age.Round(time.Second), s.grace())
	}
	return false, ""
}

func (s *Sweeper) grace() time.Duration {
	if s.Grace > 0 {
		return s.Grace
	}
	return DefaultGrace
}

func (s *Sweeper) stopEngine(ctx context.Context, e *unstructured.Unstructured) error {
	_, err := s.Dyn.Resource(gameday.EngineGVR).Namespace(e.GetNamespace()).Patch(ctx, e.GetName(),
		"application/merge-patch+json", []byte(`{"spec":{"engineState":"stop"}}`), metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (s *Sweeper) publishReverted(ctx context.Context, e *unstructured.Unstructured, by, reason string) {
	if s.Events == nil {
		return
	}
	l := e.GetLabels()
	appns, _, _ := unstructured.NestedString(e.Object, "spec", "appinfo", "appns")
	raw, _ := json.Marshal(map[string]any{
		"scenario": l["adhar.io/chaos-scenario"], "app": l[gameday.LabelApplication], "by": by,
		"reason": reason, "run": l[gameday.LabelRun], "plan": l[gameday.LabelPlan], "engine": e.GetName(),
	})
	s.Events.Publish(ctx, events.Event{
		Type: events.TypeFaultReverted, Subject: appns + "/" + e.GetName(),
		Project: l[gameday.LabelProject], Environment: l[gameday.LabelEnvironment], Plane: "workload",
		DataContentType: "application/json", Data: raw,
	})
}

func finished(w *unstructured.Unstructured) bool {
	phase, _, _ := unstructured.NestedString(w.Object, "status", "phase")
	switch phase {
	case "Succeeded", "Failed", "Error":
		return true
	}
	return false
}

// faultDuration reads TOTAL_CHAOS_DURATION (seconds) from the engine's
// experiments; the longest one wins.
func faultDuration(e *unstructured.Unstructured) time.Duration {
	exps, _, _ := unstructured.NestedSlice(e.Object, "spec", "experiments")
	var longest time.Duration
	for _, x := range exps {
		env, _, _ := unstructured.NestedSlice(asMap(x), "spec", "components", "env")
		for _, v := range env {
			m := asMap(v)
			if m["name"] != "TOTAL_CHAOS_DURATION" {
				continue
			}
			str, _ := m["value"].(string)
			n, err := strconv.Atoi(strings.TrimSpace(str))
			if err != nil || n <= 0 {
				return fallbackFault
			}
			if d := time.Duration(n) * time.Second; d > longest {
				longest = d
			}
		}
	}
	if longest == 0 {
		return fallbackFault
	}
	return longest
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
