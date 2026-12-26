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

package adharplatform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"code.gitea.io/sdk/gitea"
	argocdapp "github.com/cnoe-io/argocd-api/api/argo/application"
	argov1alpha1 "github.com/cnoe-io/argocd-api/api/argo/application/v1alpha1"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubeevents "k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/yaml"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/domain"
	"adhar-io/adhar/platform/events"
	"adhar-io/adhar/platform/knowledge"
	"adhar-io/adhar/platform/utils"
	"adhar-io/adhar/platform/utils/files"
	"encoding/base64"
	"regexp"
	"unicode/utf8"
)

const (
	defaultArgoCDProjectName string = "default"
	defaultRequeueTime              = time.Second * 15
	errRequeueTime                  = time.Second * 5

	argoCDApplicationAnnotationKeyRefresh         = "argocd.argoproj.io/refresh"
	argoCDApplicationAnnotationValueRefreshNormal = "normal"
	argoCDApplicationSetAnnotationKeyRefresh      = "argocd.argoproj.io/application-set-refresh"
	argoCDApplicationSetAnnotationKeyRefreshTrue  = "true"
)

type ArgocdSession struct {
	Token string `json:"token"`
}

// AdharPlatformReconciler reconciles a AdharPlatform object
type AdharPlatformReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	CancelFunc     context.CancelFunc
	ExitOnSync     bool
	shouldShutdown bool
	// AppsConvergeTimeout is how long an ExitOnSync run keeps driving the
	// platform Applications toward Synced + Healthy after the foundation is
	// ready before it exits anyway (0: exit as soon as the foundation is ready).
	AppsConvergeTimeout time.Duration
	convergeStart       time.Time
	// gateReadySince is when the ready gate was last seen open without
	// interruption; zero while it is closed. See driveConvergence.
	gateReadySince time.Time
	// reserveWaitStart is when the foundation install first waited for the
	// managed control-plane node to be identified; see controlPlaneReserveWait.
	reserveWaitStart time.Time
	Config           v1alpha1.BuildCustomizationSpec
	TempDir          string
	StackDir         string // Path to the platform/stack directory on the host filesystem
	RepoMap          *utils.RepoMap
	// PlatformImage is the adhar image catalogue workflow steps run
	// (`{{ .PlatformImage }}`, platform_image.go); "" falls back to
	// ADHAR_PLATFORM_IMAGE, then the deployed manager's image.
	PlatformImage string

	// platformConfigApplied is the digest of the PlatformConfig last applied
	// (platform_config.go), so an unchanged one is not re-sent every pass.
	platformConfigApplied string

	// KnowledgeBundle overrides the bundle reconcileKnowledgeBundle publishes;
	// nil (the normal case) publishes this binary's own, knowledge.Current().
	KnowledgeBundle *knowledge.Bundle

	// Events publishes platform lifecycle events onto the bus. Nil is a
	// working configuration and the normal one locally: publishing is advisory
	// and every call site tolerates its absence.
	Events *events.Publisher

	// Recorder writes Kubernetes Events on the AdharPlatform for the repairs
	// the controller makes on its own, so `kubectl describe adharplatform`
	// says what was done and why. Nil is a working configuration.
	Recorder kubeevents.EventRecorder
	// gatewayRoutesScannedAt is when reconcileCiliumGatewayControllers last
	// listed the HTTPRoutes; see gatewayRouteScanInterval.
	gatewayRoutesScannedAt time.Time

	// lastFailureReason/lastFailureMessage describe the most recent reconcile
	// failure; they are surfaced on the aggregate Ready condition and cleared
	// at the start of each pass.
	lastFailureReason  string
	lastFailureMessage string
}

// recordFailure captures a reconcile failure so postProcessReconcile can
// surface it on the Ready condition.
func (r *AdharPlatformReconciler) recordFailure(reason string, err error) {
	r.lastFailureReason = reason
	r.lastFailureMessage = err.Error()
}

type subReconciler func(ctx context.Context, req ctrl.Request, resource *v1alpha1.AdharPlatform) (ctrl.Result, error)

// +kubebuilder:rbac:groups=platform.adhar.io,resources=adharplatforms,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.adhar.io,resources=adharplatforms/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.adhar.io,resources=adharplatforms/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the AdharPlatform object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.4/pkg/reconcile
func (r *AdharPlatformReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling AdharPlatform", "resource", req.NamespacedName)

	var localBuild v1alpha1.AdharPlatform
	if err := r.Get(ctx, req.NamespacedName, &localBuild); err != nil {
		logger.Error(err, "unable to fetch Resource")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.lastFailureReason, r.lastFailureMessage = "", ""
	defer r.postProcessReconcile(ctx, req, &localBuild)

	// Adopt the platform's own build customization when this process was started
	// without one. The CLI passes it as flags; the IN-CLUSTER manager is started
	// with just ["controller","--leader-elect=true"] and therefore had an empty
	// host, so every manifest that builds a URL from it rendered nonsense — the
	// Argo CD SSO proxy got "https://keycloak./realms/adhar" and crash-looped on
	// DNS, REPLACING a working proxy the CLI had rendered correctly. The CR is the
	// right source: it records the host the cluster was created with, and those
	// fields cannot change afterwards.
	if r.Config.Host == "" && localBuild.Spec.BuildCustomization.Host != "" {
		r.Config = localBuild.Spec.BuildCustomization
		r.Config.Normalize()
		logger.V(1).Info("adopted build customization from the AdharPlatform resource",
			"host", r.Config.Host, "protocol", r.Config.Protocol, "port", r.Config.Port)
	}

	// If we already decided to shutdown, don't process any more reconciliations
	if r.shouldShutdown {
		logger.Info("Shutdown already initiated, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	_, err := r.ReconcilePlatformNamespace(ctx, req, &localBuild)
	if err != nil {
		return ctrl.Result{}, err
	}

	// On Civo's managed k3s the control plane shares a node with the platform
	// unless that node is reserved. This used to run once, inside the Cilium
	// step — and at that moment Civo's cloud-controller had not yet given the
	// node its public address, so nothing was found and the k3s server spent
	// the whole bring-up under platform pods (2026-10-17). It is idempotent and
	// cheap, so it runs every pass until the node is known. A no-op elsewhere.
	pending, err := r.reserveManagedControlPlaneNode(ctx)
	if err != nil {
		log.FromContext(ctx).Info("Could not reserve the managed control-plane node yet", "error", err)
	}
	if pending {
		// Hold EVERY install until the node is reserved: a NoSchedule taint
		// does not move pods that already landed, so reserving late is the
		// same as not reserving (see managed_control_plane.go).
		if r.reserveWaitStart.IsZero() {
			r.reserveWaitStart = time.Now()
		}
		if waited := time.Since(r.reserveWaitStart); waited < controlPlaneReserveWait {
			log.FromContext(ctx).Info("◌ Waiting for the cluster's nodes to register before installing anything onto it",
				"waited", waited.Round(time.Second), "limit", controlPlaneReserveWait)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		log.FromContext(ctx).Info("No node registered in time to tell whether the k3s server shares one; installing without reserving it",
			"waited", controlPlaneReserveWait)
	}
	// Managed clouds with a tight volume quota get node-local storage as the
	// default before the first claim (Gitea's) is made; see managed_storage.go.
	if err := r.reconcileManagedNodeLocalStorage(ctx, &localBuild); err != nil {
		log.FromContext(ctx).Info("Could not make node-local storage the default yet", "error", err)
	}
	// Envoy serves Cilium's synced COPY of the edge certificate, which the sync
	// never refreshes in the platform namespace; see gateway_secret_sync.go.
	if err := r.reconcileGatewaySecretSync(ctx); err != nil {
		log.FromContext(ctx).Info("Could not refresh Cilium's synced Gateway secrets", "error", err)
	}
	// A host-network edge's DNS target follows the recorded node addresses,
	// which change after the Gateway step has finished; see gateway_hostnetwork.go.
	if err := r.reconcileGatewayEdgeDNS(ctx); err != nil {
		log.FromContext(ctx).Info("Could not update the platform edge's DNS target", "error", err)
	}
	// An API-server restart can leave the cilium-operator running without its
	// Gateway API controllers, so new routes are never programmed; see gateway.go.
	if err := r.reconcileCiliumGatewayControllers(ctx, &localBuild); err != nil {
		log.FromContext(ctx).Info("Could not check that Cilium answers the platform Gateway's routes", "error", err)
	}
	// A package that names the block class must find it on every cluster,
	// including those whose cloud integration creates none (Kind, Civo,
	// managed, provided); see reconcileBlockStorageClass.
	if err := r.reconcileBlockStorageClass(ctx, &localBuild); err != nil {
		log.FromContext(ctx).Info("Could not publish the block StorageClass yet", "error", err)
	}
	// CI workspaces need a volume that follows the pod; see globals.CIStorageClass.
	if err := r.reconcileCIStorageClass(ctx); err != nil {
		log.FromContext(ctx).Info("Could not publish the CI StorageClass yet", "error", err)
	}
	// This release's docs and CLI reference for the AI knowledge base; see
	// knowledge.go. Replaces the Gitea mirror of the adhar repository.
	if err := r.reconcileKnowledgeBundle(ctx); err != nil {
		log.FromContext(ctx).Info("Could not publish the platform knowledge bundle yet", "error", err)
	}

	// Click-free SSO for the Argo CD UI, once the platform can supply the
	// identity it needs. Placed HERE, above the "already deployed" shortcut that
	// returns straight into convergence: below it this never ran once the
	// platform was up, and inside ReconcileArgo it ran only while the foundation
	// was still installing — both far too early for the Keycloak client secret
	// and the shared session cookie to exist. Conditional and non-fatal: until
	// those secrets are published the route keeps Argo CD's own login page.
	if err := r.reconcileArgoCDSSOProxy(ctx, &localBuild); err != nil {
		logger.V(1).Info("Argo CD SSO proxy not ready yet; its own login page stays in place", "reason", err)
	}

	// If ExitOnSync is enabled, check if platform is already deployed. The
	// Crossplane control plane must be fully applied too — shutting down before
	// that leaves XRDs/Compositions unapplied forever in local mode, since no
	// controller remains to retry.
	if r.ExitOnSync && localBuild.Status.Crossplane.ControlPlaneApplied && r.isPlatformAlreadyDeployed(ctx) {
		// Foundation done: keep driving the platform Applications until they
		// converge (or the timeout passes) before shutting down.
		return r.driveConvergence(ctx, &localBuild)
	}

	// Install FOUNDATION packages only (Gateway API CRDs -> Cilium -> Gateway ->
	// [CNPG] -> ArgoCD -> Gitea) — everything the GitOps phase depends on.
	// Crossplane is deliberately NOT installed here: it is reconciled AFTER the
	// ApplicationSet (below). Crossplane's control-plane convergence is slow and
	// retry-prone (XRDs/Compositions apply only once its own CRDs register), so
	// gating the appset apply behind it was the fragility that left ArgoCD empty:
	// a Crossplane error returned early from this block, and an interrupted or
	// slow run never reached applyPlatformStack. The appset needs only ArgoCD +
	// Gitea, so we apply it first and let Crossplane converge in the background.
	if !localBuild.Status.ArgoCD.Available || !localBuild.Status.Gateway.Available ||
		!localBuild.Status.Gitea.Available {
		logger.Info("Installing foundation packages")
		err = r.installCorePackagesSync(ctx, req, &localBuild)
		if err != nil {
			logger.Error(err, "failed installing foundation packages")
			r.recordFailure("CorePackageInstallFailed", err)
			return ctrl.Result{RequeueAfter: errRequeueTime}, nil
		}
	}

	// Best effort: a failed retry must not hold the rest of the reconcile.
	if localBuild.Status.Gitea.Available {
		if _, err := r.retryGiteaTokenJob(ctx, &localBuild); err != nil {
			logger.Error(err, "retrying the Gitea admin token Job")
		}
	}

	// The clustermesh-apiserver is opt-in and is typically switched on long
	// after the foundation is installed — the block above only runs while
	// ArgoCD/Gateway/Gitea are still missing, so reconciling it there would
	// mean a platform can never join a mesh without being rebuilt.
	if err := r.reconcileClusterMeshAPIServer(ctx, &localBuild); err != nil {
		logger.Error(err, "failed reconciling clustermesh-apiserver")
		r.recordFailure("ClusterMeshAPIServerFailed", err)
		return ctrl.Result{RequeueAfter: errRequeueTime}, nil
	}

	// Hubble's certificates are issued for this cluster's name and renewed
	// before they expire. Like the clustermesh-apiserver above it must run on
	// every pass, not only while the foundation is being installed: a running
	// platform is exactly where a certificate expires. Observability only, so
	// a failure is logged and retried, never allowed to block the platform.
	if err := r.reconcileHubbleTLS(ctx, &localBuild); err != nil {
		logger.Info("Could not reconcile Hubble TLS certificates; will retry", "error", err.Error())
	}

	// Apply the platform stack (GitOps repo seeding + ArgoCD auth + the
	// ApplicationSet) on EVERY reconcile that has a local stack directory — i.e.
	// the CLI bootstrap. This is deliberate: repo seeding is self-guarded inside
	// (RepositoriesCreated) so it stays a one-time operation, but the ArgoCD auth
	// and ApplicationSet apply are idempotent server-side applies that must run
	// unconditionally. Gating the appset apply on "repos already exist" was the
	// original design flaw — a re-run of `adhar up` (or any reconcile after the
	// ApplicationSet was removed) would find the repos present and skip the apply
	// entirely, leaving ArgoCD empty. Re-applying every pass makes an empty
	// ArgoCD self-correcting. The adhar-controlplane manager runs with an empty StackDir
	// and only maintains an already-seeded platform, so it skips this block.
	// Start the Crossplane core Deployment now, before the repo seeding below,
	// so its image pull and startup overlap the seeding instead of following
	// it. Best effort: ReconcileCrossplane re-applies the same manifest later
	// and is the call that decides success.
	if !localBuild.Status.Crossplane.Available {
		if cpErr := r.InstallCrossplaneCore(ctx, &localBuild); cpErr != nil {
			logger.Info("Early Crossplane core install failed; it is retried after the stack", "error", cpErr)
		}
	}

	if r.StackDir != "" {
		logger.Info("Ensuring platform stack (repos + ArgoCD auth + ApplicationSet)")
		err = r.applyPlatformStack(ctx, req, &localBuild)
		if err != nil {
			logger.Error(err, "failed applying platform stack")
			r.recordFailure("PlatformStackApplyFailed", err)
			return ctrl.Result{RequeueAfter: errRequeueTime}, nil
		}
	}

	// Now reconcile Crossplane (core install + control-plane configuration). This
	// runs AFTER the ApplicationSet so app deployment never waits on it and a
	// Crossplane failure can never prevent the appset from being applied.
	if !localBuild.Status.Crossplane.Available || !localBuild.Status.Crossplane.ControlPlaneApplied {
		logger.Info("Reconciling Crossplane control plane")
		if _, cpErr := r.ReconcileCrossplane(ctx, req, &localBuild); cpErr != nil {
			logger.Error(cpErr, "failed reconciling Crossplane")
			r.recordFailure("CrossplaneReconcileFailed", cpErr)
			return ctrl.Result{RequeueAfter: errRequeueTime}, nil
		}
	}

	// Keep requeuing until the Crossplane control plane is fully applied. The
	// kubernetes/helm ClusterProviderConfigs only apply once their provider CRDs
	// register (a minute or two after the Provider packages install), and
	// ReconcileCrossplane returns no requeue on that transient failure — so
	// without this the control plane never converges in watch mode (the common
	// default), where the ExitOnSync requeue loop below is skipped.
	if !localBuild.Status.Crossplane.ControlPlaneApplied {
		logger.Info("Waiting for Crossplane control plane to finish applying; will retry")
		return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
	}

	// The platform's own PlatformConfig (Adhar Resources → Tenancy). Its kind
	// is defined by the control plane just applied; never holds the reconcile.
	if pcErr := r.reconcilePlatformConfig(ctx, &localBuild); pcErr != nil {
		logger.Info("PlatformConfig not published yet (will retry)", "error", pcErr.Error())
	}

	// If ExitOnSync is enabled, check if we should shut down
	// Core services are up, repos are created, ApplicationSet is applied - we're done
	if r.ExitOnSync {
		ready, checkErr := r.shouldShutDown(ctx, &localBuild)
		if checkErr != nil {
			logger.Error(checkErr, "Failed to evaluate platform readiness - will requeue")
			return ctrl.Result{RequeueAfter: errRequeueTime}, nil
		}
		if ready {
			return r.driveConvergence(ctx, &localBuild)
		}

		logger.Info("◌ Platform is still converging, will check again shortly...")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Watch mode (the adhar-controlplane manager, or `adhar up --no-exit`): keep
	// nudging Applications that ArgoCD left on a comparison error — after a
	// stack push, a Gitea restart or a DNS blip they would otherwise wait for
	// the periodic resync.
	if report, nErr := r.nudgeApplications(ctx); nErr == nil {
		r.publishConvergence(ctx, &localBuild, report)
	}

	if r.Config.StaticPassword {
		logger.V(1).Info("static password is enabled")

		argocdInitialAdminPassword, err := r.extractArgocdInitialAdminSecret(ctx)
		if err != nil {
			// Logged, not swallowed: a permanent failure here (RBAC, a renamed
			// Secret) means --static-password silently never applies, and the
			// reconciler would otherwise loop forever with nothing in the logs
			// and nothing on status to explain it.
			logger.Error(err, "reading the argocd initial admin secret; retrying",
				"requeueAfter", defaultRequeueTime)
			return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
		}

		logger.V(1).Info("Initial argocd admin secret found ...")

		if argocdInitialAdminPassword != "" && argocdInitialAdminPassword != utils.StaticPassword {
			err = r.updateArgocdPassword(ctx, argocdInitialAdminPassword)
			if err != nil {
				return ctrl.Result{}, err
			} else {
				logger.V(1).Info("Argocd admin password change succeeded !")
			}
		}

		giteaAdminPassword, err := r.extractGiteaAdminSecret(ctx)
		if err != nil {
			logger.Error(err, "reading the gitea admin secret; retrying",
				"requeueAfter", defaultRequeueTime)
			return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
		}
		logger.V(1).Info("Gitea admin secret found ...")
		if giteaAdminPassword != "" && giteaAdminPassword != utils.StaticPassword {
			err = r.updateGiteaPassword(ctx, giteaAdminPassword)
			if err != nil {
				return ctrl.Result{}, err
			} else {
				logger.V(1).Info("Gitea admin password change succeeded !")
			}
		}
	}

	logger.V(1).Info("done installing core packages. GitOps ApplicationSet will handle platform applications")

	return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
}

func (r *AdharPlatformReconciler) installCorePackagesSync(ctx context.Context, req ctrl.Request, resource *v1alpha1.AdharPlatform) error {
	logger := log.FromContext(ctx)

	// Install the foundation in deterministic order:
	//   Gateway API CRDs -> Cilium (CNI + Gateway data path) -> Gateway -> ArgoCD -> Gitea
	// (Crossplane is reconciled separately, after the ApplicationSet.)
	// The Gateway API CRDs must exist before Cilium starts with Gateway API
	// enabled; the platform Gateway is created after Cilium is up so Cilium can
	// program it and generate the NodePort Service that Kind maps host ports to.
	type namedInstaller struct {
		name    string
		install subReconciler
	}
	installers := []namedInstaller{
		{v1alpha1.GatewayAPICRDsPackageName, r.ReconcileGatewayAPICRDs},
		{v1alpha1.CiliumPackageName, r.ReconcileCilium},
		{v1alpha1.GatewayPackageName, r.ReconcileGateway},
	}
	// HA mode: the CNPG operator joins the foundation so Gitea's database can
	// run as a replicated CNPG cluster (roadmap P1.2b). It must be ready
	// before Gitea starts, hence its slot ahead of ArgoCD/Gitea.
	if resource.Spec.BuildCustomization.EnableHAMode {
		installers = append(installers, namedInstaller{v1alpha1.CNPGPackageName, r.ReconcileCNPG})
	}
	installers = append(installers,
		namedInstaller{v1alpha1.ArgoCDPackageName, r.ReconcileArgo},
		namedInstaller{v1alpha1.GiteaPackageName, r.ReconcileGitea},
	)
	// NOTE: Crossplane is intentionally NOT in this foundation list. It is
	// reconciled separately by Reconcile AFTER the ApplicationSet is applied, so
	// its slow/retry-prone control-plane convergence can never block (or, on an
	// interrupted run, prevent) GitOps app deployment.
	logger.Info("installing foundation packages: Gateway API CRDs -> Cilium -> Gateway -> [CNPG (HA)] -> ArgoCD -> Gitea")

	for _, inst := range installers {
		logger.Info("installing core package", "name", inst.name)
		_, err := inst.install(ctx, req, resource)
		if err != nil {
			logger.Info("failed installing", "name", inst.name, "error", err)
			return fmt.Errorf("failed installing %s: %w", inst.name, err)
		}
		logger.Info("successfully installed", "name", inst.name)
		// Persist status incrementally so `adhar up`'s stage tracker advances in
		// real time as each foundation component reports Available. Without this,
		// the sub-reconcilers set Status.*.Available only in memory and it is
		// persisted once at the very end — so the poller sees Gateway.Available
		// only AFTER the slow Gitea readiness wait, making "Cilium & Gateway"
		// wrongly absorb the ArgoCD+Gitea time (and ArgoCD/Gitea show 0s).
		// Non-fatal: the end-of-reconcile update still persists the final state.
		if updErr := r.Status().Update(ctx, resource); updErr != nil {
			logger.V(1).Info("could not persist incremental foundation status; will persist at end of reconcile", "after", inst.name, "error", updErr)
		}
	}

	return nil
}

// ApplyPlatformStack re-seeds the GitOps repositories from StackDir (force
// push), re-applies ArgoCD repo auth and the platform ApplicationSet, and
// requests a refresh — the `adhar upgrade` stack push path. Requires a
// running Gitea and a non-empty StackDir.
func (r *AdharPlatformReconciler) ApplyPlatformStack(ctx context.Context, resource *v1alpha1.AdharPlatform) error {
	// Upgrades must re-push even though the repos already exist: clear the
	// bootstrap short-circuit on the in-memory object so
	// setupGitOpsRepositories repopulates (repo creation is 409-tolerant,
	// population is a force push). Without this the upgrade silently pushed
	// nothing on an already-bootstrapped platform (observed live).
	resource.Status.Gitea.RepositoriesCreated = false
	return r.applyPlatformStack(ctx, ctrl.Request{}, resource)
}

func (r *AdharPlatformReconciler) applyPlatformStack(ctx context.Context, req ctrl.Request, resource *v1alpha1.AdharPlatform) error {
	logger := log.FromContext(ctx)

	// Seeding reads the stack from the local filesystem, which only the CLI
	// bootstrap has (the adhar-controlplane manager runs without a stack directory and
	// only ever reconciles an already-seeded platform).
	if r.StackDir == "" {
		return fmt.Errorf("platform stack is not seeded and no stack directory is configured: GitOps repository seeding requires the CLI bootstrap (adhar up)")
	}

	// CRITICAL: Setup GitOps repositories SYNCHRONOUSLY - must succeed before ApplicationSets
	logger.Info("Setting up GitOps repositories (this may take a few minutes)...")
	if err := r.setupGitOpsRepositories(ctx, resource); err != nil {
		logger.Error(err, "Failed to setup GitOps repositories - this is REQUIRED for GitOps workflow")
		return fmt.Errorf("GitOps repositories setup failed: %w", err)
	}
	logger.Info("● GitOps repositories setup completed successfully")

	// Repos are seeded — record it so the expensive seeding (clone + force-push)
	// becomes a one-time operation. RepositoriesCreated now means exactly that:
	// "the GitOps repos are seeded". It deliberately does NOT gate the ArgoCD
	// auth / ApplicationSet apply below, which re-run every reconcile so ArgoCD
	// can never be left empty just because the repos already exist.
	if !resource.Status.Gitea.RepositoriesCreated {
		resource.Status.Gitea.RepositoriesCreated = true
		if err := r.Status().Update(ctx, resource); err != nil {
			logger.Error(err, "Failed to persist RepositoriesCreated after seeding")
			// Non-fatal: seeding is idempotent, a re-run will retry.
		}
	}

	logger.Info("Applying ArgoCD repository authentication and service for Gitea access")
	if err := r.applyArgoCDRepoAuth(ctx, resource); err != nil {
		logger.Error(err, "Failed to configure ArgoCD repository authentication")
		return err
	}
	logger.Info("● ArgoCD repository authentication applied successfully")

	// Only apply the platform stack ApplicationSet after GitOps is ready.
	// The file is provider-selected: Kind gets the curated local core, cloud
	// and on-prem providers get the full production enablement.
	appSetFile := appSetFileForProvider(resource.Spec.Provider)
	logger.Info("Applying platform stack ApplicationSet", "file", appSetFile)
	appSetPath := filepath.Join(r.StackDir, appSetFile)
	appSetBytes, err := os.ReadFile(appSetPath)
	if err != nil {
		logger.Error(err, "Failed to read platform stack ApplicationSet", "path", appSetPath)
		return fmt.Errorf("reading platform stack ApplicationSet %s: %w", appSetPath, err)
	}
	// The same configuration-decided flags the packages repo copy carries, so
	// the first ApplicationSet does not deploy adhar-models on a platform
	// configured without models while Argo CD has yet to sync the repo copy.
	appSetBytes = withAppSetToggles(appSetBytes, r.PlatformAppSetToggles(ctx))

	// Created here only when it does not exist yet, so Argo CD has something
	// to deploy before it has synced adhar-platform-applicationset. Once it
	// exists, the packages repo is its source: re-applying the local file on
	// every pass force-set each `enabled` flag back to the CLI's checkout,
	// re-creating packages the Marketplace had disabled until Argo CD's next
	// self-heal removed them again.
	exists, err := r.platformAppSetExists(ctx, appSetBytes)
	if err != nil {
		return err
	}
	if !exists {
		if err := r.applyManifestNoOwner(ctx, appSetBytes, resource, "Platform stack ApplicationSet"); err != nil {
			logger.Error(err, "Failed to apply platform stack ApplicationSet")
			return err
		}
		logger.Info("● Successfully applied platform stack ApplicationSet")
	} else {
		logger.Info("● Platform stack ApplicationSet exists; Argo CD keeps it equal to the packages repo")
	}

	// The Application that keeps the live ApplicationSet equal to the copy in
	// the packages repo, which is what the Marketplace commits to.
	sourcePath := filepath.Join(r.StackDir, "adhar-appset-source.yaml")
	if sourceBytes, err := os.ReadFile(sourcePath); err == nil {
		if err := r.applyManifestNoOwner(ctx, sourceBytes, resource, "Platform ApplicationSet source"); err != nil {
			logger.Error(err, "Failed to apply the platform ApplicationSet source Application")
			return err
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("reading platform ApplicationSet source %s: %w", sourcePath, err)
	}

	// The workload-cluster ApplicationSet (thin agent profile, roadmap P2.2)
	// generates nothing until Cluster registrations appear (P2.1),
	// so applying it unconditionally is harmless on single-cluster platforms.
	workloadAppSetPath := filepath.Join(r.StackDir, "adhar-appset-workload.yaml")
	if workloadBytes, err := os.ReadFile(workloadAppSetPath); err == nil {
		if err := r.applyManifestNoOwner(ctx, workloadBytes, resource, "Workload cluster ApplicationSet"); err != nil {
			logger.Error(err, "Failed to apply workload cluster ApplicationSet")
			return err
		}
		logger.Info("● Successfully applied workload cluster ApplicationSet")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("reading workload cluster ApplicationSet %s: %w", workloadAppSetPath, err)
	}

	// The service adopter — without it, an application created from a template
	// never reaches the control plane.
	//
	// A template's skeleton carries `.adhar/app.yaml`, an `Application`
	// (platform.adhar.io) that Crossplane expands into the per-environment
	// ArgoCD Applications. Nothing turns that FILE into an XR on its own:
	// `adhar-services-appset.yaml` is the bridge, a Gitea SCM generator that
	// finds every org repo carrying the descriptor and syncs its `.adhar/`
	// directory. It was written and never applied, so the whole path was inert
	// — live on 2026-10-11 a cluster with 2 organisations, 3 teams, 1 project
	// and 1 repository had ZERO Application XRs, and apps scaffolded from
	// templates existed only as hand-wired ArgoCD Applications.
	//
	// Applied unconditionally for the same reason as the workload set above: the
	// generator's `pathsExist` filter means it emits nothing until a repo opts
	// in, so it costs nothing on a platform whose repos carry no descriptor.
	servicesAppSetPath := filepath.Join(r.StackDir, "adhar-services-appset.yaml")
	if servicesBytes, err := os.ReadFile(servicesAppSetPath); err == nil {
		if err := r.applyManifestNoOwner(ctx, servicesBytes, resource, "Service adopter ApplicationSet"); err != nil {
			logger.Error(err, "Failed to apply service adopter ApplicationSet")
			return err
		}
		logger.Info("● Successfully applied service adopter ApplicationSet")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("reading service adopter ApplicationSet %s: %w", servicesAppSetPath, err)
	}

	// Don't shut down yet - we need to wait for applications to become healthy
	// The next reconciliation will check if everything is ready
	return nil
}

// PlatformAppSetRepoFile is where the profile's ApplicationSet lives in the
// packages repo, so the Marketplace can enable and disable packages with a
// commit (see adhar-appset-source.yaml).
const PlatformAppSetRepoFile = "applicationset.yaml"

// InjectPlatformAppSet copies the profile's ApplicationSet into a staged
// packages tree as PlatformAppSetRepoFile, not rendered, plus the
// SeededEnabledAnnotation merge base. The CLI applies the profile file
// directly only to CREATE a missing ApplicationSet; after that Argo CD keeps
// the live object equal to this copy. Used by seeding AND by `adhar upgrade`'s
// diff, so the two agree on what the packages repo should contain.
func InjectPlatformAppSet(stagedPackagesDir, stackDir string, provider v1alpha1.EnvironmentProvider) error {
	_, err := InjectMergedPlatformAppSet(stagedPackagesDir, stackDir, provider, nil, nil, nil)
	return err
}

// InjectMergedPlatformAppSet is InjectPlatformAppSet with the packages repo's
// current applicationset.yaml (head) merged in, so a push keeps the flags the
// Marketplace changed there (see MergeMarketplaceToggles). It returns the
// packages whose Gitea flag was kept.
func InjectMergedPlatformAppSet(stagedPackagesDir, stackDir string, provider v1alpha1.EnvironmentProvider, head, fallbackBase []byte, toggles map[string]bool) ([]string, error) {
	src := filepath.Join(stackDir, appSetFileForProvider(provider))
	b, err := os.ReadFile(src)
	if err != nil {
		return nil, fmt.Errorf("reading platform ApplicationSet %s: %w", src, err)
	}
	// Elements the configuration decides (AIAppSetToggles: adhar-models
	// follows globalSettings.ai.models.enabled) are set BEFORE the merge, so
	// they count as the local file's intent and enter its seeded-enabled base.
	b = withAppSetToggles(b, toggles)
	merged, kept := MergeMarketplaceToggles(b, head, fallbackBase)
	return kept, os.WriteFile(filepath.Join(stagedPackagesDir, PlatformAppSetRepoFile), merged, 0o644)
}

// marketplaceCommitPrefix is the subject the console's Marketplace gives every
// toggle it commits (apps/console/app/server/appset.ts).
const marketplaceCommitPrefix = "chore(marketplace):"

// giteaPlatformAppSet reads the packages repo's applicationset.yaml at main,
// and the same file at the newest commit that was not a Marketplace toggle
// (the merge base for repos pushed before SeededEnabledAnnotation existed).
// Either is nil when it cannot be read — a fresh repo has neither — and the
// merge then lets the local file win, as seeding always did.
func (r *AdharPlatformReconciler) giteaPlatformAppSet(ctx context.Context, podName string) (head, fallbackBase []byte) {
	repo := "repos/" + globals.GiteaPlatformOrg + "/" + globals.GitOpsRepoPackages
	get := func(path string) []byte {
		cmd := fmt.Sprintf(`curl -sf -u %s "http://localhost:3000/api/v1/%s"`, r.giteaAdminCurlCred(ctx), path)
		c := exec.CommandContext(ctx, "kubectl", "exec", "-n", globals.AdharSystemNamespace, podName, "-c", "gitea", "--", "sh", "-c", cmd)
		var stdout bytes.Buffer
		c.Stdout = &stdout
		if err := c.Run(); err != nil {
			return nil
		}
		return stdout.Bytes()
	}
	head = get(repo + "/raw/" + PlatformAppSetRepoFile + "?ref=main")
	if head == nil {
		return nil, nil
	}
	var commits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(get(repo+"/commits?path="+PlatformAppSetRepoFile+"&limit=50&stat=false&files=false"), &commits); err != nil {
		return head, nil
	}
	for _, c := range commits {
		if !strings.HasPrefix(c.Commit.Message, marketplaceCommitPrefix) {
			return head, get(repo + "/raw/" + PlatformAppSetRepoFile + "?ref=" + c.SHA)
		}
	}
	return head, nil
}

// platformAppSetExists reports whether the ApplicationSet the manifest declares
// is already in the cluster.
func (r *AdharPlatformReconciler) platformAppSetExists(ctx context.Context, manifest []byte) (bool, error) {
	var meta struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(manifest, &meta); err != nil || meta.Metadata.Name == "" {
		return false, fmt.Errorf("reading the platform ApplicationSet's name: %v", err)
	}
	ns := meta.Metadata.Namespace
	if ns == "" {
		ns = globals.AdharSystemNamespace
	}
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: meta.Metadata.Name}, &argov1alpha1.ApplicationSet{})
	switch {
	case err == nil:
		return true, nil
	case k8serrors.IsNotFound(err):
		return false, nil
	default:
		return false, fmt.Errorf("checking for the platform ApplicationSet: %w", err)
	}
}

// appSetFileForProvider selects the platform ApplicationSet for the target
// environment: Kind (and unset, i.e. local) clusters get the curated local
// core — a single node cannot run the full package set (ADR-0004) — while
// cloud and on-prem providers get the full production enablement.
func appSetFileForProvider(provider v1alpha1.EnvironmentProvider) string {
	if provider == v1alpha1.ProviderKind || provider == "" {
		return "adhar-appset-local.yaml"
	}
	return "adhar-appset-production.yaml"
}

// setupGitOpsRepositories creates and populates GitOps repositories in Gitea
func (r *AdharPlatformReconciler) setupGitOpsRepositories(ctx context.Context, resource *v1alpha1.AdharPlatform) error {
	logger := log.FromContext(ctx)

	// Check if repositories are already created to avoid unnecessary API calls
	if resource.Status.Gitea.RepositoriesCreated {
		logger.V(1).Info("GitOps repositories already created, skipping")
		return nil
	}

	logger.Info("◌ Setting up GitOps repositories in Gitea")

	// Wait for Gitea to be ready
	if err := r.waitForGiteaReady(ctx); err != nil {
		return fmt.Errorf("Gitea not ready: %w", err)
	}

	// Create the platform org and its group-mapped teams first: the repos
	// live under the org so Keycloak group membership (via the auth source's
	// --group-team-map) grants repo access without per-user collaborators.
	if err := r.createGiteaOrg(ctx); err != nil {
		return fmt.Errorf("failed to create platform org: %w", err)
	}

	// Create environments repository
	if err := r.createGiteaRepository(ctx, globals.GitOpsRepoEnvironments); err != nil {
		return fmt.Errorf("failed to create environments repository: %w", err)
	}

	// Create packages repository
	if err := r.createGiteaRepository(ctx, globals.GitOpsRepoPackages); err != nil {
		return fmt.Errorf("failed to create packages repository: %w", err)
	}

	// The templates repo is a MIRROR, not a seeded repo. The platform's golden
	// paths live in `adhar/adhar-templates` and are owned upstream, so bootstrap
	// points Gitea at GitHub and lets it track: the Console's Create New page and
	// `adhar apps templates` then read the current collection without this
	// repository having to carry or re-publish a copy.
	//
	// Bootstrap once created an `adhar/templates` repo seeded from
	// platform/stack/templates/ — a second, thinner collection in a different
	// format — and the Console and CLI then disagreed about which was
	// authoritative. One collection, owned upstream.
	//
	// It is mirrored HERE rather than by the `adhar-libraries` package (where it
	// lived until 2026-09-30) because that package is off in the local profile:
	// its release pipelines cost ~1 CPU core each and run while CNPG and Keycloak
	// are booting, so a local cluster either had no templates or paid for two
	// library builds to get them. Best effort — see mirrorGiteaRepository.
	r.mirrorGiteaRepository(ctx, globals.GitOpsRepoTemplates, globals.TemplatesUpstreamURL)
	// The platform's own docs and CLI reference are NOT mirrored here any more:
	// the AI knowledge base reads them from the bundle this controller
	// publishes (reconcileKnowledgeBundle), which is the release the cluster
	// runs and needs no egress. Clusters bootstrapped before 2026-10-23 keep an
	// `adhar/adhar` mirror nothing reads; it is safe to delete.

	// Populate repositories with content
	if err := r.populateRepositories(ctx, resource.Spec.Provider); err != nil {
		return fmt.Errorf("failed to populate repositories: %w", err)
	}

	// NOTE: RepositoriesCreated is set by the caller (applyPlatformStack) right
	// after this returns, not here — it guards only the one-time seeding, while
	// the ApplicationSet apply remains ungated so an existing-repos reconcile
	// still (re)applies the appset.
	logger.Info("● GitOps repositories setup completed successfully")
	return nil
}

// applyArgoCDRepoAuth configures ArgoCD with credentials and a stable service for accessing Gitea
func (r *AdharPlatformReconciler) applyArgoCDRepoAuth(ctx context.Context, resource *v1alpha1.AdharPlatform) error {
	authPath := filepath.Join(r.StackDir, "argocd-auth.yaml")
	authBytes, err := os.ReadFile(authPath)
	if err != nil {
		return fmt.Errorf("reading ArgoCD repo auth manifest %s: %w", authPath, err)
	}
	// The stack file carries the bootstrap password; ArgoCD must use the
	// credential currently in force (rotated on production clusters).
	if _, pass := r.giteaAdminCredential(ctx); pass != globals.GiteaAdminPassword {
		authBytes = bytes.ReplaceAll(authBytes, []byte(globals.GiteaAdminPassword), []byte(pass))
	}

	if err := r.applyManifestNoOwner(ctx, authBytes, resource, "ArgoCD repo auth"); err != nil {
		return err
	}
	return nil
}

// waitForGiteaReady waits for Gitea to be fully ready with comprehensive checks
func (r *AdharPlatformReconciler) waitForGiteaReady(ctx context.Context) error {
	logger := log.FromContext(ctx)
	logger.Info("Waiting for Gitea to be fully ready (comprehensive checks)...")

	// Step 1: Wait for Gitea deployment to be ready (up to 10 minutes)
	logger.Info("1/3: Waiting for Gitea deployment to be ready")
	maxAttempts := 120 // ~6 min (120 * 3s); faster poll = less rounding latency
	for i := 0; i < maxAttempts; i++ {
		var deployment appsv1.Deployment
		err := r.Client.Get(ctx, types.NamespacedName{
			Name:      "gitea",
			Namespace: globals.AdharSystemNamespace,
		}, &deployment)

		if err == nil && deployment.Status.ReadyReplicas > 0 && deployment.Status.AvailableReplicas > 0 {
			logger.Info("Gitea deployment is ready")
			break
		}

		if i == maxAttempts-1 {
			return fmt.Errorf("Gitea deployment not ready after 10 minutes")
		}

		if i%6 == 0 { // Log every minute
			logger.V(1).Info("Gitea deployment not ready yet, waiting...", "attempt", i+1, "maxAttempts", maxAttempts)
		}
		time.Sleep(3 * time.Second)
	}

	// Step 2: Wait for Gitea pods to be running
	logger.Info("2/3: Waiting for Gitea pods to be running")
	for i := 0; i < 80; i++ {
		var podList corev1.PodList
		err := r.Client.List(ctx, &podList, &client.ListOptions{
			Namespace: globals.AdharSystemNamespace,
			LabelSelector: labels.SelectorFromSet(labels.Set{
				"app": "gitea",
			}),
		})

		if err == nil && len(podList.Items) > 0 {
			allRunning := true
			for _, pod := range podList.Items {
				if pod.Status.Phase != corev1.PodRunning {
					allRunning = false
					break
				}
				for _, condition := range pod.Status.Conditions {
					if condition.Type == corev1.PodReady && condition.Status != corev1.ConditionTrue {
						allRunning = false
						break
					}
				}
			}

			if allRunning {
				logger.Info("Gitea pods are running")
				break
			}
		}

		if i == 29 {
			return fmt.Errorf("Gitea pods not running after 5 minutes")
		}

		logger.V(1).Info("Gitea pods not ready yet, waiting...", "attempt", i+1)
		time.Sleep(3 * time.Second)
	}

	// Step 3: Wait for Gitea API to actually respond (instead of fixed sleep)
	logger.Info("3/3: Waiting for Gitea API to respond")
	podName, err := r.getGiteaPodName(ctx)
	if err != nil {
		return fmt.Errorf("getting Gitea pod name for API check: %w", err)
	}

	// /api/healthz, not /api/v1/version: Gitea requires sign-in for every
	// /api/v1 route (REQUIRE_SIGNIN_VIEW), so an anonymous version probe gets
	// 401 forever and this wait would fail every bootstrap. healthz is exempt
	// and also checks the database and cache the next steps depend on.
	for i := 0; i < 80; i++ {
		cmd := exec.CommandContext(ctx, "kubectl", "exec", "-n", globals.AdharSystemNamespace, podName, "-c", "gitea", "--",
			"curl", "-sf", "http://localhost:3000/api/healthz")
		if output, err := cmd.CombinedOutput(); err == nil {
			logger.Info("Gitea API is responding", "health", strings.TrimSpace(string(output)))
			break
		}

		if i == 29 {
			return fmt.Errorf("Gitea API not responding after 5 minutes")
		}

		if i%3 == 0 {
			logger.V(1).Info("Gitea API not ready yet, waiting...", "attempt", i+1)
		}
		time.Sleep(3 * time.Second)
	}

	logger.Info("● Gitea is fully ready for repository operations")
	return nil
}

// getGiteaPodName returns the name of a running Gitea pod
func (r *AdharPlatformReconciler) getGiteaPodName(ctx context.Context) (string, error) {
	var pods corev1.PodList
	err := r.Client.List(ctx, &pods, client.InNamespace(globals.AdharSystemNamespace), client.MatchingLabels{"app": "gitea"})
	if err != nil {
		return "", fmt.Errorf("listing Gitea pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no Gitea pods found")
	}
	return pods.Items[0].Name, nil
}

// giteaAdminCredential returns the Gitea admin username/password currently in
// force. The gitea-credential Secret is authoritative: production clusters
// rotate the bootstrap password (credential-rotation package) and update the
// Secret in place, so every controller path — API calls from the pod, the git
// push that seeds the repos, ArgoCD's repository credentials — must derive
// from it rather than from the static bootstrap constant, which is only the
// fallback for a cluster whose Secret does not exist yet.
func (r *AdharPlatformReconciler) giteaAdminCredential(ctx context.Context) (string, string) {
	sec, err := utils.GetSecretByName(ctx, r.Client, utils.GiteaNamespace, utils.GiteaAdminSecret)
	if err == nil && len(sec.Data["username"]) > 0 && len(sec.Data["password"]) > 0 {
		return string(sec.Data["username"]), string(sec.Data["password"])
	}
	// Falling back to the compiled-in bootstrap credential is correct only
	// before the Secret exists. After a rotation it authenticates with a stale
	// password, and every caller then fails somewhere far away -- as
	// `creating org adhar (status: 401)` or an opaque `git push` failure -- with
	// nothing naming the real cause. Say it once, here.
	if err != nil && !k8serrors.IsNotFound(err) {
		log.FromContext(ctx).Error(err, "reading the gitea admin secret; falling back to the bootstrap credential",
			"secret", utils.GiteaAdminSecret, "namespace", utils.GiteaNamespace)
	}
	return globals.GiteaAdminUser, globals.GiteaAdminPassword
}

// giteaAdminCurlCred is the (single-quoted, shell-safe) -u argument for Gitea
// API calls made from inside the gitea pod.
func (r *AdharPlatformReconciler) giteaAdminCurlCred(ctx context.Context) string {
	u, p := r.giteaAdminCredential(ctx)
	return "'" + strings.ReplaceAll(u+":"+p, "'", `'\''`) + "'"
}

// giteaAdminRepoURL is the in-pod clone/push URL for a platform repo, carrying
// the current admin credential (URL-escaped).
func (r *AdharPlatformReconciler) giteaAdminRepoURL(ctx context.Context, repoName string) string {
	u, p := r.giteaAdminCredential(ctx)
	return (&url.URL{
		Scheme: "http",
		User:   url.UserPassword(u, p),
		Host:   "localhost:3000",
		Path:   "/" + globals.GiteaPlatformOrg + "/" + repoName + ".git",
	}).String()
}

// httpStatusFromOutput extracts the trailing HTTP status code that curl's
// `-w "%{http_code}"` prints, ignoring anything a merged stderr put in front of it.
//
// Returns the whole trimmed output when no trailing code is found, so an error
// message still carries whatever context there was.
func httpStatusFromOutput(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		// curl may print the code with no newline after other output, so take the
		// trailing run of digits on the last non-empty line.
		digits := ""
		for j := len(line) - 1; j >= 0; j-- {
			if line[j] < '0' || line[j] > '9' {
				break
			}
			digits = string(line[j]) + digits
		}
		if len(digits) == 3 {
			return digits
		}
		return line
	}
	return strings.TrimSpace(out)
}

// createGiteaOrg creates the platform org (globals.GiteaPlatformOrg) and its
// group-mapped teams so Keycloak group membership grants repo access without
// per-user collaborators (see the constant's doc in globals/project.go).
// Idempotent: "already exists" responses (409/422) are tolerated.
func (r *AdharPlatformReconciler) createGiteaOrg(ctx context.Context) error {
	logger := log.FromContext(ctx)
	logger.Info("Creating Gitea platform org", "org", globals.GiteaPlatformOrg)

	podName, err := r.getGiteaPodName(ctx)
	if err != nil {
		return err
	}

	runAPI := func(what, path, payload string) error {
		cmd := fmt.Sprintf(
			`curl -sf -X POST "http://localhost:3000/api/v1/%s" `+
				`-H "Content-Type: application/json" `+
				`-d '%s' `+
				`-u `+r.giteaAdminCurlCred(ctx)+` -o /dev/null -w "%%{http_code}"`,
			path, payload)
		// STDOUT ONLY. curl's -w "%{http_code}" writes the code to stdout and
		// nothing else does, so separating the streams is what makes the code
		// readable at all. CombinedOutput glued kubectl's own
		// "command terminated with exit code 22" onto the same line, and before
		// that a discovery warning per unavailable aggregated API — leaving the
		// status unparseable and an already-existing org looking like a failure.
		c := exec.CommandContext(ctx, "kubectl", "exec", "-n", globals.AdharSystemNamespace, podName, "-c", "gitea", "--", "sh", "-c", cmd)
		var stdout, stderr bytes.Buffer
		c.Stdout = &stdout
		c.Stderr = &stderr
		err := c.Run()
		if err != nil {
			raw := strings.TrimSpace(stdout.String())
			if raw == "" {
				raw = strings.TrimSpace(stderr.String())
			}
			// The HTTP code is the LAST thing printed, not the first.
			//
			// CombinedOutput merges kubectl's stderr, and a cluster with any
			// unavailable aggregated API prints a discovery warning per call:
			//
			//   E... couldn't get resource list for <group>/<version>
			//   E... couldn't get resource list for ...
			//   422
			//
			// A HasPrefix test against that never matched, so an org that already
			// existed — the normal case on every re-run — was reported as a failure
			// and `adhar upgrade` could not push anything to an established cluster
			// (2026-09-26).
			status := httpStatusFromOutput(raw)
			// 409 (conflict) and 422 (validation: name taken) mean it exists.
			if status == "409" || status == "422" {
				logger.Info("Already exists, continuing", "resource", what)
				return nil
			}
			return fmt.Errorf("creating %s (status: %s): %w", what, status, err)
		}
		return nil
	}

	if err := runAPI("org "+globals.GiteaPlatformOrg, "orgs",
		fmt.Sprintf(`{"username":"%s","full_name":"Adhar Platform","description":"Platform GitOps repositories","visibility":"public"}`, globals.GiteaPlatformOrg)); err != nil {
		return err
	}
	// Group-mapped teams. Owners is built in; developers/viewers get read on
	// every org repo (write to platform config stays with platform-admin).
	teamPayload := `{"name":"%s","description":"%s","permission":"read","includes_all_repositories":true,"units":["repo.code","repo.issues","repo.pulls","repo.releases","repo.wiki"]}`
	if err := runAPI("team developers", "orgs/"+globals.GiteaPlatformOrg+"/teams",
		fmt.Sprintf(teamPayload, "developers", "Mapped from the Keycloak platform-developer group")); err != nil {
		return err
	}
	if err := runAPI("team viewers", "orgs/"+globals.GiteaPlatformOrg+"/teams",
		fmt.Sprintf(teamPayload, "viewers", "Mapped from the Keycloak platform-viewer group")); err != nil {
		return err
	}

	logger.Info("Successfully ensured platform org and teams", "org", globals.GiteaPlatformOrg)
	return nil
}

// createGiteaRepository creates a repository under the platform org via API
func (r *AdharPlatformReconciler) createGiteaRepository(ctx context.Context, name string) error {
	logger := log.FromContext(ctx)
	logger.Info("Creating Gitea repository", "name", name)

	podName, err := r.getGiteaPodName(ctx)
	if err != nil {
		return err
	}

	// Create repository using Gitea API via kubectl exec with proper shell invocation
	createCmd := fmt.Sprintf(
		`curl -sf -X POST "http://localhost:3000/api/v1/orgs/%s/repos" `+
			`-H "Content-Type: application/json" `+
			`-d '{"name":"%s","description":"%s repository","private":false,"default_branch":"main","auto_init":true}' `+
			`-u `+r.giteaAdminCurlCred(ctx)+` -o /dev/null -w "%%{http_code}"`,
		globals.GiteaPlatformOrg, name, name)

	cmd := exec.CommandContext(ctx, "kubectl", "exec", "-n", globals.AdharSystemNamespace, podName, "-c", "gitea", "--", "sh", "-c", createCmd)
	// STDOUT ONLY, for the same reason as createGiteaOrg: curl's
	// -w "%{http_code}" is the only thing writing to stdout, while kubectl adds
	// "command terminated with exit code 22" and one discovery warning per
	// unavailable aggregated API to stderr. A prefix match against the combined
	// stream could not find the code — on a cluster with any broken APIService the
	// warnings come FIRST — so an existing repository read as a failure and
	// `adhar upgrade` could not push to an established cluster (2026-09-26).
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		raw := strings.TrimSpace(stdout.String())
		if raw == "" {
			raw = strings.TrimSpace(stderr.String())
		}
		statusCode := httpStatusFromOutput(raw)
		// 409 (conflict) and 422 (name taken) both mean it already exists.
		if statusCode == "409" || statusCode == "422" {
			logger.Info("Repository already exists, continuing", "name", name)
			return nil
		}
		return fmt.Errorf("failed to create repository %s (status: %s): %w", name, statusCode, err)
	}

	logger.Info("Successfully created repository", "name", name)
	return nil
}

// mirrorGiteaRepository creates a PULL MIRROR of an upstream repository inside the
// platform org, so its content tracks upstream and nothing here has to republish
// it. Gitea does the fetching on its own schedule once the mirror exists.
//
// BEST EFFORT, deliberately. It needs egress from the Gitea pod to the upstream
// host, and a laptop that is offline (or behind a proxy that blocks it) must still
// get a working platform. What this brings in feeds the Console's Create New page
// and `adhar apps templates`; its absence is a missing feature, not a broken
// cluster, so every failure here is logged and swallowed.
//
// This replaced a PostSync Job in the `adhar-libraries` package (2026-09-30). That
// package is off in the local profile because its release pipelines cost ~1 CPU
// core each, spent exactly while CNPG and Keycloak are booting — the chain most of
// the platform waits on — so wiring the templates repo to it meant a local cluster
// either had no templates at all or paid for two library builds to get them. A
// mirror belongs to the bootstrap, next to the other repos it creates.
func (r *AdharPlatformReconciler) mirrorGiteaRepository(ctx context.Context, name, cloneAddr string) {
	logger := log.FromContext(ctx)

	podName, err := r.getGiteaPodName(ctx)
	if err != nil {
		logger.Info("Skipping repository mirror: no Gitea pod available", "name", name, "error", err)
		return
	}

	migrateCmd := fmt.Sprintf(
		`curl -sf -X POST "http://localhost:3000/api/v1/repos/migrate" `+
			`-H "Content-Type: application/json" `+
			`-d '{"clone_addr":"%s","repo_owner":"%s","repo_name":"%s","service":"git",`+
			`"mirror":true,"private":false,"description":"Mirror of %s"}' `+
			`-u `+r.giteaAdminCurlCred(ctx)+` -o /dev/null -w "%%{http_code}"`,
		cloneAddr, globals.GiteaPlatformOrg, name, cloneAddr)

	// Bounded: Gitea queues the actual fetch, but the call still blocks while it
	// contacts the upstream host, and an unreachable one must not stall the
	// bootstrap behind a TCP timeout.
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	cmd := exec.CommandContext(cctx, "kubectl", "exec", "-n", globals.AdharSystemNamespace, podName, "-c", "gitea", "--", "sh", "-c", migrateCmd)
	// STDOUT ONLY — see createGiteaRepository: kubectl writes exit-code noise and
	// one discovery warning per unavailable aggregated API to stderr, and those can
	// arrive first, so a prefix match on the combined stream cannot find the code.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		raw := strings.TrimSpace(stdout.String())
		if raw == "" {
			raw = strings.TrimSpace(stderr.String())
		}
		// 409/422 mean the repo is already there, which is the steady state on
		// every run after the first.
		if code := httpStatusFromOutput(raw); code == "409" || code == "422" {
			logger.Info("Mirror already exists, continuing", "name", name)
			return
		}
		logger.Info("Could not mirror repository; the platform continues without it",
			"name", name, "from", cloneAddr, "status", httpStatusFromOutput(raw), "error", err)
		return
	}

	logger.Info("Mirroring upstream repository into Gitea", "name", name, "from", cloneAddr)
}

// populateRepositories populates the GitOps repositories with content
func (r *AdharPlatformReconciler) populateRepositories(ctx context.Context, provider v1alpha1.EnvironmentProvider) error {
	logger := log.FromContext(ctx)
	logger.Info("Populating GitOps repositories with content")

	podName, err := r.getGiteaPodName(ctx)
	if err != nil {
		return err
	}
	logger.Info("Using Gitea pod", "podName", podName)

	// The two repos are independent (own working dirs in the pod, own remotes),
	// so they are seeded concurrently: the 62 MB packages repo dominates, and
	// the small environments repo rides alongside it instead of queueing behind
	// it. Templates are NOT seeded from the stack — see setupGitOpsRepositories.
	repos := map[string]string{
		globals.GitOpsRepoPackages:     filepath.Join(r.StackDir, globals.GitOpsRepoPackages),
		globals.GitOpsRepoEnvironments: filepath.Join(r.StackDir, globals.GitOpsRepoEnvironments),
	}
	g, gctx := errgroup.WithContext(ctx)
	for name, dir := range repos {
		name, dir := name, dir
		g.Go(func() error {
			if err := r.populateGiteaRepo(gctx, podName, name, dir, provider); err != nil {
				return fmt.Errorf("failed to populate %s repository: %w", name, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}

	logger.Info("Successfully populated all GitOps repositories")
	return nil
}

const stackTemplateSuffix = ".tmpl"

// stageStack materialises the stack for this cluster before it is seeded into
// Gitea, so every topology (local, cloud, on-prem) receives content that is
// correct for it with nothing hardcoded:
//
//   - *.tmpl files are rendered with the platform spec (host, port suffix,
//     ACME email, DNS provider, cluster name, …) — the same data and template
//     engine the embedded foundation manifests use;
//   - for a non-default host, the local hostname convention used throughout the
//     stack is rewritten to the configured domain: URLs like
//     https://keycloak.adhar.localtest.me:8443/… become
//     https://keycloak.<host><portSuffix>/… (portSuffix is "" behind a real
//     443 LB), and bare host references follow.
//
// Returns the staged directory to copy from and a cleanup func.
func (r *AdharPlatformReconciler) stageStack(ctx context.Context, srcDir string) (string, func(), error) {
	return stageStackWith(srcDir, stackTemplateData{
		BuildCustomizationSpec: r.Config,
		txtOwnerID:             domain.ResolveTXTOwnerID(r.Config),
		platformImage:          r.resolvePlatformImage(ctx),
		harborCoreClusterIP:    r.harborCoreClusterIP(ctx),
	})
}

// StageStack renders a stack directory for the given platform spec exactly as
// it would be seeded into Gitea (templates rendered, host convention rewritten)
// — for callers that need to compare or inspect the seeded content, e.g.
// `adhar upgrade --diff-only`. The caller must invoke the returned cleanup.
func StageStack(srcDir string, spec v1alpha1.BuildCustomizationSpec) (string, func(), error) {
	return stageStack(srcDir, spec, domain.ResolveTXTOwnerID(spec))
}

// stackTemplateData decorates the platform spec with the values that cannot be
// derived from it, overriding the promoted method of the same name.
//
// The external-dns registry owner is one: the authoritative copy lives in the
// DNS zone, and a platform that disagrees with it can neither update nor delete
// a single record. Staging itself stays pure — the owner arrives as an argument
// so that rendering the stack never depends on name resolution, and only the
// bootstrap and upgrade entry points above pay for the probe.
//
// The platform image is another (platform_image.go): the image catalogue steps
// run, which only the process that installed the manager knows.
type stackTemplateData struct {
	v1alpha1.BuildCustomizationSpec
	txtOwnerID    string
	platformImage string
	// harborCoreClusterIP replaces the pinned harbor-core address where the
	// cluster's Service range does not hold it (harbor_clusterip.go).
	harborCoreClusterIP string
}

func (d stackTemplateData) TXTOwnerID() string { return d.txtOwnerID }

func stageStack(srcDir string, spec v1alpha1.BuildCustomizationSpec, txtOwnerID string) (string, func(), error) {
	return stageStackWith(srcDir, stackTemplateData{BuildCustomizationSpec: spec, txtOwnerID: txtOwnerID})
}

func stageStackWith(srcDir string, data stackTemplateData) (string, func(), error) {
	noop := func() {}
	spec := data.BuildCustomizationSpec
	host := spec.Host
	rewriteHost := host != "" && host != globals.DefaultHostName
	tmp, err := os.MkdirTemp("", "adhar-stack-")
	if err != nil {
		return "", noop, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	suffix := spec.PortSuffix
	walkErr := filepath.Walk(srcDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(tmp, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if isAdharModelsManifest(p) {
			if rendered, ok, err := AIModelsManifest(spec); err != nil {
				return fmt.Errorf("rendering %s: %w", rel, err)
			} else if ok {
				b = rendered
			}
		}
		if strings.HasSuffix(p, stackTemplateSuffix) {
			if b, err = files.ApplyTemplate(b, data); err != nil {
				return fmt.Errorf("rendering stack template %s: %w", rel, err)
			}
			dst = strings.TrimSuffix(dst, stackTemplateSuffix)
		}
		s := withHarborCoreClusterIP(rel, string(b), data.harborCoreClusterIP)
		if rewriteHost {
			rewrite := func(in string) string {
				// host:8443 (URL host:port) first, then any bare host reference.
				in = strings.ReplaceAll(in, globals.DefaultHostName+":8443", host+suffix)
				return strings.ReplaceAll(in, globals.DefaultHostName, host)
			}
			s = rewrite(s)
			// …and again inside base64, which the text pass cannot see through.
			s = rewriteEncodedHosts(s, rewrite)
		}
		return os.WriteFile(dst, []byte(s), info.Mode())
	})
	if walkErr != nil {
		cleanup()
		return "", noop, walkErr
	}
	return tmp, cleanup, nil
}

// populateGiteaRepo seeds one GitOps repo with the staged stack content.
//
// The expensive part of seeding is not the transfer and not Gitea: it is
// git's delta compression of the ~62 MB, ~900-file packages tree. Done inside
// the Gitea pod (the original path) that ran under the container's CPU limit
// and took 20-80 s per run; a push of an already-packed repo takes ~7 s. So
// the packing now happens on the host: the staged tree is committed into a
// throw-away repo and exported as a git bundle (~6 MB, objects delta-packed by
// the host's multi-core git), the bundle is copied into the pod, and the pod
// commits that tree on top of the repo's existing history and pushes — its
// pack-objects reuses the bundle's deltas, so no recompression happens. When
// the host has no git, the original in-pod path (kubectl cp + git add/commit)
// is used instead; the result is identical, only slower.
func (r *AdharPlatformReconciler) populateGiteaRepo(ctx context.Context, podName, repoName, localSourceDir string, provider v1alpha1.EnvironmentProvider) error {
	logger := log.FromContext(ctx)
	logger.Info("Populating repository", "repo", repoName, "source", localSourceDir)

	stagedSrc, cleanupStage, err := r.stageStack(ctx, localSourceDir)
	if err != nil {
		return fmt.Errorf("staging %s with domain: %w", repoName, err)
	}
	defer cleanupStage()
	if repoName == globals.GitOpsRepoPackages {
		head, fallbackBase := r.giteaPlatformAppSet(ctx, podName)
		kept, err := InjectMergedPlatformAppSet(stagedSrc, r.StackDir, provider, head, fallbackBase, r.PlatformAppSetToggles(ctx))
		if err != nil {
			return err
		}
		if len(kept) > 0 {
			logger.Info("Keeping package enablement changed in the Marketplace", "packages", strings.Join(kept, ","))
		}
	}

	ns := globals.AdharSystemNamespace
	workDir := "/tmp/" + repoName + "-working"
	stagingDir := "/tmp/" + repoName + "-staging"
	bundlePath := "/tmp/" + repoName + ".bundle"
	bareRepoPath := r.giteaAdminRepoURL(ctx, repoName)

	kubectlExecSh := func(script string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "kubectl", "exec", "-n", ns, podName, "--", "sh", "-c", script)
		return cmd.CombinedOutput()
	}
	kubectlCp := func(src, dst string) ([]byte, error) {
		return exec.CommandContext(ctx, "kubectl", "cp", src, fmt.Sprintf("%s/%s:%s", ns, podName, dst)).CombinedOutput()
	}

	_, _ = kubectlExecSh(fmt.Sprintf("rm -rf %s %s %s", workDir, stagingDir, bundlePath))

	// Clone the existing repo (tiny: the auto_init commit, or the previous
	// seed) so the new content lands on top of its history.
	logger.V(1).Info("Cloning repository from Gitea", "repo", repoName)
	if output, err := kubectlExecSh(fmt.Sprintf("git clone -q --no-checkout %s %s 2>&1", bareRepoPath, workDir)); err != nil {
		logger.Info("Clone failed, initializing new repo", "error", err, "output", string(output))
		if _, err := kubectlExecSh(fmt.Sprintf("mkdir -p %s && cd %s && git init -q -b main", workDir, workDir)); err != nil {
			return fmt.Errorf("failed to initialize git repository: %w", err)
		}
	}

	var commitScript string
	if localBundle, cleanupBundle, err := buildStackBundle(ctx, stagedSrc, repoName); err == nil {
		defer cleanupBundle()
		logger.V(1).Info("Copying packed bundle to pod", "repo", repoName)
		if output, err := kubectlCp(localBundle, bundlePath); err != nil {
			return fmt.Errorf("failed to copy %s bundle to pod: %w, output: %s", repoName, err, string(output))
		}
		commitScript = seedFromBundleScript(workDir, bundlePath, repoName)
	} else {
		logger.V(1).Info("Host git unavailable; packing inside the pod", "repo", repoName, "reason", err.Error())
		if output, err := kubectlCp(stagedSrc, stagingDir); err != nil {
			return fmt.Errorf("failed to copy %s content to pod: %w, output: %s", repoName, err, string(output))
		}
		commitScript = seedFromTreeScript(workDir, stagingDir, repoName)
	}

	output, err := kubectlExecSh(commitScript)
	if err != nil {
		outputStr := string(output)
		if !strings.Contains(outputStr, "NO_CHANGES") {
			return fmt.Errorf("git commit failed for %s: %w, output: %s", repoName, err, outputStr)
		}
		logger.Info("No changes to commit", "repo", repoName)
	}

	pushScript := fmt.Sprintf(`cd %s && \
		git remote remove origin 2>/dev/null; \
		git remote add origin %s && \
		git push -q -f origin HEAD:main 2>&1`, workDir, bareRepoPath)
	if output, err := kubectlExecSh(pushScript); err != nil {
		return fmt.Errorf("failed to push to %s repository: %w, output: %s", repoName, err, string(output))
	}

	_, _ = kubectlExecSh(fmt.Sprintf("rm -rf %s %s %s", workDir, stagingDir, bundlePath))
	logger.Info("● Repository populated successfully!", "repo", repoName)
	return nil
}

// seedGitIdentity is the committer of platform seed commits.
const seedGitIdentity = `-c user.name="Adhar Platform" -c user.email="admin@adhar.io"`

// seedFromBundleScript commits the tree carried by a git bundle on top of the
// working repo's current HEAD without recompressing any object: fetch the
// bundle's packed objects, point the index at its tree, commit. Prints
// NO_CHANGES when the tree is already HEAD's.
func seedFromBundleScript(workDir, bundlePath, repoName string) string {
	return fmt.Sprintf(`cd %s && \
		git fetch -q %s main && \
		git read-tree --reset FETCH_HEAD && \
		{ git rev-parse -q --verify HEAD >/dev/null 2>&1 && git diff --cached --quiet HEAD && echo "NO_CHANGES" || git %s commit -q -m "Update: Add %s content"; }`,
		workDir, bundlePath, seedGitIdentity, repoName)
}

// seedFromTreeScript is the fallback without a host git: replace the working
// tree with the staged content and commit it inside the pod.
func seedFromTreeScript(workDir, stagingDir, repoName string) string {
	return fmt.Sprintf(`cd %s && \
		git checkout -q -- . 2>/dev/null; rm -rf $(ls -A | grep -v '^.git$') && \
		cp -a %s/. . && rm -rf %s && \
		git add -A && \
		{ git diff --cached --quiet && echo "NO_CHANGES" || git %s commit -q -m "Update: Add %s content"; }`,
		workDir, stagingDir, stagingDir, seedGitIdentity, repoName)
}

// buildStackBundle commits srcDir into a throw-away repository on the host
// (its own GIT_DIR, isolated from any user git config or hooks — no signing
// prompts, no autocrlf) and exports it as a single-ref git bundle whose
// objects are delta-packed by the host's git. Returns an error when the host
// has no usable git, in which case the caller packs inside the pod instead.
func buildStackBundle(ctx context.Context, srcDir, repoName string) (string, func(), error) {
	noop := func() {}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return "", noop, fmt.Errorf("git not found on PATH")
	}
	tmp, err := os.MkdirTemp("", "adhar-bundle-*")
	if err != nil {
		return "", noop, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	gitDir := filepath.Join(tmp, "git")
	bundle := filepath.Join(tmp, repoName+".bundle")
	env := append(os.Environ(),
		"GIT_DIR="+gitDir, "GIT_WORK_TREE="+srcDir,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Adhar Platform", "GIT_AUTHOR_EMAIL=admin@adhar.io",
		"GIT_COMMITTER_NAME=Adhar Platform", "GIT_COMMITTER_EMAIL=admin@adhar.io",
	)
	run := func(args ...string) error {
		cmd := exec.CommandContext(ctx, gitBin, args...)
		cmd.Env = env
		cmd.Dir = srcDir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// `git init -b` and `bundle create -q` need git ≥ 2.28 / 2.22; the
	// symbolic-ref form and plain bundle create work on every git still in
	// use (macOS ships an older Apple git).
	steps := [][]string{
		{"init", "-q"},
		{"symbolic-ref", "HEAD", "refs/heads/main"},
		{"-c", "core.hooksPath=/dev/null", "add", "-A"},
		{"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "Update: Add " + repoName + " content"},
		{"bundle", "create", bundle, "main"},
	}
	for _, st := range steps {
		if err := run(st...); err != nil {
			cleanup()
			return "", noop, err
		}
	}
	return bundle, cleanup, nil
}

func (r *AdharPlatformReconciler) postProcessReconcile(ctx context.Context, req ctrl.Request, resource *v1alpha1.AdharPlatform) {
	logger := log.FromContext(ctx)

	// Always persist status and conditions — including on the final pass before
	// shutdown, so the Ready=True condition survives the controller exiting.
	// Retry on conflict: losing this update on the last pass would permanently
	// drop ControlPlaneApplied/Ready in local mode (no controller remains).
	resource.Status.ObservedGeneration = resource.GetGeneration()
	transitions := syncConditions(resource, r.lastFailureReason, r.lastFailureMessage)
	// Emitted BEFORE the status write: the bus is advisory and must not be
	// gated on an API call that can conflict and retry, and an event about a
	// transition that then failed to persist is still a true statement about
	// what this reconcile observed.
	r.publishTransitions(ctx, resource.GetName(), transitions)
	desired := resource.Status.DeepCopy()
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &v1alpha1.AdharPlatform{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(resource), latest); err != nil {
			return err
		}
		latest.Status = mergeOwnedStatus(latest.Status, *desired)
		return r.Status().Update(ctx, latest)
	}); err != nil {
		logger.Error(err, "Failed to update resource status after reconcile")
	}

	logger.Info("Checking if we should shutdown")
	if r.shouldShutdown {
		logger.Info("● Platform deployment completed successfully! Shutting down...")

		// Refresh ArgoCD applications to ensure they're in sync
		err := r.requestArgoCDAppRefresh(ctx)
		if err != nil {
			logger.V(1).Info("failed requesting argocd application refresh", "error", err)
		}
		err = r.requestArgoCDAppSetRefresh(ctx)
		if err != nil {
			logger.V(1).Info("failed requesting argocd application set refresh", "error", err)
		}

		logger.Info("Triggering graceful shutdown...")
		// Cancel the context to trigger manager shutdown
		r.CancelFunc()
	}
}

// mergeOwnedStatus returns the status this reconciler writes: its own fields
// from desired, and the fields OTHER controllers own taken from latest.
//
// The status is read at the start of a reconcile and written at the end, and
// a reconcile can take a long time. Copying the whole in-memory status over the
// freshly read object reverted every write another controller made in
// between: the node autoscaler's status.autoscaling (whose lastScaleUp /
// lastScaleDown stamps ARE its cooldowns — losing one lets the next tick buy a
// second machine for the same pending pods) and the DataPlane controller's
// status.fleet. Both of them patch only their own subtree; this keeps the
// platform reconciler from undoing that.
func mergeOwnedStatus(latest, desired v1alpha1.AdharPlatformStatus) v1alpha1.AdharPlatformStatus {
	out := desired
	out.Autoscaling = latest.Autoscaling
	out.Fleet = latest.Fleet
	return out
}

// ReconcilePlatformNamespace labels the platform namespace as the control
// plane. It reconciles `adhar-system` itself — the one namespace every platform
// package installs into (ADR-0011) — rather than a per-CR `adhar-<name>`
// namespace, which nothing ever deployed into and which only showed up in
// `kubectl get ns` as a confusing empty entry. The label is what the
// `require-namespace-plane-label` policy audits and what ADR-0023's
// plane-isolation policy keys off, so it must be set before ArgoCD exists to
// stamp it through the ApplicationSet's managedNamespaceMetadata.
func (r *AdharPlatformReconciler) ReconcilePlatformNamespace(ctx context.Context, req ctrl.Request, resource *v1alpha1.AdharPlatform) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	nsResource := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: globals.AdharSystemNamespace,
		},
	}

	logger.V(1).Info("Create or update namespace", "resource", nsResource)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, nsResource, func() error {
		// The platform namespace is the control plane (ADR-0023 placement
		// label, audited by the require-namespace-plane-label policy).
		if nsResource.Labels == nil {
			nsResource.Labels = map[string]string{}
		}
		nsResource.Labels["adhar.io/plane"] = "control"
		return nil
	})
	if err != nil {
		logger.Error(err, "Create or update namespace resource")
	}
	return ctrl.Result{}, err
}

// SetupWithManager sets up the controller with the Manager.
func (r *AdharPlatformReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.AdharPlatform{}, builder.WithPredicates(platformEventFilter())).
		Complete(r)
}

// platformEventFilter admits the AdharPlatform events that can change what a
// reconcile does: creation and deletion, a spec change (generation), and an
// annotation or label change (`adhar up` re-triggers an existing platform by
// stamping the CLI start-time annotation).
//
// Status-only updates are dropped. Three writers update this status — the
// reconciler itself at the end of every pass, the node autoscaler every tick,
// the DataPlane controller on every fleet roll-up — and each of those writes
// queued another FULL pass (list every Argo CD Application, re-render and
// re-apply the SSO proxy, re-check the gateway secrets) on a control plane this
// platform already strains. The reconciler requeues itself on a timer in every
// state, so nothing waits on a status event to make progress.
func platformEventFilter() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.AnnotationChangedPredicate{},
		predicate.LabelChangedPredicate{},
	)
}

// isPlatformAlreadyDeployed checks if the platform is already fully deployed
func (r *AdharPlatformReconciler) isPlatformAlreadyDeployed(ctx context.Context) bool {
	logger := log.FromContext(ctx)

	// Check for core deployments: ArgoCD, Gitea, Crossplane.
	// (The Gateway data path is served by Cilium's Envoy and has no dedicated
	// Deployment of its own, so it is not listed here.)
	coreDeployments := []struct {
		name      string
		namespace string
	}{
		{"gitea", globals.AdharSystemNamespace},
		{"argo-cd-argocd-server", globals.AdharSystemNamespace},
		{"crossplane", globals.AdharSystemNamespace},
	}

	for _, dep := range coreDeployments {
		var deployment appsv1.Deployment
		err := r.Client.Get(ctx, types.NamespacedName{
			Name:      dep.name,
			Namespace: dep.namespace,
		}, &deployment)

		if err != nil {
			logger.Info("Deployment not found", "name", dep.name, "namespace", dep.namespace)
			return false
		}

		if deployment.Status.ReadyReplicas == 0 || deployment.Status.AvailableReplicas == 0 {
			logger.Info("Deployment not ready", "name", dep.name, "readyReplicas", deployment.Status.ReadyReplicas)
			return false
		}
	}

	// Check for ApplicationSet
	var appSetList unstructured.UnstructuredList
	appSetList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "argoproj.io",
		Version: "v1alpha1",
		Kind:    "ApplicationSet",
	})

	err := r.Client.List(ctx, &appSetList, &client.ListOptions{
		Namespace: globals.AdharSystemNamespace,
	})

	if err != nil || len(appSetList.Items) == 0 {
		logger.Info("ApplicationSet not found or error listing", "error", err)
		return false
	}

	logger.Info("Platform appears to be fully deployed", "applicationSets", len(appSetList.Items))
	return true
}

func (r *AdharPlatformReconciler) shouldShutDown(ctx context.Context, resource *v1alpha1.AdharPlatform) (bool, error) {
	logger := log.FromContext(ctx)
	logger.Info("Checking if should shutdown", "ExitOnSync", r.ExitOnSync)

	if !r.ExitOnSync {
		logger.Info("ExitOnSync is false, not shutting down")
		return false, nil
	}

	if _, err := utils.GetCLIStartTimeAnnotationValue(resource.Annotations); err != nil {
		return false, err
	}

	if !resource.Status.Gitea.RepositoriesCreated {
		logger.Info("GitOps repositories still being prepared, not shutting down yet")
		return false, nil
	}

	// The Gateway must be genuinely programmed before we declare `adhar up` done.
	// Status.Gateway.Available is set only after the Cilium-generated Service is a
	// NodePort (i.e. the CiliumGatewayClassConfig applied and the GatewayClass was
	// accepted) AND its node ports were pinned to 30080/30443 — which is exactly
	// the condition for the platform being reachable on the Kind host ports. The
	// CiliumGatewayClassConfig CRD is registered asynchronously by the Cilium
	// operator, so on a cold cluster the first ReconcileGateway pass can apply
	// gateway.yaml before that CRD exists; the config then silently does not land
	// and the Gateway never programs. Gating shutdown on Availability keeps the
	// controller reconciling (and re-applying gateway.yaml every pass) until the
	// config lands and the Gateway is reachable — so `adhar up` can never exit
	// leaving ArgoCD/Gitea inaccessible behind an unprogrammed Gateway.
	if !resource.Status.Gateway.Available {
		logger.Info("Gateway not yet programmed / node ports not pinned, not shutting down yet")
		return false, nil
	}

	// The control plane must be fully applied (XRDs, Compositions, Functions,
	// kubernetes/helm Providers + ClusterProviderConfigs, Operations) before we
	// consider `adhar up` done — this is what "controlplane fully set up as part
	// of adhar up" means. The provider ClusterProviderConfigs only resolve once
	// their provider CRDs register, so this can take a couple of minutes.
	if !resource.Status.Crossplane.ControlPlaneApplied {
		logger.Info("Crossplane control plane not fully applied yet, waiting...")
		return false, nil
	}

	if !r.isPlatformAlreadyDeployed(ctx) {
		logger.Info("Core platform services are not fully available yet, waiting...")
		return false, nil
	}

	logger.Info("All GitOps readiness checks passed, should shutdown")
	return true, nil
}

func (r *AdharPlatformReconciler) requestArgoCDAppRefresh(ctx context.Context) error {
	apps := &argov1alpha1.ApplicationList{}
	err := r.Client.List(ctx, apps, client.InNamespace(globals.AdharSystemNamespace))
	if err != nil {
		return fmt.Errorf("listing argocd apps for refresh: %w", err)
	}

apps:
	for i := range apps.Items {
		app := apps.Items[i]
		for _, o := range app.OwnerReferences {
			if o.Kind == argocdapp.ApplicationSetKind {
				continue apps
			}
		}
		aErr := r.applyArgoCDAnnotation(ctx, &app, argocdapp.ApplicationKind, argoCDApplicationAnnotationKeyRefresh, argoCDApplicationAnnotationValueRefreshNormal)
		if aErr != nil {
			return aErr
		}
	}
	return nil
}

func (r *AdharPlatformReconciler) requestArgoCDAppSetRefresh(ctx context.Context) error {
	appsets := &argov1alpha1.ApplicationSetList{}
	err := r.Client.List(ctx, appsets, client.InNamespace(globals.AdharSystemNamespace))
	if err != nil {
		return fmt.Errorf("listing argocd apps for refresh: %w", err)
	}

	for i := range appsets.Items {
		appset := appsets.Items[i]
		aErr := r.applyArgoCDAnnotation(ctx, &appset, argocdapp.ApplicationSetKind, argoCDApplicationSetAnnotationKeyRefresh, argoCDApplicationSetAnnotationKeyRefreshTrue)
		if aErr != nil {
			return aErr
		}
	}
	return nil
}

func (r *AdharPlatformReconciler) extractArgocdInitialAdminSecret(ctx context.Context) (string, error) {
	sec := utils.ArgocdInitialAdminSecretObject()
	err := r.Client.Get(ctx, types.NamespacedName{
		Namespace: sec.GetNamespace(),
		Name:      sec.GetName(),
	}, &sec)

	if err != nil {
		if k8serrors.IsNotFound(err) {
			return "", fmt.Errorf("initial admin secret not found")
		}
	}
	return string(sec.Data["password"]), nil
}

func (r *AdharPlatformReconciler) extractGiteaAdminSecret(ctx context.Context) (string, error) {
	sec := utils.GiteaAdminSecretObject()
	err := r.Client.Get(ctx, types.NamespacedName{
		Namespace: sec.GetNamespace(),
		Name:      sec.GetName(),
	}, &sec)

	if err != nil {
		if k8serrors.IsNotFound(err) {
			return "", fmt.Errorf("gitea admin secret not found")
		}
	}
	return string(sec.Data["password"]), nil
}

func (r *AdharPlatformReconciler) updateGiteaPassword(ctx context.Context, adminPassword string) error {
	giteaBaseUrl, err := utils.GiteaBaseUrl(ctx)
	if err != nil {
		return fmt.Errorf("generating gitea url: %w", err)
	}

	client, err := gitea.NewClient(giteaBaseUrl, gitea.SetHTTPClient(utils.GetHttpClient()),
		gitea.SetBasicAuth(utils.GiteaAdminName, adminPassword), gitea.SetContext(ctx),
	)
	if err != nil {
		return fmt.Errorf("cannot create gitea client: %w", err)
	}

	opts := gitea.EditUserOption{
		LoginName: utils.GiteaAdminName,
		Password:  utils.StaticPassword,
	}

	// The Gitea SDK returns a nil *Response alongside a non-nil error when the
	// request never reached the server, which is the normal case here: this runs
	// during bootstrap while Gitea may still be starting. Reading resp.StatusCode
	// on that path panicked the reconciler instead of reporting the dial error.
	resp, err := client.AdminEditUser(utils.GiteaAdminName, opts)
	if err != nil {
		status := ""
		if resp != nil && resp.Response != nil {
			status = fmt.Sprintf(" (status: %d)", resp.StatusCode)
		}
		return fmt.Errorf("updating gitea admin user %q%s: %w", utils.GiteaAdminName, status, err)
	}

	err = utils.PatchPasswordSecret(ctx, r.Client, r.Config, utils.GiteaNamespace, utils.GiteaAdminSecret, utils.GiteaAdminName, utils.StaticPassword)
	if err != nil {
		return fmt.Errorf("patching the gitea credentials failed : %w", err)
	}
	return nil
}

func (r *AdharPlatformReconciler) updateArgocdPassword(ctx context.Context, adminPassword string) error {
	argocdBaseUrl, err := utils.ArgocdBaseUrl(ctx)
	if err != nil {
		return fmt.Errorf("error creating argocd Url: %w", err)
	}

	argocdEndpoint := argocdBaseUrl + "/api/v1"

	payload := map[string]string{
		"username": "admin",
		"password": adminPassword,
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("error creating JSON payload: %w", err)
	}

	req, err := http.NewRequest("POST", argocdEndpoint+"/session", bytes.NewBuffer(payloadBytes))
	if err != nil {
		return fmt.Errorf("error creating HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	c := utils.GetHttpClient()

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("error sending request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("error reading response body: %w", err)
	}

	if resp.StatusCode == 200 {
		var argocdSession ArgocdSession

		err := json.Unmarshal([]byte(body), &argocdSession)
		if err != nil {
			return fmt.Errorf("error unmarshalling JSON: %w", err)
		}

		payload := map[string]string{
			"name":            "admin",
			"currentPassword": adminPassword,
			"newPassword":     utils.StaticPassword,
		}

		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("error creating JSON payload: %w", err)
		}

		req, err := http.NewRequest("PUT", argocdEndpoint+"/account/password", bytes.NewBuffer(payloadBytes))
		if err != nil {
			return fmt.Errorf("error creating password update request: %w", err)
		}
		if req != nil {
			req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", argocdSession.Token))
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.Do(req)
		if err != nil {
			return fmt.Errorf("error sending password update request: %w", err)
		}
		defer resp.Body.Close()

		payload = map[string]string{
			"username": "admin",
			"password": utils.StaticPassword,
		}
		payloadBytes, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("error creating JSON payload for verification: %w", err)
		}

		req, err = http.NewRequest("POST", argocdEndpoint+"/session", bytes.NewBuffer(payloadBytes))
		if err != nil {
			return fmt.Errorf("error creating verification request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err = c.Do(req)
		if err != nil {
			return fmt.Errorf("error sending verification request: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != 200 {
			// The password was changed in ArgoCD but the new one does not work,
			// so the Secret must NOT be patched to claim otherwise. Returning
			// nil here used to log "Argocd admin password change succeeded !"
			// and leave `adhar get secrets -p argocd` printing a password that
			// fails to log in, with no error anywhere.
			verifyBody, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("argocd rejected the new admin password on verification: status %d: %s",
				resp.StatusCode, strings.TrimSpace(string(verifyBody)))
		}

		if err := utils.PatchPasswordSecret(ctx, r.Client, r.Config, utils.ArgocdNamespace, utils.ArgocdInitialAdminSecretName, utils.ArgocdAdminName, utils.StaticPassword); err != nil {
			return fmt.Errorf("patching the argocd initial secret failed : %w", err)
		}
		return nil
	}

	// Anything other than a 200 on the FIRST login means the password was never
	// changed. Reporting success here made a failed rotation invisible.
	return fmt.Errorf("argocd session login failed: status %d: %s",
		resp.StatusCode, strings.TrimSpace(string(body)))
}

func (r *AdharPlatformReconciler) applyArgoCDAnnotation(ctx context.Context, obj client.Object, argoCDType, annotationKey, annotationValue string) error {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if _, ok := annotations[annotationKey]; !ok {
		// Annotation absent: apply the full annotation set including the new key
		// so existing annotations stay owned by their original field managers.
		annotations[annotationKey] = annotationValue
		err := utils.ApplyAnnotation(ctx, r.Client, obj, annotations, client.FieldOwner(v1alpha1.FieldManager))
		if err != nil {
			return fmt.Errorf("applying %s refresh annotation for %s: %w", argoCDType, obj.GetName(), err)
		}
		return nil
	}
	// Annotation already present: re-apply only the refresh key.
	a := map[string]string{
		annotationKey: annotationValue,
	}
	err := utils.ApplyAnnotation(ctx, r.Client, obj, a, client.FieldOwner(v1alpha1.FieldManager))
	if err != nil {
		return fmt.Errorf("applying %s refresh annotation for %s: %w", argoCDType, obj.GetName(), err)
	}
	return nil
}

func GetEmbeddedRawInstallResources(name string, templateData any, config v1alpha1.PackageCustomization, scheme *runtime.Scheme) ([][]byte, error) {
	switch name {
	case v1alpha1.ArgoCDPackageName:
		return RawArgocdInstallResources(templateData, config, scheme)
	case v1alpha1.GiteaPackageName:
		return RawGiteaInstallResources(templateData, config, scheme)
	case v1alpha1.GatewayPackageName:
		return RawGatewayInstallResources(templateData, config, scheme)
	case v1alpha1.CiliumPackageName:
		return RawCiliumInstallResources(templateData, config, scheme)
	default:
		return nil, fmt.Errorf("unsupported embedded app name %s", name)
	}
}

// base64Scalar matches a long unbroken base64 run — the shape a Secret's
// `data:` value has. Length alone would be a loose test, which is why
// rewriteEncodedHosts also requires the blob to DECODE to text that actually
// mentions the default host before touching it.
var base64Scalar = regexp.MustCompile(`[A-Za-z0-9+/]{40,}={0,2}`)

// rewriteEncodedHosts applies the staging host rewrite inside base64 values.
//
// `stageStack` rewrites the raw text of every staged file, which reaches
// ConfigMaps, HTTPRoutes and plain `stringData` — but a Secret stores its
// values base64-encoded under `data:`, and the hostname inside is invisible to
// a text replace. Any package that ships configuration that way therefore
// carries `adhar.localtest.me` onto every cloud install.
//
// Found on 2026-10-13: the JupyterHub chart renders its ENTIRE values file
// into `Secret/hub` under `data: values.yaml`. Argo CD reported the app Synced
// and Healthy, the HTTPRoute was correctly `jupyterhub.platform.adhar.io`, and
// the hub still sent every login to
// `https://keycloak.adhar.localtest.me:8443/realms/adhar/...` — a host that
// does not resolve off a laptop. The seeded Git content looked right because
// the package's own values.yaml (which Argo CD does not read) had been
// rewritten; the Secret that is actually applied had not.
//
// Deliberately conservative: a blob is rewritten only when it decodes cleanly,
// is valid UTF-8, and already contains the default host. Anything else — a TLS
// key, a token, a binary — is left exactly as it was.
func rewriteEncodedHosts(s string, rewrite func(string) string) string {
	return base64Scalar.ReplaceAllStringFunc(s, func(blob string) string {
		raw, err := base64.StdEncoding.DecodeString(blob)
		if err != nil || !utf8.Valid(raw) {
			return blob
		}
		decoded := string(raw)
		if !strings.Contains(decoded, globals.DefaultHostName) {
			return blob
		}
		return base64.StdEncoding.EncodeToString([]byte(rewrite(decoded)))
	})
}
