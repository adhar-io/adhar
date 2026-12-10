package chaos

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"adhar-io/adhar/platform/events"
	"adhar-io/adhar/platform/gameday"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func engine(name, run, ns, state string, created time.Time, duration string, labels map[string]any) *unstructured.Unstructured {
	l := map[string]any{
		gameday.LabelGameDay: "checkout", gameday.LabelRun: run, gameday.LabelPlan: "checkout",
		gameday.LabelProject: "shop", gameday.LabelEnvironment: "test", gameday.LabelApplication: "checkout",
		"adhar.io/chaos-scenario": "pod-delete-one",
	}
	for k, v := range labels {
		if v == nil {
			delete(l, k)
		} else {
			l[k] = v
		}
	}
	env := []any{}
	if duration != "" {
		env = append(env, map[string]any{"name": "TOTAL_CHAOS_DURATION", "value": duration})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "litmuschaos.io/v1alpha1", "kind": "ChaosEngine",
		"metadata": map[string]any{
			"name": name, "namespace": gameday.PlatformNamespace, "labels": l,
			"annotations":       map[string]any{AnnotationGameDayNamespace: ns},
			"creationTimestamp": created.Format(time.RFC3339),
		},
		"spec": map[string]any{
			"engineState": state, "appinfo": map[string]any{"appns": "shop-test"},
			"experiments": []any{map[string]any{"name": "pod-delete", "spec": map[string]any{"components": map[string]any{"env": env}}}},
		},
	}}
}

func workflow(ns, name, phase, shutdown string, gameDay bool) *unstructured.Unstructured {
	labels := map[string]any{}
	if gameDay {
		labels[gameday.LabelGameDay] = "checkout"
	}
	spec := map[string]any{}
	if shutdown != "" {
		spec["shutdown"] = shutdown
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": labels},
		"spec":     spec, "status": map[string]any{"phase": phase},
	}}
}

func settings(lever string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: gameday.SettingsConfigMap, Namespace: gameday.PlatformNamespace},
		Data:       map[string]string{"safetyLever": lever, "reason": "incident INC-42"},
	}
}

type world struct {
	sweeper *Sweeper
	dyn     *dynamicfake.FakeDynamicClient
	kube    *kubefake.Clientset
}

func newWorld(t *testing.T, litmus, argo bool, cm *corev1.ConfigMap, objs ...runtime.Object) world {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gameday.EngineGVR: "ChaosEngineList", gameday.WorkflowGVR: "WorkflowList",
	}, objs...)
	var kube *kubefake.Clientset
	if cm != nil {
		kube = kubefake.NewClientset(cm)
	} else {
		kube = kubefake.NewClientset()
	}
	disc := kube.Discovery().(*fakediscovery.FakeDiscovery)
	if litmus {
		disc.Resources = append(disc.Resources, &metav1.APIResourceList{GroupVersion: "litmuschaos.io/v1alpha1",
			APIResources: []metav1.APIResource{{Name: "chaosengines"}, {Name: "chaosresults"}}})
	}
	if argo {
		disc.Resources = append(disc.Resources, &metav1.APIResourceList{GroupVersion: "argoproj.io/v1alpha1",
			APIResources: []metav1.APIResource{{Name: "workflows"}}})
	}
	return world{
		sweeper: &Sweeper{Dyn: dyn, Kube: kube, Discovery: disc, Now: func() time.Time { return t0 }},
		dyn:     dyn, kube: kube,
	}
}

func (w world) engineState(t *testing.T, name string) string {
	t.Helper()
	e, err := w.dyn.Resource(gameday.EngineGVR).Namespace(gameday.PlatformNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := unstructured.NestedString(e.Object, "spec", "engineState")
	return s
}

func (w world) workflow(t *testing.T, ns, name string) (shutdown, reason string) {
	t.Helper()
	o, err := w.dyn.Resource(gameday.WorkflowGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	shutdown, _, _ = unstructured.NestedString(o.Object, "spec", "shutdown")
	return shutdown, o.GetAnnotations()[gameday.AnnotationAbort]
}

func sorted(s []string) []string { s = append([]string(nil), s...); sort.Strings(s); return s }

// The lever (§8.5, row 4): every active game-day engine stops and every running
// game-day Workflow is Stopped, guard or no guard. Nothing else is touched.
func TestTheLeverStopsEveryGameDayEngineAndRun(t *testing.T) {
	young := t0.Add(-10 * time.Second)
	w := newWorld(t, true, true, settings("engaged"),
		engine("gd-a", "checkout-abc", "shop", "active", young, "60", nil),
		engine("gd-b", "cart-xyz", "cart", "active", young, "60", nil),
		engine("gd-done", "checkout-old", "shop", "stop", young, "60", nil),
		engine("resilience-run", "", "", "active", young, "60", map[string]any{gameday.LabelGameDay: nil, "adhar.io/resilience-test": "true"}),
		workflow("shop", "checkout-abc", "Running", "", true),
		workflow("cart", "cart-xyz", "Pending", "", true),
		workflow("shop", "checkout-old", "Succeeded", "", true),
		workflow("shop", "checkout-stopping", "Running", "Stop", true),
		workflow("shop", "nightly-report", "Running", "", false),
	)
	res, err := w.sweeper.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Engaged {
		t.Fatal("lever engaged but the sweep did not say so")
	}
	if got, want := sorted(res.EnginesStopped), []string{"adhar-system/gd-a (lever)", "adhar-system/gd-b (lever)"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("engines stopped %v, want %v", got, want)
	}
	for _, n := range []string{"gd-a", "gd-b", "gd-done"} {
		if s := w.engineState(t, n); s != "stop" {
			t.Errorf("engine %s is %q, want stop", n, s)
		}
	}
	if s := w.engineState(t, "resilience-run"); s != "active" {
		t.Errorf("the resilience runner's engine is not a game day's and must be left alone; got %q", s)
	}
	if got, want := sorted(res.WorkflowsStopped), []string{"cart/cart-xyz (lever)", "shop/checkout-abc (lever)"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("workflows stopped %v, want %v", got, want)
	}
	sd, reason := w.workflow(t, "shop", "checkout-abc")
	if sd != "Stop" {
		t.Errorf("a lever stop must be shutdown Stop (never Terminate: the revert is the exit handler), got %q", sd)
	}
	if !strings.Contains(reason, "safety lever engaged") || !strings.Contains(reason, "INC-42") {
		t.Errorf("the run must say why it was stopped, got %q", reason)
	}
	if sd, _ := w.workflow(t, "shop", "nightly-report"); sd != "" {
		t.Errorf("a workflow that is not a game day was stopped (%q)", sd)
	}
	if sd, _ := w.workflow(t, "shop", "checkout-old"); sd != "" {
		t.Errorf("a finished run was patched (%q)", sd)
	}
}

// A missing adhar-chaos-settings reads as engaged (fail closed), like the
// guards, the preflight and Kyverno #8.
func TestMissingSettingsReadAsEngaged(t *testing.T) {
	w := newWorld(t, true, true, nil,
		engine("gd-a", "checkout-abc", "shop", "active", t0.Add(-time.Second), "60", nil),
		workflow("shop", "checkout-abc", "Running", "", true))
	res, err := w.sweeper.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Engaged || len(res.EnginesStopped) != 1 || len(res.WorkflowsStopped) != 1 {
		t.Fatalf("missing settings must stop everything: %+v", res)
	}
}

// A settings read that FAILS (not NotFound) is not a lever: a struggling API
// server must not Stop every game day in the cluster.
func TestASettingsReadErrorStopsNothing(t *testing.T) {
	w := newWorld(t, true, true, settings("released"),
		engine("gd-a", "checkout-abc", "shop", "active", t0.Add(-time.Hour), "60", nil),
		workflow("shop", "checkout-abc", "Running", "", true))
	w.kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcdserver: request timed out")
	})
	res, err := w.sweeper.Sweep(context.Background())
	if err == nil {
		t.Fatal("a failed settings read must be reported")
	}
	if len(res.EnginesStopped)+len(res.WorkflowsStopped) != 0 || w.engineState(t, "gd-a") != "active" {
		t.Fatalf("a failed settings read stopped something: %+v", res)
	}
}

// No Litmus, no sweep (F-16: the manager must not depend on optional CRDs).
func TestNoLitmusNoSweep(t *testing.T) {
	w := newWorld(t, false, true, nil, workflow("shop", "checkout-abc", "Running", "", true))
	res, err := w.sweeper.Sweep(context.Background())
	if err != nil || res.Engaged || len(res.WorkflowsStopped) != 0 {
		t.Fatalf("without the chaosengines CRD the sweeper must do nothing: %+v %v", res, err)
	}
}

// Stranded engines (§8.5, row 5) with the lever released: the run is gone, the
// run finished, or the engine outlived its fault + 5 min. A live run's young
// engine and running Workflows are left alone.
func TestStrandedEnginesAreStoppedAndLiveOnesAreNot(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	bridge := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		rw.WriteHeader(http.StatusOK)
	}))
	defer bridge.Close()

	w := newWorld(t, true, true, settings("released"),
		engine("live", "run-live", "shop", "active", t0.Add(-2*time.Minute), "120", nil),
		engine("orphan", "run-gone", "shop", "active", t0.Add(-30*time.Second), "120", nil),
		engine("after", "run-done", "shop", "active", t0.Add(-30*time.Second), "120", nil),
		engine("overdue", "run-hung", "shop", "active", t0.Add(-(120*time.Second+DefaultGrace+time.Second)), "120", nil),
		engine("in-grace", "run-hung2", "shop", "active", t0.Add(-(120*time.Second+DefaultGrace-time.Second)), "120", nil),
		engine("no-duration", "run-hung3", "shop", "active", t0.Add(-(fallbackFault+time.Minute)), "", nil),
		workflow("shop", "run-live", "Running", "", true),
		workflow("shop", "run-done", "Failed", "", true),
		workflow("shop", "run-hung", "Running", "", true),
		workflow("shop", "run-hung2", "Running", "", true),
		workflow("shop", "run-hung3", "Running", "", true),
	)
	w.sweeper.Events = events.NewPublisher(events.Options{BridgeURL: bridge.URL, Source: "/adhar/test/chaos-sweeper"})
	res, err := w.sweeper.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Engaged {
		t.Fatal("lever released but the sweep reads engaged")
	}
	stopped := map[string]bool{}
	for _, n := range []string{"live", "orphan", "after", "overdue", "in-grace", "no-duration"} {
		stopped[n] = w.engineState(t, n) == "stop"
	}
	want := map[string]bool{"live": false, "orphan": true, "after": true, "overdue": true, "in-grace": false, "no-duration": false}
	for n, v := range want {
		if stopped[n] != v {
			t.Errorf("engine %s stopped=%v, want %v", n, stopped[n], v)
		}
	}
	if len(res.WorkflowsStopped) != 0 {
		t.Errorf("with the lever released the sweeper never stops a run: %v", res.WorkflowsStopped)
	}
	for _, e := range res.EnginesStopped {
		if !strings.HasSuffix(e, "("+BySweeper+")") {
			t.Errorf("a stranded stop is by %q: %s", BySweeper, e)
		}
	}
	flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.sweeper.Events.Close(flush)
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(bodies, "\n")
	if n := strings.Count(all, events.TypeFaultReverted); n != 3 {
		t.Errorf("want one %s event per stopped engine (3), got %d in %q", events.TypeFaultReverted, n, all)
	}
	if !strings.Contains(all, `"by":"sweeper"`) || !strings.Contains(all, "shop-test/orphan") {
		t.Errorf("the event must say who stopped it and name <env-ns>/<engine>: %q", all)
	}
}

func TestFaultDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"90": 90 * time.Second, "": fallbackFault, "1m": fallbackFault, "0": fallbackFault} {
		if got := faultDuration(engine("x", "r", "shop", "active", t0, in, nil)); got != want {
			t.Errorf("TOTAL_CHAOS_DURATION %q → %s, want %s", in, got, want)
		}
	}
}

// The sweeper exists only if the manager registers it, in the long-running
// manager (a bootstrap process that exits on sync must not own the lever).
func TestTheManagerRegistersTheSweeper(t *testing.T) {
	src, err := os.ReadFile("../run.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	i := strings.Index(s, "chaos.SetupWithManager(mgr")
	if i < 0 {
		t.Fatal("platform/controllers/run.go does not register the chaos sweeper (chaos.SetupWithManager)")
	}
	// The line that opens the block the registration sits in.
	lines := strings.Split(s[:i], "\n")
	block := lines[len(lines)-2]
	if strings.TrimSpace(block) != "if !exitOnSync {" {
		t.Fatalf("the chaos sweeper must be registered only when !exitOnSync, got %q", block)
	}
}
