/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the file at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"adhar-io/adhar/cmd/ai"
	"adhar-io/adhar/cmd/apps"
	"adhar-io/adhar/cmd/auth"
	"adhar-io/adhar/cmd/backup"
	"adhar-io/adhar/cmd/batch"
	"adhar-io/adhar/cmd/bucket"
	"adhar-io/adhar/cmd/cache"
	"adhar-io/adhar/cmd/cluster"
	"adhar-io/adhar/cmd/compliance"
	"adhar-io/adhar/cmd/config"
	controllercmd "adhar-io/adhar/cmd/controller"
	"adhar-io/adhar/cmd/cost"
	"adhar-io/adhar/cmd/db"
	"adhar-io/adhar/cmd/dev"
	"adhar-io/adhar/cmd/down"
	"adhar-io/adhar/cmd/env"
	events "adhar-io/adhar/cmd/events"
	"adhar-io/adhar/cmd/fleet"
	functioncmd "adhar-io/adhar/cmd/function"
	gamedaycmd "adhar-io/adhar/cmd/gameday"
	"adhar-io/adhar/cmd/get"
	"adhar-io/adhar/cmd/gitops"
	"adhar-io/adhar/cmd/health"
	"adhar-io/adhar/cmd/help"
	"adhar-io/adhar/cmd/logs"
	"adhar-io/adhar/cmd/metrics"
	"adhar-io/adhar/cmd/migrate"
	"adhar-io/adhar/cmd/network"
	"adhar-io/adhar/cmd/pipeline"
	"adhar-io/adhar/cmd/policy"
	"adhar-io/adhar/cmd/project"
	"adhar-io/adhar/cmd/push"
	releasecmd "adhar-io/adhar/cmd/release"
	"adhar-io/adhar/cmd/repo"
	"adhar-io/adhar/cmd/restore"
	"adhar-io/adhar/cmd/scale"
	"adhar-io/adhar/cmd/secrets"
	"adhar-io/adhar/cmd/security"
	"adhar-io/adhar/cmd/service"
	"adhar-io/adhar/cmd/stack"
	"adhar-io/adhar/cmd/storage"
	"adhar-io/adhar/cmd/tenancy"
	"adhar-io/adhar/cmd/traces"
	"adhar-io/adhar/cmd/up"
	"adhar-io/adhar/cmd/upgrade"
	"adhar-io/adhar/cmd/version"
	"adhar-io/adhar/cmd/webhook"
	workflowcmd "adhar-io/adhar/cmd/workflow"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"

	_ "k8s.io/client-go/plugin/pkg/client/auth" // Required for cloud provider auth plugins

	// Import providers to ensure they register themselves
	_ "adhar-io/adhar/platform/providers/aws"
	_ "adhar-io/adhar/platform/providers/azure"
	_ "adhar-io/adhar/platform/providers/civo"
	_ "adhar-io/adhar/platform/providers/custom"
	_ "adhar-io/adhar/platform/providers/digitalocean"
	_ "adhar-io/adhar/platform/providers/gcp"
	_ "adhar-io/adhar/platform/providers/kind"
)

func main() {
	// Set the globals from the version package (which is set via ldflags)
	globals.Version = version.Version
	globals.GitCommit = version.GitCommit
	globals.BuildDate = version.BuildDate

	// Initialize platform logger with default configuration
	logger.Init(logger.DefaultConfig())

	// Handle Graceful Shutdown
	interrupted := make(chan os.Signal, 1)
	defer close(interrupted)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupted)

	ctx, cancel := context.WithCancelCause(context.Background())

	go func() {
		select {
		case <-interrupted:
			cancel(fmt.Errorf("command interrupted"))
		}
	}()

	// Execute the root command
	if err := Execute(ctx); err != nil {
		logger.Error("Command execution failed", err, map[string]interface{}{
			"command": os.Args,
		})
		os.Exit(1)
	}
}

func init() {
	// Register command groups so related commands are visually grouped in help.
	RegisterCommandGroups()

	// Assign each command to a persona group for a tidy, discoverable help layout.
	// Develop — build, ship & self-serve resources.
	tenancy.OrganisationCmd.GroupID = GroupDevelop
	tenancy.TeamCmd.GroupID = GroupDevelop
	project.ProjectCmd.GroupID = GroupDevelop
	apps.ApplicationCmd.GroupID = GroupDevelop
	functioncmd.FunctionCmd.GroupID = GroupDevelop
	batch.BatchCmd.GroupID = GroupDevelop
	gamedaycmd.GameDayCmd.GroupID = GroupOperate
	workflowcmd.WorkflowCmd.GroupID = GroupDevelop
	pipeline.PipelineCmd.GroupID = GroupDevelop
	gitops.GitOpsCmd.GroupID = GroupDevelop
	service.RoutesCmd.GroupID = GroupDevelop
	db.DatabaseCmd.GroupID = GroupDevelop
	bucket.BucketCmd.GroupID = GroupDevelop
	cache.CacheCmd.GroupID = GroupDevelop
	repo.RepoCmd.GroupID = GroupDevelop
	releasecmd.ReleaseCmd.GroupID = GroupDevelop
	ai.AICmd.GroupID = GroupDevelop
	storage.StorageCmd.GroupID = GroupDevelop
	env.EnvironmentCmd.GroupID = GroupDevelop

	// Observe — health, logs, metrics & traces.
	get.GetCmd.GroupID = GroupObserve
	health.HealthCmd.GroupID = GroupObserve
	logs.LogsCmd.GroupID = GroupObserve
	metrics.MetricsCmd.GroupID = GroupObserve
	traces.TracesCmd.GroupID = GroupObserve
	network.NetworkCmd.GroupID = GroupObserve
	events.EventsCmd.GroupID = GroupObserve

	// Operate — day-2 operations.
	cluster.ClusterCmd.GroupID = GroupOperate
	scale.ScaleCmd.GroupID = GroupOperate
	backup.BackupCmd.GroupID = GroupOperate
	restore.RestoreCmd.GroupID = GroupOperate
	upgrade.UpgradeCmd.GroupID = GroupOperate

	// Administer — platform lifecycle & governance.
	up.UpCmd.GroupID = GroupAdminister
	stack.StackCmd.GroupID = GroupAdminister
	down.DownCmd.GroupID = GroupAdminister
	controllercmd.ControllerCmd.GroupID = GroupAdminister
	config.ConfigCmd.GroupID = GroupAdminister
	// Secrets sits with config, not with Develop: an application may read or
	// create either, but WHO may, where they live and how they rotate is a
	// platform-administration decision.
	secrets.SecretsCmd.GroupID = GroupAdminister
	auth.AuthCmd.GroupID = GroupAdminister
	fleet.FleetCmd.GroupID = GroupAdminister
	cost.CostCmd.GroupID = GroupAdminister
	compliance.ComplianceCmd.GroupID = GroupAdminister
	policy.PolicyCmd.GroupID = GroupAdminister
	security.SecurityCmd.GroupID = GroupAdminister
	webhook.WebhookCmd.GroupID = GroupAdminister

	// A migration is a kind of upgrade, so the staged migrations hang off
	// `adhar upgrade` instead of a separate top-level verb.
	for _, m := range migrate.Migrations() {
		upgrade.UpgradeCmd.AddCommand(m)
	}

	// Utilities.
	version.VersionCmd.GroupID = GroupUtilities
	help.HelpCmd.GroupID = GroupUtilities

	// Add modular commands
	AddCommand(
		up.UpCmd,                    // Up command for platform creation
		stack.StackCmd,              // Stack command: the platform's own packages (list/enable/disable/sync)
		down.DownCmd,                // Down command for platform teardown
		controllercmd.ControllerCmd, // Controller command for adhar-controlplane manager mode
		upgrade.UpgradeCmd,          // Upgrade command: converge foundation + stack diff/sync
		get.GetCmd,                  // Get command for resource information
		events.EventsCmd,            // Events command: read the platform CloudEvents stream on Kafka
		apps.ApplicationCmd,         // Apps command for application management
		functioncmd.FunctionCmd,     // Function command for scale-to-zero workloads on Knative
		batch.BatchCmd,              // Batch command: run, watch, stop, restart and hold the platform's batch jobs
		gamedaycmd.GameDayCmd,       // GameDay command: plan, run and decide game days; the chaos safety lever
		workflowcmd.WorkflowCmd,     // Workflow command: run, watch, approve, retry and stop Argo Workflows runs
		push.PushCmd,                // Push command: runs new-service (Deployment + Service; app-ci builds)
		dev.DevCmd,                  // Dev command: the inner loop — sync the working tree to a dev namespace
		bucket.BucketCmd,            // Bucket command: self-service S3 object storage
		cache.CacheCmd,              // Cache command: self-service Valkey/Redis in-memory cache
		repo.RepoCmd,                // Repo command: a team's repository + CI webhook + image project
		releasecmd.ReleaseCmd,       // Release command: promote a freight into an environment (Kargo)
		ai.AICmd,                    // AI command: ask, investigate and act through the platform's AI data plane
		cluster.ClusterCmd,          // Cluster command for cluster management
		fleet.FleetCmd,              // Fleet command: operate every registered workload cluster as one
		cost.CostCmd,                // Cost command: showback per namespace against declared budgets
		compliance.ComplianceCmd,    // Compliance command: control posture and auditor-ready evidence
		config.ConfigCmd,            // Config command for configuration management
		env.EnvironmentCmd,          // Environment command for environment management
		health.HealthCmd,            // Health command for platform health monitoring
		logs.LogsCmd,                // Logs command for centralized logging
		security.SecurityCmd,        // Security command for security operations

		auth.AuthCmd,            // Auth command for authentication and authorization
		gitops.GitOpsCmd,        // GitOps command for GitOps operations
		network.NetworkCmd,      // Network command for network diagnostics
		db.DatabaseCmd,          // DB command for database management
		metrics.MetricsCmd,      // Metrics command for metrics management
		traces.TracesCmd,        // Traces command for distributed tracing
		pipeline.PipelineCmd,    // Pipeline command for CI/CD pipelines
		storage.StorageCmd,      // Storage command for storage management
		tenancy.OrganisationCmd, // Organisation command: the top of the ownership hierarchy
		tenancy.TeamCmd,         // Team command: the teams that own projects
		project.ProjectCmd,      // Project command for the ownership hierarchy (org/team/project)
		webhook.WebhookCmd,      // Webhook command for webhook management
		secrets.SecretsCmd,      // Secrets command for secrets management
		service.ServiceCmd,      // Service command for service management
		scale.ScaleCmd,          // Scale command for resource scaling
		backup.BackupCmd,        // Backup command for backup management
		restore.RestoreCmd,      // Restore command for restoration
		policy.PolicyCmd,        // Policy command for policy management
		help.HelpCmd,            // Help command for enhanced help
		version.VersionCmd,      // Version command for version information
	)
}
