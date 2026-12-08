# ADR-0029: Temporal runs alongside Argo Workflows; the canvas runs on it through a platform interpreter; Temporal namespaces per project namespace, with people on read only

- **Status**: Accepted (2026-12-07). The T1 acceptance passed on a throw-away Kind cluster (design §13.3.2), and `temporal` has been enabled in the production profile since then (opt-in locally from 2026-12-08: ~0.4 CPU idle on a laptop). Still open under [Verification](#verification): the replay-corpus guards (T1 acceptance 7), scale to zero (8), and a run on a cloud cluster. The phase status is in [design 0029 §14](../design/0029-temporal-durable-workflows.md#14-phased-implementation-plan).
- **Date**: 2026-11-29 (revised the same day after an adversarial review; design Appendix A)
- **Owners**: Platform Engineering
- **Design**: [docs/design/0029-temporal-durable-workflows.md](../design/0029-temporal-durable-workflows.md). Citations `[S#]` share that design's numbering (§16 there).
- **Related**: [ADR-0004](0004-applicationset-package-model.md), [ADR-0005](0005-crossplane-v2-namespaced.md), [ADR-0008](0008-keycloak-platform-identity.md), [ADR-0011](0011-shared-platform-namespace.md), [ADR-0014](0014-package-lifecycle-operations.md), [ADR-0026](0026-concept-hierarchy.md), [ADR-0028](0028-batch-scheduler.md); design [0026](../design/0026-workflows-and-gamedays.md) (Argo Workflows)
- **Numbering note**: Design 0026 proposed taking ADR-0029 for its own Argo decision (`0026-workflows-and-gamedays.md:53`), but that ADR was never written. The user fixed this number for Temporal on 2026-11-29. 0026's record should take **ADR-0030** (design Q-9). It does: [ADR-0030](0030-argo-workflows-orchestration-engine.md).

## Context

On 2026-11-29 the user asked for "fully support of custom workflow using Temporal open source … full integration, templates, monitoring, composability", and for a better drag-and-drop builder. Four decisions were then made by the user:

1. Temporal runs **alongside** Argo Workflows; it does not replace it.
2. The builder targets Temporal through an **interpreter** workflow.
3. The tenant boundary is a Temporal namespace **per project** (rather than per organisation).
4. The work follows the current tenancy fixes: a design first, then a phased multi-agent build.

The platform constraints that shape the rest:

- **Argo Workflows** (v4.1.6, design 0026) is the platform's orchestration engine, and W1/W2 of the console Workflows module are built. It is pod-per-step, with short approvals but no signals, Updates, durable timers of months, or saga compensation.
- **The tenancy model** (ADR-0026) puts each project in a home namespace and one `<project>-<env>` namespace per environment. Teams are `admin` in home, dev and test, and `view` in prod by default.
- **Three tenant-isolation gaps are being closed in parallel:** egress, single-tenant LGTM, and a console tool proxy that injects admin credentials for any signed-in caller. Nothing new may reopen them.
- **Temporal's security model** at server 1.32.2 [S13]:
  - The stock server builds a role-based authorizer and a JWT claim mapper from config. It checks `aud` when configured and never checks `iss`.
  - Permissions are per Temporal namespace (`<ns>:read|write|admin`), with no task-queue scoping. `temporal-system:*` applies to every namespace.
  - **`write` is broad.** It lets its holder poll any task queue in the namespace, answer workflow tasks, and complete or fail any activity by id (`common/api/metadata.go:79-88`). Workflow code therefore cannot protect itself from another `write` holder in its own namespace.
  - Workflow code cannot see who sent a Signal or an Update. Since 1.32 the server can stamp the authenticated principal on history events, but the Go SDK does not expose it.
  - There is no admission layer. The internal-frontend grants admin without the authorizer.
- **CVE-2026-87858** (fixed in 1.32.0) let write access in one namespace reach the internal admin API through the History service [S5].
- **Crossplane v2.5.0** does not run a composition pipeline when an XR is deleted unless an alpha flag is set (`composite/reconciler.go:662-712` [S47]), and the platform does not set it.

## Decision

1. **Temporal 1.32.2 runs beside Argo Workflows** as package `application/temporal` in `adhar-system`: the official Helm chart 1.8.0 rendered by a generator that asserts the rendered server config, with UI 2.58.1, a floor of 1.32.0, and one minor version per upgrade.
   - **Persistence:** one CNPG `Database` holds the default and SQL visibility stores, two instances in production, TLS verified against the CNPG CA.
   - **Archival:** to RustFS with a user scoped to the archive bucket, decided before the first namespace exists. The RustFS root credential never enters a Temporal pod.
   - **Hardening:** probe timeouts made explicit, no admin-tools, server-internal ports fenced to server pods, the internal-frontend's HTTP port closed to everyone, an empty callback allow-list, and cross-namespace commands pinned off.
   - **Division of work:** Argo keeps pod-per-step DAGs, batch orchestration, game days and the step catalogue. Temporal takes durable, long-running, human-in-the-loop and code-first work. Dapr Workflows stays supported for existing Dapr users.
2. **The canvas runs on Temporal through a platform-owned interpreter** (*user-decided*).
   - **The interpreter** is a Go workflow, `adhar.interpreter`, shipped in the platform image.
   - **What it executes:** `DurableWorkflow` documents (`workflows.adhar.io/v1alpha1`, a plain CRD) written in Argo's DAG vocabulary, so the console designer's YAML-first model is reused.
   - **Start:** from an admitted request. A start activity reads the object, checks its spec hash, **validates it** and freezes the snapshot and the verdict into history, so later rule changes never alter a replay. Continue-as-new carries the snapshot.
   - **Steps** run as Kubernetes Jobs in the tenant namespace under a token-less service account, HTTP steps included. The interpreter's own identity is never lent to a definition. User retries follow Argo's semantics and are counted by the workflow, so worker restarts never spend them.
3. **Temporal namespaces per Kubernetes namespace a Project owns** (home and each `<project>-<env>`), composed by the Project through a `TemporalNamespace` XR. Each Kubernetes namespace `<ns>` gets two:
   - `<ns>.adhar` for canvas runs, where **the interpreter's client is the only `write` holder**;
   - `<ns>` for the team's code-first workers.

   Further rules:
   - **Within the user's decision:** this applies the "per project" boundary at the granularity Temporal's authorizer can enforce. A shared namespace would let a dev-tier writer poll prod queues, or let a team worker answer the interpreter's tasks. The user is asked to confirm (Q-1).
   - **Only Crossplane may create a `TemporalNamespace`.** A fail-closed policy enforces this. The composition derives identity from the owning Project and from the target Namespace's labels and uid, and refuses reserved names.
   - **Deletion is cleaned up by a sweeper,** because Crossplane runs no pipeline on delete. The sweeper deprecates the Temporal namespaces and revokes their roles and clients.
   - **The descriptor gate is sticky,** so disabling the package never deletes tenant wiring.
4. **People never hold Temporal `write` or `admin`.**
   - **Roles.** A person gets `read` on both Temporal namespaces wherever they hold Kubernetes `view` or more. Platform staff hold `temporal-system:read`. Only the provisioner client holds `temporal-system:admin`.
   - **Actions.** Every human action is a Kubernetes object created as the person: `DurableRun` (start), `DurableApproval` (approve or reject) and `DurableRunAction` (signal, cancel, terminate, reset).
     - A fail-closed Kyverno policy requires each object's `spec.actor` to equal the API server's `request.userInfo`.
     - Kubernetes RBAC decides who may create which kind, through aggregated roles plus an approver role bound to each environment's approver groups.
     - The interpreter carries out the request with its own credential and re-checks approver membership and separation of duties against the frozen run.
     - Schedule and parent provenance are verified with the interpreter's own credential, never read from client-settable attributes.
   - **Reads.** The console BFF exchanges the person's session token for an `aud: temporal` token (Keycloak standard token exchange) and calls only read APIs. There is no service fallback and no tool-proxy entry. The CLI writes through its own kube client and reads through the BFF with an audience-checked bearer.
   - **Native UI.** It is for platform staff only, behind a credential-less oauth2-proxy gate, and cannot mutate anything because staff hold `read` only.
5. **Workers and the rest of the integration:**
   - **Workers.** Each interpreter runs in `adhar-system`, one Deployment per Kubernetes namespace, with its own Keycloak client and secret out of tenant reach. It is sticky once deployed and scales to zero through KEDA in production, using a Prometheus trigger that needs no Temporal credential. Each team worker (`DurableWorker` XR) has its own client and namespace-local secret, never the organisation-wide store. Worker tokens last 300 s.
   - **Console:** one Workflows module with an Engine facet and an engine adapter in the designer, plus builder upgrades on both engines.
   - **CLI:** `adhar workflow … --engine temporal` for parity.
   - **adhar-kit:** a Java-only `adhar-kit-temporal` 0.1.0 module wrapping `temporal-spring-boot-starter` 1.41.1.
   - **Templates:** a `springboot-temporal-worker` template declaring a `DurableWorker`.
6. **Pins** follow one rule: a work package adopts the newest release at least 14 days old on its start date. Security releases are exempt and are adopted within 14 days.

## Alternatives considered

| Alternative | Why not |
|---|---|
| Replace Argo with Temporal | The user decided alongside. Argo's Kubernetes object model (Kyverno admission, Argo CD sync, the gateway reading runs as the user) serves pod DAGs and game days, and Temporal has no equivalent. |
| Canvas stays Argo-only; Temporal code-first only | The user chose the interpreter. Code-first workflows still appear on the canvas as nodes. |
| Interpreter executes real `WorkflowTemplate`s | It would accept Argo semantics it cannot honour, and Argo would still serve the object. |
| Interpreter in Java (adhar-kit) or TypeScript | Java needs a JVM per worker and ties platform releases to the kit, which stays at 0.1.0. The TypeScript SDK needs Node, not Deno [S33]. |
| Literally one Temporal namespace per project | Temporal authorises per namespace, so dev and prod would share task queues and credentials. Keeping it needs a custom authorizer: a platform-owned server image rebuilt for every security release. Kept as the fallback if the user insists (R-3). |
| One namespace per organisation | User-decided against: coarser than project isolation. |
| One Temporal namespace per Kubernetes namespace, shared by people, team workers and the interpreter (the first draft) | Any `write` holder there could answer the interpreter's workflow tasks and complete its activities by id, so snapshots, step results and approvals could be forged regardless of any check in workflow code. |
| People hold Temporal `write`, with approvals protected by a BFF-signed assertion (the first draft) | Whoever answers the workflow task decides whether the assertion is checked. The assertion also needed a signing key in a shared namespace. |
| A custom authorizer restricting the interpreter's queues to its own client | Works, but it is the platform-owned server image of R-3, on Temporal's security-release cadence. The stock server suffices once people are off `write`. Kept as an option (T6-3). |
| Enable Crossplane's alpha function-controlled deletion for cleanup | It changes deletion behaviour for every XR on the platform to fix one package. A sweeper is local and fails closed. |
| Interpreter Deployments in the tenant namespace | A dev-tier admin could read its Secret or replace its image and gain `write` on the canvas namespace. |
| Community `temporal-operator` for namespaces | v0.22.0 supports Temporal only up to 1.28, below every CVE floor [S42]. |
| A shared platform worker polling every namespace | One process holding `write` on every tenant namespace and reading every history: the shared-credential class of gap being removed. |
| Tenants on the native Temporal UI | The UI lists every namespace through `temporal-system:read`, and an authorizer can only allow or deny, not filter. |
| Console through a service token, or forwarding the session token | The first is the tool-proxy flaw again. The second hands Temporal a token that is also the user's kube-apiserver credential. Token exchange gives a token for Temporal only. |
| OpenSearch visibility | Off in the local profile, so it would split the design by profile. A later dual-visibility option. |

## Evidence

- **Versions.** Re-checked against upstream on 2026-11-29 [S1][S3][S4][S21][S28]:

  | Component | Version | Released |
  |---|---|---|
  | Server | v1.32.2 | 2026-11-02 |
  | Chart | `temporal-1.8.0` | 2026-11-03 |
  | UI | v2.58.1 | 2026-11-06 |
  | Go SDK | v1.52.0 | 2026-11-24 (eligible from 2026-12-08; v1.51.0 of 2026-11-10 before that) |
  | Go `contrib/opentelemetry` | v0.9.0 | 2026-11-16 |
  | Java SDK | v1.41.1 | 2026-11-16 |
- **Authorisation model** (`cmd/server/main.go:197-232`, `common/authorization/*`, `common/api/metadata.go:70-165` @v1.32.2 [S13]):
  - `ListNamespaces` is cluster-scoped;
  - polling, responding and completing activities by id need `write`, while queries and history need `read`;
  - `aud` is checked when configured, and `iss` is not;
  - `TemporalScheduledById` is client-settable (`common/searchattribute/validator.go:132-139`).
- **Chart.** Chart 1.8.0 `values.yaml` and its templates [S3]: probes without `timeoutSeconds`; the schema Job as a pre-install hook; `numHistoryShards` under `server.config.persistence`; archival and namespace defaults under `server`; TLS `serverName` required.
- **Crossplane deletion:** `internal/controller/apiextensions/composite/reconciler.go:662-712` @v2.5.0 [S47].
- **Keycloak token exchange:** "enabled by default"; the `audience` parameter downscopes; the subject token must name the requester as audience [S50].
- **Repository facts:**
  - the Project composition's namespace and access rules (`compositions/project/local.yaml:115-126, 163-185, 279-280`) and its AppProject allowing every namespaced kind (`:785-788`);
  - `ClusterSecretStore tenant-<org>` serves one Secret to every namespace of an organisation (`compositions/organisation/local.yaml:215-223, 544-571`);
  - the tool proxy injects per-tool credentials (`adhar-console apps/console/app/server/proxy.ts:319-341, 496-506`);
  - the console's session token is its kube-apiserver credential (`k8s/gateway.ts:412`);
  - 0026's non-goal "no Temporal" (`0026…md:86`) and its Dapr row (`:227`), which this ADR amends.

## Consequences

### Positive

- Durable, human-in-the-loop, months-long workflows become self-service, both drawn and coded, in one catalogue, one runs list, one CLI and one set of dashboards.
- **People can read Temporal only where they can view the namespace, and can act only through Kubernetes objects** that RBAC authorises, Kyverno binds to their real identity, and the API server audits. In each canvas namespace exactly one workload holds `write`, so a canvas run's definition, results, approvals and provenance cannot be forged by anyone outside the platform.
- No BFF signing key exists. The console holds no Temporal credential of its own.
- The console's designer, model, validation pipeline and corpus are reused rather than duplicated. The builder upgrade benefits Argo users too.
- A single canvas composes Argo templates, BatchJobs, code-first workflows and durable steps.

### Trade-offs and risks

- **Isolation is not "the same as Kubernetes RBAC by construction".** Temporal `write` is broader than Kubernetes `edit` for any code that holds it. This design contains that by giving `write` only to workloads, each bound to one Temporal namespace. Inside a code namespace `<ns>`, every `write` holder (the team's workers, and in dev and test the team itself, which can read the worker Secret) can act on every code-first run there. That is Temporal's own model, and it never reaches the canvas namespace.
- **Platform credentials exist and are named.**
  - The provisioner client holds `temporal-system:admin` plus Keycloak management of the `temporal` client and of `temporal-w-*` clients. It is in a dedicated Secret in `adhar-system`, readable by any adhar-system workload with secret read, which is platform trust.
  - If Keycloak's fine-grained permissions cannot narrow it, the fallback is `manage-clients`, which is platform-admin-equivalent. It is never `manage-users`.
  - Interpreter client secrets live in `adhar-system` on the same terms.
- **Kyverno becomes a dependency of every start and approval.** The policy fails closed, so an outage blocks actions rather than admitting forged ones.
- **People cannot use the `temporal` CLI to change anything on the platform server.** Local development uses `temporal server start-dev`.
- **The canvas cannot call a team's code activities** until Temporal Nexus arrives (T6). It calls code workflows.
- **Footprint.** A second engine adds five server services, a two-instance CNPG cluster, a UI proxy, and one small interpreter pod per namespace that holds definitions or workers, scaled to zero in production. The control plane is already the binding constraint, so T0 measures first and the local profile stays off by default.
- **Irreversible settings.** Several choices are permanent once made, so each is measured before the first install: the history shard count and each namespace's archival URI. PostgreSQL 18 is untested upstream.
- **Revocation is bounded by token lifespans:** up to the realm's 30-minute lifespan for a person's `read`, 300 s for a worker's `write`. Kubernetes RBAC on actions applies immediately.
- **Platform staff can read tenant payloads** through `temporal-system:read`, as they can read Secrets today. A payload codec is deferred (Q-7).
- **Two Temporal servers run in production** (Airbyte bundles its own) until a later change moves Airbyte.
- **The phases depend on parallel work.** They start after the tenancy fixes. T1 needs the egress fix, and `DurableWorkflow` publishing depends on 0026 W3. The builder upgrade waits for the user to place it in the queue.

## Verification

This ADR is accepted when the design's T1 acceptance passes on a live cluster:
- people's tokens carry `read` only, mirroring namespace access;
- cross-project and dev→prod tokens are denied, and a team worker's token is denied `write` APIs on the canvas namespace;
- a request with a forged actor, an approval from an unlisted group and a self-approval are refused;
- a container step survives a worker crash at any point without running twice or spending a user retry;
- deleting a project revokes its roles and clients, and name reuse across organisations is refused;
- a tenant-declared `TemporalNamespace` is refused at admission;
- the replay corpus guards, including a rule change against recorded runs, are mutation-tested.

The T0 checks V-1, V-2, V-4 to V-6, V-9, V-13, V-14, V-24 and V-30 must be recorded with evidence before the first install.

### T0 outcome (2026-12-02, throw-away Kind cluster)

Recorded with commands and observed output in the design, §13.3.1. In short:
- **Held:** PostgreSQL 18.7 on CNPG with verified TLS (V-1); token exchange yields
  a top-level `permissions` claim with composites expanded and `aud: temporal`
  (V-2); s3store archival on RustFS with a bucket-scoped user, archived reads and
  queries (V-4); bearer authorisation on the frontend HTTP API (V-5); principal
  propagation (V-30); the generator's rendered-config assertions (V-24); 128 shards
  (V-6).
- **Changed the build:** the server does not re-read rotated certificates unless
  `global.tls.refreshInterval` is set (V-13); the internal-frontend needs the archive
  credential, because `UpdateNamespace` validates the archival URI there (V-14); the
  UI rejects any bearer without its own client id in `aud` (V-3).
- **Refuted, changes T1:** Keycloak FGAP v2 cannot confine the provisioner to
  client `temporal` and `temporal-w-*` clients (V-9). The provisioner therefore
  holds `temporal-system:admin` only, and Keycloak-side provisioning moves to the
  keycloak package's reconciler (design §13.3.1, "V-9 consequence").

## Sources

See design 0029 §16. The key ones:
- [S1] https://github.com/temporalio/temporal/releases/tag/v1.32.2
- [S3] https://github.com/temporalio/helm-charts/tree/temporal-1.8.0/charts/temporal
- [S5] https://api.osv.dev/v1/vulns/CVE-2026-87858
- [S6] https://docs.temporal.io/self-hosted-guide/security
- [S13] https://github.com/temporalio/temporal/tree/v1.32.2
- [S21] https://github.com/temporalio/sdk-go/releases
- [S28] https://github.com/temporalio/sdk-java/releases
- [S33] https://raw.githubusercontent.com/temporalio/sdk-typescript/main/README.md
- [S42] https://github.com/alexandrevilain/temporal-operator
- [S47] https://github.com/crossplane/crossplane/tree/v2.5.0
- [S50] https://www.keycloak.org/securing-apps/token-exchange

## Status note (2026-12-08)

T1 was built on 2026-12-04 and its acceptance is recorded in the Status line. `platform/workflows/durable` runs a `DurableWorkflow` from `DurableRun`/`DurableApproval`/`DurableRunAction` request objects through a per-namespace interpreter, with steps as Jobs using the small `cmd/adhar-step` binary. Schedules (T5), continue-as-new and the replay history corpus are deferred. The `temporal` package (`application/temporal`) is `enabled: "true"` in `adhar-appset-production.yaml` and opt-in locally. Argo CD health checks for `TemporalNamespace`/`DurableWorker` are in `hack/argocd/values*.yaml` but not yet in the generated install manifests, so Argo CD treats those kinds as Healthy as soon as they exist.
