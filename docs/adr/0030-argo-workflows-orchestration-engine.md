# ADR-0030: Argo Workflows is the platform's orchestration engine; game days are plans compiled to WorkflowTemplates

- **Status**: Accepted for the engine. Argo Workflows v4.1.6 is built (design 0026 phases W0–W2) and enabled in the production profile. The game-day half of the decision (point 6) is **Proposed**: G1, which builds the `GameDay` XRD and the step library, has not started. See [Status (2026-12-08)](#status-2026-12-08).
- **Date**: 2026-12-02 (written 2026-12-08)
- **Owners**: Platform Engineering
- **Design**: [docs/design/0026-workflows-and-gamedays.md](../design/0026-workflows-and-gamedays.md), §3 (D-1 to D-23). Citations and file references are in the design.
- **Related**: [ADR-0011](0011-shared-platform-namespace.md), [ADR-0014](0014-package-lifecycle-operations.md), [ADR-0026](0026-concept-hierarchy.md), [ADR-0028](0028-batch-scheduler.md) (batch), [ADR-0029](0029-temporal-alongside-argo-workflows.md) (Temporal beside Argo; amends point 1)

## Context

On 2026-11-03 the user asked for three things: Argo Workflows as an enterprise platform service, a Workflows module in the console with a drag-and-drop designer, and real, safe game days. Design 0026 §2 found where things stood:

- **The package was unsafe to enable.** `application/argo-workflows` vendored v4.1.2, which is affected by two High advisories (artifact path traversal, and a cross-namespace archive IDOR); both are fixed in 4.1.4. Its SSO mapped `platform-admin` to `cluster-admin`, and it shipped a 1,000,000 PriorityClass with `PreemptLowerPriority`. It also had no resources and no archive, and its artifacts pointed at Kubeflow's bucket. The package was disabled in every profile.
- **A second Argo was on its way in.** Litmus 3.33.0's chaos-infrastructure manifest installs its own Argo v3.3.1 `workflow-controller` and CRDs.
- **The control plane is the binding constraint.** On 2026-11-03 the master was at 96% memory, with 354 CRDs served. The full v4 CRDs would add about 4.8 MiB of schema.
- **argo-server has no per-user impersonation.** Argo places no restriction on which service account in a namespace a workflow uses.
- **Game days were unsafe.** The console's game days were Argo `Workflow`s built in the browser. Their service account was bound cluster-wide to `k8s-chaos-admin` (secrets, pods/exec, nodes patch). Their checker step, `litmus-checker`, exits 0 without reading the verdict. And the scorer counted the promotion gate's chaos runs as game days.
- **Other tools already own neighbouring jobs.** Tekton runs CI, Argo CD deploys, Kargo promotes, Dagster runs analytics DAGs, Volcano schedules batch capacity (ADR-0028), and Dapr Workflows runs in-application code workflows.

## Decision

1. **Argo Workflows is the platform's orchestration engine, with one controller per cluster** (D-1, INV-1). It is pinned to **v4.1.6**, with the floor guarded. It orchestrates containers, Kubernetes resources, HTTP calls and approvals, as well as ops automation, batch orchestration and game days. Litmus injects faults but never brings its own Argo: Kyverno `adhar-argo-single-controller` enforces this. *Amended by ADR-0029:* Temporal runs beside Argo for durable, long-running and human-in-the-loop work.
2. **The package is hardened before it is switched on** (D-2, D-3, D-9 to D-12):
   - minimal CRDs;
   - resources and `enableServiceLinks: false` on every container, and no preempting PriorityClass;
   - a Postgres archive through a `Database` XR (60 days), with `nodeStatusOffLoad` off and live runs kept by TTL;
   - Argo CD does not track run objects (`Workflow`, `WorkflowTaskResult`, `WorkflowTaskSet`, `WorkflowArtifactGCTask`);
   - the native UI is for platform staff only, with no cluster-admin mapping;
   - no team artifact repository until scoped S3 credentials exist.
   The package is on in production and off locally (`localSafe: true`, opt-in).
3. **Tenancy** (D-6, D-7):
   - Team workflows run in their project's home and environment namespaces, as `adhar-workflow`. Reserved platform service accounts are refused.
   - In workload namespaces a `Workflow` may only reference a saved WorkflowTemplate. In test and prod, definitions are admitted only from Argo CD or Crossplane.
   - Drafts are dev-tier WorkflowTemplates with an expiry.
4. **The console works through its own user-identity gateway first** (D-4, D-5). It calls argo-server only through the BFF, and only for what argo-server alone serves: archive, retry, approvals, lint and artifacts. Each such call is authorised as the user and pinned to a namespace, with the user's token, or else a short-lived TokenRequest after a SubjectAccessReview.
5. **Authoring is GitOps-first and YAML-first** (D-8, D-20, D-21):
   - The designer's graph is a projection of a parsed YAML document, so hand-written templates open and their comments and unknown fields survive.
   - Saving opens a Gitea PR into the app repository (`deploy/base/workflows/`, which Kargo promotes) or into the project repository (`automation/`).
   - The CLI is `adhar workflow` (alias `wf`).
6. **Game days are `GameDay` plans compiled to WorkflowTemplates** (D-13 to D-17, D-19):
   - A `GameDay` XR in the project home namespace is compiled by a trusted composition into a WorkflowTemplate. The composition draws only on a vetted, Go-implemented step library (preflight, guard, fault, load, recover, checkpoint, revert, collect) running the platform image.
   - Every run carries an immutable snapshot of its plan.
   - The safety boundary is admission on `ChaosEngine`, not the UI: catalogue faults only, no overrides, and only the requester's own non-production environments.
   - A run is protected by five abort layers, and a platform safety lever stops every run.
   - Production game days are off by default and opt-in, attended and approval-gated.
7. **Triggers** (D-18): tenants trigger workflows with `WorkflowEventBinding`s. Only the platform owns Argo Events Sensors, on one shared Kafka EventBus.

## Alternatives considered

| Alternative | Why not |
|---|---|
| Let Litmus run its own Argo controller | Two controllers and two sets of CRDs at different major versions on one API server (F-6). Litmus is the fault engine only. |
| Full v4 CRDs | About +30% on the schema an API server at 96% memory already serves (F-7). Validation comes from argo-server lint and Kyverno instead. Full CRDs stay an opt-in. |
| Controller-wide `templateReferencing: Strict` | It would break Kubeflow and the platform's ad-hoc runs. Kyverno enforces template-only runs per namespace instead (D-7). |
| The console calls argo-server for everything | argo-server cannot impersonate, so its `sso` mode maps users to fixed service accounts, and the archive endpoint had an IDOR. The gateway reads Kubernetes objects as the user (F-3, D-5). |
| Per-team controllers (`instanceID`) | One controller per team costs pods and a CRD-level upgrade path per team. It is a non-goal. |
| Tekton or Dagster as the general orchestrator | Tekton is the CI engine (`app-ci`) and Dagster serves data teams; each stays on its own concern (§4.2). |
| Game days as browser-built `Workflow`s (the MVP) | The browser decides what runs, under a cluster-wide chaos-admin identity. A plan compiled by a trusted composition can be reviewed, versioned and admitted. |
| ChaosCenter's execution plane | It brings its own Argo and a "connect infrastructure" path. It stays an optional hub UI, and that path is blocked by policy (D-17). |

## Consequences

### Positive

- One engine, one upgrade path, one archive, and one set of dashboards and alerts for every pod-per-step workflow on a cluster.
- Teams get workflows inside the same tenancy, RBAC and GitOps model as their applications. What runs in test and prod is what was merged.
- Batch (ADR-0028) and workflows meet through a contract: a `BatchJob` run is a workflow step (`adhar-batch-steps/run`). Volcano schedules capacity and Argo orchestrates.

### Trade-offs and risks

- **No package may ship a `Workflow` through Git**, because Argo CD does not track run objects. CronWorkflows and templates ship; runs are created.
- **Kyverno sits on the path of every team workflow.** Most policies fail open per DEC-4 (`failurePolicy: Ignore`), so during a Kyverno outage a team can briefly run what the policies would refuse.
- **Minimal CRDs give up schema validation**, so `kubectl explain` and Validating Admission Policy do not work on them. The designer reimplements the CRDs' CEL rules (design drift 49).
- **Team artifacts wait for scoped S3 credentials** (W5). Until then, logs after pod clean-up come from Loki.
- **Game days stay limited to the console MVP until G1 lands.** Until G0's platform half lands, the MVP also keeps its cluster-wide `k8s-chaos-admin` binding (see below).

## Status (2026-12-08)

Checked against the trees; design 0026 §14 holds the per-phase table.

- **Built, none live-accepted yet:**
  - W0, the engine: v4.1.6 and minimal CRDs, with nine Kyverno policy fixtures; on in production, off locally.
  - W1, runs, catalogue and history in the console, plus `adhar workflow`.
  - W2, the designer and test runs.
- **Half built:** G0. The console's steps are verdict gates (D-22) and its TTLs are fixed (D-23). The platform half has not started:
  - G0-1: the `adhar-chaos-gameday` ClusterRoleBinding to `k8s-chaos-admin` is still there;
  - G0-2: there is no ChaosEngine admission policy;
  - G0-3: the execution plane is still on 3.31.0;
  - G0-4: the scorer still counts gate runs as game days.
- **Not started:** W3 (GitOps publishing), W4 (schedules and triggers), W5, and G1–G3 (the `GameDay` XRD, the step library and `adhar gameday`).

Point 6 becomes Accepted when G1's acceptance passes. The rest of this ADR becomes fully verified when W0's live acceptance (design §14) is recorded.

## Why this number

Design 0026 asked for ADR-0029 (§0.2), but that record was never written. On 2026-11-29 the user gave ADR-0029 to the Temporal decision instead (design 0029). Design 0029's question Q-9 settled on 2026-12-02 that 0026's record takes ADR-0030.
