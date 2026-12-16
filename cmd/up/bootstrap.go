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
	"io"
	stdlog "log"
	"os"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/stdr"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcfg "sigs.k8s.io/controller-runtime/pkg/config"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/cmd/version"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/controllers"
	"adhar-io/adhar/platform/domain"
	"adhar-io/adhar/platform/k8s"
	"adhar-io/adhar/platform/logger"
	pfactory "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/providers/kind"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// k8sClientFromConfig builds a controller-runtime client for the given REST
// config and scheme.
func k8sClientFromConfig(restConfig *rest.Config, scheme *runtime.Scheme) (client.Client, error) {
	kubeClient, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("creating kubernetes client: %w", err)
	}
	return kubeClient, nil
}

// defaultControllerImage is the released adhar image matching this CLI build.
// The rule lives in cmd/helpers so `adhar upgrade` applies the same one.
func defaultControllerImage() string {
	return helpers.DefaultControllerImage(version.Version)
}

// providerNameToEnvironmentProvider maps a resolved provider string from the
// config to the AdharPlatform API enum.
func providerNameToEnvironmentProvider(name string) v1alpha1.EnvironmentProvider {
	switch name {
	case "aws", "eks":
		return v1alpha1.ProviderAWS
	case "azure", "aks":
		return v1alpha1.ProviderAzure
	case "gcp", "gke":
		return v1alpha1.ProviderGKE
	case "digitalocean", "do", "doks":
		return v1alpha1.ProviderDO
	case "civo":
		return v1alpha1.ProviderCivo
	case "kind":
		return v1alpha1.ProviderKind
	default:
		return v1alpha1.ProviderCustom
	}
}

// bootstrapPlatformOnCluster runs the same controller-driven bootstrap used for
// local Kind clusters against a provisioned cloud or on-prem cluster: platform
// CRDs, TLS secret, the AdharPlatform resource (which drives Cilium → Gateway →
// ArgoCD → Gitea → Crossplane and the GitOps stack), and finally the adhar-controlplane
// controller manager for continuous reconciliation once the CLI exits.
// tracker is the caller's checklist. It owns stages 0-1 (preflight, cluster); this
// function owns stage 2 (kubeconfig/TLS) and hands the rest to pollPlatformStages,
// exactly as the local path does.
func bootstrapPlatformOnCluster(ctx context.Context, result *pfactory.ProvisionResult, envConfig *config.ResolvedEnvironmentConfig, cfg *config.Config, tracker *helpers.StageTracker) error {
	// The checklist is titled with the environment and every stage below belongs to
	// this bootstrap, so announcing it is a duplicate of the whole display.
	logger.Debugf("Bootstrapping Adhar platform on cluster %s", result.Cluster.ID)

	// Retrieve and materialize the kubeconfig. The controller's GitOps repo
	// seeding shells out to kubectl, so KUBECONFIG must point at this cluster
	// for the duration of the bootstrap.
	kubeconfigStr, err := result.Provider.GetKubeconfig(ctx, result.Cluster.ID)
	if err != nil {
		return fmt.Errorf("retrieving kubeconfig for cluster %s: %w", result.Cluster.ID, err)
	}

	// Persist the kubeconfig next to the cluster's SSH key and merge it into the
	// user's default kubeconfig (context adhar-<name>, made current) so kubectl
	// and `adhar get secrets` work right after `adhar up` on the machine that
	// ran it — no manual fetch from the control plane.
	clusterName := result.Cluster.Name
	if clusterName == "" {
		clusterName = result.Cluster.ID
	}
	if kcPath, kcCtx, perr := persistClusterKubeconfig(clusterName, kubeconfigStr); perr != nil {
		logger.Warnf("Kubeconfig saved to %s, but merging into the default kubeconfig failed: %v", kcPath, perr)
	} else {
		// The success panel names the context and the standalone copy's path under
		// "Next steps", which is where someone looks for it. In-flight it goes on the
		// Kubeconfig stage instead of into the log.
		logger.Debugf("Kubeconfig saved to %s and merged as context %q (now current)", kcPath, kcCtx)
		if tracker != nil {
			tracker.SetDetail(2, "context "+kcCtx)
		}
	}

	kubeconfigFile, err := os.CreateTemp("", "adhar-kubeconfig-")
	if err != nil {
		return fmt.Errorf("creating kubeconfig temp file: %w", err)
	}
	defer os.Remove(kubeconfigFile.Name())
	if _, err := kubeconfigFile.WriteString(kubeconfigStr); err != nil {
		return fmt.Errorf("writing kubeconfig: %w", err)
	}
	if err := kubeconfigFile.Close(); err != nil {
		return fmt.Errorf("closing kubeconfig file: %w", err)
	}
	prevKubeconfig, hadPrev := os.LookupEnv("KUBECONFIG")
	os.Setenv("KUBECONFIG", kubeconfigFile.Name())
	defer func() {
		if hadPrev {
			os.Setenv("KUBECONFIG", prevKubeconfig)
		} else {
			os.Unsetenv("KUBECONFIG")
		}
	}()

	restConfig, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeconfigStr))
	if err != nil {
		return fmt.Errorf("building REST config from kubeconfig: %w", err)
	}

	// The cluster's API server has to ANSWER before anything else is attempted.
	//
	// A cloud saying "ready" is bookkeeping, not a health check. Civo's API
	// reported a managed cluster ACTIVE with ready=true while nothing listened on
	// its endpoint: the master node answered ping and SSH, port 6443 was dark,
	// and `adhar up` sat for twenty minutes in a later stage with no message
	// naming the cause (2026-10-07). Measured here, that is one clear failure in
	// a couple of minutes instead.
	if err := waitForClusterAPI(ctx, restConfig, tracker); err != nil {
		return err
	}

	scheme := k8s.GetScheme()
	kubeClient, err := k8sClientFromConfig(restConfig, scheme)
	if err != nil {
		return err
	}

	// The models node pool: the NVIDIA device plugin where the cloud gives a
	// GPU pool none. Applied now so its pod starts with the CNI (models_node.go).
	modelPlan := result.ModelPool
	modelsClusterMode, _ := pfactory.EnvironmentClusterMode(envConfig)
	prepareModelPool(ctx, kubeClient, modelPlan, envProviderName(envConfig), modelsClusterMode)

	// controller-runtime/klog loggers, as in the local path: verbose shows the
	// bootstrap controller's progress (essential when a cloud bootstrap stalls),
	// otherwise stay silent instead of printing the "log.SetLogger(...) was
	// never called" stack trace.
	if verbose {
		stdr.SetVerbosity(1)
		ctrl.SetLogger(stdr.New(stdlog.New(os.Stderr, "", stdlog.LstdFlags)))
	} else {
		ctrl.SetLogger(logr.Discard())
		klog.SetOutput(io.Discard)
	}

	// Build customization: production edges terminate TLS on 443; HA rendering
	// follows the enableHAMode global (roadmap P1.2).
	host := globals.DefaultHostName
	enableHA := false
	if cfg != nil && cfg.GlobalSettings.DefaultHost != "" {
		host = cfg.GlobalSettings.DefaultHost
	}
	if cfg != nil {
		enableHA = cfg.GlobalSettings.EnableHAMode
	}
	if envConfig != nil && envConfig.GlobalSettings != nil {
		enableHA = envConfig.GlobalSettings.EnableHAMode
		if envConfig.GlobalSettings.DefaultHost != "" {
			host = envConfig.GlobalSettings.DefaultHost
		}
	}
	// Platform CR name defaults to `adhar` across local and production flows.
	// Environment names identify namespaces / cluster instances, not the
	// AdharPlatform object itself.
	platformName := globals.DefaultClusterName
	providerName := ""
	if envConfig != nil {
		providerName = envConfig.ResolvedProvider
	}
	email := ""
	if cfg != nil {
		email = cfg.GlobalSettings.Email
	}
	// Edge DNS/TLS: derived from the cloud provider (or globalSettings.dnsProvider)
	// so external-dns publishes the platform zone and cert-manager issues the
	// *.<host> wildcard — only for a real domain; the default host stays local-only.
	dnsProvider := ""
	dnsProject := ""
	dnsRegion := ""
	var azSub, azTenant, azClient, azRG string
	if host != globals.DefaultHostName {
		dnsProvider = resolveDNSProvider(cfg, providerName)
		dnsProject = resolveDNSProject(cfg, dnsProvider)
		// cert-manager's azureDNS solver needs these inline or it rejects the
		// ClusterIssuer outright — see resolveAzureDNSIdentifiers.
		azSub, azTenant, azClient, azRG = resolveAzureDNSIdentifiers(cfg, dnsProvider)
		// …and its route53 solver needs a region, or the Challenge never even
		// reaches Route 53. See BuildCustomizationSpec.DNSRegion.
		dnsRegion = resolveDNSRegion(cfg, dnsProvider)
	}
	templateData := v1alpha1.BuildCustomizationSpec{
		Protocol:     "https",
		Host:         host,
		IngressHost:  host,
		Port:         "443",
		EnableHAMode: enableHA,
		ClusterName:  platformName,
		Email:        email,
		DNSProvider:  dnsProvider,
		DNSProject:   dnsProject,

		DNSAzureSubscriptionID: azSub,
		DNSAzureTenantID:       azTenant,
		DNSAzureClientID:       azClient,
		DNSAzureResourceGroup:  azRG,
		DNSRegion:              dnsRegion,
	}
	// Derive PortSuffix ("" for the standard 443 behind a cloud LB) so foundation
	// manifests render clean URLs/issuers with no hardcoded host or port.
	templateData.Normalize()

	// Install platform CRDs.
	if err := controllers.EnsureCRDs(ctx, scheme, kubeClient, templateData); err != nil {
		return fmt.Errorf("installing platform CRDs: %w", err)
	}

	// Self-signed certificate as the initial Gateway TLS material; the
	// production edge (cert-manager ClusterIssuer) replaces it when configured.
	// The edge certificate is a property of the DOMAIN, not of this cluster.
	// Restore the one an earlier cluster was issued (saved by `adhar down` and
	// by the end of `adhar up`) BEFORE the self-signed bootstrap below, so
	// cert-manager adopts it and orders nothing: Let's Encrypt allows five
	// certificates per exact name set per week, and a fresh cluster per run
	// exhausted that (2026-10-17). See platform/domain/edgecert.go.
	if dnsProvider != "" {
		if ec, rErr := domain.RestoreEdgeCertificate(ctx, kubeClient, host, []string{"*." + host}); rErr != nil {
			logger.Warnf("Could not reuse the cached edge certificate for %s: %v", host, rErr)
		} else if ec != nil {
			logger.Infof("● Reusing the %s certificate for *.%s issued earlier (valid until %s); no new ACME order", ec.Issuer, host, ec.NotAfter.UTC().Format("2006-01-02"))
		}
	}
	cert, err := kind.SetupSelfSignedCertificate(ctx, kubeClient, templateData)
	if err != nil {
		return fmt.Errorf("setting up TLS certificate: %w", err)
	}
	templateData.SelfSignedCert = string(cert)

	// DNS provider credentials for external-dns and cert-manager DNS-01, from
	// the provider config/environment into the cluster only (never Git).
	if dnsProvider != "" {
		var pc *config.ConfigProviderConfig
		if cfg != nil {
			if v, ok := cfg.Providers[providerName]; ok {
				pc = &v
			}
		}
		if err := ensureEdgeDNSSecret(ctx, kubeClient, dnsProvider, pc); err != nil {
			return fmt.Errorf("configuring edge DNS (%s): %w", dnsProvider, err)
		}
		// The zone came from the config the operator just passed, and a FAILURE to
		// configure edge DNS is reported separately (tlsBlocker, printed with the
		// success panel) — so confirming the happy path here told them only what
		// they had already written down.
		logger.Debugf("Edge DNS configured: provider=%s zone=%s issuer=%s", dnsProvider, host, templateData.ACMEIssuer())
		// Not a warning: an environment whose name repeats the host's first label
		// (host dev.adhar.io, environment dev) gets no `*.dev.dev.<zone>` listener,
		// but its applications are routed as `<app>-dev.<host>` under the host's own
		// wildcard (platformRouteHost), so they stay publicly reachable with a
		// trusted certificate. Nothing is for the operator to fix.
		for _, env := range templateData.SkippedRouteEnvironments() {
			logger.Debugf("Environment %q shares the host's first label (%s): no *.%s.%s listener; its applications are routed as <app>-%s.%s",
				env, host, env, host, env, host)
		}

		// Say so NOW if a publicly trusted certificate cannot be issued. Without
		// this the ACME order simply goes to "invalid", the Gateway keeps serving
		// the self-signed fallback, and nothing in the bootstrap output mentions
		// it — the first symptom is a browser warning, or an adhar-controlplane client
		// rejecting the certificate hours later, with no obvious connection to
		// DNS. The platform still comes up: the fallback covers the configured
		// host, and cert-manager upgrades to Let's Encrypt on its own once the
		// blocker below is cleared.
		if templateData.HasDNS01() {
			if b := checkACMEDNS01Ready(ctx, host, dnsProvider); b != nil {
				// Recorded, NOT logged here. printEdgeDNSBlocker reports the same
				// Reason and Fix — verbatim, plus what to expect meanwhile — at the
				// very end, on both provisioning paths, which is where someone
				// actually reads it. Warning here as well printed three dense lines
				// (one of them a full paragraph of registrar instructions) in the
				// middle of the bootstrap, minutes before the summary repeated them.
				//
				// The original reason for warning early was that a mid-run warning
				// gets lost; the fix for that was to put it in the CLOSING output, and
				// once that existed this copy became the noise rather than the signal.
				logger.Debugf("TLS will stay self-signed: %s", b.Reason)
				tlsBlocker = b
			}
		}
	}

	// Outgoing mail (globalSettings.smtp): into Secret adhar-smtp, which
	// Keycloak and the Console follow. Its password was resolved in the
	// preflight, so what can fail here is the API write — not worth failing a
	// bring-up over: mail can still be set in Console → Settings → Email.
	if err := ensureSMTPSecret(ctx, kubeClient, cfg); err != nil {
		logger.Warnf("Outgoing mail not configured: %v (set it later in Console → Settings → Email, or re-run adhar up)", err)
	}

	// Adhar AI (globalSettings.ai): decide whether the platform serves its own
	// models and whether the external provider is on, check the model catalog
	// against Hugging Face, record all of it on the template data the stack is
	// seeded with, and stage the credentials so the platform finishes
	// AI-enabled rather than installed-but-unkeyed. Keys are read from the
	// environment only, and never written to Git — see ensureAILLMSeedSecret.
	// A malformed external provider is not fatal; a refused catalog is.
	if err := stageAI(ctx, kubeClient, cfg, envConfig, providerName, modelPlan, &templateData); err != nil {
		return err
	}

	// Crossplane cloud credentials: the control plane's ProviderConfig for this
	// cloud reads `<provider>-credentials`; materialise it from the same
	// configuration the cluster was created with so Cluster and
	// friends work out of the box (nothing credential-shaped enters Git).
	if cp := canonicalProvider(providerName); crossplaneCredentialSecretName(cp) != "" {
		var pc *config.ConfigProviderConfig
		if cfg != nil {
			if v, ok := cfg.Providers[providerName]; ok {
				pc = &v
			}
		}
		if err := ensureCrossplaneCredentialSecret(ctx, kubeClient, cp, pc); err != nil {
			logger.Warnf("Crossplane credentials for %s not materialised: %v (cloud compositions will wait for %s-credentials)", cp, err, cp)
		} else {
			// Internal wiring; nothing for the operator to act on.
			logger.Debugf("Crossplane credentials materialised: %s-credentials", cp)
		}
	}

	// Cloud facts + kubeadm SSH key for the adhar-controlplane controllers: without
	// them nothing inside the cluster can call back to the provider (the node
	// autoscaler is the first consumer).
	// The addresses the platform edge will answer on, for a cluster whose
	// Gateway has no load balancer to get one from (Civo compute, bring-your-own
	// hosts). Asked of the PROVIDER because only it knows: a node on a cluster
	// with no cloud-controller-manager has no ExternalIP, so nothing inside the
	// cluster can discover its own public address, and the Gateway's status
	// carries the private ones.
	gatewayAddresses := resolveGatewayAddresses(ctx, result, envConfig)
	if err := ensureClusterSpecConfigMap(ctx, kubeClient, envConfig, clusterName, gatewayAddresses, modelPoolMachineType(modelPlan)); err != nil {
		logger.Warnf("Cluster spec not recorded: %v (node autoscaling will be inactive)", err)
	}
	if err := ensureClusterSSHSecret(ctx, kubeClient, clusterName); err != nil {
		logger.Warnf("Cluster SSH key not mirrored: %v (node autoscaling cannot join new workers)", err)
	}

	// The stack directory is required for GitOps repo seeding.
	stackSource, err := resolveStack()
	if err != nil {
		return err
	}
	stackDir := stackSource.Dir

	tmpDir, err := os.MkdirTemp("", "adhar-bootstrap-")
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	mgr, err := manager.New(restConfig, manager.Options{
		Scheme:  scheme,
		Metrics: server.Options{BindAddress: "0"},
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

	bootstrapCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The apps budget needs a watchdog OUTSIDE the reconcile loop, and the cloud
	// path did not have one.
	//
	// `--apps-timeout` is enforced by the AdharPlatform reconciler
	// (AppsConvergeTimeout), which checks it once per reconcile — and a reconcile
	// requires a working API server. So when the API server itself disappears,
	// nothing counts down: the manager logs connection errors forever and
	// `adhar up` waits with no output and no deadline.
	//
	// That is not hypothetical. On the live Civo bring-up of 2026-10-09 the
	// managed-k3s API server stopped serving ~3 minutes into the GitOps phase
	// (host still answering ICMP at 61 ms, all four instances ACTIVE, the Civo API
	// still reporting the cluster ACTIVE/ready=true — this provider's documented
	// failure mode). `adhar up` sat for 22 minutes against a 15-minute budget and
	// would have sat indefinitely.
	//
	// watchAppsBudget already handles exactly this: it tolerates read blips, then
	// after maxWatchdogReadFailures polls it cancels the run and prints why. It
	// was only ever wired into the LOCAL provisioner (local.go) — the one place an
	// API server does not realistically vanish. Wiring it here is the fix; the
	// comment on watchAppsBudget describes this cloud case, not the Kind one.
	stopBudget := make(chan struct{})
	defer close(stopBudget)
	// A cloud profile's critical path is the identity chain (~20-25 min); the
	// flag's default (localDefaultAppsTimeout) is the local profile's. See cloudDefaultAppsTimeout.
	appsBudget := effectiveAppsTimeout(appsTimeout, appsTimeoutExplicit, true)
	if appsBudget > 0 {
		go watchAppsBudget(bootstrapCtx, kubeClient, platformName, appsBudget, appsBudgetPoll, cancel, stopBudget)
	}

	// Volcano's root queue and every team's prod queue share, sized from this
	// cluster before the stack is seeded (design 0025 D17). Inert while the volcano
	// package is disabled; an explicit prod share above the ceiling is refused.
	{
		var batchSettings *config.BatchSettings
		if envConfig != nil && envConfig.GlobalSettings != nil && envConfig.GlobalSettings.Batch != nil {
			batchSettings = envConfig.GlobalSettings.Batch
		} else if cfg != nil {
			batchSettings = cfg.GlobalSettings.Batch
		}
		var batchScaling *v1alpha1.AutoscalingSpec
		if envConfig != nil {
			batchScaling, _ = autoscalingSpecFromConfig(envConfig.Autoscaling)
		}
		sizing, warnings, bErr := batchSchedulerSizing(ctx, kubeClient, batchSettings, envConfig, batchScaling)
		if bErr != nil {
			return fmt.Errorf("sizing the batch queues (globalSettings.batch): %w", bErr)
		}
		for _, w := range warnings {
			logger.Warnf("%s", w)
		}
		withBatchSizing(&templateData, sizing)
		logger.Debugf("Batch ceiling %s CPU / %s, prod share %s / %s (measured from the cluster: %v)",
			sizing.CeilingCPU, sizing.CeilingMemory, sizing.ProdDeservedCPU, sizing.ProdDeservedMemory, sizing.Derived)
	}

	// The manager image is decided BEFORE the in-process manager starts, because
	// that manager seeds the stack and the catalogue's workflow steps run this
	// same image (seedPlatformImage). The image is CHECKED, not assumed: see
	// helpers.ResolveControllerImage for what a version tag with no published
	// image did to a live cluster.
	resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	image := helpers.ResolveControllerImage(resolveCtx, controllerImage, defaultControllerImage(),
		helpers.ControllerImageExists, func(msg string) { logger.Warnf("%s", msg) }, func(msg string) { logger.Debugf("%s", msg) })
	resolveCancel()
	seedPlatformImage(image)

	exitCh := make(chan error)
	if err := controllers.RunControllers(bootstrapCtx, mgr, exitCh, cancel, true, appsBudget, templateData, tmpDir, stackDir); err != nil {
		return fmt.Errorf("starting controllers: %w", err)
	}

	// Node autoscaling (environments[].autoscaling): the cluster is created at
	// the configured nodeCount and the adhar-controlplane autoscaler moves it between
	// min and max from there.
	var autoscaling *v1alpha1.AutoscalingSpec
	if envConfig != nil {
		autoscaling, err = autoscalingSpecFromConfig(envConfig.Autoscaling)
		if err != nil {
			return err
		}
		// The batch node pool's bounds ride on the autoscaling spec: the pool is
		// autoscaled only where the environment autoscales (design 0025 D14).
		if autoscaling != nil {
			autoscaling.BatchPool = batchPoolSpecFromConfig(envConfig.BatchPool)
			// The models pool's bounds: exactly the configured size.
			autoscaling.ModelPool = modelPoolSpecFromPlan(modelPlan)
		}
	}
	// Say now whether the workers can hold the profile. A slow bring-up is almost
	// always this, and until now the only sign was the apps count climbing slowly.
	if workers, perWorker, cErr := workerCapacity(ctx, kubeClient); cErr == nil {
		scaling := v1alpha1.AutoscalingSpec{}
		if autoscaling != nil {
			scaling = *autoscaling
		}
		effective := scaling.WithDefaults()
		if advice := capacityAdvice(workers, perWorker, productionProfileRequestCPUMilli, effective.MaxWorkers, effective.ScaleUpCooldown.Duration, 4); advice != "" {
			// Advisory only — the node autoscaler acts on the same shortfall, so it
			// belongs in the debug log (and the failure dump), not on the checklist.
			logger.Debugf("Capacity: %s", advice)
		}
	}

	// Cilium Cluster Mesh identity (environments[].clusterConfig): every
	// cluster in a mesh needs a unique name/ID pair, and the peer needs a
	// reachable clustermesh-apiserver.
	clusterMesh := clusterMeshSpecFromConfig(envConfig)

	platform := v1alpha1.AdharPlatform{
		ObjectMeta: metav1.ObjectMeta{
			Name:      platformName,
			Namespace: globals.AdharSystemNamespace,
		},
	}
	_, err = controllerutil.CreateOrUpdate(bootstrapCtx, kubeClient, &platform, func() error {
		if platform.ObjectMeta.Annotations == nil {
			platform.ObjectMeta.Annotations = map[string]string{}
		}
		platform.ObjectMeta.Annotations[v1alpha1.CliStartTimeAnnotation] = time.Now().Format(time.RFC3339Nano)
		platform.Spec = v1alpha1.AdharPlatformSpec{
			Provider:           providerNameToEnvironmentProvider(providerName),
			Autoscaling:        autoscaling,
			ClusterMesh:        clusterMesh,
			BuildCustomization: templateData,
			PackageConfigs: v1alpha1.PackageConfigsSpec{
				Argo:                     v1alpha1.ArgoPackageConfigSpec{Enabled: true},
				EmbeddedArgoApplications: v1alpha1.EmbeddedArgoApplicationsPackageConfigSpec{Enabled: true},
			},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("creating AdharPlatform resource: %w", err)
	}

	// Wait for the bootstrap controller to converge and shut down (ExitOnSync).
	// It drives the platform Applications to Synced + Healthy before exiting
	// (bounded by --apps-timeout), so report that progress: on a cloud or
	// on-prem bring-up this phase is the longest part of `adhar up` and used to
	// print nothing at all between "Bootstrapping" and "bootstrapped".
	stopProgress := make(chan struct{})
	appProgress := &syncProgress{}
	if tracker != nil {
		// The same poller the local path uses: these stages are controller-driven and
		// identical on every provider, so the checklist advances the same way.
		tracker.Done(2)
		tracker.Activate(cloudControllerStageBase)
		go pollPlatformStages(bootstrapCtx, kubeClient, platformName, tracker, cloudControllerStageBase, appProgress, stopProgress)
		// Caption the GitOps stage and tick whatever the poller did not catch — the
		// controller shuts down the moment the console is serving, which races the
		// final status read, and an uncaptioned tick beside a converging tail lies.
		defer func() {
			if h, t := appProgress.get(); t > 0 {
				tracker.SetDetail(cloudControllerStageBase+ControllerStageCount-1, finalGitOpsDetail(h, t))
			}
			for i := cloudControllerStageBase; i < cloudControllerStageBase+ControllerStageCount; i++ {
				tracker.Done(i)
			}
		}()
	} else {
		go logAppConvergence(bootstrapCtx, kubeClient, platformName, stopProgress)
	}
	var mgrErr error
	select {
	case mgrErr = <-exitCh:
	case <-bootstrapCtx.Done():
		mgrErr = <-exitCh
	}
	close(stopProgress)
	// Production posture: continuous reconciliation via the adhar-controlplane manager.
	// Installed whatever ended the bootstrap manager, INCLUDING an error: the
	// cluster, Argo CD and Gitea exist by now, and returning first leaves a
	// platform nothing reconciles or autoscales (seen on Civo, 2026-12-13: a
	// run that ended early left no adhar-controller-manager, and pods sat
	// Pending on memory with no autoscaler to add a node).
	installCtx, installCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer installCancel()
	// `image` was resolved before the manager started: the one the stack's
	// workflow steps were seeded with.
	installErr := controllers.EnsureControllerManager(installCtx, kubeClient, controllers.ManagerConfig{
		Image:        image,
		Namespace:    globals.AdharSystemNamespace,
		PlatformName: platformName,
	})
	if mgrErr != nil && !isShutdownError(mgrErr) {
		if installErr != nil {
			return fmt.Errorf("%w (and installing the adhar-controlplane controller manager failed too: %v; re-run `adhar up` to resume)", mgrErr, installErr)
		}
		return fmt.Errorf("%w (the adhar-controlplane controller manager is installed and keeps converging the platform; re-run `adhar up` to resume)", mgrErr)
	}
	if installErr != nil {
		return fmt.Errorf("installing adhar-controlplane controller manager: %w", installErr)
	}

	// Strict completion: whatever ended the wait, the run is a success only
	// if the console is up. Checked AFTER the manager install so a failing
	// run still leaves the cluster converging on its own.
	if err := verifyConsoleReady(context.Background(), kubeClient); err != nil {
		return err
	}

	// Keep the issued edge certificate for the next cluster of this domain
	// (best effort: it is usually still being issued at this point, and
	// `adhar down` saves it again on the way out).
	if dnsProvider != "" {
		saveCtx, saveCancel := context.WithTimeout(context.Background(), 30*time.Second)
		if ec, sErr := domain.SaveEdgeCertificate(saveCtx, kubeClient); sErr != nil {
			logger.Debugf("edge certificate not cached: %v", sErr)
		} else if ec != nil {
			logger.Debugf("Cached the %s edge certificate for %s (valid until %s)", ec.Issuer, ec.Host, ec.NotAfter.UTC().Format("2006-01-02"))
		}
		saveCancel()
	}

	// The checklist's completed stages and the success panel both say this, and it
	// said it with the provider's internal ID ("adhar-cluster-adhar") rather than
	// the name the operator uses.
	// The "Models node" stage: last, because the node is Ready only with the
	// CNI and its GPU advertised only once the device plugin runs.
	finishModelsStage(ctx, kubeClient, tracker, modelPlan)

	logger.Debugf("● Platform bootstrapped on cluster %s (HA mode: %t)", result.Cluster.ID, enableHA)
	return nil
}

// logAppConvergence reports how far the platform Applications have converged
// while the bootstrap controller drives them, so a cloud or on-prem `adhar up`
// shows the same "n/m apps Synced + Healthy" progress the local flow renders on
// its checklist. Read-only and best effort: it never affects the bootstrap.
func logAppConvergence(ctx context.Context, c client.Client, name string, stop <-chan struct{}) {
	defer func() { _ = recover() }()
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	// Suppressing only IDENTICAL counts still prints a line per increment, so a
	// 75-app production sync emitted up to 76 of them. There is no checklist on
	// this path to carry a live count, and a silent quarter-hour on a non-TTY
	// reads as a hang, so this keeps a heartbeat — but at most one line per
	// heartbeatEvery, plus one when the apps are first seen and one at the end.
	const heartbeatEvery = 2 * time.Minute
	started, lastAt := false, time.Time{}
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			var pl v1alpha1.AdharPlatform
			if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: globals.AdharSystemNamespace}, &pl); err != nil || pl.Status.GitOps == nil {
				continue
			}
			g := pl.Status.GitOps
			if g.ApplicationsTotal == 0 {
				continue
			}
			if !started {
				started = true
				lastAt = time.Now()
				logger.Infof("◌ GitOps sync: driving %d platform apps to Synced + Healthy", g.ApplicationsTotal)
				continue
			}
			msg := fmt.Sprintf("%d/%d platform apps Synced + Healthy", g.ApplicationsHealthy, g.ApplicationsTotal)
			if g.ApplicationsHealthy == g.ApplicationsTotal {
				logger.Infof("● GitOps sync complete: %s", msg)
				return
			}
			if time.Since(lastAt) >= heartbeatEvery {
				lastAt = time.Now()
				logger.Infof("◌ GitOps sync: %s", msg)
			}
		}
	}
}

// resolveGatewayAddresses asks the provider which addresses the platform edge
// is reachable on, for the clusters that need it.
//
// Only for a cluster with no cloud load balancer — see
// provider.GatewayHostNetworkRequired. Everywhere else the Gateway Service gets
// a real address and external-dns publishes that, so asking would be noise.
//
// Best effort: an empty result means external-dns falls back to the Gateway's
// own status addresses. On a host-network cluster those are the nodes' private
// IPs, which external-dns is configured to refuse to publish
// (--exclude-target-net on all three RFC1918 ranges), so the failure mode is a
// missing record rather than a wrong one.
func resolveGatewayAddresses(ctx context.Context, result *pfactory.ProvisionResult, envConfig *config.ResolvedEnvironmentConfig) []string {
	if result == nil || result.Provider == nil || result.Cluster == nil || envConfig == nil {
		return nil
	}
	mode, err := pfactory.EnvironmentClusterMode(envConfig)
	if err != nil {
		return nil
	}
	if !pfactory.GatewayHostNetworkFor(envConfig.ResolvedProvider, mode, environmentGatewayExposure(envConfig)) {
		return nil
	}
	source, ok := result.Provider.(pfactory.GatewayAddressProvider)
	if !ok {
		logger.Warnf("Provider %s needs the Gateway on the host network but cannot report the node addresses; "+
			"the platform hostnames will have no public DNS record", envConfig.ResolvedProvider)
		return nil
	}
	addresses, err := source.GatewayAddresses(ctx, result.Cluster.ID)
	if err != nil {
		logger.Warnf("Could not determine the platform edge addresses: %v (the platform hostnames may not resolve)", err)
		return nil
	}
	logger.Debugf("Platform edge on the host network, addresses %v", addresses)
	return addresses
}

// clusterAPIWait bounds how long the bootstrap waits for the cluster's API
// server to answer, and how often it asks.
//
// Two minutes is enough for a managed control plane that is still finishing its
// start-up, and short enough that a dark endpoint is reported while the operator
// is still watching. Each attempt gets its own short timeout so a silently
// dropped connection cannot eat the whole budget.
const (
	clusterAPIWaitTimeout  = 2 * time.Minute
	clusterAPIWaitInterval = 5 * time.Second
	clusterAPIProbeTimeout = 8 * time.Second
)

// waitForClusterAPI blocks until the cluster's API server answers.
func waitForClusterAPI(ctx context.Context, cfg *rest.Config, tracker *helpers.StageTracker) error {
	probeCfg := rest.CopyConfig(cfg)
	probeCfg.Timeout = clusterAPIProbeTimeout
	clientset, err := kubernetes.NewForConfig(probeCfg)
	if err != nil {
		return fmt.Errorf("building a client for the cluster API: %w", err)
	}
	return waitForClusterAPIReachable(ctx, cfg.Host, func(context.Context) error {
		_, err := clientset.Discovery().ServerVersion()
		return err
	}, clusterAPIWaitTimeout, clusterAPIWaitInterval, func(msg string) {
		if tracker != nil {
			tracker.Log(msg)
		}
	})
}

// waitForClusterAPIReachable is the loop, separated from the client so the
// message and the bounds can be tested without a cluster.
//
// The error it returns is the whole point of this function: it names the
// endpoint, says how long it waited, and gives the one diagnosis that fits what
// was observed — a reachable host with nothing serving the API.
func waitForClusterAPIReachable(
	ctx context.Context,
	endpoint string,
	probe func(context.Context) error,
	timeout, interval time.Duration,
	logf func(string),
) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	announced := false

	for attempt := 1; ; attempt++ {
		lastErr = probe(ctx)
		if lastErr == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("waiting for the cluster API at %s: %w", endpoint, ctxErr)
		}
		if time.Now().After(deadline) {
			break
		}
		// Said once, not on every attempt: a cluster that needs a few seconds is
		// normal and should not produce a wall of text.
		if !announced && logf != nil {
			logf(fmt.Sprintf("waiting for the cluster API at %s to answer", endpoint))
			announced = true
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the cluster API at %s: %w", endpoint, ctx.Err())
		case <-time.After(interval):
		}
	}

	return fmt.Errorf("the cluster's API server at %s did not answer within %s: %w\n\n"+
		"  → The cloud may report this cluster as ready while its control plane is not serving. "+
		"If the host answers ping and SSH but the API port does not, the API server itself is down — "+
		"check the cluster in the provider's dashboard, and recreate it (`adhar up --recreate`) if it stays dark",
		endpoint, timeout, lastErr)
}
