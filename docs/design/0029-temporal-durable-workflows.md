# Low-Level Design — Temporal Durable Workflows alongside Argo Workflows

Written 2026-11-29 (SGT); revised the same day after an adversarial review (Appendix A).

| | |
|---|---|
| Status (2026-12-10) | **Built; enabled in both profiles since 2026-12-07; not yet accepted on a cloud cluster beyond T1.** T0 and T1 were accepted on throw-away Kind clusters (§13.3.1, §13.3.2) and T1 largely on EKS (the T1 row). T2–T5 and the buildable T6 items are built and tested but not live-accepted. T6-2 is refused by the pinned server (V-33); T6-1, T6-7, T6-10 and the T5 wait-for-event node were declined by the user on 2026-12-10. Per-phase evidence and drift are in the table at the top of §14. |
| Decision record | [ADR-0029](../adr/0029-temporal-alongside-argo-workflows.md) (Accepted 2026-12-07) |

This is the single, authoritative design for what the user asked for on 2026-11-29:

> "Can we enhance the Workflow with fully support of custom workflow using Temporal open source, build full integration, templates, monitoring, composability etc. Improve the drag and drop builder experience, animation, smoothness and fully functional."

It adds **Temporal** as a second, durable workflow engine **beside** Argo Workflows (design [0026](0026-workflows-and-gamedays.md)). The console's existing Workflows module, its YAML-first designer, its BFF and the `adhar workflow` CLI grow an engine dimension rather than a parallel tree. The canvas runs on Temporal through a platform-owned **interpreter** workflow. Every project gets its own Temporal namespaces. **People never hold Temporal write access:** every human action (start, approve, signal, cancel, terminate, reset) is a Kubernetes object created as that person, admitted by Kyverno and carried out by the namespace's interpreter, and every human read reaches Temporal with a token minted for that person.

The document covers the goals and invariants, the platform package, the control-plane objects, the interpreter, the console and CLI, the builder upgrade, the Java kit module and templates, monitoring, a security and multi-tenancy review, risks, and a phased plan with per-repo work packages. The companion decision record is [ADR-0029](../adr/0029-temporal-alongside-argo-workflows.md).

**Inputs.** Three research notes (server and operations, interpreter/SDK/kit, console/builder/monitoring) and one adversarial review were written for this design on 2026-11-29. They live in a session scratchpad that does not survive a reboot, so every fact this design depends on is restated here with its evidence. External facts carry `[S#]` citations (URL and access date, §16); upstream source facts carry `path:line@tag`. Repository facts carry `path:line` references checked against the trees on 2026-11-29 (§2).

---

## 0. Read this first

### 0.1 The answer in fourteen lines

- **Two engines, one module.** Argo Workflows (v4.1.6, 0026) stays the engine for pod-per-step DAGs, batch orchestration and game days. **Temporal 1.32.2** (Helm chart 1.8.0, UI 2.58.1, never below 1.32.0 because of CVE-2026-87858) is added for durable work that runs from minutes to months: human tasks, signals, timers, sagas and code-first workflows. *(User-decided: alongside, not instead.)*
- **Tenancy.** Each Kubernetes namespace a Project owns (its home and each `<project>-<env>`) gets **two** Temporal namespaces: `<ns>` for the team's code-first workers and `<ns>.adhar` for the platform interpreter. Every Project composes them through a `TemporalNamespace` XR that only Crossplane may create. This refines the user's "one per project" decision, because Temporal authorises by namespace with no task-queue scoping (D-4, D-36, Q-1).
- **Nobody but the interpreter can write to `<ns>.adhar`.** Temporal's `write` lets its holder poll any task queue in the namespace and complete any activity by id (`common/api/metadata.go:79-88`@v1.32.2), so a namespace shared with other writers could forge snapshots, step results and approvals. The interpreter's namespace therefore has exactly one writer.
- **People hold `read` only, everywhere.** A namespace's Temporal `read` mirrors Kubernetes `view` (or more) on it. No human holds Temporal `write` or `admin`. Platform staff hold `temporal-system:read`. Only the provisioner client holds `temporal-system:admin`.
- **Human actions are Kubernetes objects.** `DurableRun` (start), `DurableApproval` (approve or reject) and `DurableRunAction` (signal, cancel, terminate, reset) are created as the person through the console gateway or the CLI. A fail-closed Kyverno policy checks that the object names its creator exactly (`request.userInfo`). Kubernetes RBAC decides who may create which kind. The interpreter carries out the request with its own credential and re-checks it against the frozen run.
- **Reads carry the person's own token**, obtained by Keycloak standard token exchange with `aud: temporal`. There is no service fallback, and Temporal is never a tool-proxy entry.
- **The native Temporal UI** is for platform staff only, behind a credential-less oauth2-proxy gate. It cannot mutate anything, because no human holds `write`.
- **The interpreter** is a Go workflow, `adhar.interpreter`, shipped in the platform image. It executes a `DurableWorkflow` document written in **Argo's DAG vocabulary**, so the designer's model, ops, layout and round-trip corpus are reused. Validation runs in the start activity, so its verdict is recorded in history and never re-evaluated on replay.
- **One interpreter Deployment per Kubernetes namespace, placed in `adhar-system`**, each with its own Keycloak client. Tenants cannot read its credential or edit its pod. It is sticky once deployed and scales to zero through KEDA in production.
- **Steps never borrow the interpreter's identity.** Container, script, HTTP, http-check and k6 steps run as `batch/v1` Jobs in the tenant namespace, under the token-less `adhar-durable-step` service account. A wrapper captures outputs. The interpreter itself makes no tenant-directed network calls.
- **Package.** `application/temporal` lives in `adhar-system`, rendered by a generator, with one CNPG `Database` (two instances in production), archival to RustFS, the internal-frontend fenced and its HTTP port closed to everyone, no admin-tools, and probe timeouts made explicit.
- **Console and CLI.** The same Workflows module gains an Engine facet, a History tab (live from one shared history long-poll per run), signals, Reset, Schedules and an `EngineAdapter` seam in the designer. `adhar workflow … --engine temporal` covers the same verbs. Builder upgrades apply to both engines.
- **Teams.** `adhar-kit-temporal` 0.1.0 wraps `temporal-spring-boot-starter` 1.41.1. Template `springboot-temporal-worker` declares a `DurableWorker` XR, whose workflow types appear in the catalogue and as canvas nodes.
- **Phasing.** T0 is the verification spikes and the package. T1 is the control plane, identity and interpreter. T2 is the console runs. T3 is the designer and builder upgrade. T4 is the kit and templates. T5 is schedules, events and composability. T6 is hardening. Everything starts after the current tenancy fixes *(user-decided)*, and the builder upgrade (T3-B) waits for the user's word on its place in the queue (Q-8).

### 0.2 Numbering, companions and provenance

- **Numbering.** The user fixed the names: this design is `0029`, paired with **ADR-0029** (`docs/adr/0029-temporal-alongside-argo-workflows.md`), as `docs/design/README.md` pairs designs with ADRs.
  - **Collision to resolve (Q-9).** Design 0026 recommended taking ADR-0029 for *its own* decision record (`0026-workflows-and-gamedays.md:53`; deliverable row `:2584`). That ADR was never written: `docs/adr/` ends at 0028. 0026's record should now take **ADR-0030**.
  - Not done here: this run may edit only this file and ADR-0029. The README rows and the 0026 amendments are T0 work package T0-9.
  - *Resolved 2026-12-08:* 0026's record is [ADR-0030](../adr/0030-argo-workflows-orchestration-engine.md), and 0026 now carries both amendments (its §1.2 and §4.2).
- **Companions:**
  - [0026](0026-workflows-and-gamedays.md), the Argo Workflows design. W1 and W2 are built offline and not yet live (`0026…md:2257`).
  - [0025](0025-batch-platform.md) / [ADR-0028](../adr/0028-batch-scheduler.md), batch.
  - [ADR-0026](../adr/0026-concept-hierarchy.md), the concept hierarchy.
  - [ADR-0011](../adr/0011-shared-platform-namespace.md), one platform namespace.
  - [ADR-0014](../adr/0014-package-lifecycle-operations.md), package lifecycle and verification evidence.
- **This design amends 0026 in two places** (D-1), both in T0-9:
  - the non-goal "A second workflow engine: no Temporal …" (`0026…md:86`);
  - the §4.2 row that gives "in-application durable code workflows" to Dapr Workflows (`0026…md:227`).
- **Provenance:**
  - **Pins.** The review re-checked every pin against upstream on 2026-11-29 (Appendix A, "pins confirmed"). The Go SDK release list and the `contrib/opentelemetry` tags were re-fetched for this revision from the GitHub API. The freshness rule (D-38) decides which pin a work package actually adopts on its start date.
  - **Upstream source** was read at server v1.32.2, chart `temporal-1.8.0`, Go SDK v1.52.0, Crossplane v2.5.0 and Argo Workflows v4.1.6 (`[S13]`, `[S47]`–`[S49]`).
  - **Repository references** were checked on 2026-11-29. Other workflows are editing the adhar-console, adhar-kit and adhar-templates trees right now, so line numbers there can move.
  - **No cluster was read.** No figure in this document is a live measurement. Each one that needs measuring is listed in §13.

### 0.3 What the review changed

The first draft let people and team workers hold Temporal `write` in the same namespace as the interpreter, and protected approvals with a BFF-signed assertion. The review showed that `write` lets its holder answer the interpreter's own workflow tasks, so no assertion check can be relied on (Appendix A, #2). This revision therefore:
- splits each Kubernetes namespace into two Temporal namespaces (D-36);
- removes people from Temporal `write` entirely and routes every human action through admitted Kubernetes objects (D-35);
- moves interpreters into `adhar-system` (D-37);
- drops the BFF signing key and its JWKS route;
- fixes the chart keys, the Database XR, replay, retries, deletion, reserved names, the descriptor gate and the other findings listed in Appendix A.

---

## 1. Goals, non-goals and invariants

### 1.1 Goals

| # | Goal |
|---|---|
| G-1 | Temporal runs as a supported platform service: patched, sized, observable, backed up, SSO-protected, multi-tenant, and safe on control planes that are already the binding constraint (0026 §13.2). |
| G-2 | Teams build **durable** workflows (minutes to months: approvals, timers, signals, sagas) in two ways. They draw them on the canvas, which runs through the interpreter, or write them as code against adhar-kit. Both kinds appear in one catalogue, one runs list and one set of dashboards. |
| G-3 | **Composability.** A canvas workflow calls code-first workflows, Argo WorkflowTemplates and BatchJobs. Argo workflows and code-first services can start canvas workflows. Canvas workflows nest. |
| G-4 | **One Workflows module and one CLI tree.** Engine is a facet. Every console action has a CLI verb. |
| G-5 | **The builder is a pleasure to use on both engines.** It drags at 60 fps, gives drop and alignment feedback, animates layout and live runs, supports multi-select, grouping and keyboard-only authoring, and shows validation on the canvas. |
| G-6 | **Isolation is no weaker than Kubernetes namespace RBAC, and integrity does not depend on who else holds Temporal `write`.** No path through Temporal lets a user, a worker or the console reach another project's executions, histories, task queues or credentials, or forge a canvas run's definition, results, approvals or provenance. Temporal adds none of the gaps being closed in parallel (§12). |
| G-7 | **Monitoring is first-class:** engine and per-project dashboards, alerts routed to the owning team, traces through the existing OpenTelemetry path, scorecard signals and lifecycle CloudEvents. |
| G-8 | **Everything ships in phases.** Each phase has acceptance criteria and guards that are mutation-tested: revert the fix and the guard fails. Each work package fits one agent session, so a usage-limit cut-off loses at most one package (§14). |

### 1.2 Non-goals

- **Replacing Argo Workflows.** The user decided Temporal runs alongside it. Game days stay Argo-only (0026 INV-4, INV-8), and the interpreter never injects faults.
- **Executing Argo `WorkflowTemplate`s on Temporal.** The interpreter runs `DurableWorkflow` documents. Argo features it cannot honour are refused, never accepted silently (§7.2).
- **Temporal `write` for people.** Nobody runs `temporal workflow signal` against the platform server. Local development uses `temporal server start-dev` (§10.3).
- **Tenants on the native Temporal UI.** It lists every namespace (§5.6).
- **Non-Java SDK modules or templates.** adhar-kit is Java only (memory `adhar-kit-java-only`). Teams may use upstream SDKs at their own risk; the `DurableWorker` contract is language-neutral (§6.5).
- **Calling a team's code *activities* from the canvas.** Canvas runs and team workers live in different Temporal namespaces, and an activity cannot be scheduled across namespaces. The canvas calls code *workflows* (§7.3). Activities across namespaces arrive with Temporal Nexus (T6-1).
- **Cross-project calls (Temporal Nexus)** before a tenancy review (T6).
- **Moving Airbyte's bundled Temporal** (`data/airbyte/manifests/install.yaml:4-7`, chart `temporal-1.9.2`, image `temporalio/auto-setup:1.27.2` at `:788`). That is a later change (memory `platform-provided-capabilities`).
- **Running the interpreter in Java or TypeScript** (D-15).
- **The community Temporal operator.** v0.22.0 supports Temporal "up to 1.28.x", below every CVE floor [S42].

### 1.3 Invariants

| ID | Invariant | Enforced by |
|---|---|---|
| **INV-T1** | **Every human read reaches Temporal with a token minted for that human** (token exchange, `aud: temporal`). **Every human mutation is a Kubernetes object created as that human.** The console never calls Temporal with a service, admin or shared credential, never falls back to one, and never sends Temporal a mutating call at all. Temporal is never a tool-proxy registry entry. | BFF client without a fallback path or a mutating method; `temporal_test.ts`; the tool-proxy guard (§15.2) |
| **INV-T2** | **No human identity holds Temporal `write` or `admin` anywhere.** Platform groups hold `temporal-system:read` only. Only the provisioner client holds `temporal-system:admin`. No role the provisioner writes names `temporal-system` or a reserved namespace (INV-T16). | Keycloak render guard; bounded `permissionsRegex`; `TestNoHumanRoleIsTemporalWrite`, `TestNoTenantRoleIsTemporalSystem` |
| **INV-T3** | **Temporal `read` on `<ns>` and `<ns>.adhar` equals Kubernetes `view` (or more) on `<ns>`.** Who may start, approve or act is Kubernetes RBAC on the three request kinds. Nothing else grants Temporal access to a person. | `TestTemporalRolesMirrorNamespaceAccess` (render of the Project composition) |
| **INV-T4** | **In `<ns>.adhar`, the interpreter's client is the only `write` holder.** A canvas run executes an admitted `DurableWorkflow` object, fetched and validated by the start activity and frozen into history, and starts only from an admitted `DurableRun`, a declared schedule or a parent interpreter run. | provisioner role layout; `TestOnlyTheInterpreterWritesItsNamespace`; `TestInterpreterRefusesAnInlineDefinition`; T1 live check |
| **INV-T5** | **Decisions and provenance are server-attested.** A request's actor is admitted only if it equals the Kubernetes `request.userInfo` (fail-closed policy P5). The interpreter re-checks approver membership and separation of duties against the **frozen** run, and verifies schedule and parent provenance with its own credential. | P5; Update handler; `TestApprovalFromAnUnlistedGroupIsRefused`, `TestSelfApprovalIsRefused`, `TestScheduleProvenanceIsVerified` (mutation-tested) |
| **INV-T6** | **Credentials never cross a Temporal namespace boundary they were not issued for.** One Keycloak client per interpreter and per `DurableWorker`, with no shared platform worker and no organisation-wide credential store for Temporal secrets. Interpreter credentials live in `adhar-system`, out of tenant reach. | composition render tests; `TestTemporalWorkerCredentialsAreNamespaceLocal` |
| **INV-T7** | **Server-internal ports are reachable only by Temporal server pods, and the internal-frontend HTTP port by nobody.** Internal-frontend gRPC 7236, history 7234, matching 7235, worker 7239 and membership 693x: server pods only. Internal-frontend HTTP 7246 and pprof 7936: nobody. Metrics 9090: Prometheus only. No admin-tools. The callback allow-list stays empty, and cross-namespace commands stay off. | CiliumNetworkPolicy; `TestTemporalInternalPortsAreFenced`, `TestInternalFrontendHTTPIsUnreachable`, `TestTemporalShipsNoAdminTools`, `TestCrossNamespaceCommandsStayOff` |
| **INV-T8** | **Every run is bounded:** tasks, total activities per execution, fan-out, parallelism, output and snapshot caps; namespace retention; a history budget with continue-as-new at a quiescent point. | `Validate` (Go) and `validate.ts` with shared vectors |
| **INV-T9** | **The canvas never loses what it does not understand.** 0026 INV-6 extends to `DurableWorkflow` documents. | `roundtrip_test.ts` Temporal corpus |
| **INV-T10** | **Interpreter and validator changes never break running executions.** Validation runs in an activity, so its verdict is recorded. Every behavioural change to workflow code is behind `workflow.GetVersion`, and CI replays a recorded history corpus from every released version, including histories recorded under the previous rule set. | `TestInterpreterReplaysEveryReleasedHistory`, `TestTighterRulesDoNotBreakRecordedRuns` (mutation-tested) |
| **INV-T11** | **Disabling the package never destroys data or tenant wiring.** The Database XR, its credential, the archive Bucket, the four CRDs and the descriptor carry `Delete=false,Prune=false`. The Project's Temporal gate is sticky. Deleting a Project deprecates its Temporal namespaces and revokes their roles; it never deletes histories. | sync options; `TestTemporalSurvivesDisable`, `TestTemporalGateIsSticky`, `TestDeletingAProjectRevokesItsTemporalRoles` |
| **INV-T12** | **Tenant-visible numbers never come through the single-tenant LGTM path.** Tenant views read Temporal APIs as the user. Engine metrics are platform-staff only, through fixed server-side queries. | BFF route table; `ui_contract_test.ts` |
| **INV-T13** | **Secret values never enter workflow history from the platform's side.** Definitions carry secret *references*, resolved by the kubelet in step pods. HTTP outputs pass an allow-list. A secret that a remote API returns in a declared output does reach history; that is documented (§7.11). | `Validate`; `TestStepOutputsNeverCarryResolvedSecrets`, `TestHTTPOutputsPassTheAllowList` |
| **INV-T14** | **The server is never below 1.32.0, and never skips a minor version.** | generator `MIN_VERSION` and minor-step check; `TestTemporalIsPinnedToAPatchedRelease` |
| **INV-T15** | **The interpreter's identity is never lent to a definition.** Steps run as `adhar-durable-step` (no token) or `adhar-durable-resource` (granted by the team). HTTP calls run in step pods. The interpreter process connects only to the Temporal frontend, Keycloak, the API server and the events bridge. | `TestStepJobsRunAsTheFixedStepIdentity`; interpreter CNP; `TestInterpreterHasNoTenantEgress` |
| **INV-T16** | **Reserved names never become Temporal namespaces or roles:** `temporal-system`, `default`, `temporal-*`, `adhar-system`, `kube-*`, and any namespace that does not carry its own Project's labels and uid. | composition and provisioner denylist; `TestReservedTemporalNamespaceNamesAreRefused` |

---

## 2. Where we start (verified 2026-11-29, repositories only)

### 2.1 Inventory

| Piece | State | Evidence |
|---|---|---|
| Argo Workflows package | v4.1.6. On in production, off locally. Policies are already the Kyverno CEL types (seven `policies.kyverno.io/v1` `ValidatingPolicy`s, `failurePolicy: Ignore`, `evaluation.background.enabled: false`). The archive is a `Database` XR whose credential comes from an ESO `Password` generator. | `platform/stack/packages/application/argo-workflows/{adhar-package.yaml, manifests/platform/policies.yaml:119-124, manifests/platform/archive-db.yaml:83-106}` |
| Go workflow library | `platform/workflows/{approval,argoserver,gvr,nodes,run,submit,tree}.go` | directory listing |
| CLI | `cmd/workflow/{approve,archive,control,cron,get,list,logs,retry,submit,wait,watch,workflow}.go`. `wait.go` is also the `adhar-steps/wait-healthy` body. `cmd/batch/step.go` is the batch step. `adhar auth token` is `cmd/auth/token.go:27`; the CLI's Keycloak client is the public `adhar-cli` (`cmd/auth/keycloak.go:181`). | directory listing |
| Console Workflows module (W1 + W2) | `modules/platform/src/workflows/{area.tsx, canvas/*, model/*, views/*}` and BFF `apps/console/app/server/workflows/{handler,authz,argo-server,drafts,logs,model,recorder}.ts` plus contract tests. | directory listings (console tree) |
| Console gaps against 0026 (fixed in T3) | <ul><li>Validation levels B and C run only from the Validate button (`views/designer.tsx:321-342,428`).</li><li>Single selection (`canvas/designer-state.ts:44`).</li><li>Every nudge is its own undo step (`model/session.ts:58-63`).</li><li>Edges are not focusable (`designer-canvas.tsx:249`).</li><li>Panes are a fixed 560 px (`designer.tsx:464-481`).</li><li>The whole module is gated on Argo (`area.tsx:60`).</li></ul> | console research note, file:line |
| Console flow library | `@xyflow/react` 12.12.0 with React 19.2.5; no layout library | `modules/platform/deno.json:31-32`; `deno.lock` |
| Console identity | The session's access token is the console's kube-apiserver credential (`apps/console/app/server/k8s/gateway.ts:412`). `verifyAccessToken` exists, is called by no route, and deliberately skips the audience check (`packages/auth/src/server.ts:187-200`), so **no `/api/*` route accepts a bearer today**. The console provisions Keycloak groups with its own admin service account (`apps/console/app/server/workspace/keycloak-admin.ts:13-14,126-127`). | file:line |
| Tool proxy | `proxyToolRequest` checks only that a session exists, then injects the tool's own credential (`proxy.ts:319-341, 496-506`). Grafana uses admin Basic credentials, and Loki, Mimir, Tempo and Prometheus use one static `X-Scope-OrgID` (`tool-registry.ts:212-219, 380-410`). | console research note |
| Project composition | <ul><li>The home namespace is the project name (`compositions/project/local.yaml:196-207`).</li><li>An environment's namespace is `<project>-<env>` unless overridden per environment (`:122`).</li><li>Default access is `view` in prod and `admin` elsewhere (`:124`).</li><li>The resolved list is built once (`:115-126`).</li><li>The project composes one `Environment` XR per environment (`:363-394`) in `$xrns`, the Project XR's own namespace (`:52`, `:371`).</li><li>Team binding: `oidc:ws-team-<org>.<team>` and `oidc:org-<org>-admin` (`:279-280`).</li><li>The existing gate pattern: `ExtraResources` on CRD `workflows.argoproj.io` (`:132`, `:405-408`).</li><li>A project named after its organisation **shares the organisation's namespace** (`:163-185`).</li><li>The project's AppProject allows **every namespaced kind** (`:785-788`).</li></ul> | file:line |
| Tenancy admission | No Kyverno policy restricts who may create tenancy XRs. Existing policies name identities by `request.userInfo.username`, for example `system:serviceaccount:adhar-system:crossplane` (`argo-workflows/manifests/platform/policies.yaml:366`). | grep; file:line |
| Tenant credential store | The Organisation composition creates `ClusterSecretStore tenant-<org>`, which serves **one** Secret to every namespace labelled with the organisation (`compositions/organisation/local.yaml:215-223, 544-571`). | file:line |
| Keycloak | Realm `adhar` sets `accessTokenLifespan: 1800` and `registrationAllowed: true` (`security/keycloak/manifests/keycloak-config.yaml:112`). Keycloak 26.8.2. The console creates `ws-team-<org>.<team>` and keeps its membership (`compositions/team/local.yaml:5-10`). | file:line |
| Crossplane | Core runs with `--enable-operations` only (`hack/crossplane/values.yaml:56-60`, `values-ha.yaml:65-69`). A deleting XR runs its function pipeline only under the alpha `EnableAlphaFunctionControlledDeletion` with the Pipeline deletion policy; otherwise it goes straight to garbage collection (`internal/controller/apiextensions/composite/reconciler.go:662-712`@v2.5.0 [S47]). | file:line |
| `Database` XRD | Fields `storageSize` (`xrd/database.xrd.yaml:204`), `replicas` (0–5, instances = replicas + 1; `:80-84`, `compositions/database/local-cnpg.yaml:62`), `credentials.masterUsername` (owner, default `app`; `local-cnpg.yaml:64`), `additionalDatabases[].owner` (defaults to the cluster owner; `xrd:171-173`, `local-cnpg.yaml:296`), `imageName` (`xrd:117`). | file:line |
| cert-manager | No internal CA issuer: `adhar-selfsigned` plus three ACME issuers (`security/cert-manager/manifests/cluster-issuers.yaml.tmpl`). | research note |
| Probe guard | `TestNoProbeShipsAOneSecondTimeout` (`platform/controllers/adharplatform/stack_invariants_test.go:272-292`) catches only an **explicit** `timeoutSeconds: 1`. **381 of 753 probes in 68 package files have no `timeoutSeconds`** (review scan). | file:line; review |
| Event bus | Six topics: `adhar.{platform,cluster,tenancy,delivery,ai,batch}` (`platform/events/taxonomy.go:94-107`). **There is no `adhar.workflow` topic and no `io.adhar.workflow.*` type yet**; 0026 §7.5 plans them (`0026…md:1403-1417`) and is unbuilt. | file:line |
| KEDA | `enabled: "true"` in production (`adhar-appset-production.yaml:811-812`), off locally (`adhar-appset-local.yaml:794-803`). | file:line |
| Go module | `go 1.26.5`, `google.golang.org/grpc v1.82.1` (indirect). No `cel-go` and no `go.temporal.io/*`. | `go.mod:3, 198` |
| XRDs | 41 in `platform/controlplane/configuration/xrd/`. | listing |
| Other Temporal on the cluster | Airbyte bundles its own (on in production, `adhar-appset-production.yaml:335-336`; off locally). Its objects use the `airbyte-temporal-*` prefix, so names do not collide with release `temporal`. | file:line |
| Kit | 31 modules, none for Temporal. `adhar-kit-dapr` ships `workflow/DaprWorkflowFacade.java`. The model module is `adhar-kit-batch`. Spring Boot 4.1.0 (`adhar-kit-parent/pom.xml:8`). BOM pins grpc 1.82.0 and protobuf 4.35.1 (`adhar-kit-bom/pom.xml:56-57`). | listing |
| Templates | 21 templates, none for Temporal. `springboot-batch-service` declares its `BatchJob` in `deploy/base/batchjob.yaml`, the model here. | listing |
| Credential rotation | `security/adhar-credential-rotation` exists (the rotation hook for §6.5). | listing |
| Scoped object-store users | The Organisation composition already creates a RustFS user whose policy names only its buckets (`compositions/organisation/local.yaml:215`, `:377-406`, `rc admin user add`/`policy create`/`policy attach`). | file:line |

### 2.2 Findings that shape the design

| # | Finding | Consequence here |
|---|---|---|
| F-1 | **CVE-2026-87858** (published 2026-09-21) is fixed in 1.30.7, 1.31.3 and 1.32.0. Write access in one namespace could reach the internal admin API. The caller needs no network access to the internal-frontend, "because the History service makes the request" [S5]. `temporal://system` and `temporal://internal` callbacks are always allowed (`chasm/lib/callback/config.go:82-94`@v1.32.2). | The version floor and an empty callback allow-list are the controls (INV-T14). Internal-frontend HTTP 7246 is closed to everyone, server pods included, as defence in depth (INV-T7). |
| F-2 | The stock binary builds its Authorizer and ClaimMapper **from config** and refuses to start without one (`cmd/server/main.go:197-232`). The default mapper reads `permissions: ["<ns>:<role>"]`, supports `permissionsRegex` and `audience` (`common/config/config.go:641-660`), checks `aud` only when an audience is set, and **never checks `iss`** [S13]. | No custom server build (D-10). Audience set, regex bounded, `keySourceURIs` = the in-cluster realm only. |
| F-3 | `temporal-system:<role>` applies to **every** namespace. `ListNamespaces`, `GetClusterInfo` and `GetSearchAttributes` are cluster-scoped (`common/api/metadata.go`). `GetSystemInfo` is a health-check API and is always allowed (`common/authorization/frontend_api.go:8-11`). | The native UI is staff-only (D-12). The BFF calls no cluster-scoped API except `GetSystemInfo`. |
| F-4 | `write` is broad. It covers `PollWorkflowTaskQueue`, `RespondWorkflowTaskCompleted`, `PollActivityTaskQueue`, `RespondActivityTaskCompleted[ById]`, `RespondActivityTaskFailedById`, `UpdateActivityOptions`, `ResetActivity`, `UpdateWorkflowExecutionOptions`, `DeleteWorkflowExecution`, `UpdateSchedule` and `StartBatchOperation`, all namespace-scoped (`common/api/metadata.go:79-88,115,135,153,156,161`). `QueryWorkflow`, `DescribeSchedule`, `DescribeTaskQueue` and history reads are `read`. | A `write` holder can answer the interpreter's workflow tasks and complete its activities by id, so any check in workflow code is void against them. Hence D-36: the interpreter's namespace has one writer. |
| F-5 | The internal-frontend grants admin **without** the authorizer. The system worker needs it when authorisation is on [S3]. | Enabled; gRPC fenced to server pods; HTTP closed (D-13). |
| F-6 | **Temporal has no admission layer.** The `identity` field is free text. Workflow code cannot see who sent an Update or Signal. Since 1.32 the server can stamp the authenticated principal on every history event (`frontend.enablePrincipalPropagation`, `common/dynamicconfig/constants.go:930-935`; set in `common/authorization/interceptor.go:156-176`, which also strips inbound principal headers; stamped in `service/history/workflow/mutable_state_impl.go:7694-7712`). The Go SDK v1.52.0 does not expose it to workflow code. | Human identity is established by the Kubernetes API server and Kyverno, not by Temporal (D-35). Principal propagation is on for audit (D-25). |
| F-7 | **Authorisation is namespace-grained**: no rule restricts a task queue (`default_authorizer.go`) [S6]. | One namespace per Kubernetes namespace and per writer class (D-4, D-36). |
| F-8 | Chart 1.8.0 installs only Temporal, with no database subcharts. Traps: <ul><li>probes have no `timeoutSeconds`, and the UI liveness probe cannot be overridden;</li><li>the schema Job is a Helm `pre-install` hook, which Argo CD runs as PreSync, before the Database exists;</li><li>`logLevel: debug,info`;</li><li>a `helm test` Pod;</li><li>default UI tag 2.56.1;</li><li>no `otel:` config slot;</li><li>several load-bearing keys live where a guess would not put them: `server.config.persistence.numHistoryShards` (`values.yaml:186-187`), `server.archival` and `server.namespaceDefaults` (`server-configmap.yaml:122-132`), and the required `server.tls.{internode,frontend}.serverName` (`_helpers.tpl:443,527`).</li></ul> [S3] | Generator post-render fixes, and a rendered-config assertion (V-24) rather than a key grep. |
| F-9 | `numHistoryShards` (default 512) **cannot change after the first install** [S3]. | Measured in T0 with a T0 load generator (D-9, T0-11). |
| F-10 | A namespace's archival URI **cannot change after the namespace is created**, and archival is experimental [S8]. Archived reads are served by the **frontend**. | Decided in T0; read access only with a scoped object-store user (D-24). |
| F-11 | SQL visibility gives each namespace 10 custom Keyword attributes and 3 of each other type (`common/searchattribute/sadefs/constants.go:253-261`) [S15]. `TemporalScheduledById` is client-settable: it is in `predefinedWhiteList` (`:154-166`) and the validator refuses only non-whitelisted predefined attributes (`common/searchattribute/validator.go:132-139`). | The interpreter uses 7 Keyword slots in `<ns>.adhar`, where no team needs any; `<ns>` keeps 8 for teams. Schedule provenance is verified with `DescribeSchedule`, never read from that attribute (§7.5). |
| F-12 | Temporal's CI runs PostgreSQL 13; no PostgreSQL 18 findings are known, and the platform's CNPG runs 18.x [S18]. SQL visibility on PostgreSQL is supported at 1.32.2 (plugin `postgres12_pgx`, `common/persistence/sql/sqlplugin/postgresql/plugin.go:23`; schemas v12 store 1.19, visibility 1.14). SQL TLS without a CA file sets `InsecureSkipVerify` (`common/auth/tls_config_helper.go:30-36,88-94`). | T0 spike V-1; PostgreSQL 17 `imageName` fallback; the CNPG CA mounted and host verification on. |
| F-13 | Server and SDK metrics carry `namespace` meaning the **Temporal** namespace. Scraping renames it to `exported_namespace`, and the upstream dashboards then show Kubernetes namespaces without any error [S3][S20]. | `metricRelabelings` → `temporal_namespace` everywhere (D-25). |
| F-14 | Argo's `retryStrategy.limit` counts *retries* (total attempts `limit + 1`), is an IntOrString, and may be an expression. `backoff.maxDuration` is a **total** budget and `backoff.cap` is the per-interval ceiling. An unset `retryPolicy` means `OnFailure`, or `Always` when `expression` is set. `OnTransientError` exists (`pkg/apis/workflow/v1alpha1/workflow_types.go:2344-2413`@v4.1.6 [S48]). | User retries are counted by the workflow, with Argo's semantics row by row (§7.3). |
| F-15 | The organisation's `ClusterSecretStore tenant-<org>` serves one Secret to **every** namespace of the organisation (§2.1). | Temporal credentials never travel through it (INV-T6). |
| F-16 | The tool proxy injects one credential for every caller (§2.1). | Temporal stays off that path (INV-T1). |
| F-17 | The starter's `api-key` is a fixed String. Supplying one turns TLS on unless `enableHttps` is set. Spring context close does not drain workers (PR #3115 is open) [S28][S30]. The Go SDK's `client.NewAPIKeyDynamicCredentials` (`client/client.go:1899`@v1.52.0) likewise turns TLS on unless TLS is disabled. | The kit supplies a rotating token, sets TLS explicitly and shuts workers down gracefully (§10). |
| F-18 | `@xyflow/react` 13.0.0 (2026-11-16) makes `fitView` padding numbers **pixels**, switches to system colour mode and changes the change-callback type [S39]. | Bump to 12.12.1 now; 13.x is its own PR (D-27). |
| F-19 | Keycloak's standard token exchange is "the fully supported token exchange implementation that is enabled by default". Its `audience` parameter "is effectively used for downscoping" and cannot add audiences. The subject token "must have the requester client set as an audience", unless the client is exchanging its own token [S50]. | The console exchanges its session token for an `aud: temporal` token (D-11). A CLI token needs `adhar-console` in its audience (V-31). |
| F-20 | Temporal's upgrade guidance: "Upgrade one minor version at a time … The Temporal Server doesn't enforce this path, but it's the tested and supported one." Patches may be skipped [S51]. | The generator refuses a minor jump of more than one (INV-T14). |

---

## 3. Decisions

| ID | Decision | Choice | Why | Owner |
|---|---|---|---|---|
| D-1 | Temporal's role | **Alongside Argo Workflows.** Argo keeps pod-per-step DAGs, batch orchestration, game days and the platform step catalogue. Temporal takes durable, long-running, human-in-the-loop and code-first workflows. 0026's non-goal (`:86`) and its Dapr row (`:227`) are amended in T0-9. Temporal is recommended for **new** in-application durable code. Dapr Workflows stays supported for services already on Dapr sidecars (Q-4 asks how the docs should word this). | Argo's pod per step is too coarse for months-long, signal-driven flows, and Temporal has no Kubernetes object model to replace Argo's. | **User-decided** |
| D-2 | Builder target | **Interpreter.** The canvas saves a declarative `DurableWorkflow` that a platform-owned Temporal workflow (`adhar.interpreter`) executes. Code-first workflows appear on the canvas as "Code workflow" nodes. | Temporal workflows are code, and a canvas cannot draw arbitrary code. | **User-decided** |
| D-3 | Tenant boundary | **Per project**, not per organisation. | Finer isolation | **User-decided** |
| D-4 | Granularity within D-3 | **Temporal namespaces per Kubernetes namespace the Project owns**, so home and each `<project>-<env>`. All are composed by the Project, so "per project" holds as ownership. | With one namespace per project, a dev-tier writer could poll prod task queues and run prod activities with prod inputs (F-7). That contradicts 0026 §4.3 (view-only prod) and Kargo promotion. Strictly one per project would need a custom authorizer (R-3). **Confirm with the user (Q-1).** | Design, refining D-3 |
| D-5 | Sequencing | After the current tenancy fixes (egress, LGTM multi-tenancy, console tool-proxy credentials). This design first, then a phased multi-agent build. Nothing starts before the user's queue reaches it, the builder lane included (Q-8). | Temporal namespaces depend on the tenant model. | **User-decided** |
| D-6 | Versions | Server and admin-tools image **1.32.2** (2026-11-02). Chart **`temporal` 1.8.0** (2026-11-03). UI **2.58.1** (2026-11-06; overrides the chart's 2.56.1). Go SDK **v1.52.0** (2026-11-24; v1.51.0 of 2026-11-10 if T1-1 starts before 2026-12-08, D-38). Go `contrib/opentelemetry` **v0.9.0** (2026-11-16; requires SDK ≥ v1.51.0). Java `temporal-bom`/starter **1.41.1** (2026-11-16). CLI **1.10.1** (2026-11-13). Floor **1.32.0**. | F-1; D-38 | Design |
| D-7 | Install shape | Package `application/temporal`, one release in `adhar-system`. `generate-manifests.sh` runs `helm template` on chart 1.8.0 and post-renders: <ul><li>adds probe timeouts;</li><li>drops the `helm test` Pod;</li><li>turns the schema Job into an Argo `Sync` hook in wave −2;</li><li>sets `logLevel: info`;</li><li>sets `enableServiceLinks: false`;</li><li>adds resources everywhere.</li></ul> Checksums go into the file headers. | The argo-workflows and crossplane generator precedent; memory `regenerating-a-manifest-reverts-hand-edits` | Design |
| D-8 | Persistence | One **`Database` XR `temporal-db`** with both databases (`temporal`, `temporal_visibility` via `additionalDatabases`), owner `temporal`, `replicas: 1` (two instances) in production. Plugin `postgres12_pgx`, **SQL visibility**, `createDatabase: false`, `manageSchema: true`, TLS verified against the CNPG CA. OpenSearch visibility is a later opt-in. | One cluster is cheaper than two; two instances survive the loss of a node-local volume (§5.4). OpenSearch is off locally. | Design |
| D-9 | History shards | Measured in T0 (V-6) with the T0 load generator (T0-11): idle and loaded CNPG and history CPU at 128 and at 512. **128, confirmed by T0 (2026-12-02):** at 512 the history service holds ~0.8 GiB idle against ~0.1 GiB at 128 (§13.3.1). Written to `server.config.persistence.numHistoryShards`. | F-9: immutable after install. | Design (measured) |
| D-10 | Authorisation | `authorizer: default`, `claimMapper: default`, `audience: temporal`, JWKS from in-cluster Keycloak, `permissionsRegex: '^(?P<namespace>temporal-system\|[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.adhar)?):(?P<role>read\|write\|admin)$'`, `exposeAuthorizerErrors: false`. Entries that do not match (the container roles of §4.4) are ignored. | F-2; no platform-owned server image to rebuild for every security release | Design |
| D-11 | Request path | **Reads:** browser session → BFF → Temporal frontend HTTP API, with a token the BFF obtains for **that user** by Keycloak standard token exchange (`audience=temporal`, cached per session for at most 60 s). CLI reads go through the BFF with a bearer the BFF verifies (signature, issuer, `aud` ∋ `adhar-console`, `azp` ∈ {`adhar-cli`}) and then exchanges. **Writes:** Kubernetes request objects created as the user (D-35), never a Temporal call from the console. No service fallback, and Temporal is never in the tool registry. | INV-T1, F-16, F-19. The console's session token is also its kube-apiserver credential (`gateway.ts:412`), so it is never forwarded to Temporal as is. | Design |
| D-12 | Native UI | Its own Keycloak client `temporal-ui` (redirect-to-provider, so click-free), `TEMPORAL_DISABLE_WRITE_ACTIONS=true`, **behind a credential-less oauth2-proxy** (its own cookie, `--allowed-group` `platform-admin`, `platform-engineer` and `platform-viewer`; it injects nothing). Staff only. | F-3. Since no human holds `write`, a mutating call through the UI is refused by the server whatever the UI does; the gate keeps tenants and self-registered users off the route. | Design |
| D-13 | Internal surfaces | Internal-frontend on, gRPC 7236 fenced to server pods, HTTP 7246 reachable by nobody. History, matching, worker and membership fenced to server pods, pprof to nobody, metrics to Prometheus. `admintools.enabled: false`. The chart's namespace Job off. `callback.allowedAddresses` empty. `system.enableCrossNamespaceCommands: false` pinned (default false, `constants.go:144-148`). | F-1, F-5. Closing 7246 also disables `temporal://system` Nexus callbacks; Nexus is deferred (T6-1) and must revisit this. | Design |
| D-14 | TLS | Internode mTLS plus frontend **server** TLS from a package-local cert-manager CA (`Issuer temporal-ca`), with `serverName` set for both. The UI reaches the frontend with `web.tls` (`ca.crt` only, host verification on). The CA's public certificate is distributed by the `TemporalNamespace` composition. Tenant identity stays in the JWT. | A JWT must not cross the pod network in clear text; per-tenant client certificates would be a second identity system. | Design |
| D-15 | Interpreter language and home | **Go**, workflow type `adhar.interpreter`, in `ghcr.io/adhar-io/adhar:<platform version>` (0026 D-19) under `adhar workflow interpreter`. Shared code in `platform/workflows/durable/`. | Platform-owned; reuses the Go step code; keeps adhar-kit Java-only at 0.1.0. Java ties platform releases to kit releases; the TypeScript SDK needs Node, not Deno [S33]. | Design |
| D-16 | Kinds | **`workflows.adhar.io/v1alpha1`**, four plain CRDs shipped by the package: `DurableWorkflow` (definition, Argo DAG vocabulary, `when` in CEL) and the request kinds `DurableRun`, `DurableApproval`, `DurableRunAction` (D-35). | The designer model is reused. A distinct group states the engine. `platform.adhar.io` is the Crossplane XR group, and a plain CRD there would look like an XR that never composes. | Design |
| D-17 | Run start | **From an admitted request.** The interpreter starts a run when it sees a `DurableRun` with no status, with input `{Ref{name}, request{name, uid}, parameters}`. The start activity re-reads the `DurableRun` by uid, reads the `DurableWorkflow`, checks the hash the request named, **runs `Validate`**, and returns `{snapshot, verdict, provenance}`, which history freezes. Schedule and parent starts are verified with the interpreter's own credential (§7.5). | INV-T4, INV-T5, INV-T10 | Design |
| D-18 | Approvals | A `DurableApproval` created as the approver. The interpreter sends Update `adhar.decide` with `{approvalName, approvalUID}` (Update id = the object's uid, so a retry is deduplicated). The handler reads the object in a recorded activity and checks, against the **frozen snapshot**: the node is waiting, the actor's groups intersect the node's `approvers`, approver ≠ submitter when `forbidSelfApproval` is set, and the uid is unseen. | F-6, INV-T5. Only the interpreter can send Updates in its namespace, so unsigned or spammed Updates cannot occur. | Design |
| D-19 | Step execution | Container, script, k6, **HTTP and http-check** → `batch/v1` Job in the tenant namespace (`backoffLimit: 0`, deterministic name, create-or-get, heartbeat, delete on cancel), with a platform wrapper for outputs. wait-healthy and batch-job → native Go activities against the API server. `resource` → a Job as the team-granted `adhar-durable-resource`. WorkflowTemplate references and game days → delegated to Argo (`shutdown: Stop` on cancel). | INV-T15; works with Argo off; the HTTP step's egress is the tenant namespace's, never the interpreter's. | Design |
| D-20 | Interpreter versioning | AutoUpgrade plus `workflow.GetVersion` patching, gated by a mutation-tested replay corpus. Pinned Worker Versioning (GA 2026-03-30 [S25]) is the documented path for a breaking rewrite. | Pinned versioning would multiply interpreter pods during drains. | Design |
| D-21 | Worker identity | One Keycloak **confidential client per worker**: `temporal-w-<ns>-interpreter` holds `<ns>.adhar:write` and `<ns>:write`; `temporal-w-<ns>-<worker>` (a `DurableWorker`) holds `<ns>:write` only. Secrets come from ESO `Password` generators: the interpreter's in `adhar-system`, a team worker's in its own namespace. Neither goes through `tenant-<org>`. Access-token lifespan 300 s on every `temporal-w-*` client. Rotation through `adhar-credential-rotation` (T6-13). | INV-T6, F-15; short revocation window (§4.3) | Design |
| D-22 | Namespace provisioning | The `TemporalNamespace` composition runs a hash-named Job in `adhar-system` with the `temporal` CLI from admin-tools 1.32.2, using a token of the `temporal-provisioner` client (`temporal-system:admin`) against the **public** frontend. It refuses reserved names and mismatched ownership **before** any call (INV-T16). | The internal-frontend stays fenced; the provisioner's actions are authorised and attributed. | Design |
| D-23 | Retention, deletion and revocation | Retention by tier: dev 3 d, test 7 d, prod 30 d (minimum 1 h [S16]). Crossplane cannot run a pipeline on delete here (§2.1), so cleanup is a **sweeper** CronJob in the package (`temporal-tenancy-sweeper`, every 10 min, same credential as the provisioner). It deprecates Temporal namespaces whose `TemporalNamespace` XR has been absent for two consecutive sweeps, and removes their roles and `temporal-w-*` clients. It refuses to act on a list error, or on an empty list while any owned namespace exists. Purging histories is an explicit runbook. | INV-T11. Deletion is irreversible and renames the namespace [S9]. | Design |
| D-24 | Archival | Cluster-level `s3store` provider (`server.archival`) on RustFS, bucket `temporal-archive` (`Bucket` XR, `deletionPolicy: Orphan`). Every namespace is created with the URI; enabled for prod-tier namespaces. **T0 V-4 decides** (a) whether RustFS works with s3store at all and (b) whether a RustFS user scoped to `temporal-archive` can be created. With (a) and (b): archival on, archived reads on, the scoped credential on history, worker, frontend **and internal-frontend** only (per-service `additionalEnv`; T0 V-14 found that the internal-frontend's `UpdateNamespace` validates the archival URI). **T0 outcome: (a) and (b) hold — archival is on** (§13.3.1). With (a) only: the only credential would be RustFS root, so archival stays off until a scoped user exists (the URI is still set on every namespace, so it can be enabled later). Without (a): archival off cluster-wide, documented as permanent for namespaces created then. **The RustFS root credential never goes into a Temporal pod.** | F-10; RustFS root covers `adhar-backups` | Design (verified in T0) |
| D-25 | Observability | ServiceMonitor and PodMonitors with `exported_namespace`/`namespace` → `temporal_namespace` relabelling. Dashboards generated by `dash_*.py` from upstream `temporalio/dashboards@4994df2`. A `PrometheusRule` in the package, plus a per-worker one from `DurableWorker`. OTLP gRPC to Alloy `:4317` through env. `frontend.enablePrincipalPropagation: true` for every namespace (F-6), so history events carry the authenticated `sub`. Tenant numbers come from Temporal APIs called as the user (INV-T12). | F-13, F-6 | Design |
| D-26 | Console shape | One Workflows module with an Engine facet and an `EngineAdapter` seam. The capability gate becomes "neither engine installed". Run links: `run=temporal:<k8s-ns>/<scope>/<urlenc wid>/<runId>` with `scope` ∈ {`canvas`, `code`}. | 0026's IA is kept (G-4). | Design |
| D-27 | Builder libraries | `@xyflow/react` 12.12.1 now; 13.x as its own PR. elkjs as an opt-in, lazily loaded "Tidy" action, pinned by D-38 at adoption (0.12.1 today, 0.12.2 from 2026-12-09). The in-house deterministic layout stays the default. dagre is not adopted. | F-18; "the same template always draws the same way" (0026 §6.8) | Design |
| D-28 | Kit | A new `adhar-kit-temporal` **0.1.0** wrapping `temporal-spring-boot-starter` 1.41.1, with tracing through `temporal-opentelemetry` 1.41.1 (in `temporal-bom`). Environment post-processors map `ADHAR_TEMPORAL_*` onto keys the application left unset. The kit adds a rotating token supplier, explicit TLS, graceful shutdown and a replay test helper. No `@Deprecated` shims, no version bumps elsewhere. | F-17; memory `kit-stays-0-1-0-no-deprecations` | Design |
| D-29 | Templates and worker XR | New template `springboot-temporal-worker` declaring a **`DurableWorker`** XR. A `withTemporal` option on `springboot-web-service` declares a `DurableWorker` with `mode: client`. Both live in the adhar-templates repo. | The `BatchJob` precedent; memory `templates-stay-in-template-repo` | Design |
| D-30 | Profiles | **Production: on after T1 acceptance. Local: off by default**, opt-in through Marketplace (`localSafe: true` only after the T0 footprint measurement). | The local bootstrap is CPU-bound. | **User** may override (Q-6) |
| D-31 | Events | The interpreter publishes CloudEvents on topic `adhar.workflow` with the 0026 §7.5 type names plus `run.cancelled`/`run.terminated`, extension `engine: temporal`. **The topic and types do not exist yet**: T1-8 adds `TopicWorkflow`, the types and the `KafkaTopic` unless the 0026 lane lands them first (whichever is first, the other rebases). Advisory; transitions only (0026 INV-10). | Temporal has no Kubernetes object for the console recorder to watch; an undeclared topic is silently auto-created by the broker. | Design |
| D-32 | Code-first catalogue | Declared in the `DurableWorker` XR (`workflowTypes[]` with JSON-schema input, `signals[]`, `updates[]`) and published on its status. Never inferred from visibility. | Temporal has no "list workflow types" API. | Design |
| D-33 | Cross-project calls | Temporal Nexus is deferred to T6, behind a tenancy review. | A Nexus endpoint is a door between tenants. | Design |
| D-34 | Delivery shape | A multi-agent workflow, with work packages sized for one agent session and a `PROGRESS.md` per lane so that resumption survives usage-limit cut-offs. | Recent runs were cut off several times. | **User-decided** |
| D-35 | Human actions | **People never call Temporal to change anything.** Three request kinds, created as the person through the console gateway (`/api/k8s/*`, the user's own kube credential) or the CLI's kube client: <ul><li>`DurableRun` (start a canvas definition or a declared code-first type);</li><li>`DurableApproval` (approve or reject a waiting node);</li><li>`DurableRunAction` (signal, cancel, terminate, reset).</li></ul> Each carries `spec.actor {username, groups}`, which **P5** (fail-closed) requires to equal `request.userInfo` on CREATE. A CRD rule (`self == oldSelf`) makes `spec` immutable; `status` is written only by the interpreter. RBAC: the aggregated `edit`/`admin` roles may create all three; `adhar-durable-approver` (create `durableapprovals` only) is bound to each environment's `approverGroups`. | Server-attested identity with the stock Temporal server (Appendix A #2, option 2). It removes the BFF signing key, makes the Kubernetes audit log the record of every action, and gives Kyverno a place to refuse. | Design (confirm, Q-11) |
| D-36 | Two Temporal namespaces per Kubernetes namespace | `<ns>.adhar` for canvas runs, where only `temporal-w-<ns>-interpreter` holds `write`, and `<ns>` for code-first workers, where the `DurableWorker` clients and the interpreter hold `write`. People hold `read` on both. A dot cannot occur in a Kubernetes namespace name, so `<ns>.adhar` can never equal another project's `<ns>`. The server checks only the length of a namespace name (`common/rpc/interceptor/namespace_validator.go:37,133`); V-14 confirms the CLI accepts the dot. | F-4, F-7: a team's code worker must not be able to answer the interpreter's tasks. | Design |
| D-37 | Interpreter placement | **One interpreter Deployment per Kubernetes namespace, in `adhar-system`** (`interp-<hash10(ns)>`, label `adhar.io/temporal-namespace: <ns>`), with its own ServiceAccount and Keycloak client. It acts in `<ns>` through a Role composed there. **Sticky:** deployed once the namespace holds a `DurableWorkflow` or a `DurableWorker`, and removed only by `interpreter: off` after a visibility check finds no open executions. In production, KEDA scales it to zero from platform Prometheus metrics (§6.3). | In a tenant namespace, a dev-tier admin could read its Secret or replace its image. ADR-0011 places platform components in `adhar-system`. | Design |
| D-38 | Freshness rule | A work package adopts **the newest release that is at least 14 days old on the package's start date**, re-checked then. Security releases are exempt and are adopted within 14 days of publication (R-9). The pins in this document are the candidates as of 2026-11-29, with the date each becomes eligible. | One rule for every pin (Appendix A #36). | Design |
| D-39 | Cleanup | The sweeper of D-23 also removes `temporal-w-*` clients whose `DurableWorker` or interpreter no longer exists. | Crossplane does not run a pipeline on delete (§2.1). | Design |
| D-40 | Scale | The interpreter runs `minReplicas: 0` through a KEDA `ScaledObject` (Prometheus trigger, platform Prometheus, no Temporal credential) in production; `minReplicas: 1` where KEDA is off. | Footprint grows with the number of namespaces (R-7). | Design |

---

## 4. Architecture

### 4.1 Component view

```
                     ┌──────────────────────── adhar-console (BFF + React) ──────────────────────────────────┐
 People ─► browser ─►│ Platform → Workflows  (one module, Engine facet: Argo | Temporal)                       │
                     │   ├─ /api/k8s/*  gateway as the user ── DurableWorkflow · DurableRun · DurableApproval ·  │
                     │   │                                    DurableRunAction · DurableWorker · WorkflowTemplate│
                     │   ├─ /api/workflows/*           (0026, Argo)                                              │
                     │   └─ /api/workflows/temporal/*  READS ONLY: SSAR as user → tns → token exchange          │
                     │                                 (aud temporal, this user) → Temporal HTTP API             │
                     └──────────┬────────────────────────────────────────────┬──────────────────────────────────┘
 CLI: adhar workflow … --engine temporal                                      │       ▲ CloudEvents adhar.workflow
      writes: kube API as the user (request objects)   reads: BFF with bearer ┘
 Git: deploy/base/workflows/*.yaml (DurableWorkflow), deploy/base/durableworker.yaml ──► Argo CD ──► objects
 ┌──────────────────────────── adhar-system (platform) ─────────────────────────────────────────────────────────┐
 │ temporal-frontend (7233 gRPC / 7243 HTTP; authorizer: JWT `permissions`, aud=temporal) ◄── interpreters,       │
 │                                                                                  team workers, BFF, UI        │
 │ temporal-internal-frontend · history · matching · worker   (fenced: server pods only; 7246 closed, INV-T7)    │
 │ oauth2-proxy (staff groups) → temporal-web (UI 2.58.1, own OIDC client)   temporal-db (CNPG ×2 in production)  │
 │ temporal-archive Bucket (RustFS, scoped user)   Issuer temporal-ca   ConfigMap adhar-temporal (descriptor)     │
 │ provisioner Jobs + temporal-tenancy-sweeper CronJob (client temporal-provisioner) ──► Keycloak admin API        │
 │ interp-<hash(ns)> Deployments, one per tenant namespace (client temporal-w-<ns>-interpreter; KEDA 0..1)        │
 └───────────────────────────────────────────────────────────────────────────────────────────────────────────────┘
 ┌───── <project> (home) ──────────────────────┐   ┌───── <project>-<env> ─────────────────────────────────────┐
 │ Temporal namespaces <project>, <project>.adhar│   │ Temporal namespaces <project>-<env>, <project>-<env>.adhar │
 │ DurableWorkflows (automation, drafts)        │   │ DurableWorkflows (app, Kargo-promoted)                     │
 │ request objects (DurableRun/Approval/Action) │   │ request objects; team workers (DurableWorker XR)           │
 │ step Jobs (SA adhar-durable-step, no token)  │   │ step Jobs (SA adhar-durable-step, no token)                │
 └──────────────────────────────────────────────┘   └────────────────────────────────────────────────────────────┘
```

### 4.2 One tool per concern (amends 0026 §4.2)

| Concern | Tool | Choose it when | Not this |
|---|---|---|---|
| Orchestrating containers, Kubernetes resources, HTTP calls and short approvals; ops automation; batch orchestration; **game days** | **Argo Workflows** (0026) | Every step is a pod or an HTTP call, the run lasts minutes to hours, artifacts are needed, or it is a game day | — |
| **Durable workflows**: hours to months, human tasks, signals, timers, sagas with compensation, event waits | **Temporal through the interpreter** (canvas) | The flow waits on people or events, must survive any restart without losing its place, or needs compensation | Argo (a suspend node has no signals, Updates or saga semantics) |
| **In-application durable code** (order sagas, long-running entities) | **Temporal code-first** through adhar-kit (`DurableWorker`) | The logic belongs in the service's code base and its tests | Dapr Workflows for new work; existing Dapr users keep it (D-1, Q-4) |
| CI builds, deploy and drift, promotion | Tekton, Argo CD, Kargo | — | either workflow engine |
| Data-team analytics DAGs | Dagster | — | — |

### 4.3 Tenancy and placement

| Kubernetes namespace | Temporal namespaces | What runs there | Temporal roles (D-10, INV-T2, INV-T3) |
|---|---|---|---|
| `adhar-system` | `temporal-system` (Temporal's own) | the server, the UI, provisioner Jobs, the sweeper, **all interpreter pods** | `temporal-system:admin`: the provisioner client only. `temporal-system:read`: `platform-admin`, `platform-engineer`, `platform-viewer`. **`platform-developer` gets nothing system-wide** (histories hold business payloads; Q-3). |
| `<project>` (home; tier dev by default) | `<project>` and `<project>.adhar` | project automation, drafts and test runs | `read` on both for the team group and the org admin group. `write` on `.adhar`: the interpreter client only. `write` on `<project>`: the interpreter and the namespace's `DurableWorker` clients. |
| `<project>-<env>` | `<project>-<env>` and `<project>-<env>.adhar` | promoted app workflows and the team's code-first workers | as above, for every tier, prod included |

- **One rule, no exceptions.** People get `read`, never more, wherever they hold Kubernetes `view` or more. What a person may *do* is decided by Kubernetes RBAC on the request kinds:

  | Request kind | Who may create it |
  |---|---|
  | `DurableRun`, `DurableRunAction` | holders of `edit`/`admin` in the namespace (aggregated ClusterRoles). That is the environment's `access` from the Project (`compositions/project/local.yaml:124`): dev and test by default, prod only if the Project opens it. |
  | `DurableApproval` | the above, plus the environment's `approverGroups` (new optional Project field, default empty; Q-12), bound to `adhar-durable-approver` |

  P5 additionally limits `terminate` and `reset` in `tier: prod` to platform groups and the organisation's admin group.
- **A project named after its organisation** shares the organisation's home namespace (`local.yaml:163-185`). Its Temporal namespaces are then that name and `<name>.adhar`, composed by the Project, as today's RoleBindings are.
- **Revocation window.** Temporal reads roles from the token. A person removed from a team keeps `read` until their exchanged token expires: at most 60 s of BFF cache plus the token's lifespan (the realm's 1800 s, `keycloak-config.yaml:112`). A worker whose client loses `write` keeps it for at most 300 s (D-21). Kubernetes RBAC on the request kinds takes effect immediately.
- **Noisy neighbours** are limited per namespace through dynamic config (`frontend.namespaceRPS`, `frontend.namespaceRPS.visibility`) [S16], set by tier (§6.2).

### 4.4 Identity and request paths

**Keycloak model** (realm `adhar`; rendered in `security/keycloak/manifests/keycloak-config.yaml`):

| Object | Purpose |
|---|---|
| Client `temporal` (bearer-only) | Holds the client roles. **Namespace roles** (`<tns>:read`, `<tns>:write`; created by the provisioner) and the static `temporal-system:{read,admin}` roles match the regex. **Container roles** (`team.<org>.<team>`, `orgadmin.<org>`; no colon, ignored by the regex) are composites of the namespace roles. |
| Client scope `temporal` | A **User Client Role** mapper (client `temporal`, claim `permissions`, multivalued, access token only; composites expanded, V-2) and an **Audience** mapper (`temporal`). It is a default scope of `temporal-ui` and every `temporal-w-*` client, and an **optional** scope of `adhar-console`, used only on token exchange. |
| Client `adhar-console` | Standard token exchange enabled (F-19). Its session token, issued to itself, can be exchanged for `audience=temporal` with `scope=temporal`. |
| Client `adhar-cli` | Gains an Audience mapper for `adhar-console`, so a CLI token can be verified by the BFF and exchanged (V-31). |
| Client `temporal-ui` (confidential) | The native UI's OIDC (§5.6) and its SSO gate's. Its tokens carry its OWN audience too: the UI server rejects any bearer without `temporal-ui` in `aud` (T0 V-3). |
| Client `temporal-provisioner` (confidential, service account) | Service-account role `temporal-system:admin` and **no Keycloak permissions at all**: V-9 was refuted on 2026-12-02 (FGAP v2 cannot express it), so the Keycloak half of provisioning moves to the keycloak package's reconciler (§13.3.1, "V-9 consequence"). **No Users or Groups permissions.** Its secret is minted into a **dedicated** Secret `adhar-system/temporal-provisioner` by an ESO `Password` generator; the Keycloak config Job registers it from there. It is not in `keycloak-clients`. |
| Clients `temporal-w-<ns>-interpreter`, `temporal-w-<ns>-<worker>` | One per worker (D-21) |

**How a person gets `read` without the provisioner touching groups.** The console, which already manages groups with its own Keycloak admin service account (`workspace/keycloak-admin.ts:13-14,126-127`), maps container role `temporal/team.<org>.<team>` to group `ws-team-<org>.<team>`, and `temporal/orgadmin.<org>` to `org-<org>-admin`, once, when it creates the team or organisation (T2-C6, with a one-time backfill). The provisioner then only adds or removes namespace roles as composites of those container roles, which needs no power over users or groups. If the console mapping is missing, people simply cannot read (fail closed), and the T1 acceptance catches it.

**Request paths:**

| Operation | Path | Identity at the target | Checks |
|---|---|---|---|
| List, count, describe, history, task-queue stats | console → `/api/workflows/temporal/:ns/:scope/…` → frontend HTTP `/api/v1/namespaces/{tns}/…` | the user's exchanged token | path validated (DNS-1123 `:ns`; `:scope` ∈ {canvas, code}; URL-decoded workflow id ≤ 1000 bytes) → signed in → one SSAR as the user (`list durableruns.workflows.adhar.io` in `:ns`) → `:ns` carries `adhar.io/temporal-namespace` (else 404) → `tns := :ns` or `:ns + ".adhar"` |
| Start a definition or code type | console gateway or CLI → `create DurableRun` in `:ns` | the user, at the API server | RBAC; P5 (actor = userInfo); P3 bounds; the interpreter then validates and starts |
| Approve or reject | `create DurableApproval` | the user | RBAC (`edit`/`admin` or `adhar-durable-approver`); P5; the interpreter checks the frozen approvers (§7.6) |
| Signal, cancel, terminate, reset | `create DurableRunAction` | the user | RBAC; P5 (prod terminate/reset limited); the interpreter checks declared signals and payload schemas |
| Schedules | `DurableWorkflow.spec.schedules[]` (Git in test and prod; a dev draft in dev) | the interpreter | the interpreter is the only writer of `<ns>.adhar` (§4.5) |
| Lint (level C) | `POST /api/workflows/temporal/lint` | none (no credential) | SSAR `create durableworkflows` in the body's namespace → `adhar-interpreter-lint` (§7.7) |
| Engine page | `GET /api/workflows/temporal/engine` | none toward Temporal | `workflowsAdmin` or platform roles → fixed PromQL (INV-T12) |
| Interpreter | gRPC `temporal-frontend.adhar-system:7233`, TLS | client `temporal-w-<ns>-interpreter` | — |
| Team worker | same | client `temporal-w-<ns>-<worker>` | — |
| Provisioner Job, sweeper | `temporal` CLI → frontend gRPC; Keycloak admin REST | client `temporal-provisioner` | only from the package (sweeper) and the `TemporalNamespace` composition (provisioner) |

**The BFF's Temporal client** (`apps/console/app/server/workflows/temporal.ts`):

```ts
// Reads only. One function, every Temporal route. No fallback, no mutating method exists in this module.
async function temporalBearer(req: Request): Promise<string> {
  const session = await requireSession(req)                 // 401 when signed out
  return exchangeForTemporal(session)                       // RFC 8693 at Keycloak: audience=temporal, scope=temporal,
                                                            // subject_token = this user's own token; cached ≤ 60 s per session
}
// Every request: base = TEMPORAL_HTTP_URL (https://temporal-frontend.adhar-system.svc:7243), CA = adhar-temporal CA,
// Authorization: Bearer <exchanged>; visibility query BUILT from allow-listed filters, never forwarded; pageSize ≤ 100.
// Method allow-list: GET, and POST only for the read endpoints that use POST (none in T2). A guard fails the build otherwise.
```

- **Why not forward the session token?** It is also the user's kube-apiserver credential (`gateway.ts:412`). Exchange gives Temporal a token that the API server would not accept for anything the user does not already hold, and that carries only the `temporal` audience.
- **CLI bearer support** is added for `/api/workflows/temporal/*` only, with the audience allow-list of D-11. It never reuses `verifyAccessToken` as it stands, which skips the audience (§2.1). Self-registered realm users (`registrationAllowed: true`) hold no team group, so they get no `read` anyway.
- **Audit.** Every human action is a Kubernetes object, so the API server's audit log and the object itself record it. The interpreter copies the actor into the run's memo and search attributes. With principal propagation on, every history event carries the authenticated `sub` (F-6): in `<ns>.adhar` that is always the interpreter, and the console shows the request's actor beside it.

### 4.5 GitOps model

| Home | Path | Synced by | Reaches | Promotion |
|---|---|---|---|---|
| App | `<app repo>/deploy/base/workflows/*.yaml` (`kind: DurableWorkflow`, beside WorkflowTemplates) and `deploy/base/durableworker.yaml` | the app's per-environment Argo CD Applications | each `<project>-<env>` | Kargo (as 0026 §4.5) |
| Project | `<org>/<project>` repository, `automation/workflows/` | `<project>-automation` (0026 W3) | `<project>` home | merge is deploy |
| Draft | not in Git. `DurableWorkflow` `<name>-draft-<user-slug>` labelled `adhar.io/workflow-draft: "true"` and annotated `adhar.io/draft-expires` | console as the user | dev-tier namespaces only (P2) | expires after 7 days (P4) |
| Schedules | `DurableWorkflow.spec.schedules[]` (calendar or interval specs, overlap policy, catch-up window, paused) | **the namespace's interpreter** reconciles one Temporal Schedule `adhar-<definition>-<schedule>` per entry in `<ns>.adhar`, updates it when the definition's `spec-hash` changes, and deletes the ones no longer declared | `<ns>.adhar` | with the definition |
| Requests | `DurableRun`, `DurableApproval`, `DurableRunAction` | people and automation, as themselves | their namespace | none; deleted 7 d after they settle (P4) |
| Platform | `application/temporal/manifests/**` | the `temporal` Application | `adhar-system` | `adhar upgrade` |

**Schedules are only what the definition declares**, because only the interpreter can write `<ns>.adhar`. The start activity still verifies each firing with `DescribeSchedule` (§7.5), so a schedule that somehow exists without a declaration fails at its first step.

### 4.6 Where state lives

| State | Store | Lifetime | Writer → readers |
|---|---|---|---|
| Definitions | Git → `DurableWorkflow` objects | until deleted | publish, Argo CD → interpreter (snapshot), console, CLI |
| Human requests | `DurableRun`, `DurableApproval`, `DurableRunAction` | 7 d after they settle | people and automation → interpreter (status) → console, CLI |
| Run snapshot and validation verdict | history of the run (result of the start activity), carried through continue-as-new | namespace retention | interpreter → replay, console graph |
| Executions, history, visibility | `temporal-db` (CNPG): `temporal`, `temporal_visibility` | retention by tier (D-23) | server → API |
| Archived histories | RustFS `temporal-archive` (prod tier) | the bucket's lifecycle (365 d) | server → API, if V-4 allows reads |
| Code-first catalogue | `DurableWorker.status.catalog` | with the XR | composition → console, palette |
| Interpreter credential | Secret `adhar-system/temporal-w-<hash10(ns)>-interp` (ESO generator) | until the sweeper removes the client | ESO → interpreter, provisioner |
| Team worker credential | Secret `temporal-w-<worker>` in the worker's namespace (ESO generator) | until the worker is deleted | ESO → worker, provisioner (read by resourceName) |
| Audit | Kubernetes audit log and the request objects; Keycloak events; Temporal history principals | long | API server, Keycloak, Temporal |
| Drafts (unsaved canvas) | console DB `workflows.draft`, keyed by user + **engine** + namespace + name | until published | designer |

### 4.7 Labels, annotations, service accounts and search attributes

| Key | Kind | On | Written by | Read by |
|---|---|---|---|---|
| `adhar.io/designer-positions`, `adhar.io/designer-version`, `adhar.io/source`, `adhar.io/spec-hash` | ann | `DurableWorkflow` | designer, publish route | as 0026 §4.7; one codec serves both engines |
| `workflows.argoproj.io/title`, `/description` | ann | `DurableWorkflow` | designer | catalogue (same keys on purpose) |
| `adhar.io/workflow-draft`, `adhar.io/draft-expires` | label / ann | `DurableWorkflow` | test-run route | P2, P4 |
| `adhar.io/temporal-namespace` | label | Namespace | `TemporalNamespace` composition | BFF, `DurableWorker` composition, frontend network policy |
| `adhar.io/project-uid` | label | Namespace | Project and Environment compositions (new, T1-4) | `TemporalNamespace` composition, provisioner (INV-T16) |
| `adhar.io/durable-run`, `adhar.io/durable-node`, `adhar.io/durable-attempt` | label | step Jobs and Pods | interpreter | console logs (Loki selector), re-attach, sweeper |
| `app.kubernetes.io/managed-by: adhar-interpreter` | label | step Jobs | interpreter | Kyverno exemptions |
| `adhar.io/launched-by-durable` | label | Argo `Workflow` (delegated) | interpreter | console (link back) |
| SA `adhar-durable-step` | SA | each tenant namespace | `TemporalNamespace` composition | step Jobs; `automountServiceAccountToken: false`, no Role |
| SA `adhar-durable-resource` | SA | each tenant namespace | `TemporalNamespace` composition | `resource` step Jobs; **no Role from the platform** — the team grants one in its own manifests |
| Search attributes in `<ns>.adhar` (Keyword): `AdharDefinition`, `AdharSpecHash`, `AdharSubmitter`, `AdharProvenance` (`user`\|`serviceaccount`\|`schedule`\|`parent`), `AdharApplication`, `AdharEnvironment`, `AdharAwaiting` (nodes waiting for approval) | SA | interpreter runs | interpreter (`UpsertTypedSearchAttributes`) | console filters and the approvals page. 7 of 10 slots; teams have no use for this namespace. |
| Search attributes in `<ns>` (Keyword): `AdharApplication`, `AdharEnvironment`, `AdharSubmitter` | SA | runs the kit or the interpreter starts | kit interceptor, interpreter | console filters; 7 slots remain for teams |

---

## 5. The platform package: Temporal as a platform service (adhar repo)

### 5.1 Package layout and generator

```
platform/stack/packages/application/temporal/
├── adhar-package.yaml           version "1.32.2"; license MIT; planeAffinity control-plane; stability beta;
│                                deps: cnpg, crossplane, external-secrets, keycloak, cert-manager, kyverno, rustfs (optional), keda (optional)
├── README.md                    operator notes: shards, archival, purge runbook, upgrade order, namespace lifecycle, break-glass, restore
├── generate-manifests.sh        helm template temporalio/temporal 1.8.0 + post-render (below)
├── values.yaml                  chart values (§5.2); the ONLY place a chart knob changes (owned by T0-1)
├── policy-tests/                kyverno CLI fixtures for P1–P6
└── manifests/
    ├── base/                    GENERATED ONLY: install.yaml (release name `temporal`, namespace adhar-system)
    └── platform/                the ApplicationSet element's manifestPath
        ├── kustomization.yaml
        ├── crds.yaml            workflows.adhar.io/v1alpha1: DurableWorkflow, DurableRun, DurableApproval, DurableRunAction
        │                        (+ status subresources), wave -10, Delete=false,Prune=false,ServerSideApply=true
        ├── db.yaml              Password generator + ExternalSecret temporal-db-credentials + Database temporal-db (wave -6/-5)
        ├── schema-job.yaml      (generated, moved here) temporal-sql-tool setup/update, Argo Sync hook, wave -2
        ├── tls.yaml             Issuer temporal-ca (selfSigned → CA), Certificates internode, frontend
        ├── archive.yaml         Bucket temporal-archive (deletionPolicy Orphan) + scoped user Job if V-4b passes [D-24]
        ├── keycloak-clients.yaml  ExternalSecret temporal-ui-oidc (from keycloak-clients); Password generator +
        │                        ExternalSecret temporal-provisioner (dedicated Secret, not in keycloak-clients)
        ├── descriptor.yaml      ConfigMap adhar-temporal (address, http address, CA ConfigMap name, version, archival
        │                        availability and URI, retention defaults), Delete=false,Prune=false
        ├── interpreter-lint.yaml Deployment + Service adhar-interpreter-lint (platform image; no SA token; no secrets)
        ├── sweeper.yaml         CronJob temporal-tenancy-sweeper (D-23, D-39) + its SA and RBAC
        ├── ui-proxy.yaml        oauth2-proxy for temporal-web (own cookie, allowed groups, no injected credential)
        ├── httproute.yaml.tmpl  temporal.<host> → the UI proxy (the frontend is NOT routed)
        ├── networkpolicy.yaml   §5.7
        ├── metrics.yaml         ServiceMonitor (relabel, §11.1)
        ├── rules.yaml           PrometheusRule (§11.3)
        ├── rbac.yaml            aggregated ClusterRoles (§6.6), adhar-durable-approver, provisioner Role
        └── policies.yaml        Kyverno ValidatingPolicies P1–P3, P5, P6 + DeletingPolicy P4 (§5.10)
```

**As built in T0 (2026-12-02).** T0 ships `values.yaml`, `generate-manifests.sh`,
`manifests/base/`, and in `manifests/platform/`: `db.yaml`, `schema-job.yaml`
(generated), `archive.yaml` (Bucket, scoped-user credential, the user's Sync-hook
Job), `tls.yaml`, `keycloak-clients.yaml`, `ui-proxy.yaml` (gate + HTTPRoute; no
separate `httproute.yaml.tmpl`), `ui-edge-ca.yaml.tmpl` (the self-signed edge
certificate the UI's OIDC discovery must trust), `descriptor.yaml`,
`networkpolicy.yaml`, `metrics.yaml`, `rules.yaml` (engine rules) and
`policies.yaml` (**P5 and P6 only** — the fail-closed pair, in force before the
first object of their kinds can exist; P1–P4 arrive with the CRDs in T1-2), plus
`policy-tests/{request-actor,tenancy-origin}`. `crds.yaml`, `rbac.yaml`,
`interpreter-lint.yaml` and `sweeper.yaml` are T1. The load generator is
`hack/temporal/loadgen` (its own Go module).

**`generate-manifests.sh`** follows `argo-workflows/generate-manifests.sh` (pinned `CHART_VERSION`, `APP_VERSION`, `MIN_VERSION=1.32.0`, sha256 headers):

1. `helm template temporal temporalio/temporal --version 1.8.0 -n adhar-system -f values.yaml`.
2. Post-render with `yq`:
   - delete the `helm test` Pod and every `admintools` object (the values already disable it; a guard checks it);
   - add `timeoutSeconds` to **every** probe the chart emits, including the web liveness probe, which has no value override (`web-deployment.yaml:76-79`): readiness 5 s, liveness 10 s;
   - `enableServiceLinks: false` on every pod spec;
   - resources on every container (§5.3);
   - move the schema Job to `manifests/platform/schema-job.yaml` with `argocd.argoproj.io/hook: Sync`, `hook-delete-policy: BeforeHookCreation`, `sync-wave: "-2"`, and strip `ttlSecondsAfterFinished` (a Job that deletes itself shows OutOfSync).
3. Refuse to write if `APP_VERSION < MIN_VERSION`, or if `APP_VERSION`'s minor is more than one above the minor recorded in the previous header (F-20). Print the chart digest and the image tags into each file's header.
4. **Assert the rendered server config** (V-24): parse the `temporal-config` ConfigMap and require `persistence.numHistoryShards` = the README value, `global.authorization.audience: temporal`, `authorizer`/`claimMapper: default`, the bounded regex, `archival` as D-24 decided, both TLS blocks with `serverName`, the SQL `tls.caFile` and `enableHostVerification: true`; parse the dynamic-config ConfigMap for every key in §5.2. A key the chart ignored fails the run, because a silently ignored key here is a security defect.
5. Names: the release is `temporal`, so objects are `temporal-frontend`, `temporal-history` and so on; Airbyte's use `airbyte-temporal-*` (`data/airbyte/manifests/install.yaml:4`).

### 5.2 Server configuration (`values.yaml`, the load-bearing keys)

```yaml
server:
  image: { repository: temporalio/server, tag: 1.32.2 }
  replicaCount: 1
  config:
    logLevel: info                                  # chart default "debug,info" (F-8)
    persistence:
      numHistoryShards: 128                         # D-9: IMMUTABLE — the T0 measurement confirms it first (values.yaml:186-187)
      defaultStore: default
      visibilityStore: visibility
      datastores:
        default:
          sql:
            pluginName: postgres12_pgx
            databaseName: temporal
            connectAddr: temporal-db-rw.adhar-system.svc.cluster.local:5432
            user: temporal
            existingSecret: temporal-db-credentials
            secretKey: password
            createDatabase: false
            manageSchema: true
            tls: { enabled: true, caFile: /etc/temporal/db-ca/ca.crt, enableHostVerification: true,
                   serverName: temporal-db-rw.adhar-system.svc.cluster.local }   # F-12; CA Secret name checked in T0-2
        visibility:
          sql: { pluginName: postgres12_pgx, databaseName: temporal_visibility, … same as default … }
    namespaces: { create: false }                   # namespaces come only from TemporalNamespace
    authorization:                                  # D-10 (server-configmap.yaml:56-58)
      jwtKeyProvider:
        keySourceURIs: [http://keycloak.adhar-system.svc.cluster.local:8080/realms/adhar/protocol/openid-connect/certs]
        refreshInterval: 1m
      permissionsClaimName: permissions
      permissionsRegex: '^(?P<namespace>temporal-system|[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.adhar)?):(?P<role>read|write|admin)$'
      authorizer: default
      claimMapper: default
      audience: temporal
  archival:                                         # server.archival (server-configmap.yaml:122-127); per D-24
    history:    { state: enabled, enableRead: <V-4b>, provider: { s3store: { region: us-east-1,
                  endpoint: http://rustfs.adhar-system.svc.cluster.local:9000, s3ForcePathStyle: true } } }
    visibility: { state: enabled, enableRead: <V-4b>, provider: { s3store: { … same … } } }
  namespaceDefaults:                                # server.namespaceDefaults (server-configmap.yaml:129-132)
    archival:
      history:    { state: disabled, URI: s3://temporal-archive }
      visibility: { state: disabled, URI: s3://temporal-archive }
  dynamicConfig:
    callback.allowedAddresses: [{ value: [] }]                 # F-1: MUST stay empty (also the default)
    system.enableCrossNamespaceCommands: [{ value: false }]    # D-13 (default false, pinned)
    frontend.exposeAuthorizerErrors: [{ value: false }]
    frontend.enablePrincipalPropagation: [{ value: true }]     # F-6, D-25
    limit.blobSize.error: [{ value: 2097152 }]                 # 2 MiB, the default, stated
    limit.historyCount.error: [{ value: 51200 }]
    system.visibilityAllowList: [{ value: true }]              # 1.33 flips the default (R-8)
  internal-frontend: { enabled: true, additionalEnv: [ <tracing + scoped archive credential, T0 V-14> ] }  # F-5; gRPC fenced, HTTP closed (§5.7)
  tls:                                                         # values.yaml:107-133; serverName required (_helpers.tpl:443,527)
    internode: { enabled: true, secretName: temporal-internode-tls, serverName: temporal-internode.adhar-system.svc }
    frontend:  { enabled: true, secretName: temporal-frontend-tls, requireClientAuth: false,
                 serverName: temporal-frontend.adhar-system.svc }
  additionalVolumes:      [{ name: db-ca, secret: { secretName: temporal-db-ca } }]   # the CNPG cluster CA (F-12)
  additionalVolumeMounts: [{ name: db-ca, mountPath: /etc/temporal/db-ca, readOnly: true }]
  additionalEnv:                                               # tracing: the chart has no otel: slot (F-8)
    - { name: OTEL_TRACES_EXPORTER, value: otlp }
    - { name: OTEL_EXPORTER_OTLP_ENDPOINT, value: http://alloy.adhar-system.svc.cluster.local:4317 }
    - { name: OTEL_EXPORTER_OTLP_TRACES_INSECURE, value: "true" }
  history:  { additionalEnv: [ <scoped archive credential, D-24> ] }
  worker:   { additionalEnv: [ <scoped archive credential, D-24> ] }
  frontend: { additionalEnv: [ <scoped archive credential, only if enableRead> ] }
  # T0: per-service additionalEnv REPLACES server.additionalEnv (server-deployment.yaml), so each repeats the tracing env.
  config.tls.refreshInterval: 1m                                 # T0 V-13: re-read rotated certificates
  metrics: { serviceMonitor: { enabled: false } }              # the package ships its own (§11.1)
admintools: { enabled: false }                                 # D-13
web:
  image: { repository: temporalio/ui, tag: 2.58.1 }            # chart default 2.56.1 (F-8)
  tls: { enabled: true, secretName: temporal-frontend-ca, serverName: temporal-frontend.adhar-system.svc,
         enableHostVerification: true }                        # values.yaml:647-655; ca.crt only (no client auth)
  additionalEnv: §5.6
```

Every path above was read from `values.yaml`, `templates/server-configmap.yaml`, `templates/server-dynamicconfigmap.yaml` and `templates/_helpers.tpl` at `temporal-1.8.0`. The schema Job's SQL connection needs the same TLS settings; T0-2 checks that it inherits them from `server.config.persistence`.

### 5.3 Deployments

| | frontend | internal-frontend | history | matching | worker | web | UI proxy |
|---|---|---|---|---|---|---|---|
| Replicas | 1 | 1 | 1 | 1 | 1 | 1 | 1 |
| Requests / limit (memory) | 100m / 256Mi, 768Mi | 50m / 128Mi, 512Mi | 150m / 384Mi, 1Gi | 100m / 256Mi, 768Mi | 50m / 192Mi, 512Mi | 20m / 64Mi, 256Mi | 10m / 32Mi, 128Mi |
| Probes | tcpSocket; readiness 5 s, liveness 10 s timeouts (gRPC probes cannot use TLS [S3]) | same | same | same | same | `/healthz` 5 s; liveness tcpSocket 10 s | `/ping` 5 s |
| Sync wave | 0 (after schema −2, after Database −5) | 0 | 0 | 0 | 0 | 5 | 5 |

*Starting figures (the chart example asks for 100m/512Mi per service). T0-6 measures idle and loaded `container_memory_working_set_bytes` and calibrates them. The target total is ≤ 0.5 CPU and 2 GiB of requests, plus the CNPG cluster.*

### 5.4 Persistence

```yaml
# manifests/platform/db.yaml (abridged; the argo-workflows archive-db.yaml:83-106 shape, INV-T11)
apiVersion: generators.external-secrets.io/v1alpha1
kind: Password
metadata: { name: temporal-db, namespace: adhar-system, annotations: { argocd.argoproj.io/sync-wave: "-6" } }
spec: { length: 32, noUpper: false, allowRepeat: true, symbolCharacters: "-_" }
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: temporal-db-credentials
  namespace: adhar-system
  annotations: { argocd.argoproj.io/sync-wave: "-6", argocd.argoproj.io/sync-options: "Delete=false,Prune=false" }
spec:
  refreshInterval: "0"                  # minted once; a rotated password locks the server out
  target: { name: temporal-db-credentials, template: { type: kubernetes.io/basic-auth,
            data: { username: temporal, password: "{{ .password }}" } } }
  dataFrom: [{ sourceRef: { generatorRef: { apiVersion: generators.external-secrets.io/v1alpha1, kind: Password, name: temporal-db } } }]
---
apiVersion: platform.adhar.io/v1alpha1
kind: Database
metadata:
  name: temporal-db
  namespace: adhar-system
  labels: { app.kubernetes.io/name: temporal-db, adhar.io/component: temporal }
  annotations:
    argocd.argoproj.io/sync-wave: "-5"
    argocd.argoproj.io/sync-options: SkipDryRunOnMissingResource=true,Delete=false,Prune=false
spec:
  parameters:
    databaseName: temporal
    credentials: { masterUsername: temporal }      # owner of both databases (local-cnpg.yaml:64, :296)
    additionalDatabases: [{ name: temporal_visibility }]
    credentialsSecret: temporal-db-credentials
    storageSize: 10Gi                              # xrd/database.xrd.yaml:204
    replicas: 1                                    # two instances (local-cnpg.yaml:62); 0 if the user opts in locally
    component: temporal
    backupSchedule: 0 50 3 * * *
    resources: { cpu: 100m, memory: 256Mi, memoryLimit: 768Mi }
```

- **The XRD is strict.** `TestPackageDatastoreRequestsOnlyUseFieldsTheirXRDDefines` must pass on this file (T0-2), which catches a field such as the first draft's `storageGB`.
- **Durability.** The platform's default StorageClass is node-local, so a single instance loses its volume with its node. Two instances (CNPG streaming replication, one primary, one replica) make a node loss a failover rather than a restore. Barman backups go to `s3://adhar-backups/cnpg/temporal-db` (the composition's default).
- **PostgreSQL 18 (V-1).** T0-2 runs `setup-schema` and `update-schema` for both stores against the platform's real CNPG image, then a 1-hour soak with the T0 load generator. On failure, `imageName` is pinned to the newest PostgreSQL 17 image the CNPG catalogue offers (never derived from `engineVersion`).
- **`btree_gin`.** The visibility schema creates it (`schema/postgresql/v12/visibility/schema.sql:2-4`). It is a *trusted* extension in PostgreSQL 18, so the owner can create it without superuser rights [S17]. Checked in V-1.
- **Upgrade order.** The schema Job (wave −2) finishes before the server pods roll (wave 0). Newer binaries on an older schema are unsupported; downgrading binaries is supported [S3]. Minors are taken one at a time (F-20, generator check). `TestTemporalSchemaJobPrecedesTheServer` (T0).
- **Point-in-time restore is a whole-platform event.** Restoring `temporal-db` rewinds every tenant's executions while Keycloak, Kubernetes Jobs, request objects and external side effects stay current. After a restore: activities that had completed after the restore point run again (Job names are deterministic, so create-or-get adopts a Job that still exists, and a missing one is re-created); decisions recorded after the restore point are lost, while their `DurableApproval` objects still exist with a final status, so the interpreter's watcher must **not** re-apply a request whose status is set (an operator re-creates it if wanted). The README's restore runbook lists these effects, and T6-12 is the restore drill that proves them.

### 5.5 Authorisation configuration and Keycloak

- Three properties are load-bearing, each with a guard (§15.1): `authorizer`/`claimMapper` `default`; `audience: temporal`; the bounded `permissionsRegex`.
- **`iss` is not checked** by the default mapper (F-2). The JWKS URI is the only trust anchor, so `keySourceURIs` lists only the in-cluster realm (`TestTemporalTrustsOnlyThePlatformRealm`).
- **Keycloak changes** (`security/keycloak/manifests/keycloak-config.yaml`): client `temporal` with the static roles `temporal-system:read` and `temporal-system:admin`; client scope `temporal`; clients `temporal-ui` and `temporal-provisioner` (the latter registered from the dedicated Secret); token exchange on `adhar-console`; the `adhar-console` audience on `adhar-cli`; `temporal-system:read` mapped to the three platform groups; `directAccessGrantsEnabled: false` on all new clients.
- **Token shape (V-2).** T0-3 creates a test user in a team group whose container role has a namespace role as composite, mints a console token, exchanges it and decodes the result. Expected: top-level `"permissions": ["shop-dev:read", "shop-dev.adhar:read", "team.acme.shop"]` (composites expanded) and `"aud": "temporal"`. If Keycloak emits the claim only under `resource_access`, or does not expand composites, the fallback is R-13.
- **Token growth.** A user in *N* projects with 1 + 3 environments carries 8N namespace entries of about 25 bytes (≈4 KB at N = 20). Acceptable for an `Authorization` header; R-6 tracks it, and T6-11 adds an alert.

### 5.6 The native UI and SSO

`web.additionalEnv` [S11]:

| Variable | Value | Why |
|---|---|---|
| `TEMPORAL_AUTH_ENABLED` | `true` | — |
| `TEMPORAL_AUTH_PROVIDER_URL` / `_ISSUER_URL` | `https://keycloak.<host>/realms/adhar` (rendered at seed time) | — |
| `TEMPORAL_AUTH_CLIENT_ID` / `_CLIENT_SECRET` | `temporal-ui` / from `temporal-ui-oidc` | its own client; per-app session |
| `TEMPORAL_AUTH_CALLBACK_URL` | `https://temporal.<host>/auth/sso/callback` | — |
| `TEMPORAL_AUTH_SCOPES` | `openid,profile,email,temporal` | brings `permissions` and `aud: temporal` |
| `TEMPORAL_AUTH_REDIRECT_TO_PROVIDER` | `true` | click-free behind an existing Keycloak session |
| `TEMPORAL_DISABLE_WRITE_ACTIONS` | `true` | the UI offers no mutations |
| `TEMPORAL_CODEC_ENDPOINT` | unset | no payload codec in T1 |

- **The gate.** An oauth2-proxy (`ui-proxy.yaml`) sits in front with its own cookie `_adhar_sso_temporal`, `--allowed-group` for the three platform groups, `--skip-provider-button`, and **no** injected credential (it passes nothing upstream). It keeps tenants and self-registered realm users off the route; the UI then signs the staff member in with its own OIDC client, click-free behind the Keycloak session.
- **Why mutations cannot happen through it.** Staff hold `temporal-system:read` and nothing more, so the frontend refuses any mutating call the UI might make. `TEMPORAL_DISABLE_WRITE_ACTIONS` **is** enforced by the UI server (T0 V-3: terminate/signal/start → 405; with it off, the frontend → 403), so both layers hold.
- **Click-free coverage.** An entry goes in `platform/controllers/adharplatform/sso_click_free_test.go`.
- The UI 2.58.1 server already disables grpc-gateway's `X-HTTP-Method-Override` (CVE-2026-37236) [S45].

### 5.7 Network policy (INV-T7)

A CiliumNetworkPolicy on `app.kubernetes.io/instance: temporal`:

| Port | Allowed from |
|---|---|
| frontend 7233 (gRPC), 7243 (HTTP) | the console Deployment; interpreter pods (`app.kubernetes.io/component: adhar-interpreter`); every namespace labelled `adhar.io/temporal-namespace` (team workers); provisioner and sweeper pods; `temporal-web`; Temporal server pods |
| internal-frontend 7236 (gRPC), history 7234, matching 7235, worker 7239, membership 6933–6939 | **Temporal server pods only** |
| internal-frontend 7246 (HTTP), pprof 7936 | **nobody**, server pods included (F-1). The system worker uses gRPC 7236. |
| metrics 9090 | Prometheus only |
| web 8080 | the UI proxy only |
| UI proxy 4180 | the Gateway (Envoy, `fromEntities: ingress`) |

Egress from the server pods: kube-dns, `temporal-db-rw:5432`, Keycloak `:8080` (JWKS), RustFS `:9000` (archival) and Alloy `:4317`. Nothing else. `TestInternalFrontendHTTPIsUnreachable` checks the policy; T0 acceptance 3 checks it live from a server pod.

### 5.8 TLS

- **`Issuer temporal-ca`:** a namespaced selfSigned `Issuer` → `Certificate temporal-ca` (isCA) → `Issuer temporal-ca`, all in adhar-system, so no other package can sign with this CA. The package adds no `ClusterIssuer`.
- **Certificates:** `temporal-internode-tls` (DNS names of every server Service, used both ways, SAN includes the internode `serverName`) and `temporal-frontend-tls` (`temporal-frontend.adhar-system.svc` and `…svc.cluster.local`). The UI needs only `ca.crt` (`temporal-frontend-ca`, a ConfigMap-sourced Secret), because the frontend does not require client certificates.
- **CA distribution.** The CA's public certificate is `ConfigMap adhar-system/adhar-temporal-ca`. Each `TemporalNamespace` copies it into its namespace (an `Object`) for team workers; interpreters and the console mount it in adhar-system.
- **Rotation.** cert-manager renews; the server re-reads the files only with `global.tls.refreshInterval` set (T0 V-13: without it the old certificate was served indefinitely; with `1m` the new one was served within ~105 s, no restart). `values.yaml` sets it through `server.config.tls`.

### 5.9 Archival

Archival is decided by T0 V-4 before any namespace exists (F-10), with the three outcomes of D-24:
- **RustFS works and a scoped user can be made** (V-4a, V-4b): a RustFS user and policy limited to `temporal-archive`, created by an idempotent Job with the platform's bucket client exactly as the Organisation composition already creates its per-organisation user (`rc admin user add` / `policy create` / `policy attach`, `compositions/organisation/local.yaml:377-406`), so V-4b is expected to pass. The credential is mounted through per-service `additionalEnv` into history, worker and frontend. Archived reads on. Prod-tier namespaces have archival on; dev and test may turn it on later.
- **RustFS works, no scoped user:** the only available credential would be RustFS root, which is **not** used, so archival stays off until a scoped credential exists. Namespaces are still created with the URI, so archival can be enabled later without recreating them. *This keeps root out of every Temporal pod.* The README records it.
- **RustFS fails:** the provider block is removed before the first install; namespaces created then can never gain archival.

Per-namespace URI prefixes (`s3://temporal-archive/<tns>`) are unverified for s3store's path handling; T1 uses one URI, so authorisation to archived data stays the API's.

### 5.10 Kyverno policies (CEL types)

Every policy sets `spec.evaluation.background.enabled: false` (no PolicyReports; `argo-workflows/manifests/platform/policies.yaml:122-123` is the spelling) and ships `make policy-test` fixtures for allow and deny.

| # | Policy | Kind, failure policy | Effect |
|---|---|---|---|
| P1 | `adhar-durableworkflow-gitops-only` | `ValidatingPolicy` (`policies.kyverno.io/v1`), `Ignore` (0026 precedent) | In `adhar.io/tier: test\|prod` namespaces, CREATE, UPDATE or DELETE of `durableworkflows` (the main resource only; `durableworkflows/status`, which the interpreter writes, is not matched) is admitted only from `system:serviceaccount:adhar-system:argocd-application-controller` or `…:crossplane`. |
| P2 | `adhar-durableworkflow-drafts-dev-only` | `ValidatingPolicy`, `Ignore` | A `DurableWorkflow` labelled `adhar.io/workflow-draft` only in `tier: dev`, named `*-draft-<slug>`, with `adhar.io/draft-expires` ≤ now + 7 d |
| P3 | `adhar-durable-bounds` | `ValidatingPolicy`, `Ignore` | Structural caps on `DurableWorkflow` (the CRD preserves unknown fields): contract supported, ≤ 200 tasks per DAG, depth ≤ 5, `maxParallel` ≤ 100, script source ≤ 64 KiB, no `value:` on an env var matching the secret regex, `container.resources.requests` present. Caps on requests: `DurableRun.spec.input` ≤ 64 KiB, signal payload ≤ 64 KiB. This is level B (§8.5). |
| P4 | `adhar-durable-cleanup` | `DeletingPolicy` (`policies.kyverno.io/v1beta1`, as `argo-workflows/manifests/platform/cleanup.yaml:26-27`), every 30 min | deletes expired drafts, and request objects 7 d after their `status.settledAt` |
| **P5** | `adhar-durable-request-actor` | `ValidatingPolicy`, **`Fail`** | On CREATE of `durableruns`, `durableapprovals` and `durablerunactions`: `object.spec.actor.username == request.userInfo.username` and `object.spec.actor.groups` equals `request.userInfo.groups` as a set. In `tier: prod`, a `DurableRunAction` with `action` ∈ {terminate, reset} is admitted only when the actor's groups contain a platform group or `oidc:org-<org>-admin`, with `<org>` read from `namespaceObject.metadata.labels['adhar.io/organisation']`. Fail-closed: if Kyverno is down, nobody can start or approve, which is the safe direction (alert `KyvernoAdmissionDown` exists). |
| **P6** | `adhar-temporal-tenancy-origin` | `ValidatingPolicy`, **`Fail`** | CREATE and UPDATE of `temporalnamespaces.platform.adhar.io` only from `system:serviceaccount:adhar-system:crossplane` and only in `adhar-system` (Appendix A #1). |

- **How clients fill `spec.actor`.** The console gateway and the CLI call `SelfSubjectReview` (`authentication.k8s.io/v1`) as the user and copy `status.userInfo` into the object. The Java kit does the same with the pod's ServiceAccount token (§7.10).
- **Native admission as defence in depth (V-29).** P5 and P6 could also be expressed as Kubernetes `ValidatingAdmissionPolicy` objects, which need no webhook. V-29 checks whether Kyverno 1.x can emit them from a `ValidatingPolicy` on this cluster; if so, the package uses that mode.
- **No reserved-service-account policy is needed.** Interpreters run in adhar-system; a tenant cannot run a pod as them.

### 5.11 Argo CD integration

- **Health checks.** `resource.customizations.health.platform.adhar.io_TemporalNamespace` and `…_DurableWorker` read the composite's `Ready`/`Synced` conditions. They go into both `hack/argocd/values*.yaml` files and are regenerated into both install manifests.
- **`DurableWorkflow` has no health check by design** (Healthy when present is correct). Request objects are not in Git, so Argo CD never sees them.
- **Step Jobs are not Argo CD resources.** They are created by the interpreter and carry no tracking id (memory `tekton-runs-inherit-argocd-tracking`).
- **Guard.** `TestArgoCDReconciliationMatchesItsGeneratorValues` is extended to the new keys.

### 5.12 Enablement, lifecycle and rollback

| File / test | Change |
|---|---|
| `platform/stack/adhar-appset-production.yaml` | new element `temporal` (`category: application`, `manifestPath: application/temporal/manifests/platform`), `enabled: "true"` **after** T1 acceptance (D-30) |
| `platform/stack/adhar-appset-local.yaml` | same element, `enabled: "false"`; `TestLocalProductionAppSetParity` holds |
| `platform/stack/environments/{prod,local,dev,test}/config.yaml` | mirrored (`TestEnvironmentConfigsMatchAppSets`) |
| `CLAUDE.md` | element counts, and a "Temporal" implementation note (identity model, fencing, shards and archival URI immutable, PG version, sweeper) |
| Rollback | Disable the element. INV-T11 keeps the Database, its credential, the Bucket, the CRDs and the descriptor, so the Project gate stays open and every `TemporalNamespace` XR keeps its composed objects (**sticky gate**, §6.4). Running executions pause while the server is gone and resume when it returns. T0 acceptance 9 tests exactly this. Purging is a README runbook: deprecate every namespace, then delete the Database XR (barman backups stay), the Bucket, the descriptor and the CRDs. |

---

## 6. The control plane (adhar repo)

### 6.1 Decision: what the Project composes

The Project composition composes **one `TemporalNamespace` XR per Kubernetes namespace it owns** (home and each resolved environment), each provisioning both Temporal namespaces of D-36. It first does so only when the descriptor `ConfigMap adhar-system/adhar-temporal` exists (`ExtraResources`, the same gate pattern as `argoWorkflowsCRD`, `local.yaml:132,405-408`). **Once a Project has composed a `TemporalNamespace`, it keeps composing it** even when the descriptor is absent, reading its own observed composed resources (`.observed.resources`), so a disabled package, a re-sync or a transient `ExtraResources` miss never deletes tenant wiring (the silent-gate class, memory `crossplane-providerconfig-silent-skip`).

| Alternative | Verdict |
|---|---|
| One Temporal namespace for the whole project (the literal D-3) | Rejected as the default (F-7). Available only with a custom authorizer (R-3). Q-1. |
| One Temporal namespace per Kubernetes namespace, shared by the interpreter and team workers (the first draft) | Rejected (F-4): a team worker's `write` could answer the interpreter's tasks. |
| One per organisation | Rejected (D-3, user) |
| Composed by the Environment XR | Rejected: the Project already resolves home and environments in one place (`local.yaml:115-126`). |

### 6.2 XRD `TemporalNamespace` (`xrd/temporalnamespace.xrd.yaml`, `apiextensions.crossplane.io/v2`, `scope: Namespaced`)

```yaml
spec:
  parameters:
    namespace:      string   # the Kubernetes namespace (DNS-1123, ≤ 63); a HINT, verified (below)
    project:        string
    projectUID:     string
    organisation:   string
    team:           string
    environment:    string   # "" for the home namespace
    tier:           dev | test | prod
    access:         admin | edit | view          # mirrored from the environment (INV-T3)
    approverGroups: [string]                     # from the environment; bound to adhar-durable-approver
    retention:      duration                     # default by tier: 72h | 168h | 720h; min 1h
    archival:       bool                         # default tier == prod (only if the descriptor says archival is available)
    rps:            { frontend: int, visibility: int }   # default by tier
    interpreter:    auto | on | off              # default auto (D-37)
status:
  temporalNamespaces: { code: string, canvas: string }
  provisioned: bool
  interpreter: { deployed: bool, client: string, blockedBy: string }
  message: string
```

**Parameters are never trusted for identity (Appendix A #1).** The composition refuses (Ready=False, nothing composed into the target) unless all of the following hold:
1. The XR is in `adhar-system` and was created by Crossplane (P6 enforces this at admission; the composition re-checks `metadata.namespace`).
2. The XR's owner is a `Project` XR (`metadata.ownerReferences`, `crossplane.io/composite` label), read through `ExtraResources`, whose name, organisation, team and uid equal `project`, `organisation`, `team` and `projectUID`.
3. The target Namespace (read through `ExtraResources` by name) carries `adhar.io/project`, `adhar.io/organisation`, `adhar.io/team` and `adhar.io/project-uid` equal to the same values (labels added by T1-4).
4. The name passes the reserved denylist (INV-T16): not `temporal-system`, `default`, `temporal-*`, `adhar-system`, `kube-*`.

### 6.3 Composition `compositions/temporalnamespace/local.yaml`

Pipeline mode, function-go-templating plus function-auto-ready. Every object targeting `<ns>` or adhar-system is a provider-kubernetes `Object` (a namespaced XR cannot compose another namespace's objects directly; `compositions/env/local.yaml:105-306` is the precedent).

1. **Provisioner Job** (adhar-system), named `tns-<ns>-<hash8(declaration)>`, admin-tools 1.32.2 image, client-credentials token of `temporal-provisioner` from the dedicated Secret. Inputs come in as environment variables, never spliced into the shell. Idempotent, each step re-runnable:
   1. **Refuse before any call** if the name is reserved, or if an existing Temporal namespace's `data` lacks `adhar.io/project-uid` or carries a different one (T-11). `--data` values are JSON (T0 V-14): the uid is stored and compared as the JSON string `"<uid>"`.
   2. For each of `<ns>` and `<ns>.adhar`: `temporal operator namespace describe`; if missing, `namespace create --retention … --history-archival-state … --history-uri s3://temporal-archive --visibility-archival-state … --visibility-uri … --data adhar.io/project-uid=<uid> --data adhar.io/project=<p> --data adhar.io/organisation=<o>`; then `namespace update` for retention, archival state and description.
   3. `temporal operator search-attribute create` for the §4.7 attributes of each namespace ("already exists with the same type" is success, V-14).
   4. *(T0 V-9: moved to the keycloak package's reconciler, which this Job only REQUESTS through a labelled ConfigMap — §13.3.1.)* Keycloak: ensure client roles `<ns>:read`, `<ns>:write`, `<ns>.adhar:read`, `<ns>.adhar:write` on client `temporal`; ensure container roles `team.<org>.<team>` and `orgadmin.<org>` exist; make both `:read` roles composites of both container roles (INV-T3), and remove any composite that names a namespace this project no longer owns.
   5. If an interpreter is wanted: ensure client `temporal-w-<ns>-interpreter` with service-account roles `<ns>.adhar:write` and `<ns>:write`, access-token lifespan 300 s, secret = the value of Secret `adhar-system/temporal-w-<hash10(ns)>-interp`.

   The Job is Ready only on success; its outcome is observed into `status.provisioned`, because auto-ready cannot read a Job's success (memory `auto-ready-and-statusless-kinds`).
2. **Namespace label** `adhar.io/temporal-namespace: <ns>` (an `Object` patch).
3. **In `<ns>`**:
   - `ServiceAccount adhar-durable-step` (automount off; no Role) and `ServiceAccount adhar-durable-resource` (no Role from the platform);
   - `ConfigMap adhar-temporal-ca`;
   - `RoleBinding adhar-durable-approver` → ClusterRole `adhar-durable-approver`, subjects `oidc:<group>` for each of `approverGroups`;
   - `Role adhar-interpreter` + `RoleBinding` to `system:serviceaccount:adhar-system:interp-<hash10(ns)>`: jobs create, get, list, watch, delete; pods get, list, watch; pods/log get; `durableworkflows` get, list, watch; `durableworkflows/status`, `durableruns/status`, `durableapprovals/status`, `durablerunactions/status` update; the three request kinds get, list, watch; `durableworkers.platform.adhar.io` get, list, watch. **No secrets access** (INV-T15). Kubernetes' escalation check applies when provider-kubernetes creates this Role; T1-3 proves it with a server-side dry-run.
4. **In adhar-system**, if the interpreter is wanted (D-37): `ServiceAccount interp-<hash10(ns)>`, `ExternalSecret temporal-w-<hash10(ns)>-interp` (Password generator, `refreshPolicy: CreatedOnce`), `Deployment interp-<hash10(ns)>` (platform image, `args: [workflow, interpreter, --namespace=<ns>]`, requests 20m/48Mi and limit 128Mi pending V-8, probes with explicit timeouts, `enableServiceLinks: false`, `terminationGracePeriodSeconds: 60`), `PodMonitor`, and a `CiliumNetworkPolicy` with egress only to `temporal-frontend:7233`, Keycloak `:8080`, the kube-apiserver entity and the events bridge. In production, a KEDA `ScaledObject` (D-40):
   - `minReplicaCount: 0`, `maxReplicaCount: 1`, `cooldownPeriod: 600`;
   - one Prometheus trigger on platform Prometheus, **no Temporal credential**: `sum(approximate_backlog_count{temporal_namespace=~"<ns>(\\.adhar)?",task_queue="adhar-interpreter"}) + sum(temporal_worker_task_slots_used{temporal_namespace=~"<ns>(\\.adhar)?",job="interp"}) + sum(adhar_durable_requests_pending{namespace="<ns>"})`, where the last series comes from kube-state-metrics custom-resource state for request objects with no `status.settledAt` (the `metricLabelsAllowlist` precedent, `TestKubeStateMetricsExportsTheBatchLabels`);
   - a durable timer firing makes a workflow task appear in the backlog, so a sleeping interpreter wakes within one polling interval (30 s) plus pod start. V-23 confirms the backlog series and V-28 the trigger; until both pass, `minReplicaCount: 1`.
5. **Stickiness.** The interpreter objects are composed while `interpreter: on`, or `auto` with any `DurableWorkflow` or `DurableWorker` in `<ns>`, **or whenever they were composed before** (observed resources). `interpreter: off` removes them only after the provisioner's visibility check (`ExecutionStatus='Running'` in both namespaces) returns zero; otherwise `status.interpreter.blockedBy` names the open runs.
6. **Status.** `temporalNamespaces`, `interpreter`, `message`.

**Deletion and revocation (D-23, D-39).** Deleting the XR garbage-collects every composed object, the interpreter included. The Temporal namespaces and Keycloak roles are left to the **sweeper**: every 10 min it lists Temporal namespaces carrying `adhar.io/project-uid`, lists `TemporalNamespace` XRs and `DurableWorker` XRs, and for any namespace whose XR has been absent in two consecutive sweeps, it deprecates them with `UpdateNamespace` (`state: NAMESPACE_STATE_DEPRECATED`; the CLI has no flag for it, T0 V-14 — and deprecation does not stop new runs, so the role removal is what revokes) and deletes the four namespace roles (so no composite still grants them) and every `temporal-w-<ns>-*` client. It also deletes `temporal-w-*` clients whose `DurableWorker` is gone. It refuses to act, and raises `TemporalSweeperRefused`, when either list fails or comes back empty while owned namespaces exist ("could not ask" is never "nothing exists"). T1 acceptance 5 deletes a project and checks that its roles and clients are gone within two sweeps.

### 6.4 Project composition changes (`compositions/project/local.yaml`, `xrd/project.xrd.yaml`)

- `ExtraResources` gains `temporalDescriptor` (`ConfigMap adhar-system/adhar-temporal`).
- The sticky gate of §6.1.
- One `TemporalNamespace` per `$resolved` entry and one for home, named `<project>-temporal[-<env>]` in `$xrns`, passing `projectUID` (the Project XR's `metadata.uid`), `tier`, `access`, `environment`, `organisation`, `team` and `approverGroups`. If `$xrns` is not `adhar-system`, P6 refuses the XR, and the Project's status says so.
- Every Namespace the Project and Environment compositions create gains `adhar.io/project-uid` (and keeps `adhar.io/project`, `adhar.io/organisation`, `adhar.io/team`).
- The Project XRD gains the optional `environments[].approverGroups: [string]` (Q-12).
- **Render tests** (`platform/controllers/adharplatform/temporal_namespace_render_test.go`): descriptor absent and never composed → nothing; present → 1 + |envs| XRs; descriptor removed after composition → the same XRs still rendered (sticky); access mirrors `read` only; a project named after its organisation; a custom environment namespace (`local.yaml:122`); a Project outside adhar-system → refused.

### 6.5 Worker identity and how an Application declares a worker: XRD `DurableWorker`

```yaml
apiVersion: platform.adhar.io/v1alpha1
kind: DurableWorker                  # short name dw
metadata: { name: orders-worker, namespace: shop-dev }   # in deploy/base, promoted with the app
spec:
  parameters:
    application: orders               # adhar.io/application
    mode: worker | client             # client = start/signal/query only (withTemporal on web services)
    taskQueue: orders                 # default = application
    workflowTypes:                    # → catalogue entries and canvas "Code workflow" nodes (D-32)
      - { name: OrderSaga, description: "Reserve, charge, ship with compensation",
          input: { $ref: "#/schemas/OrderRequest" }, signals: [ { name: cancel } ], updates: [ { name: approveRefund } ] }
    schemas: { OrderRequest: { type: object, properties: { orderId: { type: string } }, required: [orderId] } }
    versioning: autoUpgrade           # pinned = later phase
status:
  catalog: { workflowTypes: [...], taskQueue: orders, temporalNamespace: shop-dev }
  credentialSecret: temporal-w-orders-worker
  ready: bool
```

- **Tenants create this XR on purpose**, so its composition takes **no** namespace parameter. It uses `metadata.namespace`, requires that Namespace to carry `adhar.io/temporal-namespace` (set only by `TemporalNamespace`), refuses the reserved worker name `interpreter`, and grants `write` on `<ns>` only, never on `<ns>.adhar`.
- It renders, **in the XR's own namespace** (no `Object`; all namespaced beside the XR):
  - `ExternalSecret temporal-w-<name>` (generator, `refreshPolicy: CreatedOnce`; rotation T6-13);
  - `ConfigMap <name>-temporal`, which the app's Deployment `envFrom`s (the composition never owns the Deployment). It carries `ADHAR_TEMPORAL_ADDRESS=temporal-frontend.adhar-system.svc.cluster.local:7233`, `ADHAR_TEMPORAL_NAMESPACE=<ns>`, `ADHAR_TEMPORAL_TASK_QUEUE`, `ADHAR_TEMPORAL_TLS=true`, `ADHAR_TEMPORAL_CA_FILE` and `ADHAR_TEMPORAL_OIDC_{ISSUER,CLIENT_ID,CLIENT_SECRET_FILE}`;
  - a provisioner-read `Role` for that Secret name;
  - `PodMonitor <name>-temporal` (selector `adhar.io/application`, relabelling);
  - `PrometheusRule <name>-temporal` (§11.3);
  - a `CiliumNetworkPolicy` egress to the frontend and Keycloak, selected by `adhar.io/application`.
- It renders, in adhar-system through an `Object`, a provisioner Job: client `temporal-w-<ns>-<name>` with role `<ns>:write` and lifespan 300 s (`mode: worker` **and** `client`; Temporal has no narrower role for starting).
- Status: `catalog` copied from `parameters`.
- **What a team's `write` on `<ns>` means.** Any `write` holder in `<ns>` can act on any code-first run there, by Temporal's own design: their workers, and in dev and test the team itself (it can read the worker Secret). Separation of duties inside code-first workflows is the team's code. The platform passes the admitted actor into a code-first Update's arguments when a person acts through a `DurableRunAction` or `DurableApproval`, and principal propagation stamps the interpreter as the caller. None of this reaches `<ns>.adhar`.
- **The Application composition** branches on `adhar.io/workload: durable-worker` as it does for `batch` (0025): Kargo verification for a worker is in §10.4.

### 6.6 CRDs and RBAC

- **`durableworkflows.workflows.adhar.io`**, short name `dwf` (avoiding Argo's `wf`). Status subresource (`lastRun`, `runs7d`). Minimal structural schema: `spec.contract` (int, required), `spec.entrypoint`, `spec.templates` (array, `x-kubernetes-preserve-unknown-fields`). Full validation is in P3 and in the start activity.
- **`durableruns`** (`dwr`), **`durableapprovals`** (`dwa`), **`durablerunactions`** (`dwx`). Each has a status subresource and `x-kubernetes-validations: [{rule: "self == oldSelf", message: "spec is immutable"}]` on `spec`, and requires `spec.actor`.

  ```yaml
  # DurableRun.spec (one of definition | workflow)
  actor: { username: string, groups: [string] }
  definition: { name: string, specHash: string }       # a canvas run
  parameters: { <name>: string }
  workflow: { type: string, taskQueue: string }         # a code-first run; must be declared by a DurableWorker here
  input: object                                         # ≤ 64 KiB (P3), validated against the declared schema
  # DurableApproval.spec
  actor, run: { workflowId, runId }, node: string, decision: approve | reject, comment: string (≤ 2 KiB)
  # DurableRunAction.spec
  actor, run: { scope: canvas | code, workflowId, runId }, action: signal | cancel | terminate | reset,
  signal: { name, payload }, reset: { to: first | last-completed | event, eventId, excludeSignals }, reason
  # status (all three)
  phase: Pending | Accepted | Refused | Done, reason, workflowId, runId, temporalNamespace, settledAt
  ```
- **Aggregated ClusterRoles** in the package:
  - `adhar-durable-view` → `view`: get, list, watch on all four kinds;
  - `adhar-durable-edit` → `edit`/`admin`: create, update, patch, delete `durableworkflows`; create and delete the three request kinds;
  - `adhar-durable-approver` (not aggregated): create `durableapprovals`; get, list, watch `durableruns`, `durableworkflows`, `durableapprovals`.
- **Status writes** belong to the interpreter's Role only (§6.3); no aggregated role grants any `*/status` verb.
- `console-event-watcher` gains get, list and watch on the four kinds (`TestConsoleWatchedResourcesAreGranted`).
- The Project's `ResourceQuota` gains `count/durableruns.workflows.adhar.io: 2000` and the same for the other two request kinds (0026 INV-7: bounded objects on the API server).

---

## 7. The interpreter

### 7.1 Why Argo's vocabulary, under its own kind

- **The designer already speaks Argo's DAG language.** Its projection, `depends` grammar, positions codec, layout, ops, undo and round-trip corpus all work on `templates[].dag.tasks[]` (`model/project.ts:98-99,301`; `model/depends.ts:16,50,126,198-260`; `model/positions.ts:15-52`; `model/layout.ts:36-107`; `model/ops.ts`; `model/validate.ts:49-66`). A document using the same field names opens on the same canvas with the same behaviour (INV-T9).
- **A separate kind, not a flag on a WorkflowTemplate.** Argo's controller would still serve the object, and the interpreter cannot honestly reproduce artifacts, `containerSet`, daemons, sidecars, volumes, `podSpecPatch`, `synchronization`, `memoize`, plugins and Argo's expression engines.
- **The CNCF Serverless Workflow specification** is rejected as a second graph language on one canvas (its current release was not re-checked; UNVERIFIED).

### 7.2 The document (contract 1)

```yaml
apiVersion: workflows.adhar.io/v1alpha1
kind: DurableWorkflow
metadata:
  name: release-check
  namespace: shop-dev
  annotations:
    workflows.argoproj.io/title: Release check
    adhar.io/designer-positions: '{"smoke":[0,0],"approve":[280,0]}'
spec:
  contract: 1                          # refused at start if unknown (§7.9)
  entrypoint: main
  arguments: { parameters: [ { name: version }, { name: env, enum: [dev, test] } ] }
  defaults: { retryStrategy: { limit: 2 }, timeout: 30m }
  signals: [ { name: hold, schema: { type: object, properties: { reason: { type: string } } } } ]
  schedules: [ { name: nightly, calendar: [ { hour: "2", minute: "0" } ], timezone: Asia/Singapore, overlap: Skip } ]
  onExit: notify
  templates:
    - name: main
      dag:
        maxParallel: 10
        tasks:
          - { name: smoke, template: http-smoke }
          - { name: approve, depends: smoke,
              templateRef: { name: adhar-steps, template: approval, clusterScope: true },
              arguments: { parameters: [ { name: approvers, value: "ws-team-shop.payments" },
                                         { name: forbidSelfApproval, value: "true" }, { name: timeout, value: 72h } ] } }
          - { name: migrate, template: migrate-db, depends: approve, compensate: { template: rollback-db } }
          - { name: per-region, template: warm-cache, depends: migrate, withItems: [eu, us, ap] }
          - { name: ship, depends: per-region, workflow: { type: OrderReleaseNotes, taskQueue: shop-notes } }   # code-first
    - name: http-smoke
      http: { url: "https://shop.{{workflow.parameters.env}}.example/healthz", successCondition: "response.statusCode == 200",
              timeoutSeconds: 10, outputs: { headers: [etag] } }
    - name: migrate-db
      container: { image: ghcr.io/acme/migrate:1.4.2, command: [/migrate], args: [up],
                   env: [ { name: DB, valueFrom: { secretKeyRef: { name: shop-db-app, key: uri } } } ],
                   resources: { requests: { cpu: 100m, memory: 128Mi }, limits: { memory: 256Mi } } }
      outputs: { parameters: [ { name: applied, valueFrom: { path: /tmp/applied } } ] }
      retryStrategy: { limit: 3, retryPolicy: OnFailure, backoff: { duration: 10s, factor: 2, cap: 2m, maxDuration: 10m } }
      activeDeadlineSeconds: 900
    - name: rollback-db
      container: { image: ghcr.io/acme/migrate:1.4.2, command: [/migrate], args: [down],
                   resources: { requests: { cpu: 100m, memory: 128Mi } } }
    - name: warm-cache
      script: { image: ghcr.io/acme/tools:2.0.1, command: [sh], source: 'curl -fsS "$URL/$PARAM_ITEM"',
                resources: { requests: { cpu: 50m, memory: 64Mi } } }
    - name: notify
      http: { url: "https://chat.example/hook", method: POST,
              headers: [ { name: Authorization, valueFrom: { secretKeyRef: { name: chat-hook, key: token } } } ] }
```

| Field class | Fields | Rule |
|---|---|---|
| **Borrowed from Argo, same meaning** | `entrypoint`, `arguments.parameters` (`enum`, `description`), `templates[].dag.tasks[]` with `depends` (full grammar, `depends.ts:16`), `withItems`/`withParam`, `template`/`templateRef`, `arguments`, `retryStrategy.{limit, retryPolicy, backoff.{duration, factor, cap, maxDuration}}` (§7.3), `activeDeadlineSeconds`, `onExit`, `container`, `script`, `resource`, `http`, `suspend.duration`, tokens `{{inputs.parameters.x}}`, `{{workflow.parameters.x}}`, `{{tasks.t.outputs.parameters.p}}`, `{{item}}`, `{{item.k}}` | These convert between engines without change. |
| **Borrowed, with a stated difference** | `outputs.result` (Argo: a script's stdout) and `outputs.parameters[].valueFrom.path`, both produced by the platform wrapper (§7.11): stdout's **last 3 KiB** and declared files, within the 4096-byte termination message. `retryStrategy.limit` as an expression is resolved **once at start** against the run's parameters; anything else non-integer is refused. | Convert shows the difference in its diff preview; the round-trip corpus has a case for each. |
| **Different on purpose** | `when` is **CEL** over a closed set (`inputs`, `workflow.parameters`, `tasks.<t>.{phase,outputs}`, `item`), with no `now()` and no other non-deterministic function | Argo's `govaluate`/`expr` are not reproduced. |
| **Interpreter only** | `contract`, `defaults`, `signals`, `schedules`, `dag.maxParallel`, `tasks[].compensate`, `tasks[].workflow` (a code-first workflow by type and task queue), `tasks[].workflowRef` (another `DurableWorkflow`), `templates[].subflow.isolate`, `http.outputs` (the allow-list of §7.11) | A "Temporal only" diagnostic if pasted into a WorkflowTemplate |
| **Refused** | artifacts, `containerSet`, `daemon`, `sidecars`, `volumes` (other than `emptyDir`), `podSpecPatch`, `synchronization`, `memoize`, `plugin`, `steps` templates, `serviceAccountName`, `hooks`, `data`, `retryStrategy.expression`, `retryStrategy.affinity`, `outputs.artifacts`, `valueFrom` other than `path` on container/script outputs, and a container with outputs but no `command` (the wrapper must know what to run) | "Argo only: convert to Argo or remove" |

**New dependency.** `github.com/google/cel-go` in `adhar/go.mod`, pinned by D-38 in T1-1. The console's level A checks `when` syntax with a small CEL parser (a library chosen and vetted in T3); full semantics come from level C.

### 7.3 Node kinds → Temporal primitives

The 0026 palette is `NodeKind` in `model/kinds.ts:16-36`.

| Node | Temporal mapping | Notes |
|---|---|---|
| **container** | activity `adhar.step.job` → `batch/v1` Job (§7.11) | Outputs through the wrapper. |
| **script** | the same Job activity; source in env `ADHAR_SCRIPT`, `sh -c "$ADHAR_SCRIPT"`, parameters as `PARAM_<NAME>` | Source ≤ 64 KiB (Linux `MAX_ARG_STRLEN` is 128 KiB per env string). No Script node for new Temporal documents (§8.6). |
| **resource** | the Job activity, running `adhar workflow step resource` from the platform image as `adhar-durable-resource` | The team grants that service account whatever its resource steps need, in its own manifests (INV-T15). |
| **http**, **http-check** | the Job activity, running `adhar workflow step http` from the platform image as `adhar-durable-step` | The call leaves from the **tenant namespace**, under its egress policy (§12.1). Header secrets are `secretKeyRef` env, resolved by the kubelet. Idempotency key `<wid>/<node>@<userAttempt>` in header `Idempotency-Key`. |
| **approval** | `DurableApproval` → Update `adhar.decide` (§7.6); waiting with `workflow.AwaitWithTimeout` (`workflow/deterministic_wrappers.go:87`, `internal/workflow.go:839`@v1.52.0) | On timeout: **reject** (as 0026). `AdharAwaiting` is upserted while waiting. |
| **timer** | `workflow.NewTimer` | 2 events |
| **template** → WorkflowTemplate | delegated to Argo (`adhar.step.argo`, §7.11) | only when Argo is installed |
| **template** → `workflowRef` | child workflow `adhar.interpreter` in `<ns>.adhar`, with the snapshot resolved by the parent's start activity | `ParentClosePolicy: TERMINATE` by default, `REQUEST_CANCEL` selectable |
| **wait-healthy** | native activity (code moves from `cmd/workflow/wait.go` into `platform/workflows/steps/`) | reads Kubernetes objects through the interpreter's client; no network call to the tenant |
| **k6** | the Job activity with the catalogue's image (`docker.io/grafana/k6:1.3.0`, `adhar-steps.yaml.tmpl:280`) | the same thresholds and outputs contract |
| **batch-job** | native activity wrapping `adhar batch run … --wait` (`cmd/batch/step.go:68-216`) | outputs `executionId`, `exitStatus`; long waits heartbeat |
| **chaos** (game day) | delegated to Argo only | Temporal never injects faults |
| **subflow** | inline by default; with `isolate: true`, a child workflow | isolating keeps the parent's history small |
| **exit handler** | `onExit` after the DAG, on `workflow.NewDisconnectedContext` (`workflow/context.go:128`) | runs after Cancel; Terminate kills without running code |
| **fan-out** | ≤ 100 items: a `workflow.Go` loop with a `maxParallel` semaphore (default 10, max 100). More than 100 items: child workflows of ≤ 100 items each. | Total in-workflow activities per execution ≤ 2,000 (§7.8) |
| **code workflow** *(new)* | activity `adhar.step.codeworkflow`: starts the type in **`<ns>`** with the interpreter's client, id `<wid>.<nodePath>.<userAttempt>` (reuse policy RejectDuplicate, so a retried activity attaches to the same run), heartbeats while it waits for the result, and requests cancellation on cancel | Cross-namespace child workflows stay off (D-13); the catalogue comes from `DurableWorker.status.catalog` |
| **wait for event** *(new, T5)* | signal `adhar.event.<name>` with a timeout, fed by a platform relay from the bus | The relay is platform-owned, as 0026 D-18 |
| **compensate** *(task field)* | pushed on a stack when the task **succeeds**; on failure, run in reverse completion order on a disconnected context | A saga. Drawn as a rose, dashed, backwards edge. |

**Retries: infrastructure versus the user's (F-14, Appendix A #10, #12).** A worker restart, a heartbeat timeout or an API-server hiccup is not the step failing, so it must never spend the user's retries.

- **Infrastructure retries** are the activity's `RetryPolicy`: `MaximumAttempts: 0` (unlimited), `InitialInterval: 1s`, `BackoffCoefficient: 2`, `MaximumInterval: 1m`, `NonRetryableErrorTypes: [StepFailed, StepErrored, StepTransient, InvalidStep, Forbidden]`, bounded by `ScheduleToCloseTimeout` = the attempt's deadline + 10 min. A rolled interpreter costs nothing but time.
- **User retries** are counted by the workflow, which starts a new activity per user attempt (activity id suffix `@<userAttempt>`) and sleeps on a durable timer between attempts. The activity classifies each outcome:
  - `StepFailed`: the main container exited non-zero, was OOMKilled, or exceeded `activeDeadlineSeconds`;
  - `StepErrored`: the pod was deleted or evicted, or the image could not be pulled for 5 min;
  - `StepTransient`: a `StepErrored` with a Kubernetes-transient cause (eviction, node lost, API 429, 5xx or conflict).

| Argo `retryStrategy` | The workflow's retry loop |
|---|---|
| `limit` (int, or an expression resolved at start) | at most `limit + 1` user attempts; unset = 0 retries |
| `retryPolicy` unset | `OnFailure` (`Always` if `expression` were set, but `expression` is refused) |
| `OnFailure` | retry on `StepFailed` |
| `OnError` | retry on `StepErrored` |
| `OnTransientError` | retry on `StepTransient` |
| `Always` | retry on all three |
| `backoff.duration` | first delay (default unit seconds; unset = no delay) |
| `backoff.factor` (IntOrString) | multiplier per retry (unset = 1) |
| `backoff.cap` | ceiling on each delay |
| `backoff.maxDuration` | total budget from the first attempt's start: no new attempt starts after it, and the running attempt's deadline becomes `min(activeDeadlineSeconds, remaining budget)` (Argo's override, `workflow_types.go:2361-2364`) |
| `activeDeadlineSeconds` | the attempt's `StartToCloseTimeout` and the Job's `activeDeadlineSeconds` |
| `defaults.timeout` | the step's overall `ScheduleToCloseTimeout` across user attempts |

`TestRetryMappingMatchesArgoSemantics` pins every row: attempt counts for `limit` 0, 1 and 3; delays with and without `cap`; the `maxDuration` cut-off; each policy against each outcome class; the unset default; and an expression-valued `limit`.

### 7.4 The scheduler and determinism

```go
// platform/workflows/durable/interpreter.go — workflow type "adhar.interpreter", namespace <ns>.adhar
func Interpreter(ctx workflow.Context, in RunInput) (Result, error) {
    st, start, err := begin(ctx, in)             // fresh run: startActivity (§7.5) — fetch, hash, VALIDATE, provenance;
                                                  // continue-as-new: take snapshot, verdict and state from in.Carry
    if err != nil { return Result{}, err }
    prog := compileCEL(start.Snapshot)           // deterministic compile of programs the start activity already accepted
    registerHandlers(ctx, st, start)             // Update adhar.decide; Signals from the snapshot; Query adhar.state
    err = runDAG(ctx, start.Snapshot.Entrypoint, st, prog)
    runCompensations(workflow.NewDisconnectedContext(ctx), st, err)
    runOnExit(workflow.NewDisconnectedContext(ctx), start.Snapshot.OnExit, st)
    return st.result(), err
}
```

- **Validation is recorded, not replayed.** `Validate` runs inside the start activity, and its verdict is part of the activity result. A later release that tightens a rule changes what new runs accept, never the replay of open ones. CEL is compiled again in workflow code from a program already accepted; a change to the CEL library is a behavioural change behind `GetVersion`. `TestTighterRulesDoNotBreakRecordedRuns` replays a history recorded under rule set N against rule set N+1.
- **No map iteration.** Ready tasks go into a slice sorted by task name before they start (the designer's tie-break, `0026…md:1141`).
- **No wall clock, randomness or environment.** `workflow.Now`; ids derive from the workflow id and the node path.
- **Concurrency.** Task bodies run in `workflow.Go`; completions go through one `workflow.NewSelector`, then the ready set is re-scanned. A failure that makes dependants unsatisfiable cancels that subtree with `workflow.WithCancel` [S34].
- **Activity ids are node paths**, `<dag>/<task>[<itemIndex>]#<loop>@<userAttempt>`. The console maps history to graph nodes by activity id for live and closed runs alike (§8.7).
- **Determinism checks.** `workflowcheck` (`go.temporal.io/sdk/contrib/tools/workflowcheck`, its own module) in `make lint-workflows`, and `worker.NewWorkflowReplayer` (`worker/worker.go:289`@v1.52.0) for the replay corpus.

### 7.5 Start, snapshot and provenance

```go
type RunInput struct {
    Ref        DefinitionRef      // {Name}; NO definition body and no namespace (INV-T4)
    Request    *RequestRef        // {Name, UID} of the DurableRun; nil for schedule and parent starts
    Parameters map[string]string  // from the DurableRun, validated against spec.arguments
    Trigger    Trigger            // request | schedule | parent
    ScheduleID string             // schedule starts only
    Carry      *CarriedState      // continue-as-new only: snapshot, verdict, provenance, phases, outputs,
}                                 // compensation stack, pending approvals, seen request uids
```

Only the interpreter can start a workflow in `<ns>.adhar` (INV-T4), so `RunInput` is trusted as coming from the interpreter's own watcher, schedules or parents. The **start activity** (`adhar.start`) still re-derives everything it relies on, with the interpreter's credentials, and its result is recorded:

1. **Request.** For `Trigger: request`, read `DurableRun <ns>/<Request.Name>`; it must exist with uid `Request.UID`, its `spec.definition.name` must equal `Ref.Name`, and its `spec.actor` is the submitter. P5 admitted it, so the actor is the API server's `userInfo` at creation.
2. **Definition.** Read `DurableWorkflow <ns>/<Ref.Name>`. For a request start, its spec hash (SHA-256 of the canonical JSON of `spec`, the function the publish route stamps as `adhar.io/spec-hash`) must equal `DurableRun.spec.definition.specHash`; a mismatch → `DefinitionChanged` (the console says "the definition changed between opening the form and starting; reload"). Schedule and parent starts take the current object.
3. **References.** Resolve each `workflowRef` transitively (depth ≤ 5, total ≤ 256 KiB, the same namespace only).
4. **Validate** the snapshot and parameters with the same Go `Validate` as level C, and compile CEL. Any error → `InvalidDefinition`, non-retryable, with the diagnostics in the failure.
5. **Provenance:**

   | Trigger | Verified how | `AdharProvenance` | `AdharSubmitter` |
   |---|---|---|---|
   | request from a person | the `DurableRun` actor is a user (not `system:serviceaccount:*`) | `user` | the username |
   | request from a workload | the actor is a ServiceAccount | `serviceaccount` | `system:serviceaccount:<ns>:<sa>` |
   | schedule | `DescribeSchedule(ScheduleID)` with the interpreter's credential: the schedule exists, its action is `adhar.interpreter` with this `Ref`, and the id is declared in the current snapshot (§4.5). `TemporalScheduledById` is never trusted (F-11). | `schedule` | `schedule:<id>` |
   | parent | `DescribeWorkflowExecution` of the parent (from workflow info): type `adhar.interpreter`, same namespace, and the parent's own provenance from its memo | `parent` | the parent's submitter |

   Anything that fails verification → `ProvenanceUnverified`, non-retryable. There is no `unverified` provenance any more: every start is attested.
6. **Return** `{snapshot, verdict, provenance, submitter}`. History freezes it, and every later step reads only it.

**Continue-as-new carries the snapshot.** `CarriedState` includes the snapshot (≤ 256 KiB), the verdict and the provenance, so a new run never re-reads the definition: a promotion between iterations cannot fail a long-running flow with `DefinitionChanged`, and the run stays frozen. The carried input is ≤ 768 KiB, under the 2 MiB blob error and above the 512 KB warning (which logs only); §7.8 budgets it.

**Workflow id:** `<definition>-<hash8(DurableRun uid)>` for request starts; Temporal's own ids for schedules; `<parent wid>.<nodePath>` for children. `WorkflowIDReusePolicy: RejectDuplicate`, so the watcher seeing a `DurableRun` twice starts it once. The interpreter then writes `DurableRun.status` (`workflowId`, `runId`, `phase`).

### 7.6 Approvals, signals, actions and queries

- **Approvals (INV-T5).**
  1. A person creates a `DurableApproval` (console Approve button, `adhar workflow approve`). RBAC and P5 admit it.
  2. The interpreter's watcher sends `UpdateWorkflowExecution` `adhar.decide` with args `{approvalName, approvalUID}` and Update id = the uid.
  3. The **validator** (pure, no I/O) refuses when the node is not waiting or the uid was already seen. A rejected Update writes nothing to history [S27].
  4. The **handler** reads the object in a recorded activity (`adhar.read-approval`: exists, same uid, same run and node), then checks against the **frozen snapshot**:
     - the actor's groups (with the `oidc:` prefix and Keycloak's `/` full path normalised) intersect the node's `approvers`;
     - approver ≠ submitter when `forbidSelfApproval` is set (a `schedule:` or `serviceaccount` submitter never equals a person);
     - the decision is `approve` or `reject`.

     Only then does it record the decision. Either way the watcher writes `DurableApproval.status` (`Accepted` or `Refused` with the reason).
  5. Adding someone to a definition's `approvers` after a run started does not let them approve that run, because the snapshot is frozen (Appendix A #30). The console's pre-check reads `approvers` from the run (the `adhar.state` query, or the snapshot in history), not from the current object.
- **Signals** declared in `spec.signals[]` arrive as `DurableRunAction` `signal`. The interpreter validates the payload against the declared schema and calls `SignalWorkflowExecution` with `request_id` = the object's uid, so a retry is deduplicated. Signals carry no authority: a signal cannot complete an approval.
- **Cancel, terminate, reset** arrive as `DurableRunAction`. The interpreter applies them to `<ns>.adhar` (`scope: canvas`) or `<ns>` (`scope: code`) with its own client, using the object's uid as the request id.
- **Code-first runs.** A `DurableRun` with `spec.workflow` starts the declared type in `<ns>` (id `<type>-<hash8(uid)>`, search attribute `AdharSubmitter`); its `input` must fit the schema the `DurableWorker` declares (`$ref: "#/schemas/<name>"` resolved), or it is `Refused`/`InvalidRequest` before anything starts. A `DurableApproval` against a code-first run (`run.scope: code`) becomes the Update named in the worker's catalogue `updates[]`, with `{actor, decision, comment}` as its argument (built in T4, `platform/workflows/durable/codefirst.go`):
  1. The run's **type and task queue come from the server** (`DescribeWorkflowExecution` with the interpreter's `<ns>` client), never from the request; the run must be `Running` (else `RunNotRunning`, or `NotFound`), and a `DurableWorker` in `<ns>` must declare that type on that queue (else `NotDeclared`).
  2. `spec.node` names the Update; it must be in that type's `updates[]` (else `NotDeclared`, and nothing is sent). The argument is checked against the update's declared `schema` (else `InvalidRequest`).
  3. `actor` is the object's `spec.actor` — admitted by P5 as `request.userInfo`, immutable — and nothing else. The Update id is the object's uid and the run id is pinned to the described run, so a redelivery is answered by the server from the first outcome (proven live: two deliveries, one `WorkflowExecutionUpdateAccepted`).
  4. **Who may decide is the workflow's validator.** A validator refusal leaves no history: status `Refused`/`RejectedByWorkflow` with the validator's message. An Update the workflow accepted and whose handler then failed is `Refused`/`UpdateFailed` (told apart by the `UpdateAccepted` event in history). Success is `Accepted`/`Recorded`, with the Update's answer in `message`. Outages (`Unavailable`, deadlines, a catalogue read failing) leave the object `Pending` for the next resync.

  A `DurableRunAction` `signal` on a code-first run must name a signal the type declares (`NotDeclared`), with a payload fitting its schema (`InvalidRequest`); it is sent as `SignalWorkflowExecution` with `request_id` = the object's uid and `identity` = `adhar-interpreter/<ns>: <action> by <actor> (DurableRunAction <name>)[: reason]`, so the run's history names the person. `cancel` (both scopes) is `RequestCancelWorkflowExecution` with the uid as `request_id` and the same text as its `reason`.
- **Queries.** `adhar.state` (pending approvals with their frozen approvers, waiting signals, the compensation stack), run as the user through the BFF, on demand only. The live graph does **not** use a polled Query (§8.7).

### 7.7 Validation

| Level | Where | What |
|---|---|---|
| **A** (client) | console `model/temporal/validate.ts` (pure) | <ul><li>The 0026 graph and platform rules, tagged by engine: cycles, unreachable tasks, dangling `{{tasks.x}}`, resources required, registry allow-list, secrets in parameters, `PARAM_<NAME>` never spliced into `source`.</li><li>Every activity has a timeout; bounded retry policies.</li><li>Signal names unique; approvers non-empty in prod.</li><li>The §7.8 caps, including the estimated event count; the "Argo only" and refused fields.</li></ul> |
| **B** (admission) | `kube.apply(dryRun)` as the user | RBAC, the CRD structure and Kyverno P1–P3 |
| **C** (semantic) | `adhar-interpreter-lint` (adhar-system, platform image, `POST /lint`) and `adhar workflow lint --engine temporal -f FILE` | **The same Go `Validate`** the start activity runs, with CEL compiled for real. The lint Deployment has no service-account token, no Temporal credential and no tenant data. app-ci runs the CLI form on `deploy/**/workflows`. |

**Parity.** `platform/workflows/durable/testdata/validate-v1.json` holds shared vectors read by the Go tests and `validate_test.ts` (the batch naming-v1 precedent, `cmd/batch/testdata/naming-v1-vectors.json`).

### 7.8 Keeping history bounded (INV-T8)

Temporal's limits [S22][S23]:

| Limit | Warning | Hard |
|---|---|---|
| History | 10,240 events / 10 MB | 51,200 events / 50 MB (the execution is terminated) |
| Payload | 512 KB | 2 MB |
| gRPC message | — | 4 MB |
| Pending activities, children, signals, cancels | — | 2,000 each |
| Updates | — | 10 in flight, 2,000 per history (`history.maxInFlightUpdates`, `history.maxTotalUpdates`, `common/dynamicconfig/constants.go:2551-2565`) |

**Enforced caps:**

| Cap | Value | Why |
|---|---|---|
| tasks per DAG | 200 | `MAX_DAG_TASKS` (`validate.ts:49`) |
| nesting depth (subflow, workflowRef) | 5 | snapshot size and stack |
| in-workflow fan-out per task | 100 items; beyond that, child chunks of ≤ 100 | per-execution activity count |
| **total in-workflow activities per execution** | **2,000** (Σ over tasks of items, with chunked fan-outs counted as their child count) | the pending limit; it makes the event estimate below true |
| `maxParallel` | default 10, max 100 | protects the worker and the API server |
| step output | 3 KiB result + declared parameters within 4,096 bytes; HTTP outputs per the allow-list | the termination message |
| snapshot | 256 KiB | carried through continue-as-new |
| carried state | 512 KiB | snapshot + carry ≤ 768 KiB, under the 2 MB error |
| interpreter event budget | 8,000 per execution segment | continue-as-new before the warning |

- **Event estimate (validated in A and C; measured in T1, V-7).** About 3 events per activity and 2 per user-retry timer, plus about 3 per workflow task, shared by every completion it batches; heartbeats add none. At the 2,000-activity cap the estimate is about 6,000–8,000 events with retries, so `Validate` refuses a definition whose worst-case estimate (every retry spent) exceeds 8,000 for one segment, and says "split this into a sub-flow with `isolate: true`". Loops and recurring flows end each iteration with continue-as-new.
- **Continue-as-new** happens on `workflow.GetInfo(ctx).GetContinueAsNewSuggested()` (`internal/workflow.go:1674`@v1.52.0) or the event budget, **only at a quiescent point**: no activity in flight, no child running, and `workflow.AllHandlersFinished`. It carries what §7.5 lists.
- **Updates.** Only the interpreter sends Updates, one per `DurableApproval`, and the Project quota caps those (§6.6), so the 2,000-Update limit is reached only by a run with thousands of approvals; the interpreter continues-as-new at `history.maxTotalUpdates.suggestContinueAsNewThreshold` (0.9).
- **"Upgrade on Continue-as-New"** is in Public Preview [S25]; nothing depends on it.

### 7.9 Versioning (INV-T10)

| Axis | Rule |
|---|---|
| **Definition contract** (`spec.contract`) | Additive. The interpreter supports N and N−1 for one platform release. An unknown contract is refused **at start**, never mid-run. The console's level A refuses N+1. |
| **Validation rules** | Recorded at start (§7.4); a new rule affects only new runs. |
| **Interpreter code** | Every behavioural change goes behind `workflow.GetVersion(ctx, "<change-id>", workflow.DefaultVersion, N)` (`workflow/workflow.go:643`) [S24]. CI replays `platform/workflows/durable/testdata/histories/v<release>/*.json`, recorded from each phase's acceptance runs, through `worker.NewWorkflowReplayer`. The guard is mutation-tested: remove a `GetVersion` branch and replay fails. An old branch is removed only after a `TemporalChangeVersion` visibility query shows no open executions. |
| **Breaking rewrite** | Pinned Worker Versioning (GA 2026-03-30 [S25]; minimum server 1.29.1, UI 2.38.0, Go 1.35.0 [S26]). Not the default, because every namespace would keep one extra interpreter pod per version still draining. |

The workflow type name is `adhar.interpreter` and does not carry the contract number.

### 7.10 Composability across engines

| From → to | Mechanism | Phase |
|---|---|---|
| canvas → code-first workflow | `adhar.step.codeworkflow` (§7.3), into `<ns>` | T1 |
| canvas → another canvas definition | `workflowRef`, a child `adhar.interpreter` | T1 |
| canvas → Argo WorkflowTemplate | `adhar.step.argo` (§7.11) | T5 |
| canvas → BatchJob | `batch-job` node | T1 |
| Argo → canvas definition | catalogue ClusterWorkflowTemplate `adhar-steps/durable-run`: `adhar workflow submit --engine temporal --from durable/NAME --wait` creates a `DurableRun` as the Argo run's executor (`adhar-workflow` SA, which needs `create durableruns` in that namespace) and waits on its status. Provenance `serviceaccount`. | T5 |
| code-first (Java) → canvas definition | kit `AdharDurableWorkflows.start(name, params)`: reads the object and creates a `DurableRun` with the pod's ServiceAccount (the team's own Role grants `create durableruns`), filling `spec.actor` from `SelfSubjectReview`. Provenance `serviceaccount`. | T5 |
| canvas → code-first *activity* | not in T1–T5 (§1.2); Nexus in T6 | T6 |
| cross-project | Temporal Nexus, after a tenancy review | T6 |

### 7.11 Step execution details

**Job activity** (`adhar.step.job`: container, script, k6, HTTP, http-check, resource):

| Aspect | Rule |
|---|---|
| Name | `d-<hash10(wid, nodePath, userAttempt)>`, **without** the Temporal attempt number, so every infrastructure retry of one user attempt resolves to the same Job |
| Create-or-get | Before creating, look the Job up by name and by the labels `adhar.io/durable-run`, `adhar.io/durable-node` and `adhar.io/durable-attempt`. If it exists and its annotations carry the same workflow id, run id and node, **adopt** it (watch it); if they differ, fail `StepErrored` ("a Job with this name belongs to another run"). An `AlreadyExists` on create is the same lookup. So a crash anywhere, before or after the first heartbeat, never runs one user attempt twice. |
| Labels | the three above, `app.kubernetes.io/managed-by: adhar-interpreter`, `adhar.io/application` when app-homed; the full workflow and run ids in annotations |
| Spec | <ul><li>`backoffLimit: 0`</li><li>`activeDeadlineSeconds` = the attempt deadline</li><li>`ttlSecondsAfterFinished: 3600` (logs then come from Loki)</li><li>`enableServiceLinks: false`</li><li>`serviceAccountName`: `adhar-durable-step`, or `adhar-durable-resource` for resource steps; a definition cannot choose</li><li>`automountServiceAccountToken: false`, except for resource steps</li><li>`runAsNonRoot`, seccomp `RuntimeDefault`, all capabilities dropped</li><li>resources **required**, with no defaults</li><li>env and `secretKeyRef` from the definition, which holds only names (INV-T13)</li><li>optional `schedulerName: volcano` + queue annotation when Volcano runs (0026 §10)</li></ul> |
| Wrapper | When the step declares outputs, an initContainer from the platform image copies the static `adhar-step-wrap` binary into an `emptyDir`, and the step's container runs `/adhar/wrap -- <command> <args>`. The wrapper tees stdout and keeps its last 3 KiB as `result`, reads each `valueFrom.path` after the child exits, writes `{"result":…, "parameters":{…}, "truncated":[…]}` to `/dev/termination-log` (`terminationMessagePolicy: File`, 4,096 bytes), and exits with the child's code. |
| Waiting | One label-scoped informer per interpreter process. Heartbeat every 15 s, `HeartbeatTimeout: 60s`. |
| Outcome | `Complete` → outputs from the termination message. Otherwise the classes of §7.3. |
| Cancel | `WaitForCancellation: true`. On cancellation the activity deletes the Job (`propagationPolicy: Background`, bounded at 30 s) and returns `CanceledError`, so compensation sees a settled step. |

**HTTP steps** (`adhar workflow step http`) run inside the Job, so the request leaves from the tenant namespace's network position. Their outputs pass an allow-list declared in `http.outputs`: `statusCode` always; `headers` only those named; `body` only when declared, optionally reduced by `jsonPath` expressions to named parameters; all within the termination message. A secret that the remote API itself returns in a declared output does reach history (INV-T13 cannot see it); the inspector warns when a declared output path looks like a credential (`token`, `secret`, `password`, `authorization`).

**Argo delegation** (`adhar.step.argo`, T5):
- It submits `Workflow{workflowTemplateRef, arguments}` in the step's namespace (so 0026 INV-2 holds), labelled `adhar.io/launched-by-durable`, and strips the top-level `retryStrategy` (V-16 checks whether a referenced template honours the override).
- It waits on the informer and returns `status.outputs.parameters`.
- On cancel it sets **`spec.shutdown: Stop`, never Terminate** (0026 INV-8). Game days are reachable only this way.

### 7.12 Code layout (adhar repo)

```
platform/workflows/durable/
├── spec.go            DurableWorkflowSpec types (contract 1), canonical JSON + spec hash
├── requests.go        DurableRun / DurableApproval / DurableRunAction types and status
├── validate.go        Validate (pure) + CEL compile + event estimate; shared vectors testdata/validate-v1.json
├── interpreter.go     the workflow function, handlers, query
├── scheduler.go       ready set (sorted), fan-out semaphore, subtree cancel, continue-as-new
├── retry.go           Argo retryStrategy → the workflow's retry loop + infra RetryPolicy (§7.3)
├── start.go           start activity: request, definition, refs, Validate, provenance
├── watcher.go         informers on the request kinds → Temporal calls with the interpreter's client → status
├── schedules.go       reconcile declared schedules ↔ Temporal Schedules (worker side, not workflow code)
├── metrics.go         adhar_durable_* metrics
└── testdata/          validate-v1.json, histories/v<release>/*.json
platform/workflows/steps/  job.go (create-or-get, re-attach), wrap/ (adhar-step-wrap, static), http.go, resource.go,
                           waithealthy.go (from cmd/workflow/wait.go), k6.go, batch.go (from cmd/batch/step.go),
                           codeworkflow.go, argo.go
cmd/workflow/interpreter.go   `adhar workflow interpreter --namespace NS` (hidden; the worker process)
cmd/workflow/step.go          `adhar workflow step http|resource|wrap` (hidden; run inside step Jobs)
cmd/workflow/lint_server.go   `adhar workflow interpreter lint-server` (hidden; the level-C endpoint)
```

New Go dependencies, pinned by D-38 when T1-1 starts: `go.temporal.io/sdk` (v1.52.0 from 2026-12-08, otherwise v1.51.0; v1.52.0 declares `go 1.26.0` and grpc 1.83.2, against `adhar/go.mod`'s `go 1.26.5` and grpc 1.82.1 indirect, so T1-1 checks `go build ./... && make test`), `go.temporal.io/sdk/contrib/opentelemetry` v0.9.0 (its own module; requires SDK ≥ v1.51.0), and `github.com/google/cel-go`.

---

## 8. The console (adhar-console)

### 8.1 Information architecture: one module, two engines

- **Sections stay as built:** Overview · Catalog · Designer · Runs · Schedules · Triggers · History · Engine. Every list gains an **Engine** facet (`Argo` | `Temporal` | both). There is no second tree.
- **Capability gate.** `area.tsx:60` changes from `!caps.caps.installed` to "neither engine installed". Each engine keeps its own empty state ("Temporal is not enabled on this cluster", plus "Enable it in Marketplace" for platform staff).
- **Deep links** keep one scheme with an engine prefix. A bare `<ns>/<name>` stays Argo; `parseRunRef` (`views/common.tsx`) learns the prefix.

  | Page | Link |
  |---|---|
  | Run | `?section=workflow-runs&run=temporal:<k8s-ns>/<canvas\|code>/<urlenc wid>/<runId>[&tab=graph\|history\|timeline\|io\|queries\|logs\|yaml]` |
  | Designer | `?section=workflow-designer&engine=temporal&template=durable/<ns>/<name>` |
  | Catalog | `?section=workflow-catalog&engine=temporal&q=…` |

  URLs carry the **Kubernetes** namespace, never a Temporal one.
- **Command palette (⌘K)** adds "New durable workflow…" and "Approvals waiting for me" (both engines).

### 8.2 Capabilities

```ts
// data/api.ts Capabilities — additive; a missing field reads as "no"
temporal?: {
  installed: boolean            // descriptor ConfigMap present AND TEMPORAL_HTTP_URL configured
  version?: string              // from the descriptor (GetClusterInfo is cluster-scoped)
  reachable: boolean            // GetSystemInfo with the user's exchanged token (always authorised, F-3)
  identity: 'user' | 'none'     // never 'service' (INV-T1)
  interpreter: boolean          // the namespace's TemporalNamespace status.interpreter.deployed
  namespaces: string[]          // Kubernetes namespaces the CALLER can view (never ListNamespaces)
  archival: boolean             // archived reads available (D-24)
}
```

### 8.3 Code layout additions

```
modules/platform/src/workflows/
├── model/engine.ts               EngineAdapter interface + registry (detect by apiVersion/kind)
├── model/argo/                   today's project.ts/ops.ts/validate.ts wrapped as the Argo adapter (no behaviour change)
├── model/temporal/               project.ts, ops.ts, validate.ts, starters.ts, kinds.ts, cel.ts
├── model/corpus/temporal/        hand-written documents + every Temporal starter (round trip, INV-T9)
├── data/temporal.ts              reads: runs, history (SSE), query, describe task queue, schedules (read-only)
├── data/requests.ts              writes: DurableRun / DurableApproval / DurableRunAction through the gateway
├── data/history.ts               history events → timeline rows and → graph node states (live and closed)
├── views/history-tab.tsx, views/queries-tab.tsx, views/signal-dialog.tsx, views/reset-dialog.tsx, views/convert-dialog.tsx
└── canvas/align.ts, canvas/animate.ts, canvas/selection.ts, canvas/lod.ts     (§9, both engines)
apps/console/app/server/workflows/
├── temporal.ts (+_test)          HTTP client: token exchange per user (no fallback), CA, read-only method allow-list, query builder
├── temporal-authz.ts (+_test)    route → SSAR + scope → tns (one table)
├── temporal-history.ts (+_test)  ONE upstream wait_new_event long-poll per run, fanned out to authorised viewers, 2 Hz
├── bearer.ts (+_test)            CLI bearer verification with the audience allow-list (D-11)
└── handler.ts                    + /api/workflows/temporal/* dispatch (GET only, plus POST /lint)
```

### 8.4 The designer: one canvas, two engines

The YAML Document stays the state, the canvas stays a projection, and undo stays snapshot-based (`model/session.ts`). The projection, ops, palette, validators, test run, starters and empty document come from an **`EngineAdapter`** chosen by the document's `apiVersion`/`kind`:

```ts
export interface EngineAdapter {
  id: 'argo' | 'temporal'
  detect(doc: WfDoc): boolean
  project(doc: WfDoc, opts: ProjectOptions): DesignerGraph
  applyOp(doc: WfDoc, op: Op, opts: ApplyOptions): OpResult
  palette(caps: Capabilities, catalogue: CatalogueStep[]): PaletteEntry[]
  validateLocal(doc: WfDoc, g: DesignerGraph): Diagnostic[]                         // level A
  remote: { admission: true; lint(body: string): Promise<LintResult> }              // levels B, C
  testRun: { blocker(state: DesignerState): string | null; start(...): Promise<RunRef> }
  starters(caps: Capabilities): Starter[]
  empty(name: string, ns: string): string
}
```

| File today | Change |
|---|---|
| `model/session.ts:4-6, 44-51, 66-69` | takes `adapter` in `SessionOptions` instead of importing `project`/`applyOp` |
| `model/kinds.ts:16-35, 290` | `NodeKind = ArgoKind \| TemporalKind`; `PaletteSection` gains `'Durable'`. `canvas/kind-look.ts` gains hues: signal fuchsia, compensation rose (dashed), code workflow lime, timer slate. |
| `model/project.ts:26` `EdgeCondition` | Temporal edges map to `Succeeded \| Failed \| Expression \| Compensate \| Timeout` |
| `canvas/designer-state.ts:85-96, 128-143, 252-373, 417-424` | `EMPTY_WORKFLOW`, `designerPalette`, the `FAN_OUT_ID` drop and `testRunBlocker` go through the adapter |
| `views/designer.tsx:126-138` (Gallery) | **An engine choice on "New"**, with one line of "choose Temporal when…" guidance (§4.2). The engine is fixed for a document. |
| `views/designer.tsx:451-462` (Convert to DAG) | **Convert to Temporal / Convert to Argo**: a diff preview listing refused fields (block) and stated differences (warn); one undo step |
| `views/designer.tsx:68-84` | loads a `DurableWorkflow` by `template=durable/<ns>/<name>` |
| `apps/console/app/server/workflows/drafts.ts` | the draft key includes the engine |
| `canvas/inspector.tsx`, `field-ops.ts` | Temporal fields: activity timeouts (required), retry, compensation target, signal schema, approval approvers, timeout and self-approval, code workflow type picker, HTTP output allow-list |
| `model/corpus/` + `roundtrip_test.ts` | the Temporal corpus with the same three properties |

### 8.5 Validation pipeline, both engines

| Level | When | Fixes 0026 gap |
|---|---|---|
| A | every edit | — |
| B (admission dry-run as the user) | **2 s after idle**, aborted and re-keyed by text (`designer.tsx:316`), and before publish or test run | `designer.tsx:321-342,428` |
| C (Argo: argo-server lint; Temporal: interpreter lint) | **5 s after idle**, before publish or test run, and on "Validate" | same |

### 8.6 The Temporal palette

| Section | Node | Interpreter behaviour |
|---|---|---|
| Run something | HTTP call | a step Job in the namespace, idempotency key, output allow-list |
| | Container job | Job as `adhar-durable-step` |
| | Kubernetes resource | Job as `adhar-durable-resource` (the team grants it) |
| | Platform step | http-check, wait-healthy, k6 |
| | Batch job | 0025 `BatchJob` run (hidden unless `capabilities.batch`) |
| Durable | Approval | `DurableApproval` → Update, with a timeout (reject on timeout) |
| | Wait for signal | a declared signal with an optional timeout |
| | Durable timer | minutes to months |
| | Child workflow | another `DurableWorkflow` |
| | Code workflow | from `DurableWorker` catalogues in the namespace |
| | Compensation | sets `compensate` on the selected task |
| Flow control | Branch (`when`) · For each · Sub-flow · End/Fail | — |
| Argo (when installed) | WorkflowTemplate · Game day | delegated (T5) |

No Script node for new Temporal documents; existing `script` templates survive Convert and round trip.

### 8.7 Run detail

| Tab | Argo | Temporal |
|---|---|---|
| **Graph** | unchanged | Interpreter runs: the same `WorkflowCanvas` in run mode, fed **from history** for live and closed runs alike, mapped by activity id (§7.4). The BFF keeps **one** upstream `wait_new_event=true` long-poll per run, whichever viewer opened it, and fans events out at ≤ 2 Hz to every subscriber who passed the SSAR and a `DescribeWorkflowExecution` with their own exchanged token (re-checked every 60 s). Only node `data` changes, through the existing object cache (`workflow-canvas.tsx:279-311`). `RunNodeKind` (`data/nodes.ts:372-408`) is widened. Code-first runs open on History. |
| **History** | — | The event history as a virtualised list, grouped by command, coloured with the status hues, from the same shared stream. Each event shows its principal (F-6); interpreter-made events show the request's actor beside it. Payloads are shown only when they decode as JSON; no codec server in T1. |
| **Timeline** | unchanged (`run-view.tsx:309-330`) | rows from history: activity scheduled→closed, timers, children, user attempts stacked |
| **Queries** | — | `adhar.state`, and the declared queries of code-first types, run as the user on demand |
| **Inputs & outputs**, **YAML** | unchanged | parameters, snapshot, results; the `DurableRun` object; `DescribeWorkflowExecution` JSON |
| **Logs** | unchanged | Step Jobs: live pod logs through the gateway, then Loki `{namespace="<ns>", pod=~"d-<hash>.*"}`. Interpreter logs filtered by `workflow_id`, platform staff only (they run in adhar-system). The namespace is pinned server-side after the SSAR (INV-T12). |

**Header actions** — each creates a request object through the gateway as the user, then follows its status:

| Action | Request | Behaviour |
|---|---|---|
| **Cancel** | `DurableRunAction cancel` | Graceful: compensation and `onExit` run |
| **Terminate** | `DurableRunAction terminate` | Under "More", typed confirmation, "no cleanup, no compensation". In prod, P5 limits it (§5.10); the console also requires `workflowsAdmin`. Never offered on runs that delegated a game day. |
| **Reset** | `DurableRunAction reset` | Under "More": first workflow task, last completed workflow task, or an event chosen in History; `excludeSignals`. Same gating as Terminate. |
| **Signal…** | `DurableRunAction signal` | A form generated from the declared schema |
| **Retry** | `DurableRun` | "Start again with the same input" (a new run) or a Reset to the last failed workflow task |
| **Approve / Reject** | `DurableApproval` | the existing `views/approval-card.tsx`, with "Refused: <reason>" from the status |
| **Open in Temporal UI** | — | platform staff only |

### 8.8 Schedules, catalogue and approvals

- **Schedules.** One table holds CronWorkflows and Temporal Schedules, with an engine column. `cron.ts` gains a `ScheduleSpec` describer and a "next N" preview. Temporal schedules are **read-only** in the console: they come from the definition (Git in test and prod, a draft in dev), because only the interpreter writes `<ns>.adhar`. "Trigger now" creates a `DurableRun`.
- **Catalogue** (`views/catalog.tsx`, with an engine badge): `DurableWorkflow` objects (gateway, as the user), code-first types (`DurableWorker.status.catalog`), platform steps (the existing reader). Sparklines come from `ListWorkflowExecutions` with a server-built query `AdharDefinition='<name>'` in `<ns>.adhar`, as the user.
- **Approvals waiting for me.** Per visible namespace, one visibility query `ExecutionStatus='Running' AND AdharAwaiting IS NOT NULL` in `<ns>.adhar`, as the user, every 30 s on that page only; no worker round trip. Push notifications come in T5 (§11.6).

### 8.9 BFF routes (`/api/workflows/temporal/*`, reads only)

Every route follows `handler.ts:307-342`: path validated → signed in (session, or a CLI bearer per D-11) → **one SSAR as the user** → derive `tns` from `:ns` and `:scope` → token exchange → the Temporal call → `{error, detail}` with 400/401/403/404/409/502/503. A Temporal `PermissionDenied` becomes 403 "Your account has no access to this project's Temporal namespace"; it is never retried with another identity.

| Method & path | SSAR (as the user, in `:ns`) | Upstream (`/api/v1` prefix [S37]) |
|---|---|---|
| `GET /capabilities` | signed in | descriptor; `GetSystemInfo` |
| `GET /:ns/:scope/runs?status&type&definition&submitter&since&pageToken` | `list durableruns` | `GET /namespaces/{tns}/workflows?query=<built>` (pageSize ≤ 100) |
| `GET /:ns/:scope/runs/count?…` | same | `GET …/workflow-count` |
| `GET /:ns/:scope/runs/:wid/:rid` | `get durableruns` | `GET …/workflows/{wid}?execution.runId=` |
| `GET /:ns/:scope/runs/:wid/:rid/history?follow` | same | `GET …/workflows/{wid}/history` (`wait_new_event`, `next_page_token`, `skip_archival` per archival) → SSE |
| `GET /:ns/:scope/runs/:wid/:rid/query/:name` | same | `POST …/workflows/{wid}/query/{name}` (allow-listed names; read access, `metadata.go`) |
| `GET /:ns/schedules[/:id]` | `list durableworkflows` | schedules API (read) |
| `GET /:ns/:scope/task-queues/:name` | `get durableruns` | `GET …/task-queues/{name}` (the replacement for deprecated `report_pollers` is V-18) |
| `POST /lint` | `create durableworkflows` in the body's namespace | `adhar-interpreter-lint` |
| `GET /engine` | `workflowsAdmin` or platform roles | fixed PromQL (§11.5) |

**Never exposed:** any mutating Temporal API, `ListNamespaces`, `GetClusterInfo`, `GetSearchAttributes`, any operator API, and a client-supplied visibility query string. Writes go through `/api/k8s/*` (the existing gateway, as the user). The query route is the one upstream `POST`, and it is in the read allow-list because Temporal classifies `QueryWorkflow` as read.

### 8.10 CLI parity (`adhar workflow`, adhar repo)

`--engine argo|temporal` (default: inferred from the reference, else `argo`). **Writes** create request objects with the user's kube client (the path the CLI already uses for Kubernetes), filling `spec.actor` from `SelfSubjectReview`. **Reads** go to the BFF with `Authorization: Bearer $(adhar auth token)`.

```
adhar workflow (wf)
  list      [--engine temporal] [-n NS|-A] [--definition D] [--status S] [--mine] [--code]
  get       temporal:NS/SCOPE/WID[/RID] [-o tree|yaml|json]
  watch     temporal:NS/SCOPE/WID                       # live tree from history; exits with the run's status
  history   temporal:NS/SCOPE/WID [--follow] [-o json]  # NEW (Temporal only)
  submit    --engine temporal --from durable/NAME [-p k=v]… [--wait|--watch] [-n NS]     # creates a DurableRun
  submit    --engine temporal --type TYPE --task-queue Q [-d @input.json] [-n NS]         # a code-first run
  approve | reject  temporal:NS/canvas/WID --node NODE [--comment C]                     # creates a DurableApproval
  signal    temporal:NS/SCOPE/WID NAME [-d @payload.json]                                # NEW (DurableRunAction)
  query     temporal:NS/SCOPE/WID NAME                                                   # NEW
  cancel    temporal:NS/SCOPE/WID                                                        # Argo alias: stop
  terminate temporal:NS/SCOPE/WID --yes
  reset     temporal:NS/SCOPE/WID --to first|last-completed|EVENT_ID [--exclude-signals]  # NEW
  resubmit  temporal:NS/canvas/WID [-p k=v]…
  requests  list [-n NS] [--pending]                                                     # NEW: the request objects and their status
  durable   list | get NAME | lint -f FILE | publish -f FILE --home app:ORG/REPO|project:NAME [--commit] | convert -f FILE --to argo|temporal
  schedule  list [--engine …] | get ID | trigger ID                                      # Temporal schedules are read-only
  worker    list [-n NS]                                                                 # DurableWorkers + task-queue stats
  lint      -f FILE                                                                      # engine detected from the kind
  interpreter [--namespace NS] | lint-server                                             # hidden
  step      http | resource | wrap                                                       # hidden; run inside step Jobs
```

`TestEveryConsoleRunActionHasACLIVerb` and `TestEveryConsoleBFFRouteHasACLIVerb` (`cmd/workflow/workflow_test.go`) are extended to the Temporal routes and actions.

---

## 9. Builder experience upgrade (both engines; adhar-console)

**Library decisions (D-27).**
- `@xyflow/react` 12.12.0 → **12.12.1** (2026-11-02, patch-only: a pane click cancels a pending click-connection, the ResizeObserver is disconnected on unmount, `getIntersectingNodes` respects `nodeOrigin`) [S39], in all four consumers (`modules/platform`, `packages/builder`, `modules/design`, `modules/develop`) in one dependency PR.
- **13.x as its own later PR** (T6-6). Breaking changes that touch this code [S39]:

  | Change | Where it bites |
  |---|---|
  | `onNodesChange` takes a `NodeChangeset` | `designer-canvas.tsx:200-208`, `workflow-canvas.tsx:345-348` |
  | `fitViewOptions.padding` numbers are pixels | `padding: 0.2` at `designer-canvas.tsx:194,262` and `workflow-canvas.tsx:350` |
  | system colour mode by default | pass `colorMode` from the theme |
  | styles live in `@layer xyflow` | re-check `components/flow-css.ts` and the `!` overrides (`workflow-canvas.tsx:140,169`) |
  | `nodeClickDistance`/`paneClickDistance` → `paneDragThreshold` | — |

- **elkjs** only behind the opt-in "Tidy (ELK layered)" action, lazily loaded in its Web Worker build with seeded options; version by D-38 at T3-B6's start (0.12.1 today; 0.12.2 eligible from 2026-12-09; 0.13.0 is not the `latest` tag) [S40]. dagre is not adopted [S41].
- The in-house deterministic `layout.ts` stays the default.

| # | Upgrade | How | Test / budget |
|---|---|---|---|
| 1 | **Drag smoothness** (`designer-canvas.tsx:174-215`) | Dragged nodes go into a `Map`, and only they are patched, by index; the array is reused when ids are unchanged. `nodeDragThreshold={3}`. Snap once (drop the second `Math.round`, 210-215). | 60 fps dragging 10 selected nodes in a 300-node graph |
| 2 | **Drop preview, insert onto an edge, proximity connect** (`designer-canvas.tsx:226-236`; reducer in `designer-state.ts`) | `onDragOver` → `screenToFlowPosition` → a ghost card in a `ViewportPortal`. Hovering an edge highlights it; dropping inserts between source and target as **one** undo step. Within 40 px of a handle, the edge is proposed. | `designer-state_test.ts` |
| 3 | **Alignment guides and snapping** (new `canvas/align.ts`) | Compare left, centre and right x and top, middle and bottom y with visible neighbours within 6 px, using sorted arrays and binary search; snap to `COL_GAP`/`ROW_GAP`. | `align_test.ts`; < 1 ms per frame at 500 nodes |
| 4 | **Animated auto-layout, undo and YAML moves** (new `canvas/animate.ts`; the `designer-state.ts` layout action, 338-341) | rAF interpolation, 250 ms ease-out, through the same transient-position map as drag, so edges follow. Off under `prefers-reduced-motion`. | final positions equal the layout's; no motion under reduced motion |
| 5 | **Tidy (ELK)** (`model/layout.ts` + a lazy chunk) | as decided above | `chunks_test.ts`: elkjs only in the tidy chunk |
| 6 | **Animated live edges** (`workflow-canvas.tsx:189-240`) | One travelling dot per active edge (`<animateMotion>`); `transition: stroke 300ms`; paused while `document.hidden`. Temporal runs are driven by the shared history stream. | no layout recomputation on a status change (`shapeKey`, 255-257) |
| 7 | **Minimap** (`designer-canvas.tsx:269`, `workflow-canvas.tsx:357`) | theme-token `maskColor`, `ariaLabel`, a toggle, hidden below 8 nodes, running nodes in their status hue | — |
| 8 | **Multi-select and grouping** (`designer-state.ts:44` → `selection: string[]` + `primary`; new `canvas/selection.ts`; `ops.ts`) | Box select, ⌘/Ctrl multi-select, `selectionMode` Partial. One-undo `removeNodes`; copy and paste of N nodes **keeping the edges between them** (today `pasteSteps` drops `depends`, 234-236); duplicate; align and distribute. **Group into a sub-flow.** A `NodeToolbar` on the selection. | `ops_test.ts` with inverse; corpus round trip |
| 9 | **Undo coalescing** (`model/session.ts:23,58-63`, `designer-state.ts:322-327`) | Nudges within 600 ms become one step. Undo restores the selection and pans to the change. | `session_test.ts` |
| 10 | **Keyboard** (`canvas/keys.ts:40-150`) | ⌘A, ⌘D, Tab/⇧Tab (topological order), ⌥+arrows, `c` (keyboard-only edges), `g` (group), `+`/`-`/`0`, `?`, Space-drag. `edgesFocusable` (fixes `designer-canvas.tsx:249`). | `keys_test.ts`; a 3-node flow keyboard-only on both engines |
| 11 | **Inline validation** (canvas half `designer-canvas.tsx:84-118`; page half `designer.tsx:316-342`, `flow-model.ts`) | A per-card diagnostics popover with quick fixes; edge diagnostics; `isValidConnection` refuses self and cycle connections while dragging; clicking a diagnostic pans to the node and pulses it; idle B/C (§8.5). | `validate_test.ts`, `designer-state_test.ts` |
| 12 | **Connections** (`designer-canvas.tsx:217-224`) | `connectionLineType` smoothstep, `connectionRadius` 30, `connectOnClick`, `onReconnect` as one-undo disconnect + connect | reducer tests |
| 13 | **Canvas space** (`views/designer.tsx:464-481`) | `calc(100dvh - header)` instead of `h-[560px]`; resizable palette and inspector; full-screen toggle; sheets on narrow screens | visual checks at 1280 and 1920 |
| 14 | **Level of detail** (new `canvas/lod.ts`; cards in both canvases) | Below zoom 0.5: compact cards, no edge labels. `onlyRenderVisibleElements` above 150. | budgets below |
| 15 | **Hover lineage** (both canvases) | Upstream and downstream highlighted, the rest dimmed by a class toggle on a precomputed adjacency list | — |
| 16 | **Micro-motion** (`components/flow-css.ts`) | 150 ms fade and scale on add and remove, handle grow on hover; all off under reduced motion | — |

**Performance budgets** (extending `flow-model_test.ts`'s synthetic graph with `deno bench` at 200, 500 and 1,000 nodes):

| Interaction | 200 nodes | 500 nodes |
|---|---|---|
| Pan and zoom | 60 fps | ≥ 50 fps |
| Drag (no projection during the drag) | 60 fps | — |
| Commit of an op (`applyOp` + `project` + `validate` + `toFlow`) | ≤ 50 ms | ≤ 120 ms |
| First canvas paint after the chunk loads | ≤ 300 ms | — |
| `toFlow` with nothing changed | 0 nodes built | — |

At 1,000 nodes, `nodeSig` moves to a per-node version counter set by `project`.

---

## 10. adhar-kit module and templates

### 10.1 Versions (Maven Central / GitHub, 2026-11-29)

| Artifact | Version | Published | Note |
|---|---|---|---|
| `io.temporal:temporal-bom` | **1.41.1** | 2026-11-16 | imported in `adhar-kit-bom` `dependencyManagement`; eligible under D-38 from 2026-11-30 |
| `temporal-sdk`, `temporal-spring-boot-starter`, `temporal-testing`, `temporal-opentelemetry`, `temporal-shaded` | 1.41.1 | 2026-11-16 | all in the BOM (`temporal-opentelemetry` at `temporal-bom` 1.41.1 POM `:50`). 1.41.1 fixes Updates hanging on the time-skipping test server. [S28] |
| fallback | 1.40.0 | 2026-09-29 | only if 1.41.x regresses |

- **Spring Boot 4** has been supported since 1.34.0 (2026-04-01) [S28][S30]. **Not verified on 4.1.0** (`adhar-kit-parent/pom.xml:8`): V-19 is T4's first acceptance item.
- **1.41.0 breaking change:** `WorkflowOutboundCallsInterceptor` gains `sleep(Duration, TimerOptions)` and `await(…)`, so kit interceptors extend `…Base`.
- **Workers now fail a task whose payload exceeds the namespace limit**, instead of sending it.
- **Convergence (V-20).** `temporal-serviceclient` 1.41.1 imports grpc-bom 1.76.0 (confirmed in its POM), while the kit pins grpc 1.82.0 and protobuf 4.35.1 (`adhar-kit-bom/pom.xml:56-57`). Maven's nearest-wins picks the kit's versions; the kit's tests must prove that protobuf 4.x runs Temporal's gencode. The fallback is `temporal-shaded`.

### 10.2 `adhar-kit-temporal` 0.1.0 (Java 25, parent `adhar-kit-parent`, the `adhar-kit-batch` conventions)

```
adhar-kit-temporal/src/main/java/com/adhar/kit/temporal/
├── config/TemporalEnvironmentPostProcessor.java   ADHAR_TEMPORAL_* → spring.temporal.* ONLY for keys the app left unset
├── config/AdharTemporalProperties.java            adhar.temporal.* + validate() (fails startup naming the property)
├── config/AdharTemporalAutoConfiguration.java     @AutoConfiguration(afterName = Temporal's auto-configs);
│                                                  @ConditionalOnBooleanProperty(name="adhar.temporal.enabled", matchIfMissing=true)
├── auth/ClientCredentialsSupplier.java            Keycloak client-credentials token, cached until exp−60 s (lifespan 300 s, D-21)
├── auth/AdharTemporalAuthPlugin.java              WorkflowServiceStubsPlugin bean: addApiKey(supplier) + setEnableHttps(EXPLICIT) + CA
├── telemetry/AdharTemporalTelemetryConfiguration  temporal-opentelemetry interceptors over the app's OpenTelemetry bean;
│                                                  common tags (application, environment, temporal_namespace)
├── search/AdharSearchAttributesInterceptor.java   stamps AdharApplication/AdharEnvironment on start
├── health/TemporalWorkerHealthIndicator.java      readiness = stubs healthCheck + WorkerFactory started; liveness unaffected
├── lifecycle/GracefulWorkerShutdown.java          SmartLifecycle: shutdown() + awaitTermination(≤ grace − 5 s) (F-17)
├── converter/Jackson3Opt.java                     JacksonJsonPayloadConverter.setDefaultAsJackson3(true, …) at startup
└── durable/AdharDurableWorkflows.java             start a canvas definition by creating a DurableRun (T5, §7.10)
src/test/…  TestWorkflowEnvironment tests; NoTestRunsOnTheCommonPoolTest (memory ci-common-pool-starvation)
adhar-kit-test-commons: @AdharTemporalTest + HistoryReplayer, with temporal-testing as an <optional>true</optional>
                        dependency, so kit modules that do not use Temporal get no Temporal test dependencies
```

**Environment contract** (set by the `DurableWorker` composition; property names verified against the v1.41.1 property classes [S29]):

| Env | → property |
|---|---|
| `ADHAR_TEMPORAL_ADDRESS` | `spring.temporal.connection.target` |
| `ADHAR_TEMPORAL_NAMESPACE` | `spring.temporal.namespace` (the code namespace `<ns>`, never `<ns>.adhar`) |
| `ADHAR_TEMPORAL_TASK_QUEUE` | `spring.temporal.workers[0].task-queue` when the app declares no workers; otherwise `${adhar.temporal.task-queue}` |
| `ADHAR_TEMPORAL_TLS` | `spring.temporal.connection.enable-https`, **always set** (F-17) |
| `ADHAR_TEMPORAL_CA_FILE` | the plugin's SslContext trust |
| `ADHAR_TEMPORAL_OIDC_{ISSUER,CLIENT_ID,CLIENT_SECRET_FILE}` | `ClientCredentialsSupplier` |
| `ADHAR_TEMPORAL_DEPLOYMENT_NAME`, `_BUILD_ID` | `spring.temporal.workers[*].deployment-properties.*` (binding name V-21; only with `versioning: pinned`, later) |

A worker never chooses its namespace. Java only, version 0.1.0, no `@Deprecated` shims, and no other module's version changes.

### 10.3 Templates (adhar-templates repo)

- **`springboot-temporal-worker`** (new, `recommended`), modelled on `springboot-batch-service`:
  - **Labels:** `adhar.io/workload: durable-worker`, `adhar.io/dashboard-type: temporal-jvm`.
  - **Code:** Spring Boot 4.1 + `adhar-kit-starter` + `adhar-kit-temporal`. Samples: an order saga with compensations (`io.temporal.workflow.Saga`; *unchanged in 1.41, UNVERIFIED*); an approval as `@UpdateMethod` with a validator that reads the `actor` argument; a durable timer; a long-running entity that continues-as-new when suggested (*the Java method name is V-22*).
  - **Tests:** `TestWorkflowEnvironment` unit tests, an `@AdharTemporalTest` slice, and a replay test with one recorded history. app-ci fails a build that breaks replay.
  - **`deploy/base/`:** a Deployment (grace 60 s), `durableworker.yaml`, and a commented `Role`/`RoleBinding` granting the app's ServiceAccount `create durableruns` for services that start canvas definitions.
  - **Devcontainer:** `compose.yaml` adds a `temporal server start-dev` service (CLI 1.10.1 [S44]; *image tag confirmed in T4*). `devcontainer.json` forwards 7233 and the dev UI port. This is where developers use Temporal write directly; the platform server never grants it to them.
  - **Render check:** every skeleton file renders offline after the change.
- **`springboot-web-service` option `withTemporal`:** adds `adhar-kit-temporal` with `spring.temporal.start-workers: false` and a `DurableWorker` with `mode: client`.
- **Not proposed:** Go, Python and TypeScript worker templates. The designer's starters live in the console (`model/temporal/starters.ts`): approval-gated release, saga with compensation, chunked fan-out, onboarding with human tasks, and "call my code workflow".

### 10.4 Delivery-chain verification

Kargo verification for `adhar.io/workload: durable-worker`: pods Ready, **and** `temporal_worker_task_slots_available{application=…}` present within 5 minutes, **and** no `temporal_workflow_task_execution_failed_total` increase over the verification window (the non-determinism signal). It is wired in the Application composition next to the `batch` branch.

---

## 11. Monitoring, observability and scorecards

### 11.1 Scraping (F-13)

| Source | Object | Relabel |
|---|---|---|
| Server pods `:9090/metrics` (`timerType: histogram`) | `ServiceMonitor temporal` (package) | `metricRelabelings`: `exported_namespace` → `temporal_namespace`, then drop `exported_namespace` |
| Interpreters (adhar-system) | `PodMonitor` per interpreter (`job="interp"`) | the SDK `namespace` label → `temporal_namespace`; a `tenant_namespace` label from the pod's `adhar.io/temporal-namespace` |
| Team workers (`/actuator/prometheus`) | `PodMonitor <name>-temporal` (per `DurableWorker`) | `namespace` → `temporal_namespace` (`honorLabels: false`), so the Kubernetes `namespace` stays the tenant's |

`TestTemporalMetricsAreRelabelled` asserts the rule in every monitor the package or the compositions emit.

### 11.2 Dashboards (generated, not pasted)

Generated by `observability/kube-prometheus/dash_*.py` with folder caps and `dashboardCoverage`. Upstream `temporalio/dashboards@4994df2cf98a901ec78217c111eda95ff087480d` (2026-08-14, MIT; "not meant for production as is") is the **source of queries**, cited in the generator, never vendored JSON [S20].

1. **`delivery-ci` → row "Temporal engine"** (platform staff): frontend availability (excluding `service_errors_entity_not_found` and `…_execution_already_started`); `service_latency` p99 by operation; persistence requests, errors and p99; `numshards_gauge`, `shard_closed_count`, `membership_changed_count`, `restarts`; `service_errors_resource_exhausted` by cause; workflow outcomes by `temporal_namespace`.
2. **New dashboard "Temporal — project workflows"**, templated on `temporal_namespace`: completed and failed workflows; end-to-end latency; `temporal_workflow_task_execution_failed_total` (**the non-determinism signal**); activity failures by `activity_type`; schedule-to-start latency; task slots used and available; empty polls; sticky cache.
3. **Row "Durable interpreter"** from `adhar_durable_*`: `node_executions_total{kind,outcome}`, `approval_wait_seconds`, `compensations_total`, `requests_total{kind,outcome}` (accepted and refused requests), `runs{spec_hash}`, `user_retries_total`, `infra_retries_total`.
4. **`temporal-jvm` service dashboard type** for the template label (`build-service-dashboards.py`).

`dashboardCoverage` gains `temporal`. **No tenant-visible Grafana folder** holds these while Grafana is reached with admin Basic credentials (`tool-registry.ts:212-219`); they become tenant-visible only after the LGTM multi-tenancy fix.

### 11.3 Alerts

Each expression is verified against the real `/metrics` in T1 before it merges (memory `telemetry-verify-at-reader`). 1.32 renamed `tasks_expired` to `tasks_dropped` [S2].

| Alert | Expression sketch | Severity | Routed to |
|---|---|---|---|
| TemporalDown | `absent(up{job=~"temporal-(frontend\|history\|matching)"} == 1)` 5 m | critical | platform |
| TemporalFrontendErrors | errors (excl. not-found, already-started) > 5% of `service_requests` 10 m | warning | platform |
| TemporalResourceExhausted | `increase(service_errors_resource_exhausted[10m]) > 0` 15 m, by cause | warning | platform |
| TemporalPersistenceLatencyHigh | p99 `persistence_latency` > 1 s, 10 m | warning | platform |
| TemporalPersistenceErrors | `rate(persistence_errors[5m]) > 0` 10 m | critical | platform |
| TemporalShardChurn | `increase(shard_closed_count[10m]) > 10` | warning | platform |
| TemporalDatabase* | the CNPG rules of `temporal-db` | — | platform |
| TemporalSweeperRefused | the sweeper's refusal counter > 0, or its CronJob's last success > 30 min ago | warning | platform |
| TemporalUnexpectedWriter | `DescribeTaskQueue` on `adhar-interpreter` in any `.adhar` namespace reports a poller identity other than the interpreter's (a tripwire: identities are self-declared) | critical | platform |
| TemporalWorkflowTaskFailures | `increase(temporal_workflow_task_execution_failed_total[15m]) > 0` by `temporal_namespace, workflow_type` | warning | the **owning team**; the platform when `workflow_type="adhar.interpreter"` |
| TemporalScheduleToStartHigh | p95 schedule-to-start > 30 s for 10 m (backlog gauge `approximate_backlog_count` is V-23) | warning | owning team |
| TemporalWorkerSaturated | `max(temporal_worker_task_slots_available) == 0` 10 m | warning | owning team |
| TemporalWorkerNotPolling | the `DurableWorker` has Ready pods and no `temporal_worker_task_slots_available` series for 10 m | warning | owning team |
| DurableRequestsRefused | `increase(adhar_durable_requests_total{outcome="refused"}[1h]) > 5` by namespace | info | owning team |
| DurableScheduleDefinitionChanged | a schedule firing failed with `ProvenanceUnverified` or `InvalidDefinition` | warning | owning team |
| TemporalWorkflowFailureRate | failed / completed > 20% over 30 m | info | owning team |

### 11.4 Traces and logs

- **Traces.** The server exports OTLP gRPC to Alloy through env (§5.2). The interpreter uses `go.temporal.io/sdk/contrib/opentelemetry` v0.9.0. Kit workers use `temporal-opentelemetry` over the app's OpenTelemetry bean. Spans join the request trace where a parent context exists.
- **Logs.** zap JSON on stdout at `info`. Server and interpreter logs live in adhar-system and are platform data. Step and team-worker logs live in the tenant namespace. The console reads logs only with a namespace-pinned selector.

### 11.5 How numbers reach the console (INV-T12)

1. **Tenant views** use Temporal APIs **as the user**: KPIs and sparklines from `CountWorkflowExecutions`/`ListWorkflowExecutions`, worker health from `DescribeTaskQueue`, schedule health from `ListSchedules`.
2. **The Engine page** (`views/engine.tsx`, `ENGINE_QUERIES` in `handler.ts`) gets a Temporal block behind the existing `workflowsAdmin` / platform-roles gate, with fixed server-side PromQL only.
3. **"Open in Grafana"** stays platform-staff only until the LGTM fix.

### 11.6 Events and notifications

The interpreter publishes through the same advisory publisher as the manager (`platform/events/publisher.go`: bounded queue, drop-oldest, opt-in through `ADHAR_EVENTS_BRIDGE_URL`):
- `io.adhar.workflow.run.{started,succeeded,failed,cancelled,terminated}` and `io.adhar.workflow.approval.{requested,decided}` (0026 §7.5 names, `0026…md:1407-1408`, plus the two Temporal-only verbs);
- topic `adhar.workflow`, extension `engine: temporal`, subject `<ns>/<wid>/<rid>[/<node>]`, deterministic id `sha256(rid:node:transition)[0:32]`.

**The topic does not exist yet (§2.1).** T1-8 adds `TopicWorkflow = "adhar.workflow"` to `Topics` (`taxonomy.go:94-107`), the type constants, and the `KafkaTopic` to `data/kafka-operator/manifests/events-bus.yaml`, unless the 0026 lane has added them first; `TestTheEventTopicsAreDeclaredInTheStack` and `TestEveryEventTypeRoutesToADeclaredTopic` then cover them. Without the KafkaTopic, the broker would auto-create the topic with one partition and default retention.

**Notifications.** T5 adds a bus consumer in the console through the Strimzi bridge's consumer API, filtered server-side to recipients' visible namespaces. Until then, the approvals page polls (§8.8). Kubernetes Events are never used for automation.

### 11.7 Scorecards (`application/adhar-scorecards`; console `scorecards.ts:46-61`)

Each signal is `null` when the project uses no Temporal, never 0 (`scorecards.ts:220-223`).

| Category | Signal |
|---|---|
| reliability | 7-day workflow failure ratio below the threshold; no non-determinism workflow-task failure in 7 days |
| operations | every `DurableWorkflow` activity has a timeout and a bounded retry (static check); no schedule paused for more than 7 days; no Terminate in prod in 30 days (from the request objects) |
| observability | the project's workers export SDK metrics |
| resilience | a compensation lane on workflows that call external systems |

The scorer reads platform Prometheus (server side) and the Kubernetes objects. It holds no Temporal credential and reuses none of the console's tool credentials.

---

## 12. Security and multi-tenancy review

### 12.1 The three isolation gaps being fixed in parallel, and why Temporal reopens none

| Gap (2026-11-29) | How Temporal could reopen it | Why it does not |
|---|---|---|
| **Console tool proxy holds admin credentials** and injects them for any signed-in caller (`proxy.ts:319-341,496-506`) | A "Temporal" tool entry, or an oauth2-proxy holding a Temporal credential | INV-T1: no registry entry (guard); a BFF client that exchanges the caller's own token and has no mutating method (guard); a UI proxy that injects nothing (§5.6); the provisioner credential in a dedicated adhar-system Secret |
| **LGTM is single-tenant** (`tool-registry.ts:380-410`) | Tenant dashboards or PromQL over server metrics, which hold every tenant's `temporal_namespace`; an HTTP step aimed at in-cluster Loki or Prometheus | INV-T12: tenant numbers come from Temporal APIs as the user; engine metrics are fixed queries behind `workflowsAdmin`; no tenant-visible Grafana folder. HTTP steps run in the tenant namespace under its egress policy (being fixed), never from the interpreter. |
| **Egress is not yet tenant-isolated** | A shared worker making HTTP calls for every tenant; an interpreter with broad egress | One interpreter per namespace, whose egress is only the frontend, Keycloak, the API server and the events bridge (INV-T15). Step pods carry no token and obey the namespace's policy. **T1's precondition is that the egress fix has landed** (§14). |

### 12.2 Threat model

| # | Threat | Control | Proven by |
|---|---|---|---|
| T-1 | A tenant reads or acts in another project's Temporal namespace | Per-namespace roles; bounded regex; `audience: temporal`; the BFF's SSAR before deriving `tns`; no tenant `temporal-system:*` (INV-T2, INV-T3) | `TestNoTenantRoleIsTemporalSystem`, `TestTemporalRolesMirrorNamespaceAccess`, `temporal-authz_test.ts`; T1 live: user A gets 403 in project B |
| T-2 | **Dev to prod within one project** | Separate namespaces (D-4) and separate worker clients (INV-T6) | render tests; live: a dev worker token is `PermissionDenied` on `<p>-prod` |
| T-3 | Exploiting CVE-2026-87858 or the internal-frontend | Floor 1.32.0; empty callback allow-list; 7246 closed to everyone; internal gRPC fenced; no admin-tools (INV-T7, INV-T14) | `TestTemporalIsPinnedToAPatchedRelease`, `TestInternalFrontendHTTPIsUnreachable`, `TestTemporalInternalPortsAreFenced`, `TestTemporalShipsNoAdminTools`, `TestTemporalCallbackAllowListIsEmpty`; live |
| T-4 | An unreviewed definition runs in test or prod | P1 GitOps-only; start from an admitted `DurableRun` naming a spec hash; only the interpreter writes `<ns>.adhar` (INV-T4) | `TestInterpreterRefusesAnInlineDefinition`, `TestStartFailsWhenTheSpecHashDiffers`, `TestOnlyTheInterpreterWritesItsNamespace`; `make policy-test` P1 |
| T-5 | **Forged step results, snapshots or approvals by a Temporal `write` holder** (Appendix A #2) | No one but the interpreter holds `write` in `<ns>.adhar` (D-36, INV-T2, INV-T4); interpreter credentials are out of tenant reach (D-37) | `TestOnlyTheInterpreterWritesItsNamespace` (provisioner render); live: a team worker token is `PermissionDenied` on `PollWorkflowTaskQueue` and `RespondActivityTaskCompletedById` in `<ns>.adhar`; `TemporalUnexpectedWriter` |
| T-6 | **A forged actor, schedule or parent defeats separation of duties** (Appendix A #3) | P5 binds the actor to `request.userInfo` (fail closed); `spec` immutable; schedule provenance via `DescribeSchedule`, parent via `DescribeWorkflowExecution` (INV-T5) | `make policy-test` P5 (forged actor denied); `TestScheduleProvenanceIsVerified`, `TestParentProvenanceIsVerified`, `TestSelfApprovalIsRefused`, `TestApprovalFromAnUnlistedGroupIsRefused` |
| T-7 | Secrets in history | References only, resolved by the kubelet in step pods; outputs scanned for resolved values; HTTP outputs allow-listed (INV-T13). Remote-returned secrets in declared outputs are a documented residual. | `TestStepOutputsNeverCarryResolvedSecrets`, `TestHTTPOutputsPassTheAllowList` |
| T-8 | A step chooses a powerful identity | `adhar-durable-step` (no token) or `adhar-durable-resource` (team-granted) fixed by the interpreter; `serviceAccountName` refused (INV-T15) | `TestStepJobsRunAsTheFixedStepIdentity` |
| T-9 | **Writers inside the code namespace `<ns>`** act on each other's code-first runs | Temporal's own model: every `write` holder there is the team's (its workers; in dev and test the team itself). Nothing in `<ns>` reaches `<ns>.adhar`. Documented in §6.5. | documented |
| T-10 | Worker credentials leak across projects of one organisation | Never through `tenant-<org>`; interpreter secrets in adhar-system; team secrets in their own namespace, read by resourceName (INV-T6) | `TestTemporalWorkerCredentialsAreNamespaceLocal` |
| T-11 | **Namespace name reuse** | The provisioner records `adhar.io/project-uid` in the namespace `data` and refuses when it is absent or different (Ready=False, "this name is held by another project; a platform admin must purge it") | `TestProvisionerRefusesANamespaceOwnedByAnotherProject` (fake CLI); live in T1 |
| T-12 | Token confusion | `audience: temporal` added only through scope `temporal` (UI, workers, and the console's token exchange); `keySourceURIs` = the in-cluster realm only; the BFF's CLI bearer check has an audience allow-list | `TestTemporalTrustsOnlyThePlatformRealm`; `bearer_test.ts`; V-2 decode |
| T-13 | JWKS fetched over in-cluster HTTP is spoofed | Needs in-cluster network control, which is already cluster compromise; frontend egress limited to `keycloak:8080`. HTTPS in T6 (R-12). | — |
| T-14 | **The provisioner credential is stolen** | It holds `temporal-system:admin` and Keycloak client management. It lives in the dedicated Secret `adhar-system/temporal-provisioner`, readable by **any adhar-system workload with secret read**, which is platform trust (as for every platform credential, ADR-0011). It holds no Users or Groups power (V-9 / R-13). | `TestProvisionerSecretIsNotInKeycloakClients`; documented |
| T-15 | Visibility-query injection or enumeration | Query built from allow-listed filters; pageSize ≤ 100; cluster-scoped APIs never called | `temporal_test.ts` |
| T-16 | Noisy neighbour or denial of service | Per-namespace RPS by tier; request-object quotas; caps (INV-T8) | T1 load (T0-11) |
| T-17 | Platform staff reading tenant payloads | Staff hold `temporal-system:read`. **Q-7:** a payload codec is the remedy, deferred. | documented |
| T-18 | **A tenant declares a `TemporalNamespace`** to grant itself roles on another namespace (Appendix A #1) | P6 admits the kind only from Crossplane in adhar-system; the composition derives identity from the owning Project and the target Namespace's labels and uid (§6.2) | `TestTenantCannotDeclareATemporalNamespace` (policy fixture + render) |
| T-19 | **A reserved or system name becomes a Temporal role** (Appendix A #4) | Denylist in the composition and the provisioner, before any call (INV-T16); `temporal-system:*` only in static Keycloak config | `TestReservedTemporalNamespaceNamesAreRefused`, `TestNoTenantRoleIsTemporalSystem` |
| T-20 | **A deleted project keeps live grants** (Appendix A #5) | Sweeper deprecates and revokes within two sweeps; refuses on "could not ask" | `TestDeletingAProjectRevokesItsTemporalRoles` (live, T1); sweeper unit tests with fakes |
| T-21 | Kyverno is down, so P5 cannot check actors | `failurePolicy: Fail`: requests are refused, not admitted unchecked. V-29 adds native admission if available. | `TestRequestPoliciesFailClosed` |
| T-22 | A human obtains Temporal `write` through the UI or a token in the browser | No human role carries `write` (INV-T2), so any token a person holds, wherever it ends up, can only read what their namespaces allow | `TestNoHumanRoleIsTemporalWrite` |

### 12.3 Pre-existing issues noticed (not caused by this design)

- **Tenancy XRs have no admission control.** The project's AppProject allows every namespaced kind (`compositions/project/local.yaml:785-788`), and no policy limits who may create `platform.adhar.io` tenancy XRs, so a team could probably declare an `Environment` (and other tenancy kinds) from its app repository today. P6 covers only `TemporalNamespace`. **Handed to the tenancy-fix lane** (Appendix A #1).
- `tenant-<org>` serves one Secret to every namespace of the organisation (F-15). No project-scoped secret may ever be added to it; T1-3 adds a comment near `compositions/organisation/local.yaml:215`.
- `platform-developer` holds cluster-wide `edit` (0026 F-12). Not mirrored into Temporal (Q-3).
- `verifyAccessToken` skips the audience check (`packages/auth/src/server.ts:187-200`) and the realm allows self-registration (`keycloak-config.yaml:112`). Any future route that uses it as is would accept any realm token. Worth a comment there; T2-C2 does not use it as is.
- 381 of 753 package probes have no `timeoutSeconds` (the kubelet default is 1 s). T6-14 is the stack-wide clean-up.

---

## 13. Risks, open questions and things to verify

### 13.1 Risks

| # | Risk | Mitigation |
|---|---|---|
| R-1 | The schema fails on PostgreSQL 18 (F-12) | V-1 in T0; pin PostgreSQL 17 through `imageName` |
| R-2 | The history shard count is chosen wrongly, and it is immutable | V-6 measurement with T0-11 before the first install; later change = new cluster and migration |
| R-3 | The user insists on **one** namespace per project | A custom authorizer (a thin `temporal.NewServer(temporal.WithAuthorizer(…))` main, a platform-owned image rebuilt for every security release) that scopes task queues by `azp`. Costed in ADR-0029. |
| R-4 | Keycloak emits `permissions` in a shape the default mapper rejects, or does not expand composites | V-2; R-13 fallback |
| R-5 | Archival on RustFS fails, or no scoped user can be made | V-4; D-24's three outcomes |
| R-6 | Token growth with many projects | §5.5 arithmetic; T6-11 alert |
| R-7 | Footprint: one interpreter pod per namespace that holds definitions or workers, plus watches and long-polls | KEDA scale-to-zero in production from T1 (D-40); 20m/48Mi requests measured in V-8; KEDA off locally, where Temporal is opt-in |
| R-8 | Temporal 1.33: `system.visibilityAllowList` default flips; Worker Versioning v1 APIs removed [S2] | Set explicitly; the interpreter uses no v1 versioning API |
| R-9 | Security-release cadence (four authorisation advisories in 1.29.2–1.30.4, plus CVE-2026-87858) | Generator `MIN_VERSION`; a patch bump is a one-line generator change plus a schema-job run; patch within 14 days (D-38 exemption) |
| R-10 | Object-store credentials in Temporal pods | Only a user scoped to `temporal-archive`, only in the pods that need it; never RustFS root (D-24) |
| R-11 | Two Temporal servers in production (Airbyte's and the platform's) | Accepted for now (Q-10) |
| R-12 | JWKS over in-cluster HTTP | T6-8 |
| R-13 | Keycloak FGAP v2 cannot scope the provisioner to client `temporal` and `temporal-w-*` clients (V-9), or composites do not appear in tokens (V-2) | Fallback for V-9: realm role `manage-clients` only, documented as platform-admin-equivalent (it can read every client's secret), held only in the dedicated Secret; **never `manage-users`**. Fallback for V-2: the console, with its existing admin service account, maps the namespace roles to groups directly when the provisioner asks (a `TemporalNamespace` status field the console's tenancy reconcile reads), so no new user-management power is created. |
| R-14 | The usage limits cut a build run off | §14 rules: one-session work packages, `PROGRESS.md` per lane, results passed as `report:` on resume |
| R-15 | P5 becomes a dependency of every start and approval | Fail-closed is intended; Kyverno's own HA and alerts; V-29 native admission |
| R-16 | A point-in-time restore of `temporal-db` rewinds every tenant | §5.4 runbook; T6-12 drill |
| R-17 | Scale-to-zero adds latency to the first task after idle (≈ 30 s poll + pod start) | Documented; `minReplicaCount: 1` per namespace by annotation for latency-sensitive projects |

### 13.2 Open questions

| # | Question | Owner |
|---|---|---|
| Q-1 | **Confirm D-4/D-36:** Temporal namespaces per Kubernetes namespace of the project (home + each environment), two per Kubernetes namespace (`<ns>` for code, `<ns>.adhar` for the canvas), instead of literally one per project | **User** |
| Q-2 | Name and group of the kinds: `DurableWorkflow`, `DurableRun`, `DurableApproval`, `DurableRunAction` in `workflows.adhar.io` | User / lead |
| Q-3 | Should `platform-developer` get `temporal-system:read`? This design says no. | **User** |
| Q-4 | Docs positioning of Temporal against Dapr Workflows: "recommended for new work" and "supported" (D-1)? | **User** |
| Q-5 | The `DurableWorker` name and its `mode: client` variant | lead |
| Q-6 | Local profile: off by default (D-30), or on after measurement? | **User** |
| Q-7 | Payload encryption so platform staff cannot read business payloads (T-17) | **User** |
| Q-8 | **Where T0–T6 and T3-B sit in the queue.** The user decided "after tenancy" for Temporal. The builder upgrade (T3-B) is engine-neutral and could run earlier, but that would jump the queue (Kyverno migration, tenancy fixes, signup and onboarding, W3/W4) and compete for the same usage limits. This design does **not** start T3-B until the user says where it goes. T3's publish depends on 0026 W3. | **User** |
| Q-9 | 0026's own decision record takes **ADR-0030** | **User** |
| Q-10 | Move Airbyte onto the shared Temporal later? | lead |
| Q-11 | **Confirm D-35:** people never hold Temporal `write`; every action goes through a Kubernetes request object. Consequence: nobody can use the `temporal` CLI to change things on the platform server (local `start-dev` is unaffected). | **User** |
| Q-12 | Prod approvers: `approverGroups` defaults to empty (each environment names its approvers), or the team group approves prod by default? | **User** |

#### 13.2.1 Answers taken to start the build (2026-12-02)

The user asked for the build to start without further questions ("start these
as well"), so each open question takes the design's recommended answer. Any of
them can be reversed later; each names where a reversal would land.

| # | Answer | Reversal lands in |
|---|---|---|
| Q-1 | **Confirmed:** Temporal namespaces per Kubernetes namespace of the project, two each (`<ns>`, `<ns>.adhar`) | the `TemporalNamespace` composition (T1) |
| Q-2 | **Accepted:** `DurableWorkflow`, `DurableRun`, `DurableApproval`, `DurableRunAction` in `workflows.adhar.io` | CRDs (T1) |
| Q-3 | **No:** `platform-developer` gets no `temporal-system:read` | the authoriser config (T0) |
| Q-4 | **Yes:** Temporal is "recommended for new work"; Dapr Workflows is "supported" for services already on Dapr | docs only |
| Q-5 | **Accepted:** `DurableWorker` with a `mode: client` variant | XRD (T1) |
| Q-6 | **Local off by default**, opt-in through Marketplace; `localSafe` only after the T0 footprint measurement | `adhar-appset-local.yaml` |
| Q-7 | **Deferred to T6:** payload encryption through a kit codec + codec server; T0–T5 do not block on it | T6 |
| Q-8 | **T0 starts now; T3-B (builder upgrade, engine-neutral) runs NOW in parallel**, because the user asked for the builder improvement directly; T3-C publish still waits for 0026 W3 | queue only |
| Q-9 | **Yes:** 0026's own decision record takes ADR-0030 | `docs/adr/` |
| Q-10 | **Not now:** Airbyte keeps its bundled Temporal | — |
| Q-11 | **Confirmed:** people never hold Temporal `write`; every action is a Kubernetes request object | the authoriser + RBAC (T1) |
| Q-12 | **Empty means the organisation admins (`org-<org>-admin`) approve prod**, never the team by default; an environment's `approverGroups` replaces that | the Project composition (T1) |

### 13.3 Things to verify (owned by the phase named)

| # | Check | Phase |
|---|---|---|
| V-1 | `setup-schema`/`update-schema` and `btree_gin` on the platform's CNPG PostgreSQL 18 image; SQL TLS with the CNPG CA and host verification; a 1-hour soak | T0 — **VERIFIED 2026-12-02** (schema, TLS, `btree_gin`); soak **partial**: 3231/3600, an unexplained 6-minute auth failure at the end (§13.3.1) |
| V-2 | Keycloak 26.8.2: token exchange from `adhar-console` with `audience=temporal`, `scope=temporal`; the exchanged token has a top-level `permissions` array with **composites expanded** and `aud: temporal` | T0 — **VERIFIED 2026-12-02**, with two findings (§13.3.1) |
| V-3 | Temporal UI 2.58.1 for staff with `temporal-system:read`; whether `TEMPORAL_DISABLE_WRITE_ACTIONS` is enforced by the UI server's proxy (informational) | T0 — **VERIFIED 2026-12-02 after a fix** (`temporal-ui` audience); writes refused by the UI server (405) (§13.3.1) |
| V-4 | (a) s3store on RustFS: write, archived read, archived-visibility `=` query, path-style; (b) a RustFS user and policy limited to `temporal-archive`; (c) a namespace accepts the `s3://` archival URI while the cluster-level provider is configured but archival is disabled (UNVERIFIED; if not, the no-scoped-user outcome is permanent for namespaces created then) | T0 — **VERIFIED 2026-12-02**: (a), (b), (c) all hold; archival ON (§13.3.1) |
| V-5 | A bearer on the frontend HTTP API `/api/v1` reaches the ClaimMapper (`service/frontend/http_api_server.go`) and is authorised | T0 — **VERIFIED 2026-12-02** (§13.3.1) |
| V-6 | CPU and memory at 128 versus 512 history shards on the CNPG cluster, idle and under T0-11 | T0 — **MEASURED 2026-12-02: 128 kept** (§13.3.1) |
| V-7 | Events per step, from real histories (§7.8) | T1 — **MEASURED 2026-12-03**: 6.7–11 events per activity including workflow tasks (estimate of ~6 was low); `Validate` now uses 9 (§13.3.2) |
| V-8 | Interpreter RSS and CPU per namespace, including informer start-up and CEL | T1 — **MEASURED 2026-12-03**: idle 1m CPU / 43 MiB working set; 3 runs × 10 parallel steps 11m avg, peak 55 MiB — 20m/48Mi requests and 128Mi limit hold (§13.3.2) |
| V-9 | Keycloak FGAP v2 can limit the provisioner to client `temporal` (roles, composites) and clients prefixed `temporal-w-` | T0 — **REFUTED 2026-12-02** (§13.3.1; design change for T1) |
| V-13 | The server hot-reloads rotated TLS files | T0 — **REFUTED by default, VERIFIED with `global.tls.refreshInterval`** (§13.3.1; values changed) |
| V-14 | The CLI accepts namespace names with `.adhar`; the deprecate flag name; `search-attribute create` idempotent for the same type | T0 — **VERIFIED 2026-12-02**, three findings (§13.3.1) |
| V-16 | Argo honours a top-level `retryStrategy` override for a referenced template | T5 — **REFUTED OFFLINE 2026-12-10** (Argo v4.1.6 source): `JoinWorkflowSpec` (`workflow/util/merge.go:274`) strategic-merges the Workflow's spec over the WorkflowTemplate's, but `retryStrategy()` (`workflow/controller/operator.go:4546-4551`) uses the Workflow-level value only for a template that declares NONE — a template's own `retryStrategy` always wins — and a merge cannot remove a field (nil is omitted from the patch). Kyverno policy #5 (`adhar-workflows-reference-templates`) also refuses any spec field outside the run form in a team namespace. So `adhar.step.argo` strips nothing and sets no `retryStrategy`: it makes ONE delegated attempt (`spec.defaults.retryStrategy` does not apply to it) and the Workflow's retries are its template's, reviewed in Git (`TestADelegatedWorkflowIsARunForm`, `TestArgoDelegationIsNotRetriedByTheWorkflow`) |
| V-18 | The replacement for the deprecated `report_pollers` | T2 |
| V-19 | The starter 1.41.1 on Spring Boot 4.1.0 | T4 — **VERIFIED 2026-12-10 on Boot 4.2.0** (`AdharTemporalWorkerContextTest`: the full context, a workflow and an activity end to end on the in-process test server, readiness UP) |
| V-20 | protobuf 4.35.1 runtime with Temporal's gencode (else `temporal-shaded`) | T4 — **VERIFIED 2026-12-10 on protobuf 4.36.2 / grpc 1.84.1** (Boot-managed; same test): no `temporal-shaded` needed |
| V-21 | Spring binding names of `deployment-properties.*` | T4 — **VERIFIED 2026-12-10**: `spring.temporal.workers[*].deployment-properties.{deployment-name,build-id,use-versioning,default-versioning-behavior}` (the starter's own; the kit maps no env var to them yet) |
| V-22 | The Java `isContinueAsNewSuggested` name; MDC population by the SDK | T4 — **VERIFIED 2026-12-10**: `Workflow.getInfo().isContinueAsNewSuggested()` exists in 1.41.1, and the SDK fills the MDC |
| V-23 | `approximate_backlog_count` exists in 1.32 with a `task_queue` label | T1 — **VERIFIED OFFLINE 2026-12-10, with a correction**: it exists in v1.32.2 (`common/metrics/metric_defs.go:1291`), but the label is **`taskqueue`** (`tags.go:35`), emitted every `matching.backlogMetricsEmitInterval` (1 m) while `metrics.breakdownByTaskQueue`/`ByPartition` are true (both default). The composed trigger read `task_queue` and could never match; fixed. A live read is still wanted. |
| V-24 | The generator's rendered-config assertions (§5.1 step 4) pass, and fail when a key is moved (mutation) | T0 — **VERIFIED 2026-12-02** (§13.3.1) |
| V-26 | Whether the console's Keycloak access token ever reaches browser JavaScript (informational now: T-22) | T2 |
| V-27 | Release years of temporal-operator v0.22.0 (31 Oct) and temporal-worker-controller v1.15.0 (24 Nov) | info |
| V-28 | The KEDA Prometheus trigger of §6.3 scales an interpreter 0 → 1 on a new `DurableRun`, a firing timer and a backlog, and never to 0 with a task in flight | T1 — **DEFERRED (live)**; the composition review of 2026-12-10 found two more terms that could never be non-zero: `temporal_worker_task_slots_used` (the interpreter installs no SDK metrics handler — replaced by its own `adhar_durable_activities_running`) and `adhar_durable_requests_pending` (recorded nowhere — now a rule in the temporal package over kube-state-metrics `kube_durable*_info`, whose custom-resource state is still to be added to kube-prometheus). `minReplicaCount: 1` ships until the live check |
| V-29 | Whether Kyverno can emit P5/P6 as native `ValidatingAdmissionPolicy` on this cluster | T1 — **DEFERRED (live)**; offline (2026-12-10) both use only native VAP CEL (`request.userInfo`, `namespaceObject`, `variables`, optionals; no Kyverno library), so they are eligible for `spec.autogen.validatingAdmissionPolicy`; not switched on before a live check (P5 verified live through the Kyverno webhook, §13.3.2) |
| V-30 | `frontend.enablePrincipalPropagation` stamps the expected `sub` on events (read back through `GetWorkflowExecutionHistory`) | T0 — **VERIFIED 2026-12-02** (`principal {type: jwt, name: <sub>}`) (§13.3.1) |
| V-31 | A CLI token (`adhar-cli`, with the `adhar-console` audience) is accepted by the BFF and exchanged | T2 |
| V-32 | Nexus on server 1.32: endpoints are operator-registered and cluster-wide, OSS has no per-endpoint caller allow-list, and async completion callbacks can target the frontend's public HTTP port (TLS) under `component.callbacks.allowedAddresses` without reopening 7246 | T6-1 (before any build; the tenancy review in §14 T6-1 rests on it) |
| V-33 | SQL primary + OpenSearch secondary (dual) visibility on server 1.32.2 | T6-2 — **REFUTED OFFLINE 2026-12-10**: `common/config/persistence.go:44-70` @v1.32.2 lists SQL→ES as an invalid dual-visibility pair and `Validate` refuses it at start-up; same on main |
| V-34 | Pinned interpreter live: a new build makes itself Current (no `PermissionDenied` on `<ns>.adhar:write`), runs started before the upgrade finish on the draining build, `describe-version -o json` reports `"drainageStatus":"drained"` within ~6 min of the last pinned run closing (`matching.wv.VersionDrainageStatus*` 3 m + 3 m), the drain Job succeeds and the draining Deployment goes; and an unversioned (pre-T6-4) run moves to the first Current Version | T6-4 |

**Closed by the review** (recorded with evidence, no longer open): V-10 (no route accepts a bearer today, §2.1), V-11 (`TemporalScheduledById` is client-settable, F-11), V-12 (`limit.blobSize.error` default 2 MiB), V-15 (`workflowcheck` and `worker.NewWorkflowReplayer` exist, §7.4), V-17 (`GetSystemInfo` always allowed, F-3), V-25 (`client.NewAPIKeyDynamicCredentials`, F-17).

#### 13.3.1 T0 evidence (2026-12-02)

All checks ran on a throw-away Kind cluster `temporal-t0` (Kubernetes 1.35, one
node, kindnet — so no Cilium; the network policy is checked statically by
`TestTemporalInternalPortsAreFenced`/`TestInternalFrontendHTTPIsUnreachable`
and live at T0 acceptance 3). Installed in `adhar-system` exactly as the package
renders it: cert-manager v1.21.3, the repo's CNPG 1.30.2 manifest, Keycloak
26.8.2 (`start-dev`), RustFS 1.0.1, and `manifests/base/install.yaml` +
`schema-job.yaml` + `tls.yaml` from `application/temporal`. ESO, Crossplane and
Argo CD were not installed: the Secrets the package's ExternalSecrets mint and the
CNPG `Cluster` its `Database` XR composes were created by hand with the same
names, keys and shape. Keycloak was configured by running the REAL
`security/keycloak/manifests/keycloak-config.yaml` Job (full mode, twice: the
`temporal` block is idempotent). Logs are in the lane scratchpad
(`lanes2/T0/spike/*.log`); the cluster was deleted afterwards.

| # | Verdict | Evidence (commands → observed) |
|---|---|---|
| V-1 | **VERIFIED** | The generated schema Job against `temporal-db` (CNPG default image `ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie`, "PostgreSQL 18.7 … aarch64"): both stores `setup-schema` + `update-schema` over TLS with `SQL_TLS_CA_FILE=/etc/temporal/db-ca/ca.crt`, `SQL_TLS_DISABLE_HOST_VERIFICATION=false`, `SQL_TLS_SERVER_NAME=temporal-db-rw.adhar-system.svc.cluster.local` → "Schema updated from 1.13 to 1.14 … UpdateSchemaTask done"; `select curr_version from schema_version` → `temporal` 1.19, `temporal_visibility` 1.14; `pg_extension` → `btree_gin 1.3` owned by `temporal`, and `rolsuper` = `f` (trusted extension, no superuser). The CNPG CA Secret is `temporal-db-ca` (keys `ca.crt`, `ca.key` — so only `ca.crt` is projected); the server certificate's SANs include `temporal-db-rw.adhar-system.svc.cluster.local`. The Job is idempotent (re-run on every sync). Soak (1 h, 3600 runs × 20 activities at 1/s, 128 shards, after the internode and frontend certificates had been rotated): **3231 completed, p50 173 ms, p95 598 ms, p99 3.4 s**; no database or server error, no restart (one internal-frontend restart predates the soak: it started before the rebuilt database answered); averages history 0.24 CPU / ≤ 669 MiB, frontend 77m, matching 46m, database 92m / ≤ 395 MiB. **369 runs in the last ~6 minutes failed with `PermissionDenied: Request unauthorized`** at the start call — consecutive, with the server healthy and the same client authorised again immediately afterwards (5/5). The window coincides with the client's second token refresh and with the host suspending (the shared Docker VM's clock jumped ~12 h right after); it is **not explained** and is re-run at T0 acceptance on a real cluster, with the frontend's authorizer errors exposed for the run. Schema, TLS and storage held throughout. |
| V-2 | **VERIFIED**, two findings | The real config Job, then a team user (`ws-team-acme.shop` → container role `team.acme.shop` with composites `shop-dev:read`, `shop-dev.adhar:read`), a `platform-viewer` and a `platform-developer`. Exchange of each user's own `adhar-console` token (`grant_type=…token-exchange`, `audience=temporal`, `scope=temporal`) → team user: `"aud":"temporal","permissions":["shop-dev.adhar:read","shop-dev:read","team.acme.shop"]` (top-level, composites expanded; the container role is ignored by the regex); viewer: `["temporal-system:read"]`; developer: no `permissions`. Lifespan 1800 s (the realm's). Provisioner `client_credentials`: `"permissions":["temporal-system:admin"]`, 300 s. `keycloak-clients` holds no `TEMPORAL_PROVISIONER_*` key. **Finding 1:** a user's ORDINARY console session token already carries `aud: temporal` once they hold any `temporal` client role — Keycloak's audience-resolve mapper adds it — but no `permissions` claim, so the frontend grants it nothing; D-11's "never forward the session token" stays the control, not the audience. **Finding 2:** exchanging without `scope=temporal` returns `aud: temporal` and no `permissions`. |
| V-3 | **VERIFIED after a fix** | Browser flow driven with curl (login form → callback → the UI's `user*` cookies). With `temporal-ui` tokens carrying only `aud: ["temporal","account"]`, every UI API call answered **401 "invalid token: token invalid or expired"**: the UI server verifies the bearer against its own client id. The keycloak block now adds a `temporal-ui` audience mapper (guarded by `TestNoTenantRoleIsTemporalSystem`). Then: viewer → `GET /api/v1/namespaces` 200 (all namespaces), workflows of any namespace 200; team user → namespaces 403, own namespace 200, another's 403 (the server's authoriser, behind the UI). **Writes:** with `TEMPORAL_DISABLE_WRITE_ACTIONS=true` the UI server itself answers terminate/signal/start with **405**; with it `false`, the frontend answers **403** (no human holds write). Both layers hold. Two deployment defects found and fixed in `values.yaml`: the UI image's user is NAMED (`temporal`, uid 1000), so `runAsNonRoot` alone is a `CreateContainerConfigError` (uid now stated); and the UI exits when OIDC discovery at the public issuer fails, so a self-signed edge must be trusted (`ui-edge-ca.yaml.tmpl` + `SSL_CERT_DIR`). |
| V-4 | **VERIFIED** (a)(b)(c) | (b) `rc` v0.1.37 as root: `admin user add`, `policy create` (Get/Put on `temporal-archive/*`, ListBucket/GetBucketLocation on the bucket), `policy attach` → as that user: PUT/GET/LIST own bucket allowed; PUT/LIST `adhar-backups`, DELETE own object, create bucket → 403. (c) `namespace create … --history-archival-state disabled --history-uri s3://temporal-archive …` accepted; `namespace update --history-archival-state enabled --visibility-archival-state enabled` → describe shows both ENABLED with the URI. (a) a terminated run was archived ~4 min after close: `<nsid>/history/arch-1/<run>/0/0` and four `visibility/{workflowID,workflowTypeName}/…` objects; after `workflow delete`, `workflow show` returned its 3 events from the archive (also as `temporal-system:read`), and `workflow list --archived --query "WorkflowId = 'arch-1'"` / `"WorkflowType = 'T'"` returned it. **Decision (D-24): archival on, scoped credential.** **Design change:** the credential must also reach the **internal-frontend** — `AddSearchAttributes` goes through it and its `UpdateNamespace` validates the archival URI with an S3 `HeadBucket`, which without credentials fell back to EC2 IMDS and failed every search-attribute create ("something went wrong (194db801)"). |
| V-5 | **VERIFIED** | `https://temporal-frontend…:7243/api/v1/namespaces/shop-dev/workflows`: no bearer → 403 `PermissionDeniedFailure`; team user's exchanged token → 200; same token on another namespace → 403; a token with `permissions:["temporal-system:admin"]` but no `aud: temporal` → 403 (gRPC likewise). `GET /api/v1/system-info` → 200 without a token (F-3). |
| V-6 | **128 kept** | `hack/temporal/loadgen` (SDK v1.51.0), runs of 20 sequential no-op activities. Heavy (3000 runs at 10/s, 128 shards): 3000/3000, 194 activities/s, p50 25 s (queueing on one Kind node); averages under load: history 1.7 CPU / 564 MiB, database 1.2 CPU / 450 MiB, frontend 0.63 CPU, matching 0.37 CPU. The 512-shard heavy run was invalidated by the shared Docker host (load average > 100 from other work: token requests timed out, 1627 failures), so the comparison was repeated light (600 runs at 2/s, 40 activities/s), each on a freshly rebuilt database (whole engine + one CNPG instance, `kubectl top` every 20 s):

  | shards | idle CPU | idle memory | history idle | at 40 activities/s: CPU | memory | history | database | p50 / p95 / p99 |
  |---|---|---|---|---|---|---|---|---|
  | **128** | 0.10 | 0.50 GiB | 24m / 102 MiB | 0.57 | 0.77 GiB | 254m / 249 MiB | 114m / 264 MiB | 162 ms / 489 ms / 939 ms |
  | 512 | 0.14 | 1.26 GiB | 60m / 792 MiB | 1.50 | 1.65 GiB | 717m / 829 MiB | 353m / 394 MiB | 301 ms / 19.1 s / 36.9 s |

  Both runs completed 600/600. The deciding number is memory: at 512 the history service holds **~0.8 GiB idle** against **~0.1 GiB** at 128 — most of its 1 GiB limit before any work — and nothing at this platform's scale needs more than 128 shards' concurrency. |
| V-9 | **REFUTED** | Realm `adminPermissionsEnabled: true`; a client policy and then a user policy naming the provisioner, with a scope permission (`resourceType: Clients`, resource = client `temporal`, scopes view/manage/map-roles/map-roles-composite/map-roles-client-scope) plus realm role `create-client`. As that subject: create a role on `temporal`, add a composite, create `temporal-w-…`, read/update it, add a mapper, map a role to its service account → **all 403**; FGAP v2 has no name-prefix resource, so "clients prefixed `temporal-w-`" cannot be expressed at all. Fallback `manage-clients`: creating the client → 201, but adding a mapper or mapping a role → 403, and reading **another client's secret (`adhar-console`) → 200** — platform-admin-equivalent, as R-13 warned. (Client-credentials tokens were inactive at the admin API on this `start-dev` Keycloak, so a user carried the same permissions; FGAP evaluates the subject either way.) **Consequence for T1 (below).** |
| V-13 | **REFUTED by default; VERIFIED with `refreshInterval`** | Deleted `temporal-frontend-tls` (cert-manager reissued; kubelet updated the mounted files within ~40 s): 4 minutes later 7233 and 7243 still served the old certificate. With `server.config.tls.refreshInterval: 1m` (`RootTLS.RefreshInterval`, `common/config/config.go:159`@v1.32.2), rotating BOTH the frontend and internode certificates: the new certificate was served on 7233 and 7243 within ~105 s, zero restarts, the cluster kept working. Now in `values.yaml`, asserted by the generator and `TestTemporalRenderedConfigIsHonoured`. |
| V-14 | **VERIFIED**, three findings | CLI 1.10.0 (in admin-tools 1.32.2): `namespace create --namespace shop-dev.adhar` accepted. `--data 'adhar.io/project-uid="<uid>"'` accepted, but **values are JSON**: describe returns `"adhar.io/project-uid": "\"<uid>\""` — T1's ownership check compares the JSON text. **There is no deprecate flag** (`namespace update` has none); deprecation is `UpdateNamespace` with `updateInfo.state: NAMESPACE_STATE_DEPRECATED` (HTTP `POST /api/v1/namespaces/<ns>/update` → 200). **A deprecated namespace still accepts `StartWorkflowExecution`** — revocation is the role removal, never the deprecation (D-23/T-20 rely on the former, which stands). `search-attribute create` with the same name and type twice → both "added"; with another type → "already exists and has different type Keyword". |
| V-24 | **VERIFIED** | The generator's assertions passed on the real render, and refused each of: `numHistoryShards` moved out of `server.config.persistence` (rendered the chart's 512), `audience` moved beside `authorization`, the permissions regex loosened, a second JWKS URI, `refreshInterval` dropped, SQL host verification off (`SQL_TLS_DISABLE_HOST_VERIFICATION: 'true'`). Output deterministic (two runs, `cmp`). |
| V-30 | **VERIFIED** | Started and signalled a run with a worker token; `workflow show -o json` → every event carries `"principal":{"type":"jwt","name":"<sub>"}` — the token's `sub` (a UUID for a service account), not a username. |

**P5 and P6 on Kyverno 1.20.0 (live, T0).** With the repo's Kyverno admission
controller on the Kind cluster, both policies reported `Ready` while their kinds did
not exist, and the fail-closed webhook (`vpol.validate.kyverno.svc-fail`) was
registered for exactly `temporalnamespaces, durableapprovals, durablerunactions,
durableruns`. After creating stand-in CRDs: a `TemporalNamespace` from the cluster
admin → denied ("may only be composed by the control plane"); a `DurableRun` naming
another actor → denied; one with an extra group → denied; one naming the caller
exactly → created. Both are on the DEC-4 fail-closed list
(`kyverno_failure_policy_test.go`), and `TestTemporalFailClosedPoliciesMatchOnlyTheirKinds`
pins that each matches only its own kinds, so a Kyverno outage blocks nothing else.

**V-9 consequence (design change, T1).** The `temporal-provisioner` holds
`temporal-system:admin` and **no Keycloak power**. The Keycloak half of §6.3 step 1
(namespace roles, their composites into container roles, `temporal-w-*` clients)
moves to the keycloak package's own reconciler, which already holds the realm
admin and runs every 5 minutes: the `TemporalNamespace` composition and the
`DurableWorker` composition emit a declarative request (a labelled ConfigMap in
`adhar-system`) and the `temporal` block of `configure.sh` reconciles it —
validating every name against the permissions regex and the reserved list,
granting only `<ns>:read` into container roles and only `<ns>:write` /
`<ns>.adhar:write` to `temporal-w-<ns>-*` clients, never `temporal-system:*`. A
worker client can carry its permissions as a hard-coded claim mapper
(`oidc-hardcoded-claim-mapper`, verified accepted by the frontend in the V-5 run)
instead of role mappings on a service-account user, which removes user-management
from the path entirely. Because a ConfigMap writer in `adhar-system` could then
request roles, T1 must admit those ConfigMaps only from Crossplane (a P6-style
fail-closed policy).

#### 13.3.2 T1 evidence (2026-12-03)

Throw-away Kind cluster `temporal-t1` (T0's approach: the package's real manifests, Secrets ESO would mint made by hand, Kyverno 1.20 from the repo chart, the REAL `keycloak-config.yaml` job and its temporal tenancy reconciler). The TemporalNamespace and DurableWorker compositions were rendered with `crossplane render` and their output applied as `provider-kubernetes`. The interpreter ran from a locally built platform image. Scripts and logs are in the lane scratchpad (`lanes2/T1/e2e/part*.log`). The cluster was deleted afterwards.

- **Admission and RBAC.** A `DurableRun` naming another actor was refused by P5. Creating one in another project's namespace was RBAC-forbidden. `spec` is immutable (CRD rule). A person cannot write `status`. A tenancy request ConfigMap written by the cluster admin was refused by the fail-closed request policy, while `provider-kubernetes` was admitted.
- **The interpreter, end to end.** The definition had a container step with outputs, an HTTP step from the tenant namespace, a 3-way fan-out (the parallel branch), an approval, a signal and a 20 s timer, then a step reading the first step's output, and `onExit`. It was started through a `DurableRun`, which settled `Done/Succeeded`.
  - Approval by a group the frozen run does not name: Refused.
  - Approval by `org-acme-admin`: Accepted. A second approval of the same node: Refused.
  - Signals with a payload failing the declared schema, or undeclared: Refused. A valid signal: Accepted, and the run moved on.
  - Self-approval under `forbidSelfApproval`: Refused.
  - Cancel while waiting for approval: `Cancelled`, and `onExit` ran.
  - Saga cancel: the compensation ran, then `onExit`.
  - Interpreter pod killed mid-step: ONE Job (user attempt 0) was adopted, and the run Succeeded.
  - Cancel mid-step: the step's Job was deleted.
- **Temporal authorisation.** Checked with real tokens (people's exchanged tokens, both interpreters', a `DurableWorker`'s) on `List`, `Start`, `PollWorkflowTaskQueue` and `RespondActivityTaskCompletedById`:
  - People read their own project's namespaces only and can never write.
  - Each interpreter writes only its own `<ns>` and `<ns>.adhar`.
  - The team worker writes `<ns>` and is refused all four calls in `<ns>.adhar` (T-5).
  - The org admin reads both projects.
- **Three defects found and fixed:**
  - The provisioner set `TEMPORAL_TLS_CA_PATH`, which CLI 1.10 ignores; it reads `TEMPORAL_TLS_SERVER_CA_CERT_PATH` (guard `TestTemporalCLIJobsUseEnvTheCLIReads`).
  - The output-wrapper init container copied the ~250 MB platform binary and was OOM-killed. There is now a separate ~12 MB `adhar-step` binary in the image.
  - The interpreter's token cache compared against Go's monotonic clock. After a host suspend it served an expired token ("Request unauthorized" for minutes). This is very likely T0's unexplained 6-minute soak failure (V-1). Tokens are now replaced a minute before their own `exp` on the wall clock (`TestInterpreterTokensFollowTheWallClock`).
- **V-7:** 6.7–11 events per activity (rc-2: 86 events, 10 activities). **V-8:** see the table. Provisioner Jobs completed (both Temporal namespaces and the search attributes) after up to 3 in-pod restarts on a freshly started server; the cause was not investigated.

**Footprint for Q-6 (local).** Idle, one CNPG instance, on Kind: the whole engine
uses about **0.1 CPU and 0.5 GiB** (0.4 CPU in the minutes after activity); at a
steady 40 activities/s, 0.57 CPU and 0.77 GiB;
requests sum to 0.48 CPU and 1.3 GiB plus the database's 0.1 CPU / 256 MiB per
instance (two in the package). Local stays **off by default** and `localSafe:
false` (the local bootstrap is CPU-bound and gains nothing from an idle engine);
it is a reasonable Marketplace opt-in on a 4-vCPU Kind node.


#### 13.3.3 T4 evidence: code-first requests (2026-12-07)

Throw-away Kind cluster `durable-t4` (kind v0.32, node v1.37.0; the same approach as T1: the package's real server, TLS, schema Job, CRDs, RBAC and Kyverno 1.20 policies; Keycloak in dev mode with the realm's `temporal-*` clients made by hand; the TemporalNamespace and DurableWorker compositions rendered with `crossplane render` and applied as composed). The worker was the `springboot-temporal-worker` template rendered as `orders` (its own Keycloak client, `dev:write` only), run from its `deploy/envs/dev` overlay with a 20 s cooling-off. Alice (team) started orders; Bob (org admin) approved. The cluster and images were deleted afterwards.

- A `DurableRun` whose input lacked `amount`: `Refused`/`InvalidRequest` against the declared `OrderRequest`. An order of 1500 (threshold 1000) reached `AWAITING_APPROVAL` with `AdharSubmitter = oidc:alice@example.com`.
- Alice's `DurableApproval` naming Bob: denied by P5 at admission. Alice approving her own order: `RejectedByWorkflow` — "the person who started this order (oidc:alice@example.com) cannot approve it". An undeclared update (`approveRefund`): `NotDeclared`, never sent. Editing a request's spec: "spec is immutable".
- Bob's approval: `Accepted`/`Recorded`, answer `CHARGING`; the order COMPLETED with `decidedBy: oidc:bob@example.com`. With its status wiped and the object re-delivered, the interpreter delivered it twice (`adhar_durable_requests_total{kind="durableapprovals",outcome="accepted"} 2`) and the history holds ONE `WorkflowExecutionUpdateAccepted`, update id = the object's uid, args `{actor: bob + groups, decision: approve, comment}`. A second approval object: `RejectedByWorkflow` ("not waiting … COOLING_OFF").
- Signals: undeclared `launchMissiles` → `NotDeclared`; `cancelOrder {reason: 7}` → `InvalidRequest`; `cancelOrder {reason: "changed my mind"}` → delivered, identity naming Alice; the order ended CANCELLED after `ReserveInventory` → `ReleaseInventory` (compensation).
- `DurableRunAction cancel` while waiting for approval: `RequestCancel` with the request's cause and identity; `ReleaseInventory` ran, the run closed `CANCELED`, the `DurableRun` settled `Done`/`Cancelled`.
- Canvas → code (the template's `orders-smoke`, now `orderId: "{{workflow.parameters.orderId}}"`), started with `parameters: {orderId: t4-canvas-1}`: the code run's recorded input was `{orderId: "t4-canvas-1", amount: 1, quantity: 1, …}` (numbers kept as numbers) and it COMPLETED.

---

## 14. Phased implementation plan

```
(Kyverno migration, tenancy fixes incl. egress land) ─► T0 ─► T1 ─┬─► T2 ─► T3-C ─► T5 ─► T6
                                                                   └─► T4 (kit + templates; needs T1's XRDs)
T3-B (builder UX, both engines) ── placed in the queue by the user (Q-8); not started before
```

**Where each phase stands (checked against the trees on 2026-12-08).**

| Phase | State | Evidence |
|---|---|---|
| T0 | Built; checks passed on Kind (§13.3.1) | `application/temporal` (chart 1.8.0, server 1.32.2, generator with the rendered-config assertion), `manifests/platform/{db,schema-job,tls,networkpolicy,archive,ui-proxy,keycloak-clients,metrics,rules,…}.yaml`, `policy-tests/`, `temporal_package_test.go`. T0-7 is **done** (2026-12-10): the `TemporalNamespace`/`DurableWorker` health checks are in `hack/argocd/values*.yaml` AND in both generated `resources/argocd/install{,-ha}.yaml` (regenerated with `generate-manifests.sh`); `TestEveryArgoCDHealthCheckReachesBothRenderings` fails if a values check is missing from, or differs in, its rendering. T0-10 is **superseded**: the element is `enabled: "true"` in both appsets (below). |
| T1 | Built; accepted on Kind (§13.3.2) | `platform/workflows/durable/**`, `platform/workflows/steps/**`, `cmd/workflow/interpreter.go` (`interpreter`, `lint`), `cmd/adhar-step`, XRDs and compositions `temporalnamespace` and `durableworker`, the Project composition composing `TemporalNamespace`, CRDs `DurableWorkflow`/`DurableRun`/`DurableApproval`/`DurableRunAction`. **Not met:** acceptance 8 (scale to zero, live: V-28; trigger corrected 2026-12-10), V-28/V-29 live. **Built 2026-12-10, not live-accepted:** acceptance 7 — the replay corpus `platform/workflows/durable/testdata/histories/v0.1.83/` (10 scenarios recorded on an in-process dev server, `TestRecordReplayCorpus`) with `TestInterpreterReplaysEveryReleasedHistory`/`TestTighterRulesDoNotBreakRecordedRuns`, mutation-tested; continue-as-new behind `GetVersion("adhar.continue-as-new")` (`durable/continueasnew.go`, `TestContinueAsNewCarriesTheSnapshot`, `TestContinueAsNewIsBehindItsVersionGate`; only the entrypoint DAG continues as new, never a nested one); V-23 verified offline. **Live on EKS 1.37 (2026-12-10, released v0.1.83):** criterion 3 (container, script, HTTP, timer, fan-out, approval refused to an unlisted identity, a late group and the requester, onExit), 5 (revocation removed the roles and clients two reconciles after the probe project went; the sweeper deprecated its 8 namespaces; T-19 refused `temporal-system`; T-11 refused the recreated project), 6 (P6 refused cluster-admin and the Argo CD identity) and 7 pass; P5 refused a forged actor. **Failed live, fixed in the tree:** criterion 4 — killing the interpreter mid-step deleted the step's Job and ran it twice (the step activity read the worker-stop cancel as a run cancel; `workerStopping`, `worker_stop_test.go`); needs the platform image release. Criterion 8: the KEDA backlog query named `adhar-interpreter` and `dev.adhar`, which the server's Prometheus reporter sanitises to `adhar_interpreter` and `dev_adhar` (fixed with the scorecard join); `adhar_durable_activities_running` and the request metrics need the release. Criteria 1–2 need two real Keycloak users. |
| T2 | Built, not live-accepted (CLI and console 2026-12-10) | Console: Develop → Workers (`DurableWorker` views, console `485ec2a`, 2026-12-07) and refusal notifications for the request kinds (`server/events/durable-sources.ts`). **CLI built 2026-12-10, not live-accepted (T2-1):** `platform/workflows/bff.go` (read-only client of the §8.9 routes, `TestTemporalBFFClientHasNoMutatingMethod`) and `cmd/workflow/temporal_{engine,runs,actions}.go`: `--engine` on list/get/watch/submit/approve/reject/terminate/resubmit and on `schedule list` (the `cron` verb, whose alias is `schedule`), inferred from a `temporal:NS/SCOPE/WID[/RID]` reference or `--from durable/NAME`; new history, query, signal, cancel (Argo: stop), reset, requests list, worker list, schedule get/trigger. Writes are request objects with `spec.actor` from `SelfSubjectReview` of the kubeconfig (never `--token`'s identity, or P5 refuses); reads go to the console with the platform token. `cmd/workflow/temporal_test.go`, 7 mutations killed. **Console T2-C1…C6 built 2026-12-10, not live-accepted:** the §8.9 read routes (`apps/console/app/server/workflows/temporal{,-authz,-history,-handler}.ts`, `bearer.ts`: token exchange aud `temporal` cached ≤ 60 s per subject, CLI bearer aud `adhar-console` + azp `adhar-cli`, one SSAR per route, `adhar.io/temporal-namespace` label check, one upstream long-poll per run fanned out at 2 Hz with per-viewer re-auth every 60 s; V-18 = DEFAULT mode + `reportStats`, V-26 = the session never carries the Keycloak token, both by code evidence; V-31 unit-tested, live unverified); the Workflows module's Engine facet, Temporal runs/overview/history, the run view fed from history by activity id (Graph, History, Timeline, Inputs & outputs, Queries, YAML; Cancel / Signal / Retry / Terminate / Reset / Approve as `DurableRun*` request objects created as the user with `spec.actor` from SelfSubjectReview), the catalogue's durable section and an Approvals page (`?section=workflow-approvals`, no tab yet); the Keycloak container-role mapping on team/org creation plus a one-time backfill (T2-C6); T2-C5 guards (`tool-registry_test.ts`, `temporal_ui_contract_test.ts`). ~60 console tests, 49 mutations killed. **The three leftovers, built 2026-12-10, not live-accepted (lane t2c):** (1) **Logs tab** on the run view, for both kinds of run (`views/temporal-logs-tab.tsx`, `data/temporal-logs.ts`): step attempts come from history (activity types `adhar.step.job`/`.argo`/`.codeworkflow`), the attempt's pod is found by the labels `BuildJob` stamps (`adhar.io/durable-run|node|attempt` = `ShortHash` of the workflow id / the activity id without `@N` / the user attempt), and the pods are LISTED and the log STREAMED through the gateway as the person (`kube.list`, `useLogStream`, `get pods/log` asked first) — the Develop → Batch path, no BFF route, no console credential; after the Job's one-hour TTL the tab says the pod is gone and links Loki through Grafana Explore pinned to `{namespace, pod=~"<JobName>-.*"}` (a link, not the Argo run view's server-side Loki fallback — drift, below); a delegation step opens its `da-…` Argo run; a code workflow, and a canvas step that starts one, says it has no pod. Hash vectors pinned in `temporal-logs_test.ts` (sha256 computed independently). (2) **Approvals tab**: the registry entry itself landed with the integration lane (`batch-workflows-sections.ts`, L-c1-0); it now carries `capability: 'temporal'` and the page frame (`apps/console/app/components/batch-workflows-page.tsx`) shows it only when `GET /api/workflows/temporal/capabilities` answers `installed: true` (unknown hides; the active tab always shows) — `nav-workflows-capability_test.ts`. (3) **Console Deployment** (adhar `core/adhar-console/manifests/install.yaml`): `TEMPORAL_HTTP_URL=https://temporal-frontend.adhar-system.svc.cluster.local:7243` (the descriptor's `httpAddress`), `TEMPORAL_CA_FILE=/etc/adhar/temporal-ca/ca.crt`, and Secret `temporal-frontend-ca` (`ca.crt` only) mounted read-only, `optional: true`; guard `TestTheConsoleReachesTheTemporalFrontend` (`console_temporal_wiring_test.go`: env names pinned from the console's `temporal.ts`, the URL equals the descriptor, the Service port targets `http`, the host is a SAN of `temporal-frontend`, the frontend's CiliumNetworkPolicy admits `app: console` on that port, the volume is the ca.crt-only ExternalSecret target, optional, readOnly, no subPath). Found while wiring it: the BFF cached a MISSING CA file for the life of the process, so with an optional mount a console started before the temporal package failed every read with "unknown authority" until restarted — `caClientCache` now looks again every 30 s and re-reads a present CA every 10 min (`temporal_test.ts`). Tests: console `deno task test` 2523 passed, BFF workflows 221 passed; adhar `go test -run 'Console|Temporal|EnvFrom|Probe|Secret'` ok; 31 mutations killed (Logs 11, tab 6, Deployment guard 9, CA cache 5). Live: a console release, the package push, then on a Temporal-enabled cluster: the Logs tab of a running and of a >1 h old canvas step, an Argo delegation step, a code run; the Approvals tab absent on a cluster with the package off. |
| T3 | T3-1 built 2026-12-10, not live-accepted; T3-C built 2026-12-10, not live-accepted | **T3-1:** `validate-v1.json` grew from 20 to 104 vectors: one for every error `validate.go` can raise and for every Argo-only field of §7.2 (`TestEveryValidatorRuleHasASharedVector` reads the `errf` calls from the source, `TestEveryArgoOnlyFieldHasASharedVector`; both mutation-tested), and the console's `validate_test.ts` (T3-C2) is held to all of them. Convert is `durable/convert.go` (`ArgoToDurable`/`DurableToArgo`: the common subset converts unchanged and round-trips JSON-equal over every valid vector; Argo-only and Temporal-only fields are refused by path and never dropped; an Argo `when` is refused, not translated; stated differences are notes) behind `adhar workflow durable list|get|lint|convert` (`cmd/workflow/temporal_durable.go`). `durable publish` is not built: `template publish` is the Git path for both kinds. **T3-C (console, lane t3c, 2026-12-10): built, not live-accepted.** **T3-C1:** `EngineAdapter` (`model/engine.ts`) gained `fields(node, catalogue)` / `workflowFields()`, and `ApplyOptions.palette` is authoritative: an engine's palette REPLACES Argo's in `addNode`, so an Argo-only entry cannot be dropped on a durable document. No Argo behaviour change; the Argo designer suite is green. **T3-C2:** `model/temporal/{go,cel,spec,validate,convert}.ts` are the TS twins of `durable/validate.go` / `convert.go`. (1) `validate_test.ts` passes ALL 126 vectors of `validate-v1.json` plus the 2 spec-hash vectors; the vendored copy is checked byte for byte against this repo's copy when the checkout is beside it. (2) `go_verdicts_test.ts` holds 103 more documents, 170 `when` and 12 `successCondition` expressions whose verdicts were RECORDED from the Go code (`go test -overlay`, nothing added here). The verdicts agree on every one, and the messages agree word for word except two ANTLR wordings. (3) `convert_test.ts` ports every `convert_test.go` case. The designer model is `model/temporal/{palette,project,adapter,starters,draft}.ts`. The durable palette offers only what contract 1 accepts: container job, HTTP, approval, signal (it declares `spec.signals` once), durable timer, child workflow, code workflow, For each, sub-flow, exit handler and Argo delegation. For each passes `{{item}}` as an argument, because a step template reads only its inputs. The projection retags kinds and draws a compensate badge. Quick fixes remove an Argo-only or unknown field, drop an unknown dependency, default the requests and declare a signal. Three starters validate clean. The INV-T9 corpus `model/corpus/temporal/*` has one case per §7.2 stated difference plus unknown fields: the bytes are kept, every edit and its inverse restores content and comments, and unknown fields survive and are named. **T3-C3:** (1) `views/designer.tsx`: an engine choice among the INSTALLED engines; `?kind=DurableWorkflow` deep links; drafts filtered by engine; autosave key `<name>.durable`; Convert to Temporal… / Convert to Argo…. (2) New `views/convert-dialog.tsx` shows the `convertDocument` report: what is refused (by path, never dropped; an Argo `when` is refused), what "converts, but the durable engine would refuse it", the notes, and a line diff. Convert stays disabled while anything is refused, and applying it is one undo step. (3) Temporal fields in `canvas/{palette,inspector}.tsx` and `field-ops.ts`; `yaml-value` is read and written as YAML 1.1, the API server's reading. (4) `views/test-run-dialog.tsx` adds `durableTestRun`: `SelfSubjectReview` → `<name>-draft-<slug>` with the draft label and a 7-day expiry → refuse a non-draft object of that name → server-side apply as the user (a dry run for Check) → the spec hash of the STORED `.spec`, the one the interpreter hashes → a `DurableRun` through `data/requests.ts`. (5) `apps/console/app/server/workflows/drafts.ts` adds `stampDraft({kind: 'DurableWorkflow'})` and `durableRunManifest`, parity-tested against the browser's `prepareDurableTestRun` and `buildDurableRun`. Evidence: console `deno task test` 2554 passed, BFF workflows 222 passed, `deno check` and `deno lint` clean on the touched files; ~40 mutations killed (two non-guards were found and dropped). Deviations are in the t3c drift block below. **Level C built 2026-12-10 (lead):** `adhar workflow interpreter lint-server` (`cmd/workflow/lint_server.go`, all 126 shared vectors through HTTP) in Deployment `adhar-interpreter-lint` (`manifests/platform/interpreter-lint.yaml.tmpl`: no ServiceAccount token, no env or volumes, Cilium admits only the console and allows no egress), `TEMPORAL_LINT_URL` on the console, and the designer calls it for DurableWorkflows (`lintDurable`; 503 `lint_unavailable` is no verdict). Guards `TestTheInterpreterLintEndpointHoldsNothing`, `TestLintServerAgreesWithEverySharedVector`, console `temporal-lint_test.ts`. |
| T4 | Built, not live-accepted (kit and templates 2026-12-10) | T4-1, T4-2 (`codefirst.go`, `codeinput_test.go`). **T4-K1** `adhar-kit-temporal` (BOM imports `temporal-bom` 1.41.1): `verify` 82 tests, 92.7% instructions, 9 mutations killed; it also carries **T5-K1** `AdharDurableWorkflows.start` (15 WireMock tests, canonical JSON checked against `validate-v1.json` and a Go vector). **T4-K2** `adhar-kit-test-commons` (`@AdharTemporalTest`, `HistoryReplayer`, `temporal-testing` provided and optional): 303 tests, 5 mutations killed. **T4-T1** `springboot-temporal-worker` now builds on the kit (its own `io.adhar.service.temporal` classes deleted): rendered `mvn verify` green including `PlatformAuthIT` against a real `temporalio/server:1.32.2` with TLS + JWT through the kit, and the replay test fails on a deliberate non-deterministic edit. **T4-T2** `springboot-web-service` option `withTemporal` (client-mode `DurableWorker`, `start-workers false`): rendered `mvn verify` and `kubectl kustomize` of dev/prod green, 7 template-test mutations killed. Needs the kit 0.1.0 republished to Nexus BEFORE the templates mirror is pushed. Live: a scaffolded worker in a Temporal-enabled project's dev, and a `withTemporal` service starting a `DurableRun`. |
| T5 | T5-1, T5-2, T5-3 (publisher), T5-4 built 2026-12-10, not live-accepted; the wait-for-event node declined (user, 2026-12-10) | **T5-1:** `durable/schedules.go` — the declaration format (`calendar`/`cron`/`interval`, `timezone`, `overlap`, `catchupWindow`, `jitter`, `paused`, `parameters`; keys compared exactly), validated by `Validate` (13 new shared vectors), and the interpreter's reconcile loop (`RunScheduleReconciler`, from the watcher, every minute): creates missing `adhar-<definition>-<schedule>` schedules, updates one when its definition's spec hash changes (recorded in the schedule's note, since a schedule's memo cannot be updated), deletes undeclared ones, leaves the schedules of a definition that no longer validates in place so the failure is alerted rather than silent, and reconciles neither of two colliding ids. The start activity verifies a firing with `DescribeSchedule` (action, definition and id must match, the current definition must declare it; parameters from that declaration); refusals feed `DurableScheduleDefinitionChanged` (temporal `rules.yaml`). `TestScheduleProvenanceIsVerified` now tests verification instead of blanket refusal; 9 mutations killed. Limitation: an interpreter scaled to zero applies a changed declaration at its next wake. **T5-2** built 2026-12-10, not live-accepted: `adhar.step.argo` — a DAG task whose `templateRef` names a WorkflowTemplate (a ClusterWorkflowTemplate with `clusterScope`) other than the `adhar-steps` catalogue is delegated: `steps/argo.go` (no Kubernetes client: the package is the step binary's body) builds a run-form-only Workflow (`workflowTemplateRef` + `entrypoint` + sorted `arguments`, labelled `adhar.io/launched-by-durable`, the durable submitter in an annotation), create-or-get by a name from run and node, adopt only its own, wait with heartbeats, outputs from the root node then global outputs (bounded), Failed→`StepFailed`, Error→`StepErrored`, no Argo→`InvalidStep`, cancel→`spec.shutdown: Stop` (never delete/Terminate). One delegated attempt (V-16 refuted, §13.3). Validator: catalogue steps other than approval stay refused; delegation names/entrypoint/argument values checked; `compensate` on an approval, a code workflow or a workflowRef is now refused (it never ran) and works on a delegation; 9 new shared vectors (126). Interpreter Role + provider-kubernetes grant: `argoproj.io workflows [create, get, patch]`. `adhar workflow submit --engine temporal --parameters-json` for the `durable-run` catalogue step, shipped in `adhar-steps` on 2026-12-10 with `durableworkflows [get]` / `durableruns [create, get]` on `adhar-workflow-launcher` (`TestPlatformStepsDurableRunRunsTheCLIContract`, `TestSubmitAcceptsTheDurableRunStepsFlags`; the console palette offers it as a platform step). 20 mutations killed (one equivalent mutant removed by simplifying the code). **T5-3** built 2026-12-10 (publisher), not live-accepted: `durable/events.go` — the interpreter publishes `io.adhar.workflow.run.{started,succeeded,failed,cancelled}` and `approval.{requested,decided}` (`engine: temporal`, topic `adhar.workflow`, subject `<ns>/<wid>/<rid>[/<node>]`, id `sha256(rid:node:transition)[0:32]`, `time` = the workflow clock) from workflow code through a `workflow.Context` value set by `NewWorker` — never while replaying and adding nothing to history, so every recorded history replays unchanged (`TestReplayPublishesNothing`); a continued segment does not re-announce its start; `run.terminated` comes from the watcher when it carries out a terminate action (Terminate runs no workflow code). The composed interpreter gets `ADHAR_EVENTS_BRIDGE_URL` and an egress rule to the bridge. 8 mutations killed. The `source` is `/adhar/unknown/durable-interpreter/<ns>` until the composition can hand the interpreter the platform host (`ADHAR_PLATFORM_HOST`; the TemporalNamespace XR does not carry it). **The `wait for event` node is NOT built**: with the shipped pieces an event STARTS a durable run (a team `WorkflowEventBinding` on the 0026 relay, discriminator `adhar-bus`, whose template runs the `adhar-steps/durable-run` step), and a running definition can wait on a declared `signal` that a binding's template sends with `adhar workflow signal`. A native `adhar.event.<type>` node needs a contract addition (shared vectors + console), a search attribute listing awaited types, and a consumer that survives scale-to-zero (a per-namespace bridge consumer group, or a KEDA Kafka trigger), so it is left for a decision rather than half-built. **T5-4** built 2026-12-10, not live-accepted (merge into the scorer pending): `adhar-scorecards/manifests/temporal-signals.yaml` — a CronJob of its own (`adhar-scorecard-temporal`, :25/:55, read-only RBAC on the durable kinds and namespaces, no Temporal credential) writes ConfigMap `adhar-scorecards-temporal` with seven signals per namespace in the scorer's shape: `durable_failure_ratio` (server `workflow_failed+workflow_timeout` over closed runs in 7 days ≤ 5%), `durable_nondeterminism` (no `NonDeterminismError` in the workers' SDK metrics in 7 days), `durable_steps_bounded`, `durable_schedules_active` (none paused > 7 days), `durable_no_terminate` (prod only, 30 days), `durable_worker_metrics` (`up` on each DurableWorker's PodMonitor job) and `durable_compensation` (a definition with http steps or Argo delegations compensates). A namespace with no Temporal gets no entry ("null, never 0"); a Prometheus outage makes the Prometheus signals not applicable. `TestTemporalScorecardSignals{,WithoutPrometheus}` run the script against stub `kubectl`/`curl`; 7 mutations killed. The scorer (`scorer-cronjob.yaml`, another lane's) still has to append `byNs[<environment namespace>]` to each environment's signals. |
| T5 (console: T5-C1) | Built, not live-accepted (2026-12-10) | Console `modules/platform/src/workflows/views/schedules.tsx` (one table, engine column), `data/cron.ts` (`readScheduleDecl`, `describeScheduleDecl`, `nextDeclFires`: cron, calendar and epoch-anchored interval previews in the declared zone), `data/schedules.ts` (`temporalRows`, `triggerNowStart`), `data/temporal-catalog.ts` (`scheduleDecls`). Temporal rows are read-only and come from the `DurableWorkflow` declaration as the user reads it through the gateway (named `adhar-<definition>-<schedule>`, as `ScheduleID` names them); **Trigger now** creates a `DurableRun` pinned to the definition's `adhar.io/spec-hash` with the schedule's parameters, and is not offered when the definition has no hash. **Server state built 2026-12-10, not live-accepted (lane t2c):** the page also reads the Temporal server's own schedules in each Temporal namespace in scope (`GET /:ns/schedules` as the user, every page up to five, refreshed every 60 s; `data/schedules.ts` `loadServerSchedules`, `withServerSchedules`): a declared row shows the server's next action (or "paused") and its most recent action as Last run, and its drawer shows state, next, last (opening that run) and the spec hash the schedule was rendered from (its note, `adhar.io/spec-hash=`). Flags: **not on the server** (declared, absent — it does not fire), **not declared** (on the server, nothing declares it — its own read-only row; it fires until the interpreter's next pass deletes it), **older version** (the server's spec hash differs from the definition's). A namespace whose list fails or was read only in part is not judged and says so. Tests: `data/schedules_test.ts` (+3), `data/schedules-server_test.ts` (4); 13 mutations killed. Live: a definition with two schedules on a Temporal-enabled cluster, then one removed from the definition with the interpreter scaled to zero (expect "not declared"), then restored. |
| T5 (console: T5-C2) | Built, not live-accepted (2026-12-10) | Console `apps/console/app/server/bus-consumer.ts` (started by the workflow recorder when `ADHAR_EVENTS_BRIDGE_URL` is set): a Strimzi-bridge consumer (`adhar-console-approvals`, `json` format, latest offset, manual commit after each batch) on `adhar.workflow` that turns `io.adhar.workflow.approval.requested` with `engine: temporal` into a Notification Center entry keyed by the event id. The audience is decided from the event's NAMESPACE (subject and `data.namespace` must agree): the namespace's organisation is the tenant; named approvers resolve to Keycloak users, and when none resolve nothing is sent; no approvers named = the namespace's team group `ws-team-<org>.<team>`, else the organisation. Argo approvals stay the recorder's. Also built for the CLI (`platform/workflows/bff.go`): run id `latest`, a `runs` summary beside `executions`, a numeric count, `?pageToken` on history, per-event SSE framing for bearer callers (`data:` per HistoryEvent, `event: end` / `event: error`), schedules with `paused`/`nextActionTime`/`recentAction` lifted, `since` as a window (`7d`). Tests: `bus-consumer_test.ts` 5 (20 mutations killed), `temporal_cli_contract_test.ts` 8 (15 killed). |
| T6 | Partly built 2026-12-10, not live-accepted: T6-4 (interpreter), T6-5, T6-8, T6-11, T6-12 (runbook), T6-13 (interpreters; workers moot under T6-15), T6-15 (workers; the interpreter keeps its secret); T6-2 refused by the pinned server | **T6-4 (2026-12-10, t6p):** the interpreter registers as a version of Worker Deployment `adhar-interpreter` in `<ns>.adhar` with `DefaultVersioningBehavior: Pinned` (`durable/versioning.go`, `ADHAR_TEMPORAL_DEPLOYMENT_NAME` / `ADHAR_TEMPORAL_BUILD_ID` / `ADHAR_INTERPRETER_ROLE`), and the current build makes itself Current once it polls (`SetWorkerDeploymentCurrentVersion` is namespace Write at 1.32.2, `common/api/metadata.go:169`, which its own client holds; no admin identity). The TemporalNamespace composition derives the build id from the platform image, keeps the previously observed build as `interp-<h>-<b8>` (role draining: worker only, no watcher, never promotes; its own pod name so no selector overlaps) and removes it only when Job `tns-<h>-drained-<b8>` — the interpreter's own client, `temporal worker deployment describe-version` (CLI 1.10.0 in admin-tools 1.32.2) every 5 min — sees `drained`, `inactive` or "Worker Deployment Version not found"; errors and `draining`/`current` wait. Rollback keeps the newer build draining; an interpreter composed before versioning is unversioned and needs no drain. Server defaults suffice (`system.enableDeploymentVersions` and `frontend.workerVersioningWorkflowAPIs` default true at 1.32.2; old drained versions are deleted by the server at `matching.maxVersionsInDeployment` 100). GetVersion and the replay corpus stay (§7.9): they govern changes inside one build. Guards: `TestInterpreterWorkerIsPinnedToItsBuild`, `TestTheInterpreterMakesItsBuildCurrentOnlyOnceItPolls`, `TestADrainingInterpreterNeitherWatchesNorPromotes`, `TestInterpreterVersioningRefusesWhatTheServerRefuses` (durable), `TestTheInterpreterRegistersItsBuildAndPinsRuns`, `TestAPreviousInterpreterBuildDrainsBeforeItGoes`, `TestTheDrainCheckSucceedsOnlyWhenNothingIsPinned` (fake CLI + Keycloak), `TestTheInterpreterUpgradeRendersWithCrossplane` (`crossplane render` with an observed 0.1.75 interpreter); 21 mutations killed. Cost, as D-20 predicted: one extra pod (and one 10m drain-check pod) per namespace per build still draining, for as long as the longest pinned run, continue-as-new included. Not live-verified (V-34). **T6-2 (2026-12-10, t6p): not built — the pinned server refuses it.** Temporal 1.32.2 validates the persistence config at start-up (`temporal/server_options.go:133` → `common/config/persistence.go:44-70`) and rejects `visibilityStore` SQL with `secondaryVisibilityStore` Elasticsearch: "cannot set visibilityStore and secondaryVisibilityStore with different datastore types"; upstream main (2026-12-10) and 1.32.3 are the same. Dual visibility exists only SQL→SQL and ES→ES, so an OpenSearch secondary over the SQL store would crash-loop every server pod (V-33). `TestTemporalVisibilityStoresAreOnesTheServerAccepts` (krusty build of `manifests/platform` and `manifests/ha`, upstream's rule as a function; 3 mutations killed) keeps every profile on SQL visibility (D-8) and refuses a mixed pair or dual-write against no secondary store. Moving production to OpenSearch is a cut-over, not a dual write: OpenSearch as the PRIMARY store on a cluster's first install (like the shard count), or a migration to a new cluster; neither is designed. **T6-5:** `temporal/manifests/ha/` — `../platform` plus two replicas, a hostname spread and a PodDisruptionBudget (maxUnavailable 1) for frontend, internal-frontend, history, matching and the system worker; the UI stays at one; the generated base is untouched (`TestTheTemporalHAProfileRunsEveryServerServiceTwice`, krusty build; 6 mutations killed). The production element points at it since 2026-12-10 (`adhar-appset-production.yaml` and `environments/prod/config.yaml`; local stays on `manifests/platform`; `TestProductionRunsTemporalFromItsHAOverlay`). **T6-11:** `temporal/manifests/platform/token-size.yaml` — nothing on the path publishes a token's size, so an hourly Job rebuilds every person's `permissions` claim from the TemporalNamespace XRs and `keycloak-directory` with the tenancy reconciler's mapping, estimates the encoded token and fails when one exceeds `MAX_TOKEN_BYTES` (8 KiB, a stand-in until the console → frontend limit is measured) or its inputs cannot be read; `TemporalTokenSizeCheckFailing` fires on 3 hours without a pass (8 mutations killed). **T6-12:** the README runbook (freeze sync + pause the `Database` XR, on-demand backup, stop writers, recreate the CNPG Cluster with `bootstrap.recovery` + `recoveryTarget` and a new `serverName`, restart, re-run provisioner Jobs of namespaces created after T) and the effects table; `TestARunLostToARestoreSettlesAsFailed` pins that a DurableRun whose execution the restore removed settles Failed and is not re-started. **Drill, database half, run 2026-12-10** on AWS compute (v0.1.83): PITR to T removed the post-T execution and the post-T signal and kept everything before; 225 s unavailable, recovery 1 min 52 s. It found that a hand-re-created Cluster wedges the XR (`Synced=False`: on unpause the composition re-applied `initdb` beside the recovery and CNPG refused two bootstrap methods), so the `Database` XRD and `local-cnpg` now take `restore: {targetTime, fromServerName, serverName}` (`database_restore_test.go`, 10 mutations killed; `crossplane render` and a CNPG webhook dry-run pass), and the runbook freezes with a sync window (the ApplicationSet regenerates `syncPolicy`) and stops the servers by name (`airbyte-temporal` shares the name label). The interpreter half waits for a release. **T6-13:** interpreters only. `adhar-credential-rotation/manifests/temporal-client-rotation.yaml` (monthly) writes `clientSecretNext`/`clientSecretPrevious`, waits for kubelet, then `clientSecret`; it holds no Keycloak credential and may patch only the Secrets each TemporalNamespace grants it by name (`interp-secret-rotation-role`); the keycloak reconciler moves the client within five minutes; the interpreter mounts the whole Secret and tries clientSecret, next, previous and the last secret that worked on each refresh (401 only), and serves its cached token until its own `exp` when a refresh fails, so no restart and no window (`TestInterpreterSurvivesAClientSecretRotation`, `rotation_test.go`; 11 mutations killed, one equivalent). Workers are not rotated: their client is the team's code, which must read the secret per token first. **T6-8 (2026-12-10, t6k): Keycloak serves in-cluster HTTPS on 8443 beside HTTP 8080.** The edge Gateway and every client not deliberately moved stay on 8080, so SSO is unchanged. `keycloak/manifests/internal-tls.yaml` (no platform CA existed to reuse; the only CA Issuers were Temporal's and kargo's, each private to its package): a selfSigned Issuer (wave 6) → CA Certificate `keycloak-internal-ca` (10 y) + CA Issuer (7) → serving Certificate `keycloak-internal-tls` (ECDSA P-256 PKCS#8, 90 d / renew 30 d, the four in-cluster names, wave 8, Ready before the wave-10 Deployment) → ExternalSecret `keycloak-internal-ca` (wave 9) publishing `ca.crt` ONLY, so a consumer can trust the server without reading its key. `keycloak.conf` adds `https-port=8443` with the PEM pair, `https-certificates-reload-period=1h` (cert-manager's renewal is picked up without a restart) and **`http-management-scheme=http`**: Keycloak 26.8.2's default `inherited` would put management port 9000 on TLS as soon as HTTPS is configured, and every probe is plain http on 9000. The serving volume is NOT optional (Keycloak must not start silently without the listener). Service port `https` 8443; the keycloak package now depends on cert-manager. Temporal: `keySourceURIs` = `https://keycloak.adhar-system.svc.cluster.local:8443/realms/adhar/protocol/openid-connect/certs`; the five server Deployments mount `keycloak-internal-ca` (not optional: Go loads its roots once) and set `SSL_CERT_DIR=/etc/ssl/certs:/etc/adhar/keycloak-ca`. Go's `SSL_CERT_DIR` ADDS to the image's roots, while `SSL_CERT_FILE` would REPLACE them (the trust-set trap). `generate-manifests.sh` asserts all of it and refuses to write a mismatch (4 generator mutants killed); `temporal-server-egress` reaches Keycloak on 8443 only. Guards `TestKeycloakServesInClusterHTTPSBesideTheEdgeListener`, `TestTemporalVerifiesItsJWKSAgainstKeycloaksCA`, `TestTemporalTrustsOnlyThePlatformRealm` (now https; 3 mutants killed). Still on http 8080 by choice, each needing the CA mounted the same way: the interpreter, sweeper and console token calls, and the workers' token URL. **T6-15 (2026-12-10, t6k): built. Federated client authentication IS supported in 26.8.2**, verified in the source at tag 26.8.2 and on a throw-away Kind cluster with `quay.io/keycloak/keycloak:26.8.2`. The building blocks are identity provider `providerId: kubernetes` (feature `kubernetes-service-accounts`, which needs `client-auth-federated`; both on by default since 26.6.0) and clients with `clientAuthenticatorType: federated-jwt` and attributes `jwt.credential.issuer` (= the provider alias) / `jwt.credential.sub`. Keycloak finds the client by the assertion's issuer → provider, then by (alias, sub). The assertion's `aud` must equal the realm's issuer AS KEYCLOAK COMPUTES IT, i.e. the public `https://keycloak.<host>/realms/adhar` (a Service-URL audience gets "Invalid token audience"). The keycloak reconciler (`temporal-tenancy.yaml`, block `federated client authentication`) creates provider `kubernetes` once with `issuerDiscoveryUrl: https://kubernetes.default.svc`. Keycloak resolves and persists the issuer and JWKS itself, using its own ServiceAccount token (`ServiceAccount keycloak` + ClusterRoleBinding to `system:service-account-issuer-discovery`, added here) and the cluster CA (`truststore-kubernetes-enabled`, default true), so nothing is per cloud. The provider is re-saved only when the discovery URL differs, and a foreign provider under the alias is left alone. A realm created before 26.6 has no `federated-jwt` in its built-in `clients` flow, NO Keycloak migration adds one, and a built-in flow refuses edits. So the reconciler copies the bound flow to `adhar clients`, adds the execution (created DISABLED), sets it ALTERNATIVE and binds the copy, once. For each worker whose request carries `serviceAccount`, it registers a SECOND client `temporal-w-<ns>.<worker>` (a client has ONE authenticator, so the secret client stays as the fallback), bound to `system:serviceaccount:<ns>:temporal-w-<worker>`. The subject is DERIVED from namespace and worker, and the request may only confirm it (any other value is refused). The client gets the same `["<ns>:write"]` mapper and 300 s lifespan. When the provider or the flow cannot be set up, the client is deferred, never removed. The DurableWorker composition composes `ServiceAccount temporal-w-<name>` (`automountServiceAccountToken: false`) and adds `serviceAccount` to the request. It also adds `ADHAR_TEMPORAL_OIDC_{SERVICE_ACCOUNT,CLIENT_ASSERTION_FILE,CLIENT_ASSERTION_AUDIENCE}`, reading the audience from ConfigMap `adhar-system/keycloak-realm` (published by the keycloak package and rewritten per host by stageStack; compositions are not staged), and opens 8443 beside 8080 to Keycloak. The kit (`adhar-kit-temporal`, 0.1.0) sends the projected token as a jwt-bearer `client_assertion` with no client id, re-reads it on every refresh, and falls back to the secret client while the file is absent or refused. 9 kit mutants: 8 killed, 1 equivalent (Spring's relaxed binding already maps the env var). Spike facts: (1) a 7200 s assertion was ACCEPTED although the documented maximum is 3600 s (deployments should still use ≤ 3600); (2) a federated client's generated secret is refused (`invalid_client`); (3) another ServiceAccount's token is refused; (4) a token is issued over http and https alike, with or without `client_id`; (5) a legacy realm was repaired by the real reconciler functions, and a second run changed nothing. **Deviation:** the composition cannot mount the projected token, because it does not own the app's Deployment. A worker therefore uses it only once its Deployment runs as `temporal-w-<name>` and mounts a `serviceAccountToken` volume (audience = the realm issuer, ≤ 3600 s, at `/var/run/secrets/adhar/keycloak/token`). That is a templates-repo change, not made here. The interpreter keeps its secret client (its auth is Go code in `platform/workflows/durable`, out of this item's scope). Guards `TestServiceAccountWorkerClientsAuthenticateWithTheirOwnToken`, `TestAServiceAccountClientBindsOnlyTheWorkersOwnServiceAccount`, `TestAServiceAccountClientWaitsForTheIdentityProvider`, `TestALegacyRealmGetsFederatedClientAuthentication`, `TestDurableWorkerHasItsOwnWorkloadIdentity` (29 Go/shell mutants killed across T6-8 and T6-15). Found on the way and NOT fixed (pre-existing): the secret client id `temporal-w-<ns>-<worker>` is ambiguous. Namespace `a-b` with worker `c` and namespace `a` with worker `b-c` both produce `temporal-w-a-b-c`, so two tenants' requests rewrite one client's permissions mapper on alternate runs. The federated id uses `.`, which neither a namespace nor a worker name may contain. **T6-13 workers (t6k): moot for workers on the ServiceAccount client.** No secret exists to rotate: the kubelet renews the projected token and Keycloak checks it on every request. The fallback secret client is still minted and NOT rotated; the follow-up is to retire it (an XRD field selecting ServiceAccount-only), not to add a rotation job. **Not built, with reasons:** T6-2 (refused by the server, above); T6-7 (Q-7 is the user's decision and the codec belongs in the kit, T4-K1 not built); T6-10 (Q-10 decided "not now"); T6-1 (review below: blocked on R-3). |

**Drift found on 2026-12-08** (not fixed here):
- **Local profile — resolved 2026-12-08.** `temporal` is `enabled: "false"` again in `adhar-appset-local.yaml` and `environments/local/config.yaml`, matching `localSafe: false` and Q-6 (local stays opt-in); the appset comment now says so.
- **Production config mirror.** `environments/prod/config.yaml` still carries the "Disabled until T1 acceptance" comment; the production appset says "On since 2026-12-07 (T1 accepted)".

**Drift from the kit and templates build (2026-12-10, T4-K1/K2, T5-K1, T4-T1/T2)** — each also recorded in `adhar-kit-temporal/README.md`:
- **No `temporal-opentelemetry`.** The starter's `OpenTracingAutoConfiguration` already shims the application's OpenTelemetry bean, so the module adds none.
- **Metric common tags through a `MeterFilter`** on `temporal_*` meters, not the SDK's scope tags.
- **The Jackson 3 data converter is opt-in** (`adhar.temporal.jackson3=false` by default), so a running workflow's histories keep replaying with the converter that wrote them.
- **Spring Boot 4.2.0** (§10.1 says 4.1); grpc 1.84.1 / protobuf 4.36.2 come from Boot's BOM, imported before the kit's grpc-bom 1.82.0.
- **Not in `adhar-kit-starter`** (or the facade): the gRPC stack is heavy, so a service takes `adhar-kit-temporal` as an explicit dependency.
- **`ADHAR_TEMPORAL_DEPLOYMENT_NAME` / `ADHAR_TEMPORAL_BUILD_ID` are not mapped** yet (worker versioning comes later, T6-4).
- **`temporal-bom` stays at 1.41.1** although 1.42.0 exists, as this design pins.

**Drift from the T2 console leftovers and T5-C1 server state (2026-12-10, lane t2c):**
- **No Loki fallback inside the Logs tab.** §8.7 lists Logs with the other tabs and says nothing about where a step's log lives after its pod. The Argo run view falls back to Loki SERVER-side (`server/workflows/logs.ts`, after a `get pods/log` SSAR as the user). The durable Logs tab reads the live pod only and, once the Job's one-hour TTL has removed it, offers a Grafana Explore link pinned to the namespace and the attempt's Job name. A BFF fallback would be a new console-credential read of Loki, which T2's brief excluded; it is the obvious next step if live use shows the TTL is too short to read logs in-console.
- **Pods are found by hash labels, not names.** `BuildJob` labels Job and pod with `ShortHash`es, so the console recomputes them (SHA-256 in the browser) from the run's history. The vectors are pinned only on the console side; a Go test pinning the same vectors in `platform/workflows/durable` would make a change on either side fail in both repos.
- **The Approvals tab hides on "unknown".** The frame shows a capability tab only on an explicit `installed: true`; while the probe loads, or on an older console server, the tab is absent (a direct link still opens it).
- **"Older version" is judged on the schedule's note.** Temporal's ListSchedules carries the note the interpreter writes (`adhar.io/spec-hash=<hash>`), so a stale schedule is detected without `DescribeSchedule` per row; `GET /:ns/schedules/:id` stays unused by the UI.

**Drift from the T3-C designer (2026-12-10, lane t3c):**
- **The durable palette has no Kubernetes-resource, platform-step (other than approval) or batch entries.** §8.6 lists them, but contract 1's validator refuses them until T5. Offering them would draw an invalid document on every drop. The Script node is absent by §8.6's own rule.
- **Code-workflow `type` / `taskQueue` are text fields**, not a picker over the namespace's `DurableWorker`s; a picker needs a BFF read that was not built.
- **A durable test run is applied from the browser through the gateway as the person**, not through a BFF route like Argo's `draftTestRun` (the route file was not the lane's). The BFF half exists and is tested (`stampDraft({kind: 'DurableWorkflow'})`, `durableRunManifest`); wiring `POST /drafts/:ns/durable-test-run` to them removes the browser-trusted stamp.
- **A durable test run reports the workflow id but does not open the run view** until `area.tsx` passes `onOpenTemporalRun` to `DesignerView` (not the lane's file).
- **Publish to Git is not offered for a `DurableWorkflow`.** `data/publish.ts` lists the publishable kinds, and the publish BFF writes Argo paths only.
- **The engine choice hides Temporal when it is not installed** (capability `temporal.installed`), and hides Argo only when Argo is absent and Temporal present.
- **Time zones:** Go's `time.LoadLocation` on macOS accepts `utc`, Linux (production) refuses it, and the TS validator refuses it (the production answer).

**Rules for the implementing agents:**
- Never commit or push. The user releases. **List every path you touched** (memory `agent-edits-swept-into-user-releases`).
- **Sizing for usage limits.** Each work package fits one agent session. Each lane keeps `PROGRESS.md` in its own scratch directory (done, in progress, next command). On resume, finished results are passed in as `report:`, and a lane never re-runs a finished package.
- **Pins** follow D-38 on the package's start date; record the chosen version and its release date in the package's README or commit description.
- Mutation-test every new guard: revert the fix and watch the test fail, then restore it. Never commit during a mutation run.
- Read `git status -- platform/stack/` before any `adhar upgrade`. The in-cluster manager runs the released image, so park it to test dev controller code.
- Live checks are read-only unless the acceptance step says otherwise, and need a Ready cluster with the tenancy fixes deployed.
- Templates are edited only in adhar-templates.
- Permanent fixes ship with any live workaround.

### T0: verify, then install safely (adhar)

**Preconditions:** the tenancy fixes deployed; a Ready production-profile cluster; control-plane headroom within the 0026 §13.2 budget.

| WP | Repo | Files | Change |
|---|---|---|---|
| T0-1 | adhar | `platform/stack/packages/application/temporal/{adhar-package.yaml, generate-manifests.sh, values.yaml}`, `manifests/base/install.yaml` (generated) | §5.1–§5.3; `MIN_VERSION` and the minor-step check; post-render; the rendered-config assertions (V-24). **Sole owner of `values.yaml`**: T0-5 and T0-6 hand their values to this package. |
| T0-2 | adhar | `…/temporal/manifests/platform/{db.yaml, schema-job.yaml}` | §5.4; **V-1** on the live CNPG image (a throw-away `Database` in a scratch namespace, deleted after); names `TestPackageDatastoreRequestsOnlyUseFieldsTheirXRDDefines` and checks the CNPG CA Secret name |
| T0-3 | adhar | `platform/stack/packages/security/keycloak/manifests/keycloak-config.yaml` (and its generator, if rendered) | clients `temporal`, `temporal-ui`, `temporal-provisioner`; scope `temporal`; token exchange on `adhar-console`; `adhar-console` audience on `adhar-cli`; platform `temporal-system:read`; **V-2**, **V-9** |
| T0-4 | adhar | `…/temporal/manifests/platform/{tls.yaml, networkpolicy.yaml, metrics.yaml, rules.yaml, httproute.yaml.tmpl, ui-proxy.yaml, keycloak-clients.yaml, descriptor.yaml, kustomization.yaml}` | §5.6–§5.8, §11.1, §11.3 (engine rules) |
| T0-5 | adhar | `…/temporal/manifests/platform/archive.yaml`, README section | **V-4** decides D-24 |
| T0-6 | adhar | `…/temporal/README.md` only | **V-6**, V-13, V-14, V-30 measured on a throw-away install in a scratch namespace, **before** the real install; the shard value and its numbers handed to T0-1 |
| T0-7 | adhar | `hack/argocd/{values.yaml, values-ha.yaml}`, regenerated `platform/controllers/adharplatform/resources/argocd/{install,install-ha}.yaml` | health checks for `TemporalNamespace` and `DurableWorker` (§5.11). Check first that the Kyverno migration lane is not editing these files. |
| T0-8 | adhar | `platform/controllers/adharplatform/temporal_package_test.go` (new) | §15.1 T0 rows. The "missing `timeoutSeconds` means 1 s" rule is **scoped to `application/temporal/**`**; `stack_invariants_test.go` is not touched (T6-14). |
| T0-9 | adhar | `docs/design/README.md`, `docs/adr/README.md`, `docs/design/0026-workflows-and-gamedays.md` (`:86`, `:227`), `CLAUDE.md` | §0.2 rows; the two 0026 amendments; a CLAUDE.md note |
| T0-10 | adhar | `platform/stack/adhar-appset-{production,local}.yaml`, `environments/{prod,local,dev,test}/config.yaml` | the element, **disabled in both profiles** until T1 acceptance |
| T0-11 | adhar | `hack/temporal/loadgen/{go.mod, main.go, README.md}` (its own Go module, so `adhar/go.mod` is untouched; SDK pinned by D-38), `hack/temporal/load.sh` | a trivial worker and starter: N runs of a 20-activity workflow at a fixed rate, run as a Job in the scratch namespace with a provisioner-minted token. Feeds V-1's soak and V-6. |

**Acceptance (live, enabled by hand on the test cluster):**
1. The `temporal` Application is Synced + Healthy. The schema Job ran in wave −2 after `temporal-db` (two instances) became Ready. No admin-tools Deployment and no test Pod exist.
2. No probe without `timeoutSeconds` in the package's rendered manifests.
3. A pod in a tenant namespace **cannot** connect to 7236, 7246, 7234, 7235, 7239, 6933–6939, 7936 or 9090, and can connect to 7233. **A server pod cannot connect to 7246.**
4. **Authorisation is on.** An unauthenticated `ListWorkflowExecutions` → `PermissionDenied`. A provisioner token can register a scratch namespace (then purged). A token without `aud: temporal` is denied (V-5).
5. A `platform-admin` opens `https://temporal.<host>` with no click through the proxy and sees namespaces; a tenant user is refused by the proxy.
6. Prometheus scrapes all five services with `temporal_namespace` labels and no `exported_namespace`.
7. V-1, V-2, V-4, V-5, V-6, V-9, V-13, V-14, V-24 and V-30 are recorded in the README with evidence.
8. `make test`, `make policy-test` and `hack/validate-packages.sh` are green, and every new guard is mutation-tested.
9. **Disable path.** Disable the element with a scratch project holding a `TemporalNamespace`: the Database, Bucket, CRDs and descriptor remain, the project's `TemporalNamespace` XR and its composed objects remain, and re-enabling resumes a parked run.

**Rollback:** disable the element (INV-T11).

### T1: control plane, identity and the interpreter (adhar)

**Preconditions:** T0 accepted; **the egress fix has landed** (HTTP steps depend on the tenant namespace's egress policy, §12.1).

| WP | Repo | Files | Change |
|---|---|---|---|
| T1-1 | adhar | `go.mod`/`go.sum` (SDK, `contrib/opentelemetry`, `cel-go`), `platform/workflows/durable/**`, `platform/workflows/steps/**`, `cmd/workflow/{interpreter.go, step.go, lint_server.go}`, `cmd/workflow/wait.go` (moved body, thin wrapper kept), `cmd/batch/step.go` (shared body) | §7, including the watcher, create-or-get Jobs, the wrapper and the retry loop. Replay corpus recorded from the acceptance runs. |
| T1-2 | adhar | `…/temporal/manifests/platform/{crds.yaml, rbac.yaml, policies.yaml, interpreter-lint.yaml}`, `…/temporal/policy-tests/{gitops-only,drafts,bounds,request-actor,tenancy-origin}/` | §5.10, §6.6; **V-29** |
| T1-3 | adhar | `platform/controlplane/configuration/xrd/temporalnamespace.xrd.yaml`, `compositions/temporalnamespace/{local.yaml, README.md}` (including the interpreter objects and the KEDA `ScaledObject`), the comment in `compositions/organisation/local.yaml` (§12.3) | §6.2–§6.3; server-side dry-run of the interpreter Role; **V-28**. **A controller release.** |
| T1-4 | adhar | `compositions/project/local.yaml`, `xrd/project.xrd.yaml` (`approverGroups`), `compositions/env/local.yaml` (`adhar.io/project-uid` on Namespaces), `platform/controllers/adharplatform/temporal_namespace_render_test.go` | §6.4. Runs after T1-3. |
| T1-5 | adhar | the provisioner and sweeper scripts (inline in the composition and `sweeper.yaml`, payloads passed as env), with unit tests using a fake `temporal` CLI and a fake Keycloak | §6.3 step 1, D-23, D-39; T-11, T-19, T-20 |
| T1-6 | adhar | `core/adhar-console/manifests/{install.yaml, console-rbac.yaml}`, `observability/kube-prometheus` values (kube-state-metrics custom-resource state for the request kinds) | `console-event-watcher` += the four kinds; env `TEMPORAL_HTTP_URL`; the `adhar-temporal-ca` mount; the `adhar_durable_requests_pending` series for D-40 |
| T1-7 | adhar | `observability/kube-prometheus/{dash_delivery.py, dash_applications.py}` → regenerated manifests; `dashboards_test.go`; `…/temporal/manifests/platform/rules.yaml` (team rules) | §11.2–§11.3; every expression checked against `/metrics` (V-23) |
| T1-8 | adhar | `platform/events/taxonomy.go`, `platform/events/CONTRACT.md`, `platform/stack/packages/data/kafka-operator/manifests/events-bus.yaml` | `TopicWorkflow`, the types and the `KafkaTopic` (§11.6), unless the 0026 lane has landed them |
| T1-9 | adhar | `adhar-appset-production.yaml` + `environments/prod/config.yaml` | **enable in production** after acceptance |

**Acceptance (live):**
1. A new project gets two Temporal namespaces per Kubernetes namespace, each with its search attributes. Team members' exchanged tokens carry `read` on their project's namespaces and nothing else; **no human token carries `write`** in any namespace. Removing a user from the team: new tokens lose `read`; tokens already issued expire within their lifespan (§4.3).
2. A team user's exchanged token lists their own executions and gets `PermissionDenied` on another project's. A dev worker token is denied on `<p>-prod`. **A team worker token is denied `PollWorkflowTaskQueue` and `RespondActivityTaskCompletedById` on `<ns>.adhar`** (T-5).
3. A `DurableWorkflow` (container with outputs, script, HTTP, approval, timer, fan-out of 3, code workflow) runs to completion from a `DurableRun`. A `DurableRun` whose `spec.actor` names someone else is refused at admission (P5). An approval from a group not in the frozen `approvers` is refused, and so is a self-approval under `forbidSelfApproval`. Adding a group to `approvers` after the start does not let it approve that run.
4. Kill the interpreter pod (a) within the first 15 s of a container step and (b) mid-step: the step is run once (one Job, adopted), and the user's retry count is untouched. Cancel mid-run: compensation and `onExit` run, and the Job is deleted.
5. Delete a project: within two sweeps its Temporal namespaces are deprecated and its roles and clients are gone (`TestDeletingAProjectRevokesItsTemporalRoles`, live). Recreate a project with the same name in another organisation: the provisioner refuses (T-11). A project whose environment namespace is overridden to `temporal-system` is refused (T-19).
6. A tenant commits a `TemporalNamespace` to its app repository: Argo CD's sync fails at admission (P6).
7. The replay corpus for this release is recorded and `TestInterpreterReplaysEveryReleasedHistory` and `TestTighterRulesDoNotBreakRecordedRuns` pass; removing a `GetVersion` branch fails them (mutation).
8. In production, an idle interpreter scales to zero and wakes for a new `DurableRun` and for a firing timer (V-28).
9. V-7, V-8, V-23, V-28 and V-29 are recorded.

### T2: runs, history and actions in the console; CLI parity (console + adhar)

| WP | Repo | Files | Change |
|---|---|---|---|
| T2-C1 | adhar-console | `modules/platform/src/workflows/{area.tsx, data/api.ts, data/hooks.ts, views/common.tsx}` | the gate becomes "neither engine"; the `temporal` capability; `parseRunRef` prefix; the Engine facet in `views/{runs,overview,history}.tsx` |
| T2-C2 | adhar-console | `apps/console/app/server/workflows/{temporal.ts, temporal-authz.ts, temporal-history.ts, bearer.ts, handler.ts}` (+tests) | §8.9; token exchange; the CLI bearer allow-list; **V-18, V-26, V-31** |
| T2-C3 | adhar-console | `workflows/data/{temporal.ts, requests.ts, history.ts}`, `views/{run-view.tsx, history-tab.tsx, queries-tab.tsx, signal-dialog.tsx, reset-dialog.tsx, run-actions.tsx, approval-card.tsx}`, `data/nodes.ts` | §8.7 |
| T2-C4 | adhar-console | `views/catalog.tsx`, `views/overview.tsx`, `views/approvals.tsx` (new) | §8.8; after T2-C1 |
| T2-C5 | adhar-console | `apps/console/app/server/tool-registry_test.ts` / `proxy_test.ts`, `ui_contract_test.ts` | `TestTemporalIsNotAToolProxyEntry` equivalent; every UI request is a BFF route; the Temporal client has no mutating method |
| T2-C6 | adhar-console | `apps/console/app/server/workspace/keycloak-admin.ts` (+test), the team/org provisioning path | map container roles `team.<org>.<team>` and `orgadmin.<org>` to their groups; one-time backfill (§4.4) |
| T2-1 | adhar | `cmd/workflow/**` (`--engine temporal`, request creation with `SelfSubjectReview`, history, signal, query, reset, requests, worker, schedule list/get/trigger), `platform/workflows/bff.go`, `cmd/workflow/workflow_test.go` | §8.10 |

**Acceptance (live):** a team member sees Temporal runs beside Argo runs, filters by engine, watches History stream live (two viewers, one upstream poll), approves, signals and cancels, sees compensation in the graph, and sees each action as an object with its status; another team's run link → 404; the same through `adhar workflow … --engine temporal`; the BFF request log shows only exchanged user tokens and only read calls toward Temporal; the Overview chunk still has no `@xyflow`.

### T3: the designer on two engines, and the builder upgrade (console; one adhar package)

**T3-B, the builder upgrade, is engine-neutral. It starts where the user places it in the queue (Q-8), not before.** Its packages are cut so that no two parallel packages share a file:

| WP | Files (exclusive within T3) | Change | Order |
|---|---|---|---|
| T3-B1 | `modules/platform/deno.json`, `packages/builder/deno.json`, `modules/design/deno.json`, `modules/develop/deno.json`, `deno.lock` | `@xyflow/react` 12.12.1 | first, **alone**, once no other console lane holds `deno.lock` |
| T3-B2 | `canvas/designer-canvas.tsx`, new `canvas/align.ts`, new `canvas/lod.ts` | §9 #1, #2 (canvas half), #3, #7 (designer minimap), #11 (canvas half), #12, #14 and #15 (designer side); exports the LOD and lineage helpers | after B1 |
| T3-B3 | `canvas/designer-state.ts`, new `canvas/selection.ts`, `model/ops.ts`, `canvas/keys.ts`, new `canvas/animate.ts` | §9 #2 (reducer half), #4, #8, #10 | after B2 (B2's drop handler calls B3's insert op through an interface agreed in B2) |
| T3-B4 | `canvas/workflow-canvas.tsx`, `components/flow-css.ts` | §9 #6, #7 (run minimap), #14 and #15 (run side, importing B2's helpers), #16 | after B2; parallel with B3 |
| T3-B5 | `views/designer.tsx`, `canvas/flow-model.ts`, `model/session.ts` | §9 #9, #11 (page half), #13; idle B/C (§8.5) | after B3 |
| T3-B6 | `model/layout.ts`, new lazy `canvas/tidy.ts` | §9 #5 (ELK) | after B1; parallel with B2–B5 |

**T3-C, the Temporal designer** (after T2 and T3-B5):

| WP | Repo | Files | Change |
|---|---|---|---|
| T3-C1 | adhar-console | new `model/engine.ts`, `model/argo/*` (moved, no behaviour change), `model/session.ts`, `canvas/designer-state.ts` | the `EngineAdapter` seam; the Argo corpus stays green |
| T3-C2 | adhar-console | `model/temporal/*`, `model/corpus/temporal/*`, `validate_test.ts` reading `validate-v1.json` | §8.4–§8.6; INV-T9; a corpus case for each "stated difference" of §7.2 |
| T3-C3 | adhar-console | `views/designer.tsx`, new `views/convert-dialog.tsx`, `canvas/{palette,inspector}.tsx`, `field-ops.ts`, `apps/console/app/server/workflows/drafts.ts` | the engine choice, Convert, Temporal fields, drafts; test runs create a `DurableRun` for the draft |
| T3-1 | adhar | `platform/workflows/durable/testdata/validate-v1.json` (the source of truth), `cmd/workflow/durable.go` (`lint`, `convert`) | parity vectors; CLI |

**Publishing** a `DurableWorkflow` to Git rides on 0026 **W3** (GitOps publishing), which is not built; W3's publish route must accept `kind: DurableWorkflow`. Until then, T3 saves drafts and test runs only.

**Acceptance:** round trip 100% on both corpora; a 6-node Temporal flow built by drag and drop only, validating on idle, test-running in dev with a live graph; a 3-node flow keyboard-only on each engine; the §9 budgets at 200 and 500 nodes; Convert Argo → Temporal → Argo of the common subset is JSON-equal, and stated differences appear in the preview; reduced motion disables every animation.

### T4: kit and templates (adhar-kit, adhar-templates, adhar)

| WP | Repo | Files | Change |
|---|---|---|---|
| T4-K1 | adhar-kit | new `adhar-kit-temporal/**`, `adhar-kit-bom/pom.xml` (import `temporal-bom` 1.41.1), root `pom.xml` (module list) | §10.2; **V-19, V-20, V-22** |
| T4-K2 | adhar-kit | `adhar-kit-test-commons/**` (`@AdharTemporalTest`, `HistoryReplayer`, `temporal-testing` optional) | — |
| T4-1 | adhar | `xrd/durableworker.xrd.yaml`, `compositions/durableworker/{local.yaml, README.md}`, `compositions/apps/*` (the `durable-worker` verification branch), render tests, `observability/kube-prometheus/build-service-dashboards.py` (`temporal-jvm`) | §6.5, §10.4. **A controller release.** **V-21**. After T1-4. |
| T4-T1 | adhar-templates | `templates/springboot-temporal-worker/**` | §10.3 |
| T4-T2 | adhar-templates | `templates/springboot-web-service/**` (option `withTemporal`) | §10.3 |
| T4-2 | adhar | `platform/workflows/durable/{codefirst.go, watcher.go, interpreter.go, expr.go, validate.go, requests.go}` (+ `codefirst_test.go`, `codeinput_test.go`) | §7.6 code-first approvals, signals and cancel; §7.3 a `workflow:` task's `input` resolves `{{…}}` tokens in strings (behind `GetVersion("adhar.code-workflow-input-tokens")`). An interpreter image release (the platform image); no XRD, CRD or policy change. |

**Acceptance:** a service scaffolded from `springboot-temporal-worker` builds in app-ci (tests and replay), deploys to dev, polls, shows in the project dashboard, appears in the catalogue and the canvas palette as "Code workflow", is called from a canvas run, and promotes to test under the worker verification.

### T5: schedules, events and composability (adhar + console + kit)

| WP | Repo | Files | Change |
|---|---|---|---|
| T5-1 | adhar | `platform/workflows/durable/schedules.go` | schedule reconciliation, including updates on `spec-hash` change (§4.5); `DurableScheduleDefinitionChanged` alert |
| T5-2 | adhar | `platform/workflows/steps/argo.go`, `argo-workflows/manifests/catalog/adhar-steps.yaml.tmpl` (`durable-run`) | §7.10, §7.11; **V-16** |
| T5-3 | adhar | the interpreter event publisher; the `wait for event` relay (joint with 0026 W4) | §11.6 |
| T5-4 | adhar | `application/adhar-scorecards/**` | §11.7 |
| T5-C1 | adhar-console | Schedules page (`views/schedules.tsx`, `data/cron.ts` `ScheduleSpec`, read-only Temporal rows, "Trigger now") | §8.8 |
| T5-C2 | adhar-console | the bus consumer for approval notifications (`server/bus-consumer.ts`) | §11.6 |
| T5-K1 | adhar-kit | `AdharDurableWorkflows.start` (creates a `DurableRun`) | §7.10 |

### T6: hardening (each item is its own small PR)

- T6-1: Temporal Nexus for cross-namespace activities and cross-project calls, after a tenancy review (D-33); revisit the closed 7246 (D-13). **Declined (user, 2026-12-10).**
  - **Tenancy review (2026-12-10, p3-temporal; claims about Nexus internals are from the upstream docs, not verified on this server — V-32).** A Nexus endpoint is registered cluster-wide by an operator and routes to one target namespace and task queue; whoever can schedule a Nexus operation names an endpoint, not a namespace. What that does to the invariants here: (1) **INV-T2/T3 (per-namespace roles)** — the caller needs only `write` on its OWN namespace to call another tenant's handler, so the namespace boundary stops being the authorisation boundary; open-source Temporal has no per-endpoint caller allow-list that this platform could rely on, so the check would have to live in the custom authorizer of R-3 (caller namespace × endpoint, from a platform-owned table). (2) **INV-T4 (`<ns>.adhar` has one writer)** — unaffected if endpoints may target only code namespaces (`<ns>`), never `<ns>.adhar`. (3) **D-13 (7246 closed to everyone)** — asynchronous operations complete through a callback to the caller's server; on one cluster that is the frontend's HTTP surface, which the callback allow-list (`component.callbacks.allowedAddresses`) must name. Reopening 7246 is not needed if the callback targets the public frontend HTTP port with TLS, which is the variant to prove. (4) **Organisation isolation (R5/R16 line)** — a cross-ORGANISATION endpoint is refused outright; cross-project within one organisation only through a declared binding (a request kind naming caller project, target project and operation, approved by the target's org admin), from which the platform creates the endpoint. (5) **Observability (INV-T12)** — the handler sees the caller's payloads, so a call is a data flow between projects and is recorded on the bus. **Verdict:** T6-1 is not built until R-3's authorizer exists (the only place a caller/endpoint check can live in OSS); D-33 stands.
- T6-2: OpenSearch dual visibility in production. **Not buildable on 1.32.2** (2026-12-10): the server refuses a SQL primary with an Elasticsearch/OpenSearch secondary at start-up (V-33, the T6 row). Guard: `TestTemporalVisibilityStoresAreOnesTheServerAccepts`.
- T6-3: the custom authorizer option (R-3), only if the user insists on one namespace per project.
- T6-4: Pinned Worker Versioning for the interpreter (D-20). **Built 2026-12-10, not live-accepted** (the T6 row; V-34). D-20 changes: the interpreter runs Pinned; `GetVersion` + the replay corpus remain the rule for changes within one build.
- T6-5: a 2-replica frontend and HA profile.
- T6-6: `@xyflow/react` 13.x. **Applied 2026-12-10 to all five consumers (`modules/{platform,design,develop}`, `packages/{builder,shell-ui}`), lock regenerated; console tests 2559/0, `deno task check` clean, Vite builds of platform/design/develop/console pass; not yet looked at in a browser (both themes).** History: prepared by lane t3c, which could not apply it without `packages/shell-ui`. 13.0.3 (released 2026-11-23) builds and passes the console's tests only when all FIVE consumers move together. Each module's Vite bundle compiles `packages/shell-ui/src/canvas/board.tsx` against the module's own copy. Bumping only the four members named above (the lane's scope) and leaving shell-ui on 12 makes `modules/platform`'s build fail on `"applyNodeChanges" is not exported`. The change was verified in an APFS clone of the console tree: all five consumers on 13.0.3 with one version in `deno.lock`; `vite build` of platform, design, develop and the console app; `deno task test`, `deno task check` and lint. It consists of: (1) changesets replace change arrays: `onNodesChange(NodeChangeset)`, `.toArray()` or iteration, and `changes.applyTo(nodes)`, because `applyNodeChanges`/`applyEdgeChanges` are no longer exported by `@xyflow/react`; (2) `useStore`/`useStoreApi` → `useViewportStore` / `useReactFlowStoreApi().selectionStore`; (3) every bare `padding` (fitView and `getViewportForBounds`) rewritten with a unit at the same framing, because a bare number is now PIXELS and still type-checks. Legacy p becomes p / (2(1+p)) per side: 0.2 → 8%, 0.15 → 6.5%, 0.12 → 5.5%, 0.04 → 2%; (4) `colorMode` → `forceColorMode`. 13 follows the OS by default, while the console themes from a `.dark` class, so every canvas forces its mode: `light` as 12 drew by default, and shell-ui's board its own `useColorMode`. A new guard, `canvas/xyflow13_test.ts`, refuses a bare padding (named constants included) and a `<ReactFlow>` that does not force its colour mode (11 mutations killed). `live_test.ts`'s source pattern follows the changeset. The patch is in the lane's handback. Nothing was checked in a browser; 13's `elevateEdgesOnSelect` default and its `@layer xyflow` styles are visual only.
- T6-7: a payload codec server (Q-7). **Declined (user, 2026-12-10).**
- T6-8: HTTPS to Keycloak in-cluster (R-12).
- T6-10: Airbyte onto the shared server (Q-10). **Declined (user, 2026-12-10).**
- T6-11: the token-size alert (R-6).
- T6-12: **restore drill**: restore `temporal-db` to a point in time on a scratch cluster and check the §5.4 expectations (completed-after-restore activities re-run and adopt their Jobs; settled requests are not re-applied; the README runbook is complete).
- T6-13: worker and interpreter client-secret rotation through `adhar-credential-rotation` (new secret → Keycloak client → rollout, inside the 300 s token lifespan).
- T6-14: the stack-wide probe clean-up: give the 381 probes in 68 files explicit timeouts, then extend `TestNoProbeShipsAOneSecondTimeout` to "missing means 1 s" across the stack. Its own lane; it conflicts with every lane touching those files. **Built 2026-12-10, not live-accepted.** A structural count (container probes only, CRD OpenAPI schema blocks, `null`, aliases and CEL/template values excluded — the 381 included the schemas) found 170 workload probes in 65 package files and 11 in 5 bootstrap files with no timeout; all now carry one (3 s light HTTP/tcp/grpc, 5 s JVMs, databases, slow starters and exec; existing values untouched). Rendered files get it from the generator, never by hand: new `hack/probe-timeouts.py` (adds a missing timeout, raises one below 2 s, idempotent text edit) is the last step of 38 package generators plus cnpg (before its bootstrap copy), argo-workflows, `hack/crossplane` and `hack/cilium` (install + clustermesh); kube-prometheus's post-render now treats a missing timeout as 1 s; vault/openbao set the chart's own 3 s in `values.yaml` (offline render byte-identical). The committed outputs are the helper applied to the existing renders; regenerating 39 packages in an isolated scratch mirror reproduced every added line (the remaining diffs are pre-existing drift, so nothing was regenerated in place). The guard (`probe_timeouts_test.go`, called from `TestNoProbeShipsAOneSecondTimeout` over all of `platform/stack` and `TestNoBootstrapProbeShipsAOneSecondTimeout` over `resources/`) fails a missing or sub-2 s timeout in `.yaml`/`.yml`/`.tmpl`, block or flow style; `policy-tests/` fixtures are not read (the probe-budget fixture exists to hold an unbounded probe). Allow-list, exact count: `resources/argocd/install-ha.yaml` = 2 (redis-ha haproxy; Argo CD's generator is lead-owned — fix is the same helper as its last step). `TestProbeTimeoutScannerSeesEveryShape` pins the scanner; mutation-tested (7 file kinds, 7 scanner/allow-list mutants, all killed). Not covered: probes Crossplane compositions emit from KCL/templates in `platform/controlplane`.
- T6-15: Keycloak client authentication with Kubernetes ServiceAccount tokens for `temporal-w-*` clients, if the realm's version supports it (UNVERIFIED), removing worker client secrets.

### 14.1 Parallelism: which packages may run at the same time

| Can run together | Must not overlap (shared files) |
|---|---|
| T0-1…T0-6, T0-11 (each has its own files; `values.yaml` is T0-1's alone) | T0-7 with any other change to `hack/argocd/*` (check the Kyverno migration lane first) |
| T1-1 ∥ T1-2 ∥ T1-3 ∥ T1-6 ∥ T1-7 ∥ T1-8 | T1-4 after T1-3 (it composes T1-3's XRD); T1-5 with T1-3 (the provisioner script lives in the composition: T1-5 owns the script block, T1-3 the rest, merged by T1-3's owner) |
| T2-C1 ∥ T2-C2 ∥ T2-C6 ∥ T2-1; T2-C3 after C1 and C2 | T2-C4 after T2-C1 (`views/catalog.tsx`) |
| T3-B as cut above; T4-K1 ∥ T4-1 ∥ T4-T1 | T3-C1 strictly after T3-B5 (`designer-state.ts`, `session.ts`); T4-1 after T1-4 |

### 14.2 Release order across repositories

1. adhar controller release (T1-3, T1-4; later T4-1).
2. The adhar stack push (`adhar upgrade`, after `git status -- platform/stack/`).
3. adhar-console release (T2…).
4. adhar-kit 0.1.0 module (T4-K1/K2) before the template (T4-T1).

---

## 15. Test strategy

### 15.1 New guards in the adhar repo

Each guard is a Go test unless stated, and each is **mutation-tested**.

| Test | Asserts | Phase |
|---|---|---|
| `TestTemporalIsPinnedToAPatchedRelease` | generator, contract and headers agree; ≥ 1.32.0; no minor skipped; UI ≥ 2.58.1 | T0 |
| `TestTemporalProbesHaveTimeouts` | every probe under `application/temporal/**` has an explicit `timeoutSeconds` > 1 | T0 |
| `TestTemporalShipsNoAdminTools`, `TestTemporalShipsNoHelmTestPod` | the rendered manifests | T0 |
| `TestTemporalRenderedConfigIsHonoured` | the §5.1 step 4 assertions on the rendered ConfigMaps (shards, audience, regex, TLS `serverName`, SQL CA and host verification, archival) | T0 |
| `TestTemporalInternalPortsAreFenced`, `TestInternalFrontendHTTPIsUnreachable` | the CNP covers every internal port exactly as §5.7, and no rule allows 7246 | T0 |
| `TestTemporalCallbackAllowListIsEmpty`, `TestCrossNamespaceCommandsStayOff`, `TestPrincipalPropagationIsOn` | dynamic config | T0 |
| `TestTemporalAuthorizationIsOn` | authorizer and claim mapper default, `audience: temporal`, the bounded regex | T0 |
| `TestTemporalTrustsOnlyThePlatformRealm` | `keySourceURIs` = the in-cluster realm only | T0 |
| `TestTemporalSchemaRunsAfterItsDatabase` | schema hook wave −2 > Database wave −5; no `ttlSecondsAfterFinished` | T0 |
| `TestTemporalSurvivesDisable` | `Delete=false,Prune=false` on the Database, credential, Bucket, CRDs and descriptor | T0 |
| `TestProvisionerSecretIsNotInKeycloakClients` | the provisioner credential is its own Secret | T0 |
| `TestTemporalMetricsAreRelabelled` | every Temporal monitor maps to `temporal_namespace` | T0/T1 |
| `TestTemporalContainersAreSizedAndHaveNoServiceLinks` | resources and `enableServiceLinks: false` | T0 |
| `TestNoHumanRoleIsTemporalWrite`, `TestNoTenantRoleIsTemporalSystem` | no group mapping, container role or composite gives a person `write`, `admin` or any `temporal-system:*` beyond the platform `read` | T0/T1 |
| `TestTemporalRolesMirrorNamespaceAccess` | Project render: view+ → `read` on both namespaces, nothing more | T1 |
| `TestOnlyTheInterpreterWritesItsNamespace` | provisioner and `DurableWorker` render: `<ns>.adhar:write` is granted to `temporal-w-<ns>-interpreter` only | T1 |
| `TestTemporalGateIsSticky` | descriptor removed after composition → the same XRs | T1 |
| `TestTenantCannotDeclareATemporalNamespace` | P6 fixture denies a tenant SA and a non-adhar-system namespace; the composition refuses mismatched labels or uid | T1 |
| `TestReservedTemporalNamespaceNamesAreRefused` | denylist in composition and provisioner, before any call | T1 |
| `TestDeletingAProjectRevokesItsTemporalRoles` | sweeper with fakes: two sweeps → deprecated, roles and clients removed; list error or empty list → refusal | T1 (+ live) |
| `TestTemporalWorkerCredentialsAreNamespaceLocal` | no `tenant-<org>` reference; interpreter secrets in adhar-system; worker secrets in their namespace | T1 |
| `TestProvisionerRefusesANamespaceOwnedByAnotherProject` | T-11, including a namespace with no uid | T1 |
| `TestRequestPoliciesFailClosed` | P5 and P6 have `failurePolicy: Fail` | T1 |
| `TestInterpreterRefusesAnInlineDefinition`, `TestStartFailsWhenTheSpecHashDiffers` | INV-T4 | T1 |
| `TestApprovalFromAnUnlistedGroupIsRefused`, `TestSelfApprovalIsRefused`, `TestApproversAreReadFromTheFrozenRun`, `TestReplayedApprovalIsRefused`, `TestScheduleProvenanceIsVerified`, `TestParentProvenanceIsVerified` | INV-T5 (Temporal test environment) | T1 |
| `TestRetryMappingMatchesArgoSemantics` | every row of §7.3 | T1 |
| `TestWorkerRestartsDoNotSpendUserRetries` | heartbeat timeouts and infra errors never increment the user attempt | T1 |
| `TestContainerStepReattachesAfterAWorkerCrash` | crash before and after the first heartbeat → one Job, adopted | T1 |
| `TestReadyTasksStartInNameOrder`, `workflowcheck` in `make lint-workflows` | determinism | T1 |
| `TestInterpreterReplaysEveryReleasedHistory`, `TestTighterRulesDoNotBreakRecordedRuns` | INV-T10 | T1+ |
| `TestContinueAsNewCarriesTheSnapshot` | a promotion between iterations does not fail the run, and the new run never reads the object | T1 |
| `TestHistoryBudgetIsEnforced` | total-activity cap and event estimate in `Validate` | T1 |
| `TestStepJobsRunAsTheFixedStepIdentity`, `TestInterpreterHasNoTenantEgress`, `TestStepOutputsNeverCarryResolvedSecrets`, `TestHTTPOutputsPassTheAllowList` | INV-T13, INV-T15 | T1 |
| `TestValidateMatchesTheSharedVectors` | Go side of `validate-v1.json` | T1 |
| `TestTheEventTopicsAreDeclaredInTheStack` (existing, now covering `adhar.workflow`) | topic and KafkaTopic agree | T1 |
| `TestEveryConsoleBFFRouteHasACLIVerb`, `TestEveryConsoleRunActionHasACLIVerb` (extended) | Temporal routes and actions | T2 |
| `TestDurableWorkerComposesOnlyNamespacedObjects`, `TestDurableWorkerCatalogMatchesItsParameters`, `TestDurableWorkerNeverGrantsTheCanvasNamespace` | §6.5 | T4 |
| `make policy-test` | P1–P6 allow and deny, including a forged actor and a tenant `TemporalNamespace` | T1 |

### 15.2 Console tests (Deno, beside pure modules)

| Area | Tests |
|---|---|
| BFF | <ul><li>`temporal_test.ts`: the bearer is the exchanged token of the session's own user; **no code path produces another**; no mutating method; the query builder refuses free text.</li><li>`temporal-authz_test.ts`: one table, route → SSAR + scope.</li><li>`temporal-history_test.ts`: one upstream poll per run across viewers; per-viewer authorisation re-checked; 2 Hz.</li><li>`bearer_test.ts`: audience and `azp` allow-list; a token without `adhar-console` in `aud` is refused.</li></ul> |
| Proxy | `getTool('temporal')` is undefined; `/api/tools/temporal/*` → 404; the same for `temporal-ui` |
| Requests | `requests_test.ts`: every action builds the right kind with `spec.actor` from `SelfSubjectReview` |
| Model | `model/temporal/*_test.ts`; `roundtrip_test.ts` with the Temporal corpus; `validate_test.ts` against `validate-v1.json`; Convert round trip |
| Canvas | `align_test.ts`, `animate_test.ts`, `selection_test.ts`, `keys_test.ts`, `designer-state_test.ts`, `flow-model_test.ts` budgets with `deno bench` |
| Contract | `ui_contract_test.ts`; `chunks_test.ts` (no `@xyflow` in Overview; elkjs only in tidy) |

### 15.3 Kit and templates

- `adhar-kit-temporal`: post-processor "unset keys only" tests; `enableHttps` always explicit; the token supplier refreshes before `exp`; graceful shutdown waits; `NoTestRunsOnTheCommonPoolTest`; a module that does not depend on `adhar-kit-temporal` gets no Temporal test dependencies through test-commons.
- Templates: offline render of every skeleton file; the replay test fails on a deliberate non-deterministic edit (mutation).

### 15.4 Mutation discipline

For each guard: revert the fix, watch the test fail, restore, and compare files byte for byte. The integration lane keeps a `mutate.py` with at least: a `GetVersion` branch removed; the approver check skipped; the spec-hash check skipped; `Validate` moved back into workflow code; the user attempt incremented on a heartbeat timeout; the Temporal attempt added to the Job name; map iteration in the scheduler; a service fallback added to `temporalBearer`; a mutating method added to the Temporal client; P5's `failurePolicy` set to Ignore; `<ns>.adhar:write` granted to a `DurableWorker`; the sticky gate removed; the sweeper acting on an empty list; the relabel rule dropped; 7246 allowed; `audience` removed; `numHistoryShards` moved back to `server.config`.

### 15.5 Live

Each phase's acceptance lists its live checks. They are read-only, apart from the scratch namespaces and the projects named there, which are created and purged. The T0 load generator (T0-11) drives V-1's soak and V-6; interpreter workloads for V-7 and V-8 come from T1's acceptance runs.

---

## 16. Sources

All accessed 2026-11-29.

- [S1] Temporal server releases (v1.32.2 2026-11-02T18:38Z; v1.31.5, v1.30.9 the same day; v1.32.1 2026-10-08): https://github.com/temporalio/temporal/releases/tag/v1.32.2
- [S2] Temporal v1.32.0 release notes (2026-09-11): https://github.com/temporalio/temporal/releases/tag/v1.32.0
- [S3] Helm chart `temporal-1.8.0` (2026-11-03T18:00Z): `values.yaml` (`:97-133`, `:186-187`, `:380`, `:647-655`), `templates/{server-configmap.yaml:27-28,56-58,122-132, server-dynamicconfigmap.yaml, _helpers.tpl:443,527, web-deployment.yaml:76-79, server-job.yaml, test.yaml}`: https://github.com/temporalio/helm-charts/tree/temporal-1.8.0/charts/temporal
- [S4] Temporal UI releases (v2.58.1 2026-11-06T19:36Z): https://github.com/temporalio/ui/releases
- [S5] CVE-2026-87858: https://api.osv.dev/v1/vulns/CVE-2026-87858 ; https://www.rapid7.com/db/vulnerabilities/cve-2026-87858/ ; earlier advisories: GitHub advisory DB `affects=go.temporal.io/server`
- [S6] Self-hosted security: https://docs.temporal.io/self-hosted-guide/security
- [S7] Visibility: https://docs.temporal.io/self-hosted-guide/visibility
- [S8] Archival: https://docs.temporal.io/self-hosted-guide/archival
- [S9] Namespaces: https://docs.temporal.io/namespaces
- [S10] CLI operator commands: https://docs.temporal.io/cli/operator
- [S11] Web UI environment variables: https://docs.temporal.io/references/web-ui-environment-variables
- [S12] Server configuration reference: https://docs.temporal.io/references/configuration
- [S13] Server source @v1.32.2: `cmd/server/main.go:197-232`; `common/authorization/{default_authorizer.go, default_jwt_claim_mapper.go:44-61, interceptor.go:156-176, frontend_api.go:8-11}`; `common/api/metadata.go:70-165`; `common/config/config.go:641-660`; `common/dynamicconfig/constants.go:144-148,930-935,2551-2565`; `common/rpc/interceptor/namespace_validator.go:37,133`; `common/searchattribute/{validator.go:132-139, sadefs/constants.go:154-166,253-261}`; `common/auth/tls_config_helper.go:30-36,88-94`; `chasm/lib/callback/config.go:82-94`; `service/history/workflow/mutable_state_impl.go:7694-7712`; `common/persistence/sql/sqlplugin/postgresql/plugin.go:23`: https://github.com/temporalio/temporal/tree/v1.32.2
- [S14] `schema/postgresql/v12/version.go` (store 1.19, visibility 1.14), `visibility/schema.sql:2-4` @v1.32.2
- [S15] `common/searchattribute/sadefs/constants.go:253-261` @v1.32.2
- [S16] `common/dynamicconfig/constants.go` @v1.32.2 (retention minimum, RPS)
- [S17] PostgreSQL 18, btree_gin: https://www.postgresql.org/docs/18/btree-gin.html
- [S18] Temporal community, PostgreSQL 13 CI: https://community.temporal.io/t/schema-auto-management-support-for-postgresql-13-in-self-hosted-temporal/19566
- [S19] Shard sizing: https://community.temporal.io/t/temporal-server-config/6044
- [S20] temporalio/dashboards @4994df2cf98a901ec78217c111eda95ff087480d (2026-08-14, MIT): https://github.com/temporalio/dashboards
- [S21] Go SDK releases (v1.52.0 2026-11-24T22:46Z; v1.51.0 2026-11-10T22:31Z; `contrib/opentelemetry/v0.9.0` 2026-11-16T16:08Z, whose `go.mod` requires `go.temporal.io/sdk v1.51.0`) and source @v1.52.0 (`internal/workflow.go:839,1674`; `workflow/{deterministic_wrappers.go:87, context.go:128, workflow.go:643}`; `worker/worker.go:289`; `client/client.go:1899`; `contrib/tools/workflowcheck/go.mod`): https://github.com/temporalio/sdk-go/releases ; https://api.github.com/repos/temporalio/sdk-go/git/matching-refs/tags/contrib/opentelemetry
- [S22] Workflow execution limits: https://docs.temporal.io/workflow-execution/limits
- [S23] Self-hosted defaults: https://docs.temporal.io/self-hosted-guide/defaults
- [S24] Go versioning: https://docs.temporal.io/develop/go/versioning
- [S25] Worker Versioning GA (2026-03-30): https://temporal.io/blog/ga-worker-versioning-public-preview-upgrade-on-continue-as-new
- [S26] Worker Versioning requirements: https://docs.temporal.io/production-deployment/worker-deployments/worker-versioning
- [S27] Workflow Update GA: https://temporal.io/blog/announcing-a-new-operation-workflow-update
- [S28] Java SDK releases (v1.41.1 2026-11-16T23:20Z; v1.40.0 2026-09-29; v1.34.0 2026-04-01); Maven Central `io.temporal` (`temporal-bom` 1.41.1 POM lists `temporal-opentelemetry`; `temporal-serviceclient` 1.41.1 imports grpc-bom 1.76.0): https://github.com/temporalio/sdk-java/releases ; https://repo1.maven.org/maven2/io/temporal/
- [S29] sdk-java property classes @v1.41.1 (`ConnectionProperties.java`, `NamespaceProperties.java`, `WorkerProperties.java`, `TemporalProperties.java`)
- [S30] sdk-java PR #2787 (Spring Boot 4), PR #3115 (worker drain, open): https://github.com/temporalio/sdk-java/pull/2787 , https://github.com/temporalio/sdk-java/pull/3115
- [S31] Java Spring Boot integration: https://docs.temporal.io/develop/java/spring-boot-integration
- [S32] KEDA Prometheus scaler: https://keda.sh/docs/latest/scalers/prometheus/
- [S33] TypeScript SDK README (Node 20/22/24): https://raw.githubusercontent.com/temporalio/sdk-typescript/main/README.md
- [S34] samples-go `dsl`: https://github.com/temporalio/samples-go/tree/main/dsl
- [S37] temporalio/api `workflowservice/v1/service.proto`: https://github.com/temporalio/api/tree/master/temporal/api/workflowservice/v1
- [S38] `service/frontend/http_api_server.go` @v1.32.2
- [S39] `@xyflow/react` changelog (12.12.1 2026-11-02; 13.0.0 2026-11-16; 13.0.3 2026-11-23): https://github.com/xyflow/xyflow/blob/main/packages/react/CHANGELOG.md
- [S40] elkjs on npm (0.12.1 2026-10-28; 0.12.2 2026-11-25; 0.13.0 not `latest`): https://www.npmjs.com/package/elkjs
- [S41] @dagrejs/dagre on npm: https://www.npmjs.com/package/@dagrejs/dagre
- [S42] alexandrevilain/temporal-operator (v0.22.0, "up to 1.28.x"): https://github.com/alexandrevilain/temporal-operator
- [S43] temporal-worker-controller releases: https://github.com/temporalio/temporal-worker-controller/releases
- [S44] Temporal CLI releases (v1.10.1 2026-11-13): https://github.com/temporalio/cli/releases
- [S45] grpc-gateway CVE-2026-37236: https://osv.dev/vulnerability/CVE-2026-37236
- [S47] Crossplane v2.5.0 `internal/controller/apiextensions/composite/reconciler.go:662-712`: https://github.com/crossplane/crossplane/tree/v2.5.0
- [S48] Argo Workflows v4.1.6 `pkg/apis/workflow/v1alpha1/workflow_types.go:2344-2413`: https://github.com/argoproj/argo-workflows/tree/v4.1.6
- [S49] Kubernetes `SelfSubjectReview` (authentication.k8s.io/v1): https://kubernetes.io/docs/reference/access-authn-authz/authentication/#self-subject-review
- [S50] Keycloak token exchange (standard token exchange, audience downscoping, subject-token audience rule): https://www.keycloak.org/securing-apps/token-exchange
- [S51] Temporal server upgrade guidance ("Upgrade one minor version at a time"): https://docs.temporal.io/self-hosted-guide/upgrade-server

**Repository references** (read-only, 2026-11-29):
- adhar: `docs/design/0026-workflows-and-gamedays.md`, `docs/design/0025-batch-platform.md`, `platform/stack/packages/application/argo-workflows/**`, `platform/controlplane/configuration/{xrd,compositions/{project,organisation,team,env,database}}/**`, `platform/workflows/*.go`, `platform/events/taxonomy.go`, `cmd/{workflow,batch,auth}/**`, `hack/crossplane/values*.yaml`, `platform/controllers/adharplatform/stack_invariants_test.go:272-292`, `platform/stack/adhar-appset-{local,production}.yaml`, `platform/stack/packages/{data/airbyte,data/kafka-operator,security/keycloak}/**`, `go.mod`.
- adhar-console: `modules/platform/src/workflows/**`, `apps/console/app/server/{workflows/**, k8s/gateway.ts, workspace/keycloak-admin.ts, proxy.ts, tool-registry.ts, scorecards.ts}`, `packages/auth/src/server.ts`.
- adhar-kit: `adhar-kit-{parent,bom,batch,dapr,tracing,test-commons}/**`.
- adhar-templates: `templates/springboot-{batch-service,web-service}/**`.

---

## Appendix A. Review dispositions

The adversarial review of 2026-11-29 checked the first draft against upstream source and the repositories. It confirmed every pin and date (server v1.32.2 2026-11-02, CVE fix v1.32.0 2026-09-11, chart 1.8.0 2026-11-03, UI v2.58.1 2026-11-06, Go SDK v1.52.0 2026-11-24, Java SDK v1.41.1 2026-11-16, CLI v1.10.1 2026-11-13, `@xyflow/react` 12.12.1 2026-11-02, elkjs 0.12.1 2026-10-28), and upheld D-4, the version floor, the search-attribute budget, the Go interpreter, the package shape and the dynamic-config keys. Each finding and what this revision did with it:

| # | Sev. | Finding (short) | Disposition | Where / why |
|---|---|---|---|---|
| 1 | CRIT | A tenant can declare a `TemporalNamespace` and grant itself another namespace | **Accepted** | P6 (Crossplane only, adhar-system only, fail closed); identity derived from the owning Project and the target Namespace's labels and uid (§6.2); `TestTenantCannotDeclareATemporalNamespace`; the pre-existing class handed to the tenancy lane (§12.3) |
| 2 | CRIT | Any `write` holder can forge snapshot, results and approvals | **Changed (option 2)** | People hold no Temporal `write` (D-35, INV-T2); `<ns>.adhar` has one writer, the interpreter (D-36, INV-T4); interpreter credentials in adhar-system (D-37); the BFF signing key is gone; T-5, T-9 rewritten. Option 1 (custom authorizer) stays the R-3 fallback. |
| 3 | CRIT | `schedule` and `parent` provenance forgeable; V-11 answered no | **Accepted** | `DescribeSchedule` and `DescribeWorkflowExecution` with the interpreter's credential (§7.5); only the interpreter can create schedules or children; V-11 closed with `validator.go:132-139` |
| 4 | HIGH | Reserved names not refused (`temporal-system`) | **Accepted** | INV-T16 denylist in composition and provisioner before any call; refuse when no uid; `temporal-system:*` only in static config; `TestReservedTemporalNamespaceNamesAreRefused` |
| 5 | HIGH | Deprecate-on-delete Job can never run | **Accepted** | Sweeper CronJob (D-23, D-39) with refusal on "could not ask"; `TestDeletingAProjectRevokesItsTemporalRoles` (unit + live T1). Function-controlled deletion (alpha) not enabled: a platform-wide alpha flag for one package is the larger risk. |
| 6 | HIGH | Descriptor gate deletes tenant wiring | **Accepted** | Descriptor `Delete=false,Prune=false`; sticky gate from observed resources (§6.1); T0 acceptance 9; `TestTemporalGateIsSticky` |
| 7 | HIGH | Chart keys misplaced; TLS keys missing | **Accepted** | §5.2 rewritten against `values.yaml`/templates; `serverName` and `web.tls` added; rendered-config assertions (§5.1 step 4, V-24) |
| 8 | HIGH | Database XR rejected; wrong owner | **Accepted** | §5.4 copies `archive-db.yaml:83-106`: `storageSize`, `masterUsername: temporal`, `SkipDryRunOnMissingResource`, `resources`; guard named in T0-2 |
| 9 | HIGH | `Validate` in workflow code; CAN loses snapshot | **Accepted** | `Validate` in the start activity with its verdict recorded (§7.4–§7.5); snapshot carried through CAN; snapshot cap lowered to 256 KiB; `TestTighterRulesDoNotBreakRecordedRuns`, `TestContinueAsNewCarriesTheSnapshot` |
| 10 | HIGH | Restarts spend retries; re-attach can double-run | **Accepted** | Infra vs user retries split (§7.3); Job name without the Temporal attempt, create-or-get with label search (§7.11); T1 acceptance 4 kills within 15 s |
| 11 | HIGH | Shard measurement needs the T1 interpreter | **Accepted** | T0-11 load generator (own Go module) |
| 12 | HIGH | Retry mapping and its guard wrong | **Changed** | Because of #10, user retries are now the workflow's loop, not `RetryPolicy`; the semantics match the review's fix (`cap` per interval, `maxDuration` total, `OnTransientError`, unset → `OnFailure`, expression `limit` resolved at start); `TestRetryMappingMatchesArgoSemantics` |
| 13 | MED | Fencing does not address the CVE | **Accepted** | 7246 closed to everyone; floor and empty allow-list named as the controls (F-1); `TestInternalFrontendHTTPIsUnreachable`; Nexus callbacks noted (D-13) |
| 14 | MED | F-6 out of date; principal propagation exists | **Accepted** | F-6 rewritten; propagation on (D-25, §5.2); V-30. Used for audit display; identity for decisions comes from the API server (D-35). |
| 15 | MED | Archived reads need root credentials in the frontend | **Accepted** | Scoped RustFS user or no archival read; root never in a Temporal pod; per-service `additionalEnv` (D-24, §5.9) |
| 16 | MED | "Readable only by X" false in adhar-system; R-13 too broad | **Accepted** | Dedicated provisioner Secret; signing key removed (no longer exists); T-14 reworded to "any adhar-system workload with secret read"; R-13 drops `manage-users`; group mappings stay with the console's existing admin path (§4.4) |
| 17 | MED | Revocation takes up to 30 minutes | **Accepted** | Revocation window documented (§4.3); worker lifespan 300 s (D-21); T1 acceptance 1 reworded. Human tokens now carry only `read`. |
| 18 | MED | Multi-purpose token forwarded; no bearer support | **Accepted** | Token exchange to `aud: temporal` (D-11, F-19, V-2); CLI bearer with audience allow-list (`bearer.ts`, V-31); V-10 closed |
| 19 | MED | Native UI is a public route to Temporal | **Accepted** | Credential-less oauth2-proxy with staff groups (D-12, §5.6); staff hold `read` only, so mutations fail server-side regardless |
| 20 | MED | Interpreter egress vs HTTP steps; SSRF | **Accepted** | HTTP and http-check run as token-less step Jobs in the tenant namespace (D-19, INV-T15); T1 precondition: egress fix landed |
| 21 | MED | History bound false at the caps | **Accepted** | Total-activity cap 2,000, in-workflow fan-out ≤ 100, event estimate validated (§7.8) |
| 22 | MED | Query polling scales with viewers | **Accepted** | Live graph from one shared history long-poll per run; the `adhar.graph` Query dropped (§8.7) |
| 23 | MED | `interpreter: auto` removes the worker under open runs | **Accepted** | Sticky interpreter; removal only after a visibility check (§6.3 step 5) |
| 24 | MED | Stack-wide probe rule fails 68 untouchable files | **Accepted** | Rule scoped to `application/temporal/**` (T0-8); stack-wide clean-up is T6-14 |
| 25 | MED | T3-B not file-disjoint; jumps the queue | **Accepted** | T3-B re-cut by file with explicit order; B1 alone; T3-B waits for the user (Q-8, D-5) |
| 26 | MED | Event topic assumed to exist | **Accepted** | §2.1 corrected (six topics, no `adhar.workflow`); T1-8 adds taxonomy, types and `KafkaTopic` unless 0026 lands them first |
| 27 | MED | "Lossless" overclaims | **Accepted** | Wrapper for `outputs.result` and `valueFrom.path`; `retryStrategy.expression` refused; "stated differences" row; corpus cases (§7.2, §7.11) |
| 28 | MED | Durability, restore, upgrades unspecified | **Accepted** | Two CNPG instances in production; restore effects and runbook (§5.4); T6-12 drill; minor-step generator check (F-20, verified against Temporal's upgrade guide) |
| 29 | MED | Footprint grows with namespaces; KEDA available | **Accepted** | KEDA scale-to-zero in T1 for production (D-40) with a Prometheus trigger that needs **no** Temporal credential (§6.3); V-28 |
| 30 | MED | Approvers read from the current object | **Accepted** | Interpreter checks the frozen snapshot; console pre-check reads the run (§7.6); `TestApproversAreReadFromTheFrozenRun` |
| 31 | MED | Unsigned Updates burn the Update budget | **Changed** | Moot under #2: only the interpreter can send Updates in `<ns>.adhar`, one per admitted `DurableApproval`, bounded by quota; the validator still refuses seen uids (§7.6, §7.8) |
| 32 | LOW | Kyverno field misspelled; status subresource | **Accepted** | `evaluation.background.enabled: false`; P1 matches `durableworkflows` only (§5.10) |
| 33 | LOW | SQL TLS not verified | **Accepted** | CNPG CA mounted, `enableHostVerification: true`, `serverName` (§5.2) |
| 34 | LOW | Cross-namespace commands not pinned | **Accepted** | Pinned false; `TestCrossNamespaceCommandsStayOff`; the code-workflow node uses an activity instead (§7.3) |
| 35 | LOW | Checks closable; wrong line; missing OTel pin | **Accepted** | V-15, V-17, V-25 closed (§13.3); `:1674`; `contrib/opentelemetry` v0.9.0 pinned (D-6, verified 2026-11-16, requires SDK ≥ v1.51.0) |
| 36 | LOW | Freshness rule uneven | **Accepted** | D-38: newest release ≥ 14 days old on the package's start date; security releases exempt. Go SDK v1.52.0 eligible from 2026-12-08 (v1.51.0 before); elkjs 0.12.2 from 2026-12-09. |
| 37 | LOW | Kit: OTel module; test-commons spread | **Accepted** | `temporal-opentelemetry` 1.41.1 instead of the OpenTracing shim; `temporal-testing` optional in test-commons (§10.2) |
| 38 | LOW | T0-6 claims `values.yaml` | **Accepted** | T0-6 writes the README only; T0-1 sole owner (§14) |
| 39 | LOW | Schedules break after a promotion | **Accepted** | Schedule starts take the current object (their provenance is verified instead of a static hash); the reconcile updates schedules on `spec-hash` change; alert (§4.5, §7.5, T5-1) |
| 40 | LOW | Worker secrets never rotate | **Accepted** | T6-13 through `adhar-credential-rotation`; 300 s lifespan makes rotation seamless |
| 41 | LOW | INV-T13 misses remote-returned secrets | **Accepted** | Documented residual; HTTP output allow-list; inspector warning (§7.11) |
| 42 | LOW | ADR overclaims | **Accepted** | ADR Consequences reworded: the provisioner credential is named; isolation is stated as "people read only; one writer per canvas namespace", not "the same as Kubernetes RBAC by construction" |

**Not changed, with reasons.** None of the review's findings was rejected. Two were satisfied differently from the review's suggested fix: #12 (the mapping now feeds the workflow's retry loop, because #10 removed user retries from `RetryPolicy`) and #31 (made moot by #2). For #5, the review offered three options; this revision chose the sweeper over enabling Crossplane's alpha function-controlled deletion, because that flag would change deletion behaviour for every XR on the platform to fix one package.
