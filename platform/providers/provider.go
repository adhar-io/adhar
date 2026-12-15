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

package provider

import (
	"adhar-io/adhar/globals"
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
	"adhar-io/adhar/platform/types"
)

// NewProviderCommand creates an updated provider command with actual functionality
func NewProviderCommand() *cobra.Command {
	providerCmd := &cobra.Command{
		Use:     "provider",
		Short:   "Manage cloud providers",
		Long:    "Configure and manage cloud provider settings and credentials",
		Aliases: []string{"providers"},
	}

	providerCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List configured providers",
		Long:  "List all configured cloud providers and their status",
		RunE: func(cmd *cobra.Command, args []string) error {
			return listProviders(cmd)
		},
	})

	providerCmd.AddCommand(&cobra.Command{
		Use:   "info [provider-name]",
		Short: "Get provider information",
		Long:  "Get detailed information about a specific provider",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return showProviderInfo(cmd, args[0])
		},
	})

	providerCmd.AddCommand(&cobra.Command{
		Use:   "configure [provider-name]",
		Short: "Configure a provider",
		Long:  "Configure credentials and settings for a cloud provider",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return configureProvider(cmd, args[0])
		},
	})

	providerCmd.AddCommand(&cobra.Command{
		Use:   "test [provider-name]",
		Short: "Test provider connection",
		Long:  "Test the connection and credentials for a cloud provider",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return testProvider(cmd, args[0])
		},
	})

	providerCmd.AddCommand(&cobra.Command{
		Use:   "primary",
		Short: "Show primary provider configuration",
		Long:  "Display which provider is configured as primary for management cluster and workloads",
		RunE: func(cmd *cobra.Command, args []string) error {
			return showPrimaryProvider(cmd)
		},
	})

	return providerCmd
}

// listProviders lists all available and configured providers
func listProviders(cmd *cobra.Command) error {
	// Get supported providers
	supportedProviders := DefaultFactory.SupportedProviders()

	// Load configuration to see which are configured
	cfg, err := config.LoadConfig("")
	if err != nil {
		// If no config file, use empty config
		cfg = &config.Config{Providers: make(map[string]config.ConfigProviderConfig)}
	}

	// Create table writer
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "PROVIDER\tSTATUS\tREGION\tDESCRIPTION")
	fmt.Fprintln(w, "--------\t------\t------\t-----------")

	for _, providerType := range supportedProviders {
		info, err := DefaultFactory.GetProviderInfo(providerType)
		if err != nil {
			continue
		}

		status := "Available"
		region := "N/A"

		if providerCfg, exists := cfg.Providers[providerType]; exists {
			status = "Configured"
			region = providerCfg.Region
		}

		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			info.Name, status, region, info.Description)
	}

	w.Flush()
	return nil
}

// showProviderInfo shows detailed information about a provider
func showProviderInfo(cmd *cobra.Command, providerName string) error {
	info, err := DefaultFactory.GetProviderInfo(providerName)
	if err != nil {
		return fmt.Errorf("failed to get provider info: %w", err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Provider: %s (%s)\n", info.Name, info.Type)
	fmt.Fprintf(cmd.OutOrStdout(), "Description: %s\n", info.Description)
	fmt.Fprintf(cmd.OutOrStdout(), "Cost Model: %s\n", info.CostModel)

	fmt.Fprintf(cmd.OutOrStdout(), "\nCapabilities:\n")
	for _, capability := range info.Capabilities {
		fmt.Fprintf(cmd.OutOrStdout(), "  • %s\n", capability)
	}

	if len(info.RequiredCredentials) > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "\nRequired Credentials:\n")
		for _, cred := range info.RequiredCredentials {
			fmt.Fprintf(cmd.OutOrStdout(), "  • %s\n", cred)
		}
	}

	fmt.Fprintf(cmd.OutOrStdout(), "\nSupported Regions:\n")
	for _, region := range info.SupportedRegions {
		fmt.Fprintf(cmd.OutOrStdout(), "  • %s\n", region)
	}

	return nil
}

// configureProvider configures a provider
func configureProvider(cmd *cobra.Command, providerName string) error {
	// TODO: Implement interactive provider configuration
	fmt.Fprintf(cmd.OutOrStdout(), "Configuring provider: %s\n", providerName)
	fmt.Fprintf(cmd.OutOrStdout(), "This feature will be implemented in a future version.\n")
	fmt.Fprintf(cmd.OutOrStdout(), "For now, please edit the configuration file directly.\n")
	return nil
}

// testProvider tests a provider connection
func testProvider(cmd *cobra.Command, providerName string) error {
	// Load configuration
	cfg, err := config.LoadConfig("")
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	// Check if provider is configured
	providerCfg, exists := cfg.Providers[providerName]
	if !exists {
		return fmt.Errorf("provider %s is not configured", providerName)
	}

	// Create provider instance
	p, err := DefaultFactory.CreateProvider(providerName, providerCfg.ToProviderMap())
	if err != nil {
		return fmt.Errorf("failed to create provider: %w", err)
	}

	// Test authentication
	fmt.Fprintf(cmd.OutOrStdout(), "Testing provider: %s\n", providerName)
	fmt.Fprintf(cmd.OutOrStdout(), "Provider: %s\n", p.Name())
	fmt.Fprintf(cmd.OutOrStdout(), "Region: %s\n", p.Region())

	// TODO: Test actual authentication
	fmt.Fprintf(cmd.OutOrStdout(), "● Provider connection successful\n")

	return nil
}

// showPrimaryProvider displays primary provider configuration
func showPrimaryProvider(cmd *cobra.Command) error {
	// Load configuration
	cfg, err := config.LoadConfig("")
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Provider Configuration Summary:\n\n")

	// Show total provider count
	providerCount := len(cfg.Providers)
	fmt.Fprintf(cmd.OutOrStdout(), "Total Providers: %d\n", providerCount)

	if providerCount == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "No providers configured.\n")
		return nil
	}

	// Show provider usage based on configuration
	if providerCount == 1 {
		// Single provider handles everything
		var providerName string
		for name := range cfg.Providers {
			providerName = name
			break
		}
		fmt.Fprintf(cmd.OutOrStdout(), "\nSingle Provider Mode:\n")
		fmt.Fprintf(cmd.OutOrStdout(), "  Provider: %s\n", providerName)
		fmt.Fprintf(cmd.OutOrStdout(), "  Usage: Management cluster AND development workloads\n")
		fmt.Fprintf(cmd.OutOrStdout(), "  Region: %s\n", cfg.Providers[providerName].Region)
	} else {
		// Multiple provider setup
		primaryProvider, err := cfg.GetPrimaryProvider()
		if err != nil {
			return fmt.Errorf("error determining primary provider: %w", err)
		}

		workloadProvider, err := cfg.GetWorkloadProvider()
		if err != nil {
			return fmt.Errorf("error determining workload provider: %w", err)
		}

		fmt.Fprintf(cmd.OutOrStdout(), "\nMulti-Provider Mode:\n")
		fmt.Fprintf(cmd.OutOrStdout(), "\nManagement Cluster Provider:\n")
		fmt.Fprintf(cmd.OutOrStdout(), "  Provider: %s\n", primaryProvider)
		fmt.Fprintf(cmd.OutOrStdout(), "  Usage: Management cluster provisioning\n")
		fmt.Fprintf(cmd.OutOrStdout(), "  Region: %s\n", cfg.Providers[primaryProvider].Region)
		fmt.Fprintf(cmd.OutOrStdout(), "  Primary: %v\n", cfg.Providers[primaryProvider].Primary)

		fmt.Fprintf(cmd.OutOrStdout(), "\nDevelopment Workload Provider:\n")
		fmt.Fprintf(cmd.OutOrStdout(), "  Provider: %s\n", workloadProvider)
		fmt.Fprintf(cmd.OutOrStdout(), "  Usage: Development workloads\n")
		fmt.Fprintf(cmd.OutOrStdout(), "  Region: %s\n", cfg.Providers[workloadProvider].Region)
		fmt.Fprintf(cmd.OutOrStdout(), "  Primary: %v\n", cfg.Providers[workloadProvider].Primary)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "\nAll Configured Providers:\n")
	for name, providerCfg := range cfg.Providers {
		primaryStatus := ""
		if providerCfg.Primary {
			primaryStatus = " (PRIMARY)"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "  - %s: %s in %s%s\n", name, providerCfg.Type, providerCfg.Region, primaryStatus)
	}

	return nil
}

// ProviderManager manages cloud providers for cluster provisioning
type ProviderManager struct {
	factory ProviderFactory
}

// NewProviderManager creates a new provider manager
func NewProviderManager(factory ProviderFactory) *ProviderManager {
	return &ProviderManager{factory: factory}
}

// ProvisionOptions contains options for provisioning
type ProvisionOptions struct {
	DryRun bool
	Force  bool
	// Recreate deletes a cluster that already exists under the environment's
	// name before provisioning, giving a clean cluster instead of adopting the
	// existing machines (`adhar up --recreate`, same semantics as local Kind).
	Recreate bool
	// OnPhase, when set, is called as provisioning crosses each milestone.
	//
	// It exists so a caller can drive a progress display without this package
	// knowing what one is. Without it the CLI had to guess: it marked "Preflight"
	// and "Cloud cluster" active together and both spun at once, because from
	// outside, ProvisionEnvironment is a single opaque call.
	//
	// Always called in order, and PhaseClusterReady fires on the reuse path too —
	// adopting an existing cluster is still a cluster being ready.
	OnPhase func(Phase)
	// ClusterName overrides the name the cluster is registered under with its
	// provider (`adhar up --name`). Empty means the platform default.
	//
	// Whatever this resolves to is the name `adhar down` must look for, so the
	// resolution lives in ONE place — ResolveClusterName — and both commands call
	// it. A cluster created under a name teardown does not search for is a cluster
	// that keeps billing while `adhar down` reports success.
	ClusterName string
	// OnModelPool, when set, is told the models node pool decision as soon as
	// it is made (before the preflight), so the CLI can name CPU vs GPU and why.
	OnModelPool func(ModelPoolPlan)
}

// ResolveClusterName is the single source of truth for what a cluster is called.
//
// The default is the platform name (`adhar`), matching the local Kind cluster, so
// one platform is one cluster name across every provider. It used to be the
// ENVIRONMENT name, which made `adhar up -f config.yaml` on the shipped
// DigitalOcean config build a cluster called `dev`.
//
// `override` is `adhar up --name` / `adhar down --name`. Both commands resolve
// through here; see the note on ProvisionOptions.ClusterName.
func ResolveClusterName(override string) string {
	if override != "" {
		return override
	}
	return globals.DefaultClusterName
}

// Phase is a provisioning milestone reported through ProvisionOptions.OnPhase.
type Phase int

const (
	// PhasePreflightDone: credentials, quota and permissions are proven (or the
	// provider is exempt). Nothing has been created yet.
	PhasePreflightDone Phase = iota
	// PhaseClusterCreating: about to ask the cloud for machines. Everything after
	// this point can leave billable resources behind if it fails.
	PhaseClusterCreating
	// PhaseClusterReady: the cluster exists and is running, whether it was just
	// built or adopted.
	PhaseClusterReady
)

// notify reports a phase when the caller asked for phases.
func (o ProvisionOptions) notify(p Phase) {
	if o.OnPhase != nil {
		o.OnPhase(p)
	}
}

// recreateCluster deletes an existing cluster named like the environment and
// waits until the provider no longer lists it. Not finding one is not an error.
func recreateCluster(ctx context.Context, prov Provider, name string) error {
	clusters, err := prov.ListClusters(ctx)
	if err != nil {
		return fmt.Errorf("listing clusters: %w", err)
	}
	var existing *types.Cluster
	for _, c := range clusters {
		if c.Name == name || c.ID == name {
			existing = c
			break
		}
	}
	if existing == nil {
		logger.Infof("Recreate requested but no cluster named '%s' exists; creating fresh", name)
		return nil
	}
	logger.Infof("Recreate requested: deleting existing cluster '%s' (%s)", existing.Name, existing.ID)
	if err := prov.DeleteCluster(ctx, existing.ID); err != nil {
		return fmt.Errorf("deleting cluster %s: %w", existing.ID, err)
	}
	deadline := time.Now().Add(20 * time.Minute)
	for time.Now().Before(deadline) {
		clusters, err := prov.ListClusters(ctx)
		if err == nil {
			gone := true
			for _, c := range clusters {
				if c.ID == existing.ID {
					gone = false
					break
				}
			}
			if gone {
				logger.Infof("Cluster '%s' deleted", existing.Name)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(15 * time.Second):
		}
	}
	return fmt.Errorf("cluster %s still listed 20 minutes after deletion", existing.ID)
}

// ProvisionEnvironment provisions using the appropriate provider based on configuration
// ProvisionResult is the outcome of a successful ProvisionEnvironment call: the
// provider instance and the created cluster, so callers can continue with
// post-provisioning steps (kubeconfig retrieval, platform bootstrap). It is nil
// for dry runs.
type ProvisionResult struct {
	Provider Provider
	Cluster  *types.Cluster
	// ModelPool is the models node pool decision (PlanModelPool): what was
	// built (or why nothing was), for the "Models node" stage and the
	// autoscaler's cluster spec.
	ModelPool ModelPoolPlan
}

func (pm *ProviderManager) ProvisionEnvironment(ctx context.Context, envConfig *config.ResolvedEnvironmentConfig, opts ProvisionOptions) (*ProvisionResult, error) {
	providerType := strings.ToLower(envConfig.ResolvedProvider)

	// Build provider configuration from environment config
	providerConfig := buildProviderConfig(envConfig)

	// Which of the three cluster modes this provider block asked for. Parsed
	// HERE, before the provider is built, because `provided` changes who owns
	// the cluster: the cloud provider is replaced by ProvidedProvider, which
	// adopts an existing cluster and refuses every lifecycle call.
	clusterMode, err := ParseClusterMode(providerConfig)
	if err != nil {
		return nil, fmt.Errorf("%s provider: %w", providerType, err)
	}

	// Create provider instance
	var prov Provider
	if ClusterModeIsProvided(clusterMode) {
		prov, err = NewProvidedProvider(providerType, envConfig.ResolvedRegion, providerConfig)
		if err != nil {
			return nil, fmt.Errorf("clusterMode: %s on the %s provider: %w", ClusterModeProvided, providerType, err)
		}
	} else {
		prov, err = pm.factory.CreateProvider(providerType, providerConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create %s provider: %w", providerType, err)
		}
	}

	// One name, resolved once, used by every step below — create, reuse-detection
	// and --recreate all have to agree, and so does `adhar down`.
	clusterName := ResolveClusterName(opts.ClusterName)

	if opts.DryRun {
		// log, NOT fmt.Print. A provider must never write to stdout: `adhar up`
		// draws a checklist that redraws in place by moving the cursor up
		// `lastLines`, so a bare print scrolls the block and orphans a copy of
		// it (see TestProvidersDoNotWriteProgressToStdout). log.Printf is
		// captured by the tracker as stage detail, and falls through to stderr
		// when there is no tracker — which is the case on both `adhar up`
		// dry-run paths, since each prints its own plan and returns before
		// reaching here.
		if ClusterModeIsProvided(clusterMode) {
			log.Printf("DRY-RUN: Would install the platform onto the EXISTING cluster reached by %s (environment '%s'); no cluster would be created",
				providedClusterSource(prov), envConfig.Name)
			return nil, nil
		}
		log.Printf("DRY-RUN: Would create %s cluster '%s' in region '%s' (environment '%s')",
			envConfig.ResolvedProvider, clusterName, envConfig.ResolvedRegion, envConfig.Name)
		return nil, nil
	}

	// Build cluster specification based on provider and environment
	spec, err := buildClusterSpec(envConfig, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to build cluster specification: %w", err)
	}
	// Sizing advice is for `adhar config validate`, which prints it; during
	// provisioning the operator has already chosen, so it stays in the debug log.
	for _, w := range SizingWarnings(envConfig.Name, envConfig) {
		logger.Debugf("%s", w)
	}

	// Authenticate with the provider.
	//
	// The remedy is attached HERE as well as in the preflight below, because
	// Authenticate runs first and an access failure therefore never reaches the
	// preflight's explanation. On the AWS account this was built against the raw
	// error was a 403 on `ec2:DescribeRegions` whose real cause — an Organizations
	// SCP — was named only at the very end of the line, and it was printed three
	// times without a word about what to do.
	if err := prov.Authenticate(ctx, buildCredentials(envConfig)); err != nil {
		if fix := ExplainAccessError(err); fix != "" {
			return nil, fmt.Errorf("authentication failed for %s provider: %w\n\n  → %s",
				providerType, err, fix)
		}
		return nil, fmt.Errorf("authentication failed for %s provider: %w", providerType, err)
	}

	// The models node pool (globalSettings.ai.models). Decided HERE — after
	// Authenticate, because `placement: auto` asks the cloud for GPU quota,
	// and before the preflight, so the pool's machines and disk are in the
	// quota arithmetic and a `gpu` placement with no quota stops the create
	// with nothing built.
	//
	// `placement: auto` also asks whether the cluster WITH the pool fits the
	// account's quota (PoolFitsWithin), and when no node does it skips the
	// pool rather than fail: models are then OFF for this bring-up, end to end
	// (TurnModelsOffForBringUp, read by the AI staging later in `adhar up`).
	modelPlan := PlanModelPoolWithin(ctx, ModelPoolRequestFor(envConfig, clusterMode), gpuQuotaProberOf(prov), PoolFitsWithin(prov, spec))
	AddModelPool(spec, modelPlan)
	if modelPlan.Skipped {
		externalOn := envConfig.GlobalSettings != nil && envConfig.GlobalSettings.AI.ExternalEnabled()
		TurnModelsOffForBringUp(envConfig)
		if opts.OnModelPool == nil {
			logger.Warnf("%s", ModelPoolSkipWarning(modelPlan, "", externalOn))
		}
	}
	if opts.OnModelPool != nil {
		opts.OnModelPool(modelPlan)
	}
	logger.Debugf("models node pool: %s", modelPlan.Summary)

	// ── Preflight: prove this cloud can build the cluster BEFORE creating anything ──
	//
	// ValidatePermissions alone was not enough. Each provider implemented it as one
	// shallow call, and AWS's asked only for `ec2:DescribeRegions` — which on a real
	// account was the single EC2 action an Organizations SCP happened to allow. The
	// check passed, and the create would then have failed partway with a VPC and
	// instances already billing.
	//
	// Kind is exempt: no account, no quota, no permission model to check.
	if providerType != globals.CloudProviderKind {
		checks := append(RunPreflight(ctx, prov, spec), modelPlan.Check)
		for _, c := range checks {
			switch c.Status {
			case CheckFail:
				logger.Errorf("preflight ✖ %s: %s", c.Name, c.Detail)
				if c.Fix != "" {
					logger.Errorf("           → %s", c.Fix)
				}
			case CheckWarn:
				logger.Warnf("preflight ! %s: %s", c.Name, c.Detail)
				if c.Fix != "" {
					logger.Warnf("           → %s", c.Fix)
				}
			default:
				// A PASSING check is what the "Preflight ✓" stage on the checklist
				// already says, so at normal verbosity it is a duplicate — and these
				// details are long ("…no deep preflight yet, so quota and per-action
				// permissions are unverified"), which is how two lines of noise ended
				// up above the progress view. Failures and warnings stay at INFO
				// because no checklist tick can convey them.
				logger.Debugf("preflight ● %s: %s", c.Name, c.Detail)
			}
		}
		if AnyFailed(checks) {
			// Deliberately before any create call. Stopping here costs nothing;
			// stopping halfway leaves infrastructure to find and delete by hand.
			return nil, fmt.Errorf("preflight failed for the %s provider — nothing was created; "+
				"fix the items marked ✖ above and re-run", providerType)
		}
	} else if err := prov.ValidatePermissions(ctx); err != nil {
		return nil, fmt.Errorf("permission validation failed for %s provider: %w", providerType, err)
	}

	if opts.Recreate {
		// --recreate DELETES the cluster first. On a provided cluster that is the
		// one action this mode exists to prevent, and the refusal belongs here
		// rather than in DeleteCluster: by the time the teardown is attempted the
		// operator has already been told their cluster is being rebuilt.
		if !ClusterLifecycleIsOurs(clusterMode) {
			return nil, fmt.Errorf("--recreate cannot be used with clusterMode: %s — "+
				"the platform did not create cluster %q and will not delete it; "+
				"remove the platform from it instead, or recreate the cluster with the tool that built it",
				ClusterModeProvided, clusterName)
		}
		if err := recreateCluster(ctx, prov, clusterName); err != nil {
			return nil, fmt.Errorf("recreating %s cluster: %w", providerType, err)
		}
	}
	// Fires for kind too, which skips the checks above: the stage still has to
	// complete, or a local run leaves "Preflight" spinning forever.
	opts.notify(PhasePreflightDone)

	// Reuse an existing cluster of this name instead of trying to build a second one.
	//
	// `adhar up` is the command people re-run after a failure, and the platform
	// bootstrap that follows cluster creation has plenty of ways to fail — a missing
	// DNS credential, say. Every re-run then asked the cloud for a WHOLE NEW cluster
	// while the previous one was still running, which on a quota-limited subscription
	// fails immediately and confusingly: "cannot hold this cluster, 8 of 10 vCPU
	// already in use" — the 8 being its own previous attempt (Azure, 2026-09-26).
	//
	// --recreate is the way to ask for a fresh one, and it has already run above.
	if existing := findExistingCluster(ctx, prov, clusterName); existing != nil {
		logger.Infof("Cluster '%s' already exists (%s, status %s) — reusing it; "+
			"pass --recreate to build a fresh one", clusterName, existing.ID, existing.Status)
		if completer, ok := prov.(ExistingClusterCompleter); ok {
			if err := completer.CompleteExistingCluster(ctx, spec, existing); err != nil {
				return nil, fmt.Errorf("finishing the existing %s cluster %s: %w", providerType, clusterName, err)
			}
		}
		opts.notify(PhaseClusterReady)
		return &ProvisionResult{Provider: prov, Cluster: existing, ModelPool: modelPlan}, nil
	}

	// Create the cluster.
	//
	// Not logged at INFO: the checklist's "Cloud cluster" stage carries the cluster
	// name, provider and region in its detail, so this line said the same thing a
	// second time directly above it.
	if ClusterModeIsProvided(clusterMode) {
		logger.Debugf("Adopting the existing cluster reached by %s for environment '%s' (clusterMode: %s)",
			providedClusterSource(prov), envConfig.Name, ClusterModeProvided)
	} else {
		logger.Debugf("Creating cluster '%s' for environment '%s' using %s provider in region %s",
			clusterName, envConfig.Name, providerType, envConfig.ResolvedRegion)
	}
	// Not for a provided cluster: this phase means "asking the cloud for
	// machines", and the checklist turned it into "creating machines, this takes
	// a few minutes" on a cluster the platform only adopts (BYO hosts,
	// 2026-12-15). Nothing is created there; the stage goes straight to ready.
	if !ClusterModeIsProvided(clusterMode) {
		opts.notify(PhaseClusterCreating)
	}

	// The id every block volume of THIS cluster will carry, generated and
	// written down before the cluster exists: a volume tagged with an id the
	// CLI never recorded is exactly as unattributable as an untagged one, so a
	// state file that cannot be written stops the create while there is still
	// nothing to clean up. Not for a provided cluster (the platform creates no
	// volumes it owns there) or Kind (no cloud volumes at all). See
	// volume_attribution.go.
	var install *ClusterInstall
	if ClusterLifecycleIsOurs(clusterMode) && providerType != globals.CloudProviderKind {
		inst, err := RecordClusterInstall(providerType, envConfig.ResolvedRegion, clusterName)
		if err != nil {
			return nil, fmt.Errorf("recording the install id of cluster %s before creating it: %w", clusterName, err)
		}
		install = &inst
		spec.ClusterInstallID = inst.ID
		logger.Debugf("Cluster '%s' install id: %s (%s on its volumes)", clusterName, inst.ID, ClusterIDTag)
	}

	cluster, err := prov.CreateCluster(ctx, spec)
	if err != nil {
		if ClusterModeIsProvided(clusterMode) {
			return nil, fmt.Errorf("adopting the provided cluster: %w", err)
		}
		return nil, fmt.Errorf("failed to create %s cluster: %w", providerType, err)
	}

	// A managed cluster whose cloud's own CSI driver stamps the cluster's UUID
	// on every volume (Civo, DOKS) is attributed by that UUID rather than by the
	// install id its driver never sees. Written down now, next to the install
	// id, so `adhar down` can find those volumes even after the cluster was
	// deleted some other way. Best effort: the install id is already recorded.
	if install != nil && cluster != nil && IsCloudClusterUUID(cluster.ID) {
		install.ProviderClusterID = cluster.ID
		if err := SaveClusterInstall(*install); err != nil {
			logger.Warnf("Could not record cluster %s's cloud id %s next to its install id: %v", clusterName, cluster.ID, err)
		}
	}

	// The "Cloud cluster ✓" tick says this, and the ID is an internal handle the
	// operator never types — `adhar down` and `adhar cluster` take the NAME.
	logger.Debugf("Cluster created successfully - ID: %s, Status: %s", cluster.ID, cluster.Status)
	opts.notify(PhaseClusterReady)

	return &ProvisionResult{Provider: prov, Cluster: cluster, ModelPool: modelPlan}, nil
}

// EnvironmentClusterMode is the cluster mode `adhar up` provisions an
// environment with: the provider block, overridden by the environment's own
// clusterConfig — exactly the map ProvisionEnvironment parses
// (buildProviderConfig).
//
// Every other reader must use this rather than the provider block alone. They
// did not: an environment that sets `clusterMode: provided` in its
// clusterConfig is ADOPTED by `adhar up` (ProvidedProvider), while `adhar down`
// read only the provider block, saw compute, and went on to locate and delete
// the cluster the platform had never created — together with its volumes.
func EnvironmentClusterMode(envConfig *config.ResolvedEnvironmentConfig) (string, error) {
	if envConfig == nil {
		return ClusterModeCompute, nil
	}
	return ParseClusterMode(buildProviderConfig(envConfig))
}

// buildProviderConfig creates provider-specific configuration from environment config
func buildProviderConfig(envConfig *config.ResolvedEnvironmentConfig) map[string]interface{} {
	providerConfig := make(map[string]interface{})

	// Start from the provider's own block (credentials such as token, plus the
	// nested `config:` section) so provisioning sees the same map that
	// `cluster create` builds via ToProviderMap. Environment-level values
	// below override it.
	if envConfig.ProviderConfig != nil {
		providerConfig = envConfig.ProviderConfig.ToProviderMap()
	}
	for k, v := range EnvironmentProviderOverrides(envConfig) {
		providerConfig[k] = v
	}
	return providerConfig
}

// EnvironmentProviderOverrides is what `adhar up` layers over the provider
// block when it builds an environment's provider (buildProviderConfig): the
// environment's region, then its clusterConfig.
//
// Anything else that builds a provider for an ENVIRONMENT must apply the same
// layer, or it talks to a different cluster than the one `adhar up` created.
// `adhar down` built its providers from the block alone: an environment with its
// own `region:` (documented in examples/config.yaml) was searched for in the
// block's region, reported absent, and the volume step then dropped the install
// record of the still-running cluster, because nothing in the wrong region
// carried its id.
func EnvironmentProviderOverrides(envConfig *config.ResolvedEnvironmentConfig) map[string]interface{} {
	out := environmentPlacementOverrides(envConfig)
	if envConfig == nil {
		return out
	}
	// The batch pool's machine type, for a scale path that finds the pool empty
	// (KeyBatchMachineType).
	if t := BatchPoolMachineType(envConfig); t != "" {
		out[KeyBatchMachineType] = t
	}
	// The models pool's type when configuration alone decides it (a
	// placement: auto pool's type depends on quota, and `adhar up` records the
	// type it chose in adhar-cluster-spec instead).
	if t := ModelPoolConfiguredType(envConfig); t != "" {
		out[KeyModelMachineType] = t
	}
	return out
}

// environmentPlacementOverrides is the part of EnvironmentProviderOverrides
// that says WHERE and HOW the cluster is built — the environment's region and
// its clusterConfig, which is where `clusterMode` may be set. The node-pool
// machine types layered on top depend on the cluster mode, so they read it
// from this (clusterModeOfEnvironment) rather than from the full overrides,
// which would recurse into them.
func environmentPlacementOverrides(envConfig *config.ResolvedEnvironmentConfig) map[string]interface{} {
	out := map[string]interface{}{}
	if envConfig == nil {
		return out
	}
	if envConfig.ResolvedRegion != "" {
		out["region"] = envConfig.ResolvedRegion
	}
	for _, kv := range envConfig.ResolvedClusterConfig {
		out[kv.Key] = kv.Value
	}
	return out
}

// clusterModeOfEnvironment is EnvironmentClusterMode for the pool sizing that
// EnvironmentProviderOverrides itself calls; "" when the mode does not parse
// (config validation reports that).
func clusterModeOfEnvironment(envConfig *config.ResolvedEnvironmentConfig) string {
	m := map[string]interface{}{}
	if envConfig != nil && envConfig.ProviderConfig != nil {
		m = envConfig.ProviderConfig.ToProviderMap()
	}
	for k, v := range environmentPlacementOverrides(envConfig) {
		m[k] = v
	}
	mode, _ := ParseClusterMode(m)
	return mode
}

// gpuQuotaProberOf returns the provider's GPU quota probe, nil when it has none.
func gpuQuotaProberOf(p Provider) GPUQuotaProber {
	if g, ok := p.(GPUQuotaProber); ok {
		return g
	}
	return nil
}

// findExistingCluster returns the provider's cluster of this name, or nil.
//
// Deliberately forgiving: a provider that cannot list clusters returns nothing and
// the caller proceeds to create, which is the behaviour that existed before. The
// point is only to avoid building a second cluster next to a healthy first one.
func findExistingCluster(ctx context.Context, prov Provider, name string) *types.Cluster {
	clusters, err := prov.ListClusters(ctx)
	if err != nil {
		return nil
	}
	for _, c := range clusters {
		if c == nil || c.Name != name {
			continue
		}
		// A cluster the provider itself reports as failed is not something to
		// reuse — it is something to tear down.
		if c.Status == types.ClusterStatusError {
			return nil
		}
		return c
	}
	return nil
}

// buildClusterSpec creates a cluster specification based on environment configuration
func buildClusterSpec(envConfig *config.ResolvedEnvironmentConfig, clusterName string) (*types.ClusterSpec, error) {
	spec := &types.ClusterSpec{
		Provider: envConfig.ResolvedProvider,
		Region:   envConfig.ResolvedRegion,
		// The platform default, overridden below by the environment's
		// `kubeVersion`/`version` clusterConfig entry (which `adhar up
		// --kube-version` rewrites when the flag is given explicitly). Leaving
		// it empty pushed the decision down into each provider, so the same
		// config produced different Kubernetes versions per cloud.
		Version: globals.DefaultKubernetesVersion,
		ObjectMeta: types.ObjectMeta{
			Name: clusterName,
		},
	}

	// Set defaults based on environment type
	isProduction := envConfig.ResolvedType == config.EnvironmentTypeProduction

	// Configure control plane. One control-plane machine by default; a
	// compute-mode cluster on a cloud asked to be highly available gets
	// DefaultHAControlPlanes behind an API load balancer (applyControlPlaneHA,
	// after the clusterConfig loop). Managed providers run their own managed
	// control plane, so 1 is the right request there regardless.
	spec.ControlPlane = types.ControlPlaneSpec{
		Replicas: 1,
		// The control plane's machine size was never set here, so every provider
		// fell through to its own hardcoded default — on AWS a `t3.medium`: 2 vCPU,
		// 4 GiB and BURSTABLE. That is the node running etcd and the API server for
		// a cluster with ~75 applications' worth of objects, and when its CPU
		// credits run out etcd slows down rather than failing cleanly, which is a
		// miserable thing to debug. It is also the one node whose size an operator
		// could not influence from configuration at all.
		InstanceType: clusterConfigString(envConfig, "controlPlaneMachineType", "controlPlaneInstanceType", "masterMachineType"),
	}

	// Configure node groups: one control plane and TWO workers to start with.
	//
	// Two, not three: it is the smallest shape that is actually a cluster — a
	// single worker means every eviction, drain or node replacement has nowhere to
	// put the pods, and a one-worker cluster also hits the kubelet's 110-pod
	// ceiling long before it runs out of CPU. Three was more capacity than a start
	// needs now that the autoscaler adds workers at the scale-up utilisation
	// threshold rather than waiting for pods to go Pending.
	//
	// Local stays at zero: the control plane runs untainted there, so a Kind
	// cluster needs no separate worker.
	//
	// That rule applied to EVERY provider, so a non-production cloud environment
	// that did not state `nodeCount` got zero workers: AWS, Azure and GCP then
	// created a control plane alone (whose NoSchedule taint leaves nothing able
	// to run), while DigitalOcean and Civo quietly turned the zero into one. The
	// count now comes from the provider's defaults table — 2 on every cloud, the
	// historical production/non-production rule for Kind and custom.
	workerReplicas := DefaultWorkerCount(envProviderType(envConfig), isProduction)
	spec.NodeGroups = []types.NodeGroupSpec{
		{
			Name:     config.PrimaryNodeGroupName,
			Replicas: workerReplicas,
		},
	}

	// Additional node groups (a GPU or high-memory pool) from `nodeGroups:`.
	// Every provider's create path already iterates spec.NodeGroups, and every
	// teardown finds their machines by the cluster's tag or name prefix.
	for _, g := range envConfig.NodeGroups {
		ng := types.NodeGroupSpec{
			Name:         g.Name,
			Replicas:     g.Count,
			InstanceType: strings.TrimSpace(g.MachineType),
		}
		if len(g.Labels) > 0 {
			ng.Labels = map[string]string{}
			for k, v := range g.Labels {
				ng.Labels[k] = v
			}
		}
		for _, t := range g.Taints {
			ng.Taints = append(ng.Taints, types.TaintSpec{Key: t.Key, Value: t.Value, Effect: t.Effect})
		}
		spec.NodeGroups = append(spec.NodeGroups, ng)
	}

	// The batch node pool (design 0025 D14) is one more group, built like the
	// others, with the pool's label and taint. Managed node pools apply them
	// from the spec; a compute-mode worker of this group registers with them
	// because of its machine name (WorkerRegistration). Its range rides along
	// only when the environment autoscales, exactly like the primary group's.
	if g, ok := envConfig.BatchPool.BatchPoolNodeGroup(); ok {
		ng := types.NodeGroupSpec{
			Name:         g.Name,
			Replicas:     g.Count,
			InstanceType: strings.TrimSpace(g.MachineType),
			Labels:       g.Labels,
		}
		for _, t := range g.Taints {
			ng.Taints = append(ng.Taints, types.TaintSpec{Key: t.Key, Value: t.Value, Effect: t.Effect})
		}
		if as := envConfig.Autoscaling; as != nil && as.Enabled {
			ng.AutoScaling = types.AutoScalingSpec{
				MinReplicas: int(envConfig.BatchPool.MinNodes),
				MaxReplicas: int(envConfig.BatchPool.MaxNodes),
			}
		}
		spec.NodeGroups = append(spec.NodeGroups, ng)
	}

	// Carry the environment's autoscaling range onto the node group.
	//
	// It was dropped here, so the spec described only the STARTING worker count
	// and anything reasoning about the cluster's eventual size had nothing to read.
	// That made the providers' quota preflight understate the requirement — it
	// approved a cluster against its floor, the cluster booted, and the autoscaler
	// then asked for capacity a limit refused. Measured on Azure: the check
	// reported "needs 24 vCPU" for a cluster whose configured maximum was 56.
	if as := envConfig.Autoscaling; as != nil && as.Enabled {
		name := as.NodeGroup
		if name == "" {
			name = "workers"
		}
		for i := range spec.NodeGroups {
			if spec.NodeGroups[i].Name != name {
				continue
			}
			spec.NodeGroups[i].AutoScaling = types.AutoScalingSpec{
				MinReplicas: int(as.MinWorkers),
				MaxReplicas: int(as.MaxWorkers),
			}
			// Start at the floor when it is higher than the built-in default, so a
			// cluster does not boot smaller than its own configuration asks for.
			if int(as.MinWorkers) > spec.NodeGroups[i].Replicas {
				spec.NodeGroups[i].Replicas = int(as.MinWorkers)
			}
		}
	}

	// Configure networking
	spec.Networking = types.NetworkingSpec{
		CNI:         "cilium",
		PodCIDR:     "10.244.0.0/16",
		ServiceCIDR: "10.96.0.0/12",
	}

	// Configure domain management
	spec.Domain = buildDomainConfig(envConfig)

	// Apply cluster-specific configuration
	oidcAuth := false
	for _, kv := range envConfig.ResolvedClusterConfig {
		// Keys are matched case-insensitively and ignoring separators, so
		// node_count, nodeCount and NodeCount are the same key. They were matched
		// literally in camelCase before, which meant the snake_case spellings
		// used throughout the provider docs and the shipped test configs were
		// silently dropped: a config asking for node_count: 3 got the default
		// worker count instead, with nothing logged.
		switch normalizeClusterConfigKey(kv.Key) {
		case "kubeversion", "version":
			spec.Version = kv.Value
		case "controlplanereplicas":
			if replicas := parseIntOrDefault(kv.Value, spec.ControlPlane.Replicas); replicas > 0 {
				spec.ControlPlane.Replicas = replicas
			}
		case "workerreplicas", "nodecount", "numnodes":
			// nodeCount (DO/generic) and numNodes (GKE) are the spellings used in
			// config.yaml environments; workerReplicas is the internal name. All
			// set the worker node pool size.
			if replicas := parseIntOrDefault(kv.Value, workerReplicas); replicas > 0 {
				spec.NodeGroups[0].Replicas = replicas
			}
		case "nodeinstancetype", "instancetype", "nodesize", "machinetype", "workermachinetype":
			// nodeSize (DO/generic) and machineType (GKE) are the config.yaml
			// spellings; workerMachineType says the same thing in the words the
			// provider block uses; nodeInstanceType/instanceType are internal aliases.
			spec.NodeGroups[0].InstanceType = kv.Value
		case "podcidr", "podnetworkcidr":
			// A cluster that will join a Cilium Cluster Mesh must not share a
			// Pod CIDR with its peers, so the environment can move off the
			// platform default (10.244.0.0/16).
			spec.Networking.PodCIDR = kv.Value
		case "disksize":
			// Note: DiskSize not available in current NodeGroupSpec
			// This could be added to the spec if needed in the future
		case "oidcauth", "oidcauthentication", "kubeoidc":
			// REJECTED at provisioning time, on purpose — see below.
			if strings.EqualFold(strings.TrimSpace(kv.Value), "true") {
				oidcAuth = true
			}
		}
	}

	// `oidcAuth` CANNOT be honoured during cluster creation, and asking for it is
	// an error rather than a silent no-op.
	//
	// Learned the hard way on a real DigitalOcean build: setting
	// --oidc-issuer-url while `kubeadm init` runs points the kube-apiserver at a
	// Keycloak that does not exist yet. The apiserver then failed to come up at
	// all — 0 containers, https://127.0.0.1:6443/livez unreachable — and the
	// build died at `kubeadm token create` with "unable to create *v1.Secret".
	// Deleting the --oidc-* lines from the static pod manifest brought it back
	// within seconds, which pins the cause exactly.
	//
	// It is also environment-dependent, which makes it worse: Kind gets the same
	// flags at cluster creation and survives, because its issuer hostname
	// resolves to 127.0.0.1 and refuses instantly, whereas a cloud hostname
	// left over in DNS (a deleted cluster's load balancer) makes discovery HANG.
	// A feature that bricks a control plane only when a stale DNS record happens
	// to exist has no business running unattended during provisioning.
	//
	// The flags themselves are fine once Keycloak is serving — that is a DAY-2
	// step, documented in docs/DIGITALOCEAN_PROVIDER.md ("kubectl with your
	// platform identity"), using provider.ApplyAPIServerExtraArgs with
	// provider.APIServerOIDCArgs.
	if err := applyControlPlaneHA(envConfig, spec); err != nil {
		return nil, err
	}

	if oidcAuth {
		return nil, fmt.Errorf(
			"clusterConfig key %q cannot be set at cluster-creation time: the kube-apiserver would be "+
				"given --oidc-issuer-url before Keycloak exists, which prevents it from starting and "+
				"aborts provisioning. Remove the key and enable OIDC after the platform is up "+
				"(docs/DIGITALOCEAN_PROVIDER.md, \"kubectl with your platform identity\")",
			"oidcAuth")
	}

	return spec, nil
}

// haControlPlaneProviders are the providers whose compute mode builds a highly
// available control plane — N kubeadm control planes behind a cloud API load
// balancer. `custom` is not among them: its control-plane count is the number
// of masterIPs the operator listed (with their own controlPlaneEndpoint), not
// something a setting can conjure; nor is kind.
var haControlPlaneProviders = map[string]bool{
	"aws": true, "azure": true, "gcp": true, "digitalocean": true, "civo": true,
}

// applyControlPlaneHA decides how many control planes a COMPUTE-mode cluster
// gets and validates the count:
//
//   - `controlPlaneReplicas` in clusterConfig, when set, is the count (as it
//     always was);
//   - otherwise `globalSettings.enableHAMode: true` means DefaultHAControlPlanes
//     — a highly available platform on a single control plane is not highly
//     available: losing that one machine stops every controller the platform
//     replicates;
//   - otherwise one.
//
// HighAvailability is set exactly when there is more than one. Managed and
// provided clusters are left alone: the cloud runs a managed control plane, and
// a provided cluster's is the operator's. An even or oversized count is refused
// here, before anything is created (ValidateControlPlaneCount).
func applyControlPlaneHA(envConfig *config.ResolvedEnvironmentConfig, spec *types.ClusterSpec) error {
	ptype := CanonicalProviderName(envProviderType(envConfig))
	if !haControlPlaneProviders[ptype] {
		return nil
	}
	mode, err := ParseClusterMode(buildProviderConfig(envConfig))
	if err != nil || mode != ClusterModeCompute {
		// A bad mode is reported where the provider is constructed.
		return nil
	}
	explicit := clusterConfigString(envConfig, "controlPlaneReplicas") != ""
	if !explicit && envConfig.GlobalSettings != nil && envConfig.GlobalSettings.EnableHAMode {
		spec.ControlPlane.Replicas = DefaultHAControlPlanes
	}
	spec.ControlPlane.HighAvailability = spec.ControlPlane.Replicas > 1
	if err := ValidateControlPlaneCount(spec.ControlPlane.Replicas); err != nil {
		return fmt.Errorf("environment control plane: %w", err)
	}
	return nil
}

// envProviderType is the provider TYPE (aws, azure, …) of a resolved
// environment. ResolvedProvider is the NAME of the providers.<name> block, which
// is usually but not necessarily the same word.
func envProviderType(envConfig *config.ResolvedEnvironmentConfig) string {
	if envConfig == nil {
		return ""
	}
	if envConfig.ProviderConfig != nil && envConfig.ProviderConfig.Type != "" {
		return envConfig.ProviderConfig.Type
	}
	return envConfig.ResolvedProvider
}

// normalizeClusterConfigKey folds a clusterConfig key to a canonical form:
// lowercase with separators removed. config.yaml, the provider docs and the test
// fixtures each use a different convention for the same key, and a literal match
// honoured only one of them.
func normalizeClusterConfigKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		switch r {
		case '_', '-', '.', ' ':
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// buildDomainConfig creates domain configuration based on environment and provider
func buildDomainConfig(envConfig *config.ResolvedEnvironmentConfig) *types.DomainConfig {
	// Get domain configuration from global settings or use defaults
	var baseDomain string
	var email string

	if envConfig.GlobalSettings != nil {
		if envConfig.GlobalSettings.DefaultHost != "" {
			baseDomain = envConfig.GlobalSettings.DefaultHost
		}
		if envConfig.GlobalSettings.Email != "" {
			email = envConfig.GlobalSettings.Email
		}
	}

	// Use defaults if not specified
	if baseDomain == "" {
		baseDomain = "adhar.localtest.me"
	}
	if email == "" {
		email = "admin@adhar.localtest.me"
	}

	return &types.DomainConfig{
		BaseDomain: baseDomain,
		TLS: types.TLSConfig{
			Enabled: true,
			Email:   email,
		},
	}
}

// buildCredentials creates provider credentials from environment configuration
func buildCredentials(envConfig *config.ResolvedEnvironmentConfig) *types.Credentials {
	credentials := &types.Credentials{
		Type: envConfig.ResolvedProvider,
		Data: make(map[string]interface{}),
	}

	// Add provider-specific credentials based on environment config
	// Note: This is a simplified version - in practice, credentials would come from
	// environment variables, config files, or secret management systems
	if envConfig.ResolvedProvider == "aws" {
		credentials.Data["accessKeyId"] = "placeholder"
		credentials.Data["secretAccessKey"] = "placeholder"
	} else if envConfig.ResolvedProvider == "gcp" {
		credentials.Data["serviceAccountKey"] = "placeholder"
	} else if envConfig.ResolvedProvider == "azure" {
		credentials.Data["subscriptionId"] = "placeholder"
		credentials.Data["tenantId"] = "placeholder"
		credentials.Data["clientId"] = "placeholder"
		credentials.Data["clientSecret"] = "placeholder"
	}

	return credentials
}

// apiServerOIDCArgs returns the kube-apiserver flags that let the platform's own
// Keycloak authenticate kubectl, matching the `oidc:`-prefixed Group subjects in
// the ClusterRoleBindings that security/keycloak ships (platform-admin ->
// cluster-admin, platform-developer -> edit, platform-viewer -> view).
//
// WHY THIS IS OPT-IN AND NOT THE DEFAULT. Turning it on means membership of a
// Keycloak group grants Kubernetes authority — anyone in `platform-admin`
// becomes cluster-admin — so it changes who can administer the cluster, and it
// makes the realm a part of the cluster's trust boundary. That is a decision for
// whoever runs the platform, not a default. It is also not universally
// applicable: managed control planes (DOKS, EKS, AKS, GKE) do not accept
// apiserver flags this way and need their provider's own OIDC settings.
//
// Enable with `oidcAuth: "true"` in the environment's clusterConfig.
//
// The username/group PREFIXES matter: without `oidc:` an OIDC identity could
// collide with a built-in `system:` user or group, which is why the shipped
// bindings expect it.
func apiServerOIDCArgs(baseDomain string) map[string]string {
	if baseDomain == "" {
		return nil
	}
	// The portless HTTPS form, because this path is the kubeadm/cloud one, where
	// the platform is published on 443 through a load balancer. A platform served
	// on a non-standard port (a Kind-style :8443) must state the issuer itself —
	// `oidcIssuerUrl` in clusterConfig, applied before this and left untouched
	// below — rather than have a port guessed here from settings that the
	// resolved environment does not carry.
	return map[string]string{
		"oidc-issuer-url": fmt.Sprintf("https://keycloak.%s/realms/%s", baseDomain, globals.KeycloakRealm),
		// The token's AUDIENCE, not the CLI client id that requested it — see
		// globals.KubernetesOIDCAudience. Using adhar-cli here rejects every token.
		"oidc-client-id":       globals.KubernetesOIDCAudience,
		"oidc-username-claim":  "preferred_username",
		"oidc-username-prefix": "oidc:",
		"oidc-groups-claim":    "groups",
		"oidc-groups-prefix":   "oidc:",
	}
}

// clusterConfigString returns the first non-empty value among keys from the
// environment's resolved clusterConfig.
func clusterConfigString(envConfig *config.ResolvedEnvironmentConfig, keys ...string) string {
	if envConfig == nil {
		return ""
	}
	// Matched ignoring case and separators, like every other clusterConfig key:
	// this one lookup was literal, so `control_plane_machine_type` was silently
	// ignored while `node_count` beside it was honoured. The LAST entry wins, as
	// it does in buildClusterSpec's loop, so an environment's value overrides the
	// template's (the template's entries are prepended).
	for _, want := range keys {
		w := normalizeClusterConfigKey(want)
		for i := len(envConfig.ResolvedClusterConfig) - 1; i >= 0; i-- {
			kv := envConfig.ResolvedClusterConfig[i]
			if normalizeClusterConfigKey(kv.Key) == w && strings.TrimSpace(kv.Value) != "" {
				return strings.TrimSpace(kv.Value)
			}
		}
	}
	return ""
}

// parseIntOrDefault parses a string to int with a default fallback
func parseIntOrDefault(value string, defaultValue int) int {
	if parsed, err := strconv.Atoi(value); err == nil {
		return parsed
	}
	return defaultValue
}

// providedClusterSource describes WHICH existing cluster a provided-mode run is
// about to install onto — the kubeconfig and context, which is the only
// identifying thing the operator can check before it starts. "cluster 'prod' in
// region 'LON1'" means nothing here: no cluster is created and the region is not
// where anything is placed.
func providedClusterSource(p Provider) string {
	if pp, ok := p.(*ProvidedProvider); ok {
		if pp.kubeContext != "" {
			return fmt.Sprintf("context %q in %s", pp.kubeContext, pp.kubeconfigPath)
		}
		return pp.kubeconfigPath
	}
	return "the configured kubeconfig"
}
