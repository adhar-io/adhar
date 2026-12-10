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

package events

import "strings"

// The event taxonomy: `io.adhar.<domain>.<object>.<verb>`.
//
// Three parts, in that order, because that is the order a consumer narrows by —
// first the domain it cares about, then the object, then what happened to it.
// A flat namespace (`io.adhar.nodeadded`) cannot be subscribed to by domain,
// and a deeper one buys nothing.
//
// Verbs are PAST TENSE and describe a fact, never an intention. `created`, not
// `create`: an event is a record of something that already happened, and a bus
// carrying commands is an API with no error channel.
const (
	// Platform and component lifecycle — what `adhar up` and the AdharPlatform
	// controller do.
	TypePlatformReconciled = "io.adhar.platform.platform.reconciled"
	TypePlatformFailed     = "io.adhar.platform.platform.failed"
	TypeComponentReady     = "io.adhar.platform.component.ready"
	TypeComponentFailed    = "io.adhar.platform.component.failed"

	// Cluster shape — nodes, scaling, and the fleet.
	TypeNodeAdded           = "io.adhar.cluster.node.added"
	TypeNodeRemoved         = "io.adhar.cluster.node.removed"
	TypeScaleRefused        = "io.adhar.cluster.scale.refused"
	TypeDataPlaneRegistered = "io.adhar.cluster.dataplane.registered"
	TypeDataPlaneRemoved    = "io.adhar.cluster.dataplane.removed"

	// Tenancy — the ADR-0026 hierarchy.
	TypeOrganisationCreated = "io.adhar.tenancy.organisation.created"
	TypeTeamCreated         = "io.adhar.tenancy.team.created"
	TypeProjectCreated      = "io.adhar.tenancy.project.created"

	// Delivery — GitOps, packages and the paved road.
	TypeRepositoryPushed   = "io.adhar.delivery.repository.pushed"
	TypePackageSynced      = "io.adhar.delivery.package.synced"
	TypePackageDegraded    = "io.adhar.delivery.package.degraded"
	TypeCustomPackageReady = "io.adhar.delivery.custompackage.ready"
	TypePipelineSucceeded  = "io.adhar.delivery.pipeline.succeeded"
	TypePipelineFailed     = "io.adhar.delivery.pipeline.failed"

	// The agent runtime.
	TypeAgentRunStarted  = "io.adhar.ai.run.started"
	TypeAgentRunFinished = "io.adhar.ai.run.finished"
	TypeAgentRunRefused  = "io.adhar.ai.run.refused"

	// Batch — the runs of BatchJobs, published by the batch observer
	// (platform/controllers/batch, design 0025 §12). Subject `<namespace>/<batchjob>`,
	// so one job's events share a partition and keep their order; the correlation
	// id is the run's UID. A run has at most one of succeeded / failed / skipped:
	// `skipped` is a run that exited 0 because there was nothing to do
	// (already-complete, duplicate, calendar), and `lost` is one ATTEMPT that
	// ended with no summary (OOM kill, SIGKILL, a node lost) or a run deleted
	// before it ended — it is emitted per lost attempt, so a run that was
	// OOM-killed and then succeeded carries both.
	TypeBatchRunRequested       = "io.adhar.batch.run.requested"
	TypeBatchRunStarted         = "io.adhar.batch.run.started"
	TypeBatchRunSucceeded       = "io.adhar.batch.run.succeeded"
	TypeBatchRunFailed          = "io.adhar.batch.run.failed"
	TypeBatchRunStopped         = "io.adhar.batch.run.stopped"
	TypeBatchRunResumed         = "io.adhar.batch.run.resumed"
	TypeBatchRunSkipped         = "io.adhar.batch.run.skipped"
	TypeBatchRunLost            = "io.adhar.batch.run.lost"
	TypeBatchScheduleHeld       = "io.adhar.batch.schedule.held"
	TypeBatchScheduleReleased   = "io.adhar.batch.schedule.released"
	TypeBatchScheduleMissed     = "io.adhar.batch.schedule.missed"
	TypeBatchDeadlineEndangered = "io.adhar.batch.deadline.endangered"
	TypeBatchDeadlineMissed     = "io.adhar.batch.deadline.missed"

	// Workflows — runs and approvals of BOTH engines (design 0026 §7.4–§7.5,
	// design 0029 §11.6). Argo Workflows runs are published by the console's
	// recorder (it watches them; there is nothing in Go to publish from), and
	// Temporal runs by the per-namespace interpreter, which also sets the
	// `engine` extension. Subject `<ns>/<workflow>` (Argo) or `<ns>/<wid>/<rid>`
	// (Temporal), `/<node>` appended for an approval. A run ends in exactly one
	// of succeeded / failed / errored / stopped (Argo) or succeeded / failed /
	// cancelled / terminated (Temporal: a cancel lets the workflow compensate, a
	// terminate does not). The ids are deterministic so a recorder restart does
	// not produce a second event: `sha256(uid:phase)[0:32]` for Argo,
	// `sha256(rid:node:transition)[0:32]` for Temporal.
	TypeWorkflowRunStarted        = "io.adhar.workflow.run.started"
	TypeWorkflowRunSucceeded      = "io.adhar.workflow.run.succeeded"
	TypeWorkflowRunFailed         = "io.adhar.workflow.run.failed"
	TypeWorkflowRunErrored        = "io.adhar.workflow.run.errored"
	TypeWorkflowRunStopped        = "io.adhar.workflow.run.stopped"
	TypeWorkflowRunCancelled      = "io.adhar.workflow.run.cancelled"
	TypeWorkflowRunTerminated     = "io.adhar.workflow.run.terminated"
	TypeWorkflowApprovalRequested = "io.adhar.workflow.approval.requested"
	TypeWorkflowApprovalDecided   = "io.adhar.workflow.approval.decided"
	TypeWorkflowTemplatePublished = "io.adhar.workflow.template.published"

	// Resilience — game days (design 0026 §8.9). Evidence, so its topic keeps
	// ninety days. Subjects: `<ns>/<plan>` for a game day, `<ns>/<run>` for its
	// report, `<ns>/<run>/<checkpoint>` for a checkpoint, `<env-ns>/<engine>`
	// for a fault, `platform` for the safety lever.
	TypeGameDayScheduled    = "io.adhar.resilience.gameday.scheduled"
	TypeGameDayStarted      = "io.adhar.resilience.gameday.started"
	TypeGameDayAborted      = "io.adhar.resilience.gameday.aborted"
	TypeGameDayCompleted    = "io.adhar.resilience.gameday.completed"
	TypeCheckpointRequested = "io.adhar.resilience.checkpoint.requested"
	TypeCheckpointDecided   = "io.adhar.resilience.checkpoint.decided"
	TypeFaultInjected       = "io.adhar.resilience.fault.injected"
	TypeFaultReverted       = "io.adhar.resilience.fault.reverted"
	TypeReportFinalized     = "io.adhar.resilience.report.finalized"
	TypeSafetyLeverEngaged  = "io.adhar.resilience.safetylever.engaged"
	TypeSafetyLeverReleased = "io.adhar.resilience.safetylever.released"
)

// The workflow engines an `io.adhar.workflow.*` event names in its `engine`
// extension. Absent means Argo Workflows, which published before the
// extension existed.
const (
	EngineArgo     = "argo"
	EngineTemporal = "temporal"
)

// The topics. One per DOMAIN, not one per type: a consumer interested in
// cluster shape wants every node event without enumerating them, and Kafka
// partitions are the unit of ordering — splitting one domain across topics
// throws away the ordering between `node.added` and `node.removed` that makes
// the stream readable.
const (
	TopicPlatform = "adhar.platform"
	TopicCluster  = "adhar.cluster"
	TopicTenancy  = "adhar.tenancy"
	TopicDelivery = "adhar.delivery"
	TopicAI       = "adhar.ai"
	TopicBatch    = "adhar.batch"
	// Runs and approvals of both workflow engines.
	TopicWorkflow = "adhar.workflow"
	// Game days: evidence, kept ninety days.
	TopicResilience = "adhar.resilience"
)

// Topics is every topic the platform publishes to, which the manifests must
// declare. Enumerated here so the Go taxonomy and the KafkaTopic objects cannot
// drift: a type routed to a topic that does not exist is accepted by the bridge
// and then silently auto-created with the broker's defaults (one partition, the
// broker's retention), which is not what any of these want.
var Topics = []string{TopicPlatform, TopicCluster, TopicTenancy, TopicDelivery, TopicAI, TopicBatch, TopicWorkflow, TopicResilience}

// TopicFor routes an event type to its topic by DOMAIN — the second segment of
// the type. Deriving it rather than keeping a map means a new event type is
// routed correctly the moment it is named, and a type in an unknown domain is
// reported rather than quietly dropped.
func TopicFor(eventType string) (string, bool) {
	rest, ok := strings.CutPrefix(eventType, TypePrefix)
	if !ok {
		return "", false
	}
	domain, _, ok := strings.Cut(rest, ".")
	if !ok || domain == "" {
		return "", false
	}
	topic := "adhar." + domain
	for _, known := range Topics {
		if known == topic {
			return topic, true
		}
	}
	return "", false
}
