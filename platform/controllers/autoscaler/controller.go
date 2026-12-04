/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package autoscaler implements Adhar's node autoscaler: the cluster is
// created small and grows a worker at a time when pods cannot be scheduled,
// shrinking again when the workers sit idle.
//
// Why the platform ships its own instead of the upstream cluster-autoscaler:
// Adhar provisions plain cloud VMs and bootstraps Kubernetes on them with
// kubeadm (see platform/providers/kubeadm.go). The upstream autoscaler drives
// managed node groups (ASGs, MIGs, DOKS node pools) and has no provider for a
// self-managed kubeadm cluster on raw compute — so growing the cluster is the
// same operation `adhar cluster scale` performs, and that is exactly the path
// this controller reuses.
package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/events"
	pfactory "adhar-io/adhar/platform/providers"
)

// tickInterval is the steady-state cadence. Node capacity decisions are slow
// by nature (a kubeadm join takes minutes), so a minute of latency costs
// nothing and keeps the cloud API calls negligible.
const tickInterval = 60 * time.Second

// minEvaluationInterval is the floor between two real evaluations.
//
// The Pod and Node watches deliberately collapse onto one reconcile key, but
// the workqueue only de-duplicates an item while it is QUEUED: once a reconcile
// starts, the next event enqueues it again immediately. During bootstrap, when
// hundreds of pods are churning, that produced dozens of evaluations per second
// -- each one listing every pod and node in the cluster. The decisions were all
// "None" (the cooldowns in Decide saw to that), so the work was pure load on a
// single-node control plane, which is the component this platform strains most.
//
// A pending pod still gets a prompt answer: 15s is nothing next to the minutes
// a droplet takes to join.
const minEvaluationInterval = 15 * time.Second

// scaleActionTimeout bounds one cloud-side scale action. The reconcile context
// carries no deadline and this controller runs one reconcile at a time, so a
// single cloud API call or SSH step that never answers (a half-open TCP
// connection to the provider API) would otherwise stop ALL autoscaling until
// the manager restarts. Generous on purpose: creating, preparing and joining a
// burst of workers takes minutes, and a cut-off join is worse than a slow one.
const scaleActionTimeout = 45 * time.Minute

// scaler performs the cloud-side half of a decision. It exists so the policy
// and bookkeeping can be tested without a cloud account.
type scaler interface {
	// ScaleUp grows the group to `desired` workers (an absolute count, not a
	// delta) so a burst and a single step use the same call.
	ScaleUp(ctx context.Context, spec *clusterSpec, nodeGroup string, desired int32) error
	ScaleDown(ctx context.Context, spec *clusterSpec, nodeName string) error
}

// Reconciler keeps the worker count matched to demand.
type Reconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// Namespace holds the AdharPlatform and the bootstrap ConfigMap/Secrets.
	Namespace string
	// PlatformName selects one AdharPlatform; empty means "the only one in the
	// namespace", which is the normal single-platform case.
	PlatformName string
	// DrainTimeout bounds the eviction phase of a scale-down (default 5m).
	DrainTimeout time.Duration

	// Events publishes node-lifecycle events onto the platform bus. Nil is a
	// working configuration: publishing is advisory, and a scale decision must
	// never depend on a broker.
	Events *events.Publisher

	// Scaler defaults to the real cloud-provider implementation; tests
	// substitute a fake.
	Scaler scaler
	// NodeUsage reads each node's measured CPU (kubelet stats); nil skips it and
	// the decision falls back to requests alone. See usage.go.
	NodeUsage NodeUsageReader
	// Now is injectable so cooldown behaviour is testable.
	Now func() time.Time
	// RESTConfig reaches the API server for the one-time OIDC trust on a
	// self-managed control plane (apiserver_oidc.go). Nil disables that step.
	RESTConfig *rest.Config
	// EnableOIDC applies the API server's OIDC trust; tests substitute it.
	EnableOIDC func(ctx context.Context, prov pfactory.Provider, clusterName string, rc *rest.Config) (string, error)
	// ProviderFor builds the cloud provider for the OIDC step; nil means
	// r.newProvider. Tests substitute it.
	ProviderFor func(ctx context.Context, spec *clusterSpec) (pfactory.Provider, error)

	// lastEvaluated debounces the watch-driven reconciles; see
	// minEvaluationInterval. Guarded by mu because reconciles may overlap.
	mu            sync.Mutex
	lastEvaluated time.Time
	// progress notices a scale-up that was reported done and never became
	// nodes (progress.go). Guarded by mu.
	progress scaleUpProgress
	// oidcNextAttempt throttles the OIDC trust retries. Guarded by mu.
	oidcNextAttempt time.Time

	// APIReader reads Volcano's PodGroups and Queues straight from the API
	// server: a plain LIST each tick, never an informer, because an informer
	// on a CRD that may be absent blocks the cache sync and has killed the
	// manager before. SetupWithManager sets it; nil falls back to Client.
	APIReader client.Reader
	// VolcanoServed reports whether the API server serves Volcano's scheduling
	// API. Nil asks discovery through RESTConfig; tests substitute it.
	VolcanoServed func(ctx context.Context) bool
	// volcanoDiscovery is built once from RESTConfig. Guarded by mu.
	volcanoDiscovery discovery.DiscoveryInterface
}

// dueIn reports how long remains before another evaluation is allowed, and
// records the evaluation when it is allowed to proceed now.
func (r *Reconciler) dueIn(now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.lastEvaluated.IsZero() {
		if wait := minEvaluationInterval - now.Sub(r.lastEvaluated); wait > 0 {
			return wait
		}
	}
	r.lastEvaluated = now
	return 0
}

// +kubebuilder:rbac:groups=platform.adhar.io,resources=adharplatforms,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.adhar.io,resources=adharplatforms/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch;update;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims;persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csinodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets;configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=scheduling.volcano.sh,resources=podgroups;queues,verbs=get;list

// SetupWithManager wires the controller.
//
// It watches only core types (Pods and Nodes) on purpose: a watch on a CRD
// that does not exist yet blocks the manager's cache sync and kills it at
// WaitForCacheSyncTimeout, which is why this controller can be registered
// unconditionally at bootstrap, before AdharPlatform even has a spec. The
// AdharPlatform itself is read on demand inside Reconcile, and so are Volcano's
// PodGroups and Queues (volcanoGangs), for the same reason.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.applyDefaults()
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}

	// Every event maps to the same reconcile key: the decision is always about
	// the cluster as a whole, so the workqueue collapses bursts into one tick.
	toPlatform := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: r.Namespace, Name: "node-autoscaler"}}}
	})

	return ctrl.NewControllerManagedBy(mgr).
		Named("node-autoscaler").
		// Pending pods are the scale-up signal; a pod going away frees
		// capacity and may open a scale-down.
		Watches(&corev1.Pod{}, toPlatform, builder.WithPredicates(pendingPodPredicate())).
		// Nodes are few, and their events guarantee the loop starts on an idle
		// cluster where no pod is pending (from then on the requeue keeps it
		// ticking).
		Watches(&corev1.Node{}, toPlatform).
		Complete(r)
}

// pendingPodPredicate lets through only what can change the answer: a pod
// that is (or became) Pending, and pod deletions.
func pendingPodPredicate() predicate.Predicate {
	isPending := func(o client.Object) bool {
		p, ok := o.(*corev1.Pod)
		return ok && p.Status.Phase == corev1.PodPending
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isPending(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return isPending(e.ObjectNew) || isPending(e.ObjectOld) },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// applyDefaults fills in the optional wiring. Called from both SetupWithManager
// and Reconcile so a directly constructed reconciler (tests, embedding) behaves
// identically to a managed one.
func (r *Reconciler) applyDefaults() {
	if r.Namespace == "" {
		r.Namespace = globals.AdharSystemNamespace
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Scaler == nil {
		r.Scaler = &providerScaler{r: r}
	}
}

// Reconcile runs one autoscaling tick.
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	r.applyDefaults()

	// Collapse event storms. Returning the remaining wait keeps the loop alive
	// without doing (or logging) any work.
	if wait := r.dueIn(r.Now()); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	// Runs before every gate below: the join path taints workers whether or
	// not autoscaling is on, and the first workers join before the platform
	// CR exists, so nothing else may stand between a node and its taint being
	// lifted.
	if err := r.clearStartupTaints(ctx); err != nil {
		logger.Error(err, "clearing CSI startup taints")
	}
	// A cordon this autoscaler added that outlived its scale-down (a failed
	// removal, a restart mid-drain) would strand the node forever: a cordoned
	// node is never a candidate again. See liftStaleCordons.
	if err := r.liftStaleCordons(ctx); err != nil {
		logger.Error(err, "lifting stale autoscaler cordons")
	}

	// Also before the autoscaling gate: Headlamp sign-in needs the API server
	// to trust Keycloak whether or not this cluster autoscales.
	r.ensureAPIServerOIDC(ctx)

	platform, err := r.findPlatform(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if platform == nil {
		// Nothing bootstrapped yet — keep ticking quietly.
		return ctrl.Result{RequeueAfter: tickInterval}, nil
	}

	spec := platform.Spec.Autoscaling.WithDefaults()
	if platform.Spec.Autoscaling == nil || !platform.Spec.Autoscaling.Enabled {
		if platform.Status.Autoscaling != nil && platform.Status.Autoscaling.Enabled {
			// Reflect the switch-off once, then stop writing status.
			_ = r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
				st.Enabled = false
				st.LastReason = "autoscaling disabled"
				st.UnderutilizedSince = nil
			})
		}
		return ctrl.Result{RequeueAfter: tickInterval}, nil
	}

	snapshot, err := r.snapshot(ctx, platform, spec)
	if err != nil {
		return ctrl.Result{}, err
	}
	decision := Decide(snapshot.Snapshot)
	logger.V(1).Info("autoscaling tick", "action", decision.Action, "workers", decision.Workers, "reason", decision.Reason)

	now := r.Now()
	var actionErr error
	switch decision.Action {
	case ActionScaleUp:
		r.event(platform, corev1.EventTypeNormal, "ScalingUp", decision.Reason)
		// The clock starts when the attempt starts, not when it finishes:
		// provisioning takes minutes and a crash mid-flight must not let the
		// next tick buy a second machine for the same pending pods.
		if err := r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
			st.LastScaleUp = &metav1.Time{Time: now}
		}); err != nil {
			return ctrl.Result{}, err
		}
		actx, cancel := context.WithTimeout(ctx, scaleActionTimeout)
		actionErr = r.Scaler.ScaleUp(actx, snapshot.cluster, spec.NodeGroup, decision.Workers+decision.ScaleUpBy)
		cancel()
	case ActionScaleDown:
		r.event(platform, corev1.EventTypeNormal, "ScalingDown", decision.Reason)
		if err := r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
			st.LastScaleDown = &metav1.Time{Time: now}
		}); err != nil {
			return ctrl.Result{}, err
		}
		actx, cancel := context.WithTimeout(ctx, scaleActionTimeout)
		actionErr = r.Scaler.ScaleDown(actx, snapshot.cluster, decision.Node)
		cancel()
	}

	reason := decision.Reason
	if actionErr != nil {
		reason = string(decision.Action) + " failed: " + actionErr.Error()
		r.event(platform, corev1.EventTypeWarning, string(decision.Action)+"Failed", reason)
		logger.Error(actionErr, "autoscaling action failed", "action", decision.Action, "node", decision.Node)
	}
	r.mu.Lock()
	if decision.Action == ActionScaleUp && actionErr == nil {
		r.progress.recordSuccess(decision.Workers+decision.ScaleUpBy, now)
	}
	stall, firstStall := r.progress.check(decision.Workers, now)
	r.mu.Unlock()
	if stall != "" {
		reason = "scale-up made no progress: " + stall
	}
	if firstStall {
		r.event(platform, corev1.EventTypeWarning, "ScaleUpMadeNoProgress", stall)
		logger.Info("scale-up made no progress", "detail", stall)
	}

	if err := r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
		st.Enabled = true
		st.Workers = decision.Workers
		st.LastReason = reason
		if decision.UnderutilizedSince != nil {
			st.UnderutilizedSince = &metav1.Time{Time: *decision.UnderutilizedSince}
		} else {
			st.UnderutilizedSince = nil
		}
		if spec.BatchPool == nil {
			st.BatchPool = nil
		}
		if spec.ModelPool == nil {
			st.ModelPool = nil
		}
	}); err != nil {
		return ctrl.Result{}, err
	}

	acted := decision.Action
	if spec.BatchPool != nil {
		a, err := r.reconcilePool(ctx, platform, spec, snapshot, acted, batchPoolKind(spec))
		if err != nil {
			return ctrl.Result{}, err
		}
		if a != ActionNone {
			acted = a
		}
	}
	if spec.ModelPool != nil {
		if _, err := r.reconcilePool(ctx, platform, spec, snapshot, acted, modelPoolKind(spec)); err != nil {
			return ctrl.Result{}, err
		}
	}

	// A failed action is reported and retried on the next tick rather than
	// returned as an error: controller-runtime's exponential backoff would
	// otherwise hammer the cloud API with a broken credential.
	return ctrl.Result{RequeueAfter: tickInterval}, nil
}

// poolKind is one dedicated node pool the controller decides about after the
// general workers: the batch pool (batch_pool.go) or the models pool
// (model_pool.go). Both are carried out the same way.
type poolKind struct {
	// what prefixes reasons and logs ("batch pool"); event prefixes events
	// ("BatchPool").
	what, event string
	nodeGroup   string
	// deferredBy names what may have acted first in a tick.
	deferredBy string
	decide     func(Snapshot) Decision
	// status returns the pool's status in an AutoscalingStatus, creating it.
	status func(*v1alpha1.AutoscalingStatus) *v1alpha1.BatchPoolStatus
}

// batchPoolKind and modelPoolKind describe the two pools.
func batchPoolKind(spec v1alpha1.AutoscalingSpec) poolKind {
	return poolKind{what: "batch pool", event: "BatchPool", nodeGroup: spec.BatchPool.WithDefaults().NodeGroup,
		deferredBy: "the general workers", decide: DecidePool, status: poolStatusOf}
}

func modelPoolKind(spec v1alpha1.AutoscalingSpec) poolKind {
	return poolKind{what: "models pool", event: "ModelPool", nodeGroup: spec.ModelPool.WithDefaults().NodeGroup,
		deferredBy: "the general workers or the batch pool", decide: DecideModelPool, status: modelPoolStatusOf}
}

// reconcileBatchPool decides about the batch node pool and carries it out
// (batch_pool.go). One cloud action per tick: when the general workers acted
// this tick, a pool action waits for the next one (a minute), so a tick stays
// bounded by one scaleActionTimeout and the general workers, which hold the
// platform itself, go first.
func (r *Reconciler) reconcileBatchPool(ctx context.Context, platform *v1alpha1.AdharPlatform, spec v1alpha1.AutoscalingSpec, snapshot *snapshotWithCluster, generalAction Action) error {
	_, err := r.reconcilePool(ctx, platform, spec, snapshot, generalAction, batchPoolKind(spec))
	return err
}

// reconcilePool decides about one dedicated pool and carries it out, deferring
// any action to the next tick when something else (priorAction) already acted
// in this one. It returns the action it took.
func (r *Reconciler) reconcilePool(ctx context.Context, platform *v1alpha1.AdharPlatform, spec v1alpha1.AutoscalingSpec, snapshot *snapshotWithCluster, priorAction Action, kind poolKind) (Action, error) {
	logger := log.FromContext(ctx)
	if kind.nodeGroup == spec.NodeGroup {
		// The pool and the general workers cannot be one group: every rule
		// here depends on telling them apart.
		return ActionNone, r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
			*kind.status(st) = v1alpha1.BatchPoolStatus{LastReason: kind.what + ": node group " + kind.nodeGroup +
				" is also the general workers' group; the pool is not autoscaled"}
		})
	}
	d := kind.decide(snapshot.Snapshot)
	if d.Action != ActionNone && priorAction != ActionNone {
		d.Reason += " (deferred: " + kind.deferredBy + " acted this tick)"
		d.Action = ActionNone
	}
	logger.V(1).Info(kind.what+" tick", "action", d.Action, "nodes", d.Workers, "reason", d.Reason)

	now := r.Now()
	var actionErr error
	switch d.Action {
	case ActionScaleUp:
		r.event(platform, corev1.EventTypeNormal, kind.event+"ScalingUp", d.Reason)
		if err := r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
			kind.status(st).LastScaleUp = &metav1.Time{Time: now}
		}); err != nil {
			return d.Action, err
		}
		actx, cancel := context.WithTimeout(ctx, scaleActionTimeout)
		actionErr = r.Scaler.ScaleUp(actx, snapshot.cluster, kind.nodeGroup, d.Workers+d.ScaleUpBy)
		cancel()
	case ActionScaleDown:
		r.event(platform, corev1.EventTypeNormal, kind.event+"ScalingDown", d.Reason)
		if err := r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
			kind.status(st).LastScaleDown = &metav1.Time{Time: now}
		}); err != nil {
			return d.Action, err
		}
		actx, cancel := context.WithTimeout(ctx, scaleActionTimeout)
		actionErr = r.Scaler.ScaleDown(actx, snapshot.cluster, d.Node)
		cancel()
	}
	reason := d.Reason
	if actionErr != nil {
		reason = kind.what + ": " + string(d.Action) + " failed: " + actionErr.Error()
		r.event(platform, corev1.EventTypeWarning, kind.event+string(d.Action)+"Failed", reason)
		logger.Error(actionErr, kind.what+" action failed", "action", d.Action, "node", d.Node)
	}
	return d.Action, r.patchStatus(ctx, platform, func(st *v1alpha1.AutoscalingStatus) {
		ps := kind.status(st)
		ps.Nodes = d.Workers
		ps.LastReason = reason
		if d.UnderutilizedSince != nil {
			ps.UnderutilizedSince = &metav1.Time{Time: *d.UnderutilizedSince}
		} else {
			ps.UnderutilizedSince = nil
		}
	})
}

// poolStatusOf returns status.autoscaling.batchPool, creating it.
func poolStatusOf(st *v1alpha1.AutoscalingStatus) *v1alpha1.BatchPoolStatus {
	if st.BatchPool == nil {
		st.BatchPool = &v1alpha1.BatchPoolStatus{}
	}
	return st.BatchPool
}

// modelPoolStatusOf returns status.autoscaling.modelPool, creating it.
func modelPoolStatusOf(st *v1alpha1.AutoscalingStatus) *v1alpha1.BatchPoolStatus {
	if st.ModelPool == nil {
		st.ModelPool = &v1alpha1.BatchPoolStatus{}
	}
	return st.ModelPool
}

// snapshotWithCluster bundles the decision input with the cloud facts the
// action needs.
type snapshotWithCluster struct {
	Snapshot
	cluster *clusterSpec
}

// snapshot reads the cluster state the decision is made from.
func (r *Reconciler) snapshot(ctx context.Context, platform *v1alpha1.AdharPlatform, spec v1alpha1.AutoscalingSpec) (*snapshotWithCluster, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods); err != nil {
		return nil, err
	}
	rwo, err := r.readWriteOnceClaims(ctx)
	if err != nil {
		return nil, err
	}
	nodeLocal, err := r.nodeLocalVolumes(ctx)
	if err != nil {
		return nil, err
	}

	// A missing cluster spec is not fatal for the read-only half of the tick:
	// status still reports utilization, and the action (which needs it) fails
	// with a clear reason.
	cluster, err := loadClusterSpec(ctx, r.Client, r.Namespace)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}

	var status v1alpha1.AutoscalingStatus
	var poolStatus, modelPoolStatus v1alpha1.BatchPoolStatus
	if platform.Status.Autoscaling != nil {
		status = *platform.Status.Autoscaling
		if status.BatchPool != nil {
			poolStatus = *status.BatchPool
		}
		if status.ModelPool != nil {
			modelPoolStatus = *status.ModelPool
		}
	}

	var usage map[string]int64
	if r.NodeUsage != nil {
		names := make([]string, 0, len(nodes.Items))
		for _, n := range nodes.Items {
			names = append(names, n.Name)
		}
		usage = r.NodeUsage(ctx, names)
	}
	gangs, queues := r.volcanoGangs(ctx)

	return &snapshotWithCluster{
		Snapshot: Snapshot{
			Spec:              spec,
			Status:            status,
			Nodes:             nodes.Items,
			Pods:              pods.Items,
			RWOClaims:         rwo,
			NodeLocalVolumes:  nodeLocal,
			VolumesPerNode:    r.volumesPerNode(ctx),
			NodeCPUUsageMilli: usage,
			Gangs:             gangs,
			Queues:            queues,
			Now:               r.Now(),
			PoolStatus:        poolStatus,
			ModelPoolStatus:   modelPoolStatus,
		},
		cluster: cluster,
	}, nil
}

// startupTaintMaxWait bounds how long a node stays tainted when no CSI driver
// ever registers (a cluster without block storage), so the taint cannot strand
// a node forever.
const startupTaintMaxWait = 10 * time.Minute

// clearStartupTaints lifts globals.NodeCSIStartupTaint from every worker whose
// CSINode has registered a driver — see StartupTaintsToClear for why.
func (r *Reconciler) clearStartupTaints(ctx context.Context) error {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return err
	}
	csinodes := &storagev1.CSINodeList{}
	if err := r.List(ctx, csinodes); err != nil && !meta.IsNoMatchError(err) {
		return err
	}
	var errs []error
	for _, name := range StartupTaintsToClear(nodes.Items, csinodes.Items, r.Now(), startupTaintMaxWait) {
		for i := range nodes.Items {
			if nodes.Items[i].Name != name {
				continue
			}
			node := &nodes.Items[i]
			base := node.DeepCopy()
			node.Spec.Taints = WithoutTaint(node.Spec.Taints, globals.NodeCSIStartupTaint)
			if err := r.Patch(ctx, node, client.MergeFrom(base)); err != nil {
				errs = append(errs, fmt.Errorf("node %s: %w", name, err))
				continue
			}
			log.FromContext(ctx).Info("CSI driver registered; node is schedulable", "node", name)
		}
	}
	return errors.Join(errs...)
}

// volumesPerNode reports how many block volumes one worker can host, read from
// what the CSI driver itself advertises (CSINode allocatable count) rather than
// hardcoded per cloud. On DigitalOcean this is 7, and it is the first capacity
// wall the full catalogue hits.
//
// Returns 0 when nothing advertises a limit — no CSI driver, or a driver with
// no attach limit — and the decision then scales one worker at a time.
func (r *Reconciler) volumesPerNode(ctx context.Context) int {
	list := &storagev1.CSINodeList{}
	if err := r.List(ctx, list); err != nil {
		// Not fatal: a missing limit only costs burst sizing, and saying so
		// once is better than silently scaling one node at a time forever.
		log.FromContext(ctx).V(1).Info("listing CSINodes for the volume attach limit", "error", err)
		return 0
	}
	// The smallest advertised limit is the safe one: a burst sized on a
	// roomier driver would over-provision for the node that actually blocks.
	best := 0
	for i := range list.Items {
		for _, d := range list.Items[i].Spec.Drivers {
			if d.Allocatable == nil || d.Allocatable.Count == nil {
				continue
			}
			c := int(*d.Allocatable.Count)
			if c > 0 && (best == 0 || c < best) {
				best = c
			}
		}
	}
	return best
}

// nodeLocalVolumes maps each node to one Bound PersistentVolume pinned to it by
// a required node affinity on the hostname — a node-local volume (local-path /
// adhar-local), whose data is that machine's disk. See Snapshot.NodeLocalVolumes.
func (r *Reconciler) nodeLocalVolumes(ctx context.Context) (map[string]string, error) {
	pvs := &corev1.PersistentVolumeList{}
	if err := r.List(ctx, pvs); err != nil {
		return nil, err
	}
	return NodeLocalVolumesOf(pvs.Items), nil
}

// NodeLocalVolumesOf is nodeLocalVolumes over a PV list (pure, for tests).
func NodeLocalVolumesOf(pvs []corev1.PersistentVolume) map[string]string {
	out := map[string]string{}
	for _, pv := range pvs {
		if pv.Status.Phase != corev1.VolumeBound || pv.Spec.ClaimRef == nil || pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
			continue
		}
		claim := pv.Spec.ClaimRef.Namespace + "/" + pv.Spec.ClaimRef.Name
		for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
			for _, e := range term.MatchExpressions {
				if e.Key == corev1.LabelHostname && e.Operator == corev1.NodeSelectorOpIn {
					for _, node := range e.Values {
						if _, seen := out[node]; !seen {
							out[node] = claim
						}
					}
				}
			}
		}
	}
	return out
}

// readWriteOnceClaims indexes the PVCs whose access mode ties them to one
// node, so a node hosting such a pod is never chosen for removal.
func (r *Reconciler) readWriteOnceClaims(ctx context.Context) (map[string]bool, error) {
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, pvcs); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, pvc := range pvcs.Items {
		for _, mode := range pvc.Spec.AccessModes {
			if mode == corev1.ReadWriteOnce || mode == corev1.ReadWriteOncePod {
				out[pvc.Namespace+"/"+pvc.Name] = true
			}
		}
	}
	return out, nil
}

// findPlatform returns the AdharPlatform this cluster is, or nil when the
// platform has not been created yet.
func (r *Reconciler) findPlatform(ctx context.Context) (*v1alpha1.AdharPlatform, error) {
	list := &v1alpha1.AdharPlatformList{}
	if err := r.List(ctx, list, client.InNamespace(r.Namespace)); err != nil {
		// The controller is registered before the platform CRDs are installed
		// at bootstrap; an unknown kind means "not yet", not a failure.
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	for i := range list.Items {
		if r.PlatformName == "" || list.Items[i].Name == r.PlatformName {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

// patchStatus applies a mutation to status.autoscaling with a merge patch, so
// concurrent status writers (the platform reconciler owns other subfields) do
// not overwrite each other.
func (r *Reconciler) patchStatus(ctx context.Context, platform *v1alpha1.AdharPlatform, mutate func(*v1alpha1.AutoscalingStatus)) error {
	base := platform.DeepCopy()
	if platform.Status.Autoscaling == nil {
		platform.Status.Autoscaling = &v1alpha1.AutoscalingStatus{}
	}
	mutate(platform.Status.Autoscaling)
	return r.Status().Patch(ctx, platform, client.MergeFrom(base))
}

func (r *Reconciler) event(platform *v1alpha1.AdharPlatform, eventType, reason, message string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Event(platform, eventType, reason, message)
}

// providerScaler is the real implementation: it drives the cloud provider the
// cluster was created with.
type providerScaler struct{ r *Reconciler }

func (p *providerScaler) ScaleUp(ctx context.Context, spec *clusterSpec, nodeGroup string, desired int32) error {
	if spec == nil {
		return errNoClusterSpec
	}
	if nodeGroup == "" {
		nodeGroup = spec.NodeGroup
	}
	return p.r.scaleUp(ctx, spec, nodeGroup, desired)
}

func (p *providerScaler) ScaleDown(ctx context.Context, spec *clusterSpec, nodeName string) error {
	if spec == nil {
		return errNoClusterSpec
	}
	return p.r.scaleDown(ctx, spec, nodeName)
}

// volcanoSchedulingGV is the API Volcano's PodGroups and Queues are served at.
var volcanoSchedulingGV = schema.GroupVersion{Group: "scheduling.volcano.sh", Version: "v1beta1"}

// volcanoDiscoveryTimeout bounds the one discovery request a tick makes, so an
// API server that does not answer costs a tick its gangs and nothing else.
const volcanoDiscoveryTimeout = 10 * time.Second

// volcanoGangs reads every PodGroup, and the Queues when one of them is
// waiting, for the gang rules in Decide (design 0025 §4.7).
//
// A cluster without Volcano returns nothing and decides exactly as before: the
// discovery check comes first, so the tick never LISTs a kind the API server
// does not serve. Everything here is advisory: a PodGroup or Queue that cannot
// be read costs this tick its gangs, never the scale decision for everything
// else — the same rule the event bus follows.
func (r *Reconciler) volcanoGangs(ctx context.Context) ([]Gang, map[string]GangQueue) {
	if !r.volcanoServed(ctx) {
		return nil, nil
	}
	logger := log.FromContext(ctx)
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	pgs := &unstructured.UnstructuredList{}
	pgs.SetGroupVersionKind(volcanoSchedulingGV.WithKind("PodGroupList"))
	if err := reader.List(ctx, pgs); err != nil {
		logVolcanoReadError(logger, "PodGroups", err)
		return nil, nil
	}
	var gangs []Gang
	waiting := false
	for i := range pgs.Items {
		g := gangFromPodGroup(&pgs.Items[i])
		gangs = append(gangs, g)
		if g.Unschedulable && (g.Phase == gangPhasePending || g.Phase == gangPhaseInqueue) {
			waiting = true
		}
	}
	if !waiting {
		// Nothing can ask for a node; the Queues are not worth a request.
		return gangs, nil
	}
	qs := &unstructured.UnstructuredList{}
	qs.SetGroupVersionKind(volcanoSchedulingGV.WithKind("QueueList"))
	if err := reader.List(ctx, qs); err != nil {
		// Without the Queues no gang can show its queue has room, and
		// gangWantsNodes treats an unread queue as full.
		logVolcanoReadError(logger, "Queues", err)
		return gangs, nil
	}
	queues := make(map[string]GangQueue, len(qs.Items))
	for i := range qs.Items {
		q := queueFromUnstructured(&qs.Items[i])
		queues[q.Name] = q
	}
	return gangs, queues
}

// logVolcanoReadError reports a failed Volcano read. A kind that went away
// between discovery and the LIST is Volcano being removed, not a fault.
func logVolcanoReadError(logger logr.Logger, what string, err error) {
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		logger.V(1).Info("Volcano is not served; no gang demand this tick", "kind", what)
		return
	}
	logger.Info("reading Volcano gang demand failed; deciding without it this tick", "kind", what, "error", err.Error())
}

// volcanoServed asks discovery for scheduling.volcano.sh/v1beta1 and both kinds
// the gang rules read. One small GET per tick: the full aggregated discovery a
// RESTMapper miss triggers is the expensive request on a control plane carrying
// hundreds of CRDs, and on a cluster without Volcano every tick would miss.
func (r *Reconciler) volcanoServed(ctx context.Context) bool {
	if r.VolcanoServed != nil {
		return r.VolcanoServed(ctx)
	}
	if r.RESTConfig == nil {
		return false
	}
	r.mu.Lock()
	dc := r.volcanoDiscovery
	if dc == nil {
		cfg := rest.CopyConfig(r.RESTConfig)
		cfg.Timeout = volcanoDiscoveryTimeout
		c, err := discovery.NewDiscoveryClientForConfig(cfg)
		if err != nil {
			r.mu.Unlock()
			log.FromContext(ctx).V(1).Info("building a discovery client for Volcano", "error", err.Error())
			return false
		}
		r.volcanoDiscovery, dc = c, c
	}
	r.mu.Unlock()
	resources, err := dc.ServerResourcesForGroupVersion(volcanoSchedulingGV.String())
	if err != nil {
		return false
	}
	return servesPodGroupsAndQueues(resources)
}

// servesPodGroupsAndQueues reports whether a discovery listing carries both.
func servesPodGroupsAndQueues(list *metav1.APIResourceList) bool {
	if list == nil {
		return false
	}
	var podGroups, queues bool
	for _, res := range list.APIResources {
		switch res.Name {
		case "podgroups":
			podGroups = true
		case "queues":
			queues = true
		}
	}
	return podGroups && queues
}

// gangFromPodGroup reads the fields Gang carries from a PodGroup.
func gangFromPodGroup(u *unstructured.Unstructured) Gang {
	g := Gang{
		Namespace: u.GetNamespace(),
		Name:      u.GetName(),
		Labels:    u.GetLabels(),
	}
	g.Phase, _, _ = unstructured.NestedString(u.Object, "status", "phase")
	g.Queue, _, _ = unstructured.NestedString(u.Object, "spec", "queue")
	if v, ok, _ := unstructured.NestedInt64(u.Object, "spec", "minMember"); ok {
		g.MinMember = int32(v)
	}
	if v, ok, _ := unstructured.NestedInt64(u.Object, "status", "running"); ok {
		g.Running = int32(v)
	}
	g.MinResources = resourceListAt(u.Object, "spec", "minResources")
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]interface{})
		if ok && m["type"] == "Unschedulable" && m["status"] == string(corev1.ConditionTrue) {
			g.Unschedulable = true
			g.Message, _ = m["message"].(string)
		}
	}
	for _, o := range u.GetOwnerReferences() {
		if isVolcanoJobRef(o) {
			g.OwnedByVolcanoJob = true
		}
	}
	return g
}

// queueFromUnstructured reads the fields GangQueue carries from a Queue.
func queueFromUnstructured(u *unstructured.Unstructured) GangQueue {
	q := GangQueue{
		Name:       u.GetName(),
		Capability: resourceListAt(u.Object, "spec", "capability"),
		Allocated:  resourceListAt(u.Object, "status", "allocated"),
	}
	q.Parent, _, _ = unstructured.NestedString(u.Object, "spec", "parent")
	return q
}

// resourceListAt parses a map of quantities. A value that does not parse is
// left out; for a capability that reads as unbounded, which the scheduler's own
// admission (and every other queue in the walk) still bounds.
func resourceListAt(obj map[string]interface{}, fields ...string) corev1.ResourceList {
	raw, ok, _ := unstructured.NestedMap(obj, fields...)
	if !ok {
		return nil
	}
	out := corev1.ResourceList{}
	for k, v := range raw {
		q, err := resource.ParseQuantity(fmt.Sprint(v))
		if err != nil {
			continue
		}
		out[corev1.ResourceName(k)] = q
	}
	return out
}
