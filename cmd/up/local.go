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

package up

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	stdlog "log"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/controllers"
	"adhar-io/adhar/platform/k8s"
	"adhar-io/adhar/platform/logger"

	"adhar-io/adhar/platform/providers/kind"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcfg "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// LocalOptions holds configuration for local provisioning
type LocalOptions struct {
	Name                      string
	TemplateData              v1alpha1.BuildCustomizationSpec
	RecreateCluster           bool
	DevPassword               bool
	KubeVersion               string
	ExtraPortsMapping         string
	KindConfigPath            string
	KubeConfigPath            string
	ExtraPackages             []string
	RegistryConfig            []string
	PackageCustomizationFiles []string
	NoExit                    bool
	Protocol                  string
	Host                      string
	IngressHost               string
	Port                      string
	PathRouting               bool
	Verbose                   bool
	ProgressUI                bool
	CustomPackageFiles        []string
	CustomPackageDirs         []string
	CustomPackageUrls         []string
	PackageCustomization      map[string]v1alpha1.PackageCustomization
	ExitOnSync                bool
	AppsTimeout               time.Duration
	StackDir                  string
	Scheme                    *runtime.Scheme
	CancelFunc                context.CancelFunc
	InClusterController       bool
	ControllerImage           string
}

// LocalProvisioner handles local development environment creation
type LocalProvisioner struct {
	options *LocalOptions
}

// NewLocalProvisioner creates a new LocalProvisioner
func NewLocalProvisioner(options *LocalOptions) *LocalProvisioner {
	return &LocalProvisioner{options: options}
}

// Provision creates the local development environment end to end: it builds the
// Kind cluster, installs CRDs, configures networking and TLS, starts the
// platform controllers, and creates the AdharPlatform resource that drives
// GitOps reconciliation. It blocks until the manager exits or the context is
// cancelled.
func (lp *LocalProvisioner) Provision(ctx context.Context, args []string) (err error) {
	// Set up the controller-runtime and klog loggers FIRST — before any code
	// path that emits a controller-runtime log (e.g. the Kind cluster reconcile
	// below). Otherwise controller-runtime prints a one-time
	// "log.SetLogger(...) was never called" stack-trace warning.
	// Verbose mode: show all messages. Normal mode: completely silent.
	// klog (client-go, informers) is silenced through the same helper: see
	// helpers.RouteKubernetesLogs for why klog.SetOutput never did it.
	helpers.RouteKubernetesLogs(lp.options.Verbose)

	// A single live checklist tracks the real provisioning stages. Steps 1–3 run
	// here on the CLI and are marked directly; stages 4–8 are owned by the
	// AdharPlatform controller and advanced by polling its status. In --verbose
	// mode the tracker degrades to plain lines so streaming logs stay readable.
	stages := []helpers.StageDef{
		{Label: "Kind cluster", Detail: "local node · Cilium CNI · ports 8443/8080"},
		{Label: "Platform CRDs", Detail: "AdharPlatform · GitRepository · CustomPackage"},
		{Label: "Networking", Detail: "CoreDNS rewrite · platform TLS"},
		{Label: "Cilium & Gateway", Detail: "eBPF CNI + Cilium Gateway API"},
		{Label: "ArgoCD", Detail: "GitOps engine"},
		{Label: "Gitea", Detail: "adhar-controlplane Git server"},
		{Label: "GitOps repos", Detail: "seed packages · environments · templates into Gitea"},
		{Label: "Crossplane", Detail: "control plane + providers"},
		{Label: "GitOps sync - platform stack", Detail: "curated platform apps via ArgoCD"},
	}
	// A cluster about to be created gets a certificate signed by the local CA,
	// and this machine is made to trust that CA (once; macOS and Windows show
	// their own confirmation). Done here, before the checklist owns the terminal.
	if lp.willCreateKindCluster() {
		kind.PrepareLocalTrust(os.Stderr, term.IsTerminal(int(os.Stdin.Fd())), kind.PlatformCertificateSANs(lp.options.TemplateData))
	}

	tracker := helpers.NewStageTracker(os.Stderr, "Provisioning Adhar platform", stages, !lp.options.Verbose)
	// Guard the hand-counted base against someone inserting a stage above it.
	if got := stages[localControllerStageBase].Label; got != "Cilium & Gateway" {
		panic(fmt.Sprintf("localControllerStageBase points at %q, not the first controller-driven stage", got))
	}
	tracker.Start()
	// Finalise the animated block on EVERY return, not just the ones that remember.
	//
	// Several error paths returned without stopping it — including the bootstrap
	// wait timing out, the one a user actually hit. The block was left live, the
	// caller's ERROR line was then written straight to stderr, and because render()
	// repositions by counting the lines it last drew, that write desynchronised the
	// count and orphaned a copy of the whole checklist: two "Provisioning Adhar
	// platform" headers, 18s apart, one of them truncated. Stop is idempotent, so
	// the explicit Fail+Stop calls below still report the failing stage and this
	// only catches what they miss.
	defer tracker.Stop()

	// Warnings and errors scroll ABOVE the checklist; INFO is held back.
	//
	// Nothing may write to the terminal directly while the block is live:
	// render() repositions by counting the lines it last drew, so any other
	// output desynchronised that count and left an orphaned copy of the block
	// behind — the duplicated "Provisioning Adhar platform 0s / 2m56s" pair.
	// Routing the logger through the tracker keeps the block coherent. INFO
	// lines are held (helpers.QuietLog): the checklist already says what is
	// happening, and they are printed under the error only if the run fails.
	//
	// Only in the animated case. With --verbose the tracker already degrades to
	// plain lines, so the logger can write directly and stay in file order.
	if !lp.options.Verbose {
		tw := helpers.NewTrackerWriter(tracker)
		quiet := helpers.NewQuietLog(tw)
		prevLogOut := logger.Output()
		logger.SetOutput(quiet)
		prevStd := stdlog.Writer()
		stdlog.SetOutput(quiet.Hidden())
		defer func() {
			tw.Flush()
			logger.SetOutput(prevLogOut)
			stdlog.SetOutput(prevStd)
			if err != nil {
				// Stop first: printing under a live block orphans a copy of it.
				tracker.Stop()
				fmt.Fprint(os.Stderr, helpers.RenderHeld(quiet.Held()))
			}
		}()
	}

	// Stage 1: Create Kind cluster
	tracker.Activate(0)
	if err := lp.ReconcileKindCluster(ctx, recreateCluster); err != nil {
		tracker.Fail(0)
		tracker.Stop()
		return err
	}
	tracker.Done(0)

	kubeConfig, err := lp.GetKubeConfig()
	if err != nil {
		return err
	}
	kubeClient, err := lp.GetKubeClient(kubeConfig)
	if err != nil {
		return err
	}

	// Stage 2: Install CRDs
	tracker.Activate(1)
	if err := lp.ReconcileCRDs(ctx, kubeClient); err != nil {
		tracker.Fail(1)
		tracker.Stop()
		return err
	}
	tracker.Done(1)

	mgr, err := manager.New(kubeConfig, manager.Options{
		Scheme: lp.options.Scheme,
		Metrics: server.Options{
			BindAddress: "0",
		},
		// SkipNameValidation: this manager is created ONCE PER ENVIRONMENT inside a
		// single `adhar up` process, and controller-runtime's controller-name
		// check is process-GLOBAL, not per-manager.
		//
		// `adhar up -f config.gcp.yaml` with no --env provisions every environment
		// in the file sequentially, so the second one failed outright:
		//   ✖ prod: starting controllers: controller with name adharplatform
		//     already exists. Controller names must be unique to avoid multiple
		//     controllers reporting the same metric.
		// 1 of 3 environments provisioned. The path had never been exercised with
		// more than one environment because every provider config shipped exactly
		// one, so declaring dev/test/prod as the default surfaced it immediately.
		//
		// The check exists solely to stop two controllers registering the same
		// metric — and `Metrics.BindAddress: "0"` above means this manager serves
		// no metrics at all, so there is nothing to collide. The adhar-controlplane manager
		// (cmd/controller) keeps the validation, where it does protect something.
		Controller: ctrlcfg.Controller{SkipNameValidation: ptr.To(true)},
		GracefulShutdownTimeout: func() *time.Duration {
			d := 30 * time.Second
			return &d
		}(),
	})
	if err != nil {
		return fmt.Errorf("creating controller manager: %w", err)
	}

	dir, err := os.MkdirTemp("", fmt.Sprintf("%s-%s-", globals.ProjectName, lp.options.Name))
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	// Stage 3: Setup networking (CoreDNS + self-signed TLS)
	tracker.Activate(2)
	err = kind.SetupCoreDNS(ctx, kubeClient, lp.options.Scheme, lp.options.TemplateData)
	if err != nil {
		tracker.Fail(2)
		tracker.Stop()
		return err
	}
	// A cluster made before its certificate had to carry a name (the
	// `*.<env>.<host>` app routes) is re-issued from the same local CA first;
	// SetupSelfSignedCertificate below only ever creates.
	if err := kind.RefreshLocalPlatformCertificate(ctx, kubeClient, lp.options.TemplateData); err != nil {
		tracker.Fail(2)
		tracker.Stop()
		return err
	}
	cert, err := kind.SetupSelfSignedCertificate(ctx, kubeClient, lp.options.TemplateData)
	if err != nil {
		tracker.Fail(2)
		tracker.Stop()
		return err
	}
	lp.options.TemplateData.SelfSignedCert = string(cert)
	// Volcano's queues sized from the Kind node (design 0025 D17); inert while the
	// volcano package is disabled, which it is in the local profile. A failure to
	// read the node leaves the reference sizing, never a failed `adhar up`.
	// Its warnings are debug-level here: a Kind node is usually below the gang floor,
	// and warning about a scheduler the profile does not run would be noise.
	if sizing, warnings, bErr := batchSchedulerSizing(ctx, kubeClient, nil, nil, nil); bErr == nil {
		for _, w := range warnings {
			logger.Debugf("%s", w)
		}
		withBatchSizing(&lp.options.TemplateData, sizing)
	}
	tracker.Done(2)

	// Stages 4–8: the AdharPlatform controller installs the core components
	// (Cilium → Gateway → ArgoCD → Gitea → Crossplane) and drives the GitOps
	// sync. Activate the first controller-owned stage; the poller advances the
	// rest from the CR status as each component reports Available.
	tracker.Activate(3)
	managerExit := make(chan error)
	if err := lp.RunControllers(ctx, mgr, managerExit, dir); err != nil {
		tracker.Fail(3)
		tracker.Stop()
		return fmt.Errorf("starting controllers: %w", err)
	}

	localBuild := v1alpha1.AdharPlatform{
		ObjectMeta: metav1.ObjectMeta{
			Name:      lp.options.Name,
			Namespace: globals.AdharSystemNamespace,
		},
	}

	cliStartTime := time.Now().Format(time.RFC3339Nano)

	_, err = controllerutil.CreateOrUpdate(ctx, kubeClient, &localBuild, func() error {
		if localBuild.ObjectMeta.Annotations == nil {
			localBuild.ObjectMeta.Annotations = map[string]string{}
		}
		localBuild.ObjectMeta.Annotations[v1alpha1.CliStartTimeAnnotation] = cliStartTime
		localBuild.Spec = v1alpha1.AdharPlatformSpec{
			Provider:           v1alpha1.ProviderKind,
			BuildCustomization: lp.options.TemplateData,
			PackageConfigs: v1alpha1.PackageConfigsSpec{
				Argo: v1alpha1.ArgoPackageConfigSpec{
					Enabled: true,
				},
				EmbeddedArgoApplications: v1alpha1.EmbeddedArgoApplicationsPackageConfigSpec{
					Enabled: true,
				},
				CustomPackageDirs:        lp.options.CustomPackageDirs,
				CustomPackageUrls:        lp.options.CustomPackageUrls,
				CorePackageCustomization: lp.options.PackageCustomization,
			},
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("creating AdharPlatform resource: %w", err)
	}

	// Poll the AdharPlatform status to advance the controller-owned stages as
	// each core component reports Available.
	stopPoll := make(chan struct{})
	// Local checklist: Kind cluster, Platform CRDs, Networking come first, so the
	// controller-driven run starts at index 3.
	appProgress := &syncProgress{}
	go pollPlatformStages(ctx, kubeClient, lp.options.Name, tracker, localControllerStageBase, appProgress, stopPoll)

	// The apps budget is enforced HERE as well as in the controller. The
	// controller checks it once per reconcile, which is fine while reconciles
	// are quick — but on an exhausted machine a pass took ~15 minutes, so a
	// 12-minute budget went unhonoured for over an hour. This watchdog does not
	// depend on reconcile cadence: it starts counting when app convergence
	// first reports progress and cancels the bootstrap when the budget is
	// spent, leaving ArgoCD to finish in the background.
	if lp.options.AppsTimeout > 0 {
		go watchAppsBudget(ctx, kubeClient, lp.options.Name, lp.options.AppsTimeout, appsBudgetPoll, lp.options.CancelFunc, stopPoll)
	}

	finish := func(failed bool) {
		close(stopPoll)
		if failed {
			tracker.Stop()
			return
		}
		// Force-complete any stage the poller hasn't caught yet — the controller
		// shuts down the instant the platform is deployed, which can race the
		// final status read.
		//
		// The GitOps stage gets a caption first: `adhar up` now hands over as soon
		// as the console is serving, so this stage is normally ticked with a tail
		// still converging, and a bare tick next to "26/75" would read as a lie.
		if h, t := appProgress.get(); t > 0 {
			tracker.SetDetail(localControllerStageBase+ControllerStageCount-1, finalGitOpsDetail(h, t))
		}
		for i := localControllerStageBase; i < len(stages); i++ {
			tracker.Done(i)
		}
		tracker.Stop()
	}

	select {
	case mgrErr := <-managerExit:
		// Manager exited on its own — check if it's a real error
		if mgrErr != nil && !isShutdownError(mgrErr) {
			finish(true)
			return mgrErr
		}
	case <-ctx.Done():
		// Context cancelled — controller signalled successful shutdown
		if mgrErr := <-managerExit; mgrErr != nil && !isShutdownError(mgrErr) {
			finish(true)
			return mgrErr
		}
	}

	// The manager has stopped. mgr.Start() returns on the controller's own
	// success shutdown AND on interruption (Ctrl-C / SIGTERM) or an unrecoverable
	// manager error — all of which surface here identically. Verify the GitOps
	// handoff actually happened before declaring success, so an incomplete run
	// fails honestly and resumably instead of printing "Platform ready" over an
	// empty ArgoCD. Uses a fresh context: ctx is already cancelled.
	if err := verifyPlatformProvisioned(context.Background(), kubeClient, lp.options.Name); err != nil {
		finish(true)
		return err
	}
	if err := verifyConsoleReady(context.Background(), kubeClient); err != nil {
		finish(true)
		return err
	}

	finish(false)
	return nil
}

// appsBudgetPoll is how often the watchdog re-reads convergence progress.
const appsBudgetPoll = 15 * time.Second

// convergedGrace is how long the watchdog lets the controller shut itself down
// after every application is green before ending the run itself.
const convergedGrace = 45 * time.Second

// maxWatchdogReadFailures is how many consecutive status reads may fail before
// the watchdog stops waiting. At the 15s poll that is two minutes of an
// unreachable API server, which no longer ends in an indefinite silent wait.
const maxWatchdogReadFailures = 8

// watchAppsBudget cancels the bootstrap once app convergence has had its full
// budget, independently of how often the controller reconciles. It starts the
// clock when the platform first publishes convergence progress, so the
// unbounded foundation phase is never charged against the apps budget.
func watchAppsBudget(ctx context.Context, c client.Client, name string, budget, interval time.Duration, cancel context.CancelFunc, stop <-chan struct{}) {
	defer func() { _ = recover() }()
	if interval <= 0 {
		interval = appsBudgetPoll
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	var started time.Time
	var converged time.Time
	readFailures := 0
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			var lb v1alpha1.AdharPlatform
			if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: globals.AdharSystemNamespace}, &lb); err != nil {
				// A swallowed read error is how this watchdog can stop doing its
				// job in silence: it neither advances the budget clock nor says
				// anything, so a run whose API server has become unreachable
				// waits forever with no output. Tolerate blips, then end the run
				// and say why.
				readFailures++
				if readFailures >= maxWatchdogReadFailures {
					// Through the logger, which the live checklist routes above
					// itself. A write straight to the terminal here moved the
					// cursor under the tracker's feet and orphaned a copy of the
					// whole block — two "Provisioning Adhar Platform" headers, 15s
					// apart, on the 2026-10-09 AWS bring-up.
					logger.Warnf("could not read platform status for %s (%v) — stopping the wait; `adhar up` completes only if adhar-console is Healthy and serving",
						time.Duration(readFailures)*interval, err)
					if cancel != nil {
						cancel()
					}
					return
				}
				continue
			}
			readFailures = 0
			g := lb.Status.GitOps
			if g == nil || g.ApplicationsTotal == 0 {
				continue // convergence has not started; the clock is not running
			}
			if g.ApplicationsHealthy == g.ApplicationsTotal {
				// Converged. The controller normally shuts itself down here, but
				// returning on that assumption is how `adhar up` hung for 31
				// minutes after a fully successful run: every application was
				// green, the status said so, and nothing ever cancelled the
				// context, so the CLI waited on a manager that was never going to
				// stop — with no output at all. Give the controller a grace
				// period to exit on its own, then cancel so the run always ends.
				if converged.IsZero() {
					converged = time.Now()
					continue
				}
				if time.Since(converged) < convergedGrace {
					continue
				}
				if cancel != nil {
					cancel()
				}
				return
			}
			// A regression from green back to pending restarts the grace clock.
			converged = time.Time{}
			if started.IsZero() {
				started = time.Now()
				continue
			}
			if time.Since(started) >= budget {
				logger.Infof("apps budget of %s spent — stopping the wait; `adhar up` completes only if adhar-console is Healthy and serving", budget)
				if cancel != nil {
					cancel()
				}
				return
			}
		}
	}
}

// verifyPlatformProvisioned confirms the bootstrap reached the GitOps handoff.
// The controller sets Status.Gitea.RepositoriesCreated only after it has seeded
// the Gitea repos and (immediately after) applied the platform ApplicationSet —
// so its presence is a reliable "ArgoCD has been seeded" signal, and its absence
// means the run was interrupted or the manager died before that point.
func verifyPlatformProvisioned(ctx context.Context, c client.Client, name string) error {
	// 60s, not 15s. This runs immediately after a full GitOps sync on what may be a
	// single-node cluster sharing one machine with every platform pod, and a busy
	// API server can take a while to answer even a single GET. At 15s a loaded
	// laptop failed the whole run — "bootstrap did not complete … context deadline
	// exceeded" — on a cluster whose repos had been seeded twelve minutes earlier.
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var last error
	unreachable := false
	for {
		var lb v1alpha1.AdharPlatform
		if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: globals.AdharSystemNamespace}, &lb); err != nil {
			last, unreachable = err, true
		} else if lb.Status.Gitea.RepositoriesCreated {
			return nil
		} else {
			last, unreachable = fmt.Errorf("GitOps repositories were not seeded before the controller stopped"), false
		}
		select {
		case <-ctx.Done():
			// Two different outcomes, and conflating them told the user their
			// bootstrap had failed when what actually happened was that a loaded
			// API server stopped answering. Never seeing the resource is NOT
			// evidence the handoff did not happen; being able to read it and
			// finding the flag unset is.
			if unreachable {
				return fmt.Errorf("could not reach the cluster to confirm the GitOps handoff (%v) — "+
					"the platform is most likely fine and ArgoCD keeps converging; check with `adhar get status`", last)
			}
			return fmt.Errorf("bootstrap did not complete (%v) — re-run `adhar up` to resume", last)
		case <-time.After(2 * time.Second):
		}
	}
}

// pollPlatformStages advances the controller-owned stages of the tracker as each
// core component reports Available in the AdharPlatform status. It runs until the
// stop channel closes or the context is cancelled. Marks are idempotent, so it is
// safe for several components to become Available between ticks.
// controllerStages is the run of checklist entries this poll owns, in order:
//
//	gateway, argocd, gitea, repos, crossplane, gitopsSync
//
// `base` is the index of the FIRST of them, because the stages BEFORE them differ
// per path — local has three (Kind cluster, CRDs, networking), a cloud has its own
// (preflight, cluster, cloud integration, kubeconfig) — while everything the
// controller drives is identical on every provider. Passing the base is what lets
// one poller serve both instead of each path growing its own copy.
type controllerStages struct{ base int }

func (c controllerStages) gateway() int    { return c.base }
func (c controllerStages) argocd() int     { return c.base + 1 }
func (c controllerStages) gitea() int      { return c.base + 2 }
func (c controllerStages) repos() int      { return c.base + 3 }
func (c controllerStages) crossplane() int { return c.base + 4 }
func (c controllerStages) gitopsSync() int { return c.base + 5 }

// localControllerStageBase is where the controller-driven stages start on the LOCAL
// checklist: after Kind cluster (0), Platform CRDs (1) and Networking (2).
const localControllerStageBase = 3

// ControllerStageCount is how many checklist entries pollPlatformStages advances,
// so a caller can size its stage list correctly.
const ControllerStageCount = 6

func pollPlatformStages(ctx context.Context, c client.Client, name string, tracker *helpers.StageTracker, base int, progress *syncProgress, stop <-chan struct{}) {
	idx := controllerStages{base: base}
	defer func() { _ = recover() }()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	// Nothing is logged from this poll. Every stage it advances is already named on
	// the checklist, one line each, updated in place — a log line beside every
	// tracker.Done said the same thing twice, once as a tick and once as a
	// timestamped INFO. `adhar up --verbose` is the way to get a narrated run.
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			var pl v1alpha1.AdharPlatform
			if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: globals.AdharSystemNamespace}, &pl); err != nil {
				continue
			}
			st := pl.Status
			// Stage 3 Cilium & Gateway → 4 ArgoCD → 5 Gitea → 6 GitOps repos →
			// 7 Crossplane → 8 GitOps sync (completed after the controller shuts down).
			//
			// The controller sets Status.*.Available on APPLY (not readiness), so
			// gating the ArgoCD/Gitea stages purely on those flags would make them
			// finish instantly and let one stage absorb the others' real cost. To
			// show REAL per-stage time we additionally require the component's
			// Deployment to be Ready before advancing (the flag guards ordering;
			// the Deployment readiness times the stage).
			if st.Gateway.Available && ciliumReady(ctx, c) {
				tracker.Done(idx.gateway())
				tracker.Activate(idx.argocd())
			}
			if st.ArgoCD.Available && deployReady(ctx, c, "argo-cd-argocd-server") {
				tracker.Done(idx.argocd())
				tracker.Activate(idx.gitea())
			}
			if st.Gitea.Available && deployReady(ctx, c, "gitea") {
				tracker.Done(idx.gitea())
				tracker.Activate(idx.repos())
			}
			// Stage 6 GitOps repos: the ~1 min seeding of the packages /
			// environments / templates repos used to be booked under
			// "Crossplane", which merely followed it.
			if st.Gitea.RepositoriesCreated {
				tracker.Done(idx.repos())
				tracker.Activate(idx.crossplane())
			}
			if st.Crossplane.Available {
				tracker.Done(idx.crossplane())
				tracker.Activate(idx.gitopsSync())
			}
			if st.GitOps != nil && st.GitOps.ApplicationsTotal > 0 {
				// The live count goes to the checklist, which rewrites it in place,
				// and to the finaliser, which needs it to caption the tick.
				tracker.SetDetail(idx.gitopsSync(), fmt.Sprintf("%d/%d apps Synced + Healthy",
					st.GitOps.ApplicationsHealthy, st.GitOps.ApplicationsTotal))
				if progress != nil {
					progress.set(st.GitOps.ApplicationsHealthy, st.GitOps.ApplicationsTotal)
				}
			}
		}
	}
}

// deployReady reports whether the named Deployment in adhar-system has a ready,
// available replica — used to time the ArgoCD/Gitea stages by real readiness
// rather than by the controller's apply-time Available flag.
func deployReady(ctx context.Context, c client.Client, name string) bool {
	var d appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: globals.AdharSystemNamespace}, &d); err != nil {
		return false
	}
	return d.Status.ReadyReplicas > 0 && d.Status.AvailableReplicas > 0
}

// ciliumReady reports whether a Cilium agent DaemonSet — the platform's, or a
// cluster's own in any namespace — runs a Ready agent on every node it is
// scheduled to. The "Cilium & Gateway" stage needs it because
// Status.Gateway.Available is set when the Gateway is APPLIED: on the first GKE
// run the stage ticked after 4m with ZERO Cilium pods (GKE had refused every
// one of them for want of a critical-pods quota) and the checklist carried on
// as though the cluster had a network. A DaemonSet with nothing scheduled yet
// is not ready either: that is exactly the failure that hid.
func ciliumReady(ctx context.Context, c client.Client) bool {
	var list appsv1.DaemonSetList
	if err := c.List(ctx, &list, client.MatchingLabels{"k8s-app": "cilium"}); err != nil {
		return false
	}
	for _, ds := range list.Items {
		if ds.Name != "cilium" {
			continue
		}
		s := ds.Status
		if s.DesiredNumberScheduled > 0 && s.NumberReady == s.DesiredNumberScheduled {
			return true
		}
	}
	return false
}

// isShutdownError returns true for errors that are expected during graceful shutdown
func isShutdownError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return err == context.Canceled ||
		strings.Contains(msg, "context canceled") ||
		strings.Contains(msg, "grace period") ||
		strings.Contains(msg, "context deadline exceeded")
}

// createLocalDevelopmentCluster creates a local Kind cluster using the LocalProvisioner
func createLocalDevelopmentCluster(ctx context.Context, cmd *cobra.Command, args []string, ctxCancel context.CancelFunc) error {
	// Get kubeconfig path
	kubeConfigPath := filepath.Join(homedir.HomeDir(), ".kube", "config")

	protocol = strings.ToLower(protocol)
	host = strings.ToLower(host)
	if ingressHost == "" {
		ingressHost = host
	}

	// Validate arguments and set up build configuration
	if err := validate(); err != nil {
		return err
	}
	kindVersion, err := localKindVersion(ctx, globals.DefaultClusterName)
	if err != nil {
		return err
	}

	var localFiles []string
	var localDirs []string
	var remotePaths []string

	if len(extraPackages) > 0 {
		r, f, d, pErr := helpers.ParsePackageStrings(extraPackages)
		if pErr != nil {
			return pErr
		}
		localFiles = f
		localDirs = d
		remotePaths = r
	}

	o := make(map[string]v1alpha1.PackageCustomization)
	for i := range packageCustomizationFiles {
		c, pErr := getPackageCustomFile(packageCustomizationFiles[i])
		if pErr != nil {
			return pErr
		}
		o[c.Name] = c
	}

	// Check if no-exit flag is set (defined in up.go)
	noExit, _ := cmd.Flags().GetBool("no-exit")
	exitOnSync := true // Exit after ApplicationSet is applied, GitOps will continue via ArgoCD
	if cmd.Flags().Changed("no-exit") {
		exitOnSync = !noExit
	}

	// The in-process (--no-exit) and adhar-controlplane controller managers would both
	// reconcile the same AdharPlatform without sharing leader election.
	if inClusterController && !exitOnSync {
		return fmt.Errorf("--in-cluster cannot be combined with --no-exit: only one controller manager may reconcile the platform")
	}

	// If registry-config is unset we pass nil
	// If registry-config is change (--registry-config=foo) we pass the new value
	// If registry-config is set but unchanged (--registry-confg) we pass ""
	maybeRegistryConfig := []string{}
	if cmd.Flags().Changed("registry-config") {
		maybeRegistryConfig = registryConfig
	}

	// The platform stack: a directory named with -p or $ADHAR_STACK_DIR,
	// otherwise the stack built into the binary.
	stackSource, err := resolveStack()
	if err != nil {
		return err
	}
	absStackDir := stackSource.Dir

	// Create LocalProvisioner with options
	options := &LocalOptions{
		Name:                      globals.DefaultClusterName,
		RecreateCluster:           recreateCluster,
		KubeConfigPath:            kubeConfigPath,
		DevPassword:               devPassword,
		KubeVersion:               kindVersion,
		ExtraPortsMapping:         extraPortsMapping,
		KindConfigPath:            kindConfigPath,
		ExtraPackages:             extraPackages,
		RegistryConfig:            maybeRegistryConfig,
		PackageCustomizationFiles: packageCustomizationFiles,
		NoExit:                    exitOnSync,
		Protocol:                  protocol,
		Host:                      host,
		IngressHost:               ingressHost,
		Port:                      port,
		PathRouting:               pathRouting,
		Verbose:                   verbose,
		ProgressUI:                true,
		CustomPackageFiles:        localFiles,
		CustomPackageDirs:         localDirs,
		CustomPackageUrls:         remotePaths,
		ExitOnSync:                exitOnSync,
		AppsTimeout:               appsTimeout,
		StackDir:                  absStackDir,
		PackageCustomization:      o,
		Scheme:                    k8s.GetScheme(),
		CancelFunc:                ctxCancel,
		InClusterController:       inClusterController,
		ControllerImage:           controllerImage,
		TemplateData: v1alpha1.BuildCustomizationSpec{
			Protocol:       protocol,
			Host:           host,
			IngressHost:    ingressHost,
			Port:           port,
			UsePathRouting: pathRouting,
			StaticPassword: devPassword,
			EnableHAMode:   haMode,
		},
	}
	// Derive PortSuffix (":8443" locally) for uniform host/port templating.
	options.TemplateData.Normalize()

	provisioner := NewLocalProvisioner(options)

	// If dry run, show what would be provisioned
	if dryRun {
		// Create a simple env config for dry run display
		envConfig := &config.ResolvedEnvironmentConfig{
			Name:             globals.DefaultClusterName,
			ResolvedProvider: "kind",
			ResolvedRegion:   "local",
			ResolvedType:     config.EnvironmentTypeNonProduction,
			ResolvedClusterConfig: []config.KeyValueConfig{
				{Key: "kubeVersion", Value: kindVersion},
				{Key: "controlPlaneReplicas", Value: "1"},
				{Key: "workerReplicas", Value: "0"},
			},
			GlobalSettings: &config.GlobalSettings{
				AdharContext: "provider-mode",
				DefaultHost:  globals.DefaultHostName,
				EnableHAMode: haMode,
				Email:        "admin@" + globals.DefaultHostName,
			},
		}
		return showLocalDryRunInfo(envConfig)
	}

	// No "Starting …" log line: the provisioning checklist that follows names
	// every stage as it runs, and the sign-off reports the result. A timestamped
	// INFO record either side is duplication.

	// Use the LocalProvisioner to create the complete environment
	if err := provisioner.Provision(ctx, args); err != nil {
		logger.Error("Local cluster provisioning failed", err, map[string]interface{}{
			"cluster":  globals.DefaultClusterName,
			"provider": "kind",
		})
		return fmt.Errorf("failed to provision local development cluster: %w", err)
	}

	// Hand reconciliation over to an adhar-controlplane manager so the platform keeps
	// self-healing after this process exits. Runs on a fresh context: the
	// provisioning context is already cancelled by the controller's shutdown.
	if options.InClusterController {
		if err := installInClusterController(provisioner); err != nil {
			return fmt.Errorf("installing adhar-controlplane controller manager: %w", err)
		}
		logger.InfoWithFields("In-cluster controller manager installed", map[string]interface{}{
			"deployment": "adhar-controller-manager",
			"namespace":  globals.AdharSystemNamespace,
		})
	}

	// Check if the context has been cancelled
	if cmd.Context().Err() != nil {
		// A cancelled context on this path IS the success path: the controller
		// signalled that provisioning finished. printSuccessMsg says so, so
		// saying it again as a timestamped INFO line is noise.
		printSuccessMsg()
		return nil
	}

	// Print success message
	printSuccessMsg()

	return nil
}

func showLocalDryRunInfo(envConfig *config.ResolvedEnvironmentConfig) error {
	helpers.Printf("\n%s\n", helpers.BoldStyle.Render("▸ Dry Run - Local Development Preview"))
	helpers.Printf("┌─────────────────────────────────────────────┐\n")
	helpers.Printf("│ Environment: %-30s │\n", envConfig.Name)
	helpers.Printf("│ Provider:    %-30s │\n", envConfig.ResolvedProvider)
	helpers.Printf("│ Region:      %-30s │\n", envConfig.ResolvedRegion)
	helpers.Printf("│ Type:        %-30s │\n", envConfig.ResolvedType)
	helpers.Printf("└─────────────────────────────────────────────┘\n")

	helpers.Printf("\nPlatform Configuration:\n")
	fmt.Printf("  Host:        %s\n", envConfig.GlobalSettings.DefaultHost)
	// Protocol/Port/PathRouting are not in envConfig directly for local dry-run; show sensible defaults
	fmt.Printf("  Protocol:    https\n")
	fmt.Printf("  Port:        8443\n")
	fmt.Printf("  Path Routing: %v\n", true)

	if len(envConfig.ResolvedClusterConfig) > 0 {
		helpers.Printf("\nKind Cluster Configuration:\n")
		for _, cfg := range envConfig.ResolvedClusterConfig {
			switch cfg.Key {
			case "kubeVersion":
				fmt.Printf("  Kubernetes Version: %s\n", cfg.Value)
			case "extraPorts":
				fmt.Printf("  Extra Ports: %s\n", cfg.Value)
			case "configPath":
				fmt.Printf("  Config Path: %s\n", cfg.Value)
			default:
				fmt.Printf("  %s: %s\n", cfg.Key, cfg.Value)
			}
		}
	}

	helpers.Printf("\nCore Services:\n")
	fmt.Printf("  ArgoCD:      true\n")
	fmt.Printf("  Gitea:       true\n")
	fmt.Printf("  Gateway:     true\n")
	fmt.Printf("  Cilium:      true\n")

	if len(envConfig.ResolvedClusterConfig) > 0 {
		helpers.Printf("\nKind Cluster Configuration:\n")
		for _, cfg := range envConfig.ResolvedClusterConfig {
			switch cfg.Key {
			case "kubeVersion":
				fmt.Printf("  Kubernetes Version: %s\n", cfg.Value)
			case "extraPorts":
				fmt.Printf("  Extra Ports: %s\n", cfg.Value)
			case "configPath":
				fmt.Printf("  Config Path: %s\n", cfg.Value)
			default:
				fmt.Printf("  %s: %s\n", cfg.Key, cfg.Value)
			}
		}
	}

	helpers.Printf("\n%s\n", helpers.CodeStyle.Render("No changes will be made in dry-run mode"))
	return nil
}

// printSuccessMsg prints the polished end-of-run panel for the local cluster:
// a "ready" header, a bordered table of access URLs, and the key command hints.
func printSuccessMsg() {
	// Every UI is served on its own subdomain (<app>.<host>), covered by the
	// platform wildcard cert and resolved adhar-controlplane via CoreDNS.
	sub := func(name string) string {
		if behindProxy() {
			return fmt.Sprintf("https://%s.%s", name, host)
		}
		return fmt.Sprintf("%s://%s.%s:%s", protocol, name, host, port)
	}

	access := [][2]string{
		{"Console", sub("console")},
		{"ArgoCD", sub("argocd")},
		{"Gitea", sub("gitea")},
		{"Keycloak", sub("keycloak")},
		{"Grafana", sub("grafana")},
		{"Headlamp", sub("headlamp")},
		{"Hubble", sub("hubble")},
	}
	steps := [][2]string{
		{"adhar get secrets", "view service credentials"},
		{"adhar get status", "check platform health"},
		{"adhar down", "tear the local cluster down"},
	}

	fmt.Println(helpers.RenderReadyPanel(access, steps))
	fmt.Println()
}

// installInClusterController deploys the controller manager Deployment (and its
// RBAC) into the cluster so reconciliation continues after the CLI exits. It
// uses a fresh context because the provisioning context is cancelled once the
// in-process controller shuts down.
func installInClusterController(b *LocalProvisioner) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	kubeConfig, err := b.GetKubeConfig()
	if err != nil {
		return err
	}
	kubeClient, err := b.GetKubeClient(kubeConfig)
	if err != nil {
		return err
	}

	return controllers.EnsureControllerManager(ctx, kubeClient, controllers.ManagerConfig{
		Image:        b.controllerImage(),
		Namespace:    globals.AdharSystemNamespace,
		PlatformName: b.options.Name,
	})
}

// behindProxy checks if we are in codespaces
func behindProxy() bool {
	// check if we are in codespaces: https://docs.github.com/en/codespaces/developing-in-a-codespace
	_, ok := os.LookupEnv("CODESPACES")
	return ok
}

// localKindVersion is the Kubernetes version the local Kind cluster boots
// (--kube-version, default globals.DefaultKubernetesVersion) as a kindest/node
// tag. When the cluster is about to be CREATED (none exists, or --recreate) a
// version with no published node image is handled here, before the
// certificate trust, the registry caches or the checklist start. An existing
// cluster keeps running whatever it runs.
//
// An EXPLICIT --kube-version with no node image is refused: the operator asked
// for that version. The DEFAULT is different. It moves to a new Kubernetes
// minor the day it ships, and Kind publishes the node image some time later,
// so refusing it made every plain `adhar up` fail — CI's e2e included, on
// every commit after the 1.38 default landed (2026-12-17). The default
// therefore runs the newest node image Kind HAS published and moves to the
// default itself as soon as its image appears, with nothing to change. Only
// at debug level: nothing is for the operator to do, and a warning on every
// local `adhar up` until Kind publishes was noise (removed 2026-12-24).
func localKindVersion(ctx context.Context, name string) (string, error) {
	v, err := kind.NodeVersion(kubeVersion)
	if err != nil {
		return "", err
	}
	if !recreateCluster {
		if exists, err := kindClusterExists(name); err == nil && exists {
			return v, nil
		}
	}
	resolved, err := ensureKindNodeImage(ctx, v)
	if err == nil || kubeVersionExplicit {
		return resolved, err
	}
	newest := newestKindNodeVersion(ctx)
	if newest == "" || newest == v {
		return "", err
	}
	logger.Debugf("Kind has no node image for Kubernetes %s (the default) yet; using %s, the newest it has", v, newest)
	return newest, nil
}

// ensureKindNodeImage, newestKindNodeVersion and kindClusterExists are
// variables so tests need neither Docker Hub nor a container runtime.
var (
	ensureKindNodeImage   = kind.EnsureNodeImage
	newestKindNodeVersion = kind.NewestPublishedNodeVersion
)

// kindClusterExists reports whether the named Kind cluster exists.
var kindClusterExists = func(name string) (bool, error) {
	c, err := kind.NewCluster(name, "", "", "", "", nil, v1alpha1.BuildCustomizationSpec{})
	if err != nil {
		return false, err
	}
	return c.Exists()
}

// validate validates the up command arguments
func validate() error {

	// Add check for host
	if host == "" {
		return fmt.Errorf("host cannot be empty")
	}

	_, err := url.Parse(fmt.Sprintf("%s://%s:%s", protocol, host, port))
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}

	for i := range packageCustomizationFiles {
		_, pErr := getPackageCustomFile(packageCustomizationFiles[i])
		if pErr != nil {
			return pErr
		}
	}

	_, _, _, err = helpers.ParsePackageStrings(extraPackages)
	return err
}

func getPackageCustomFile(input string) (v1alpha1.PackageCustomization, error) {
	// the format should be `<package-name>:<path-to-file>`
	s := strings.Split(input, ":")
	if len(s) != 2 {
		return v1alpha1.PackageCustomization{}, fmt.Errorf("ensure %s is formatted as <package-name>:<path-to-file>", input)
	}

	paths, err := helpers.GetAbsFilePaths([]string{s[1]}, false)
	if err != nil {
		return v1alpha1.PackageCustomization{}, err
	}

	err = helpers.ValidateKubernetesYamlFile(paths[0])
	if err != nil {
		return v1alpha1.PackageCustomization{}, err
	}

	corePkgs := map[string]struct{}{v1alpha1.ArgoCDPackageName: {}, v1alpha1.GiteaPackageName: {}, v1alpha1.GatewayPackageName: {}}
	name := s[0]
	_, ok := corePkgs[name]
	if !ok {
		return v1alpha1.PackageCustomization{}, fmt.Errorf("customization for %s not supported", name)
	}
	return v1alpha1.PackageCustomization{
		Name:     name,
		FilePath: paths[0],
	}, nil
}

// willCreateKindCluster reports whether ReconcileKindCluster is about to create
// the Kind cluster (recreate, or none exists). An error answers false: the
// question only decides whether to set up local certificate trust.
func (lp *LocalProvisioner) willCreateKindCluster() bool {
	if recreateCluster {
		return true
	}
	c, err := kind.NewCluster(lp.options.Name, lp.options.KubeVersion, lp.options.KubeConfigPath, lp.options.KindConfigPath, lp.options.ExtraPortsMapping, lp.options.RegistryConfig, lp.options.TemplateData)
	if err != nil {
		return false
	}
	exists, err := c.Exists()
	return err == nil && !exists
}

// ReconcileKindCluster creates (or recreates) the Kind cluster for local
// development and exports its kubeconfig.
func (b *LocalProvisioner) ReconcileKindCluster(ctx context.Context, recreateCluster bool) error {
	// Initialize Kind Cluster
	cluster, err := kind.NewCluster(b.options.Name, b.options.KubeVersion, b.options.KubeConfigPath, b.options.KindConfigPath, b.options.ExtraPortsMapping, b.options.RegistryConfig, b.options.TemplateData)
	if err != nil {
		logger.Error("Error Creating kind cluster", err, map[string]interface{}{})
		return err
	}

	// Build Kind cluster
	if err := cluster.Reconcile(ctx, recreateCluster); err != nil {
		logger.Error("Error starting kind cluster", err, map[string]interface{}{})
		return err
	}

	// Create Kube Config for Kind cluster
	if err := cluster.ExportKubeConfig(b.options.Name, false); err != nil {
		logger.Error("Error exporting kubeconfig from kind cluster", err, map[string]interface{}{})
		return err
	}
	return nil
}

// GetKubeConfig builds a REST config from the provisioner's kubeconfig path.
func (b *LocalProvisioner) GetKubeConfig() (*rest.Config, error) {
	kubeConfig, err := clientcmd.BuildConfigFromFlags("", b.options.KubeConfigPath)
	if err != nil {
		logger.Error("Error building kubeconfig from kind cluster", err, map[string]interface{}{})
		return nil, err
	}
	return kubeConfig, nil
}

// GetKubeClient creates a controller-runtime client from the given REST config
// using the provisioner's scheme.
func (b *LocalProvisioner) GetKubeClient(kubeConfig *rest.Config) (client.Client, error) {
	kubeClient, err := client.New(kubeConfig, client.Options{Scheme: b.options.Scheme})
	if err != nil {
		logger.Error("Error creating kubernetes client", err, map[string]interface{}{})
		return nil, err
	}
	return kubeClient, nil
}

// ReconcileCRDs installs the platform CRDs (AdharPlatform, GitRepository,
// CustomPackage) into the cluster.
func (b *LocalProvisioner) ReconcileCRDs(ctx context.Context, kubeClient client.Client) error {
	// Ensure idpbuilder CRDs
	if err := controllers.EnsureCRDs(ctx, b.options.Scheme, kubeClient, b.options.TemplateData); err != nil {
		logger.Error("Error creating idpbuilder CRDs", err, map[string]interface{}{})
		return err
	}
	return nil
}

// controllerImage is the image the in-cluster manager runs: --controller-image,
// else the release matching this CLI build. One rule for the Deployment and for
// the workflow steps seeded before it exists (seedPlatformImage).
func (b *LocalProvisioner) controllerImage() string {
	if b.options.ControllerImage != "" {
		return b.options.ControllerImage
	}
	return defaultControllerImage()
}

// RunControllers starts the platform controllers on the given manager, signalling
// completion or errors over exitCh.
func (b *LocalProvisioner) RunControllers(ctx context.Context, mgr manager.Manager, exitCh chan error, tmpDir string) error {
	// The stack is seeded by this in-process manager, before
	// installInClusterController creates the Deployment, so the catalogue's
	// workflow steps are told now which image that Deployment will run.
	seedPlatformImage(b.controllerImage())
	return controllers.RunControllers(ctx, mgr, exitCh, b.options.CancelFunc, b.options.ExitOnSync, b.options.AppsTimeout, b.options.TemplateData, tmpDir, b.options.StackDir)
}

func (b *LocalProvisioner) isCompatible(ctx context.Context, kubeClient client.Client) (bool, error) {
	localBuild := v1alpha1.AdharPlatform{
		ObjectMeta: metav1.ObjectMeta{
			Name:      b.options.Name,
			Namespace: globals.AdharSystemNamespace,
		},
	}

	err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&localBuild), &localBuild)
	if err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}

	ok := isBuildCustomizationSpecEqual(b.options.TemplateData, localBuild.Spec.BuildCustomization)

	if ok {
		return ok, nil
	}

	existing, given := localBuild.Spec.BuildCustomization, b.options.TemplateData
	existing.SelfSignedCert = ""
	given.SelfSignedCert = ""

	return false, fmt.Errorf("provided command flags and existing configurations are incompatible. please recreate the cluster. "+
		"existing: %+v, given: %+v",
		existing, given)
}

func isBuildCustomizationSpecEqual(s1, s2 v1alpha1.BuildCustomizationSpec) bool {
	// probably ok to use cmp.Equal but keeping it simple for now
	return s1.Protocol == s2.Protocol &&
		s1.Host == s2.Host &&
		s1.IngressHost == s2.IngressHost &&
		s1.Port == s2.Port &&
		s1.UsePathRouting == s2.UsePathRouting &&
		s1.SelfSignedCert == s2.SelfSignedCert &&
		s1.StaticPassword == s2.StaticPassword &&
		s1.EnableHAMode == s2.EnableHAMode
}
