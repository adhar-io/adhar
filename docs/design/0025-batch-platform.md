# Low-Level Design — Adhar Batch: Spring Batch through adhar-kit, scheduled by Volcano

Detailed design for [ADR-0028](../adr/0028-batch-scheduler.md) (the scheduler decision). This is the single, authoritative design for batch on Adhar: goals and invariants, architecture and ownership, the scheduler integration, the `adhar-kit-batch` API, the self-service model (Application `type: batch` and the `BatchJob` XRD), the Console Batch area, the `adhar batch` CLI, the golden-path templates, security, observability, failure modes, capacity, a phased plan with acceptance criteria, and a per-repository work breakdown precise enough to hand to implementation agents.

| | |
|---|---|
| Status | **Closed at logical feature-completeness on 2026-11-22 (§15.2); re-checked against the tree on 2026-12-08.** Phases 0–3, the Quartz addendum and the platform items of Phase 4 are built; eight items are deferred (CL-1 to CL-8), each with the condition that reopens it. Evidence on 2026-12-08: `cmd/batch/` (run, stop/resume, restart, hold/release, queues, gang, backfill, DLQ, archive, schedules, smoke, step); `compositions/batchjob/kubernetes.yaml` (native and Volcano branches); `core/adhar-batch` enabled in both profiles; `core/volcano` v1.16.0 and `adhar-batch-volcano` **enabled in production since 2026-11-19** by maintainer sign-off (§4.6, R1), off locally; `make e2e-batch`, `e2e-batch-volcano` and `e2e-volcano-rehearsal`. Still owed: the live acceptance A1.1–A1.10 and AQ.8 on a cluster, and A4.8, A4.26 (live). **Live on EKS 1.37, production profile (2026-12-10):** A1.4, A1.6, A1.10 (app-ci 17/0, Kargo dev → test → prod with the batch verification), A1.8's no-scale-up half (a Pending dev batch pod ignored, an unlabelled one counted at once), A4.26 (152 run summaries at `<ns>/<job>/<businessDate>/<run>.json` in RustFS); Volcano A2.1, A2.2, A2.3, A2.5, A2.9, §10.3, DEC-3 and stop/resume pass. Open: A1.5 (the batch skeletons lacked `spring-boot-opentelemetry`, so no run metric left the pod; fixed in adhar-templates, needs its push), A1.8's drain half and A2.6 (the cluster sat at maxWorkers), A2.4/A2.7 (the harness's bare prod gang needs an RBAC-bound cluster-admin; an EKS access entry is not one), A2.10 (it removes the whole `volcano` element, whose cascade deletion wedges on the root queue's child queues; skipped on clusters the suite did not create until the descriptor ships in `adhar-batch-volcano`, FU-13), AQ.8 (Kind). **Live on bring-your-own hosts (custom, kubeadm 1.37.4, production profile, 2026-12-15):** A1.7 (scaffold to Ready), Volcano A2.1, A2.4/A2.7 (prod reclaimed in 10 s; the dev run's execution STOPPED, then COMPLETED, its eviction not counted against `backoffLimit`; needs a run that outlives the reclaim — 5,000,000 rows on 8-vCPU workers), A2.5, A2.9, A2.10 (the descriptor now ships in `adhar-batch-volcano`, FU-13: that element switched off, jobs re-rendered on the native path, switched back on) and §10.3 and both DEC-3 checks; the CLI half of AQ.8 (`adhar batch schedules` lists an `inServiceBatch` service's schedules for a user who may list the namespace's ConfigMaps and refuses one who may not). Two defects it found are fixed: `adhar up` measured the batch ceiling before the CNI (every node tainted not-ready), and a LOWERED ceiling deadlocked against Volcano's webhook because Team leaves copied the live root (the descriptor's `ceilingCPU`/`ceilingMemory` now cap the leaves first). Still open: A2.6 (needs a cluster with autoscaling below maxWorkers; planned on Civo compute) and the Console half of AQ.8. The earlier status follows for the record. **Proposed.** Phase 1 (native Kubernetes) is implemented in the trees as of 2026-11-14, with its live acceptance (A1.1–A1.10) still to run. Phase 2 (Volcano) is being built: its first stage landed on 2026-11-14 and settled nine decisions (D15–D23, §15.1), which this document now states as built. The in-service Quartz scheduler (§5.20, D24) was added on the same day. Phases 3–4 are forward-looking. User guide: [BATCH.md](../BATCH.md). |
| Pairs with | [ADR-0028](../adr/0028-batch-scheduler.md): Volcano is the batch scheduler; Armada is not adopted. |
| Date | 2026-11-04 |
| Repositories | `adhar` (platform, control plane, CLI) at `6035928` · `adhar-kit` at `910ee6a` · `adhar-templates` at `9c2c404` · `adhar-console` at `9d9877c`. Line references are against these commits; the `adhar` working tree has unrelated uncommitted edits (for example in `cmd/apps/deploy.go`), so its lines may have moved. |
| Companion | [Design 0026](0026-workflows-and-gamedays.md) (Argo Workflows, written in parallel): Argo orchestrates, Volcano schedules, a `BatchJob` run is a workflow step (§12.1). |
| Live evidence | Read-only `kubectl get/describe/top/explain` on the DigitalOcean cluster `64.227.182.201` on **2026-11-03**. On 2026-11-04 that API server no longer answered, and the `adhar` kube context had been rewritten to a different cluster, which was not read. Every live figure below is therefore as of 2026-11-03. |
| Citations | `[S#]` is an external source, listed with its URL and access date in §21. Repository facts cite `path:line` against the hashes above. Statements marked *(decision)* or *(estimate)* are this design's, not a vendor's. |

---

## 0. Summary

Adhar Batch runs Spring Batch jobs as **one Kubernetes run object per job-instance attempt**: a `batch/v1` Job (one pod) or a Volcano Job (a manager plus N workers, gang-scheduled). The pod runs the application's own image with an **adhar-kit runner** that owns parameters, identity, restart, recovery, graceful stop and the exit-code contract. Spring Batch keeps its metadata in a **JDBC JobRepository in the application's own CloudNativePG database** (schema `batch`), so restart semantics belong to Spring Batch; the scheduler only re-runs pods [S67][S70].

Teams declare jobs as a **`BatchJob` XR** in their repository's `deploy/` overlays. Argo CD syncs it, Kargo promotes its image dev → test → prod, and a Crossplane composition turns it into a CronJob (or Volcano CronJob), a run template, a ServiceAccount and alert rules. The composition is the **only** component that names a scheduler: the kit and the templates do not. With no scheduler installed, the composition renders plain Kubernetes objects. That native path is the first thing that ships (Phase 1) and the permanent fallback.

**Volcano** (ADR-0028) adds per-team × per-environment queues, fair share, reclaim of dev/test capacity for prod, and all-or-nothing gangs for remote-partitioned jobs (Phase 2). Production adopts it at Volcano v1.17, the first release planned with Kubernetes 1.37 support (estimated 2027-01-30) [S7], or earlier only if Adhar's 1.37 canary suite passes on a pinned v1.16 patch. *(As built: production took the second route on 2026-11-19, v1.16.0 by maintainer sign-off after it ran healthy on Kubernetes 1.37.2; §15.2, R1.)*

Operations are Kubernetes API calls made **as the user**, from the Console and the CLI alike:

| Operation | Kubernetes action |
|---|---|
| Run now | Create a run from the composed run template |
| Stop / Resume | Suspend / resume the Job (Volcano: `AbortJob` / `ResumeJob`) |
| Restart | Create a new run with the same identifying parameters |
| Hold / Release | Set or remove one annotation on the `BatchJob` |

There is no batch server, no central database holding every team's credentials, and no Spring Cloud Data Flow. SCDF stopped being open source in April 2025 [S81].

Not every job belongs in a pod of its own. A long-running service that needs sub-minute schedules, business calendars or triggers raised by its own events runs those jobs **in-service**, on the kit's embedded scheduler with its Quartz engine: a clustered JDBC job store in the application's own database, the same JobRepository, the same identity and the same meters (§5.20).

Delivery is phased; each phase ships on its own (§15):

| Phase | Scope |
|---|---|
| **0** | Fix the kit's shipped defects |
| **1** | First production batch job on native Kubernetes |
| **2** | Volcano: queues, gang, partitioned template |
| **3** | Enterprise operations: events, calendars, dependencies, backfill, SLA, DLQ replay, retention |
| **4** | Scale and fleet: remote chunking, Karmada placement, batch node pools, lakehouse I/O, lineage |

---

## 1. Goals, non-goals, invariants

### 1.1 Goals

- **G1** — A Java team writes a Spring Batch job against adhar-kit and gets, with no platform tickets, everything below:
  - scheduling with time zones
  - restart from the last commit
  - run history
  - alerts
  - dashboards
  - a Console view
  - CLI operations
  - dev → test → prod promotion
- **G2** — Runs survive what clusters do to pods. OOM kills, preemption, eviction, node drain, SIGTERM and SIGKILL all end in a correct restart with no duplicate output, for writers that share the JobRepository's transaction (§5.9).
- **G3** — Batch cannot hurt the platform:
  - It never preempts a service or a platform pod.
  - It never buys nodes unless it is allowed to.
  - It runs inside queue, namespace-quota and team ceilings.
- **G4** — The definition of a job is code in Git; promotion follows the Release model of ADR-0026. Operating a job (run, stop, restart, hold) is a separate, audited right that never lets an operator run anything other than the deployed definition.
- **G5** — The same objects and verbs in the local profile (Kind; no Kafka, Kargo, Alloy or Volcano) and in production.
- **G6** — The enterprise feature set: calendars, dependencies, backfill, SLA deadlines, dead-letter handling and replay, queues and fair share, gang execution, audit, cost attribution. Each is delivered in the phase that can carry it (§15, §2.3).

### 1.2 Non-goals

- **N1.** A batch server or an SCDF-like control plane. The Console and the CLI are the management plane. SCDF and Spring Cloud Deployer are commercial-only since 2025-04-21 [S81], and the last OSS Kubernetes deployer is 2.9.5 (2024-09-13) [S82].
- **N2.** Spring Cloud Task. It is OSS and active [S83], but Spring Batch 6 and Kubernetes Jobs already provide what it would add here (task records, exit codes).
- **N3.** A workflow/DAG engine of batch's own.
  - Multi-step orchestration (branching, approvals, non-batch steps) belongs to Argo Workflows, designed in parallel in [design 0026](0026-workflows-and-gamedays.md): Argo orchestrates, Volcano schedules, and a `BatchJob` run is a step. This design owns that step (`adhar-batch-steps/run`, §12.1).
  - Data-team DAGs stay in Dagster/Prefect.
  - Batch itself keeps only a narrow `dependsOn` for "B after A for the same business date", evaluated by the batch observer (§12).
  - Volcano JobFlow is not installed (§4.1).
- **N4.** A MongoDB JobRepository, Dapr Jobs as the scheduler, Armada (ADR-0028), Volcano Global [S23], GPU batch, managed file transfer, COBOL conversion.
- **N5.** Kit SDKs in other languages. adhar-kit is Java-only, by the user's standing decision.
- **N6.** A new kit module. Every addition extends `adhar-kit-batch` or the existing module where it belongs (§5.1).

### 1.3 Invariants (each has a test, §17)

- **INV-1 One run object per attempt.** A run is one `batch/v1` Job or one Volcano Job, which executes one Spring Batch JobExecution. Pods never outlive their run object. Jobs carry `ttlSecondsAfterFinished`.
- **INV-2 Restart belongs to Spring Batch.** A retry creates a new JobExecution of the same JobInstance by re-supplying the same identifying parameters [S70]; COMPLETED steps are skipped [S67]. The scheduler only re-runs pods.
- **INV-3 Scheduler-agnostic contract.** No kit class and no template file names Volcano or kube-scheduler. Only the `BatchJob` composition decides `schedulerName`, the queue and the gang shape.
- **INV-4 One transaction for output and progress.** Business writes and JobRepository updates share one DataSource and one transaction manager by default. This is what fences zombie writers (§5.9). Non-transactional writers (S3) must be idempotent or use a staged commit.
- **INV-5 Batch never preempts a pod that is not batch.** Every batch PriorityClass has a value ≤ 0 [S52]. The native classes (`adhar-batch`, `adhar-batch-critical`) carry `preemptionPolicy: Never`, so kube-scheduler never evicts anything for a batch pod. The Volcano classes (`adhar-batch-volcano`, `adhar-batch-volcano-critical`) carry `PreemptLowerPriority`. kube-scheduler never schedules a `schedulerName: volcano` pod, so it never preempts for one, and Volcano chooses reclaim and preempt victims only among the jobs it schedules itself (D15, §4.4). A pending batch pod is a capacity question for queues and the autoscaler, never a priority question against a service. *(Reworded 2026-11-14, D15. Until then it read "Batch PriorityClasses carry `preemptionPolicy: Never`", which also stopped Volcano from reclaiming or preempting between batch jobs.)*
- **INV-6 Every operation is a Kubernetes API call under the caller's own RBAC.** Kyverno stamps the actor on what they create. No platform component reads a team's database.
- **INV-7 Definitions are GitOps; runs are not.** `BatchJob`s live in Git. Run objects are created by controllers or people and are never tracked by Argo CD.
- **INV-8 Local parity.** Every Phase-1 behaviour works in the local profile, where Kafka, Kargo, Alloy, Mimir and Volcano are all off (`adhar-appset-local.yaml`).

---

## 2. Starting point

### 2.1 What exists (verified 2026-11-03/04)

- **adhar-kit-batch 0.1.0** (Boot 4.1.0 parent, Spring Batch 6.0.4, Java 25): 24 main classes, 113 passing tests, 97.2% instruction coverage.
  - Classes: `BatchFacade`, `config.{BatchAutoConfiguration,BatchProperties}`, `scheduler.BatchScheduler`, `lock.{SchedulerLock,JdbcSchedulerLock}`, `operator.BatchOperator`, `metrics.{BatchMetrics,BatchJobStats}`, `listener.*` (3), `event.BatchJobFailedEvent`, `partitioner.AdharRangePartitioner`, `retry.{RetryableStepBuilder,RetryableStepBuilderFactory}`, `reader.*` (4), `writer.*` (3).
  - Paths: `adhar-kit-batch/src/main/java/com/adhar/kit/batch/**`.
- **Defects that block building on it** (detail in §19):

| Defect | What is wrong | Evidence |
|---|---|---|
| **K1** | `adhar.getBatch()` always throws. Nothing constructs `BatchFacade`. | `BatchFacade.java:62-67`, `AdharFacade.java:329-332` |
| **K2** | The auto-configuration declares no `after=`, so its `@ConditionalOnBean(DataSource\|MeterRegistry\|JobOperator)` beans are evaluated before Boot defines those beans [S74]. | `BatchAutoConfiguration.java:67-72` |
| **K3** | It is built on APIs deprecated for removal: `JobLauncher`/`TaskExecutorJobLauncher` (6.2+), `SimpleStepBuilder`/`FaultTolerantStepBuilder` (7.0), and the id-based `JobOperator` methods. | `BatchAutoConfiguration.java:185-204`; Spring Batch 6.0.4 `JobOperator.java:53-338` |
| **K4** | Nothing persists. The kit pulls only `spring-boot-starter-batch`, which is in-memory since Boot 4.0 [S71]. `table-prefix` is never read. | `adhar-kit-batch/pom.xml` |
| **K5** | Its listeners are never attached to a job or step. | |
| **K6** | The embedded cron can double-fire: the lock is released right after an *asynchronous* launch, and each fire uses `run.id = currentTimeMillis`, so it is a new JobInstance every time. | `BatchScheduler.java:116-139` |
| **K7** | Its metrics duplicate Spring Batch's own `spring.batch.*` meters. | |
| **K9** | `adhar-kit-starter` depends on `adhar-kit-batch` non-optionally, so every templated web service carries batch beans. | `adhar-kit-starter/pom.xml:151-155` |
| — | Job parameters are logged at INFO. | |

- **Spring Batch 6.0.4 already provides** what the design builds on:
  - `JobOperator.start(Job, JobParameters)`, `restart/stop/abandon(JobExecution)`, and `recover(JobExecution)` (6.0).
  - `ChunkOrientedStepBuilder` with `faultTolerant()`, `retryPolicy`, `skipPolicy` and `skipLimit`.
  - `JobExecutionShutdownHook` (defined but not registered).
  - `CommandLineJobOperator`.
  - Sources: `JobOperator.java:90,127,199,226,237`, `ChunkOrientedStepBuilder.java:280-370`, `JobExecutionShutdownHook.java`; [S61].
  - `recover` marks every running StepExecution (partitions included) FAILED, then the JobExecution FAILED, and is idempotent through `batch.recovered` (`SimpleJobOperator.java:417-457`).
- **Platform:**
  - No batch scheduler package. The README claims Armada (`README.md:218`); no Armada package exists.
  - No `batch` application type: the type enum is `[service, web, worker, data, ai, function]` (`xrd/apps.xrd.yaml:66`).
  - Kargo's verification would fail every batch app. `<app>-pods-ready` counts pods with `Ready=False`, and completed Job pods report `Ready=False/PodCompleted` (`compositions/project/local.yaml:795`; live).
  - The resilience gate requires a Rollout or Deployment (`local.yaml:828-860`).
  - The node autoscaler drains nodes running Job pods (`decision.go:667-685`) and buys nodes for any capacity-pending pod (`decision.go:477-526`).
  - kube-state-metrics exports no Kubernetes labels (no `--metric-labels-allowlist`; `observability/kube-prometheus/manifests/install.yaml:98440`) [S57].
- **Console:** no batch views. Develop → Functions is the pattern to copy:
  - `modules/develop/src/{home.tsx:12,25,69-77,95; data/functions*.ts}`
  - `packages/shell-ui/src/nav-tree.tsx:274`
- **CLI:** no batch command. `cmd/function/function.go` is the pattern to copy (registered at `cmd/main.go:124`).
- **Templates:** 17, none for batch. The CLI renderer still has no `{% for %}` (`cmd/apps/scaffold.go:404,685`).

### 2.2 The live cluster (2026-11-03)

| Item | Value |
|---|---|
| Nodes | 1 control plane + 10 workers, DigitalOcean `s-8vcpu-16gb`, Kubernetes v1.37.2, Cilium 1.20.0 |
| Worker allocatable | 75 CPU, 121.2 GiB (7.5 CPU / 12,408 MiB per node) |
| Worker requests | ≈21–22 CPU; **86.9 GiB memory (71.7%)**; per node 49–98% |
| Requestable headroom | **≈34 GiB, ≈53 CPU**; autoscaler `minWorkers 3`, `maxWorkers 10`, **at 10** |
| Control plane | memory **97%** (`kube-apiserver` 9,022 MiB); 354 CRDs (16.4 MB JSON) |
| Scheduling APIs | `scheduling.k8s.io/v1` only (the 1.37 beta Workload/PodGroup API is off) |
| PriorityClasses | `adhar-node-bound` 900000, `adhar-critical-path` 800000, `kpack-control-plane` 10000, `kpack-build-high-priority` 1000, `kpack-build-low-priority` 1 (Never). **No batch class.** |
| Environment namespaces | LimitRange default 500m/512Mi (request 100m/128Mi); ResourceQuota 4 CPU / 8 GiB / 20 pods by default (`cpuQuota`/`memoryQuota`/`podQuota` on the Environment; D25); ingress-only default deny |
| Relevant installed | CNPG 1.30.0 (PG 18.4) · Strimzi 1.2.0 / Kafka 4.3.1 with `KafkaBridge/adhar-events` · Kyverno 1.19.0 · Argo CD v3.5.1 · Kargo v1.11.4 · KEDA 2.20.2 · Crossplane v2.4.2 · KSM v2.20.0 · Karmada hub v1.19.0 with **0 DataPlanes** · RustFS · Alloy/Mimir/Loki/Tempo (production profile) |
| Batch-relevant facts | CronJob-created Jobs carry `batch.kubernetes.io/cronjob-scheduled-timestamp`. The RustFS root credential Secret `root-creds` exists in `dev`, `test` and `prod`. |

**Memory decides everything.** Whatever the scheduler costs, and whatever batch it admits, comes out of ≈34 GiB on a cluster that cannot grow further.

### 2.3 Enterprise feature coverage (where each capability lands)

| Capability | Mechanism | Owner | Phase |
|---|---|---|---|
| Definitions as code, review, promotion | `BatchJob` XR in Git; PR; Kargo freight | platform | 1 |
| Restart from last commit, history | JDBC JobRepository; same-parameter restart; `recover` | kit | 0–1 |
| Idempotent launch | Declared identifying parameters; deterministic run names; `Forbid` | kit + platform | 1 |
| Cron with time zone, misfire window, concurrency | CronJob `timeZone`, `startingDeadlineSeconds`, `concurrencyPolicy` [S50] | platform | 1 |
| Hold / release a schedule | Annotation on the `BatchJob` | platform + console + CLI | 1 |
| Fault tolerance: retry, skip, dead-letter | Framework-7 `RetryPolicy` presets; `SkipPolicy`; JDBC DLQ | kit | 1 |
| Pod-level retry policy | `podFailurePolicy` keyed on the kit's exit codes [S49] | platform | 1 |
| Parallelism in one pod | Multi-threaded steps, local partitioning | kit | 1 |
| Distributed partitioning | Remote partitioning on a gang (Volcano) | kit + platform | 2 |
| Queues, fair share, team isolation | Volcano leaf queues `<org>-<team>-<tier>` | platform | 2 |
| SLA | `maxDuration` alerts (1); `finishBy` with early warning (3) | platform | 1 / 3 |
| Calendars, cross-job dependencies, backfill | Calendar ConfigMaps; `dependsOn` in the observer; `adhar batch backfill` | platform + kit + CLI | 3 |
| DLQ replay, retention, abandon/recover | Kit housekeeping and ops jobs | kit + CLI | 3 |
| Audit | Kubernetes audit + Kyverno actor stamping; `adhar.batch` CloudEvents, 90-day retention | platform | 1 / 3 |
| Notifications | Alertmanager → Grafana OnCall; business notifications via `adhar-kit-notification` (the bridge is deferred at closure, §15.2 CL-4) | platform + kit | 1 / deferred |
| Cost attribution | Hierarchy labels on every run pod; OpenCost aggregation [S94] | platform + console | 1 / 3 |
| Forecast ("what runs tonight") | Next schedule plus duration history | console | 3 |
| Remote chunking, lakehouse I/O, lineage, fleet placement | RabbitMQ; Iceberg; OpenLineage; Karmada | kit + platform | 4 (the platform half of chunking and lineage is built; the kit runtime, Iceberg/Parquet and emission are deferred at closure, §15.2 CL-5 to CL-7) |

Enterprise schedulers lead with calendars, SLA management, resources/locks and conditions (Control-M [S95], AutoSys [S96]), and with backfill and run versioning (Airflow 3 [S97]). Spring Batch supplies the in-job semantics. Kubernetes supplies execution, retry policy, cron and suspension [S49][S50]. Adhar adds the rest as thin, GitOps-native layers.

---

## 3. Architecture

### 3.1 Components and ownership

| Component | Repository / path | What it owns | Phase |
|---|---|---|---|
| **adhar-kit-batch** (extended) | `adhar-kit/adhar-kit-batch` | Job declaration, the Kubernetes runner, identity, recovery, graceful stop, exit codes, JobRepository schema, step and fault-tolerance API, I/O, partitioning (local and remote), telemetry, in-JVM run events, embedded scheduler (engines `simple` and `quartz`, §5.20) | 0–4, Q |
| kit neighbours | `adhar-kit-metrics` (OTLP push), `adhar-kit-test-commons` (`@AdharBatchTest`), `adhar-kit-logging` (MDC), `adhar-kit-kubernetes` (run launcher, P3), `adhar-kit-starter` (stop pulling batch) | | 0–3 |
| **`core/adhar-batch` package** (new) | `platform/stack/packages/core/adhar-batch/` | PriorityClasses, aggregated ClusterRoles, Kyverno batch policies, Grafana dashboard JSON | 1 |
| **`BatchJob` XRD and composition** (new) | `platform/controlplane/configuration/{xrd/batchjob.xrd.yaml, compositions/batchjob/kubernetes.yaml}` | Turns a job definition into CronJob / Volcano CronJob, run template, RBAC, alerts | 1–2 |
| Application `type: batch` | `xrd/apps.xrd.yaml`, `compositions/apps/argocd-multienv.yaml`, `compositions/project/local.yaml` | Delivery chain, dashboard, Kargo verification for batch | 1 |
| **`core/volcano` package** (new) | `platform/stack/packages/core/volcano/` | Pinned Volcano, static webhooks, narrowed RBAC, scheduler config, root queue, metrics | 2 |
| Team composition (extended) | `compositions/team/local.yaml` | Leaf queues and queue read RBAC per team | 2 |
| Node autoscaler (extended) | `platform/controllers/autoscaler/` | Drain safety for runs; batch scale-up policy; Volcano gang demand | 1–2 |
| **Batch observer** (new controller) | `platform/controllers/batch/` | `adhar.batch` CloudEvents, lost-run detection, `dependsOn`, SLA evaluation | 3 |
| **`adhar-batch-steps`** ClusterWorkflowTemplate (new) | Shipped inside design 0026's step catalogue in the `argo-workflows` package (so it never syncs without its CRD); contract and tests owned here | The `run` step that design 0026's workflows use to start a `BatchJob` run and wait for it (§12.1) | 3 |
| Event taxonomy (extended) | `platform/events/{taxonomy.go,CONTRACT.md}`, `data/kafka-operator/manifests/events-bus.yaml` | Topic `adhar.batch` | 3 |
| Argo CD config | `hack/argocd/values*.yaml` → `platform/controllers/adharplatform/resources/argocd/install*.yaml` | Health checks for `BatchJob` and Volcano kinds; exclusions | 1–2 |
| **CLI `adhar batch`** (new) | `cmd/batch/` | list, describe, runs, run, logs, stop, resume, restart, hold, release (1); queues (2); backfill, abandon, recover, dlq, history (3) | 1–3 |
| **Console Batch area** (new) | `adhar-console/modules/develop/src/{views/batch*.tsx,data/batch*.ts,components/batch/*}` | Jobs, runs, run detail, actions; the Queues tab and gang status (P2, D23); in-service schedules (Q); history and the tonight board (P3) | 1–3, Q |
| **Templates** (new) | `adhar-templates/templates/{springboot-batch-job,springboot-batch-partitioned}` | Golden paths | 1–2 |

### 3.2 Data flow

```
 app repo (Gitea)                         Kargo: kustomize-set-image (digest) on deploy/envs/<env>,
 deploy/base/batchjob.yaml  ───────────►  rendered to branch stage/<env>  ──► Argo CD Application
 deploy/base/database.yaml                                                   <project>-<app>-<env>
 deploy/envs/{dev,test,prod}                                                        │ SSA
                                                                                     ▼
 ┌─ environment namespace <project>-<env> ───────────────────────────────────────────────────────────┐
 │ BatchJob <name> ──Crossplane: batchjob-kubernetes──► CronJob <name>      (or Volcano CronJob, P2)    │
 │      ▲ hold annotation (operators)                   ConfigMap <name>-run (the run template)       │
 │      │                                               ServiceAccount/Role/RoleBinding <name>-batch  │
 │      │                                               PrometheusRule <name>-batch                    │
 │      │                                                                                             │
 │  CronJob controller ──┐                                                                            │
 │  Console / CLI (user) ├──► run: Job <name>-…  (or Volcano Job, P2) ──► pod(s): app image + kit runner│
 │  batch observer (P3) ─┘    Kyverno: integrity check + actor stamp            │                     │
 │                                                                              ├─► JobRepository: schema batch in <app>-db (CNPG)
 │                                                                              ├─► OTLP :4318 → Alloy → Mimir / Tempo; stdout JSON → Loki
 │                                                                              └─► /dev/termination-log: run summary (≤3.5 KB JSON)
 └────────────────────────────────────────────────────────────────────────────────────────────────────┘
   placement: kube-scheduler (Phase 1)  |  Volcano, queue <org>-<team>-<tier> under adhar-batch (Phase 2)
   watchers:  kube-state-metrics → Prometheus alerts;  batch observer (P3) → adhar.batch CloudEvents, dependsOn, SLA
```

### 3.3 Lifecycle of a scheduled run

1. **The CronJob controller creates `Job <name>-<n>`** with the `batch.kubernetes.io/cronjob-scheduled-timestamp` annotation (since v1.32) [S51]. Time zone and misfire window come from the CronJob [S50].
2. **Admission.** Kyverno stamps `adhar.io/batch-actor` and admits the pod against the batch pod standards. The supply-chain policy verifies the image signature and pins the digest.
3. **Placement.** kube-scheduler places the pod. With Volcano, the pod goes through the leaf queue instead.
4. **The kit runner starts** (§5.5). It:
   - reads its owner Job with one `GET`;
   - derives the business date from the scheduled timestamp in the job's time zone;
   - resolves and validates the declared parameters;
   - looks up the JobInstance.
5. **The runner decides:**

   | JobInstance state | Action |
   |---|---|
   | None | Start |
   | FAILED / STOPPED | Restart |
   | STARTED, owner dead | Recover, then restart |
   | STARTED, owner alive | Exit 0 "duplicate" |
   | COMPLETED | Exit 0 "already complete" |
6. **During the run**, the runner holds a lease row and heartbeats it every 30 s. Each chunk commits its business writes and its step context in one transaction.
7. **At the end**, the runner maps the outcome to an exit code (§5.7), writes the run summary to `/dev/termination-log` (the kubelet keeps ≤4096 bytes) [S53], and the JVM exits.
8. **Afterwards:**
   - The Job controller applies `podFailurePolicy` [S49].
   - kube-state-metrics publishes the Job's state; the composed PrometheusRule alerts on failure or staleness.
   - In Phase 3, the observer emits `io.adhar.batch.run.*`.

### 3.4 Lifecycle of manual operations

| Action | Mechanism |
|---|---|
| **Run now** | The client reads `ConfigMap <name>-run`, builds `ADHAR_BATCH_PARAMS` from the declared schema, names the run `<name>-<hash8>` (§8.3) and creates it as the user. `AlreadyExists` means a run with these parameters already exists, and the client shows it. Kyverno admits the run only if it matches the template (§10.3). |
| **Stop** | Native: patch `spec.suspend: true`. Running pods get SIGTERM with their grace period, and do not count towards completions [S49]. Volcano: create a `bus.volcano.sh` Command with action `AbortJob`, which is what `vcctl job suspend` issues [S30]. Either way, the kit's graceful-stop lifecycle stops the step at the next chunk boundary and records STOPPED. |
| **Resume** | Native: `spec.suspend: false` (the Job's `startTime` and active-deadline timer reset [S49]). Volcano: Command `ResumeJob` [S13]. The new pod finds STOPPED and restarts. |
| **Restart a failed run** | Create `<name>-<hash8>-r<n>` with the same identifying parameters and `ADHAR_BATCH_TRIGGER=restart`. Spring Batch re-executes only the failed steps [S67]. |
| **Hold / Release** | Set or remove the annotation `adhar.io/batch-hold: "<reason>"` on the `BatchJob`. The composition sets the CronJob's `suspend`. Argo CD does not revert it, because the annotation is not in Git and Argo CD compares only declared fields under server-side apply (verified in test PLAT-1.6c). |

### 3.5 Who writes what (no field has two writers)

| Object / field | Writer | Readers |
|---|---|---|
| `BatchJob.spec` | Git → Argo CD (SSA) | Crossplane, Console, CLI |
| `BatchJob` annotation `adhar.io/batch-hold` | Operators (Console/CLI) | Composition. Kyverno allows operators to change only this. |
| `BatchJob.status` | Composition | Console, CLI, Argo CD health |
| CronJob, Volcano CronJob, `<name>-run` ConfigMap, SA/Role/RoleBinding, PrometheusRule | Crossplane | Controllers, Kyverno, Console, CLI |
| Run Jobs / Volcano Jobs | CronJob controllers; users; observer (`dependsOn`); Kargo analysis (smoke run) | Job controller, Volcano, KSM, Console, CLI, observer |
| `/dev/termination-log` | Kit runner | Console, CLI, observer |
| JobRepository (schema `batch`, application database) | Kit runner, kit ops jobs | Kit only. **No platform component reads a team's database.** |
| Root queue `adhar-batch` and the descriptor `adhar-batch-scheduler` | Git, rendered at seed time from `globalSettings.batch` (D17), synced by Argo CD | Volcano; Team and `BatchJob` compositions |
| Leaf queues `<org>-<team>-<tier>` | Team composition | Volcano, Console (`get` by name), CLI |
| PodGroups | Volcano | Autoscaler, Console |
| Quartz tables `batch.QRTZ_*` (in-service engine) | The service's own Quartz scheduler | Kit only (§5.20) |
| `ConfigMap <scheduler-name>-batch-schedules` (in-service schedule report) | The service, through the kit (§5.20.8) | Console, CLI |
| `adhar.batch` events | Batch observer | Console history, CLI, consumers |

---

## 4. Scheduler integration (Volcano)

ADR-0028 records the decision and its evidence. This section is the engineering.

### 4.1 Package `core/volcano` (Phase 2)

| Item | Decision |
|---|---|
| Version | Helm chart `volcano` **v1.16.x**, exact patch and image tags pinned (the chart defaults to `latest` [S8]). Production gate: **v1.17** [S7] or the 1.37 canary suite passing (§15, Phase 2). |
| Namespace | `adhar-system` (ADR-0011), via the chart's per-component namespace overrides [S8]. No `kind: Namespace`. |
| Components | `volcano-scheduler`, `volcano-controllers`, `volcano-admission`. **Not installed:** the JobFlow/JobTemplate subchart, `volcano-agent` (colocation; needs BPF/SETFCAP capabilities and reads the CNI config path, beside Cilium's datapath [S8]), the dashboard (its ServiceAccount can patch the scheduler ConfigMap [S101]) and Volcano Global [S23]. |
| Resources *(estimate; the chart sets none [S11])* | Scheduler 200m/512Mi (limit 1Gi); controllers 100m/256Mi (limit 512Mi); admission **1** × 50m/128Mi (limit 256Mi). **≈0.35 CPU / ≈0.9 GiB in total.** Measure in the canary and record. |
| Replicas | **One of each** (D19). The platform rule `TestNoPackageWorkloadShipsMoreThanOneReplica` holds for Volcano too. The second admission replica the design first asked for is replaced by availability alerts (`manifests/alerts.yaml`): a component that is down, and the API server failing to call a Volcano webhook (`apiserver_admission_webhook_rejection_count`). More than one scheduler or controllers replica would need leader election and a `leases` Role in `adhar-system`; a second admission replica needs nothing else. |
| CRDs | Job, CronJob, Queue, PodGroup, Command, HyperNode and the rest of the core set. JobFlow (289 KB) and JobTemplate (225 KB) are excluded, which saves ≈0.5 MB of the ≈1.09 MB set [S10]. |
| Webhooks | Rendered **statically** in `generate-manifests.sh`. A cert-manager `Certificate` plus CA injection replaces the admission-init Job. The upstream `namespaceSelector` excludes the release namespace and `kube-system`, and Volcano kinds are `failurePolicy: Fail` [S9]. Keep both: batch runs in workload namespaces. |
| RBAC | Narrow the admission ClusterRole. Upstream it can create/update every webhook configuration and approve CSRs [S11]. Replace with `get` plus `update` restricted by `resourceNames` to Volcano's own configurations, and no CSR rules. A guard test asserts the narrowed rules. **The controllers and the scheduler are narrowed too** (D20, `narrow()` in `generate-manifests.sh`): they keep only what the v1.16.0 binaries call with this configuration. Gone: CRD writes, leases, Secrets, JobFlow, colocation, sharding and hyperNode writes, PriorityClass writes, the controllers' ConfigMap, Service and NetworkPolicy writes, and the scheduler's node and ConfigMap writes. **Consequence:** the Volcano Job plugins `ssh`, `svc`, `tensorflow`, `mpi`, `pytorch` and `ray` are unsupported (the last four pull `svc` in). Only `env` works, which is the only one the `BatchJob` composition emits (§4.5). Undoing it is three lines in `narrow('volcano-controllers')` and a regenerate. `TestVolcanoComponentRBACStaysNarrowed` pins the rules, and `TestVolcanoComponentsRunOnTheirNarrowedRBAC` runs the real binaries on them. |
| One-namespace hygiene | `enableServiceLinks: false` on every Deployment; `CONFLICTS.md` name scan; no stale `volcano-system` references. |
| Scheduler config | ConfigMap `volcano-scheduler-configmap` (§4.2). |
| Root queue | `Queue adhar-batch` (cluster-scoped, parent `root`) from `root-queue.yaml.tmpl`, rendered at seed time (D17). `capability` and `deserved` are both the batch ceiling: `globalSettings.batch.capacity`, which defaults to 30% of the CPU and 20% of the memory of `maxWorkers × worker allocatable`, as computed by `platform/providers/sizing.go` *(decision; §14)*. `deserved` must be set: the queue webhook refuses leaves whose `deserved` shares sum past the parent's, so without it every prod leaf would be `QueueRejected`. *(Stage 1 shipped a static `root-queue.yaml` at the reference cluster's 22 CPU / 24 GiB until the seed-time data carried `globalSettings.batch`; D17 replaces it.)* |
| Descriptor | `ConfigMap adhar-batch-scheduler` in `adhar-system`, rendered at seed time beside the root queue: `scheduler: volcano`, `version`, `gang: "true"`, `rootQueue: adhar-batch`, `prodDeservedCPU`, `prodDeservedMemory` (D7, D17). The `BatchJob` and Team compositions read it as an extra resource. Absent means the native path. |
| Metrics | ServiceMonitors for the scheduler and controllers. Useful series [S22]: `volcano_e2e_job_scheduling_latency_milliseconds`, `volcano_queue_{allocated,deserved,capability,inqueue}_*`, `volcano_unschedule_job_counts`, `volcano_eviction_transactions_total`. |
| Contract | `adhar-package.yaml`: category `core`, `planeAffinity: data-plane` (it schedules workload pods; ADR-0023), `stability: alpha` → `beta` after the canary, `dependencies: [cert-manager]`. |
| Profiles | Wired in the local, production and gitops ApplicationSets plus `environments/{local,prod}/config.yaml`. `enabled: "false"` everywhere until the production gate; then production `true` — **passed 2026-11-19 by maintainer sign-off** (v1.16.0 healthy on Kubernetes 1.37.2, DigitalOcean, 2026-11-18): production `true`, local and gitops `false`. **Local stays opt-in** (memory), and the native path covers it. |
| Optional | The Headlamp Volcano plugin [S26] in the `headlamp` package (P2-nice). |

### 4.2 Scheduler configuration

```yaml
actions: "enqueue, allocate, backfill, reclaim, preempt"
tiers:
  - plugins:
      - name: priority
      - name: gang
        enablePreemptable: false  # gang keeps its reclaim vote (see below)
      - name: conformance
  - plugins:
      - name: drf
        enablePreemptable: false
      - name: predicates
      - name: capacity          # hierarchical queues: only leaves schedule [S16]
        enableHierarchy: true
      - name: nodeorder
      - name: binpack
```

These are the stable core from ADR-0028; `overcommit` is deliberately absent (D16). **Deferred:** `NamespaceQueue` and `fairshare` (new in v1.16; NamespaceQueue is alpha and off [S2][S18]), `gangPreempt`/`gangReclaim` (alpha since v1.15 [S3]), JobFlow, sharding and the agent. Exact plugin argument names are verified in the canary before the package leaves alpha.

**How victims are chosen** (read from the v1.16.0 source on 2026-11-14, `framework/session_plugins.go` `Preemptable`/`Reclaimable`; the full reasoning is in `core/volcano/values.yaml`, pinned by `TestVolcanoSchedulerConfigKeepsReclaimAndPreemptInsideBatch`). Each action asks tier 1's plugins first. A plugin that returns no candidates ends its tier without a decision, and the next tier is asked. `enablePreemptable` gates a plugin's vote in `preempt` only, and `enableReclaimable` its vote in `reclaim` only.
- **`preempt`** (inside one queue, by priority). The gang and drf votes are off, as in upstream's default configuration, so tier 1 is priority plus conformance. An `adhar-batch-volcano-critical` prod run can take a node from an `adhar-batch-volcano` run in the same queue even when that run is a gang at exactly `minAvailable`, which gang's vote would always refuse.
- **`reclaim`** (across queues, A2.4). Gang's vote stays **on**, deliberately. Every run the `BatchJob` composition emits has `minAvailable` equal to its task count, so gang returns no candidates, tier 1 decides nothing, and tier 2's capacity plugin picks the victims: only from reclaimable leaves (dev, test) that hold more than their `deserved` share. With gang's reclaim vote off, conformance would decide tier 1 alone; it accepts every non-critical pod, so prod would reclaim from a dev leaf inside its share.
- A reclaimed or preempted task is evicted. The vcjob's `PodEvicted` policy restarts the whole gang (§4.5) and Spring Batch resumes it.
- `shuffle` and the rescheduling plugin, which evict by node utilisation, are left out. Both actions take victims only from tasks whose job is in the scheduler's session, so neither can touch a pod kube-scheduler placed (A2.7), with the one exception closed in §10.3 (the `scheduling.k8s.io/group-name` annotation).

**No `overcommit` (D16, 2026-11-14).** The stage-2 default DEC-2 proposed adding `overcommit` to the enqueue tier at factor 1.0, so that a gang larger than the free room would stay `Pending`, create no pods and hold no quota. It was built and rehearsed against the real v1.16.0 binaries, and withdrawn on the evidence:
- `overcommit` admits a PodGroup to `Inqueue` only while its `minResources` fit into the nodes' allocatable times the factor, less what the nodes already run (`plugins/overcommit/overcommit.go`). `reclaim` and `preempt` skip every job that is still `Pending` (`actions/reclaim/reclaim.go:73`, `actions/preempt/preempt.go:113`). On a cluster a dev gang has filled, a prod gang would therefore never be enqueued, and prod could never reclaim its share. A2.4 passed in 16 s without `overcommit` and timed out with it.
- A gang held at `enqueue` creates no pods and gets no `Unschedulable` condition, only an event, so the autoscaler could never buy its workers (A2.6).

What is given up instead: `enqueue` checks only the leaf's `capability`, so a gang larger than the free room but within its leaf goes `Inqueue`; its pods are created and wait `Pending`, counting against the namespace ResourceQuota until they bind. `gang` still never binds part of one (A2.1). §4.5 is reworded to match. Adding `overcommit` back is one plugin entry in `core/volcano/values.yaml` and the guard's expected tiers; it is the user's call (DEC-2 was a default).

### 4.3 Queues per team and environment

```
root
└── adhar-batch                      capability = batch ceiling (seed-rendered, D17); deserved = capability
    ├── acme-payments-dev            capability ≤ min(team allowance, ceiling); no deserved; reclaimable: true;  priority 100
    ├── acme-payments-test           same as dev;                                                               priority 200
    ├── acme-payments-prod           deserved = the descriptor's prodDeservedCPU/Memory (D17); reclaimable: false; priority 300
    └── <org>-<team>-<tier> …
```

The fields are Volcano's own Queue fields: `capability`, `deserved`, `guarantee`, `reclaimable`, `priority`, `weight` and `parent` [S14].

- **Leaves are team × tier**, named `<org>-<team>-<tier>`, where `<org>-<team>` is the Team XR's name (ADR-0026) and `<tier>` is the namespace label **`adhar.io/tier`** (D22). It is not `adhar.io/environment`, which is the environment's *name*: an environment called `staging` of tier `test` runs on the team's test leaf, and there is no `staging` leaf.
  - The three tiers are fixed (`dev | test | prod`).
  - All projects of a team share the team's leaf for a tier.
  - A project-level leaf would make two Project XRs compose the same cluster-scoped object.
- **No team level in the hierarchy** *(decision)*. The team ceiling is already enforced at admission by `adhar-tenant-quotas` (`security/adhar-tenant-quotas/manifests/allowances.yaml`). A team node would require every Team XR to coordinate `deserved` sums, which the queue webhook enforces against the parent [S16].
- **The Team composition emits the three leaves** as provider-kubernetes `Object`s (a namespaced XR cannot compose cluster-scoped objects directly):
  - Capability is the smaller of the team's `adhar-tenant-quotas` allowance (read as an extra resource) and the batch ceiling, per resource.
  - Only `prod` declares a `deserved`, clamped to the capability. That is what lets prod **reclaim** from reclaimable dev/test leaves [S15].
  - It also emits a ClusterRole/ClusterRoleBinding `adhar-batch-queues-<org>-<team>` granting the team group `get` on its three queues by `resourceNames`. provider-kubernetes is granted `create`/`update`/`delete` on ClusterRoles and ClusterRoleBindings to compose them (D21); the API server's escalation checks still apply, so it can grant nothing it does not hold.
  - The lookups (descriptor, root queue, the three leaves) are staged behind the descriptor and the Queue CRD. Without Volcano nothing is composed and nothing is required.
  - Status: `status.batchQueues` (the three names) and the condition `BatchQueuesReady`, with reasons `NativeScheduler`, `RootQueueMissing`, `QueueNameTaken` (another team's `<org>-<team>` spells the same name), `Creating`, `QueueRejected` (the webhook's refusal, with its message), `QueueNotSynced`, `QueueNotOpen` and `QueuesOpen`.
- **A prod leaf that does not fit** (D17). The root's `deserved` holds a fixed number of prod shares: with the defaults, `floor(ceiling ÷ prodDeserved)` teams, per resource. The next team's prod leaf is refused by the queue webhook, and the Team reports `BatchQueuesReady=False/QueueRejected`. That team's `BatchJob`s do not then fail at admission: on `scheduler: auto` they run on the native path, and every one of them carries `QueueFits=False/LeafQueueUnavailable` naming the leaf and the remedy (§6.4). A gang larger than its leaf's `capability` in any dimension (Volcano never admits it, on any tier) carries `QueueFits=False/ExceedsCapability`; one larger than its prod leaf's `deserved` in every dimension carries `QueueFits=False/ExceedsDeserved`. Nothing is denied silently.
- **Binding namespace → queue** (D22). Kyverno, not Volcano: job admission only checks that the queue is a valid leaf [S29], and `NamespaceQueue` is alpha and off [S2]. Two policies in `core/adhar-batch/manifests/volcano/kyverno-queue.yaml` (§10.3):
  - `adhar-batch-queue-default` (mutate) sets an unset queue, or Volcano's own `default`, to the namespace's leaf: `spec.queue` on a Volcano Job, `spec.jobTemplate.spec.queue` on a Volcano CronJob, and the `scheduling.volcano.sh/queue-name` annotation [S19] on a pod that names `schedulerName: volcano`;
  - `adhar-batch-queue-binding` (validate, Enforce) denies any other queue on those and on a hand-written PodGroup, on CREATE and UPDATE, and denies a leaf whose Queue is not labelled as this namespace's team's.
  - They are two policies, not one Mutate + Enforce policy, because a policy that mixes mutate and validate rules reports each validate rule twice in the kyverno CLI, so its tests could not tell a pass from a skip.
  - They live in `manifests/volcano/`, synced by their own ApplicationSet element `adhar-batch-volcano`, enabled exactly where `volcano` is: Kyverno refuses a policy that names a kind the cluster does not serve, and `adhar-batch` itself is enabled in every profile.
  - Volcano's controllers are excluded by username (`system:serviceaccount:adhar-system:volcano-controllers`), in `matchConditions` and again in the rules' preconditions: what they create derives from an object the policy already admitted.
- **`default` queue.** Volcano's own; untouched. The binding policy keeps workload namespaces off it.

### 4.4 Priorities and preemption

| PriorityClass | Value | `preemptionPolicy` | Used by | Can be preempted by |
|---|---|---|---|---|
| `adhar-batch` | −100 | Never | Every native batch run by default | Any default-priority (0) service and every platform class |
| `adhar-batch-critical` | 0 | Never | Native prod runs with `priority: critical` (Kyverno: prod namespaces only) | Only platform classes (`adhar-critical-path` 800000, `adhar-node-bound` 900000) |
| `adhar-batch-volcano` (D15) | −100 | PreemptLowerPriority | Every Volcano run by default | As `adhar-batch`; inside batch, Volcano's `preempt` (same queue) and `reclaim` (across queues) |
| `adhar-batch-volcano-critical` (D15) | 0 | PreemptLowerPriority | Volcano prod runs with `priority: critical` (Kyverno: prod namespaces only) | As `adhar-batch-critical`; inside batch, as above |

- **Negative values and `Never` are both supported** [S52]. Native batch therefore never evicts a service or a node-pinned stateful pod, which matters because most stateful pods sit on node-local volumes and a preempted one can only return to its own node.
- **Why Volcano runs have classes of their own** (D15, 2026-11-14). Volcano v1.16.0 skips a reclaimer whose pod has `preemptionPolicy: Never` (`actions/reclaim/reclaim.go:145`) and refuses it as a preemptor (`actions/preempt/preempt.go:447`). With the native classes, prod could never reclaim from dev and a critical run could never preempt inside its queue, so A2.4 could not pass: the stage-1 rehearsal was red on the shipped classes and green, in 24.5 s, with `PreemptLowerPriority`. A Kyverno mutate cannot change the policy instead, because the Priority admission plugin copies the class's policy onto the pod and rejects a pod that sets a different one.
- **Why INV-5 still holds.** A `PreemptLowerPriority` class lets kube-scheduler preempt *for* a pod only when kube-scheduler schedules it, and it never schedules a `schedulerName: volcano` pod. Volcano picks victims only among the jobs in its session, which are its own (§4.2). So a Volcano run can take capacity from another batch run, never from a service. The one way a pod kube-scheduler placed could become a victim, the `scheduling.k8s.io/group-name` annotation, is refused at admission (§10.3).
- **Who names them.** Only the `BatchJob` composition: the native path names `adhar-batch` / `adhar-batch-critical`, the Volcano path `adhar-batch-volcano` / `adhar-batch-volcano-critical`. `adhar-batch-critical-prod-only` refuses either critical class outside prod; `adhar-batch-volcano-classes` refuses a Volcano class on a pod that does not name `schedulerName: volcano`, which is the one way kube-scheduler could preempt for a batch pod; and the Volcano pod standards accept only the two Volcano classes on a Volcano run (a Volcano run on a native class is harmless, only unable to reclaim). `TestBatchPriorityClassesNeverPreempt` pins `Never` on the native pair and `PreemptLowerPriority` with a value ≤ 0 on the Volcano pair.
- **Between batch jobs**, Volcano decides:
  - `preempt` works within a queue by priority;
  - `reclaim` returns over-share capacity from reclaimable dev/test leaves to prod [S15].
  - A preempted or reclaimed run receives SIGTERM, stops gracefully as STOPPED, and is restarted (§4.5, §5.9).
- **Canary test (A2.7):** Volcano never evicts a pod it did not schedule.

### 4.5 Gang scheduling for partitioned jobs

A `BatchJob` with `mode: partitioned` and `workers: N` renders a **Volcano Job** (vcjob) [S12]. The template below is what a Volcano CronJob (a CRD since v1.13 [S4]) stamps out:

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  generateName: settlement-            # the CronJob or the client names it (§8.3)
  labels: { adhar.io/batch-job: settlement, adhar.io/workload: batch, adhar.io/batch-trigger: schedule }
spec:
  schedulerName: volcano
  queue: acme-payments-prod            # <org>-<team>-<tier>; defaulted/validated by adhar-batch-queue-default/-binding
  priorityClassName: adhar-batch-volcano-critical   # D15: the Volcano classes, never the native ones
  minAvailable: 5                      # 1 manager + 4 workers, all-or-nothing [S12]
  maxRetry: 3
  ttlSecondsAfterFinished: 604800
  plugins: { env: [] }                 # VC_TASK_INDEX for logs [S21]; the only plugin supported (D20); pods talk via the JobRepository
  policies:                            # exit-code rules first; first matching policy applies (verified in canary)
    - { exitCode: 2, action: TerminateJob }
    - { exitCode: 3, action: TerminateJob }
    - { exitCode: 4, action: TerminateJob }
    - { exitCode: 6, action: TerminateJob }
    - { exitCode: 7, action: TerminateJob }
    - { events: [PodEvicted, PodFailed], action: RestartJob }   # whole gang; Spring Batch restarts only unfinished partitions
  tasks:
    - name: manager
      replicas: 1
      policies: [ { event: TaskCompleted, action: CompleteJob } ]  # manager done → workers ended
      template: { … pod spec as §6.4, env ADHAR_BATCH_ROLE=manager … }
    - name: worker
      replicas: 4
      template: { … ADHAR_BATCH_ROLE=worker, resources from workerCpu/workerMemory … }
```

- **All-or-nothing.** The vcjob's pods are not created until its PodGroup leaves Pending [S20], and `allocate` never binds part of a gang. The gang therefore never half-allocates.
- **What a waiting gang holds** (D16, reworded 2026-11-14). A gang its leaf cannot admit (the leaf at `capability`) stays `Pending`: no pods, no quota, no node. A gang the leaf admits goes `Inqueue`, and its pods are created and wait `Pending` until every member fits; until they bind they count against the namespace ResourceQuota, never against a node. `BatchGangQueueRejected` and `BatchGangPending` fire after 30 minutes in each state (§11.3). *(This bullet first promised that a gang "never holds quota while its workers wait". Keeping that promise needs `overcommit`, which stops prod from ever reclaiming on a full cluster, so the promise was changed instead, §4.2.)*
- **A prod gang must fit its leaf's `deserved` share in at least one dimension to reclaim** (D17). The capacity plugin lets `reclaim` proceed for a task only while the queue's future use stays within `deserved` in at least one requested resource; a gang larger than that in every dimension has its reclaim statement discarded half way and waits for free room instead. Measured in the stage-1 rehearsal: 2 × 1 CPU / 256Mi against a `deserved` of 1 CPU / 256Mi waited forever, and reclaimed against 2 CPU. D17 therefore sizes prod's `deserved` no smaller than the largest gang this design's examples use, and the `BatchJob` composition warns on a gang that still exceeds it (§6.4).
- **Restart is Spring Batch's** (INV-2). `RestartJob` replaces every pod. The new manager finds the JobExecution STOPPED, or STARTED with a dead lease, recovers it if needed, and restarts. Only partitions that did not complete run again [S67]. `recover` marks the old partitions FAILED (`SimpleJobOperator.java:441-449`).
- **Workers are interchangeable consumers** of partition requests (§5.10). The gang size and the partition count are independent: `gridSize` defaults to `4 × workers`.
- **Native fallback** (no Volcano, or `scheduler: kubernetes`) renders one **Indexed Job**:
  - `completions` and `parallelism` = N+1.
  - Index 0 is the manager, resolved from the downward-API `batch.kubernetes.io/job-completion-index` annotation.
  - `successPolicy.rules: [{succeededIndexes: "0"}]`. After the success policy is met, the Job controller terminates the lingering worker pods [S49].
  - The same `podFailurePolicy` as single runs.
  - This keeps the manager-ends-workers lifecycle **without** the gang. A worker index that fails is replaced and keeps consuming. A manager that fails is retried, within the backoff limit, and re-dispatches unfinished partitions.

### 4.6 Version policy and the Kubernetes 1.37 gap

- **Where things stand:**
  - v1.16.0 shipped on 2026-10-14 [S1]. Volcano's compatibility matrix stops at 1.36 [S5], and v1.16 builds against the 1.36.1 libraries [S98].
  - PR #6129 (1.37) has been open since 2026-10-20; its author reports e2e passing on kind v1.37.0 [S6].
  - v1.17 is estimated for 2027-01-30 [S7].
  - The live cluster runs 1.37.2.
- **Phase 2 plan:**
  - Ship v1.16.x **disabled by default**.
  - Run the batch e2e suite (§17) on Kind v1.37 with Volcano enabled, in CI, on every change to the package.
  - Avoid scheduling features that depend on 1.37-only pod fields.
- **Production gate:** enable in the production profile **only** when v1.17 is out and green in the canary, or when a maintainer explicitly signs off on a v1.16 patch with the canary green.
- **Until then**, production batch runs on the native path. The fallback is the Phase-1 product, not an emergency mode.

### 4.7 The node autoscaler

| Phase | Rule (in `platform/controllers/autoscaler/decision.go`) |
|---|---|
| 1 | `unsafeToDrain` (667) also refuses a node holding a pod annotated `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`. That annotation is upstream's convention, which the autoscaler does not yet honour. The composition sets it on every run pod unless `disruption: allow`. |
| 1 | `pendingForCapacity` (477) skips pods labelled `adhar.io/workload: batch` unless they carry `adhar.io/scale-up: "true"`. The composition sets that only for `scaleUp: true`, which Kyverno permits only in prod. A dev/test backlog never buys a node. |
| 2 | `pendingForCapacity` also skips the pods of a Volcano Job (controller owner a `batch.volcano.sh` Job); their demand is read from PodGroups instead. A single-mode run on Volcano stays on the pod rule, and is refused when its queue (the `scheduling.volcano.sh/queue-name` annotation) is a dev/test leaf or at capability. Each tick, the autoscaler makes one small discovery GET of `/apis/scheduling.volcano.sh/v1beta1`, then plain **LISTs** of PodGroups and Queues through the API reader. It never uses an informer or a watch on a CRD that may be absent: an informer cache-sync timeout has killed the manager before. Reads are advisory: a Volcano that cannot be read does not stop the tick. |
| 2 | Scale up for a PodGroup in Pending/Inqueue, with an unschedulable condition, whose owner vcjob is opted in (`adhar.io/workload: batch` and `adhar.io/scale-up: "true"`, which the composition puts on the vcjob's labels and Volcano copies onto the PodGroup), in a prod leaf, whose queue chain is below `capability` in the requested dimensions, **and** for which Volcano reports a capacity shortage (a marker in the gang condition or in a waiting member's PodScheduled message), with every waiting member placeable on a new worker. Demand is sized per member: members placed first fit decreasing into the existing workers' free room, then onto new workers at the 0.85 margin; per-member requests come from the member pods, else the PodGroup average. At least one node, bounded by `maxWorkers`, all-or-nothing: a gang is never bought part of what it needs. A queue at `capability` never scales. |
| 4 | **Batch node pool** (D14; `platform/controllers/autoscaler/batch_pool.go`). With `spec.autoscaling.batchPool` set, a tick decides two node groups apart with the rules above. The general workers: nodes labelled `adhar.io/node-pool: batch` are not workers (min/maxWorkers, utilization and the scale-down candidate exclude them), no batch pod is demand for them, opted in or not, and running batch pods do not count towards the proactive utilization threshold. The pool: its nodes are the workers, between `minNodes` and `maxNodes`, with its own cooldown and idle clocks (`status.autoscaling.batchPool`); its demand is pending batch pods that may buy nodes (`adhar.io/scale-up: "true"`, the Phase-1 rule) **and** tolerate the pool's taint, plus the opted-in gangs (the Phase-2 rule, the pool's own taint not counted against its free room). It grows only for runs that are waiting, never proactively; idle pool nodes retire down to `minNodes`, and a run annotated `safe-to-evict: "false"` keeps its node. A general pod never grows the pool. One cloud action per tick: when the general workers act, the pool waits a tick. Without a pool every rule is exactly the Phase-1/2 one. |

---

## 5. `adhar-kit-batch` — the Java API (extending the existing module)

### 5.1 Module decision

**No new module.** Every gap maps onto an existing module:

| Concern | Module |
|---|---|
| Runner, repository, steps, fault tolerance, I/O, partitioning, telemetry wiring, events | `adhar-kit-batch` |
| Generic OTLP push | `adhar-kit-metrics` |
| Test support | `adhar-kit-test-commons` |
| MDC and BATCH log events | `adhar-kit-logging` (`com.adhar.adharkit.logging.batch.BatchJobLogger`) |
| Launching a run from a Spring service (P3) | `adhar-kit-kubernetes` (already carries fabric8) |

Heavy integrations stay **optional** dependencies of `adhar-kit-batch`, which is how other kit modules carry optional integrations.

`adhar-kit-batch` dependencies:

| Scope | Dependencies |
|---|---|
| **Compile** | `adhar-kit-commons`, `spring-boot-starter-batch-jdbc` (JDBC store; exists since Boot 4.0.0 [S76][S69]), `flyway-core`, `flyway-database-postgresql` |
| **Optional** | `spring-batch-integration` + `spring-integration-jdbc` (remote partitioning), `spring-cloud-aws-starter-s3` 4.x (S3/RustFS I/O; spike first — 4.2.1 targets Boot 4 [S85]), `micrometer-core`, `micrometer-tracing`, `jackson-databind` (Jackson 3), `jakarta.validation-api`, `jakarta.persistence-api` |

`adhar-kit-starter` changes `adhar-kit-batch` to `<optional>true</optional>`. Batch templates depend on it explicitly (K9).

**Version:** the kit stays at **0.1.0** through every phase, and the templates keep their 0.1.0 pin (D9). Each phase adds its code without a version change, and nothing is deprecated: a renamed or replaced API or property changes directly, with every caller, template and doc updated in the same change. A Maven release is immutable to anything that has already resolved it, so republishing 0.1.0 is handled where the kit is published and consumed (the release pipeline's redeploy, CI caches), never by bumping the version.

### 5.2 Package layout

| Package (`com.adhar.kit.batch…`) | Status | Contents |
|---|---|---|
| (root) | changed / new | `BatchFacade` (self-initialising, K1); **new** `AdharBatchApplication` |
| `annotation` | new | `@AdharBatchJob`, `@JobParam`, `ParamType`, `ParamSource` |
| `params` | new | `JobParameterSpec`, `JobParameterSpecRegistry`, `JobParametersResolver`, `ParameterValidationException`, `SecretParameterGuard`, `RunIdentity` |
| `runtime` | new | `AdharBatchRunner` (`ApplicationRunner`), `RunContext` (record), `RunContextResolver`, `KubernetesOwnerLookup`, `RunTrigger`, `BatchRole`, `ExitCodes`, `BatchExitCodeGenerator`, `ExecutionLease`, `JdbcExecutionLease`, `RecoveryPolicy`, `GracefulStopLifecycle`, `TerminationSummaryWriter`, `RunOutcome` |
| `repository` | new | `AdharBatchRepositoryConfiguration`, `BatchSchemaMigrator`, `ResourcelessRepositoryGuard` |
| `step` | new | `AdharSteps`, `AdharChunkStepBuilder` (over `ChunkOrientedStepBuilder`) |
| `fault` | new | `FaultTolerance`, `RetryPresets`, `SkipPresets`, `NonRetryableBatchException`, `DeadLetterSink`, `JdbcDeadLetterSink`, `DeadLetterSkipListener` |
| `reader` / `writer` | extended | **new:** `S3ItemReaderBuilder`, `KeysetPagingItemReaderBuilder`, `JsonLinesItemReaderBuilder`, `S3ItemWriterBuilder`, `PostgresUpsertItemWriterBuilder`, `JsonLinesItemWriterBuilder`; page/chunk defaults from properties |
| `partitioner` | extended | `AdharRangePartitioner` + **new** `SqlKeyRangePartitioner`, `ObjectPrefixPartitioner` |
| `partition` | new | `LocalPartitioning` (P1); `RemotePartitioningAutoConfiguration`, `JdbcPartitionTransport`, `StaleRequestGuard`, `WorkerStopHandler` (P2) |
| `telemetry` | new | `BatchTelemetryAutoConfiguration`, `ItemObservationTracingFilter`, `BatchProgressMetrics`, `BatchMdc` |
| `event` | extended | `BatchJobFailedEvent` kept; **new** sealed `BatchRunEvent` (`Started`, `Completed`, `Failed`, `Stopped`, `Skipped`, `Recovered`) |
| `operator` | migrated | `BatchOperator`: `JobExecution`-based `restart/stop/abandon`, **`recover`**, `findExecutions(job, params)`; the long-id methods are removed, not deprecated (D9) |
| `scheduler` / `lock` | fixed | `BatchScheduler` (embedded mode, §5.16); `SchedulerLock.renew`; `JdbcSchedulerLock` without runtime DDL |
| `retry` | removed | `RetryableStepBuilder*` replaced by `AdharSteps` (KIT-0.5), callers migrated in the same change (D9) |
| `ops` (P3) | new | `BatchCommandRunner`: start, restart, stop, abandon, recover, status, housekeeping, dlq-replay |
| `config` | changed | `BatchAutoConfiguration` (ordered, gated); `BatchProperties` (extended); **new** `BatchRuntimeEnvironmentPostProcessor` |

### 5.3 Declaring a job

```java
@Configuration
class ImportJobConfiguration {

    @Bean
    @AdharBatchJob(
        description = "Imports inbound records into Postgres",
        parameters = {
            @JobParam(name = "businessDate", type = ParamType.DATE, source = ParamSource.SCHEDULE),
            @JobParam(name = "source", type = ParamType.STRING, defaultValue = "inbound/records.csv",
                      pattern = "^[a-zA-Z0-9/._-]+$"),
            @JobParam(name = "dryRun", type = ParamType.BOOLEAN, identifying = false, defaultValue = "false")
        })
    Job importJob(JobRepository jobRepository, Step importStep) {
        return new JobBuilder("importJob", jobRepository).start(importStep).build();   // no incrementer (§5.6)
    }

    @Bean
    Step importStep(AdharSteps steps, ItemReader<InputRecord> reader,
                    RecordProcessor processor, ItemWriter<Record> writer) {
        return steps.<InputRecord, Record>chunk("importStep")       // size from adhar.batch.chunk.size
            .reader(reader).processor(processor).writer(writer)
            .faultTolerance(FaultTolerance.transientInfrastructure()          // retry presets
                .skip(ValidationException.class, 100)                         // SkipPolicy + limit
                .deadLetter())                                                // JdbcDeadLetterSink
            .build();
    }
}
```

```java
@Target({ElementType.METHOD, ElementType.TYPE}) @Retention(RetentionPolicy.RUNTIME)
public @interface AdharBatchJob {
    String name() default "";              // default: the bean name
    String description() default "";
    JobParam[] parameters() default {};
    boolean allowIncrementer() default false;   // housekeeping jobs only
}
public @interface JobParam {
    String name(); ParamType type() default ParamType.STRING;
    boolean identifying() default true; boolean required() default false;
    String defaultValue() default ""; String pattern() default ""; String[] allowed() default {};
    ParamSource source() default ParamSource.INPUT;   // INPUT | SCHEDULE (business date from the nominal time)
    boolean sensitive() default false;    // never logged or emitted; secret-like NAMES are refused anyway
    String description() default "";
}
public enum ParamType { STRING, LONG, DOUBLE, BOOLEAN, DATE, DATETIME }
```

- **One registry, two consumers.** `JobParameterSpecRegistry` collects the declarations from bean-method metadata. The runner validates against it at run time (it is authoritative). `BatchContractAssertions` (test-commons) fails the build when `deploy/base/batchjob.yaml` declares different parameters (§9.1).
- **A programmatic `JobParameterSpec` bean** is accepted for jobs whose parameters are computed.
- **When Spring Batch 6.1 reaches GA** (RC1 shipped with Boot 4.2.0-RC1 on 2026-10-22 [S64]), the runner also feeds 6.1's `@JobParameter` injection [S63].

### 5.4 Steps and fault tolerance

- **`AdharSteps.chunk(name)`** returns `AdharChunkStepBuilder`. It wraps Spring Batch 6's `new StepBuilder(name, repo).<I,O>chunk(n)` → `ChunkOrientedStepBuilder` (`StepBuilder.java:113`), sets the platform transaction manager, attaches the kit listeners (K5), and applies presets:
  - **Retry presets** use Spring Framework 7 core retry (`ChunkOrientedStepBuilder.retryPolicy/retry/retryLimit`, `:292-324`):

    | Preset | Retries on |
    |---|---|
    | `transientInfrastructure()` | `TransientDataAccessException`, `CannotGetJdbcConnectionException`, `SocketTimeoutException`, S3 5xx/throttling |
    | `transientHttp()` | HTTP failures (the same retry semantics) |

    All presets back off exponentially (1 s × 2, capped at 30 s, 3 attempts by default).
  - **Skip presets:** `SkipPolicy` with a limit (`:338-370`). `NonRetryableBatchException` and its subclasses are never retried.
  - **Dead letter:** `DeadLetterSkipListener` writes the item JSON, the exception class and message, step, execution id and business date to `batch.ADHAR_BATCH_DEAD_LETTER`. `JdbcDeadLetterSink` is the default; S3, Kafka and RabbitMQ sinks come in P3.
  - **Replay (P3, `dlq-replay`, A3.6):** `DeadLetterReplayer` sends one execution's unreplayed rows through their step's processor and writer, each row in its own transaction that claims it (`REPLAYED_AT`). **One write per item across a restart (2026-11-22, no schema change).** A write-phase dead letter commits `REQUIRES_NEW` during Batch 6's single-item scan, so a step that fails before the scanned chunk commits keeps it, and its restart dead-letters the same item again under the new execution. A row of ANOTHER execution of the same JobInstance with the same step name and the same item (type + JSON value, SHA-256; member order and whitespace do not count, every decimal digit, array order and the type do) is its twin: the write's transaction claims the first unreplayed twin of every other execution, sets `REPLAY_EXECUTION_ID` to the replaying execution and counts it in the D13 summary's `duplicates` (beside `replayed` and `rejected`); a row whose twin was already written is only marked; a failed write rolls its twins' claims back. The twins are locked in id order (`SELECT … FOR UPDATE`), so two replays of one instance's executions take turns. Never twins: different steps or instances, different items with the same key, or two equal rows of one execution (its input held the item twice). A housekept execution has no known instance and is not deduplicated.
- **Classification for exit codes** (§5.7):

  | Outcome | Exit code |
  |---|---|
  | A step fails with `NonRetryableBatchException`, `SkipLimitExceededException` or a control-totals mismatch (P3) | **3** |
  | Any other failure | **5** |

### 5.5 The Kubernetes runner

**Activation.** `adhar.batch.mode=auto` (the default) becomes `kubernetes` when `ADHAR_BATCH_JOB` is set. The composition always sets it. `BatchRuntimeEnvironmentPostProcessor` then sets:

| Property | Value | Why |
|---|---|---|
| `spring.batch.job.enabled` | `false` | Replaces Boot's `JobLauncherApplicationRunner` [S69] |
| `spring.main.web-application-type` | `none` | |
| `spring.lifecycle.timeout-per-shutdown-phase` | `adhar.batch.shutdown.timeout` | [S75] |
| `spring.main.cloud-platform` | `none` | No kit-kubernetes informers in a run-to-completion pod |

An application's `main` calls `AdharBatchApplication.run(App.class, args)`, which does `System.exit(SpringApplication.exit(ctx))`. `BatchExitCodeGenerator` (`@Order(HIGHEST_PRECEDENCE)`) decides the code [S84].

```text
AdharBatchRunner.run():
  guard: JobRepository is JDBC, else exit 2 ("resourceless repository in a Kubernetes run")
  ctx  = RunContextResolver.resolve()     # env + downward API; ONE GET of the owner Job (scheduled timestamp)
                                          # and of the own pod (image digest); role; trigger; actor
  job  = registry.job(ctx.jobName)        # unknown → exit 2;  incrementer && !allowIncrementer → exit 2
  params = resolver.resolve(spec, ctx)    # explicit ADHAR_BATCH_PARAMS > schedule-derived > defaults
                                          # type/required/pattern/allowed; SecretParameterGuard; invalid → exit 2
  calendar/guards (P3)                    # not a business day → exit 0, outcome SKIPPED(calendar)
  instance = repo.getJobInstance(job, identifying(params))
  last     = repo.getLastJobExecution(instance)
  switch (last?.status):
    null, FAILED, STOPPED   → execution = jobOperator.start(job, params)        # restart when instance exists
    COMPLETED               → exit 0, SKIPPED(already-complete)                 # configurable: adhar.batch.exit.already-complete
    ABANDONED               → exit 6
    STARTING/STARTED/STOPPING:
        owner = lease.owner(last)
        if owner pod is gone (GET → 404) or lease stale (> recovery.stale-after) → jobOperator.recover(last); start
        elif owner pod is terminating → wait (poll 5 s, ≤ recovery.max-wait) then re-evaluate
        else → exit 0, SKIPPED(duplicate)
  during: lease heartbeat every recovery.heartbeat-interval; GracefulStopLifecycle armed
  after:  outcome → ExitCodes.of(execution); TerminationSummaryWriter.write(outcome)
          (SIGTERM path: STOPPED is recorded; the JVM's own exit status stands, see §5.7)
```

**`RunContext`:**

```java
public record RunContext(
    String jobName, String batchJobName, BatchRole role, RunTrigger trigger, String actor,
    String k8sJobName, String k8sJobUid, String podName, String podUid, String nodeName,
    Optional<OffsetDateTime> scheduledTime, ZoneId zone, Optional<LocalDate> businessDate,
    String imageDigest, int attempt, OptionalInt partitionIndex, String correlationId) {}
public enum RunTrigger { SCHEDULE, MANUAL, RESTART, BACKFILL, DEPENDENCY, WORKFLOW, SMOKE, OPS, EMBEDDED }
public enum BatchRole  { SINGLE, MANAGER, WORKER, INDEXED }      // INDEXED: index 0 → MANAGER, else WORKER
```

**What the runner reads, and where it comes from:**

| Input | Source |
|---|---|
| `ADHAR_BATCH_JOB`, `_NAME`, `_ROLE`, `_TRIGGER`, `_PARAMS` (JSON) | Pod env set by the composition or the client |
| `ADHAR_BATCH_K8S_JOB` | Downward API `metadata.labels['batch.kubernetes.io/job-name']` |
| `ADHAR_BATCH_ACTOR` | Downward API `metadata.annotations['adhar.io/batch-actor']`, stamped by Kyverno |
| `POD_*`, `NODE_NAME` | Downward API |
| Scheduled time | `GET jobs/<owner>` → annotation `batch.kubernetes.io/cronjob-scheduled-timestamp`. For a Volcano Job, the CronJob controller's scheduled-timestamp annotation [S17]. Uses the JDK `HttpClient` with the mounted ServiceAccount token, against the composed Role `get jobs, pods` (§6.4). |
| Business date | The scheduled time in the job's `timeZone`, truncated to a date. **Never `now()` for a scheduled run.** If it cannot be resolved, the runner exits 2 rather than invent an identity. |

### 5.6 Identity, parameters and business date

- **The identifying parameters are the declared ones with `identifying = true`.** For scheduled jobs that is normally `businessDate` (`source = SCHEDULE`), plus whatever selects the data set (region, source path).
- **Non-identifying provenance** is added to every execution:
  - `adhar.trigger`
  - `adhar.actor`
  - `adhar.k8s.job`
  - `adhar.app.version` (image digest)
  - `adhar.attempt`
- **No incrementers in business jobs.** In Spring Batch 6, `start(job, params)` on a job with an incrementer ignores the supplied parameters and starts the next instance (`SimpleJobOperator.java:189-201`). The kit's former `run.id = currentTimeMillis` is exactly what made scheduled runs unrestartable (K6). `@AdharBatchJob(allowIncrementer = true)` exists for housekeeping only.
- **Duplicates.** Spring Batch's instance identity is the duplicate guard: `JobInstanceAlreadyCompleteException` and `JobExecutionAlreadyRunningException`. It is backed by the repository's `SERIALIZABLE` isolation for instance creation (`AbstractJobRepositoryFactoryBean`). Deterministic run names (§8.3) and `concurrencyPolicy: Forbid` are the outer layers, because a CronJob fires "approximately once" [S50].
- **Secrets never travel as parameters.**
  - Parameters are persisted in clear text (`PARAMETER_VALUE VARCHAR(2500)`, Batch 6 `schema-postgresql.sql`).
  - `SecretParameterGuard` refuses names matching `(?i)pass(word)?|secret|token|credential|api[-_]?key|private[-_]?key`.
  - `sensitive = true` values are masked in logs, the termination summary and events.
  - Credentials come only from `secretKeyRef`/`envFrom`.

### 5.7 Exit-code contract

Codes 0, 4, 5, 6 and 7 equal Boot's `BatchStatus` ordinals (`JobExecutionExitCodeGenerator`), so they mean the same thing with or without the kit. Ordinals 1–3 are non-terminal statuses, which a finished run never exits with. The kit gives 2 and 3 their own meanings, and 1 stays the JVM's generic failure.

| Code | Meaning | Runner condition | `podFailurePolicy` (native) | Volcano policy |
|---|---|---|---|---|
| 0 | Completed, or a no-op | COMPLETED; or SKIPPED (already complete, duplicate, calendar) | success | manager `TaskCompleted → CompleteJob` |
| 1 | JVM/context failure before the run | bean creation, DataSource unreachable at start | Count | `PodFailed → RestartJob` |
| 2 | Invalid request | parameters, unknown job, incrementer, resourceless repository, Flyway migration failure, unresolved business date | **FailJob** | `TerminateJob` |
| 3 | Failed, not retryable | `NonRetryableBatchException`, skip limit exceeded, control totals (P3) | **FailJob** | `TerminateJob` |
| 4 | Stopped on request (not by a signal) | Another process marked the execution STOPPING (ops `stop`) | **FailJob** | `TerminateJob` |
| 5 | Failed, retryable | Any other FAILED | Count (backoffLimit) | `PodFailed → RestartJob` |
| 6 | Abandoned | Last execution ABANDONED: a new identity is needed | **FailJob** | `TerminateJob` |
| 7 | Repository state unknown | `BatchStatus.UNKNOWN` | **FailJob** | `TerminateJob` |
| 137 / 143 | Killed (OOM / SIGTERM) | — | `DisruptionTarget` → **Ignore**; otherwise Count | `PodEvicted`/`PodFailed → RestartJob` |

```yaml
podFailurePolicy:                 # rules are evaluated in order; first match wins [S49]
  rules:
    - action: Ignore              # preemption, API eviction (drain), taint eviction: replacement, not counted
      onPodConditions: [ { type: DisruptionTarget } ]
    - action: FailJob
      onExitCodes: { containerName: batch, operator: In, values: [2, 3, 4, 6, 7] }
backoffLimit: 2                   # Count for everything else
podReplacementPolicy: Failed      # the only value permitted with a failure policy [S49]
```

**The SIGTERM path.** On suspend, preemption, eviction or drain, `GracefulStopLifecycle` records STOPPED. The JVM then exits with its signal status. It does not call `System.exit` mid-shutdown, which would block. Policy treats that termination by the pod's `DisruptionTarget` condition, or by suspension, whose pods do not count [S49]. The status code itself is never relied on.

### 5.8 JobRepository on the platform Postgres

- **Where:** the application's own `Database` XR (CNPG). The template names it `<app>-db`; CNPG publishes `<app>-db-app` with `jdbc-uri`, `username`, `password`, and the database defaults to `app` (`xrd/database.xrd.yaml:94-107`).
  - Not a shared central database: a failure stays inside one application, tenancy stays the namespace, and there is no cross-team credential *(decision)*.
  - Barman backups to RustFS already come with the composition.
- **Schema `batch`.** Spring Batch's tables use `spring.batch.jdbc.table-prefix=batch.BATCH_` (wired from `adhar.batch.repository.{schema,table-prefix}`, K8). Business tables stay in `public` (or the application's schema) and never share a migration history with the kit.
- **Migrations by the kit, not by Boot.** `spring.batch.jdbc.initialize-schema` defaults to `embedded`, which never runs on Postgres. The kit runs **programmatic Flyway** in `BatchSchemaMigrator`:
  - schema `batch`, history table `batch.adhar_batch_schema_history`;
  - locations `classpath:com/adhar/kit/batch/db/postgresql`.
  - It is deliberately not a `Flyway` bean: Boot's Flyway auto-configuration backs off when one exists, and the application's own migrations would stop running.
  - It is ordered before the JobRepository and JPA through Boot's database-initializer dependency mechanism.

  ```text
  V6_0_0__spring_batch_6_0.sql     Batch 6.0 schema-postgresql.sql (6 tables, 3 sequences) + indexes
                                   (BATCH_JOB_EXECUTION(JOB_INSTANCE_ID), (STATUS, START_TIME);
                                    BATCH_STEP_EXECUTION(JOB_EXECUTION_ID); BATCH_JOB_INSTANCE(JOB_NAME))
  V6_0_1__adhar_tables.sql         ADHAR_SCHEDULER_LOCK (embedded mode; replaces runtime DDL, K6)
                                   ADHAR_BATCH_EXECUTION_LEASE(JOB_EXECUTION_ID PK, OWNER_POD, OWNER_UID,
                                     NODE, ACQUIRED_AT, HEARTBEAT_AT, LAST_COMMIT_AT)
                                   ADHAR_BATCH_DEAD_LETTER(ID, JOB_EXECUTION_ID, STEP_NAME, BUSINESS_DATE,
                                     ITEM JSONB, ERROR_CLASS, ERROR_MESSAGE, CREATED_AT, REPLAYED_AT)
  V6_0_2__partition_channel.sql    INT_CHANNEL_MESSAGE (Spring Integration; P2, only when transport=jdbc) [S80]
  ```

  Future framework schema changes become versioned migrations; 6.0's `BATCH_JOB_SEQ` → `BATCH_JOB_INSTANCE_SEQ` rename is the precedent [S62].
- **Fail fast.** A Kubernetes-mode run with a resourceless repository exits 2. Tests opt into in-memory with `adhar.batch.repository.allow-in-memory=true`.
- **Must be proven by test (KIT-0.4):**
  - The schema-qualified prefix works on PG 18.
  - Two concurrent launches of the same identity on PG 18 yield exactly one execution.

### 5.9 Graceful stop, recovery, and why restarts do not duplicate

- **`GracefulStopLifecycle`** is a `SmartLifecycle` in the earliest stop phase [S75]. On context close (SIGTERM):

  | Role | Action |
  |---|---|
  | Single / manager | `jobOperator.stop(execution)`, then wait up to `adhar.batch.shutdown.timeout` (default 90 s, below the default `terminationGracePeriodSeconds: 120`) for a terminal status |
  | Worker | Sets `terminateOnly` on its own partition's StepExecution only (`WorkerStopHandler`), so the other partitions finish |

  Batch 6's `JobExecutionShutdownHook` only signals the stop and returns, racing the DataSource close (`JobExecutionShutdownHook.java`). The kit does not use it.
- **The lease.** The single/manager process writes its `ADHAR_BATCH_EXECUTION_LEASE` row at start and heartbeats every 30 s. A STARTED execution is recovered only when its owner pod is gone or the heartbeat is older than `recovery.stale-after` (default 2 min).
  - For native Jobs, `podReplacementPolicy: Failed` already guarantees that the old pod is terminal before a replacement exists [S49].
  - The lease protects the cases with no such guarantee: Volcano `RestartJob`, Indexed-Job managers, and humans creating a restart.
- **Fencing (INV-4).** If a zombie writer survives a `recover` (a manager restarted while a worker still runs an old partition):
  - its next chunk commit updates its StepExecution with an outdated `VERSION`;
  - the update fails with an optimistic-locking error;
  - because the business writes are in the **same transaction**, they roll back with it.
  - The restarted partition resumes from the last committed execution context.

  This is the reason the kit defaults to one DataSource. For S3 writers, write to a staging prefix and publish with a `_SUCCESS` marker after the step (`S3ItemWriterBuilder.staged()` would do this; it is deferred at closure, §15.2 CL-1, so today the job does it itself), or use idempotent object keys.

### 5.10 Partitioning

- **Local (P1).** `LocalPartitioning.of(gridSize, threads)` gives a `TaskExecutorPartitionHandler` preset. `SqlKeyRangePartitioner` splits by primary-key ranges (`MIN/MAX` or `NTILE`); `ObjectPrefixPartitioner` splits by S3 prefixes. CPU is sized to `threads`.
- **Remote (P2): standard Spring Batch Integration**, through `@EnableBatchIntegration`'s `RemotePartitioningManagerStepBuilderFactory` / `RemotePartitioningWorkerStepBuilderFactory`. The manager is in **job-repository polling** mode: it has no reply channel, only a poll interval and a timeout [S66].
- **Transport `jdbc`** (the default, and the only one in P2): a `QueueChannel` backed by Spring Integration's `JdbcChannelMessageStore`, with `PostgresChannelMessageStoreQueryProvider`, whose poll is a single `DELETE … RETURNING` [S80]. It lives on the application's own database:
  - no broker;
  - works in the local profile;
  - partition requests "do not need to be durable"; the repository guarantees each partition runs once [S65].
  - `kafka` and `amqp` are reserved names. RabbitMQ arrives with remote chunking in P4 (durable, single consumer [S65]).
- **Role switch.** `ADHAR_BATCH_ROLE` is `manager`, `worker` or `indexed`. One image, one `@Configuration`. Beans are conditional on the role, so a worker never defines the manager step and vice versa.
- **What the composition passes** (PLAT-2.5, as built 2026-11-14; the kit binds them by Spring's relaxed binding to `adhar.batch.partition.*`, §5.17): on every partitioned run, manager and workers alike, `ADHAR_BATCH_PARTITION_TRANSPORT=jdbc`, `ADHAR_BATCH_PARTITION_GRIDSIZE` (`spec.gridSize`, default `4 × workers`) and `ADHAR_BATCH_PARTITION_TIMEOUT` (`<n>s`: the run's `activeDeadlineSeconds` less 5 minutes, or half of it when that is longer, so a manager stops waiting before the pod is killed). There is no `ADHAR_BATCH_MODE` on a partitioned run: it would bind to `adhar.batch.mode` (`auto | kubernetes | embedded`), and the role already says partitioned.
- **Stale-request guard.**
  - The message group id is `adhar-batch:<job>:<jobKey>`, where `jobKey` is Spring Batch's key of the identifying parameters, which the manager and every worker compute alike.
  - The manager clears the group when it starts or restarts an execution.
  - A worker discards any request whose JobExecution is not STARTED.
  - A request left from a failed attempt therefore never executes.

### 5.11 Remote chunking (P4)

`RemoteChunkingManagerStepBuilderFactory` / `RemoteChunkingWorkerBuilder` [S66] over RabbitMQ `Queue` XRs (each with its dead-letter queue). The middleware must be durable, with guaranteed delivery and a single consumer per message [S65]. That rules out the JDBC channel for chunking. The local profile uses Batch 6 **local chunking** instead [S61]. The run is selected by `ADHAR_BATCH_DISTRIBUTION=chunked` with the same `ADHAR_BATCH_ROLE` values (D11).

**What the kit does until KIT-4.1 and KIT-4.2 exist (as built 2026-11-27; both are deferred, not in this release).** The kit refuses rather than improvises. A pod with `ADHAR_BATCH_DISTRIBUTION=chunked` exits 2 `invalid` with the D13 reason `unsupported-distribution`, in every role (manager, worker, indexed at any index), before parameters are resolved or a step runs, so no pod of a chunked run does the job's work as a single run; the ops commands still run on such a template. A pod that carries `ADHAR_BATCH_DISTRIBUTION` is in Kubernetes mode whatever `ADHAR_BATCH_MODE` says: the mode is not read there, which closes the path by which an `env` entry or an un-prefixed `envFrom` Secret key `ADHAR_BATCH_MODE=embedded` handed the pod to Spring Boot's job runner. With any `OPENLINEAGE_*` variable set the runner logs one INFO line naming the variables, never their values, and ignores them: no event, no `adhar.batch.lineage.events` meter, no effect on the exit code.

**The platform side (built 2026-11-21, A4.10–A4.18) and the contract the kit must meet (KIT-4.1, KIT-4.2). Both kit items were deferred at closure on 2026-11-22 (§15.2, CL-5 and CL-7): until one is reopened the kit refuses a chunked run with exit 2, `unsupported-distribution`, and sends no lineage.** Every pod of a chunked run, manager and workers alike, carries:

| Variable | Value | Kit binding |
|---|---|---|
| `ADHAR_BATCH_ROLE` | `indexed` (index 0 is the manager, `JOB_COMPLETION_INDEX`), or `manager` / `worker` on Volcano | `adhar.batch.role`, unchanged |
| `ADHAR_BATCH_DISTRIBUTION` | `chunked` | `adhar.batch.distribution`: selects the remote-chunking beans instead of the partitioning ones. Never `ADHAR_BATCH_MODE` |
| `ADHAR_BATCH_CHUNKING_TIMEOUT` | `<n>s`, the partition timeout's formula (deadline − 5 min, or half the deadline when that is longer) | `adhar.batch.chunking.timeout`: how long the manager waits for outstanding replies before failing the step |
| `ADHAR_BATCH_CHUNKING_REQUESTS_<key>` | `envFrom` of the request Queue's Secret `<queue>-queue`: `host`, `port`, `vhost`, `queue`, `deadLetterQueue`, `username`, `passwordSecret`, `passwordKey` (and `exchange`, `routingKey` when the Queue binds one). Keys keep their case: `ADHAR_BATCH_CHUNKING_REQUESTS_host` | the manager's outbound adapter and the workers' inbound adapter; publish to the default exchange with the queue name as routing key unless `exchange` is set |
| `ADHAR_BATCH_CHUNKING_REPLIES_<key>` | the same keys for the reply Queue | the workers' outbound and the manager's inbound adapter |
| `ADHAR_BATCH_CHUNKING_PASSWORD` | the broker password (`secretKeyRef rabbitmq/rabbitmq-password`) | the connection factory's password; `passwordSecret`/`passwordKey` are only pointers and are not read |

There is no `ADHAR_BATCH_PARTITION_*` on a chunked run and no `gridSize`. Both Queues are on the platform's one broker, so host, port and user are the same in both prefixes, and the kit may build one `ConnectionFactory` from the request prefix. What the kit owns: a stale-reply guard like §5.10's (purge the reply queue, or discard a reply whose JobExecution is not the one STARTED, when the manager starts or restarts an execution); workers that never acknowledge a chunk before its transaction commits, so a killed worker's chunk is redelivered; and rejecting a poison chunk to the Queue's dead-letter queue rather than requeueing it forever. Restart semantics are Spring Batch's: a restarted manager re-reads from its last committed reader state, so writers must be idempotent (upsert, staged S3) because a chunk processed by a worker whose reply was lost runs again.

**Lineage (D11, KIT-4.2).** With `lineage.enabled` every pod in any mode also carries `OPENLINEAGE_URL`, `OPENLINEAGE_ENDPOINT`, `OPENLINEAGE_NAMESPACE` and, when a token Secret is named, `OPENLINEAGE_API_KEY` (§6.2). The kit's OpenLineage integration reads only those, through the OpenLineage Java client's HTTP transport. Events are job and run level (START, COMPLETE, FAIL, ABORT) with the job named `<OPENLINEAGE_NAMESPACE>` + `<ADHAR_BATCH_NAME>.<ADHAR_BATCH_JOB>`. Inputs and outputs come from the kit's own readers and writers: JDBC tables as `postgresql://<host>:<port>/<db>.<schema>.<table>`, S3 objects as `s3://<bucket>/<prefix>`, and Iceberg tables as the catalogue names them. Emission is asynchronous and bounded. A receiver that is down, slow or refuses the token is logged and counted (`adhar.batch.lineage.events{result}`) and never changes the run's exit code or duration by more than the flush timeout. The client's default endpoint `/api/v1/lineage` is OpenMetadata's NATIVE lineage API, which is why the composition sets `OPENLINEAGE_ENDPOINT` itself.

### 5.12 I/O

| Builder | Phase | Notes |
|---|---|---|
| `JdbcItemReaderBuilder` / `JpaItemReaderBuilder` (existing) | 0 | Page size from `adhar.batch.page.size`, no longer hard-coded 50 (K8) |
| `KeysetPagingItemReaderBuilder` | 1 | Stable order on a unique key, which is what restart needs |
| `PostgresUpsertItemWriterBuilder` | 1 | `INSERT … ON CONFLICT (<keys>) DO UPDATE` — exactly-once output with a unique key |
| `S3ItemReaderBuilder` / `S3ItemWriterBuilder` | 1 (after spike) | Spring Cloud AWS 4.x `Resource` against the RustFS endpoint, path-style. The endpoint, path-style, region and credentials default to the platform's RustFS through `AdharS3EnvironmentPostProcessor` (D26). The spike (KIT-1.5a) must pass before it ships. Multi-object reads by prefix. `staged()` commit in P3. |
| `JsonLinesItemReaderBuilder` / `JsonLinesItemWriterBuilder` | 1 | Until 6.1's `JsonLineMapper`/`JsonLineAggregator` [S63] |
| Kafka, fixed-width, XML presets | 3, deferred at closure (§15.2, CL-2) | Classes already in `spring-batch-infrastructure` 6.0.4 |
| Iceberg / Parquet | 4, deferred at closure (§15.2, CL-6) | Reads via Trino JDBC; bulk writes through the Iceberg API to the RustFS catalogue, never row by row through Trino |

### 5.13 Observability (kit side)

- **Metrics.**
  - Spring Batch's own meters (`spring.batch.job`, `spring.batch.job.active`, `spring.batch.step`, `spring.batch.item.read`, `spring.batch.item.process`, `spring.batch.chunk.write`) are wired by Boot's `BatchObservationAutoConfiguration`.
  - The kit **removes** its duplicates (`adhar.batch.job.*`, `adhar.batch.step.*`) outright, with no legacy toggle (K7, D9).
  - It adds only what is missing:

    | Meter | Type | Tags |
    |---|---|---|
    | `adhar.batch.last.commit` | gauge, epoch seconds | job, step |
    | `adhar.batch.items.dead.lettered` | counter | job, step |
    | `adhar.batch.run` | gauge, 1 while running | job, trigger |

    No business date or execution id goes in a tag (cardinality).
- **Delivery.** `adhar-kit-metrics` gains an OTLP push mode: optional `micrometer-registry-otlp`, plus an EnvironmentPostProcessor mapping `OTEL_EXPORTER_OTLP_ENDPOINT`/`OTEL_METRICS_EXPORTER=otlp` to `management.otlp.metrics.export.*` [S73], modelled on the tracing module's `OtelEnvironmentPostProcessor`.
  - A run pod pushes to Alloy (`:4318`), which forwards OTLP metrics to the hub's remote write (`observability/alloy/values.yaml:247-268`).
  - The registry flushes on context close.
  - Scrape-only would lose every pod shorter than the 30 s scrape interval.
- **Traces.** Job, step and chunk spans only. Per-item observations stay metrics-only (`ItemObservationTracingFilter`); otherwise a million-item run is a million spans. Contract test: a 10,000-item run produces fewer than 50 spans.
- **Logs.** JSON to stdout. MDC carries `batch.job`, `batch.instance`, `batch.execution`, `batch.step`, `batch.partition`, `batch.businessDate`, `k8s.job`. `adhar-kit-logging`'s `BatchJobLogger` events are attached by the kit listeners.
- **Termination summary.** `/dev/termination-log`; the kubelet keeps ≤4096 bytes per container [S53]. The kit caps the summary at 3.5 KB and drops step detail first:

  ```json
  {"v":1,"job":"importJob","batchJob":"importer","instanceId":42,"executionId":97,"status":"COMPLETED",
   "exitCode":0,"exitDescription":"","outcome":"completed","trigger":"schedule","businessDate":"2026-11-03",
   "read":120000,"written":119990,"skipped":10,"deadLettered":10,"filtered":0,
   "start":"2026-11-03T17:30:04Z","end":"2026-11-03T17:43:36Z","image":"sha256:…",
   "steps":[{"name":"importStep","status":"COMPLETED","read":120000,"written":119990,"skipped":10}]}
  ```

### 5.14 Events (kit side)

The kit publishes **in-JVM** `BatchRunEvent`s (`Started`, `Completed`, `Failed`, `Stopped`, `Skipped`, `Recovered`) as Spring `ApplicationEvent`s. `BatchJobFailedEvent` is kept for compatibility. Applications bridge them to business notifications themselves: the kit's bridge to `adhar-kit-notification` is deferred at closure (§15.2, CL-4).

**The kit does not publish to the platform event bus** *(decision, revising the research proposal)*. Platform `adhar.batch` events come from the batch observer (§12), which reads the run object and the termination summary:

- Tenant pods hold no write path to the shared bridge, so they cannot forge events.
- The organisation, team and project on each event come from the object's namespace, not from claims the pod makes.
- A run that dies without writing a summary (OOM, SIGKILL, lost node) still produces an event.

### 5.15 Security (kit side)

- No secrets in parameters (§5.6). Masked logs (the kit's own listener no longer logs parameters at INFO).
- The ServiceAccount token is used for two `GET`s only.
- The runner refuses to start with a resourceless repository.
- The P1 batch image runs as non-root (Paketo default), drops all capabilities and uses the RuntimeDefault seccomp profile (§6.4).

### 5.16 Embedded mode (services that also run a small job) and `BatchFacade`

Embedded mode is kept, fixed and documented as **not** the platform path:

- The launch is **synchronous** on the scheduler thread through `JobOperator.start`. The async `TaskExecutorJobLauncher` is removed (K3).
- The lock is held **and renewed** for the run's duration (`SchedulerLock.renew`). Optionally it is a Kubernetes Lease through `adhar-kit-kubernetes`'s `LeaderElectionService`.
- Identity is `adhar.scheduled-time` = the trigger's nominal fire time, truncated to the whole second. A double fire is therefore the same JobInstance (K6).
- `CronTrigger` gets a time zone; fires later than `adhar.batch.scheduler.misfire-threshold` are skipped and logged.
- The lock table comes from Flyway.
- `BatchFacade.getInstance()` self-initialises from the context, following `NotificationFacade` (K1).
- Whole seconds, not minutes (as built, KIT-0.7, 2026-11-13; this design said "minute" until 2026-11-14): the schedules are six-field expressions with second resolution, so `0/30 * * * * *` has two slots a minute, and truncating to the minute would make the second one "already ran".
- **Two engines** (D24, §5.20). With KIT-Q.1 this scheduler becomes the engine `simple` of `BatchScheduler`. The engine `quartz` adds a clustered JDBC job store, calendars, runtime triggers and per-trigger misfire policies, behind the same API and the same slot identity.

### 5.17 Properties

| Property | Default | Meaning |
|---|---|---|
| `adhar.batch.enabled` | `true` | Module switch; the auto-configuration also requires at least one `Job` bean |
| `adhar.batch.mode` | `auto` | `auto` \| `kubernetes` \| `embedded` |
| `adhar.batch.job` | env `ADHAR_BATCH_JOB` | Job to run in Kubernetes mode |
| `adhar.batch.role` | env `ADHAR_BATCH_ROLE` (`single`) | `single` \| `manager` \| `worker` \| `indexed` |
| `adhar.batch.repository.schema` / `.table-prefix` | `batch` / `BATCH_` | Schema-qualified prefix |
| `adhar.batch.repository.migrate` | `true` | Run the kit's Flyway |
| `adhar.batch.repository.allow-in-memory` | `false` | Tests only |
| `adhar.batch.recovery.heartbeat-interval` / `.stale-after` / `.max-wait` | `30s` / `2m` / `10m` | §5.9 |
| `adhar.batch.shutdown.timeout` | `90s` | Must be below the pod's grace period |
| `adhar.batch.exit.already-complete` | `success` | `success` (exit 0) \| `fail` (exit 3) |
| `adhar.batch.chunk.size` / `adhar.batch.page.size` | `100` / `500` | Builder defaults (K8) |
| `adhar.batch.retry.max-attempts` / `.initial-backoff` / `.max-backoff` | `3` / `1s` / `30s` | Retry presets |
| `adhar.batch.dead-letter.enabled` | `true` | JDBC DLQ |
| `adhar.batch.partition.transport` / `.grid-size` / `.poll-interval` / `.timeout` | `jdbc` / `4×workers` / `5s` / activeDeadline − 5m (half the deadline when that is longer) | §5.10; the composition sets transport, grid size and timeout as `ADHAR_BATCH_PARTITION_*` |
| `adhar.batch.distribution` | env `ADHAR_BATCH_DISTRIBUTION` (`partitioned`) | `partitioned` \| `chunked` (P4, D11): which manager/worker beans the role selects; the composition sets it only on a chunked run |
| `adhar.batch.chunking.timeout` | env `ADHAR_BATCH_CHUNKING_TIMEOUT` (deadline − 5m, as the partition timeout) | P4, §5.11: how long a chunked manager waits for outstanding replies; the connection comes from the `ADHAR_BATCH_CHUNKING_{REQUESTS,REPLIES}_*` and `_PASSWORD` variables, not from properties |
| `adhar.batch.telemetry.trace-items` | `false` | Per-item spans |
| `adhar.batch.scheduler.enabled` / `.time-zone` / `.misfire-threshold` / `.lock` | `false` / `UTC` / `10m` / `jdbc` | Embedded mode |
| `adhar.batch.scheduler.engine` | `simple` | `simple` \| `quartz` (§5.20); the `adhar.batch.quartz.*` properties are listed in §5.20.7 |

Removed or renamed: `max-concurrent-jobs` (async launcher gone), `retry-on-failure` (it was a *step* default and is now `retry.*`), `default-chunk-size`/`default-page-size` (renamed). Renames are direct — no deprecated aliases (D9).

### 5.18 Auto-configuration

- `@AutoConfiguration(afterName = {BatchAutoConfiguration (Boot), BatchJdbcAutoConfiguration, DataSourceAutoConfiguration, the Micrometer metrics/observation auto-configurations})` — the kit's own convention, as in event sourcing and cache [S74].
- `@ConditionalOnBean(Job.class)`: a service with no jobs gets nothing.
- Imports file unchanged (`META-INF/spring/…AutoConfiguration.imports`).
- KIT-0.2's guard test uses **`@SpringBootTest` with real auto-configuration** against Testcontainers Postgres, not an `ApplicationContextRunner` with user beans. The latter is what hid K2.

### 5.19 Test support (`adhar-kit-test-commons`)

- **`@AdharBatchTest`** composes:
  - `@SpringBatchTest` (`JobOperatorTestUtils`, `JobRepositoryTestUtils`; JUnit 5 only [S68]);
  - Testcontainers Postgres (`PostgresTestContainer`, `postgres:18.4`);
  - the kit's Flyway schema;
  - optional LocalStack S3 (`LocalStackTestContainer`).
- **`RestartScenario`**: fail at item N through a `FailureInjector` bean, restart with the same parameters, then assert the row count, no duplicates and the STEP status history.
- **`BatchContractAssertions`**: compares `@AdharBatchJob` parameters with `deploy/base/batchjob.yaml`; checks memory ≥ the JVM floor and that grace exceeds the shutdown timeout.

Everything runs under app-ci's kubedock: public images, explicit tags, no bind mounts.

### 5.20 In-service scheduling on Quartz (addendum, 2026-11-14, D24)

The platform path runs one pod per attempt (§0). Some jobs belong inside a long-running service instead: they fire every few seconds, they follow business hours, or the service's own events start them. §5.16's embedded scheduler covers a few fixed cron schedules. This addendum gives it a second engine on **Quartz**, with a clustered JDBC job store in the application's own Postgres, so those jobs run exactly once across the service's replicas, survive a replica dying mid-run, honour business calendars and accept triggers created at run time.

It changes the kit, one template, the Console and the CLI. It changes nothing on the platform: no CRD, no composition, no package. Work items are KIT-Q.n, TPL-Q.n, CON-Q.n and CLI-Q.1 (§16), with acceptance AQ.1–AQ.8 (§15).

#### 5.20.1 When to use which

| Need | Platform `BatchJob` (CronJob → Job) | In-service, engine `simple` | In-service, engine `quartz` |
|---|---|---|---|
| Cadence | ≥ 10 minutes: every run pays a JVM start (≈154 s measured on a busy node, R9) | any, down to seconds | any, down to seconds |
| Runs per schedule slot across replicas | one (one CronJob) | one (lock row + JobInstance) | one (clustered store + JobInstance) |
| A replica dies mid-run | the Job controller replaces the pod; the runner recovers (§5.9) | the lock expires; the slot is lost until the next fire | another replica re-fires the slot at once and the kit recovers it (§5.20.5) |
| Business calendars (D5) | Phase 3: the run exits 0 `skipped(calendar)` | no | yes: excluded days never fire (§5.20.6) |
| Triggers created by the service's own events (a request, a message, a received file) | no; Console/CLI "run now" only | no | yes: durable one-shot triggers, idempotent by run name (§5.20.5) |
| Business-hours intervals ("every 5 min, 09:00–17:00, business days") | no | no | yes: daily-interval trigger + calendar |
| Own resources, queue, gang, Kargo verification, Console run/stop/restart/hold | yes | no: it shares the service's pod | no: it shares the service's pod |
| Console and CLI | full (§7, §8) | none | read-only schedule view (§5.20.8) |

- **The platform `BatchJob` stays the default.** A job that is long, memory-heavy, partitioned, or that operators must run, stop and restart belongs there: an in-service run competes with the service's request traffic, is not a Kubernetes object, and a rollout of the service stops it.
- **In-service is for small, frequent or event-driven work** that needs the service's own state (its connection pools, caches, its received files) and finishes well inside `adhar.batch.shutdown.timeout`.
- **`simple` vs `quartz`.** `simple` is enough for a handful of fixed cron schedules. Choose `quartz` for any of: calendars, runtime triggers, interval or business-hours triggers, a misfire policy per trigger, or failover of an in-flight run to another replica.

#### 5.20.2 One API, two engines (the coexistence decision)

**Decision *(D24)*: a backend switch, not a replacement.** `BatchScheduler` stays the one public API (`scheduleJob`, `cancelScheduledJob`, `listScheduledJobs`, `nextFireTime`, `runningJobs`). Its current implementation becomes the engine `simple`, and a second engine `quartz` is added beside it. `adhar.batch.scheduler.engine` selects one; the default is `simple`.

Why, rather than replacing the simple engine with Quartz:
1. **D9 has nothing to deprecate.** The kit stays 0.1.0 and never deprecates. A replacement would remove the simple engine's lock table, its properties and its behaviour in the same change, and move every embedded-mode service onto eleven Quartz tables and a new dependency at once. A backend switch removes nothing.
2. **The common case needs none of Quartz.** A service with two nightly cron jobs gets them from the simple engine with one lock row. Quartz's eleven tables, its check-in writes and its Java-serialised calendars are paid only by services that use what they buy.
3. **One identity, so switching loses nothing.** Both engines derive a slot's JobParameters from one function, `SlotIdentity` (KIT-Q.1, §5.20.5). A job keeps its JobInstances, its restart point and its run names when its service changes engine. One contract suite runs against both engines (KIT-Q.6) and pins that.
4. **The richer surface stays out of the simple engine.** Calendars, runtime triggers and misfire policies exist only on the engine that can honour them: `BatchTriggers`, the API for runtime triggers, is a bean only when `engine=quartz`. The simple engine never pretends to have them.

The cost is two engines to maintain. It is bounded by the shared identity function, the shared outcome enum (`SlotOutcome`) and the shared contract suite. If the simple engine ever stops earning its place, it is removed in one change with every caller migrated (D9), not deprecated first.

#### 5.20.3 The job store: schema, tables and prefix rules

- **Dependency.** `spring-boot-starter-quartz`, an **optional** dependency of `adhar-kit-batch` (Boot 4.1.0 manages Quartz **2.5.2**). The kit's Quartz configuration activates on `adhar.batch.scheduler.enabled=true`, `engine=quartz` and the Quartz classes. `engine=quartz` without them fails the start with a message naming the dependency.
- **Data source.** The JobRepository's DataSource (`@BatchDataSource`, else the primary one), set on Boot's `SchedulerFactoryBean` by a kit `SchedulerFactoryBeanCustomizer`. The Quartz store, the JobRepository and the kit's tables therefore share one database and one schema.
- **Tables.** Quartz's eleven tables (`QRTZ_JOB_DETAILS`, `QRTZ_TRIGGERS`, `QRTZ_SIMPLE_TRIGGERS`, `QRTZ_CRON_TRIGGERS`, `QRTZ_SIMPROP_TRIGGERS`, `QRTZ_BLOB_TRIGGERS`, `QRTZ_CALENDARS`, `QRTZ_PAUSED_TRIGGER_GRPS`, `QRTZ_FIRED_TRIGGERS`, `QRTZ_SCHEDULER_STATE`, `QRTZ_LOCKS`) in the batch schema (`adhar.batch.repository.schema`, default `batch`), beside `BATCH_*` and `ADHAR_*`.
- **Migrations: a second Flyway stream of the kit's.**
  - Location `classpath:com/adhar/kit/batch/db/postgresql/quartz`, history table `<schema>.adhar_batch_quartz_schema_history`.
  - First migration `V2_5_2__quartz_tables.sql`: Quartz 2.5.2's own `org/quartz/impl/jdbcjobstore/tables_postgres.sql` without its `DROP` statements, with unqualified names. Flyway's default schema puts them in the batch schema. Versioned by the Quartz release it copies, as `V6_0_0` is by Spring Batch's.
  - Runs only when `engine=quartz`, after the main stream (`BatchSchemaMigrator`) and before the scheduler starts. It uses the same database-initializer detector mechanism as the main stream (`BatchSchemaMigratorDetector`), and Boot's Quartz scheduler already declares that it depends on database initialisation.
  - **Why a separate stream:** a service on `simple` gets no Quartz tables; Quartz's DDL versions follow Quartz, not Spring Batch; and the main stream's reserved `V6_0_2` (the partition channel, KIT-2.1) can land before or after it without Flyway refusing an out-of-order migration.
  - `adhar.batch.repository.migrate=false` verifies that the eleven tables exist instead, as the main stream does for its own.
- **Prefix rules (normative):**
  1. `org.quartz.jobStore.tablePrefix` is **`<schema>.QRTZ_`**, set by the kit. An application value that differs fails the start.
  2. The table names are fixed. The prefix is not configurable, because the migration that creates the tables is released and never changes.
  3. `adhar.batch.repository.table-prefix` must not begin with `QRTZ_` or `ADHAR_`; the kit refuses such a value, which would collide with these tables or the kit's own.
  4. `spring.quartz.jdbc.initialize-schema` is forced to `never`. Boot's initializer would create unqualified tables in the connection's default schema (`public`), outside the kit's history; an application setting `always` or `embedded` fails the start.
  5. Names stay **unquoted**. Postgres folds unquoted identifiers to lower case, and both the DDL and Quartz's statements are unquoted, so `batch.QRTZ_TRIGGERS` resolves to `batch.qrtz_triggers`. Quoting either side breaks the match.
  6. An application that already runs Quartz on another store or prefix is refused with a message, not migrated silently: move its own jobs into the kit's store, where they share the scheduler (the job group `adhar-batch` and the trigger groups `adhar-batch-config` and `adhar-batch-runtime` are reserved), or stay on `simple`.
- **Guard (KIT-Q.2):** a Testcontainers test migrates PG 18 and compares every table and column with the `tables_postgres.sql` inside the Quartz jar on the test classpath, so a Quartz bump that changes the DDL fails the build until a new migration is written.

#### 5.20.4 Quartz settings the kit owns

The kit sets these through `spring.quartz.*` and a `SchedulerFactoryBeanCustomizer`. An application value that contradicts one fails the start, naming the property, because each is what one of §5.20's guarantees rests on.

| Setting | Value | Why |
|---|---|---|
| `spring.quartz.job-store-type` | `jdbc` | Durable triggers; the cluster |
| `spring.quartz.jdbc.initialize-schema` | `never` | The kit's Flyway owns the tables (rule 4) |
| `org.quartz.jobStore.driverDelegateClass` | `org.quartz.impl.jdbcjobstore.PostgreSQLDelegate` | Postgres `BYTEA` and `BOOL` handling |
| `org.quartz.jobStore.tablePrefix` | `<schema>.QRTZ_` | Rules 1–2 |
| `org.quartz.jobStore.isClustered` | `true` | One fire per trigger across replicas, and failover. Quartz serialises trigger acquisition on the `TRIGGER_ACCESS` row of `QRTZ_LOCKS`. |
| `org.quartz.jobStore.acquireTriggersWithinLock` | `true` | Acquisition inside the lock, as Quartz requires for batch acquisition in a cluster |
| `org.quartz.jobStore.useProperties` | `true` | The JobDataMap holds strings only: no Java-serialised application objects in `QRTZ_*`, so a class change never breaks a stored trigger |
| `org.quartz.jobStore.misfireThreshold` | `adhar.batch.scheduler.misfire-threshold` (10 min) | Lateness below it is not a misfire (§5.20.6) |
| `org.quartz.jobStore.clusterCheckinInterval` | `adhar.batch.quartz.cluster-checkin-interval` (15 s) | How fast a dead replica is noticed |
| `org.quartz.scheduler.instanceName` | `adhar.batch.quartz.scheduler-name` | The cluster's identity (the `SCHED_NAME` column): equal across one service's replicas, distinct per service |
| `org.quartz.scheduler.instanceId` | `AUTO` | Host name (the pod name) plus a timestamp: unique per process, readable in `QRTZ_SCHEDULER_STATE` |
| `org.quartz.threadPool.threadCount` | `adhar.batch.scheduler.pool-size` | How many runs at once on a replica; a run is synchronous on its thread, as on `simple` |
| `spring.quartz.overwrite-existing-jobs` | `true` | Configured triggers follow the properties at every start (§5.20.5) |
| `spring.quartz.wait-for-jobs-to-complete-on-shutdown` | `false` | The kit's own lifecycle stops runs first (§5.20.5) |
| `SchedulerFactoryBean.phase` | `Integer.MAX_VALUE - 1` | The kit's lifecycle (`Integer.MAX_VALUE`) stops before the scheduler |

#### 5.20.5 From a trigger to a Spring Batch run

- **One durable JobDetail per Spring Batch job**: key `<scheduleName>` in group `adhar-batch`, class `com.adhar.kit.batch.scheduler.quartz.BatchLaunchJob`, `@DisallowConcurrentExecution` (cluster-wide in a JDBC store, so one Spring Batch job never runs twice at once across the replicas), `requestsRecovery = true`, JobDataMap `{job: <bean name>}`.
- **Two trigger groups.**
  - `adhar-batch-config`: the triggers in properties, named `<scheduleName>.<name>`. They are reconciled at every start: added, updated, and removed when no longer configured. In a rolling update the newest start wins, which is the new version.
  - `adhar-batch-runtime`: triggers created through `BatchTriggers` while the service runs. They persist in the store, survive every restart, and are never touched by the reconcile.
- **`scheduleName`**: `adhar.batch.quartz.jobs.<job>.name`, defaulting to the job's bean name as a DNS-1035 label of at most 40 characters (`importJob` → `import-job`). It is the `<batchjob>` of naming v1 for in-service runs.
- **The launch** (`BatchLaunchJob.execute`, on a Quartz worker thread):

  ```text
  job      = jobResolver.resolve(dataMap.job)                 # unknown, or has an incrementer → refused at start, never here
  kind     = trigger.jobDataMap["adhar.kind"]                 # config | now | at | resume (table below)
  if kind == resume:
    params = trigger.jobDataMap["adhar.identity"]             # the STOPPED execution's identifying parameters, as stored;
                                                              # neither resolved nor passed through SlotIdentity again
  else:
    nominal  = kind == config ? slotOf(context)               # the slot this fire stands for (below)
             : kind == at     ? trigger.jobDataMap["adhar.nominal"]   # the requested instant, never the fire time
             : none                                           # now: there is no slot
    input    = trigger.jobDataMap["adhar.params"]             # JSON of INPUT parameters; runtime triggers only
    resolved = JobParametersResolver.resolve(spec, input, Optional.ofNullable(nominal at zone), zone)   # zone = the trigger's
    params   = SlotIdentity.of(spec, resolved, nominal)       # + adhar.scheduled-time only when nominal is present
                                                              #   and no identifying SCHEDULE param is declared
  params  += provenance: adhar.trigger=embedded, adhar.trigger.key=<group.name>, adhar.run=<runName>,
                         adhar.app.version, adhar.scheduler.instance=<instanceId>       (all non-identifying)
  runName  = RunIdentity.runName(scheduleName, identifying(params))                       # naming v1
  last     = batchOperator.findLastExecution(job, identifying(params))
  switch last?.status:
    null, FAILED, STOPPED            → batchOperator.start(job, params)                    # a restart when the instance exists
    COMPLETED                        → outcome skipped(already-complete)
    ABANDONED                        → outcome failed(abandoned); logged ERROR: a new identity is needed
    STARTING / STARTED / STOPPING:
        owner = lease.owner(last)                                                         # ADHAR_BATCH_EXECUTION_LEASE.OWNER_POD = Quartz instanceId
        if context.isRecovering() or owner has no fresh check-in in QRTZ_SCHEDULER_STATE
                                     → batchOperator.recover(last); batchOperator.start(job, params)   # outcome recovered
        else                         → outcome skipped(duplicate)
  wait synchronously for the end; record the outcome (meters, BatchRunEvent, the report)
  ```

- **Identity rules (normative):**
  1. The parameters are resolved by **the same `JobParametersResolver` as the Kubernetes runner**, with the slot's nominal time as the scheduled time, in the trigger's time zone. A `@JobParam(source = SCHEDULE)` business date is therefore the nominal date in that zone, exactly as for a CronJob run.
  2. On a fire **that has a nominal time** (a configured trigger, or `fireAt`; table below), a job that declares **no identifying schedule-sourced parameter** gets the identifying `adhar.scheduled-time` (the nominal time, ISO-8601 UTC, whole seconds): the simple engine's `slotParameters`. A `fireNow` has no nominal time and never gets it. Both engines build parameters through `SlotIdentity` (KIT-Q.1), and the simple engine moves onto it in the same change (D9), so it starts resolving declared parameters too.
  3. **A trigger that fires more often than its identity changes runs once per identity.** Later fires are `skipped(already-complete)`, and a FAILED or STOPPED instance is restarted at the next fire. That is the "poll every 5 minutes until the day's feed has arrived" pattern, with no extra code.
  4. **Naming v1** (§8.3) names the run: `runName = <scheduleName>-<hash8>` over the identifying parameters, `adhar.scheduled-time` included when present. It is recorded as the non-identifying `adhar.run`, in the MDC as `batch.run`, on every `BatchRunEvent` and in the report.
  5. **Runtime triggers are idempotent by run name.** `BatchTriggers.fireNow(job, params)` and `fireAt(job, instant, params)` resolve and validate the parameters synchronously, exactly as the launch will (an invalid request throws `ParameterValidationException` to the caller, as exit 2 would), and compute the run name from the resulting identity. Then, in this order:
     - the identity's last execution is COMPLETED: nothing is stored, and the call returns that run as `COMPLETED`;
     - a trigger keyed by that run name is stored already: it is returned as `PENDING`, and nothing new is stored;
     - otherwise a one-shot `adhar-batch-runtime` trigger whose key **is** the run name is stored and returned as `SCHEDULED`.

     Asking twice for the same identity therefore stores one trigger and yields one run, whether the second call comes before the first has fired or after it has finished, as `AlreadyExists` does for a Kubernetes run (AQ.6). Quartz deletes a one-shot trigger after its fire, which is why the COMPLETED check comes first.
  6. **A `fireNow` identity is the parameters the caller gives, and nothing else.** There is no slot, so there is no `adhar.scheduled-time` and no scheduled business date. A `@JobParam(source = SCHEDULE)` parameter must be passed explicitly, as for a manual run of a Kubernetes job, which never takes `now()` for a business date (§5.5); missing, it is a `ParameterValidationException`. A job whose resolved identifying parameters are **empty** is refused the same way: its only JobInstance would be "the empty identity", so the first call would run and every later call would return `COMPLETED` forever. Such a job is run with `fireAt(job, instant, params)`, whose identity is keyed on the instant.
  7. **`fireAt`'s nominal time is the requested instant** (truncated to the whole second), stored in the trigger's JobDataMap as `adhar.nominal` and resolved in `adhar.batch.scheduler.time-zone`. It is never `getScheduledFireTime()`: a runtime trigger misfires with `MISFIRE_INSTRUCTION_FIRE_NOW` (§5.20.6), which moves the fire time to the handling time. Two `fireAt` calls with the same instant and parameters are one identity, so one trigger and one run.
  8. **A resume trigger replays an identity; it never derives one.** The shutdown's re-queue (below) stores the STOPPED execution's identifying parameters verbatim as `adhar.identity`, under the same run name. A new version's resolver defaults, or a SCHEDULE parameter resolved in another zone, therefore cannot turn the restart into a new JobInstance. A resume trigger is itself idempotent by run name, so it and a `fireNow` for the same identity collapse to one.

  | Trigger | `adhar.kind` | Nominal time | `adhar.scheduled-time` | Identity |
  |---|---|---|---|---|
  | `cron` | `config` | `slotOf(context)`, a slot of the expression and the calendar | when no identifying SCHEDULE parameter is declared | rules 1–2 |
  | `interval` | `config` | `slotOf(context)`, a slot of the kit's grid `start + n × every` (never Quartz's `startTime`) | as `cron` | rules 1–2 |
  | `daily` | `config` | `slotOf(context)`, a slot of `from`/`to`/`every`/`days` and the calendar | as `cron` | rules 1–2 |
  | `fireNow` | `now` | none | never | the caller's parameters (rule 6); refused when empty |
  | `fireAt` | `at` | the requested instant, from `adhar.nominal` | as `cron` | rules 1–2 with that instant (rule 7) |
  | resume | `resume` | not used | as stored | the STOPPED execution's, verbatim (rule 8) |

- **Which slot a fire stands for (`slotOf`)**, for a configured trigger: the latest slot of the trigger's **own grid** at or before `context.getScheduledFireTime()`, where the grid is the `cron` expression, the `daily` window, or the `interval` grid below, each minus the calendar's excluded times. A regular fire lies on the grid, so `slotOf` returns it unchanged. Two misfire instructions move the fire time off the grid, and the kit never takes an identity from either:
  - `MISFIRE_INSTRUCTION_FIRE_ONCE_NOW` (`cron`, `daily`) reschedules the trigger to fire *now*, so the scheduled time is the misfire's handling time. The trigger's later fires return to its expression or window by themselves.
  - `MISFIRE_INSTRUCTION_RESCHEDULE_NOW_WITH_EXISTING_REPEAT_COUNT` (`interval`) sets the `SimpleTrigger`'s **`startTime`** to the handling time, so Quartz's own schedule then contains the late fire, and every later fire is shifted by the same amount. That is why an interval trigger's grid is not Quartz's. **The interval grid is the configured `start` (default the Unix epoch, `1970-01-01T00:00:00Z`) plus whole multiples of `every`.** It is written into the trigger's JobDataMap as `adhar.grid.start` and `adhar.grid.every` when the trigger is reconciled, and is never read back from `startTime`. Every 5 min with slots :00 and :05, handled at :07, the identity is :05. After such a fire the kit re-anchors the trigger: it reschedules it with `startTime` = the next grid slot, so the following fires land on the grid again instead of at :12, :17 and so on.
  - On a recovery fire (`context.isRecovering()`), the scheduled time is the original slot that Quartz records in the recovery trigger's data, `Scheduler.FAILED_JOB_ORIGINAL_TRIGGER_SCHEDULED_FIRETIME_IN_MILLISECONDS`, and `slotOf` is taken from that.

  KIT-Q.3 pins all of these against a real clustered store: a regular fire, `FIRE_ONCE_NOW`, an interval `RESCHEDULE_NOW` and its re-anchoring, and a recovery fire.
- **The owner check.** A Quartz run writes the same `ADHAR_BATCH_EXECUTION_LEASE` row as a Kubernetes run, with `OWNER_POD` = the Quartz instance id. Its liveness is that instance's check-in in `QRTZ_SCHEDULER_STATE`, not a heartbeat of the lease: Quartz already maintains it, and it is the same signal that makes Quartz re-fire a dead instance's work.
- **A replica dying mid-run** (AQ.3). The replica stops checking in. After `cluster-checkin-interval` plus Quartz's tolerance, another replica's cluster manager finds the in-flight fire in `QRTZ_FIRED_TRIGGERS`, and because the JobDetail requests recovery it re-fires it with `isRecovering()`. The kit recovers the STARTED execution and restarts it from its last commit (INV-2). A zombie writer is fenced by the StepExecution version, as in §5.9 (INV-4).
- **Shutdown** (a rollout, a scale-down). The kit's `SmartLifecycle` stops first (§5.20.4):
  1. It puts the scheduler in standby, so this replica acquires nothing new.
  2. It asks every running execution to stop at its next chunk boundary (`BatchOperator.stop`), and waits up to `adhar.batch.shutdown.timeout`.
  3. For each run that recorded STOPPED, it stores a one-shot `adhar-batch-runtime` resume trigger (`adhar.kind=resume`) carrying the execution's identifying parameters verbatim and keyed by its run name (identity rule 8), so another replica resumes it within one acquisition cycle instead of at the next slot.
  4. Then the scheduler shuts down. A run that did not stop in time is left to Quartz's recovery on another replica, as if the replica had died.
- **Overruns.** `@DisallowConcurrentExecution` blocks the trigger while its job runs. Slots that pass meanwhile are misfires once the threshold has passed, and the trigger's misfire policy applies (§5.20.6). With the default policy `latest`, that is the simple engine's behaviour: only the latest missed slot runs.

#### 5.20.6 Triggers, misfires and calendars

- **Trigger kinds** (properties `adhar.batch.quartz.triggers.<job>[n]`):

  | `kind` | Quartz trigger | Fields |
  |---|---|---|
  | `cron` | `CronTrigger` | `expression` (Quartz syntax, seconds first, optional year) |
  | `interval` | `SimpleTrigger`, repeating forever, `startTime` = the first grid slot after the reconcile | `every` (a duration ≥ 1 s), optional `start` (an instant, default the Unix epoch): the grid anchor, `start + n × every` (§5.20.5) |
  | `daily` | `DailyTimeIntervalTrigger` | `from`, `to` (times of day), `every`, `days` (days of week) |
  | runtime `fireNow` / `fireAt` | `SimpleTrigger`, once | `BatchTriggers` call: job, parameters, instant (`fireAt`) |
  | resume (kit-internal) | `SimpleTrigger`, once | stored by the shutdown re-queue (§5.20.5) |

  Every configured trigger also takes `name`, `time-zone` (default `adhar.batch.scheduler.time-zone`), `calendar`, `misfire`, `priority` and `parameters` (values for declared INPUT parameters, validated at start).
- **The simple engine's schedules still work under Quartz.** `adhar.batch.scheduler.jobs.<job>: "<cron>"` uses Spring's six-field syntax, which Quartz does not accept as is: Quartz needs `?` in one of the two day fields, and numbers days of the week 1 = Sunday where Spring uses 0 or 7 = Sunday and 1 = Monday. The kit converts the expression (macros such as `@daily` expanded first, `?` set in the field that is `*`, numeric days of the week renumbered). It then checks the conversion at start: both parsers' next 400 fire times from a fixed instant, in UTC, in three daylight-saving zones (New York, London, Sydney) and in the service's own `adhar.batch.scheduler.time-zone` when none of those shares its rules, must agree, or the start fails naming the first slot where they differ. **A difference only at a clock change warns instead (R12, decided 2026-11-22, replacing "fail"):** where the zone changes offset between the last fire the two agree on and the two that differ, and the two parsers agree at both of that change's offsets (a wrong conversion fires elsewhere in a zone without clock changes too, so it never qualifies, however close to a change it lands). Mostly that is a repeated local time, which the two parsers read differently: Spring fires at the earlier offset and again at the later one, Quartz once at the later (a skipped time both skip). Around a change at 23:00, or of half an hour or two hours (America/Nuuk, Australia/Lord_Howe, Antarctica/Troll), one parser drops a fire the other keeps, up to a day apart; that warns too. That is not a wrong conversion, and it moves a fire only for a service that switches engine, so a common nightly 01:30 no longer fails the start of a service in Singapore. The start logs ONE WARN per expression naming each zone, the first affected local date and both fire times, says whether the service's own zone is affected (a zone without clock changes is not: only an engine switch in a daylight-saving zone would see the hour move), and gives the remedies (move it out of the local hours those changes repeat or skip, 01:00-02:59 in New York, London and Sydney, or write it as a `cron` trigger in Quartz syntax); `adhar.batch.scheduler.cron.dst.differences` (tag `job`) counts one per zone. The check then resynchronises both parsers past the later instant, so a doubled or skipped fire does not cascade into false disagreements. Any other difference still fails: a wrong conversion never starts. Quartz-only features (`L`, `W`, `#`, a year field) are written as a `cron` trigger in Quartz syntax.
- **Misfire policies.** A fire later than `misfire-threshold` is a misfire, and the trigger's `misfire` (default `adhar.batch.quartz.misfire`, default `latest`) maps to Quartz's instruction for its kind:

  | `misfire` | `cron` | `interval` | `daily` | What runs |
  |---|---|---|---|---|
  | `skip` | `MISFIRE_INSTRUCTION_DO_NOTHING` | `MISFIRE_INSTRUCTION_RESCHEDULE_NEXT_WITH_REMAINING_COUNT` | `MISFIRE_INSTRUCTION_DO_NOTHING` | Nothing; the next regular slot. The simple engine's behaviour beyond its threshold. |
  | `latest` (default) | `MISFIRE_INSTRUCTION_FIRE_ONCE_NOW` | `MISFIRE_INSTRUCTION_RESCHEDULE_NOW_WITH_EXISTING_REPEAT_COUNT` | `MISFIRE_INSTRUCTION_FIRE_ONCE_NOW` | One run now, with the identity of the latest missed slot (`slotOf`). A Kubernetes CronJob's behaviour within `startingDeadlineSeconds`. |
  | `all` | `MISFIRE_INSTRUCTION_IGNORE_MISFIRE_POLICY` | same | same | Every missed slot, oldest first, each with its own identity, so a business-date job backfills the dates it missed. At most `adhar.batch.quartz.max-catch-up` (24) slots: older ones are skipped and counted. |

  A runtime or resume one-shot trigger always uses `MISFIRE_INSTRUCTION_FIRE_NOW`, whatever the policy: it stands for an event, and dropping it would lose the event. Its identity does not move with it (§5.20.5 rules 7–8).
- **One behaviour changes when a service switches from `simple` to `quartz`:** a slot missed by more than the threshold, while every replica was down, runs once at the next start under `latest`, where the simple engine skips it. `misfire: skip` keeps the simple engine's behaviour.
- **Calendars: D5 mapped onto Quartz.**
  - The kit registers each calendar as `AdharBusinessCalendar`, a kit class extending `org.quartz.impl.calendar.BaseCalendar`. A time is included when its date, in the calendar's zone, is listed in `businessDays`, or is neither a `weekendDays` day nor listed in `holidays`. That is exactly D5's rule.
  - Quartz's built-in calendars cannot express it. A trigger's calendar chain includes a time only when every calendar in the chain includes it, so `HolidayCalendar` over `WeeklyCalendar` can exclude weekends and holidays but cannot bring back a working Saturday listed in `businessDays`.
  - **Sources:** a D5 calendar file, mounted from the calendar ConfigMap the platform already uses (`adhar.batch.quartz.calendars.<name>.file`, the same `calendar.yaml` shape), or inline properties with the same keys. One parser, `BusinessCalendar` (KIT-Q.4), serves both this engine and the Kubernetes runner's Phase-3 calendar evaluation.
  - Calendars are re-registered at every start (`replace = true`, `updateTriggers = true`) and re-read every `calendars.refresh-interval` (5 min), because a mounted ConfigMap changes in place. Quartz stores a calendar Java-serialised in `QRTZ_CALENDARS`, so that row is never the source of truth. The class has a fixed `serialVersionUID` and JDK-typed fields only.
  - **A trigger and its calendar share one time zone**, or the start fails. A business day is a date, and a date depends on the zone.
  - **What differs from the platform path:** the platform's CronJob fires on every cron slot, and the runner exits 0 `skipped(calendar)` on a day that is not a business day (D5). Under Quartz an excluded day never fires: there is no run and no event, and `next fire` already skips it. The calendar changes the trigger's fire times, not the run's outcome.

#### 5.20.7 Properties

| Property | Default | Meaning |
|---|---|---|
| `adhar.batch.scheduler.engine` | `simple` | `simple` (§5.16) \| `quartz` |
| `adhar.batch.scheduler.{enabled,time-zone,misfire-threshold,pool-size,jobs.*}` | as §5.17 | Shared by both engines; under Quartz they set the default zone, `misfireThreshold`, `threadCount` and cron triggers |
| `adhar.batch.scheduler.lock` | `jdbc` | Under Quartz it must be `jdbc` (the clustered store is the lock); `none` fails the start, because a non-clustered JDBC store would fire every trigger on every replica |
| `adhar.batch.scheduler.{lock-lease,lock-renew-interval}` | as §5.17 | `simple` only |
| `adhar.batch.quartz.scheduler-name` | `${spring.application.name}` | `instanceName`; required; one per service. `spring.application.name` is itself required with the engine `quartz` (2026-11-27): it is the owner FQ4 records on every JobDetail, and with the scheduler's name as its fallback two unnamed services on one `scheduler-name` each deleted the other's jobs as retired instead of failing the start |
| `adhar.batch.quartz.cluster-checkin-interval` | `15s` | `clusterCheckinInterval` |
| `adhar.batch.quartz.misfire` | `latest` | `skip` \| `latest` \| `all`: the default per trigger |
| `adhar.batch.quartz.max-catch-up` | `24` | Most slots `all` runs after one outage |
| `adhar.batch.quartz.jobs.<job>.name` | the bean name as a DNS label | `scheduleName` (§5.20.5) |
| `adhar.batch.quartz.triggers.<job>[n].*` | — | `name`, `kind`, `expression` \| `every`/`start` \| `from`/`to`/`every`/`days`, `time-zone`, `calendar`, `misfire`, `priority`, `parameters` |
| `adhar.batch.quartz.calendars.<name>.*` | — | `file`, or `time-zone`, `weekend-days`, `holidays`, `business-days` (D5's keys) |
| `adhar.batch.quartz.calendars.refresh-interval` | `5m` | Re-read of calendar files |
| `adhar.batch.quartz.report.{enabled,name,min-interval}` | `true` in Kubernetes / `<scheduler-name>-batch-schedules` / `10s` | The schedule report (§5.20.8) |

Nothing is renamed and nothing is deprecated (D9): every existing `adhar.batch.scheduler.*` key keeps its meaning under `simple`.

#### 5.20.8 Observability, events and what the Console and CLI see

- **The same meters and events.** A Quartz fire runs through the same `JobOperator` and the same attached listeners, so it emits Spring Batch's `spring.batch.*` meters and the kit's `adhar.batch.run` (`trigger=embedded`), `adhar.batch.last.commit` and `adhar.batch.items.dead.lettered`, and publishes the same in-JVM `BatchRunEvent`s: `Started`, `Completed`, `Failed`, `Stopped`, `Skipped` (already complete, duplicate, misfire skipped) and `Recovered` (a recovery fire). Each event carries the run name.
- **New meters, both engines** (no run name or business date in tags):

  | Meter | Type | Tags |
  |---|---|---|
  | `adhar.batch.scheduler.next.fire` | gauge, epoch seconds | job, trigger |
  | `adhar.batch.scheduler.fires` | counter | job, trigger, outcome (`ran`, `skipped-complete`, `skipped-duplicate`, `misfire-skipped`, `recovered`, `failed-to-start`) |
  | `adhar.batch.scheduler.instances` | gauge | — (Quartz: replicas checked in to this cluster) |
  | `adhar.batch.scheduler.report.failures` | counter | — |
  | `adhar.batch.scheduler.cron.dst.differences` | counter | job (Quartz: zones in which a converted Spring cron fires elsewhere at a clock change, R12) |

- **Logs.** One INFO line per fire with the trigger key, the nominal slot, the run name and the outcome. The MDC gains `batch.run` and `batch.trigger`.
- **The schedule report** (engine `quartz`; how the Console and CLI see in-service schedules without reading a team's database, INV-6):
  - Object: `ConfigMap <scheduler-name>-batch-schedules` in the service's own namespace, labelled `adhar.io/batch-schedules: "true"`, `adhar.io/application: <app>` and `app.kubernetes.io/managed-by: adhar-kit`.
  - Key `schedules.json`, version 1. Every field is optional to a reader:

    ```json
    {"v":1,"engine":"quartz","scheduler":"importer","updated":"2026-11-14T09:00:05Z","truncated":false,
     "instances":[{"id":"importer-6c9f7d-x2k4p1731574800123","checkin":"2026-11-14T09:00:01Z"}],
     "jobs":[{"job":"importJob","name":"import-job",
       "triggers":[{"key":"adhar-batch-config.import-job.nightly","kind":"cron","expression":"0 30 1 ? * *",
                    "timeZone":"Asia/Singapore","calendar":"sg-business","misfire":"latest",
                    "state":"NORMAL","previous":"2026-11-13T17:30:00Z","next":"2026-11-16T17:30:00Z"}],
       "lastRun":{"run":"import-job-09932cb3","executionId":97,"status":"COMPLETED","outcome":"completed",
                  "trigger":"adhar-batch-config.import-job.nightly","start":"2026-11-13T17:30:00Z","end":"2026-11-13T17:41:12Z"}}]}
    ```

  - A trigger carries the fields of its kind (§5.20.6) under the property names: `expression` (`cron`); `every` and `start` (`interval`); `every`, `from`, `to` and `days` (`daily`). `every` is an ISO-8601 duration (`PT5M`), `start` an instant, `from` and `to` local times (`09:00`), and `days` day names (`MON` … `SUN`).
  - Built from the Quartz store (triggers, states, fire times, checked-in instances) and the JobRepository (each job's last execution), which live in one database. Every replica therefore writes the same document.
  - Written after a fire ends and after trigger changes, at most every `report.min-interval`. Capped at 256 KiB: `lastRun` goes first, then triggers beyond 50 per job, and `truncated` is set.
  - **Advisory.** A write that fails is logged at DEBUG and counted, and never affects scheduling, like the event bus (§12).
  - It is not in Git, so Argo CD neither tracks nor prunes it.
  - **RBAC.** The service's ServiceAccount needs `create` on `configmaps` (which RBAC cannot narrow by name) and `get`/`update`/`patch` on that one name. The template ships the Role and RoleBinding (TPL-Q.1). Without them, `report.enabled` stays on and every write counts a failure.
  - The `simple` engine writes no report.
- **Console** (CON-Q.1–CON-Q.3): Develop → Batch → Jobs shows in-service schedules beside the `BatchJob`s, grouped by application. It watches the report ConfigMaps by label, as the signed-in user. Rows show the job, its triggers (cron in words, time zone, calendar, misfire policy), the next fire, the last run with its status, and the live replicas. They are **read-only**: Run now, Stop, Restart and Hold act on Kubernetes objects, and an in-service run is not one. A row links to the service's logs filtered by `batch.run`, and to its Grafana dashboard.
- **CLI** (CLI-Q.1): `adhar batch schedules [-n NS | --env E [--project P] | -A] [-o table|json|yaml]` reads the same ConfigMaps.
- **Alerts.** No `PrometheusRule` is composed, because there is no `BatchJob`. The template adds two rules to the service's own `alerts.yaml`, which the in-cluster Prometheus evaluates from its PodMonitor scrape, with no Mimir ruler needed:
  - `BatchInServiceRunFailed`: `adhar_batch_scheduler_fires_total{outcome="failed-to-start"}` increased, or a FAILED `spring_batch_job` run in the window;
  - `BatchInServiceScheduleStalled`: `time() - adhar_batch_scheduler_next_fire_seconds > 600`.

  The exact series names are verified at the reader before the rules ship (§11.1).

#### 5.20.9 The template option

`springboot-web-service` gains **In-service batch jobs (Quartz)** (TPL-Q.1), parameter `inServiceBatch`, boolean, default `false`. It requires the PostgreSQL database option and switches it on.

When set, the template renders:
- `adhar-kit-batch` and `spring-boot-starter-quartz` in `pom.xml`;
- one sample `@AdharBatchJob` with a business-date parameter, and an `application.yaml` block: `adhar.batch.scheduler.enabled: true`, `engine: quartz`, one `cron` trigger, and one `daily` trigger on the `weekdays` calendar;
- the report Role and RoleBinding in `deploy/base/rbac.yaml`;
- the two alerts in `deploy/base/alerts.yaml`;
- `QuartzRestartIT`: two application contexts on one Testcontainers Postgres; kill one mid-run, and the other recovers the run and completes it exactly once.

The batch template (`springboot-batch-service`) keeps the platform path, and its docs point to this option for sub-minute and event-driven work (TPL-Q.2).

#### 5.20.10 Failure modes (in-service)

| # | Failure | What happens | Test |
|---|---|---|---|
| FQ1 | A replica dies mid-run | Another replica re-fires the slot as a recovery; the kit recovers and restarts it from the last commit | AQ.3 |
| FQ2 | Every replica down across slots | `misfire` decides: `latest` runs the newest missed slot once, `all` runs up to `max-catch-up`, `skip` waits | AQ.4 |
| FQ3 | Database unreachable | Quartz cannot acquire triggers, and nothing fires. On return, misfires are handled per policy. A run in progress fails like any JobRepository outage (F6). | KIT-Q.3 |
| FQ4 | Two services configured with one `scheduler-name` on one database | Each would acquire the other's triggers. Refused: at start, the kit reads `QRTZ_JOB_DETAILS` for this `SCHED_NAME` and fails when it finds a JobDetail whose job this application does not define. | KIT-Q.5 |
| FQ5 | Rolling update with changed triggers | Each start reconciles `adhar-batch-config`, so the newest start, which is the new version, wins | KIT-Q.5 |
| FQ6 | Clock skew between replicas | Quartz's cluster check-in tolerates it within its margin; larger skew makes a live replica look dead (a duplicate recovery). The owner check plus JobInstance identity keeps that to `skipped(duplicate)` or a fenced zombie (INV-4). | KIT-Q.3 |
| FQ7 | A calendar file is invalid | At start: the start fails. On refresh: the old calendar is kept, logged and counted. | KIT-Q.4 |

---

## 6. Self-service model

### 6.1 Application `type: batch`

| Change | Where |
|---|---|
| Enum `type: [service, web, worker, data, ai, function, batch]`; `dashboard.type` adds `batch-jvm` | `xrd/apps.xrd.yaml:66,86` |
| `$isBatch` = `type == batch` or label `adhar.io/workload: batch`, mirroring `$isFunction` (`:141`). The overlay holds `BatchJob` XRs. The dashboard selects `batch-jvm`. | `compositions/apps/argocd-multienv.yaml:134-148` |
| `$batches` set beside `$functions` (`:87-97`); batch verification branch (§6.6); resilience gate skipped for batch, as for functions (`:828-833`) | `compositions/project/local.yaml` |
| `TYPES += "batch-jvm"` with batch panels (§11.2); regenerate; `TestGeneratedDashboardsAreUpToDate` | `hack/dashboards/build-app-dashboard.py:70` |

An application may own several `BatchJob`s (`settlement`, `settlement-housekeeping`). A service application can also run batch: the same image with `ADHAR_BATCH_JOB` set is a runner (§5.5). The application then stays `type: service` and simply adds `BatchJob`s to its overlays.

### 6.2 `BatchJob` XRD (`xrd/batchjob.xrd.yaml`)

Namespaced Crossplane v2 XRD in `platform.adhar.io`, kind `BatchJob`, plural `batchjobs`, `defaultCompositionRef: batchjob-kubernetes`. Written in the style of `function.xrd.yaml`. The schema below is abridged to types and defaults; every field gets a description in the real file.

```yaml
apiVersion: apiextensions.crossplane.io/v2
kind: CompositeResourceDefinition
metadata: { name: batchjobs.platform.adhar.io }
spec:
  group: platform.adhar.io
  scope: Namespaced
  names: { kind: BatchJob, plural: batchjobs }
  defaultCompositionRef: { name: batchjob-kubernetes }
  versions:
    - name: v1alpha1
      served: true
      referenceable: true
      additionalPrinterColumns:
        - { name: Schedule,  type: string, jsonPath: .spec.parameters.schedule.cron }
        - { name: Scheduler, type: string, jsonPath: .status.scheduler }
        - { name: Last-Success, type: date, jsonPath: .status.lastSuccessfulTime }
        - { name: Held, type: string, jsonPath: .status.held.reason }
      schema:
        openAPIV3Schema:
          type: object
          properties:
            spec:
              type: object
              required: [parameters]
              properties:
                parameters:
                  type: object
                  required: [job, image, database]
                  x-kubernetes-validations:
                    - { rule: "self.mode != 'partitioned' || (has(self.workers) && self.workers >= 1)", message: "partitioned needs workers >= 1" }
                    - { rule: "self.mode != 'chunked' || (has(self.workers) && self.workers >= 1)", message: "chunked needs workers >= 1" }      # P4 (D11)
                    - { rule: "self.mode != 'chunked' || has(self.chunking)", message: "chunked needs chunking" }
                    - { rule: "!has(self.chunking) || self.mode == 'chunked'", message: "chunking only in mode chunked" }
                    - { rule: "self.mode != 'chunked' || !has(self.gridSize)", message: "a chunked run has no partitions" }
                    - { rule: "self.timeouts.terminationGracePeriodSeconds < self.timeouts.activeDeadlineSeconds", message: "grace must be shorter than the deadline" }
                  properties:
                    displayName: { type: string }
                    application: { type: string }                       # adhar.io/application; default: the XR name
                    job: { type: string, pattern: "^[A-Za-z][A-Za-z0-9_.-]*$" }   # Spring Batch job bean name
                    image: { type: string }                             # Kargo pins it (kustomizeconfig)
                    imagePullSecrets: { type: array, items: { type: string } }    # default [harbor-dockercfg]
                    mode: { type: string, enum: [single, partitioned, chunked], default: single }   # chunked: P4 (D11)
                    workers: { type: integer, minimum: 1, maximum: 64, default: 2 }
                    gridSize: { type: integer, minimum: 1, maximum: 1024 }        # default 4 × workers; refused with chunked
                    chunking:                                           # P4, mode chunked only (§5.11)
                      type: object
                      required: [requestQueue, replyQueue]
                      x-kubernetes-validations: [ { rule: "self.requestQueue != self.replyQueue" } ]
                      properties:
                        requestQueue: { type: string, pattern: DNS label }   # a Queue XR in this namespace
                        replyQueue: { type: string, pattern: DNS label }
                    lineage:                                            # P4, opt-in, any mode (D11)
                      type: object
                      properties:
                        enabled: { type: boolean, default: false }
                        url: { type: string }                           # default: the platform's OpenMetadata
                        endpoint: { type: string }                      # default /api/v1/openlineage/lineage without url
                        credentialsSecretRef: { type: object, required: [name], properties: { name: { type: string, pattern: "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" }, key: { type: string, default: token, pattern: "^[-._a-zA-Z0-9]+$" } } }
                    scheduler: { type: string, enum: [auto, volcano, kubernetes], default: auto }
                    schedule:
                      type: object
                      required: [cron]
                      properties:
                        cron: { type: string }                          # 5-field; omit `schedule` for on-demand only
                        timeZone: { type: string, default: UTC }        # IANA [S50]
                        startingDeadlineSeconds: { type: integer, minimum: 60, default: 3600 }   # misfire window
                        concurrencyPolicy: { type: string, enum: [Forbid, Allow], default: Forbid }  # Replace refused
                        suspend: { type: boolean, default: false }     # declared in Git; operators use the hold annotation
                        calendar: { type: string }                      # P3
                    parameters:                                         # mirrors @AdharBatchJob; drives forms and CLI checks
                      type: array
                      maxItems: 32
                      items:
                        type: object
                        required: [name]
                        properties:
                          name: { type: string, pattern: "^[A-Za-z][A-Za-z0-9_.]*$", maxLength: 64 }
                          type: { type: string, enum: [string, long, double, boolean, date, datetime], default: string }
                          identifying: { type: boolean, default: true }
                          required: { type: boolean, default: false }
                          default: { type: string }
                          pattern: { type: string }
                          allowed: { type: array, items: { type: string } }
                          source: { type: string, enum: [input, schedule], default: input }
                          sensitive: { type: boolean, default: false }
                          description: { type: string }
                    resources:
                      type: object
                      properties:
                        cpu: { type: string, default: "1" }
                        memory: { type: string, default: "1536Mi" }    # request = limit
                        cpuLimit: { type: string }                      # unset: the pod's CPU request; below a CPU request: refused
                        workerCpu: { type: string }
                        workerMemory: { type: string }
                        tmpSize: { type: string, default: "1Gi" }       # emptyDir /tmp sizeLimit
                    jvm:
                      type: object
                      properties:
                        threads: { type: integer, default: 50 }         # BPL_JVM_THREAD_COUNT
                        codeCache: { type: string, default: "64M" }
                        options: { type: string }
                    retry:
                      type: object
                      properties:
                        backoffLimit: { type: integer, minimum: 0, maximum: 10, default: 2 }
                        maxRetry: { type: integer, minimum: 0, maximum: 10, default: 3 }
                    timeouts:
                      type: object
                      default: {}
                      properties:
                        activeDeadlineSeconds: { type: integer, minimum: 300, default: 21600 }
                        terminationGracePeriodSeconds: { type: integer, minimum: 30, maximum: 900, default: 120 }
                    history:
                      type: object
                      properties:
                        successfulJobsHistoryLimit: { type: integer, default: 3 }
                        failedJobsHistoryLimit: { type: integer, default: 3 }
                        ttlSecondsAfterFinished: { type: integer, default: 604800 }
                    priority: { type: string, enum: [standard, critical], default: standard }
                    disruption: { type: string, enum: [avoid, allow], default: avoid }
                    scaleUp: { type: boolean, default: false }
                    database:
                      type: object
                      required: [secretRef]
                      properties:
                        secretRef: { type: string }                    # CNPG app Secret: jdbc-uri, username, password
                        schema: { type: string, default: batch }
                    env: { type: object, additionalProperties: { type: string } }
                    envFrom: { type: array, items: { type: object, x-kubernetes-preserve-unknown-fields: true } }
                    serviceAccountName: { type: string }               # default: composed <name>-batch
                    sla:
                      type: object
                      properties:
                        maxDuration: { type: string }                  # e.g. 3h; default = activeDeadlineSeconds
                        finishBy: { type: string, pattern: "^([01][0-9]|2[0-3]):[0-5][0-9]$" }   # P3
                        timeZone: { type: string }
                    alerts:
                      type: object
                      properties:
                        enabled: { type: boolean, default: true }
                        staleAfter: { type: string, default: "26h" }
                        severity: { type: string, enum: [auto, warning, critical], default: auto }
                    dependsOn:                                          # P3
                      type: array
                      items:
                        type: object
                        required: [batchJob]
                        properties:
                          batchJob: { type: string }
                          namespace: { type: string }
                          sameBusinessDate: { type: boolean, default: true }
                    retention:                                          # P3 housekeeping
                      type: object
                      properties:
                        days: { type: integer, default: 90 }
                        keepLast: { type: integer, default: 30 }
                    smoke:                                              # P3 verification run in test
                      type: object
                      properties:
                        parameters: { type: object, additionalProperties: { type: string } }
                    organisation: { type: string }                      # outside an environment namespace only;
                    team: { type: string }                              #   namespace labels win (as Function)
                    project: { type: string }
                    environment: { type: string, enum: [dev, test, prod] }
            status:
              type: object
              properties:
                scheduler: { type: string }                             # volcano | kubernetes
                queue: { type: string }
                runTemplate: { type: string }                           # ConfigMap name
                cronJob: { type: string }
                lastScheduleTime: { type: string, format: date-time }
                lastSuccessfulTime: { type: string, format: date-time }
                activeRuns: { type: array, items: { type: string } }
                held: { type: object, properties: { reason: { type: string }, since: { type: string } } }
                message: { type: string }
                conditions: { type: array, items: { type: object, x-kubernetes-preserve-unknown-fields: true } }
```

**Conditions:** `Synced`, `Ready` (Crossplane); `ScheduleReady`, `TemplateReady`, `PrerequisitesReady`, `Placement` (as in Function), `Held`; and, from Phase 2, `QueueFits` (the fit warning, D17, §6.4) and `SchedulerSwitch` (`False/WaitingForRuns` while a switch between the native and the Volcano kind waits for running runs to end).

### 6.3 Examples

**Scheduled, single pod (the template's prod overlay output):**

```yaml
apiVersion: platform.adhar.io/v1alpha1
kind: BatchJob
metadata:
  name: importer
  namespace: prod                       # an environment namespace (ADR-0026); labels supply the hierarchy
spec:
  parameters:
    job: importJob
    image: harbor-core.adhar-system.svc.cluster.local/library/importer@sha256:…   # pinned by Kargo
    schedule: { cron: "30 1 * * *", timeZone: Asia/Singapore }
    parameters:
      - { name: businessDate, type: date, source: schedule }
      - { name: source, type: string, default: inbound/records.csv, pattern: "^[a-zA-Z0-9/._-]+$" }
      - { name: dryRun, type: boolean, identifying: false, default: "false" }
    resources: { cpu: "1", memory: 1536Mi }
    priority: critical
    database: { secretRef: importer-db-app }
    envFrom: [ { secretRef: { name: importer-inbound-bucket } } ]
    sla: { maxDuration: 3h }
```

**Partitioned, on demand:**

```yaml
spec:
  parameters:
    job: reconcileJob
    image: harbor-core.adhar-system.svc.cluster.local/library/reconciler@sha256:…
    mode: partitioned
    workers: 4
    gridSize: 32
    resources: { cpu: "500m", memory: 1Gi, workerCpu: "1", workerMemory: 1536Mi }
    parameters:
      - { name: businessDate, type: date, required: true }
    database: { secretRef: reconciler-db-app }
```

### 6.4 Composition `batchjob-kubernetes` (`compositions/batchjob/kubernetes.yaml` + `README.md`)

Built like `function-local-knative`: Pipeline mode, `function-go-templating` then `function-auto-ready`.

**Placement.** Hierarchy from the namespace's `adhar.io/*` labels; parameters apply only outside an environment namespace.

**Extra resources read:**

| Resource | Purpose |
|---|---|
| The namespace | Hierarchy labels |
| `ConfigMap adhar-batch-scheduler` (`adhar-system`) | Scheduler descriptor |
| PriorityClasses `adhar-batch*` | Prerequisite check (the Volcano pair on the Volcano path) |
| The namespace's `ResourceQuota` | Gang-fit check |
| The leaf `Queue <org>-<team>-<tier>` (P2, only after discovery shows the Queue CRD) | Fit warning (D17) |
| Calendar ConfigMaps (P3) | Business-day evaluation |
| The two `Queue` XRs `chunking` names (P4, mode chunked) | Prerequisite: each exists and publishes `<queue>-queue`, else `PrerequisitesReady=False/ChunkQueueUnavailable` |
| Service `adhar-system/openmetadata` (P4, `lineage.enabled` without `url`) | Absent is a warning in `status.message` |

**Composed objects** (all in the XR's namespace; composed directly, no provider-kubernetes):

| Object | Name | Ready rule |
|---|---|---|
| ServiceAccount, Role (`get` on `jobs` in `batch` and `batch.volcano.sh`, and on `pods`), RoleBinding | `<name>-batch` | Ready annotation once observed (statusless kinds) |
| ConfigMap — the **run template** (`template.yaml`: the full Job or Volcano Job, unnamed; `parameters.json`; `naming: v1`) | `<name>-run` | once observed |
| CronJob (`schedule` set; native; single mode, or partitioned → Indexed Job template) | `<name>` | once observed |
| Volcano CronJob (P2; partitioned with Volcano) | `<name>` | once observed |
| PrometheusRule (§11.3) | `<name>-batch` | annotation |
| ConfigMap (P3) | `<name>-calendar` | annotation |

Statusless kinds publish no `Ready` condition, and `function-auto-ready` would otherwise hold the XR unready forever. Each one therefore carries `gotemplating.fn.crossplane.io/ready: "True"` once its UID has been observed.

**Scheduler choice:**

| `scheduler` | Behaviour |
|---|---|
| `kubernetes` | Native objects |
| `volcano` | Requires the descriptor; `PrerequisitesReady=False` without it |
| `auto` | Volcano when the descriptor exists, otherwise native |

- **On the Volcano path** the composition also: names the leaf `<org>-<team>-<tier>` from the namespace labels (`adhar.io/tier`, D22) and writes it to `status.queue`; names the Volcano PriorityClasses `adhar-batch-volcano` / `adhar-batch-volcano-critical` (D15); and puts the run labels the autoscaler reads (`adhar.io/workload`, `adhar.io/environment`, `adhar.io/batch-job`, and `adhar.io/scale-up: "true"` only with `scaleUp`) on the vcjob's own labels, because Volcano copies the vcjob's labels, not the task templates', onto the PodGroup.
- **When `auto` means Volcano.** The descriptor exists, Volcano's CRDs are served, **and** the namespace's leaf `<org>-<team>-<tier>` exists, is this team's and is open. Otherwise `auto` renders the native path, so removing Volcano, or a team whose leaf was refused, leaves every job running (A2.10). `volcano` insists instead, and reports `PrerequisitesReady=False` without all of that.
- **Fit warning** (D17). The composition reads the leaf Queue and, through it, the leaf's `capability` and the prod leaf's `deserved` share. It sets the condition **`QueueFits=False`** on the `BatchJob`, a warning (the reasons are checked in this order):
  - reason `LeafQueueUnavailable` when the leaf is missing, not this team's or not open (for example `Team` `BatchQueuesReady=False/QueueRejected`): under `auto` the job runs on the native path until it is fixed, under `volcano` it waits;
  - reason `ExceedsCapability` when a run (single or gang, on any tier) asks for more than its leaf's `capability` in ANY dimension: Volcano's capacity plugin never admits it, so its PodGroup would stay `Pending` for good and `BatchGangQueueRejected` would be the first anyone heard of it. The job keeps running on Volcano and `PrerequisitesReady` stays True;
  - reason `ExceedsDeserved` when a run asks for more than its leaf's `deserved` in every dimension it declares: it starts only while the batch tree has idle room, and can never reclaim from dev and test.

  The message names the leaf, the numbers and the remedy (shrink the run, raise the batch ceiling's prod share in `globalSettings.batch`, or use `scheduler: kubernetes`). The job stays Ready; it is never denied silently. `QueueFits=True` carries `Fits`, or `NativeScheduler` on the native path.
- In single mode, Volcano only changes the pod template: `schedulerName: volcano` plus the queue annotation [S19]. The CronJob stays native.
- In partitioned mode, Volcano switches the composed kind (CronJob → Volcano CronJob). The resource names differ (`schedule-native` / `schedule-volcano`), so a switch deletes one and creates the other. **Enabling Volcano on a cluster with partitioned jobs therefore follows hold → switch → release.** The package README documents it, and the CLI warns. As built in stage 2, the composition also does the waiting itself, because deleting a CronJob cascades to its runs: while the old kind's CronJob has a run in flight, it keeps that CronJob, suspended, reports `SchedulerSwitch=False/WaitingForRuns`, and composes the new one once nothing is running. Hold → switch → release remains the way to choose the moment.

**Validation (`fail` with a readable message, as Function does):**
- The name is a DNS-1035 label of at most 40 characters. CronJob names are at most 52 characters [S50], and run names add a suffix.
- `priority: critical` outside a `prod` namespace.
- A partitioned run whose shape exceeds ANY key the namespace's `ResourceQuota` sets: `requests.cpu`, `cpu`, `limits.cpu`, `requests.memory`, `memory`, `limits.memory` or `pods`. The gang asks for 1 manager + N workers (`limits.cpu` is the CPU request, or pods × `cpuLimit` when set); the Indexed fallback for (N+1) × the larger of the two pods. Every key that is over is named. (It was `limits.memory` only until stage 2: a gang over `requests.cpu` is admitted by its leaf, creates its pods, is forbidden the last one, and holds the rest of the quota without ever reaching `minAvailable`.) The check is skipped on the pass that has asked for the leaf queue but not yet received it, because `crossplane render` stops at the first fatal result.
- A `resources.cpuLimit` below a CPU request (`cpu` or `workerCpu`). Every run pod carries `limits.cpu` — `cpuLimit`, or the role's own CPU request — because the environment LimitRange defaults a missing CPU limit to 500m and then rejects a pod requesting 1 CPU (found by a server dry-run in namespace `prod`, 2026-11-14).
- An XR in `adhar-system` or in a namespace without `adhar.io/environment`.
- `schedule.concurrencyPolicy: Replace`, which would SIGTERM a running run.
- A cron that fires more often than every 10 minutes is accepted, with `Placement` reporting the JVM-per-run cost (§14).

**Status.**
- `lastScheduleTime`, `lastSuccessfulTime` and `activeRuns` are copied from the observed CronJob's status.
- `Held=True` and `status.held` come from the hold annotation.
- `scheduler` and `queue` are resolved values.

**Pod template (native, single):**

```yaml
template:
  metadata:
    labels:  { adhar.io/batch-job: importer, adhar.io/workload: batch, adhar.io/batch-role: single,
               adhar.io/organisation: …, adhar.io/team: …, adhar.io/project: …, adhar.io/application: importer,
               adhar.io/environment: prod }
    annotations:
      cluster-autoscaler.kubernetes.io/safe-to-evict: "false"   # disruption: avoid
      adhar.io/batch-actor: ""                                   # overwritten by Kyverno at admission
  spec:
    restartPolicy: Never
    priorityClassName: adhar-batch-critical
    serviceAccountName: importer-batch
    terminationGracePeriodSeconds: 120
    enableServiceLinks: false
    imagePullSecrets: [ { name: harbor-dockercfg } ]
    securityContext: { runAsNonRoot: true, seccompProfile: { type: RuntimeDefault } }
    containers:
      - name: batch
        image: harbor-core.adhar-system.svc.cluster.local/library/importer@sha256:…
        env:
          - { name: ADHAR_BATCH_JOB, value: importJob }
          - { name: ADHAR_BATCH_NAME, value: importer }
          - { name: ADHAR_BATCH_ROLE, value: single }
          - { name: ADHAR_BATCH_TRIGGER, value: schedule }
          - { name: ADHAR_BATCH_PARAMS, value: "{}" }
          - { name: ADHAR_BATCH_TIME_ZONE, value: Asia/Singapore }
          - { name: ADHAR_BATCH_K8S_JOB, valueFrom: { fieldRef: { fieldPath: "metadata.labels['batch.kubernetes.io/job-name']" } } }
          - { name: ADHAR_BATCH_ACTOR,   valueFrom: { fieldRef: { fieldPath: "metadata.annotations['adhar.io/batch-actor']" } } }
          - { name: POD_NAME,  valueFrom: { fieldRef: { fieldPath: metadata.name } } }
          - { name: POD_UID,   valueFrom: { fieldRef: { fieldPath: metadata.uid } } }
          - { name: NODE_NAME, valueFrom: { fieldRef: { fieldPath: spec.nodeName } } }
          - { name: ADHAR_ENVIRONMENT, value: prod }
          - { name: SPRING_DATASOURCE_URL,      valueFrom: { secretKeyRef: { name: importer-db-app, key: jdbc-uri } } }
          - { name: SPRING_DATASOURCE_USERNAME, valueFrom: { secretKeyRef: { name: importer-db-app, key: username } } }
          - { name: SPRING_DATASOURCE_PASSWORD, valueFrom: { secretKeyRef: { name: importer-db-app, key: password } } }
          - { name: OTEL_SERVICE_NAME, value: importer }
          - { name: OTEL_EXPORTER_OTLP_ENDPOINT, value: "http://alloy.adhar-system.svc.cluster.local:4318" }
          - { name: OTEL_EXPORTER_OTLP_PROTOCOL, value: http/protobuf }
          - { name: OTEL_METRICS_EXPORTER, value: otlp }
          - { name: BPL_JVM_THREAD_COUNT, value: "50" }
          - { name: JAVA_TOOL_OPTIONS, value: "-XX:ReservedCodeCacheSize=64M" }
        envFrom: [ { secretRef: { name: importer-inbound-bucket } } ]
        resources: { requests: { cpu: "1", memory: 1536Mi }, limits: { memory: 1536Mi } }
        securityContext: { allowPrivilegeEscalation: false, capabilities: { drop: [ALL] } }
        volumeMounts: [ { name: tmp, mountPath: /tmp } ]
    volumes: [ { name: tmp, emptyDir: { sizeLimit: 1Gi } } ]
```

The Job spec around it is `backoffLimit`, `activeDeadlineSeconds`, `ttlSecondsAfterFinished`, `podReplacementPolicy: Failed` and the `podFailurePolicy` of §5.7.

The JVM settings follow the Function composition's fix for the 512Mi LimitRange (`BPL_JVM_THREAD_COUNT=50` and a 64M code cache), because the Paketo calculator needs ≈567M of fixed regions at its default thread count. The composition never relies on the LimitRange default.

### 6.5 The run-template contract (`ConfigMap <name>-run`)

| Key | Content |
|---|---|
| `template.yaml` | The run object exactly as the CronJob would create it: `metadata.name` absent, `adhar.io/batch-trigger: manual`, `ADHAR_BATCH_PARAMS: "{}"` |
| `parameters.json` | The declared parameters (form and CLI validation) |
| `kind` | `Job` \| `IndexedJob` \| `VolcanoJob` |
| `naming` | `v1` (§8.3) |

**Clients may change only** the name, the `adhar.io/batch-trigger` label and the `ADHAR_BATCH_PARAMS`, `ADHAR_BATCH_TRIGGER`, `ADHAR_BATCH_RESTART_OF`, `ADHAR_BATCH_COMMAND` and `ADHAR_BATCH_EXECUTION_ID` environment variables. Kyverno enforces this (§10.3). Everything else is the template's, including what Phase 4 adds: a chunked run's `ADHAR_BATCH_DISTRIBUTION`, `ADHAR_BATCH_CHUNKING_*` and its two prefixed Queue `envFrom` entries, and the `OPENLINEAGE_*` variables of `lineage` (A4.16).

### 6.6 Promotion dev → test → prod (Kargo)

- **Overlays.** `deploy/envs/<env>/kustomization.yaml` sets the namespace and the Kargo-owned `images:` block, and patches the `BatchJob`.
  - dev: `schedule.suspend: true` (on demand).
  - test: the real cron.
  - prod: the real cron plus `priority: critical`.
- **Image pinning.** `deploy/base/kustomizeconfig.yaml` declares `group: platform.adhar.io, kind: BatchJob, path: spec/parameters/image`, exactly as the Function template does. Without it, kustomize leaves `:latest` in place. Kargo renders the overlay to `stage/<env>` and Argo CD syncs it.
- **Verification** (Project composition, batch branch). Checks pass on silence and fail on evidence: no run in the window is not a failure, as for scale-to-zero functions.

  | Metric | Query (shape) | Fails when |
  |---|---|---|
  | `<app>-batchjob-healthy` | `argocd_app_info{name="<project>-<app>-<env>",health_status="Degraded"}`, plus not-Healthy over the settle window | the `BatchJob` composition is broken |
  | `<app>-runs-not-failing` | `count(kube_job_failed{namespace=NS,condition="true"} == 1 and on(namespace,job_name) kube_job_labels{label_adhar_io_application="<app>"} and on(namespace,job_name) (time() - kube_job_created) < WINDOW) or vector(0)` | a run of this app **started during verification** failed |
  | `<app>-no-oom` | `kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}` joined to `kube_pod_labels{label_adhar_io_application="<app>"}` within the window | a run pod was OOM-killed |
  | `<app>-smoke-run` (P3, test only) | A Job metric that runs `<name>-smoke-<sha7>` from the run template with `smoke.parameters` | the smoke run fails |

  These need kube-state-metrics to export the labels (PLAT-1.7); labels are not exported by default [S57]. The metric names are stable or experimental as noted in [S54][S56].
- **Resilience gate.** Skipped for batch (it needs a Rollout or Deployment). The batch resilience check is the chaos restart test (P3).
- **Why a failed night does not block promotion.** Argo CD derives an application's health from its **immediate** resources and does not inherit child health [S86]. The CronJob is composed, not in the application source, so its built-in "Degraded when the last job failed" check [S86] never reaches the Application or Kargo's stage health [S88]. Run failures surface through alerts and the Console (§11) and gate only promotions in which they happen.

### 6.7 Argo CD health checks

Added to `hack/argocd/values.yaml` **and** `values-ha.yaml`, then regenerated into `platform/controllers/adharplatform/resources/argocd/install*.yaml`. `TestArgoCDReconciliationMatchesItsGeneratorValues` holds them together. `TestArgoCDCanAssessEveryCustomKindTheStackSyncs` (`argocd_health_test.go:33`) gains these kinds:

| Kind | Healthy | Progressing | Degraded |
|---|---|---|---|
| `platform.adhar.io_BatchJob` (P1) | `Ready=True` (`Held` still Healthy, message "held by …") | waiting for `Ready` | `Synced=False/ReconcileError`; `PrerequisitesReady=False` |
| `batch.volcano.sh_Job` (P2) | `Completed` | `Pending`, `Running`, `Restarting`, `Completing` | `Failed`, `Terminated`, `Aborted` |
| `batch.volcano.sh_CronJob` (P2) | exists (run failures are alerts, not health) | — | — |
| `scheduling.volcano.sh_Queue` (P2) | `Open` | `Unknown` | `Closed` / `Closing` |
| `scheduling.volcano.sh_PodGroup` (P2) | `Running`, `Completed` | `Pending`, `Inqueue` | — |

`resource.exclusions` (P2) adds `scheduling.volcano.sh/PodGroup` and `bus.volcano.sh/Command`. Volcano creates these per run; they are never in Git, and excluding them keeps Argo CD's cluster cache from watching them. Run Jobs need no exclusion: they carry no tracking annotation, because Crossplane, not Argo CD, writes the CronJob, and Volcano copies labels from the job template only [S17].

---

## 7. Console — the Batch area

### 7.1 Placement

**Develop → Batch** (`develop.batch`, after `develop.functions` in `packages/shell-ui/src/nav-tree.tsx:274`; `modules/develop/src/home.tsx` and `data/nav.ts`), with `roles: BUILDER_ROLES`.

**Queues** (P2) is a tab of Develop → Batch, built in the Develop module (`modules/develop/src/views/batch-queues.tsx`, `data/batch-queues*.ts`), *(decision D23, 2026-11-14)*. The tab exists only while discovery shows Volcano's `queues` and `podgroups`; a deep link to it without Volcano lands on Jobs. Gang status (`components/batch/gang.tsx`) renders in the run drawer and requests nothing without a PodGroup. *(This design first placed Queues in the Platform module as a federated view rendered under Develop, the way Builds is. Built in Develop, it needs no vite expose and no host-route wiring, and the only people who read a team's queues are the team's builders.)*

**In-service schedules** (Q, §5.20.8) are a read-only group on the Jobs page, from the schedule report ConfigMaps.

Name everything `batch-*` / `Batch*`, and keep clear of the existing `prom-batch.ts`/`can-batcher.ts`, which are request batching.

### 7.2 Pages

| Page | Content | Phase |
|---|---|---|
| **Jobs** | One row per `BatchJob` the user can list, grouped by application then environment: schedule (human-readable, with TZ), next run (`kube_cronjob_next_schedule_time` [S55]), last run (status, duration, time), last success, SLA state, held badge, queue (P2). Filters: project, environment, status. | 1 |
| **Job drawer** | Definition (from the XR and the run template); parameter schema; recent runs as duration bars against `maxDuration`; firing alerts; delivery (Kargo stage/freight, as Functions); links to the Grafana `batch-jvm` dashboard, Loki and Tempo. Actions: **Run now**, **Hold / Release**. | 1 |
| **Runs** | Jobs and Volcano Jobs labelled `adhar.io/batch-job`: trigger, actor, business date, status, attempts, duration, exit code (from the summary). | 1 |
| **Run detail** | Phase and conditions; pods (manager and workers, with their index); the **termination summary** (execution id, step counts, exit description); live logs (`pods/log?follow`); Kubernetes events; metrics. Actions: **Stop**, **Resume**, **Restart**. | 1 |
| **Queues** (tab of Develop → Batch) | The `adhar-batch` hierarchy: per leaf `capability`, `deserved`, allocated and in-queue, read from the Queue objects' `status` as the user (watch where the user may watch, otherwise a 30 s poll; a 403 falls back to `get` by name); saturated, over-share and closed leaves flagged; pending PodGroups with gang progress, overdue after 30 min; a team lens. The `volcano_queue_*` series [S22] replace the status reads only once the canary has confirmed their v1.16 names (§11.1). | 2 |
| **In-service schedules** (group on Jobs) | Per service: jobs, triggers, next fire, last run, live replicas, from the schedule reports (§5.20.8). Read-only. | Q |
| **History** | Runs beyond Job TTL, from `adhar.batch` events (90-day retention), served by the BFF `/api/batch/history`, which reads the bridge with the Console's identity and filters by namespaces the user may list. | 3 |
| **Tonight** | Forecast: every schedule in the next 24 h, with expected end = start + p90 duration and `finishBy` SLAs. Plus dependency chains, the DLQ (counts per job, replay action) and calendars. | 3 |

### 7.3 Data

- **Read as the signed-in user** through the Kubernetes gateway (`apps/console/app/server/k8s/gateway.ts`), live by `useWatchSignal(watchOf(GVR, …))`, as in `modules/develop/src/data/functions.ts:42-58`.
- **`data/batch-model.ts`** (pure, unit-tested):
  - GVRs `batchjobs.platform.adhar.io`, `jobs.batch`, `cronjobs.batch`, `jobs.batch.volcano.sh`, `cronjobs.batch.volcano.sh`, `podgroups.scheduling.volcano.sh`, `queues.scheduling.volcano.sh`, `commands.bus.volcano.sh`, pods, events, configmaps;
  - `runPhaseOf()`, `summaryOf(pod)` (parses the v1 summary and tolerates truncation), `runName(batchJob, params)` (§8.3), `paramFormOf(parameters.json)`, `slaStateOf()`.
  - Every field is optional: a page that throws on a missing status shows nothing.
- **PromQL** goes through `/api/prom/batch`.

### 7.4 Actions

| Action | Kubernetes call (as the user) | Gate (`useCan` / `<Can>`) |
|---|---|---|
| Run now | Read `<name>-run`, validate the form, `POST` the run named `runName()` | `create jobs` (or `jobs.batch.volcano.sh`) in the namespace |
| Stop | `PATCH spec.suspend=true` (native) / create Command `AbortJob` [S30] | `patch jobs` / `create commands.bus.volcano.sh` |
| Resume | `PATCH spec.suspend=false` / Command `ResumeJob` [S13] | same |
| Restart | `POST` `<name>-<hash8>-r<n>` with `ADHAR_BATCH_TRIGGER=restart`, `ADHAR_BATCH_RESTART_OF=<run>` | `create jobs` |
| Hold / Release | `PATCH` annotation `adhar.io/batch-hold` on the `BatchJob` | `patch batchjobs` |
| Change schedule or definition | Pull request against `deploy/envs/<env>` (Argo CD self-heal would revert a live edit) | existing PR flow |
| Delete | Through the owning application (`/api/apps/delete`) | `applicationsDelete` |

No BFF endpoint is needed in Phases 1–2. Blocked actions are hidden, not disabled (`packages/shell-ui/src/can.tsx`). No new `console.adhar.io` permission is needed: every action maps to a Kubernetes verb on a namespaced object.

### 7.5 Template-family plumbing (P1)

| File | Change |
|---|---|
| `apps/console/app/server/templates.ts:72-95` | Add `isBatchTemplate(name, tags, labels)`: label `adhar.io/workload: batch`, name `springboot-batch-*`, or tag `batch`. **It must run before** the `data` regex (`data\|ml\|pipeline\|etl\|…`), which would otherwise claim a template tagged `etl`. |
| `control-plane.ts:115,144-153` | `Workload = 'function' \| 'batch'`; `DASHBOARD_TYPES` += `batch-jvm`; `applicationTypeOf` returns `batch` |

The Console must also start honouring `adhar.io/workload`, which the CLI already does.

---

## 8. CLI — `adhar batch`

### 8.1 Commands

| Command | Behaviour | Phase |
|---|---|---|
| `adhar batch list [-n NS \| --env E [--project P] \| -A] [-o table\|json\|yaml]` | `BatchJob`s with schedule, next run, last run, last success, held | 1 |
| `adhar batch describe <job>` | Definition, parameters, schedule, scheduler/queue, conditions, last 10 runs | 1 |
| `adhar batch runs <job> [--status failed] [--limit 20]` | Runs (Jobs/Volcano Jobs by label) with trigger, actor, business date, exit code from the summary | 1 |
| `adhar batch run <job> [-p k=v …] [--wait] [--follow]` | Validate against `parameters.json`; create `<job>-<hash8>`; on `AlreadyExists`, show that run | 1 |
| `adhar batch logs <run> [--role manager\|worker] [--index N] [-f]` | Pod logs of the run | 1 |
| `adhar batch stop <run>` / `resume <run>` | Suspend/unsuspend, or Volcano `AbortJob`/`ResumeJob` | 1 |
| `adhar batch restart <run>` | Same identifying parameters, `-r<n>` | 1 |
| `adhar batch hold <job> --reason "…"` / `release <job>` | Annotation on the `BatchJob` | 1 |
| `adhar batch queues [--team <org>-<team>]` | The root queue and its leaves with usage; `--team` reads the team's three leaves by name. Discovery-guarded: without Volcano it says the native path is in use and reads nothing. | 2 |
| `adhar batch schedules [-n NS \| --env E [--project P] \| -A]` | In-service schedules from the services' schedule reports (§5.20.8) | Q |
| `adhar batch backfill <job> --from D --to D [--parallel N] [--wait]` | One run per business date. Runs are created suspended and released N at a time while the CLI waits. With Volcano they are all created and the queue throttles. | 3 |
| `adhar batch abandon \| recover <run> --execution ID` | An ops Job from the run template with `ADHAR_BATCH_COMMAND` | 3 |
| `adhar batch dlq <job> [--replay]` | DLQ counts (from the summary and events); replay through an ops Job | 3 |
| `adhar batch history <job> [--since 30d]` | From `adhar.batch` through the bridge, as `adhar events` does | 3 |

### 8.2 Implementation

- **Layout:** `cmd/batch/{batch.go,list.go,describe.go,runs.go,run.go,logs.go,suspend.go,restart.go,hold.go,naming.go,naming_test.go,…}`, registered in `cmd/main.go` with `GroupID = GroupDevelop` (beside `function`, `:124`).
- **Clients:** `helpers.DynamicClient()` plus a typed clientset for logs. The shared table, icons and gutter come from `cmd/helpers`. `--env/--project` resolve the namespace from `Project.status.environments`.
- **Template plumbing:** `cmd/apps/deploy.go` gains `isBatchTemplate` and `type: batch`, plus `batch-jvm` in the dashboard switch (`:325-347`), alongside `isFunctionTemplate` (`:369`). Covered by `paved_road_test.go`.

### 8.3 Run naming (shared by the CLI, Console and kit P3 launcher; version `v1`)

```
canonical = JSON object of the IDENTIFYING parameters only, keys sorted by code point,
            every value as a string, no whitespace, UTF-8
hash8     = first 8 lowercase hex characters of SHA-256(canonical)
manual / backfill / dependency / workflow run   <batchjob>-<hash8>   (≤ 40 + 9 = 49 characters)
restart                              <batchjob>-<hash8>-r<n>     (n = 1..99)
smoke (P3)                           <batchjob>-smoke-<sha7>
ops (P3)                             <batchjob>-ops-<verb>-<executionId>, trimmed to 63
scheduled                            named by the CronJob controller
```

Test vectors live in `cmd/batch/naming_test.go`, `batch-model_test.ts` and the kit's `RunIdentityTest`. All three must agree byte for byte.

**Canonical encoding (normative; decision D1, §15.1).**
- The object is exactly what ECMAScript `JSON.stringify` writes for the identifying parameters, with keys sorted by Unicode code point.
- The parameters are taken **after** the declared defaults are applied. An optional parameter with no default and no value is absent, not `""`.
- Escapes are minimal:
  - `"` → `\"` and `\` → `\\`;
  - U+0008, U+000C, U+000A, U+000D and U+0009 → `\b`, `\f`, `\n`, `\r`, `\t`;
  - every other U+0000–U+001F → `\u00xx`, in lowercase hex.
- Nothing else is escaped. `/`, `<`, `>`, `&`, U+007F, U+2028, U+2029 and all non-ASCII characters are written as raw UTF-8.
- A value containing a lone surrogate is an invalid parameter and is never hashed.
- Go's `encoding/json` escapes U+2028/U+2029 even with `SetEscapeHTML(false)`, and Jackson's default escaping differs too. The Go and Java implementations therefore hand-roll the encoder.

| Vector | Identifying parameters | `hash8` |
|---|---|---|
| `v1-empty` | `{}` | `44136fa3` |
| `v1-business-date` | `businessDate=2026-11-03` | `09932cb3` |
| `v1-key-order` | `source=inbound/records.csv`, `businessDate=2026-11-03`, `region=sg` | `97cfb853` |
| `v1-codepoint-order` | `alpha=1`, `a_b=2`, `a.b=3`, `Zeta=4`, `A=5` (canonical order `A`, `Zeta`, `a.b`, `a_b`, `alpha`) | `ebe73916` |
| `v1-escapes` | `note` = `q"b\s/<>&` + LF + TAB + U+0001 + U+007F + U+2028 | `1d17cd61` |
| `v1-unicode` | `city=café`, `name=日本`, `tag=🚀` | `044f08a7` |
| `v1-empty-value` | `businessDate=2026-11-03`, `suffix=""` | `71c1df51` |

So `importer` with `businessDate=2026-11-03` is the run `importer-09932cb3`, and its first restart is `importer-09932cb3-r1`. The vectors were cross-checked in Python, ECMAScript, Go and Java. Each repository vendors the same vector file, carrying the canonical text and its UTF-8 bytes per vector.

---

## 9. Templates (`adhar-templates`)

### 9.1 `springboot-batch-job` (Phase 1)

**`template.yaml`:**
- Labels: `adhar.io/workload: batch`, `adhar.io/dashboard-type: batch-jvm`.
- Tags: `batch`, `java`, `springboot`, `spring-batch`, `adhar-kit`. No `etl` tag (§7.5).
- `spec.type: batch`. Steps as in `springboot-web-service`: `fetch:template` with an explicit `values` map using `or` defaults, `publish:gitea`, `adhar:create-argocd-app`, `catalog:register`.
- Registered in `catalog-info.yaml` `targets`.

| Page | Parameter | Type / default |
|---|---|---|
| Batch job | `name` | `^[a-z]([-a-z0-9]*[a-z0-9])?$`, max **40** |
| | `description`, `owner` | string, OwnerPicker |
| Job | `input` | enum `database`, `bucket`; default `database` (`bucket` adds `deploy/base/bucket.yaml` and the S3 reader) |
| | `schedule` | string, default `0 2 * * *`; empty means on demand |
| | `timeZone` | string, default `UTC` |
| | `parallelism` | enum `none`, `threads`, `partitions`; default `none` |
| | `chunkSize` | integer, default 500 |
| | `withDeadLetter` | boolean, default true |
| Resources | `cpu` / `memory` | `"1"` / `"1536Mi"` |
| | `maxDurationMinutes` | integer, default 180 |
| Operations | `lifecycle`, `tier`, `runbook`, `onCall` | as the web template |

Neither wizard shows `dependencies`/`oneOf` fields, so every follow-up value has an `or` default in `values`. Options use `{% if %}` blocks; there are no loops.

**Skeleton:**

```
skeleton/
  pom.xml                     parent com.adhar.kit:adhar-kit-parent:0.3.x; adhar-kit-batch, postgresql,
                              [spring-cloud-aws-starter-s3 when bucket]; test: adhar-kit-test-commons, spring-batch-test,
                              testcontainers-postgresql [+ localstack]; CVE floors and JaCoCo exclusion as the web template
  project.toml  settings.xml  BP_JVM_VERSION=25; Nexus maven-public mirror (unchanged)
  catalog-info.yaml           Component, spec.type: batch, adhar.io/* annotations, argocd/app-name
  README.md  mkdocs.yml  docs/{index,architecture,operations}.md   runbook: run, stop/resume, restart, hold,
                              OOM, DLQ, recover, backfill (P3)
  compose.yaml                local Postgres (+ an S3 emulator when bucket)
  src/main/java/io/adhar/batch/
    Application.java          AdharBatchApplication.run(Application.class, args)
    job/ImportJobConfiguration.java   @AdharBatchJob + Job + Step (AdharSteps, FaultTolerance, DLQ)
    job/{InputRecord,Record,RecordProcessor}.java   Bean Validation on InputRecord
    {% if input == 'bucket' %}job/InboundReaderConfiguration.java (S3ItemReaderBuilder){% endif %}
  src/main/resources/
    application.yaml          spring.datasource.* from env; adhar.batch.chunk.size; Flyway for the business schema
    db/migration/V1__records.sql      business table with a UNIQUE key (upsert target)
    sample/records.csv        fixture; must contain no `{%` or `${{`
  src/test/java/io/adhar/batch/
    RecordProcessorTest.java  unit
    ImportJobIT.java          @AdharBatchTest end to end: seed → run → assert rows and DLQ entries
    RestartIT.java            RestartScenario: fail at item N, restart, assert exactly-once
    RunnerExitCodeIT.java     runs the runner as the pod would (env vars): exit 0 / 2 / 5
    BatchJobContractTest.java @AdharBatchJob params == deploy/base/batchjob.yaml; memory floor; grace > shutdown timeout
  deploy/base/{kustomization.yaml, kustomizeconfig.yaml, batchjob.yaml, database.yaml, bucket.yaml?}
  deploy/envs/{dev,test,prod}/kustomization.yaml   namespace, Kargo-owned images:, schedule/priority patches
```

**CI expectations** (`application/adhar-supply-chain/manifests/70-app-ci.yaml`, unchanged):
- Buildpacks image (Java 25).
- `mvn -B -q verify` runs unit tests and the failsafe ITs on kubedock (public `postgres:18.4`), with the JaCoCo gate at **≥ 80%** (`Application` excluded).
- gitleaks, trivy (source and image), SBOM, cosign signing.
- `deploy/envs` exists, so app-ci pins nothing and Kargo promotes.
- A green first pipeline is part of acceptance (A1.10).

### 9.2 `springboot-batch-partitioned` (Phase 2)

- Same anatomy. `BatchJob` has `mode: partitioned`, `workers` (default 2, D25) and `gridSize`.
- One `@Configuration` with manager and worker beans conditional on `ADHAR_BATCH_ROLE` (§5.10).
- `SqlKeyRangePartitioner` over the business table.
- **`PartitionedJobIT`** runs one manager and two worker contexts against one Testcontainers Postgres. It kills a worker mid-partition, restarts, and asserts that only unfinished partitions re-ran and the row count is exact.

### 9.3 Rules

- **Render every option combination with both renderers before pushing**: the Console's `template-render.ts` and the CLI's `renderScaffold` (`cmd/apps/scaffold.go`). Write the output to a scratch directory, never into a product repository. Run `mvn verify` on each rendered tree.
- **Templates reach clusters only through the GitHub → Gitea pull mirror.**
- **Kit pins are exact.**

---

## 10. Security and multi-tenancy

### 10.1 Tenancy mapping

- **Runs** execute in the application's environment namespace `<project>-<env>` (ADR-0026), under its ResourceQuota and LimitRange, and inside the team's `adhar-tenant-quotas` allowance.
- **Queues (P2)** add a team × tier throttle and the share policy (§4.3).
- **Hierarchy labels.** Every run pod carries all `adhar.io/*` hierarchy labels, plus `adhar.io/batch-job` and `adhar.io/workload: batch`, for policy, cost (OpenCost aggregation by label [S94]) and observability.

### 10.2 RBAC (package `core/adhar-batch`)

| ClusterRole | Aggregation / binding | Rules |
|---|---|---|
| `adhar-batch-view` | `aggregate-to-view` (hence edit and admin) | get/list/watch `batchjobs.platform.adhar.io`, `jobs` and `cronjobs` in `batch.volcano.sh`, `podgroups.scheduling.volcano.sh` |
| `adhar-batch-edit` | `aggregate-to-edit`, `aggregate-to-admin` | create/delete/patch `jobs.batch.volcano.sh`; create `commands.bus.volcano.sh`; patch `batchjobs.platform.adhar.io` |
| `adhar-batch-operator` | Bound by the Environment composition (`compositions/env/local.yaml:233-254`) to the team group **in prod**, where the team's access is `view`. Controlled by `Project.spec.parameters.batchOperations: team \| none` (default `team`). | view rules, plus create/delete/patch `jobs.batch`, create `jobs.batch.volcano.sh`, create `commands.bus.volcano.sh`, patch `batchjobs`, get `pods/log`, get `configmaps` |
| Per-team queue reader (P2) | Composed by the Team composition | `get` on `queues.scheduling.volcano.sh` with `resourceNames` = the team's three leaves |
| Per-job runner Role | Composed per `BatchJob` | `get` on `jobs` (batch, batch.volcano.sh) and on `pods` in the namespace |

Built-in `admin`/`edit`/`view` already cover `batch/v1` Jobs and CronJobs. Operating a job is not changing it: production *changes* still arrive through a Release (ADR-0026); operating is bounded by §10.3.

### 10.3 Run integrity (Kyverno, `core/adhar-batch`)

| Policy | Mode | Rule |
|---|---|---|
| `adhar-batch-run-integrity` | **Enforce**, `failurePolicy: Fail` | On CREATE of `jobs.batch` labelled `adhar.io/batch-job` (single, Indexed, and single-mode runs on Volcano alike) by any principal **other than** the Kubernetes CronJob controller and Volcano's controller manager (which runs its CronJob controller): load `ConfigMap <batch-job>-run` (an `apiCall` context) and deny unless image(s), command, args, `serviceAccountName`, volumes, `envFrom`, security contexts and every env entry other than the client-settable `ADHAR_BATCH_*` set (§6.5) equal the template. The view is an allow-list that also compares DRA `resourceClaims` / `resources.claims`, `schedulingGates`, `readinessGates`, `hostUsers`, `os`, `hostname`/`subdomain`/`setHostnameAsFQDN`, `overhead`, the pod's `activeDeadlineSeconds` and each container's `volumeDevices`, `resizePolicy` and `restartPolicy(Rules)` (2026-11-14); what it leaves out on purpose (`imagePullPolicy`, `terminationMessage*`, pod `priority`/`preemptionPolicy`, which the Priority admission plugin already holds to the class) is listed in the policy's header. Users, the CLI, the Console, the batch observer and workflow steps are all checked. The webhook's `matchConditions` exclude those two controllers **by `request.userInfo.username`, never by label**: a label such as `adhar.io/batch-trigger: schedule` is client-settable and must not skip the check. A Kyverno outage therefore blocks manual runs (fail closed) and never scheduled ones. `matchConditions` propagation on Kyverno 1.19 was verified live on 2026-11-14 (R6). Rules that name a `batch.volcano.sh` or `scheduling.volcano.sh` kind live in `manifests/volcano/`, never here: this file syncs on clusters that do not serve those kinds. |
| `adhar-batch-run-integrity-volcano` (P2, `manifests/volcano/kyverno-run-integrity.yaml`) | **Enforce**, `failurePolicy: Fail` | The Volcano half (FU-8, 2026-11-14): the same comparison for a `batch.volcano.sh/v1alpha1` Job labelled `adhar.io/batch-job`, on CREATE, against the same `<batch-job>-run` template, per task (`manager`, `worker`). Volcano's mutate-webhook defaults (queue, scheduler, `maxRetry`, per-task `maxRetry` and `minAvailable`) are applied to both sides, quantities are compared as numbers (Volcano re-marshals tasks), and an image may carry a supply-chain digest unless the template names one. It also compares Volcano's scheduling annotations and labels on the Job and every task template (`volcano.sh/preemptable` as annotation and label, `cooldown-time`, `revocable-zone`, `jdb-min-available`, `jdb-max-unavailable`): `preemptable: "false"` would make a dev run immune to prod's reclaim (A2.4). `volcano-controllers`, which creates a Volcano CronJob's Jobs, is excluded by username. Its name keeps the native policy's as a prefix, so a refusal matches either half. A companion `adhar-batch-volcano-prod-jobs-name-a-batchjob` (`Ignore`) requires a person's Volcano Job in prod to carry `adhar.io/batch-job`. |
| `adhar-batch-actor` | Mutate | Stamp `adhar.io/batch-actor: {{request.userInfo.username}}` on the run and on every pod template (`foreach` over `spec.tasks` for Volcano) |
| `adhar-batch-critical-prod-only` | Enforce | `priorityClassName: adhar-batch-critical` or `adhar-batch-volcano-critical` (D15), and `adhar.io/scale-up: "true"`, only in prod namespaces. The Volcano-kind half, `adhar-batch-volcano-prod-only` (`manifests/volcano/kyverno-prod-only.yaml`), holds `adhar.io/scale-up` and `adhar-batch-volcano-critical` on a Volcano Job's labels, a Volcano CronJob's job template and a hand-written PodGroup, which become the PodGroup labels the autoscaler trusts. |
| `adhar-batch-volcano-classes` (P2, `manifests/`) | Enforce | `adhar-batch-volcano` / `adhar-batch-volcano-critical` only on pods (and, by autogen, Job and CronJob templates) that name `schedulerName: volcano` (D15, INV-5). Pods only, so it lives in `manifests/`, where the kinds are served everywhere. |
| `adhar-batch-hold-only` | Enforce | An UPDATE of a `BatchJob` by a user, rather than by Argo CD's application controller or Crossplane's service account, may change only the `adhar.io/batch-hold` annotation (`request.object.spec == request.oldObject.spec`) |
| `adhar-batch-pod-standards` | Audit (P1) → Enforce (P3) | Batch pods: memory request = limit; `restartPolicy: Never`; batch PriorityClass; no `persistentVolumeClaim` volumes (a node-local volume pins a preemptible pod to one node); Jobs have `activeDeadlineSeconds` and `ttlSecondsAfterFinished`. Written explicitly for `spec.tasks[*].template` (Kyverno autogen covers built-in controllers [S89]; Volcano coverage is unconfirmed). |
| `adhar-batch-queue-default` (P2, `manifests/volcano/`) | Mutate | An unset queue (or Volcano's `default`) on a Volcano Job, a Volcano CronJob's job template, a batch/v1 Job's or CronJob's pod template naming `schedulerName: volcano` (a single run on Volcano), or a pod naming `schedulerName: volcano` becomes `<org>-<team>-<tier>` from the namespace labels (§4.3, D22) |
| `adhar-batch-queue-binding` (P2, `manifests/volcano/`) | **Enforce**, `failurePolicy: Fail` | Any other queue on those, or on a hand-written PodGroup, is denied on CREATE and UPDATE, as is a leaf not labelled as the namespace's team's (A2.5). A pod in a team namespace carrying `scheduling.k8s.io/group-name` without `schedulerName: volcano` is denied: Volcano's scheduler cache builds a job for any pod with that annotation, which would make a pod kube-scheduler placed a reclaim or preempt victim (A2.7). A Volcano Job or Volcano CronJob naming any plugin but `env` is denied (D20): with the narrowed controller RBAC it would otherwise fail late, in the controller, with `forbidden`. A batch/v1 Job or CronJob whose pod template names `schedulerName: volcano` must NAME its team's leaf (during an outage the defaulting policy does not run, and a pod naming no queue would land in Volcano's `default`), and a template carrying `scheduling.k8s.io/group-name` must name `schedulerName: volcano`. `volcano.sh/preemptable`, as annotation or label, with any value `strconv.ParseBool` does not read as true is denied on every Volcano run, Volcano CronJob (job and task templates), batch/v1 template, PodGroup and pod in a team namespace: Volcano reads an unparseable value as false, and a non-preemptable dev run would escape prod's reclaim (A2.4). Excluded by username: Volcano's controllers; and the job-controller, cronjob-controller and `system:kube-controller-manager` **only for an object whose controller owner is a batch/v1 Job or CronJob**, so a scheduled single run on Volcano does not wait for Kyverno, while a ReplicaSet's pod, an unowned pod or a forged owner is still checked. |
| `adhar-batch-volcano-pod-standards` (P2, `manifests/volcano/`) | Audit → Enforce (P3) | `adhar-batch-pod-standards` for `spec.tasks[*].template`, plus: a Volcano run names `adhar-batch-volcano` or `adhar-batch-volcano-critical` (D15) and never restarts in place |
| soc2 probe exclusion | Edit `security/adhar-policy-packs/manifests/soc2.yaml` | Run-to-completion pods need no probes |

**Failure policy** (D18, 2026-11-14). Kyverno runs with `features.forceFailurePolicyIgnore.enabled: false`, and every policy in the stack sets its `failurePolicy` explicitly:
- **`Fail`: exactly three policies**, `adhar-batch-run-integrity`, its Volcano half `adhar-batch-run-integrity-volcano`, and `adhar-batch-queue-binding`. While Kyverno is down, the API server refuses a person's run, and every Volcano Job, Volcano CronJob, PodGroup and Volcano pod in a team namespace that Volcano's controllers did not create. Scheduled runs are unaffected, because every one of these webhooks skips the controllers that execute schedules by username (the queue binding: also the Job/CronJob controllers, for objects a batch/v1 Job or CronJob owns). Each webhook's `matchConditions` keep it to what it checks, so no other object waits for Kyverno (`TestFailClosedPoliciesReachOnlyWhatTheyCheck`, envtest). A definition change that composes a Volcano CronJob waits for Kyverno, as it would for Crossplane (F17).
- **`Ignore`: every other policy**, the other `adhar-batch-*` policies included (`adhar-batch-actor`, `-queue-default`, `-hold-only`, `-critical-prod-only`, `-volcano-prod-only`, `-volcano-classes`, `-pod-standards`, `-volcano-pod-standards`) and every `security/*` package's. Their outage behaviour is what the platform-wide flag gave them before, now stated on each policy rather than imposed.
- Until D18, `forceFailurePolicyIgnore: true` overrode the two `Fail`s, and manual runs were admitted unchecked during an outage (R6). `BatchRunAdmittedUnchecked` stays, now as a guard that the override has not come back.
- A guard test pins the flag off and the explicit value on every policy.
- **Policies the control plane composes are not in the stack.** The `Policy` (`compositions/policy/kyverno.yaml`) and `CompliancePolicy` (`compositions/compliancepolicy/local.yaml`) compositions emit eight `ClusterPolicy`s; each states `webhookConfiguration.failurePolicy: Ignore` (KCL `failurePolicy = "Ignore"`), because Kyverno's default is `Fail` and with the flag off they would otherwise fail closed. `TestComposedKyvernoPoliciesStateTheirFailurePolicy` pins it, and `TestBatchDesignDocRecordsComposedPoliciesThatFailClosed` requires §19 to name any composition that stops doing so.

### 10.4 Secrets, storage and network

- **Database credentials** come from the CNPG application Secret (`secretKeyRef`). Third-party credentials come from ExternalSecrets (ADR-0009). None travel as parameters (§5.6).
- **Object storage (prerequisite).** `root-creds` exists in `dev`, `test` and `prod`, and the `Bucket` XR's connection Secret references it (`compositions/bucket/local-rustfs.yaml:108-128`), so every bucket user holds the store's root key.
  - PLAT-1.9 is a spike: per-bucket RustFS users and policies, minted by the Bucket composition's `rc` Job.
  - If RustFS cannot, the risk is recorded in this document's §18 with an owner. **Until one of the two lands, the template's `input: bucket` option is documented as single-team only.**
- **Supply chain.** Unchanged and inherited: the Kyverno signature policy (`verify-supply-chain-images`, Enforce) applies to every run pod.
- **Network.**
  - Environment namespaces deny ingress by default and allow egress, which is what runs need: the database in the same namespace, and RustFS, Alloy and the API server for the two `GET`s.
  - A project that adds egress policies must allow the API server, or the runner falls back to an explicit `businessDate` parameter and exits 2 for scheduled runs.
  - No in-cluster transit encryption is configured today; that is P4 for regulated workloads.
- **Volcano** (P2): webhook and RBAC narrowing (§4.1); pinned images; no dashboard; no agent.

---

## 11. Observability

### 11.1 Signals

| Signal | Source | Where it lands |
|---|---|---|
| Run state | kube-state-metrics Job/CronJob series (STABLE except where noted [S54][S55][S56]); labels via the allowlist (PLAT-1.7) | Prometheus (alerts), Mimir |
| In-job metrics | Spring Batch meters + kit gauges, OTLP push | Alloy → Mimir (production profile) |
| Traces | Job/step/chunk spans | Alloy → Tempo |
| Logs | JSON stdout with MDC | Loki |
| Run summary | Termination message | Console, CLI, observer |
| Volcano (P2) | `volcano_*` [S22] from the scheduler and controllers (`core/volcano/manifests/servicemonitor.yaml`); Volcano Job/PodGroup/Queue state via KSM custom-resource state (feature-frozen in favour of resource-state-metrics [S58]; isolated in one config file, `observability/kube-prometheus/custom-resource-state.yaml`, so the move is one change): `kube_volcano_podgroup_{status_phase{phase},spec_min_member,spec_min_resources{resource},status_running,status_succeeded,status_failed,status_condition{type,reason},created}` (labels `namespace`, `podgroup`, `queue`, `batch_job`, `environment`), `kube_volcano_job_{status_phase{phase},spec_min_available,status_pending,status_running,status_succeeded,status_failed,status_retry_count,created}` (labels `namespace`, `vcjob` — not `job`, which `honorLabels` would let override the scrape target's — `queue`, `batch_job`, `environment`) and `kube_volcano_queue_{status_state{state},spec_capability{resource},status_allocated{resource},status_pending,status_inqueue,status_running}` (labels `queue`, `parent`, `organisation`, `team`, `tier`). There is no `spec_deserved` (nothing reads it; the scheduler's `volcano_queue_deserved_*` carries it) and no Volcano CronJob series. A path missing from an object costs a KSM log line, never a series: Volcano's own `root` and `default` queues have no `capability`; component availability alerts in `core/volcano/manifests/alerts.yaml` (D19). The Console's Queues tab reads Queue `status` directly, not these series, until the canary confirms the v1.16 metric names. | Prometheus, Mimir |
| In-service runs (Q) | The same Spring Batch and kit meters, plus `adhar.batch.scheduler.*` (§5.20.8); the schedule report ConfigMap | Prometheus (PodMonitor), Mimir; Console, CLI |
| Events (P3) | `adhar.batch` CloudEvents | Kafka (90 days) |

**Verify at the reader.** Prove every series with a query at Mimir/Prometheus before a dashboard or alert uses it. OTLP names are translated (`spring.batch.job` → a `spring_batch_job_*` family), so never write them from Micrometer names.

### 11.2 Dashboard type `batch-jvm`

Panels:
- Runs per day by outcome.
- Duration vs `maxDuration`/SLA.
- Items read/written/skipped per run; throughput (items/s).
- Dead-lettered items.
- Last commit age (progress).
- JVM heap/GC.
- Pod restarts and OOM kills.
- Queue wait (P2: `volcano_e2e_job_scheduling_latency_milliseconds`).
- Cost per run (P3, OpenCost).

Generated by `hack/dashboards/build-app-dashboard.py` and stamped per application by the multienv composition.

### 11.3 Alerts (composed per `BatchJob` as `PrometheusRule <name>-batch`)

Severity `auto`: critical in prod, warning elsewhere. Routed by the team label through Alertmanager → Grafana OnCall.

| Alert | Expression (shape) | For | Phase |
|---|---|---|---|
| `BatchRunFailed` | The latest run failed: `kube_job_failed{namespace=NS,condition="true"} == 1 and on(namespace,job_name) topk by (namespace,label_adhar_io_batch_job) (1, kube_job_created{namespace=NS} * on(namespace,job_name) group_left(label_adhar_io_batch_job) kube_job_labels{label_adhar_io_batch_job="NAME"})`. It resolves when a newer run exists. | 1m | 1 |
| `BatchScheduleMissed` | `time() - kube_cronjob_next_schedule_time{namespace=NS,cronjob="NAME"} > 600 and on(namespace,cronjob) kube_cronjob_spec_suspend == 0`. The time zone comes from `spec.timeZone` [S55]. | 0m | 1 |
| `BatchNoRecentSuccess` | `time() - kube_cronjob_status_last_successful_time{…} > staleAfter` | 0m | 1 |
| `BatchRunTooLong` | `time() - kube_job_status_start_time{…} > maxDuration and on(namespace,job_name) kube_job_status_active > 0` (joined to the batch-job label) | 0m | 1 |
| `BatchRunStuckPending` | A run pod in `kube_pod_status_phase{phase="Pending"}` for 15 min | 15m | 1 |
| `BatchRunOOMKilled` | `kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}` joined to `kube_pod_labels{label_adhar_io_batch_job="NAME"}` | 0m | 1 |
| `BatchGangPending` / `BatchGangQueueRejected` | On the gang path only: the run's PodGroup `Inqueue` (admitted, no room for every member at once) / still `Pending` (its leaf at capability, or a gang larger than the tree can hold) for 30 min. They read the KSM custom-resource-state series for Volcano PodGroups and Jobs that `observability/kube-prometheus` defines (PLAT-2.7). The Volcano CronJob publishes no next-schedule series, so a gang's schedule has no `BatchScheduleMissed`. | 30m | 2 |
| `BatchQueueSaturated` | Volcano v1.16 capacity's own enqueue test, per leaf: the LARGEST `Pending` gang's `minResources`, plus the leaf's `status.allocated`, plus the `minResources` of its `Inqueue` PodGroups, is over `spec.capability` for cpu or memory (a value Volcano has not written yet reads as zero). Not per job: once, cluster-wide, in `observability/kube-prometheus/manifests/volcano-alerts.yaml` beside the custom-resource-state metrics (PLAT-2.7), routed by the leaf's team. It overlaps the per-job `BatchGangQueueRejected` when a leaf is full; an Alertmanager inhibition from this onto that one (same team and queue) is a later choice. | 30m | 2 |
| `BatchCeilingSaturated` | The root queue `adhar-batch`: what it holds — `max(root status.allocated, sum of the leaves' allocated)`, so it does not depend on Volcano writing the parent's status — plus the batch tree's `Inqueue` reservations, plus the largest `Pending` gang in a queue whose `parent` is `adhar-batch` (never Volcano's `default`), over its capability. Cluster-wide, in the same file; the platform team's to fix (raise the ceiling, `globalSettings.batch`, or add workers and re-render), not a team's. | 30m | 2 |
| `BatchQueueClosed` | A batch queue (the root or a leaf under it) `Closed` or `Closing`: Volcano refuses every new run that names it, so its scheduled runs fail at creation. Cluster-wide, in the same file. | 15m | 2 |
| `BatchNoProgress`, `BatchDeadLetterGrowing`, `BatchDeadlineEndangered` / `Missed` | Kit gauges and observer SLA metrics. These series live in Mimir, while the in-cluster Prometheus evaluates PrometheusRules and the Mimir ruler is off (`observability/mimir/values.yaml:120-121`). P3 therefore enables one ruler replica and Alloy's `mimir.rules.kubernetes` loader [S90] for rules labelled `adhar.io/rules-target: mimir` (production profile only). | — | 3 |

### 11.4 SLAs

- **P1** `maxDuration`: an alert, plus `activeDeadlineSeconds` as the hard stop.
- **P3** `finishBy HH:MM TZ`. The observer computes expected end = start (or the next schedule) + p90 of the last 20 durations, and emits:
  - `io.adhar.batch.deadline.endangered` when the expected end passes the deadline;
  - `io.adhar.batch.deadline.missed` when the deadline passes without success.

  It also publishes `adhar_batch_deadline_seconds_remaining`. Daylight-saving time is handled in Go with the IANA zone, not in PromQL.

---

## 12. Events: the `adhar.batch` domain (Phase 3)

- **Taxonomy.** `TopicBatch = "adhar.batch"` is added to `Topics` in `platform/events/taxonomy.go:70-83`. `TopicFor` derives the domain, so new types route the moment they are named. The `KafkaTopic adhar.batch` (3 partitions, `retention.ms: 7776000000` = 90 days, audit-grade like `adhar.cluster`) goes in `data/kafka-operator/manifests/events-bus.yaml`. `CONTRACT.md` gets a batch section, and `TestTheEventTopicsAreDeclaredInTheStack` guards it: undeclared topics are auto-created with one partition and the broker's retention.
- **Types** (past tense; subject `<namespace>/<batchjob>`, the record key, so one job's events stay ordered):

  | Type | When |
  |---|---|
  | `io.adhar.batch.run.requested` | A run appeared with trigger manual / restart / backfill / dependency / workflow / ops (carries the actor) |
  | `io.adhar.batch.run.started` | The run's first pod is Running |
  | `io.adhar.batch.run.succeeded` | Job Complete / Volcano Job Completed (summary inline) |
  | `io.adhar.batch.run.failed` | Job Failed (`BackoffLimitExceeded` / `PodFailurePolicy` / `DeadlineExceeded`) or Volcano Failed/Terminated (exit code + summary) |
  | `io.adhar.batch.run.stopped` / `run.resumed` | Suspend/unsuspend, `AbortJob`/`ResumeJob`. Not for a native run a backfill holds back (`adhar.io/batch-queued=backfill`, never ran): it was created suspended and its release removes the mark, so it publishes `requested`, `started` and its end like any run |
  | `io.adhar.batch.run.skipped` | The summary says already-complete, duplicate or calendar |
  | `io.adhar.batch.run.lost` | A pod ended with **no** summary (OOMKilled, SIGKILL, node lost) — the outcome is in the event |
  | `io.adhar.batch.schedule.held` / `schedule.released` / `schedule.missed` | Hold annotation transitions; next schedule passed with no run |
  | `io.adhar.batch.deadline.endangered` / `deadline.missed` | §11.4 |
- **Data:**
  - `batchJob`, `namespace`, `application`;
  - `run{name,kind,uid,trigger,actor,scheduler,queue}`;
  - `springBatch{job,instanceId,executionId,status,businessDate,identifying (sensitive masked)}`;
  - `counts{read,written,skipped,deadLettered}`;
  - `start`, `end`, `durationSeconds`;
  - `outcome{reason,exitCode,message}`.

  Extensions `adharorganisation|team|project|environment|plane|correlationid` are taken from the **namespace labels**; the correlation id is the run UID.
- **Publisher: the batch observer** (`platform/controllers/batch/`) in the existing manager.
  - Label-selected informers on Jobs and pods (`adhar.io/workload=batch`) and on `BatchJob`s.
  - Volcano informers are started **only after discovery shows the CRDs**. A watch on an absent CRD hits the cache-sync timeout that has killed the manager before.
  - Publishing follows the contract: advisory, a bounded drop-oldest queue, transitions only, outcome inside the event, opt-in through `ADHAR_EVENTS_BRIDGE_URL`.
- **`dependsOn` is evaluated by the observer from Kubernetes objects, not from the bus**, so it works in the local profile and through bus outages:
  - When every listed job has a succeeded run for business date D, it creates `<name>-<hash8>` with `businessDate=D` and trigger `dependency`, as a run admitted by the integrity policy.
  - The obvious alternative is not used. Argo Events Sensors would need an EventBus, and the `argo-events` package ships the CRD and controller but **no EventBus** (`application/argo-events/manifests/install.yaml`). A NATS JetStream bus per environment namespace is memory the clusters do not have.

### 12.1 The workflow step `adhar-batch-steps/run` (the contract design 0026 needs)

Design 0026 makes Argo Workflows the orchestration engine and lists `adhar-batch-steps/run` as "owned by 0025". This is that contract.

| Aspect | Contract |
|---|---|
| Object | `ClusterWorkflowTemplate adhar-batch-steps`, template `run`, shipped in 0026's step catalogue in the `argo-workflows` package (Phase 3, once both packages exist) |
| Inputs | `batchJob` (required), `namespace` (default `{{workflow.namespace}}`), `parameters` (JSON object, default `{}`), `wait` (default `true`), `timeout` (default: the `BatchJob`'s `activeDeadlineSeconds` + 10 min) |
| Behaviour | Exactly `adhar batch run <batchJob> -n <ns> --wait -o json`: read `<batchJob>-run`, validate against `parameters.json`, name `<batchJob>-<hash8>` (naming v1), label `adhar.io/batch-trigger: workflow`, annotate `adhar.io/batch-workflow: {{workflow.name}}` |
| Idempotency | An existing run with the same name that completed → succeed without re-running (Spring Batch would no-op anyway). One that failed → create `-r<n>`. One still running → wait for it. |
| Outputs | `run`, `status` (`Succeeded` \| `Failed` \| `Stopped`), `exitCode`, `executionId`, `summary` (the termination summary JSON) |
| Result | The step succeeds when the run ends with exit 0, including SKIPPED. Otherwise it fails, carrying the exit code and summary message. |
| Implementation | One container step running the pinned `adhar` CLI image, as the workflow's executor ServiceAccount (`adhar-workflow` in 0026). 0026 grants it create/get/list/watch/delete on `jobs` and get on `batchjobs`; this step also needs `get` on `configmaps` and `pods` (for the summary). |
| Admission | A non-schedule trigger: `adhar-batch-run-integrity` applies (the run must equal the template). Kyverno stamps the executor ServiceAccount as the actor. |
| Queues | The run waits in the `BatchJob`'s queue; the workflow's own pods never wait in a batch queue (0026 §0.1) |
| Tests | Render test of the template; Phase-3 e2e with `argo-workflows` enabled: a two-step workflow (batch run → HTTP check) succeeds, and a run that exits 3 fails its step with `exitCode: 3` in the outputs (A3.8) |

---

## 13. Failure modes

| # | Failure | What happens | Recovery | Test |
|---|---|---|---|---|
| F1 | OOM kill mid-run | Execution left STARTED; exit 137 → Count → replacement pod (after the old one is terminal [S49]) | Runner: owner pod gone → `recover` → restart from last commit; `BatchRunOOMKilled` fires | A1.1 |
| F2 | Preemption, eviction, drain | SIGTERM → STOPPED at chunk boundary; `DisruptionTarget` → Ignore | Replacement restarts the STOPPED instance | A1.1, A2.4 |
| F3 | Chunk longer than grace → SIGKILL | STARTED left | Lease stale → `recover` → restart; the kit logs "stop not reached within grace" | KIT-1.3 test |
| F4 | Node lost | Pod Unknown; replacement waits for a terminal pod | Lease stale → `recover` | e2e (cordon + delete node, Phase 2 canary) |
| F5 | JobRepository unreachable at start | exit 1 → Count with backoff | Retries; then Failed → alert | KIT-1.2 |
| F6 | JobRepository unreachable mid-run | Transient retry preset; then FAILED → exit 5 | Count; restart resumes | KIT-1.4 |
| F7 | Double fire / duplicate manual submit | `AlreadyExists` (same name) or AlreadyRunning/AlreadyComplete | Second run exits 0 `skipped` | A1.2 |
| F8 | Invalid parameters | exit 2 → FailJob immediately | Fix the parameters; the Console shows the summary message | A1.9 |
| F9 | Data error beyond skip limit | exit 3 → FailJob; rejects in the DLQ | Fix the data → Restart (P3 DLQ replay) | KIT-1.4 |
| F10 | Image pull denied (unsigned or wrong registry) | Pod Pending/ErrImagePull | `BatchRunStuckPending`; `activeDeadlineSeconds` ends the run | A1.6 |
| F11 | kube-controller-manager unhealthy (leader-election collapse on a small master) | No Jobs created | `BatchScheduleMissed`. **Read `kube-system` pods first**; this is one fault with many symptoms. | alert test |
| F12 | Volcano scheduler down | Runs with `schedulerName: volcano` stay Pending | `BatchRunStuckPending`; hold, then `scheduler: kubernetes` per job, or remove the descriptor cluster-wide | A2.10 |
| F13 | Volcano admission down | Volcano Job creation refused (`failurePolicy: Fail` [S9]) | One replica (D19): the availability alerts in `core/volcano/manifests/alerts.yaml` (component down; the API server failing to call a Volcano webhook) page the platform team; manual runs retry | canary |
| F14 | Gang cannot fit | Leaf at capability: PodGroup `Pending`, no pods. Otherwise `Inqueue`: pods wait Pending, holding namespace quota, never bound part-way [S20] (D16) | Prod opt-in → autoscaler; otherwise waits; `BatchGangPending` | A2.1, A2.6 |
| F15 | Kyverno down | Manual runs, and Volcano objects people create in team namespaces, refused (fail closed, D18); scheduled runs unaffected (match conditions on the controllers' identities); every non-batch policy fails open as before (explicit `Ignore`) | Restore Kyverno. `BatchRunAdmittedUnchecked` fires only if a fail-open override returns. | PLAT-1.1 test, incl. a forged `batch-trigger: schedule` label being denied; D18 guard |
| F16 | Kargo promotes while a run is in flight | The running Job keeps its spec; the next run uses the new image | P3 version-safe restart guard warns when a FAILED instance restarts on a different digest with changed step names | KIT-3.5 |
| F17 | Crossplane down | Definition changes wait; existing CronJobs keep firing | — | — |
| F18 | Flyway migration fails at start | exit 2 → FailJob (no retry storm) | Fix the migration | KIT-0.4 |
| F19 | Zombie writer after `recover` | Its commit fails on the StepExecution version; its business writes roll back with it (INV-4) | Restarted partition resumes | KIT-2.2 |
| F20 | Stale partition request from a failed attempt | Group cleared by the manager; worker guard discards it | — | KIT-2.1 |
| F21 | Summary exceeds 4096 bytes | Kubelet truncates [S53] | Kit caps at 3.5 KB; parsers tolerate truncation | KIT-1.2, CON-1.2 |
| F22 | Event bus down | Events dropped (counter); runs and `dependsOn` unaffected | — | PLAT-3.1 |
| F23 | API server memory pressure from Volcano CRDs/watchers | Control-plane instability | Canary measurement gate; JobFlow off | A2.8 |
| F24 | DST / time zones | CronJob `timeZone` handles DST [S50]; business date taken in the job's zone | — | KIT-1.2 |
| F25 | Hold annotation reverted by Argo CD | Not expected (field not in Git) | — | PLAT-1.6c |

---

## 14. Capacity on memory-constrained clusters

- **Scheduler footprint.**
  - Volcano: ≈0.4 CPU / ≈1 GiB of requests *(estimate)*, ≈3% of the 34 GiB headroom.
  - Armada's stack: ≈10 GiB, ≈29% (ADR-0028).
  - The observer adds label-filtered informers to the existing manager.
  - `core/adhar-batch` runs no workloads.
- **Batch ceiling.** Root queue capability defaults to 30% of the CPU and 20% of the memory of `maxWorkers × allocatable` *(decision)*, rendered at seed time from `globalSettings.batch` (D17).
  - On the reference cluster that is 22 CPU / 24 GiB. That matches the research's proposal and leaves ≈10 GiB of today's ≈34 GiB headroom for services.
  - **Prod's share** is the larger of the floor (the largest example gang, 4500m / 7Gi) and a quarter of the ceiling (D17): 5500m / 7Gi on the reference cluster, so three teams' prod leaves fit under the root. A fourth team's prod leaf is `QueueRejected`, and its jobs run on the native path with `QueueFits=False`. A platform team with more batch teams than that raises the ceiling or lowers the share explicitly; a share below the floor means the example gang can no longer reclaim.
  - Memory gets the smaller fraction because memory, not CPU, is what runs out.
  - The platform team sets the real value in config.
  - Without Volcano (P1), the ceiling is the namespace ResourceQuota (4 CPU / 8 GiB per environment namespace by default, D25) and the team allowance.
- **JVM sizing.**
  - The Paketo memory calculator sizes heap = limit − fixed regions. Fixed regions at the default 250 threads come to ≈567 MB.
  - With 50 threads, a 64 MB code cache and a Spring Batch metaspace of ≈150 MB *(estimate)*, the fixed regions are ≈280 MB. A 1536Mi limit leaves ≈1.2 GiB of heap.
  - **1 GiB is the practical floor**: `BatchContractAssertions` fails below it, and the LimitRange default of 512Mi would not start.
- **Concurrency on today's cluster.** Within the ≈24 GiB default ceiling:
  - ≈16 single-pod runs at 1.5 GiB;
  - or one 1+8 gang at 1.5 GiB per pod (13.5 GiB) plus about six single runs.
  - Batch never grows the cluster unless prod opts in, and the autoscaler is already at `maxWorkers=10` there.
- **JVM per run.** A kit-starter JVM measured 154 s to start on a busy node (template comment, 2026-10-14).
  - Jobs that run more often than every 15 minutes belong in embedded mode in a service, or in a Function.
  - The composition reports cadences under 10 minutes on `Placement`.
  - JDK 25 AOT cache ergonomics (JEP 514/515 [S91]) are evaluated in P3 to cut start time.
- **Control plane.**
  - Volcano adds ≈10 CRDs (≈0.58 MB without JobFlow) to 354; the `BatchJob` XRD adds one.
  - On a master at 97% memory this is measured, not assumed: canary step A2.8 records `kube-apiserver` RSS before and after.
- **Local profile.**
  - Volcano is off.
  - The template's dev overlay suspends the schedule and runs on demand at 1 GiB.
  - Kafka, Alloy, Mimir, Kargo and the observer bus publishing are all absent, and nothing in Phase 1 needs them.

---

## 15. Phased implementation plan

Each phase is independently shippable: it leaves the platform working with the previous phases alone. A phase is done when every acceptance criterion passes on the named evidence.

### Phase 0 — Kit foundation (adhar-kit stays 0.1.0; no platform change)

**Scope:** K1–K9 and parameter masking.
- Batch auto-configuration ordered and gated on `Job` beans.
- The starter stops pulling batch.
- JDBC repository with the Flyway schema.
- `BatchOperator` and the step API migrated off removal-scheduled APIs.
- Listeners attached.
- Embedded scheduler fixed.
- Metrics de-duplicated.

| # | Acceptance criterion | Evidence |
|---|---|---|
| A0.1 | With real auto-configuration (`@SpringBootTest`) on Testcontainers Postgres: the JobRepository is JDBC, the `batch` schema exists, and `BatchOperator`, `SchedulerLock` and the kit gauges are beans | KIT-0.10 test |
| A0.2 | A service from `springboot-web-service` on the Phase 0 kit has no batch beans and no `adhar_scheduler_lock` table | IT in the kit with a web context |
| A0.3 | Two embedded-mode contexts sharing one database, firing the same cron slot, produce **exactly one** JobExecution | KIT-0.7 test |
| A0.4 | The module compiles with `-Xlint:removal -Werror` against Spring Batch 6.0.x | build |
| A0.5 | Restart: fail at item N, restart, no duplicates (JDBC repository) | `RestartScenario` test |
| A0.6 | JaCoCo ≥ 80% (BUNDLE/INSTRUCTION) | build |

**Ship:** republish kit 0.1.0 to Nexus (the version does not change — D9); the templates keep their 0.1.0 pin.

### Phase 1 — First production batch job on native Kubernetes

**Scope:**

| Area | Scope |
|---|---|
| Kit (0.1.0) | Runner, identity, recovery and lease, graceful stop, exit codes, termination summary, `@AdharBatchJob`, `AdharSteps` + fault tolerance + JDBC DLQ, keyset/upsert/JSONL, S3 after the spike, local partitioning, OTLP metrics, tracing filter, MDC, `@AdharBatchTest` |
| Platform | `core/adhar-batch`; `BatchJob` XRD and composition (native); Application `type: batch` with verification and dashboard; Argo CD health; KSM label allowlist; autoscaler drain and scale-up rules; Environment operator binding; Bucket credential spike/decision; soc2 exclusion |
| CLI | list, describe, runs, run, logs, stop, resume, restart, hold, release |
| Console | Jobs, Job drawer, Runs, Run detail and actions |
| Template | `springboot-batch-job` |

| # | Acceptance criterion | Evidence |
|---|---|---|
| A1.1 | Deleting the run pod mid-chunk, or OOM-killing it, ends in one COMPLETED execution of the same JobInstance, resumed from the last commit, with **no duplicate rows** | e2e on Kind and on the DO cluster |
| A1.2 | Two runs for the same business date (double fire, or a manual duplicate) → exactly one execution; the other exits 0 `skipped` | e2e |
| A1.3 | Stop from the Console → STOPPED within one chunk plus grace; Resume → COMPLETED | e2e + Console test |
| A1.4 | A failed run fires `BatchRunFailed` within 5 minutes; the Argo CD Application and the Kargo stage stay Healthy; the next promotion is gated only by failures inside its own window | live |
| A1.5 | The Console shows the run's step counts from the summary. In the production profile, metrics of a run pod that lived **under 30 s** are queryable in Mimir. | Mimir query (verify at the reader) |
| A1.6 | A user without the team's RBAC can neither see nor operate the job. A prod operator can run the deployed template, but Kyverno denies the same run with a different image or extra env. | impersonation test + chainsaw |
| A1.7 | Local profile: `adhar up` → scaffold `springboot-batch-job` → a manual run and a scheduled run complete on Kind with no Kafka, Kargo, Alloy or Volcano | `tests/e2e/batch` |
| A1.8 | The autoscaler never drains a node with a running `safe-to-evict: "false"` batch pod; a dev batch backlog causes no scale-up | `decision_test.go` + live |
| A1.9 | Invalid parameters → exit 2 → Job Failed with zero retries; the Console shows the validation message | e2e |
| A1.10 | The scaffolded repository's first app-ci run is green (ITs on kubedock, JaCoCo ≥ 80%, scans, signing), and Kargo promotes dev → test → prod with the batch verification | live |

**Ship gate:**
- Controller release carrying the XRD and compositions.
- Stack push carrying `core/adhar-batch`; read `git status -- platform/stack/` before `adhar upgrade`.
- Templates pushed to GitHub.
- Console release with a pinned tag.

### Phase 2 — Volcano: queues, fair share, gang

**Scope:**

| Area | Scope |
|---|---|
| Platform | `core/volcano` (pinned v1.16.x, alpha, disabled; one replica each, narrowed RBAC, no `overcommit`; root queue and descriptor sized at seed time); Argo CD health and exclusions for Volcano kinds; Team-composed leaf queues + queue RBAC; Volcano PriorityClasses; Kyverno queue default + binding + Volcano pod standards, with Kyverno's failure policy set per policy; composition scheduler branch (single → `schedulerName`; partitioned → Volcano CronJob / Indexed fallback; `QueueFits`); autoscaler PodGroup demand; KSM custom-resource state; Volcano alerts; **1.37 canary CI job** (decisions D15–D23) |
| Kit (0.1.0) | Remote partitioning on the JDBC transport, role switch, stale guard, worker-only stop |
| CLI | `queues`; Volcano-aware runs/logs/stop |
| Console | Queues tab of Develop → Batch (D23); gang status in the run drawer |
| Template | `springboot-batch-partitioned` |

| # | Acceptance criterion | Evidence |
|---|---|---|
| A2.1 | With room for N pods but not N+1, no pod of an N+1 gang starts and nothing is half-allocated | canary e2e |
| A2.2 | Killing a worker mid-partition → `RestartJob` → the new execution re-runs only unfinished partitions; exact row count | canary e2e + KIT-2.2 |
| A2.3 | The manager completing ends the workers within seconds (`CompleteJob`), and the Volcano Job is Completed | canary e2e |
| A2.4 | Prod demand reclaims capacity from a running dev gang over its share; the dev run stops gracefully as STOPPED and later completes | canary e2e |
| A2.5 | A Volcano Job in team A's namespace naming team B's queue is denied | chainsaw |
| A2.6 | A pending opted-in prod gang that fits one new worker triggers exactly one scale-up; a dev gang, or any gang at queue capability, triggers none | `decision_test.go` + canary |
| A2.7 | Volcano never evicts a pod it did not schedule | canary e2e |
| A2.8 | `kube-apiserver` RSS and CRD bytes before/after Volcano are recorded in the package README; the delta fits the master | canary measurement |
| A2.9 | The batch e2e suite passes on Kind v1.37 with Volcano, in CI | CI |
| A2.10 | Removing Volcano (descriptor gone) leaves every `BatchJob` running on the native path with no manual edits; partitioned jobs degrade to the Indexed Job without a gang | canary e2e |

**Production gate:** Volcano v1.17 [S7] green on A2.1–A2.10, or a maintainer's written sign-off on a v1.16 patch with the canary green. Until then production runs Phase 1's native path. *Passed 2026-11-19 by maintainer sign-off on v1.16.0; `volcano` and `adhar-batch-volcano` are `enabled: "true"` in `adhar-appset-production.yaml` and `"false"` locally.*

**Where stage 1 left the criteria (2026-11-14).** A2.5 passes offline in the kyverno CLI, and the decision half of A2.6 in `decision_test.go`. A2.4 was blocked by the `Never` classes (D15) and by prod's `deserved` share being smaller than the example gang (D17); with both settled, the real-binary rehearsal (`TestVolcanoComponentsRunOnTheirNarrowedRBAC`, `VOLCANO_BIN_DIR`) carries its A2.4 subtest. A2.1 now asserts that nothing binds part-way; with D16 a waiting gang's pods may exist and hold quota. A2.2, A2.3 and A2.10 need the composition's Volcano branch (PLAT-2.5) and, for A2.2, the kit's remote partitioning (KIT-2.x). A2.7, A2.8 and A2.9 need the canary.

**Where stage 2a left them (2026-11-14).** Everything the platform side of each criterion needs is built and tested offline; none is green on a live cluster yet, because no cluster here runs Volcano. A2.5: kyverno CLI (`policy-tests/queue-binding`) and the canary's server dry-run. A2.6: `decision_test.go`; the canary's subtest skips on Kind (no node to add). A2.4: the real-binary rehearsal's subtest (passes in 16 s without `overcommit`, D16) and the canary. A2.10: the composition's `auto` fallback (in-process and `crossplane render` goldens `volcano-absent`, `native-partitioned`), live in the canary, which holds the ApplicationSet owner's self-heal while it removes the descriptor. A2.1, A2.7: the canary. A2.2, A2.3 and the partitioned half of A2.10: the canary's subtests are written to the contract and skip until `springboot-batch-partitioned` (TPL-2.1) and the kit's remote partitioning (KIT-2.1–2.3) exist. A2.8: the manual measurement in `core/volcano/README.md`. A2.9: the CI job exists (`batch-volcano`); it has not run.

### Addendum Q — In-service scheduling on Quartz (§5.20)

Independent of Phases 2–4: it needs only Phase 1's kit (the parameter resolver, run identity, run events and listeners) and ships when its own criteria pass. Kit 0.1.0 is republished (D9).

**Scope:** the `quartz` engine of `BatchScheduler` (KIT-Q.1–Q.7), the template option (TPL-Q.1–Q.2), the Console's in-service group (CON-Q.1–Q.3), `adhar batch schedules` (CLI-Q.1).

| # | Acceptance criterion | Evidence |
|---|---|---|
| AQ.1 | Three application contexts on one Postgres, one cron trigger every 5 s for 2 min: every slot runs **exactly once** across the three, each with its own JobInstance, and the run names match naming v1 | KIT-Q.6 contract suite |
| AQ.2 | The same job and schedule under `simple` and under `quartz` produce the same JobParameters and run names for the same slots, so switching engine keeps every JobInstance | KIT-Q.6 (both engines) |
| AQ.3 | A context killed mid-chunk: another context re-fires the slot as a recovery, recovers the STARTED execution and completes it from the last commit with no duplicate rows | KIT-Q.3; template `QuartzRestartIT` |
| AQ.4 | All contexts down across three slots, for a `cron` and for an `interval` trigger: `skip` runs none, `latest` runs one with the newest missed slot's identity, `all` runs three, oldest first, each with its own identity; after `latest` the interval trigger's next fire is back on its grid | KIT-Q.3 |
| AQ.5 | A D5 calendar with a holiday and a working Saturday: the trigger never fires on the holiday, fires on the Saturday, and `next fire` agrees; a trigger whose zone differs from its calendar's fails the start | KIT-Q.4 |
| AQ.6 | `BatchTriggers.fireNow` twice with the same parameters stores one trigger and yields one run, both while the first is pending and after it completed (`COMPLETED`, nothing stored), including for a job with an identifying SCHEDULE parameter passed explicitly; the same for `fireAt` with the same instant; `fireNow` on a job whose identity would be empty, invalid parameters, or a missing SCHEDULE parameter throw before anything is stored | KIT-Q.5 |
| AQ.7 | The migrated `batch.QRTZ_*` tables equal Quartz 2.5.2's `tables_postgres.sql`; a contradicting `tablePrefix`, `initialize-schema` or `lock: none` fails the start with the property's name | KIT-Q.2 |
| AQ.8 | On Kind, a service scaffolded with `inServiceBatch` shows its schedules in the Console and in `adhar batch schedules` within one report interval of a fire, as a user who can list the namespace's ConfigMaps, and not as one who cannot | TPL-Q.1 + CON-Q.3 + CLI-Q.1 |

### Phase 3 — Enterprise operations

**Scope:**
- Batch observer: events, `run.lost`, `dependsOn`, SLA.
- `adhar.batch` topic.
- Calendars.
- Smoke-run gate (spike: Kargo's analysis supports a Job metric).
- Mimir ruler + Alloy rule loader; app-metric alerts.
- Kyverno batch pod standards → Enforce.
- Scorecard batch rules: restart test present, alerts present, JDBC repository, deadline set, 7-day success rate.
- Housekeeping (retention), ops jobs (abandon/recover/stop/status), DLQ replay, backfill, control totals, version-safe restart guard. *Deferred at closure (§15.2): staged S3 writes (CL-1), Kafka/fixed-width/XML presets (CL-2).*
- OpenCost view. *Deferred at closure: business notifications through a kit bridge (CL-4).*
- *Deferred at closure: launching a run from a Spring service (`adhar-kit-kubernetes` `BatchRunLauncher`, same naming contract) (CL-3).*
- The `adhar-batch-steps/run` workflow step for design 0026's Argo Workflows (§12.1).
- Console History and Tonight; CLI backfill, abandon, recover, dlq, history.

| # | Acceptance criterion |
|---|---|
| A3.1 | Every run transition yields exactly one event of the right type, with hierarchy extensions from the namespace; an OOM-killed run yields `run.lost` |
| A3.2 | `dependsOn`: B starts once for date D only after A and C succeeded for D; it works in the local profile with the bus off |
| A3.3 | Backfill of 7 dates with `--parallel 2` never has more than 2 running and is idempotent on re-run |
| A3.4 | A job whose expected end crosses `finishBy` emits `deadline.endangered` before the deadline |
| A3.5 | Retention keeps the newest restartable FAILED/STOPPED instance |
| A3.6 | DLQ replay re-processes only rejected items, and writes an item a restart dead-lettered twice once (the other row counted as a duplicate) |
| A3.7 | The smoke-run gate blocks a test → prod promotion whose smoke run fails |
| A3.8 | With `argo-workflows` enabled, a workflow step `adhar-batch-steps/run` starts a run, waits, and returns its summary; re-running the workflow with the same parameters does not re-execute a completed run |

### Phase 4 — Scale and fleet

Remote chunking (RabbitMQ `Queue` XR); a tainted batch node group with autoscaler support; Iceberg/Parquet I/O; OpenLineage → OpenMetadata (opt-in); archive of run summaries to the object store; JobFlow only on demand; adopting Volcano `NamespaceQueue`/`fairshare` when they leave alpha; evaluating the native Workload API [S47][S48] and Kueue [S60] at Kubernetes 1.38+.

#### Batch node pools (D14; lane p4-nodepools, 2026-11-21)

**Scope:** an environment declares `batchPool: {machineType, minNodes, maxNodes}` in `config.yaml` (schema, validation, `examples/config.yaml`); it becomes the node group `batch` (a reserved name) whose nodes register with the label `adhar.io/node-pool: batch` and the taint `adhar.io/batch=true:NoSchedule` (managed node pools from the cluster spec; compute mode from the kubelet's `--node-labels`/`--register-with-taints` at join, read from the `-batch-<n>` machine name on every provider's create AND scale path, so `adhar cluster scale` and the node autoscaler join pool nodes correctly); `adhar-batch-node-pool` (`core/adhar-batch`) sends batch run pods there while a pool node exists; the node autoscaler grows and shrinks the pool for batch demand (§4.7).

| # | Acceptance criterion |
|---|---|
| A4.1 | `environments[].batchPool` (or its template's) builds a node group `batch` of `minNodes` nodes carrying the label and taint, with the `minNodes..maxNodes` range on the group when the environment autoscales; `minNodes: 0`, `maxNodes < minNodes` and a `nodeGroups` entry named `batch` are refused (`platform/config/batch_pool_test.go`, `platform/providers/batch_pool_registration_test.go`) |
| A4.2 | A compute-mode worker of the `batch` group registers with `--node-labels=adhar.io/node-pool=batch` and the pool taint in the SAME `--register-with-taints` as the CSI startup taint (the kubelet keeps only the last of repeated flags); every other worker's flags are unchanged; every provider's worker join goes through the registration (`TestEveryComputeWorkerJoinCarriesItsGroupRegistration`) |
| A4.3 | While a node labelled `adhar.io/node-pool=batch` exists, a Pod labelled `adhar.io/workload: batch` gains the pool's toleration and a PREFERRED node affinity, added to its own tolerations and preferred terms; a pod already tolerating the pool is left alone (`make policy-test`: `policy-tests/node-pool/pool`) |
| A4.4 | A cluster without a pool node is unaffected, and a pod that is not a batch run never gets the toleration, pool or no pool (`policy-tests/node-pool/{pool,no-pool}`) |
| A4.5 | With a pool, a waiting batch run that may buy nodes (prod, `scaleUp: true`, tolerating the pool) or its opted-in gang grows the POOL, sized as §4.7 sizes gangs and bounded by `maxNodes`, and never the general workers; a general pod grows the general workers and never the pool; a dev run, or a run without the pool's toleration, grows neither (`platform/controllers/autoscaler/batch_pool_test.go`) |
| A4.6 | Pool nodes are not general workers (min/maxWorkers, utilization, scale-down candidates); the pool keeps its own cooldown and idle clocks; a busy pool with nothing waiting does not grow; an idle pool retires its emptiest node down to `minNodes` and never a node holding a `safe-to-evict: "false"` run; a pool that has lost every node is regrown by a waiting run, never the general workers (`batch_pool_test.go`: `TestABusyPoolDoesNotGrowAheadOfDemand`, `TestAnIdlePoolShrinksToItsFloor`, `TestAPoolWithNoNodeLeftIsRegrownByAWaitingRun`) |
| A4.7 | A tick acts on the pool's node group (`ScaleUp(batch, n)`), writes `status.autoscaling.batchPool`, and takes one cloud action per tick (a general action defers the pool's to the next tick) (`TestATickGrowsThePoolForAWaitingRun`) |
| A4.8 | Live (lead): on a cluster with `batchPool`, a pool node shows the label and taint, a BatchJob run pod admitted after it carries the toleration and affinity and lands on the pool, and a prod `scaleUp: true` backlog adds a `batch` node, not a `workers` one |
| A4.9 | Each node group is scaled as itself. A compute provider's scale path counts, sizes and retires only its own group's machines, so "scale `batch` to N" never touches a general worker and "scale `workers` to N" never counts a pool node (DigitalOcean `nodeGroupDroplets`, whose one worker tag covers both groups: `TestEachNodeGroupCountsOnlyItsOwnDroplets`; Civo's member size: `TestAScaledWorkerTakesItsOwnGroupsSize`; AWS, GCP and Azure already plan by the `<group>` name prefix). A managed DOKS or Civo pool carries the taint as well as the label (`TestADOKSPoolCarriesItsGroupsTaints`, `TestACivoPoolCarriesItsGroupsTaints`; EKS, GKE and AKS already did). `batchPool` is refused, with the reason, on `kind` and `custom` (no node groups) and on `clusterMode: provided` (not the platform's nodes; label and taint them yourself), whether set on the environment or inherited from its template (`TestBatchPoolIsRefusedWhereNoNodeGroupIsBuilt`) |

#### Remote chunking and lineage, platform side (D11; lane p4-chunked, 2026-11-21)

**Scope:** `mode: chunked` on the `BatchJob` XRD and composition (§5.11, §6.2, §6.4), the opt-in `lineage` block, the run-integrity suites that prove the two policies admit a chunked run and refuse tampering with it, and the CLI's and Console's mode. The kit's remote-chunking and OpenLineage code is not in this lane; the contract it must meet is §5.11.

- **The shape is partitioned's.** A chunked run is the Indexed Job natively and the Volcano gang on Volcano, with the same roles (`indexed`, `manager`, `worker`), policies, gang size, quota check and alerts. Only the env differs: `ADHAR_BATCH_DISTRIBUTION=chunked` and `ADHAR_BATCH_CHUNKING_TIMEOUT` instead of `ADHAR_BATCH_PARTITION_*`, and never `ADHAR_BATCH_MODE`. A chunked run has no partitions, so `gridSize` is refused with it.
- **Two Queues, not one.** Remote chunking sends chunks on one queue and reads the workers' replies on another, so `chunking` names a `requestQueue` and a `replyQueue`: two `Queue` XRs (`compositions/queue`) in the job's own namespace, which must differ. Each one's connection Secret `<queue>-queue` reaches every pod by `envFrom` under its own prefix (`ADHAR_BATCH_CHUNKING_REQUESTS_`, `ADHAR_BATCH_CHUNKING_REPLIES_`). The broker password is the one value that Secret only references (`passwordSecret: <queue>-broker`, `passwordKey: rabbitmq-password`; key `rabbitmq-password` of Secret `rabbitmq` in `adhar-system`), so the job projects it beside itself as `<job>-batch-broker` (R15) and reads it into `ADHAR_BATCH_CHUNKING_PASSWORD`. A Queue that does not exist, or that publishes its connection under another name, is `PrerequisitesReady=False/ChunkQueueUnavailable` and suspends the schedule. Readiness is not required, because the Queue composition's Secret is statusless and never reports Ready.
- **Lineage is opt-in and advisory.** With `lineage.enabled`, every run pod in any mode carries the OpenLineage client's own variables: `OPENLINEAGE_URL` (default `http://openmetadata.adhar-system.svc.cluster.local:8585`), `OPENLINEAGE_ENDPOINT` (default `/api/v1/openlineage/lineage`, OpenMetadata 2.0's OpenLineage receiver; the client's own default `/api/v1/lineage` is OpenMetadata's native lineage API and refuses an OpenLineage event), `OPENLINEAGE_NAMESPACE` = `adhar/<organisation>/<team>[/<project>]/<environment>` from the namespace's labels, and `OPENLINEAGE_API_KEY` from `credentialsSecretRef` (`optional: true`). The receiver needs a bot JWT with `EditLineage`. A missing OpenMetadata Service is a warning in `status.message`, never a refusal: open-metadata is opt-in in every profile.

**State at closure (2026-11-22, §15.2): A4.10–A4.19 are "platform half met; runtime deferred".** The criteria below pass on their named tests; what they prove is that the platform composes, admits and shows a chunked run. No run executes until the kit's remote-chunking runtime (KIT-4.1, CL-5) is reopened, and lineage (A4.14) sets its variables while emission (KIT-4.2, CL-7) is deferred.

| # | Acceptance criterion |
|---|---|
| A4.10 | The XRD accepts `mode: chunked` with `chunking.{requestQueue,replyQueue}` and `workers`. On a real API server it refuses chunked without `chunking`, `chunking` in any other mode, `gridSize` with chunked, one Queue named twice, a Queue name that is not a DNS label, a lineage token Secret name or key a `secretKeyRef` would refuse, and a `lineage` field it does not define, and it admits the Phase 1 and Phase 2 fixtures unchanged (`TestBatchJobXRDRulesForChunkedOnARealAPIServer`, envtest; `TestBatchJobXRDCarriesThePhaseFourFields`) |
| A4.11 | Natively a chunked job's run template is an Indexed Job, and on Volcano a gang, identical to the partitioned job's apart from the distribution env and the two Queue `envFrom` entries. Every pod carries `ADHAR_BATCH_DISTRIBUTION=chunked`, `ADHAR_BATCH_CHUNKING_TIMEOUT`, `ADHAR_BATCH_CHUNKING_PASSWORD` and both prefixed Queue Secrets, and none carries `ADHAR_BATCH_MODE` or `ADHAR_BATCH_PARTITION_*`, even when a `gridSize` reaches the composition. Every native fallback (no Volcano, `scheduler: kubernetes`, a descriptor saying `gang: "false"`, `scheduler: volcano` without Volcano) resolves exactly as the partitioned job does, with the chunked env on every index (`TestChunkedWithoutVolcanoIsAnIndexedJob`, `TestChunkedOnVolcanoIsAGang`, `TestChunkedGridSizeReachingTheCompositionAddsNoPartitionChannel`, `TestChunkedNativeFallbacksMatchPartitioned`, golden renders `testdata/batchjob-chunked/golden-{native,volcano}-chunked.yaml`) |
| A4.12 | A Queue that is missing, or publishes its connection as another Secret, gives `PrerequisitesReady=False/ChunkQueueUnavailable` naming it, in `status.message` too, and suspends the schedule. A Queue with no status yet does not block, and one of the same name in another namespace is missing (`TestChunkedRunNeedsItsQueues`, `TestChunkedQueueInAnotherNamespaceIsMissing`) |
| A4.13 | The run reads the broker password where the Queue composition says it lives. A change to the Queue composition's `passwordSecret`, `passwordKey` or Secret name fails a test (`TestChunkedRunReadsThePasswordTheQueueReferences`) |
| A4.14 | `lineage.enabled` sets the four variables as specified above, on any mode. With `lineage.url` it sets no OpenMetadata path and looks up nothing. Without it, a missing OpenMetadata is a warning and the run template is unchanged. With lineage off a job carries no `OPENLINEAGE_*` of the platform's, and a user's `env` may set them. While lineage is on, a user's `OPENLINEAGE_*` is refused. A missing OpenMetadata never suspends a schedule, natively or on Volcano. An `envFrom` `prefix` that can produce an `ADHAR_BATCH_*` name (`ADHAR_BATCH_…`, or a prefix of it such as `ADHAR_`), or `OPENLINEAGE_*` while lineage is on, is refused like the same name in `env`, because the template is what Kyverno holds every run to (`TestLineageSetsTheOpenLineageClientsVariables`, `TestChunkedRefusals`, `TestLineageWithoutOpenMetadataNeverStopsTheSchedule`, `TestChunkedEnvFromCannotCarryTheRunnersVariables`) |
| A4.15 | `crossplane render` with the real functions composes what the in-process render composes, on the native and Volcano paths and with a Queue missing (`TestChunkedBatchJobRendersWithCrossplane`) |
| A4.16 | `adhar-batch-run-integrity` and `adhar-batch-run-integrity-volcano` admit a person's chunked run, with parameters and as a restart. They refuse a changed or missing distribution, the partition channel or `ADHAR_BATCH_MODE` added, another chunking timeout, another team's Queue Secret, a dropped prefix, an extra `envFrom`, another password Secret, and a changed, re-namespaced, re-keyed or dropped lineage variable, as well as the existing image and shape checks. The suites run against the composition's own render, admitted by a real API server (`make policy-test`: `policy-tests/chunked-run-integrity/{native,volcano}`; fixtures held to the render by `TestChunkedRunIntegrityFixturesAreTheComposedTemplates`) |
| A4.17 | `adhar batch list` shows a MODE column, and `-o json` has `mode`. `describe` prints the mode with workers and Queues, and the lineage target. `runs` adds a MODE column when a run is partitioned or chunked, read from the run's `ADHAR_BATCH_DISTRIBUTION` (`cmd/batch/mode_test.go`) |
| A4.18 | The Console's job drawer reads "Remote chunking: 1 manager + N workers over RabbitMQ (chunks on Queue …, replies on Queue …)" and the lineage target, and the run drawer marks a chunked run. A gang plan without `workers` uses the XRD's default of 2 (D25), not 4 (Console `components/batch/mode-drawers_test.tsx`, `data/batch-volcano_test.ts`) |
| A4.19 | Live (lead): in a dev namespace with two `Queue` XRs, a chunked `BatchJob` composes, `adhar batch run` starts a run whose pods start with the prefixed Queue variables and the broker password set, and a hand-edited run naming another Queue is denied by Kyverno. Platform half met; runtime deferred: blocked until KIT-4.1 is reopened (§15.2, CL-5), and not a closure criterion |

#### Run-summary archive (lane p4-archive-and-status, 2026-11-21)

**Scope:** the batch observer (`platform/controllers/batch`), which already holds the event that ends each run, also writes that event to the object store; `adhar batch history` and the Console's History view read it back as a second source beyond the topic's 90 days.

- **What is archived.** The final event of a run: `run.succeeded`, `run.failed`, `run.skipped`, or the `run.lost` of a run that vanished or went unobserved. A `run.lost` for one attempt the Job retries is not the end of the run and is not archived. The object is the CloudEvent itself, stamped once (`id`, `time`, `source`) before it is both published and archived, so a reader holding both copies drops the duplicate by `id`.
- **Where.** `s3://adhar-batch-archive/<namespace>/<batchJob>/<businessDate>/<run>.json` in RustFS (`platform/batcharchive`). The date segment is the business date only when it is an ISO date and `undated` otherwise, because it comes from run parameters a tenant writes. The key is the run's identity, so a re-observed run overwrites its own object. The bucket is in the `rustfs-buckets` list, and the writer creates it on `NoSuchBucket`.
- **How.** It is opt-in through `ADHAR_BATCH_ARCHIVE_URL` on the manager Deployment, like `ADHAR_EVENTS_BRIDGE_URL`. The credential is `adhar-system/root-creds`, read live through the manager's uncached reader on every write: the manager starts before RustFS publishes it, and a Secret informer would cost memory for one object. Writes are advisory on the bus's terms (`platform/events/CONTRACT.md`): a bounded queue that drops the oldest entry, one worker, a 10 s bound per write, and `adhar_batch_archive_writes_total{adhar_environment, result=written|failed|dropped}`, which the Mimir rule `BatchArchiveWritesFailing` reads (critical for prod). A reconcile never waits on them. Requests are SigV4-signed with aws-sdk-go-v2's signer (no S3 SDK added), path-style, with the payload-hash header RustFS requires.
- **Readers.** The readers order and bound by an object's `LastModified`, never by the date in its key: a backfill writes an old date today, and an object written before `since` holds an event that ended before it. The CLI reads with the kubeconfig's own identity, which must be able to read `root-creds` and port-forward to the RustFS pod (an operator). Anyone else gets the bus and one line saying the archive was not consulted. `--archive=false` and `--archive-url` are available. The Console reads as itself (`read-all` already covers the Secret), only for a named namespace the caller may list `BatchJob`s in, and marks each archived event `archived: true`.

| # | Acceptance criterion |
|---|---|
| A4.20 | A finished run's final event is archived once, as the published event (same `id`, `time`, `source`, `data`), at `<namespace>/<batchJob>/<businessDate>/<run>.json`. A running run, a retried attempt's `run.lost`, and a second look at a finished run archive nothing — nor does a restarted observer's first look, nor the finished run's Job later deleted by its TTL. A vanished run is archived as `run.lost` under `undated`. The object in the store masks identifying values as the bus does (D8): a parameter the template marks `sensitive`, and an undeclared one whose name reads as a credential, are stored as `••••••`; the business date is kept (`platform/controllers/batch/archive_test.go`: `TestAFinishedRunIsArchivedOnceAsItsPublishedEvent`, `TestAVanishedRunIsArchivedAsLost`; `archive_verify_test.go`: `TestARunObservedAgainAfterARestartIsNotArchivedTwice`, `TestAnArchivedSummaryMasksSensitiveParameters`) |
| A4.21 | No archive key segment can be written by a tenant: namespace, job and run must be DNS names, and a business date that is not `YYYY-MM-DD` becomes `undated` (`platform/batcharchive`: `TestTheArchiveKeyIsTheRunsIdentity`) |
| A4.22 | The archive is off without `ADHAR_BATCH_ARCHIVE_URL` and reads its credential live, so a Secret published after the manager started is used without a restart. The manager sets the URL to RustFS, and `rustfs-buckets` makes the bucket. Fifty writes against a failing store return at once, a full queue drops the oldest entry, every outcome is counted and alerted (`BatchArchiveWritesFailing`, promtool case in `testdata/batch-app-alerts`), and a missing bucket is made and the write retried. The reconcile that ends a run against a store that hangs returns at once with the run published and recorded; the write is counted `failed` when the store refuses, and the next reconcile neither republishes nor retries it (`TestTheArchiveReadsItsCredentialLive`, `TestTheManagerArchivesToTheBucketRustFSMakes`, `TestTheWriterNeverBlocksAndCountsFailures`, `TestTheWriterIsIdempotentAndMakesTheBucket`, `TestAStoreThatIsDownNeverHoldsUpTheReconcile`) |
| A4.23 | Every archive request carries a SigV4 signature and payload hash that the store verifies. The fake S3 (`batcharchivetest`) re-signs each request and refuses a mismatch, and the Console's signer reproduces vectors produced by the Go signer (`TestTheClientSignsWhatTheStoreVerifies`; Console `batch-archive_test.ts`) |
| A4.24 | `adhar batch history` shows the archive's runs that the bus no longer holds, marked `archive` (`"archived": true` in JSON), and an event held by both only once. Without the bus it shows the archive alone and says so. An identity that may not read `root-creds` gets the bus and one line. `--archive=false` reads no Secret. The newest runs are the newest written, so an old-dated backfill is not hidden. `--since` bounds the archive as it bounds the bus: with nothing on the bus, `--since 365d` shows an archived run from within the year and not one from before it, and `--since 90d` shows neither (`cmd/batch/archive_test.go`, `cmd/batch/archive_verify_test.go`: `TestHistorySinceAYearReadsTheArchiveWindowNotTheBus`, `TestReadJobKeepsTheNewestWrittenNotTheNewestDated`) |
| A4.25 | The Console's History view reads the archive only for a named namespace the caller may list `BatchJob`s in. It merges each event once, marked `archived`. With no bus, a job's history is the archive alone, with `stream` set, and the page says that it holds finished runs only. An archive that could not be read shows a warning, never an empty table (Console `batch-archive_test.ts`, `batch-history_test.tsx`, `batch-history-model_test.ts`) |
| A4.26 | Live (lead): on a cluster with RustFS, a finished run's object appears at its key in `adhar-batch-archive` and `adhar_batch_archive_writes_total{result="written"}` rises. `adhar batch history <job> --since 365d -o json` lists it, and the Console History view for the job shows it marked `archived` when the bus is disabled |

#### Phase 4 status and deferred decisions (2026-11-21)

| Item | State |
|---|---|
| Remote chunking (`mode: chunked`, D11) | Platform side built: A4.10–A4.18; A4.19 live. Platform half met; runtime deferred at closure (§15.2, CL-5): the kit refuses a chunked run with exit 2, `unsupported-distribution`, and the job says so |
| Batch node pools (D14) | Built: A4.1–A4.7, A4.9; A4.8 live |
| Iceberg / Parquet I/O (§5.12) | Deferred at closure (§15.2, CL-6). Contract, unchanged: the job's `bucket` (D26) supplies `ADHAR_S3_*`, and the Iceberg REST catalogue is RustFS S3 Tables at `http://rustfs.adhar-system.svc.cluster.local:9000/iceberg`, warehouse `lakehouse` |
| OpenLineage → OpenMetadata | Platform side built (the `lineage` variables, D11; A4.14). Emission deferred at closure (§15.2, CL-7): the kit sends nothing, and the job says so |
| Archive of run summaries | Built: A4.20–A4.25; A4.26 live |
| JobFlow, `NamespaceQueue`/fair share, Workload API / Kueue, Karmada placement | Deferred by decision, below |

Each deferral names the event that reopens it and what will be measured then, so "later" is a condition and not a date.

| # | Deferred | Reopened when | Measured then | Until then |
|---|---|---|---|---|
| DF-1 | Adopting Volcano `NamespaceQueue` and the `fairshare` plugin | Both leave alpha in a Volcano release the platform pins (default-on or documented stable), and the Phase 2 production gate has passed | The A2.4 rehearsal with two teams' gangs over one leaf: time to admission at p50 and p95, each namespace's deviation from its share, prod reclaim time against today's per-team, per-tier leaves (§4.3), and scheduler CPU per cycle | Per-team, per-tier leaf queues and `adhar-batch-queue-binding` (D22) |
| DF-2 | The native Workload API (gang scheduling in kube-scheduler) [S47][S48] and Kueue [S60] | The platform's default Kubernetes (`globals.DefaultKubernetesVersion`) reaches 1.38, with the Workload API at beta or later and on by default | A2.1 (nothing binds part-way), A2.4 (prod reclaims), A2.6 (the autoscaler sees a waiting gang) and A2.10 (fallback) re-run against kube-scheduler plus Kueue `ClusterQueue`/cohorts, with the memory and CPU of the extra controllers against Volcano's three. The result goes into an ADR-0028 amendment | Volcano (ADR-0028) |
| DF-3 | Volcano JobFlow / JobTemplate | A team needs a DAG of batch jobs that neither `dependsOn` (A3.2) nor a workflow step `adhar-batch-steps/run` (A3.8, §12.1) can express | Whether the DAG fits a workflow first. Only then the JobFlow subchart's RBAC, narrowed as D20 narrows the controllers | `dependsOn` and the Argo Workflows step; the subchart stays uninstalled (§4.1) |
| DF-4 | Karmada placement of batch onto data planes | The first DataPlane registers with the Karmada hub, which has 0 today | Its own addendum: run objects created in Karmada's API server, status reflected by Karmada's built-in Volcano Job interpreter [S28], propagation latency, and what the observer and the archive see of a member cluster's run | Batch runs only on the control-plane cluster |

**Karmada placement** of batch onto data planes has its own design addendum, written when the first DataPlane registers (DF-4). The hub has 0 today. The constraint: `BatchJob`s compose on the control plane, so the composed run objects must be created in Karmada's API server, with Karmada's built-in Volcano Job interpreter reflecting status [S28]. Volcano Global stays out [S23].

### 15.1 Decisions fixed by the implementation plan (2026-11-04)

The implementation plan runs several tasks in parallel, in different repositories. These decisions fix the contracts between those tasks where this design left a choice open. Each one supersedes any looser wording elsewhere in this document.

| # | Decision | Why |
|---|---|---|
| D1 | **Naming v1 canonical encoding** and the shared vectors in §8.3 | The Go CLI, the TypeScript Console and the Java kit compute run names independently. Without fixed escaping, they would disagree on any value with a control character, U+2028 or non-ASCII. |
| D2 | **`adhar batch run --wait` carries §12.1's idempotency.** An existing run of the same name that completed is a success with no new run. One still running is waited for. One that failed is restarted as the next `-r<n>`. One that is suspended is reported as `Stopped`, with a non-zero exit and a hint to `resume`. `-o json` prints `{run, namespace, batchJob, kind, status, exitCode, executionId, summary}`, where `status` is `Succeeded`, `Failed`, `Stopped` or `Running`. The CLI's process exit code is the run's: 0 includes SKIPPED. | §12.1 defines the workflow step as exactly this command, and the Phase-3 smoke gate (D6) reuses it. Implementing the semantics once in the CLI (Phase 1) keeps both thin. |
| D3 | **XRD fields arrive with the phase whose composition renders them.** Phase 1 accepts §6.2 except `mode: partitioned`, `workers`, `gridSize`, `resources.workerCpu`, `resources.workerMemory`, `retry.maxRetry` and the partitioned validation rule. Those come in Phase 2. Phase 1 also leaves out every field marked P3 (`schedule.calendar`, `sla.finishBy`, `sla.timeZone`, `dependsOn`, `retention`, `smoke`), which Phase 3 adds. | The XRD is structural and strict. An earlier control plane therefore rejects a field it cannot honour, instead of accepting a definition and silently ignoring part of it. |
| D4 | **Retention runs after the business run.** The composition passes `retention.days` and `retention.keepLast` to every run as `ADHAR_BATCH_RETENTION_DAYS` and `ADHAR_BATCH_RETENTION_KEEP_LAST`. These are composition-owned and not client-settable, so `adhar-batch-run-integrity` compares them. After a COMPLETED run, the runner deletes JobRepository metadata older than `days`. It keeps the newest `keepLast` instances, and always the newest restartable FAILED or STOPPED instance (A3.5). A housekeeping failure is logged and counted, and never changes the run's exit code. The ops verb `housekeeping` runs the same code on demand. No housekeeping CronJob is composed. | A JVM per job per day only for housekeeping would cost memory (§14) and another start-up (R9). |
| D5 | **Calendars** (this resolves open question 3). A calendar is a ConfigMap labelled `adhar.io/batch-calendar: "true"`. It holds the key `calendar.yaml`, with `name`, `timeZone` (optional; defaults to the job's), `weekendDays` (default `[SATURDAY, SUNDAY]`), `holidays` (ISO dates) and `businessDays` (ISO dates that override weekends). `schedule.calendar` names one; the namespace is checked first, then `adhar-system`. Teams author calendars in their overlays. The platform team authors platform calendars in `core/adhar-batch`, which ships `weekdays`. The composition copies the resolved calendar into `ConfigMap <name>-calendar`, mounts it read-only at `/etc/adhar/batch/calendar/calendar.yaml` and sets `ADHAR_BATCH_CALENDAR` to that path. An unresolvable calendar is `PrerequisitesReady=False`. When the business date is not a business day, the runner exits 0 with `outcome: skipped` and `reason: calendar` for the triggers `schedule`, `dependency` and `backfill`. A missing or invalid calendar file is exit 2. | Teams need their own holidays, and a platform default must exist. The copy keeps the run pod's inputs inside its own namespace. |
| D6 | **Smoke runs** (Phase 3) are `adhar batch run <job> -n <ns> --smoke --wait -o json`. The parameters come from `spec.parameters.smoke.parameters` and the trigger is `smoke`. The run is named `<batchjob>-smoke-<sha7>`, where `sha7` is the first 7 hex characters of the image digest in the run template. A re-verified freight therefore reuses its run. | §8.3 named the run without saying what `sha7` hashes. |
| D7 | **Scheduler descriptor keys.** `ConfigMap adhar-batch-scheduler` carries `scheduler`, `version` and `gang`, plus `rootQueue` (`adhar-batch`), `prodDeservedCPU` and `prodDeservedMemory`. All are rendered at seed time from `globalSettings.batch`. | The Team composition reads the prod `deserved` share from it (§4.3). Nothing else on the control plane carries that config value. |
| D8 | **Open questions 1, 2 and 4 are resolved as proposed.** `batchOperations` defaults to `team`. The batch ceiling is 30% of the CPU and 20% of the memory of `maxWorkers × worker allocatable`; prod `deserved` defaults to 2 CPU and 4 GiB *(superseded on 2026-11-14 by D17: prod `deserved` is derived from the ceiling and is never smaller than the largest example gang)*. `adhar.batch` events carry identifying parameter values, with `sensitive` ones masked. | Operators can run only the deployed template (§10.3). Without the values, history, backfill and `dependsOn` cannot name a business date. |
| D9 | **Kit version and deprecations** (user decision, 2026-11-05). The kit stays at 0.1.0 through every phase and the templates keep their 0.1.0 pin. Nothing is deprecated: renamed or replaced APIs and properties change directly, with every caller, template and doc updated in the same change. | Replaces the earlier per-phase versions 0.2.0–0.6.0 and the deprecate-then-remove steps. |
| D10 | **`adhar-batch-steps`** ships as `platform/stack/packages/application/argo-workflows/manifests/catalog/adhar-batch-steps.yaml.tmpl`, with the image `{{ .PlatformImage }}`, following design 0026 §5.1 and §5.7. This supersedes the `manifests/steps/` path in §16.2 PLAT-3.10. | The package belongs to design 0026, and its catalogue directory is where the designer's palette discovers steps. |
| D11 | **Remote chunking** (Phase 4) is `mode: chunked`. It renders the partitioned gang shape and sets `ADHAR_BATCH_DISTRIBUTION=chunked`, and the kit selects its remote-chunking beans from that (`adhar.batch.distribution`, §5.17). *(Amended 2026-11-14: this row set `ADHAR_BATCH_MODE` to `chunked`, which Spring's relaxed binding maps onto `adhar.batch.mode`, whose values are `auto`, `kubernetes` and `embedded`, so the run would fail to bind. The composition already refuses to set `ADHAR_BATCH_MODE`, §5.10.)* The AMQP connection arrives through the app's `Queue` XR Secret via `envFrom`. Lineage is opt-in through `spec.parameters.lineage.enabled`, which sets the standard `OPENLINEAGE_URL` and `OPENLINEAGE_NAMESPACE`. | Remote chunking reuses the manager-plus-workers lifecycle (§4.5). The OpenLineage client's own variables need no kit-specific contract. *(Amended 2026-11-21, as built: remote chunking needs a request AND a reply queue, so `chunking` names two `Queue` XRs, `requestQueue` and `replyQueue`, each mounted by `envFrom` under its own prefix; the broker password, which the Queue's Secret only references, arrives as `ADHAR_BATCH_CHUNKING_PASSWORD`. `gridSize` is refused with `chunked`. `lineage` also sets `OPENLINEAGE_ENDPOINT`, because OpenMetadata's OpenLineage receiver is not the client's default path, and `OPENLINEAGE_API_KEY` from an optional Secret. §5.11 holds the contract.)* |
| D12 | **The Console reads `adhar.batch` history** through the API server's service proxy to the events bridge, exactly as `adhar events` does. The Console's ServiceAccount is granted `get`, `create` and `delete` on `services/proxy` for that bridge Service only (Role `console-batch-history` in `adhar-system`, `resourceNames: [adhar-events-bridge-service:8080]` — the API server authorises the `<service>:<port>` name the proxy path carries, so a rule naming the bare Service would not match). Three verbs, not one, because the Strimzi bridge has no stateless read: a reader creates a consumer (POST → `create`), polls it (GET → `get`) and deletes it (DELETE → `delete`), and with `get` alone the first request is refused. | This adds no second credential and no new network path (§12). The verbs reach one Service's consumer API and nothing else; `TestConsoleBridgeReadOnARealAPIServer` proves on a real API server that POST/GET/DELETE are authorised there and refused for any other Service, namespace or verb, and that a `get`-only Role refuses POST and DELETE. |
| D13 | **Termination summary v1** adds two optional fields to §5.13. `reason` is present when `outcome` is `skipped` (`already-complete`, `duplicate`, `calendar`) or `invalid` (`parameters`, `unknown-job`, `incrementer`, `resourceless-repository`, `migration`, `business-date`, `calendar-file` for a calendar that cannot be read, `definition-changed` for a restart whose steps no longer match the failed execution, `unsupported` for a reserved partition transport or a worker without remote partitioning, and `unsupported-distribution` for a `mode: chunked` run, which the kit does not implement, §5.11), and on a `failed` run whose control totals do not match (`control-totals`, exit 3). `stepsTruncated: true` is set when step detail was dropped to stay under 3,584 bytes. `instanceId`, `executionId` and `status` are absent when no execution exists. Parsers treat every field as optional and tolerate truncation. | Exit 0 covers four different outcomes, and the Console and CLI must tell them apart (§7.2, §8.1). |
| D14 | **Batch node pools** (Phase 4) are placed by policy, not by the composition. Nodes carry the label `adhar.io/node-pool: batch` and the taint `adhar.io/batch=true:NoSchedule`. While a batch pool exists, a Kyverno mutate rule in `core/adhar-batch` adds the toleration and a preferred node affinity to pods labelled `adhar.io/workload: batch`. *(Built 2026-11-21: the pool is `environments[].batchPool {machineType, minNodes, maxNodes}`, the node group `batch`, a name reserved because compute-mode workers are recognised as pool nodes by their `-batch-<n>` machine names; `minNodes` is at least 1, because "a pool exists" is read when a run's pod is admitted, so a run admitted to an empty pool would carry no toleration and could never use the node its own demand bought. The rule is `adhar-batch-node-pool` (Pods only, autogen off, `failurePolicy: Ignore`); it lists nodes through the aggregated ClusterRole `adhar-batch-kyverno-nodes`. The pool is autoscaled only where the environment's autoscaling is enabled, §4.7 Phase 4.)* | Every existing `BatchJob` moves onto the pool without a definition change, and a cluster without a pool is unaffected. |

**Decisions of 2026-11-14 (Phase 2, stage 1 → stage 2).** Stage 1 built `core/volcano`, the Team-composed queues, the queue policies, the autoscaler's gang demand, `adhar batch queues` and the Console's Queues tab, and its experiments with the real v1.16.0 binaries raised nine questions (DEC-1 to DEC-9). D15, D17, D18 and D23 are the user's decisions. D19–D22 are defaults the user accepted and may still override. D16 was a default too, and the rehearsal overturned it: the record says what was tried and why it was reverted, and the choice goes back to the user. D24 is the Quartz addendum.

| # | Decision | Why |
|---|---|---|
| D15 | **Volcano runs get their own PriorityClasses** (DEC-1, user decision). `adhar-batch-volcano` (−100) and `adhar-batch-volcano-critical` (0), both `preemptionPolicy: PreemptLowerPriority`, `globalDefault: false`, shipped in `core/adhar-batch/manifests/priorityclasses.yaml`. The native `adhar-batch` and `adhar-batch-critical` stay `Never`. Only the `BatchJob` composition names a class: the native pair on the native path, the Volcano pair on the Volcano path. `adhar-batch-critical-prod-only` covers both critical classes, and the Volcano pod standards accept only the Volcano pair on a Volcano run. INV-5 is reworded, not weakened (§1.3, §4.4). | Volcano v1.16.0 skips a reclaimer whose pod is `Never` (`reclaim.go:145`) and refuses it as a preemptor (`preempt.go:447`), so with the native classes A2.4 cannot pass. The Priority admission plugin rejects a pod whose policy differs from its class's, so a Kyverno mutate cannot fix it. kube-scheduler never schedules, and so never preempts for, a Volcano pod, and Volcano picks victims only among its own jobs. |
| D16 | **No `overcommit`; §4.5 reworded** (DEC-2, default proposed, then withdrawn on evidence). The default was `overcommit` at factor 1.0 in the enqueue tier. It was built and rehearsed, and reverted: the scheduler configuration stays without it, and §4.5 now says that an admitted gang's waiting pods hold namespace quota until they bind (§4.2). **Open for the user:** the default they accepted was the plugin; the evidence chose the other DEC-2 option. | With `overcommit`, a prod gang on a full cluster is never enqueued, and `reclaim`/`preempt` skip `Pending` jobs, so prod never reclaims (A2.4 timed out with it, passed in 16 s without). A gang held at `enqueue` also creates no pods and no condition, so the autoscaler cannot see it (A2.6). |
| D17 | **The batch ceiling and prod's `deserved` share are sized from the cluster, at seed time** (DEC-3, user decision). `globalSettings.batch` (optional; every field defaults) is rendered at seed time into `core/volcano/manifests/root-queue.yaml.tmpl` and the descriptor (D7):
- **ceiling** `capacity.{cpu,memory}`: 30% of the CPU and 20% of the memory of `maxWorkers × worker allocatable` (`platform/providers/sizing.go`), rounded down to whole CPUs and whole GiB; it is the root queue's `capability` and `deserved`;
- **floor**: the largest gang this design's examples use, §6.3's partitioned job (the vcjob of §4.5): a 500m / 1Gi manager plus 4 workers at 1 CPU / 1536Mi, **4500m / 7Gi**;
- **prod share** `prodDeserved.{cpu,memory}`: per resource, the larger of the floor and a quarter of the ceiling, never more than the ceiling. On the reference cluster (§2.2) that is a ceiling of 22 CPU / 24 GiB and a prod share of 5500m / 7Gi, so `floor(ceiling ÷ share)` = **3 teams'** prod leaves fit (it was 6 at D8's 2 CPU / 4 GiB, with every example gang unable to reclaim);
- an explicit `prodDeserved` below the floor is accepted, with a warning from `adhar up`; an explicit one above the ceiling is refused;
- when the measured ceiling is itself below the floor, the derived share is clamped to the ceiling and `ResolveBatchScheduler` returns a seed-time warning naming the fix (add workers, or set `globalSettings.batch.capacity`): the floor cannot hold, so the operator is told rather than left to find it at the first reclaim. `adhar up` logs it at Debug on Kind, whose node is normally below the floor and where Volcano is off;
- a team whose prod leaf does not fit gets `BatchQueuesReady=False/QueueRejected` on its Team and `QueueFits=False/LeafQueueUnavailable` on each `BatchJob` (§4.3, §6.4), never a silent denial. | A prod gang larger than its leaf's `deserved` in every dimension cannot reclaim (capacity plugin, measured in the stage-1 rehearsal). D8's fixed 2 CPU / 4 GiB was smaller than §6.3's own example gang. A static root queue sized for one reference cluster was wrong on every other. |
| D18 | **Kyverno's failure policy is set per policy** (DEC-4, user decision). `security/kyverno` sets `features.forceFailurePolicyIgnore.enabled: false`. `adhar-batch-run-integrity` and `adhar-batch-queue-binding` are `failurePolicy: Fail`, and so is the Volcano half of run integrity, `adhar-batch-run-integrity-volcano`, added in stage 2 for the same reason as its native half (FU-8; three policies, the user's two plus that split); every other policy in the stack, and every `ClusterPolicy` the `Policy` and `CompliancePolicy` compositions emit, states `Ignore` explicitly, so its behaviour is unchanged (§10.3). A guard pins the flag and the explicit value on every policy. | The platform-wide flag overrode the two policies' `Fail`, so during a Kyverno outage a person's run, or a Volcano Job naming another team's queue, was admitted unchecked (R6, F15). Flipping the flag alone would have turned every other policy fail-closed at once. |
| D19 | **One Volcano admission replica, with availability alerts** (DEC-5, default). `core/volcano` runs one replica of each component; `manifests/alerts.yaml` alerts on a component that is down and on the API server failing to call a Volcano webhook. | The platform rule `TestNoPackageWorkloadShipsMoreThanOneReplica` holds for every package. F13 is mitigated by detection rather than redundancy. |
| D20 | **Narrowed `volcano-controllers` and `volcano-scheduler` RBAC** (DEC-6, default). The Volcano Job plugins `ssh`, `svc`, `tensorflow`, `mpi`, `pytorch` and `ray` are unsupported; `env` is the only one, and `adhar-batch-queue-binding` refuses the others at admission (§4.1, §10.3). Reverting is three lines in `narrow('volcano-controllers')` and a regenerate. | §4.5 already rules them out (pods talk through the JobRepository), and the cluster-wide ConfigMap, Service and NetworkPolicy writes they need are the same reason §4.1 leaves Volcano's dashboard out: a ServiceAccount that may update any ConfigMap can rewrite `cilium-config`, `coredns` or `argocd-cm`. |
| D21 | **provider-kubernetes may create, update and delete ClusterRoles and ClusterRoleBindings** (DEC-7, default), to compose each team's queue reader `adhar-batch-queues-<org>-<team>` (§4.3). No `bind` or `escalate`. | The API server's escalation checks still apply, so provider-kubernetes can grant only what it already holds. A narrower grant (by name prefix, through a webhook) is possible later and not needed now. |
| D22 | **§4.3, §10.3 and §16.2 describe the queue policies as built** (DEC-8, default). Two policies, `adhar-batch-queue-default` (mutate) and `adhar-batch-queue-binding` (validate), in `core/adhar-batch/manifests/volcano/kyverno-queue.yaml`, synced by their own ApplicationSet element `adhar-batch-volcano`, enabled exactly where `volcano` is. Leaves are keyed on the namespace label `adhar.io/tier`, not `adhar.io/environment`. | Kyverno refuses a policy naming a kind the cluster does not serve, and `adhar-batch` is enabled everywhere; a policy mixing mutate and validate rules double-reports in the kyverno CLI; and an environment named `staging` has no leaf of its own. |
| D23 | **The Queues view is a tab of Develop → Batch** (DEC-9, user decision), in the Develop module, shown only while discovery shows Volcano (§7.1). | The people who read a team's queues are its builders, beside its jobs. As a Platform-module view it would also need a vite expose and host-route wiring for no reader. |
| D24 | **In-service scheduling on Quartz is a second engine of `BatchScheduler`, not a replacement** (§5.20). `adhar.batch.scheduler.engine: simple \| quartz`, default `simple`. The Quartz engine runs a clustered JDBC job store in the application's own database, in the batch schema (`<schema>.QRTZ_`, a separate kit Flyway stream), launches through `BatchOperator` with the same `JobParametersResolver`, slot identity and naming v1 as the platform, maps D5 calendars onto a kit Quartz calendar, and reports its schedules to the Console and CLI through a ConfigMap in the service's namespace. Two points fixed in verification (2026-11-14): a runtime trigger's identity has no slot of its own, so `fireNow` carries only the caller's parameters and `fireAt` is keyed on the requested instant (§5.20.5 rules 5–8); and an interval trigger's slots are the kit's grid `start + n × every`, never Quartz's `startTime`, which a `RESCHEDULE_NOW` misfire moves. | The user asked for Quartz beside Volcano. A backend switch deprecates nothing (D9), keeps the common case free of eleven tables, and keeps one identity function, so a service can change engine without losing a JobInstance. |
| D25 | **Environment quota stays 4 CPU / 8 GiB / 20 pods; a partitioned run defaults to 2 workers** (user decision, 2026-11-14). The design had said 16 CPU / 32 GiB / 100 pods; the code has always composed 4 / 8Gi / 20, and the user chose to keep it. `workers` therefore defaults to 2, not 4: a default partitioned run is a 1-CPU manager plus two 1-CPU workers, 3 CPU and 3 × 1536Mi, which fits with room for the application's own pods. A larger run states `workers` and, where needed, raises the Environment's `cpuQuota`/`memoryQuota`; a shape over the quota is refused at compose time (§6.4) rather than left Pending. | At 4 workers the default partitioned run asked for 5 CPU and was refused by every default environment. |
| D26 | **Spring Cloud AWS defaults to the platform's object store, RustFS** (user decision, 2026-11-14: "should use rustfs buckets if required"). When `spring-cloud-aws-starter-s3` is on an application's classpath, a kit `EnvironmentPostProcessor` (`AdharS3EnvironmentPostProcessor`, beside `BatchRuntimeEnvironmentPostProcessor`) supplies, only for keys the application has not set: `spring.cloud.aws.s3.endpoint` = `ADHAR_S3_ENDPOINT`, else `http://rustfs.adhar-system.svc.cluster.local:9000` when running in a cluster (`KUBERNETES_SERVICE_HOST` set); `spring.cloud.aws.s3.path-style-access-enabled=true`; `spring.cloud.aws.region.static` = `ADHAR_S3_REGION`, else `us-east-1` — ALWAYS, in or out of a cluster, because Spring Cloud AWS's `S3ProtocolResolver` builds the client on every resource lookup and a missing region crashes the first `classpath:` read, not the first S3 call; and `spring.cloud.aws.credentials.access-key/secret-key` from `ADHAR_S3_ACCESS_KEY` / `ADHAR_S3_SECRET_KEY`. Explicit `spring.cloud.aws.*` always wins, so an application that really talks to AWS sets its own. Consumers get the `ADHAR_S3_*` env from a `Bucket`'s connection Secret (`<name>-bucket`: endpoint, bucket, region) plus the credential it references (`root-creds`, R5): the templates' object-storage option and a BatchJob's bucket reference map them; a team never writes an endpoint. | The kit's S3 readers/writers were built and tested against RustFS (KIT-1.5a), yet nothing pointed an application at it: adding the starter defaulted to real AWS, and in a pod with no AWS region it failed every `classpath:` lookup (65 kit tests in CI, 2026-11-14). |

### 15.2 Batch framework: closed at logical feature-completeness (2026-11-22)

**Decision (user, 2026-11-22): "Drop any further enhancement on Batch, bring it to logical feature complete and close."** The framework is closed as built. No further batch feature is started; what follows is the record of what shipped, what was dropped with the condition that reopens each item, and the questions settled as built. A deferred item is reopened by its condition, never by a date, and reopening one is a new decision recorded here.

**What shipped.**

| Part | State at closure |
|---|---|
| Phase 0, kit foundation | Built (adhar-kit stays 0.1.0, D9) |
| Phase 1, native Kubernetes | Built: the `BatchJob` XRD and `batchjob-kubernetes` composition, `core/adhar-batch`, the runner, `adhar batch`, Develop → Batch, the `springboot-batch-service` template. Live acceptance A1.1–A1.10 is the lead's |
| Phase 2, Volcano | Built: queues, gangs, `mode: partitioned`, the kit's remote partitioning, the partitioned template. Production gate passed by maintainer sign-off on 2026-11-19 (R1) |
| Addendum Q, in-service scheduling on Quartz (§5.20) | Built: the kit engine, the `springboot-web-service` option, the Console's read-only group, `adhar batch schedules`. AQ.8 on a cluster is the lead's |
| Phase 3, enterprise operations | Built: events on `adhar.batch` and `run.lost`, calendars, `dependsOn`, backfill, SLA deadlines, housekeeping (retention), the ops verbs, DLQ replay (twins written once), control totals, the version-safe restart guard, the smoke-run gate, the `adhar-batch-steps/run` workflow step, Console History and Tonight, the operations docs of the templates (TPL-3.1). Four items of its scope were dropped: CL-1 to CL-4 below |
| Phase 4, platform items | Built: batch node pools (A4.1–A4.7, A4.9; A4.8 live) and the run-summary archive (A4.20–A4.25; A4.26 live). The platform half of remote chunking and of lineage is built and stays in the tree (A4.10–A4.18); their kit halves were dropped: CL-5 and CL-7 below |

**Deferred at closure.** Each row is unbuilt by decision. "Until then" is what a team does today.

| # | Deferred | Was | Reopened when | Until then |
|---|---|---|---|---|
| CL-1 | Staged S3 writes (`S3ItemWriterBuilder.staged()`: a staging prefix published with a `_SUCCESS` marker) | Phase 3, KIT-3.x, §5.9, §5.12 | A job must write objects whose keys cannot be made idempotent, or a reader is shown consuming a prefix a failed step left half-written | Idempotent object keys (INV-4); the reader waits for the run's `run.succeeded` event or its `dependsOn` |
| CL-2 | Kafka, fixed-width and XML presets | Phase 3, KIT-3.x, §5.12 | A second team hand-writes the same reader or writer configuration for one of these formats | The classes in `spring-batch-infrastructure` 6.0.4, configured directly in the job |
| CL-3 | `BatchRunLauncher` (`adhar-kit-kubernetes`): starting a platform run from a Spring service | Phase 3, KIT-3.x, §8.3 | A service must start a run from its own code and none of a schedule, `dependsOn`, the `adhar-batch-steps/run` workflow step (§12.1) or an in-service trigger (§5.20) fits | `adhar batch run`, the Console and the workflow step. Run naming `v1` and its vectors stay the contract a launcher would have to meet |
| CL-4 | The notification bridge (`BatchRunEvent` to `adhar-kit-notification`) | Phase 3, KIT-3.x, §5.14 | A team needs a business notification at a run's end that neither the composed alerts (Alertmanager to Grafana OnCall) nor a consumer of `adhar.batch` gives it | The application listens to the in-JVM `BatchRunEvent`s itself, or consumes the topic |
| CL-5 | The remote-chunking runtime (KIT-4.1, §5.11) | Phase 4 | A job is measured to be bound by processing or writing, not reading, AND cannot be split by key, so remote partitioning (Phase 2) is shown not to fit; and R16 (per-queue broker users) is resolved or accepted for that team | `mode: partitioned`. `mode: chunked` is still accepted and composed, and the kit refuses the run on every pod with exit 2, reason `unsupported-distribution`; the job's `status.message`, `adhar batch describe` and the Console's job drawer say so |
| CL-6 | Iceberg / Parquet I/O | Phase 4, KIT-4.x, §5.12 | A batch job must write a lakehouse table itself, and writing files to a `Bucket` then loading them with Trino (the `Table` resource's path) is shown not to do | S3 readers and writers on the job's `bucket` (D26). The contract a later kit meets is unchanged: `ADHAR_S3_*` from the bucket, the Iceberg REST catalogue at `http://rustfs.adhar-system.svc.cluster.local:9000/iceberg`, warehouse `lakehouse` |
| CL-7 | OpenLineage emission (KIT-4.2, §5.11) | Phase 4 | `open-metadata` is enabled in a profile (it is opt-in in every profile today) and a team asks for job-level lineage in it | `lineage.enabled` is still accepted and sets the `OPENLINEAGE_*` variables on every run pod; the kit sends nothing. The job's `status.message`, `adhar batch describe` and the Console's job drawer say so |
| CL-8 | The chunked option of the batch templates | Phase 4, §9 | With CL-5: a template cannot offer a mode whose runs the kit refuses | `springboot-batch-partitioned` |

The platform's own deferrals DF-1 to DF-4 (above) are unchanged by the closure: each already names its trigger.

**The unbuilt options are honest, not hidden.** `mode: chunked` and `lineage` stay in the XRD, because removing a field from a strict XRD rejects every definition that carries it. Instead the job says what will happen, in three places that read the same two sentences:

- the composition appends to `status.message`, as a warning and never a refusal or a suspended schedule: `remote chunking needs a kit with KIT-4.1; this kit refuses the run with exit 2 unsupported-distribution` for `mode: chunked`, and `lineage emission is not in the kit; no events are sent` for `lineage.enabled` (with or without `lineage.url`), beside the existing missing-receiver warning (`TestDeferredKitFeaturesAreSaidOnTheJob`);
- the XRD's descriptions of `mode` and `lineage` say the same (same test);
- `adhar batch describe` prints each as a `note` line (and `notes` in `-o json`) and the Console's job drawer as a warning, both from the definition, so a control plane older than the composition's warning still says it, and neither repeats a note the message already carries (`TestDescribeSaysWhatTheKitDoesNotRunYet`; Console `mode-drawers_test.tsx`).

**Acceptance criteria at closure.** A4.10–A4.19 depend on KIT-4.1: **platform half met; runtime deferred** (CL-5). A4.10–A4.13 and A4.15–A4.18 pass on their named tests; A4.19 (live) cannot pass until CL-5 is reopened and is not a closure criterion. A4.14 (lineage) is met for the variables; emission is deferred (CL-7).

**Open questions decided as built.**

1. **An interval trigger's `start` stays an anchor only.** It fixes the grid `start + n × every` that slots are named on (§5.20.5, §5.20.6); it is not a "do not fire before" time, and no such field is added.
2. **A calendar with no `timeZone` takes the scheduler's time zone.** On the platform path that is the job's `schedule.timeZone` (D5: "defaults to the job's"); in-service it is the Quartz scheduler's zone. A calendar's zone that differs from its job's is not refused on the platform path.
3. **A shared scheduler name is refused.** Two services on one `adhar.batch.quartz.scheduler-name` on one database fail at start (FQ4, §5.20.10), and the kit lane closing the framework also refuses a service that would take the name from a blank `spring.application.name`, so no two services share one by default.

R12 stays as the kit lane left it on 2026-11-22: a converted cron that differs from Spring's only at a clock change warns and is counted; every other difference still fails the start (§18). Open question 5 of §18 (Spring Batch 6.1) is not a batch feature and stays with the kit's dependency upgrades.

---

## 16. Work breakdown per repository

Conventions for every task:
- One task, one reviewable change, with its tests in the same change.
- **Mutation-test each guard**: revert the fix and watch the guard fail.
- Generated manifests change only through their generators and values, never by hand.
- XRD/composition changes reach clusters with a controller release; stack changes with a Gitea push.
- Kit versions are immutable in Nexus: bump the version and the template pins.
- Template renders go to scratch directories only.
- Nothing is committed or pushed by agents; the user commits.

### 16.1 adhar-kit (`/Users/tapas-pc/Documents/Work/Adhar/AdharWS/adhar-kit`)

| ID | Phase | Files | Change | Tests | Depends |
|---|---|---|---|---|---|
| KIT-0.1 | 0 | `adhar-kit-batch/.../BatchFacade.java`; `adhar-kit-starter/.../AdharFacade.java:329-332` | Self-initialising facade (as `NotificationFacade.getInstance()`); `getBatch()` works | facade test without mocks | — |
| KIT-0.2 | 0 | `config/BatchAutoConfiguration.java` | `@AutoConfiguration(afterName=…)` (§5.18); `@ConditionalOnBean(Job.class)` | `@SpringBootTest` real auto-configuration (A0.1) | — |
| KIT-0.3 | 0 | `adhar-kit-starter/pom.xml:151-155` | `adhar-kit-batch` optional | web-context IT (A0.2) | KIT-0.2 |
| KIT-0.4 | 0 | `adhar-kit-batch/pom.xml`; `repository/*`; `src/main/resources/com/adhar/kit/batch/db/postgresql/V6_0_0__…`, `V6_0_1__…` | starter-batch-jdbc, Flyway; `BatchSchemaMigrator`; prefix wiring; resourceless guard | PG 18 schema test; concurrent-launch test; prefix test; Flyway-failure exit 2 | — |
| KIT-0.5 | 0 | `operator/BatchOperator.java`; `step/*`; `fault/*`; `retry/*` (removed; callers move to `AdharSteps`) | `JobExecution`-based operator + `recover`; `AdharSteps` over `ChunkOrientedStepBuilder`; Framework-7 retry and skip presets | operator tests on a real repository; A0.4 | KIT-0.4 |
| KIT-0.6 | 0 | `listener/*`; new post-processor | Attach the kit listeners to every `AbstractJob`/`AbstractStep`; wire `BatchJobLogger`; stop logging parameters | listener-attached test; masked-log test | KIT-0.2 |
| KIT-0.7 | 0 | `scheduler/BatchScheduler.java`, `lock/*` | Synchronous launch, renewed lock, nominal-time identity, time zone, misfire threshold, Flyway lock table | two-context race test (A0.3) | KIT-0.4, 0.5 |
| KIT-0.8 | 0 | `metrics/*` | Remove the duplicate meters outright (no legacy toggle, D9); new gauges | meter-registry test | KIT-0.6 |
| KIT-0.9 | 0 | `config/BatchProperties.java`, README, `CHANGELOG.md` | Property reference (§5.17); README rewrite | — | all |
| KIT-0.10 | 0 | `adhar-kit-batch/src/test/**` | Guard suite for A0.1–A0.6 | — | all |
| KIT-1.1 | 1 | `annotation/*`, `params/*` | `@AdharBatchJob`, `@JobParam`, registry, resolver, validator, `SecretParameterGuard`, `RunIdentity` (naming v1 vectors) | resolver/validator tests; vector test | KIT-0.x |
| KIT-1.2 | 1 | `runtime/*`, `AdharBatchApplication` | Runner (§5.5), `RunContextResolver` + `KubernetesOwnerLookup` (JDK HttpClient), exit codes, `BatchExitCodeGenerator`, termination summary | runner tests with a fake API server (WireMock); `RunnerExitCodeIT`; summary-cap test | KIT-1.1 |
| KIT-1.3 | 1 | `runtime/{ExecutionLease,JdbcExecutionLease,RecoveryPolicy,GracefulStopLifecycle}` | Lease, heartbeat, stale recovery, owner-pod check, graceful stop | SIGTERM-in-process test; stale-lease test; terminating-owner wait test | KIT-1.2 |
| KIT-1.4 | 1 | `fault/*` | DLQ table sink and listener; classification for exit codes 3/5 | skip → DLQ test; skip-limit → exit 3 | KIT-0.5 |
| KIT-1.5a | 1 | spike under `adhar-kit-batch/src/test` | Spring Cloud AWS 4.x `Resource` against a RustFS container, path-style | spike report in the PR | — |
| KIT-1.5 | 1 | `reader/*`, `writer/*` | keyset, upsert, JSONL; S3 builders if KIT-1.5a passed | Testcontainers tests | KIT-1.5a |
| KIT-1.6 | 1 | `partition/LocalPartitioning`, `partitioner/*` | Local partitioning presets, SQL/prefix partitioners | partitioned restart test | KIT-0.5 |
| KIT-1.7 | 1 | `adhar-kit-metrics` (OTLP), `telemetry/*`, `adhar-kit-logging` MDC | OTLP push mode; tracing filter; MDC | span-count test (<50 for 10k items); env-mapping test | KIT-0.8 |
| KIT-1.8 | 1 | `event/BatchRunEvent` | In-JVM run events | listener test | KIT-1.2 |
| KIT-1.9 | 1 | `adhar-kit-test-commons` | `@AdharBatchTest`, `RestartScenario`, `BatchContractAssertions` | self-tests | KIT-1.1 |
| KIT-1.10 | 1 | root `pom.xml`, BOM | Republish 0.1.0 | full build | all P1 |
| KIT-2.1 | 2 | `partition/*` | Remote partitioning (§5.10), JDBC transport, `V6_0_2__partition_channel.sql`, stale guard, worker stop | multi-context ITs | KIT-1.x |
| KIT-2.2 | 2 | tests | Kill worker mid-partition → restart re-runs only unfinished; zombie fenced (F19) | — | KIT-2.1 |
| KIT-2.3 | 2 | poms | Republish 0.1.0 | — | — |
| KIT-Q.1 | Q | `scheduler/{BatchScheduler,SchedulerEngine,SimpleSchedulerEngine,SlotIdentity,SlotOutcome}.java` | Extract the engine SPI from `BatchScheduler` (public methods unchanged); today's code becomes `SimpleSchedulerEngine`; `SlotIdentity.of(spec, resolved, nominal)` replaces `slotParameters` in both engines and resolves declared parameters through `JobParametersResolver` (§5.20.5 rules 1–2); `adhar.batch.scheduler.engine` | existing `BatchScheduler` tests pass unchanged on `simple`; identity tests: a SCHEDULE-sourced `businessDate` replaces `adhar.scheduled-time`, none declared keeps it | KIT-1.1 |
| KIT-Q.2 | Q | `adhar-kit-batch/pom.xml` (optional `spring-boot-starter-quartz`); `repository/QuartzSchemaMigrator{,Detector}.java`; `src/main/resources/com/adhar/kit/batch/db/postgresql/quartz/V2_5_2__quartz_tables.sql`; `scheduler/quartz/QuartzConfiguration.java` | The second Flyway stream (§5.20.3); the kit-owned Quartz settings and their refusal of contradicting values (§5.20.4); the DataSource customiser | DDL parity with the jar's `tables_postgres.sql` on PG 18 (AQ.7); one start-failure test per owned setting; `engine=quartz` without Quartz on the classpath fails with the dependency's name; a `simple` service gets no `QRTZ_` tables | KIT-Q.1 |
| KIT-Q.3 | Q | `scheduler/quartz/{QuartzSchedulerEngine,BatchLaunchJob,SlotResolver}.java` | The launch (§5.20.5): JobDetail per job, config-group reconcile, the trigger kinds (`adhar.kind` = `config`/`now`/`at`/`resume`), `slotOf` (normal, `FIRE_ONCE_NOW`, interval `RESCHEDULE_NOW` on the kit's grid with re-anchoring, recovery), owner check on `QRTZ_SCHEDULER_STATE`, recover + restart, shutdown standby / stop / re-queue as a verbatim-identity resume trigger; misfire policies and `max-catch-up` (§5.20.6) | clustered-store tests with 2–3 contexts on one Testcontainers Postgres: AQ.3, AQ.4; a FIRE_ONCE_NOW misfire keeps the missed slot's identity; an interval misfire handled at :07 on a 5-minute grid runs as :05 and fires next at :10; a resume trigger restarts the same JobInstance after the resolver's default changed; a recovery fire restarts from the last commit; a database outage resumes per policy (FQ3); clock skew yields `skipped(duplicate)` (FQ6) | KIT-Q.2, KIT-1.3 |
| KIT-Q.4 | Q | `calendar/{BusinessCalendar,BusinessCalendarParser}.java`; `scheduler/quartz/AdharBusinessCalendar.java` | The D5 parser (shared with the runner's Phase-3 calendar evaluation, KIT-3.x); the Quartz calendar; registration, refresh, zone rule (§5.20.6) | AQ.5; holiday/weekend/business-day table test; invalid file at start fails, on refresh keeps the old one (FQ7); a stored calendar BLOB from an earlier build still deserialises (fixed `serialVersionUID`) | KIT-Q.3 |
| KIT-Q.5 | Q | `scheduler/quartz/BatchTriggers.java`; `config/BatchProperties.java` (`Quartz` nested class) | Runtime triggers keyed by run name (`fireNow`, `fireAt`, `cancel`, `list`), returning `SCHEDULED`/`PENDING`/`COMPLETED` and resolving identity by §5.20.5 rules 5–7 (no `adhar.scheduled-time` on `fireNow`; an empty `fireNow` identity refused; `fireAt` keyed on the requested instant); trigger kinds `cron`/`interval`/`daily` from properties; Spring-cron conversion with the 400-slot agreement check (a clock-change-only difference warns, R12); the `scheduler-name` collision refusal (FQ4) | AQ.6; conversion tests including numeric days of the week and `@daily`; a divergent expression fails the start naming the slot, one that differs only at a clock change starts with one WARN and a `cron.dst.differences` count per zone; FQ4, FQ5 | KIT-Q.3 |
| KIT-Q.6 | Q | `src/test/**` contract suite run against both engines | Slot identity and run names equal across engines; once per slot across contexts | AQ.1, AQ.2 | KIT-Q.1, Q.3 |
| KIT-Q.7 | Q | `scheduler/{SchedulerMetrics,ScheduleReportWriter}.java`; README, `CHANGELOG.md` | The `adhar.batch.scheduler.*` meters on both engines; the schedule report (JDK `HttpClient` + the mounted ServiceAccount token, as `KubernetesOwnerLookup`); `BatchRunEvent`s with the run name; MDC `batch.run`/`batch.trigger`; docs | meter-registry test; report against a fake API server (WireMock): create, then update, the 256 KiB cap with `truncated`, a 403 counted and never thrown | KIT-Q.3 |
| KIT-3.x | 3 | `ops/*`, `fault/*`, `writer/*`, `adhar-kit-kubernetes` | Housekeeping, ops verbs, calendar evaluation, control totals, version-safe restart, DLQ replay. Deferred at closure (§15.2, CL-1 to CL-4): staged S3, Kafka/fixed-width/XML presets, `BatchRunLauncher`, notification bridge | per item | — |
| KIT-4.x | 4 | `partition/*`, `reader/*`, `writer/*` | Remote chunking (RabbitMQ), Iceberg/Parquet, OpenLineage. All three deferred at closure (§15.2, CL-5 to CL-7) | per item | — |
| KIT-4.1 *(deferred at closure, §15.2 CL-5)* | 4 | `chunking/*` (new), `config/BatchProperties.java`, optional `spring-batch-integration` + `spring-integration-amqp` | Remote chunking selected by `adhar.batch.distribution=chunked` with the same roles; the connection from `ADHAR_BATCH_CHUNKING_{REQUESTS,REPLIES}_*` and `_PASSWORD`; `adhar.batch.chunking.timeout`; stale-reply guard; ack after commit; poison chunk to the DLQ; Batch 6 local chunking in the local profile (§5.11) | Testcontainers RabbitMQ: kill a worker mid-chunk → redelivered, one row per item with an upsert writer; a stale reply from an earlier execution is discarded; the role/distribution matrix creates only its own beans | PLAT-4.CH1 |
| KIT-4.2 *(deferred at closure, §15.2 CL-7)* | 4 | `lineage/*` (new), optional `io.openlineage:openlineage-java` | OpenLineage events from `OPENLINEAGE_*` only (§5.11), inputs and outputs from the kit's readers and writers, asynchronous and bounded | WireMock receiver: START/COMPLETE with datasets; a 401 or a hung receiver changes neither exit code nor duration beyond the flush timeout | PLAT-4.CH1 |

### 16.2 adhar (`/Users/tapas-pc/Documents/Work/Adhar/adhar`)

| ID | Phase | Files | Change | Tests | Depends |
|---|---|---|---|---|---|
| PLAT-1.1 | 1 | `platform/stack/packages/core/adhar-batch/{adhar-package.yaml, manifests/{priorityclasses,rbac,kyverno-*}.yaml}`; three appsets; `environments/{local,prod}/config.yaml` | Package (§4.4, §10.2, §10.3); enabled in local + production | `parity_test.go`; `hack/validate-packages.sh`; chainsaw for every policy (integrity allow/deny, a forged `batch-trigger: schedule` label denied, actor stamp, prod-only, hold-only with Argo CD/Crossplane exempt, match conditions); guard that batch classes are `Never` and ≤ 0 | — |
| PLAT-1.2 | 1 | `controlplane/configuration/xrd/batchjob.xrd.yaml`; `compositions/batchjob/{kubernetes.yaml,README.md}`; `rbac/local-compose-rbac.yaml` (cronjobs, configmaps, serviceaccounts, roles, rolebindings, prometheusrules) | XRD + native composition (§6.2–6.5) | `batchjob_composition_test.go` (render golden files for single/on-demand/held/invalid; ready annotations; validation messages); `crossplane render` of the template's XR; `TestNoXRDKindCarriesTheCompositePrefix`, `TestCompositionsAndXRDsAgreeOnKinds` | — |
| PLAT-1.3 | 1 | `xrd/apps.xrd.yaml:66,86`; `compositions/apps/argocd-multienv.yaml`; `hack/dashboards/build-app-dashboard.py:70` | `type: batch`, `batch-jvm`, `$isBatch` | `TestGeneratedDashboardsAreUpToDate`; multienv render test | — |
| PLAT-1.4 | 1 | `compositions/project/local.yaml:82-97,716-860` | `$batches`; batch verification (§6.6); resilience skip | `batch_delivery_test.go` (queries, skip, no `pods-ready` for batch) | PLAT-1.7 |
| PLAT-1.5 | 1 | `compositions/env/local.yaml`, `xrd/project.xrd.yaml` | `batchOperations` + prod operator RoleBinding | render test | PLAT-1.1 |
| PLAT-1.6 | 1 | `hack/argocd/values.yaml`, `values-ha.yaml` → `generate-manifests.sh` → `resources/argocd/install*.yaml` | `BatchJob` health | `argocd_health_test.go` additions; (c) a live test that the hold annotation survives a sync | — |
| PLAT-1.7 | 1 | `observability/kube-prometheus/values.yaml` → regenerated `manifests/install.yaml` | `kube-state-metrics.metricLabelsAllowlist`: `jobs=[adhar.io/batch-job,adhar.io/application,adhar.io/environment]`, `pods=[…same]`, `cronjobs=[adhar.io/batch-job]` | guard test on the rendered `--metric-labels-allowlist` | — |
| PLAT-1.8 | 1 | `platform/controllers/autoscaler/decision.go:477-526,667-685` (+ `decision_test.go`) | §4.7 Phase-1 rules | table tests; mutation-tested | — |
| PLAT-1.9 | 1 | `compositions/bucket/local-rustfs.yaml` | Spike: per-bucket RustFS user + policy; else record the risk (§18) | render + live bucket test | — |
| PLAT-1.10 | 1 | `security/adhar-policy-packs/manifests/soc2.yaml` | Exclude batch pods from the probe rule | chainsaw | — |
| PLAT-1.11 | 1 | `README.md:218`; `CLAUDE.md`; `docs/design/README.md`, `docs/adr/README.md`; `docs/BATCH.md` (user guide) | Remove the Armada claim; document batch; index ADR-0028 and this design | — | — |
| CLI-1.1 | 1 | `cmd/batch/*`; `cmd/main.go:124` (register) | §8.1 Phase-1 commands | fake dynamic client tests; `naming_test.go` vectors | PLAT-1.2 |
| CLI-1.2 | 1 | `cmd/apps/deploy.go:313-375`, `paved_road_test.go` | `isBatchTemplate`, `type: batch`, `batch-jvm` | paved-road tests | — |
| E2E-1.1 | 1 | `tests/e2e/batch/` | Kind: scaffold, run, kill, restart, stop/resume, invalid params (A1.1–A1.3, A1.7, A1.9) | — | all P1 |
| PLAT-2.1 | 2 | `platform/stack/packages/core/volcano/{generate-manifests.sh, values.yaml, manifests/*, adhar-package.yaml, README.md, measure-footprint.sh}`; appsets; env configs; `CONFLICTS.md` scan | §4.1–4.2; one replica each + availability alerts (D19); narrowed controllers and scheduler RBAC (D20); no `overcommit` (D16) | guard tests: pinned tags, narrowed ClusterRoles, `enableServiceLinks: false`, no JobFlow CRDs, webhook `namespaceSelector`, scheduler config, alerts, A2.8 procedure; the real-binary rehearsal (`VOLCANO_BIN_DIR`) | — |
| PLAT-2.2 | 2 | `hack/argocd/values*.yaml` → install manifests | Volcano health + exclusions (§6.7) | health tests | PLAT-2.1 |
| PLAT-2.3 | 2 | `compositions/team/local.yaml`; `rbac/local-compose-rbac.yaml` (provider-kubernetes Objects already) | Leaf queues, queue RBAC, `BatchQueuesReady` | render tests incl. `QueueRejected` | PLAT-2.1 |
| PLAT-2.4 | 2 | `core/adhar-batch/manifests/volcano/{kyverno-queue.yaml,rbac.yaml}`; the `adhar-batch-volcano` element in the three appsets and `environments/{local,prod}/config.yaml` | `adhar-batch-queue-default` (mutate) + `adhar-batch-queue-binding` (validate, tier-keyed, D22) + `adhar-batch-volcano-pod-standards`; the group-name and plugin rules (§10.3) | kyverno CLI suites `policy-tests/{queue-binding,volcano-pod-standards}` (A2.5; chainsaw is not in the repo); `TestQueueBindingIsSyncedWhereVolcanoIs` | PLAT-2.3 |
| PLAT-2.5 | 2 | `compositions/batchjob/kubernetes.yaml` | Scheduler branch, Volcano CronJob, Indexed fallback | golden renders for each branch; switch warning | PLAT-2.1 |
| PLAT-2.6 | 2 | `autoscaler/decision.go`, `controller.go` | PodGroup demand (LIST, discovery-guarded) | table tests (A2.6) | PLAT-2.1 |
| PLAT-2.7 | 2 | kube-prometheus values (custom-resource state), composition alerts | Volcano Job/PodGroup phase metrics, P2 alerts | rendered-rule tests | PLAT-2.1 |
| PLAT-2.8 | 2 | CI workflow + `tests/e2e/batch` (`ADHAR_E2E_VOLCANO=1`), measurement script; `make e2e-batch`, `make e2e-batch-volcano`, `make e2e-volcano-rehearsal` | 1.37 canary (A2.1–A2.10) | — | all P2 |
| PLAT-2.9 | 2 | `core/adhar-batch/manifests/{priorityclasses.yaml,kyverno-critical-prod-only.yaml}`, `manifests/volcano/*` | The Volcano PriorityClasses (D15) and the policies that name them | `TestBatchPriorityClassesNeverPreempt` (`Never` on the native pair, `PreemptLowerPriority` ≤ 0 on the Volcano pair); kyverno CLI | PLAT-2.1 |
| PLAT-2.10 | 2 | `security/kyverno/values.yaml` (through its generator); every Kyverno policy in `platform/stack/packages/**` | `forceFailurePolicyIgnore` off; `failurePolicy` explicit on every policy: `Fail` on the two batch policies and the Volcano half of run integrity, `Ignore` on the rest, composed policies included (D18) | guard walking every policy in the stack | — |
| PLAT-2.11 | 2 | `config.schema.json`, `examples/config.yaml`, `platform/config/**`, `platform/providers/sizing.go`, `cmd/up/**`, the stack's seed-time data; `core/volcano/manifests/root-queue.yaml.tmpl`; the descriptor template | `globalSettings.batch` and the seed-time root queue and descriptor (D17) | sizing table tests; `TestVolcanoRootQueueBoundsTheBatchTree` on the staged output | PLAT-2.1 |
| CLI-2.1 | 2 | `cmd/batch/{queues.go,gang.go,…}` | Queues; gang status; Volcano-aware runs/logs/stop/resume/restart | tests | PLAT-2.x |
| CLI-Q.1 | Q | `cmd/batch/schedules.go` (+ `_test.go`), registration guard, `docs/USER_GUIDE.md` | `adhar batch schedules` from the schedule reports (§5.20.8): table and `-o json\|yaml`; every report field optional; a report with `truncated` says so | fake dynamic client tests: none, one, truncated, a report of an unknown `v` (shown raw, not parsed) | KIT-Q.7 |
| PLAT-3.1 | 3 | `platform/controllers/batch/*`; `cmd/controller` wiring; manager RBAC | Observer (§12) | envtest: transitions → events; `run.lost`; `dependsOn`; CRD-absent startup | — |
| PLAT-3.2 | 3 | `platform/events/{taxonomy.go,CONTRACT.md}`; `data/kafka-operator/manifests/events-bus.yaml` | Topic + types | `TestTheEventTopicsAreDeclaredInTheStack` | — |
| PLAT-3.3…3.9 | 3 | composition, Project composition, mimir/alloy values, policy packs, scorecards, OpenCost | Calendars; smoke gate; Mimir ruler; Enforce; scorecards; cost | per item | — |
| PLAT-3.10 | 3 | `platform/stack/packages/application/argo-workflows/manifests/steps/adhar-batch-steps.yaml` (coordinate with design 0026's lane) | `adhar-batch-steps/run` (§12.1) | render test; A3.8 e2e | CLI-1.1, 0026's package |
| CLI-3.1 | 3 | `cmd/batch/*` | backfill, abandon, recover, dlq, history | tests (A3.3) | PLAT-3.1 |
| PLAT-4.NP1 | 4 | `config.schema.json`, `platform/config/{config.go,sizing_validation.go}`, `examples/config.yaml`, `platform/providers/provider.go`, `api/v1alpha1/adharplatform_types.go` (→ `make generate manifests`), `cmd/up/{bootstrap.go,cluster_spec.go}` | `batchPool` → node group `batch` with label + taint; `spec.autoscaling.batchPool`, `status.autoscaling.batchPool`; refused on kind, custom and provided | A4.1, A4.9 | — |
| PLAT-4.NP2 | 4 | `platform/providers/kubeadm.go` (`NodeRegistration`, `WorkerRegistration`, `IsBatchPoolMachine`, `EnableWorkerKubelet`); every compute provider's create and scale join; `digitalocean/{compute.go,compute_scale_reconcile.go}` (`nodeGroupDroplets`), `civo/compute.go` (`civoGroupMembersSize`); the DOKS and Civo managed pool builders | Pool nodes register with the label and taint; each group scales as itself; managed pools carry the taint | A4.2, A4.9 | PLAT-4.NP1 |
| PLAT-4.NP3 | 4 | `core/adhar-batch/manifests/{kyverno-node-pool.yaml,rbac.yaml}`, `policy-tests/node-pool/` | `adhar-batch-node-pool` | A4.3, A4.4; `TestBatchNodePoolPolicyMatchesThePoolNodes` | — |
| PLAT-4.NP4 | 4 | `platform/controllers/autoscaler/{batch_pool.go,decision.go,controller.go}` | Pool decision + action (§4.7 Phase 4) | A4.5–A4.7 | PLAT-4.NP1 |
| PLAT-4.AR1 | 4 | `platform/batcharchive/**` (key, SigV4 client, writer, reader, `batcharchivetest` fake S3); `platform/controllers/batch/{archive.go,controller.go}`; `platform/controllers/run.go`; `platform/events/identity.go` (`NewID`); `resources/manager/manager.yaml`; `data/rustfs/manifests/buckets.yaml`; `observability/mimir/manifests/batch-app-alerts.yaml` (`BatchArchiveWritesFailing`) | The observer archives each run's final event (Phase 4 archive) | A4.20–A4.23 | PLAT-3.1 |
| PLAT-4.CH1 | 4 | `controlplane/configuration/xrd/batchjob.xrd.yaml`; `compositions/batchjob/{kubernetes.yaml,README.md}`; `core/adhar-batch/policy-tests/chunked-run-integrity/**` | `mode: chunked` + `chunking`, `lineage` (D11, §5.11) | A4.10–A4.16: `chunked_composition_test.go`, `testdata/batchjob-chunked/`, `make policy-test` | — |
| CLI-4.CH1 | 4 | `cmd/batch/{mode.go,list.go,describe.go,runs.go,model.go,batch.go}` | The mode in `list`, `describe` and `runs` | A4.17 | PLAT-4.CH1 |
| CLI-4.AR1 | 4 | `cmd/batch/{archive.go,history.go}` | `adhar batch history` reads the archive as a second source (`--archive`, `--archive-url`) | A4.24 | PLAT-4.AR1 |

### 16.3 adhar-templates (`/Users/tapas-pc/Documents/Work/Adhar/AdharWS/adhar-templates`)

| ID | Phase | Files | Change | Tests | Depends |
|---|---|---|---|---|---|
| TPL-1.1 | 1 | `templates/springboot-batch-job/**`; `catalog-info.yaml` targets | §9.1 | Skeleton ITs green against the Phase 1 kit (0.1.0); `BatchJobContractTest` | KIT-1.10, PLAT-1.2 |
| TPL-1.2 | 1 | scratch only | Render every option combination with both renderers; `mvn verify` each | render report in the PR | TPL-1.1 |
| TPL-2.1 | 2 | `templates/springboot-batch-partitioned/**` | §9.2 | `PartitionedJobIT` | KIT-2.3 |
| TPL-3.1 | 3 | both templates' `docs/operations.md` | Backfill, DLQ replay, calendars, dependsOn | render check | P3 |
| TPL-Q.1 | Q | `templates/springboot-web-service/{template.yaml,skeleton/**}` | Option `inServiceBatch` (§5.20.9): kit batch + Quartz dependencies, sample job and triggers, report Role/RoleBinding in `deploy/base/rbac.yaml`, two alerts in `deploy/base/alerts.yaml`, `QuartzRestartIT`; forces the PostgreSQL option on | render every option combination with both renderers (§9.3), `mvn verify` each; `QuartzRestartIT` green on kubedock | KIT-Q.7 |
| TPL-Q.2 | Q | `templates/springboot-batch-service/skeleton/docs/*` | When to use the platform path, and when in-service (§5.20.1) | render check | TPL-Q.1 |

### 16.4 adhar-console (`/Users/tapas-pc/Documents/Work/Anication/AdharWS/adhar-console`)

| ID | Phase | Files | Change | Tests | Depends |
|---|---|---|---|---|---|
| CON-1.1 | 1 | `apps/console/app/server/{templates.ts,control-plane.ts}` | §7.5 | unit tests | — |
| CON-1.2 | 1 | `modules/develop/src/data/batch-model.ts` (+ `_test.ts`) | GVRs, phases, summary parser, naming v1, form schema | deno tests incl. naming vectors | PLAT-1.2 |
| CON-1.3 | 1 | `modules/develop/src/data/batch.ts` | Queries and watches as the user; writes (§7.4) | hook tests with a fake gateway | CON-1.2 |
| CON-1.4 | 1 | `modules/develop/src/views/batch.tsx`, `components/batch/*` | Jobs, drawer, Runs, Run detail, Run-now dialog, actions behind `<Can>` | component tests | CON-1.3 |
| CON-1.5 | 1 | `packages/shell-ui/src/nav-tree.tsx:274`; `modules/develop/src/{home.tsx,data/nav.ts}` | `develop.batch` | nav-access test | CON-1.4 |
| CON-2.1 | 2 | `modules/develop/src/{views/batch-queues.tsx,data/batch-queues{,-model,-api}.ts,components/batch/gang.tsx}`, the Queues tab in `views/batch.tsx` (D23) | Queues; gang status in the run drawer | model, api and SSR tests | PLAT-2.3 |
| CON-Q.1 | Q | `modules/develop/src/data/batch-schedules-model.ts` (+ `_test.ts`) | Parse report v1 (every field optional, unknown `v` kept raw), cron in words, next-fire and staleness flags | deno tests incl. a truncated report | KIT-Q.7 |
| CON-Q.2 | Q | `modules/develop/src/data/batch-schedules.ts` | Watch ConfigMaps labelled `adhar.io/batch-schedules=true` as the user, per namespace; a 30 s poll where the user cannot watch | hook tests with a fake gateway, incl. 403 → nothing shown | CON-Q.1 |
| CON-Q.3 | Q | `modules/develop/src/views/batch.tsx`, `components/batch/in-service-schedules.tsx` | The read-only in-service group on Jobs, grouped by application, with log and dashboard links; no actions | component tests (AQ.8 offline half) | CON-Q.2 |
| CON-3.1 | 3 | `apps/console/server.ts` (`/api/batch/history`), `app/server/batch-history.ts`; views | History, Tonight, DLQ, backfill dialog, calendars | tests | PLAT-3.1/3.2 |
| CON-4.CH1 | 4 | `modules/develop/src/{data/batch-model.ts,data/batch-queues-model.ts,components/batch/{job-drawer,run-drawer}.tsx}` | Mode chunked and lineage in the job and run drawers; a gang plan defaults to the XRD's 2 workers (D25) | A4.18 | PLAT-4.CH1 |
| CON-4.AR1 | 4 | `app/server/{batch-archive.ts,batch-history.ts}`; `modules/develop/src/{data/batch-history-model.ts,views/batch-history.tsx}` | History reads the run-summary archive for a named namespace the caller may see; archived rows marked; the archive alone when the bus is off | A4.25; SigV4 vectors from the Go signer | PLAT-4.AR1 |

**Cross-repository order:**

```
Phase 1:  KIT-0.x → KIT-1.x ┐
          PLAT-1.x          ├→ TPL-1.x → E2E-1.1 + live acceptance
          CLI-1.x, CON-1.x  ┘
Phase 2:  PLAT-2.1 → (PLAT-2.x, KIT-2.x) → TPL-2.1 → PLAT-2.8 canary → production gate
Q:        KIT-Q.1 → KIT-Q.2 → KIT-Q.3 → (KIT-Q.4, Q.5, Q.7) → KIT-Q.6 → TPL-Q.x, CON-Q.x, CLI-Q.1 → AQ.8 on Kind
```

---

## 17. Test strategy

| Layer | What | Where |
|---|---|---|
| Kit unit/integration | Resolver, runner, lease, exit codes, restart, partitioning, telemetry; Testcontainers Postgres (PG 18) | `adhar-kit-batch`, kit CI |
| Contract | Naming v1 vectors (Go, TS, Java); template ↔ XR parameters (`BatchJobContractTest`); termination-summary schema v1 | three repositories |
| Composition | Golden `crossplane render` per branch; readiness on second reconcile with an observed copy | `platform/controllers/adharplatform/*_composition_test.go` |
| Policy | Chainsaw/kyverno-test per rule, allow and deny | `core/adhar-batch` |
| Argo CD | Health Lua per kind; generator ↔ manifest parity | `argocd_health_test.go`, existing parity tests |
| Autoscaler | Table tests for drain and scale-up rules | `decision_test.go` |
| CLI / Console | Fake-client command tests; model tests; gated actions | `cmd/batch`, `modules/develop` |
| e2e (Kind) | A1.1–A1.3, A1.7, A1.9 | `tests/e2e/batch` |
| Canary (Kind 1.37 + Volcano) | A2.1–A2.10 (`Test_BatchOnVolcano`, `ADHAR_E2E_VOLCANO=1`; it stages a copy of the stack with `volcano` and `adhar-batch-volcano` on and never edits the shipped profile) | `make e2e-batch-volcano`; CI `volcano-changes` → `volcano-rehearsal` → `batch-volcano` in `.github/workflows/e2e.yaml`, nightly and on path-filtered pushes (~4.5–5 h on a hosted runner, near the 360-minute ceiling) |
| Volcano rehearsal (real v1.16.0 binaries on envtest) | Gang bound whole; prod reclaims from a dev leaf only over its share; no pod kube-scheduler placed is touched; the narrowed RBAC suffices | `TestVolcanoComponentsRunOnTheirNarrowedRBAC` with `VOLCANO_BIN_DIR` (`make e2e-volcano-rehearsal` builds the binaries from the contract's `appVersion`), on every `core/volcano` change |
| Rule tools | The Argo CD Volcano health Lua executed under Lua 5.1; the Volcano queue alerts under `promtool test rules` | `TestArgoCDVolcanoHealthChecksJudgeEveryPhase`, `TestVolcanoQueueAlertsPassTheirRuleTests`; the unit-test job installs `lua5.1` and promtool v3.5.0 and sets `ADHAR_REQUIRE_RULE_TOOLS=1`, so a missing tool fails instead of skipping |
| In-service scheduling (Q) | One contract suite against both engines; clustered-store tests with 2–3 contexts on one Postgres (AQ.1–AQ.7) | `adhar-kit-batch`, kit CI |
| Live (DO, production profile) | A1.4–A1.6, A1.8, A1.10; Mimir queries | manual with recorded evidence |
| Chaos (P3) | Kill mid-run in `test`, assert restart completes; feeds the scorecards | resilience suite |

---

## 18. Risks and open questions

| # | Risk | Likelihood / impact | Mitigation | Owner |
|---|---|---|---|---|
| R1 | Volcano not validated on Kubernetes 1.37 [S5][S6] | Medium / Medium | Disabled by default; canary on 1.37; production gate on v1.17 [S7]; native path is the product until then | platform — **gate passed by maintainer sign-off 2026-11-19**: on in production, v1.16.0 ran healthy on 1.37.2; move to v1.17 when it ships |
| R2 | API server memory (97%) and +CRDs | Medium / High | Measure (A2.8); JobFlow off; native path needs no CRDs beyond the XRD | platform |
| R3 | Autoscaler blind to gangs held at enqueue [S20] | High / High (P2) | PodGroup demand rule (PLAT-2.6) | platform |
| R4 | Two schedulers bind to the same nodes | Medium / Low–Medium | `PodFailed → RestartJob`; Count with backoff; P4 batch node group | platform |
| R5 | RustFS root credential handed to apps | Certain / High for multi-team buckets | PLAT-1.9 scoped users, else a recorded risk acceptance; template documents single-team use | platform — **accepted 2026-11-13**: the client can mint scoped users (`rc admin user add`, `policy create` / `attach`), but switching every Bucket consumer needs a live bucket test first. Recorded in `compositions/bucket/local-rustfs.yaml` (pinned by `TestBucketRootCredentialRiskIsRecordedWhereItIsTaken`) and `docs/BATCH.md`. **Narrowed 2026-11-29:** tenant namespaces now get the organisation's own RustFS user `org-<org>` (buckets `<org>.*`, `adhar-backups/<org>/`; verified on RustFS 1.0.1) through store `tenant-<org>`; only platform namespaces (`adhar-system`) still use the root credential, and `platform-object-storage` is removed. |
| R6 | Kyverno `matchConditions` propagation on 1.19 unverified (§10.3) | Medium / Medium | PLAT-1.1 test; fallback: `failurePolicy: Ignore` for the integrity policy with an audit alert | platform — **resolved 2026-11-14 by D18**: the flag is off and the two batch policies (plus the Volcano half of run integrity) are `Fail`, every other policy explicitly `Ignore`. Before that: **verified live 2026-11-14**: v1.19.0 propagates `matchConditions` (webhook `validate.kyverno.svc-ignore-finegrained-adhar-batch-run-integrity`), a forged `batch-trigger: schedule` run is denied, a faithful one admitted. The webhook is `Ignore`, not `Fail`, because the platform-wide `forceFailurePolicyIgnore` overrides the policy, so the fallback is what ships: `BatchRunAdmittedUnchecked` on `apiserver_admission_webhook_fail_open_count` (`core/adhar-batch/manifests/alerts.yaml`, pinned by `TestManualRunsAdmittedUncheckedRaiseAnAlert`). Fail closed needs that flag dropped, a platform-wide decision. |
| R7 | Spring Cloud AWS 4.x against RustFS unverified | Medium / Low | Spike KIT-1.5a; fallback: AWS SDK v2 S3 client wrapped in the kit | kit |
| R8 | Volcano policy precedence (exit code vs `PodFailed`) unverified | Medium / Medium | Canary test; reorder or split policies | platform |
| R9 | JVM-per-run start-up (≈154 s measured on a busy node) | Certain / Low–Medium | Cadence guidance; P3 AOT cache evaluation [S91] | kit |
| R10 | Spring Batch 6.1 changes (JDBC DAOs on `JdbcClient` [S63]) | Low / Low | The kit never instantiates DAOs directly | kit |
| R11 | Single-vendor or stalled subprojects (Volcano Global) [S23] | — | Not adopted | — |
| R12 | Quartz details the in-service engine leans on: the scheduled fire time after a `FIRE_ONCE_NOW` misfire, the `startTime` an interval `RESCHEDULE_NOW` misfire moves, the fire time a runtime `FIRE_NOW` misfire moves, the recovery trigger's original-fire-time key, DST handling that differs from Spring's cron | Medium / Medium | The kit never takes an identity from the fire time alone (`slotOf` on the trigger's own grid; `adhar.nominal` for `fireAt`; the stored identity for a resume); each is pinned by a clustered-store test (KIT-Q.3); converted cron expressions are checked slot by slot at start (KIT-Q.5). DST handling (decided 2026-11-22, replacing "fail"): a difference only at a clock change (Spring takes the earlier offset of a repeated local time, Quartz the later) WARNS once per expression, naming the zones, dates, fire times and remedies, and counts `adhar.batch.scheduler.cron.dst.differences` per zone; every other difference still fails the start (§5.20.6) | kit |
| R13 | Quartz stores calendars Java-serialised (`QRTZ_CALENDARS`) | Low / Medium | Re-registered from source at every start; fixed `serialVersionUID`; JDK-typed fields only; a deserialisation test against a stored BLOB (KIT-Q.4) | kit |
| R14 | D18 makes a Kyverno outage refuse people's runs and Volcano objects in team namespaces | Certain during an outage / Low | Intended (fail closed). Scheduled runs are unaffected; every other policy in the stack, and the eight `ClusterPolicy`s the `Policy` and `CompliancePolicy` compositions emit, keep failing open (explicit `Ignore`) | platform |
| R15 | The broker credential is not in environment namespaces. The `Queue` composition's own declare Job and every chunked run read Secret `rabbitmq` (key `rabbitmq-password`) in the XR's namespace, and nothing copies it there from `adhar-system`. Found while building D11 (2026-11-21) | Certain / High for chunked runs and every `Queue` XR | A chunked run's pods would sit in `CreateContainerConfigError`, and so does the Queue's Job. Fix in the Environment or Queue composition: an ExternalSecret from the `platform` ClusterSecretStore, as `root-creds` reaches `dev`/`test`/`prod`. Until then A4.19 cannot pass live | platform — **resolved 2026-11-21**: ClusterSecretStore `platform-messaging` (`security/external-secrets`, built like `platform-object-storage`: it serves `adhar.io/plane` workload/preview namespaces, and its ServiceAccount may `get` Secret `rabbitmq` in `adhar-system` and nothing else) projects the one key. Every `Queue` outside `adhar-system` composes ExternalSecret `<queue>-broker`, which its declare Job and the published `passwordSecret` name; a `Queue` in `adhar-system` reads `rabbitmq` in place. A chunked `BatchJob` composes its own `<job>-batch-broker` for `ADHAR_BATCH_CHUNKING_PASSWORD`, so it does not depend on how the Queue names its copy, and a Queue and a job of one name never compose the same object. Guarded by `broker_credential_test.go` |
| R16 | A `Queue` hands out the broker's `admin` credential, as a `Bucket` hands out RustFS's root (R5) | Certain / High for multi-team brokers | Per-queue RabbitMQ users and permissions minted by the Queue composition (vhost per team, or `configure/write/read` regexes per queue). Until then the template documents remote chunking as single-team, as the bucket option is | platform |

**Open questions** (decide before the phase that needs them):
1. Default `batchOperations` in prod: `team` (as proposed) or `none`? **Decided: `team` (D8, §15.1).**
2. The batch ceiling default: fractions of max allocatable (30% CPU / 20% memory), or a fixed per-profile value? **Decided: the fractions (D8).**
3. Is an organisation-wide calendar authored by the platform team or by each organisation's admins? (P3) **Decided: both. Platform calendars live in `core/adhar-batch`, team calendars in the team's overlays, and the namespace's calendar wins (D5).**
4. Should `adhar.batch` events include identifying parameter *values*, given masking? **Decided: yes, with `sensitive` values masked (D8).**
5. When Spring Batch 6.1 reaches GA with Boot 4.2, move the kit in the next minor release? Still open; not needed by any phase.

---

## 19. Drift (current tree vs this design and ADR-0028)

| Where | Today | Design | Fixed by |
|---|---|---|---|
| `README.md:218` | Lists "Armada – multi-cluster batch job scheduling"; no package exists | Volcano (ADR-0028) | PLAT-1.11 |
| `adhar-kit-batch` `BatchScheduler.java:116-139` | `run.id = currentTimeMillis`; lock released after an async launch | Nominal-time identity; lock held | KIT-0.7 |
| `BatchAutoConfiguration.java:67-72,185-204` | No ordering; `TaskExecutorJobLauncher` `@Primary` | Ordered; `JobOperator` only | KIT-0.2, 0.5 |
| `adhar-kit-batch/pom.xml` | Resourceless repository | JDBC + Flyway schema `batch` | KIT-0.4 |
| `adhar-kit-starter/pom.xml:151-155` | Batch pulled into every service | Optional | KIT-0.3 |
| `AdharJobExecutionListener` | Logs all parameters at INFO | Masked | KIT-0.6 |
| `xrd/apps.xrd.yaml:66` | No `batch` | `batch` | PLAT-1.3 |
| `compositions/project/local.yaml:743-830` | `pods-ready` would fail every batch app | Batch branch | PLAT-1.4 |
| `autoscaler/decision.go:667-685` | Drains nodes running Job pods | Honours safe-to-evict | PLAT-1.8 |
| `kube-prometheus` KSM args | No label allowlist | Allowlist for batch labels | PLAT-1.7 |
| §9.1 | Names the template `springboot-batch-job` | The template shipped as `springboot-batch-service` (`adhar-templates/templates/springboot-batch-service`), as `docs/BATCH.md` says; read §9.1's name as that | — |
| `docs/design/README.md` | Numbers design docs to match ADRs | This file was commissioned as `0025`; it pairs with ADR-0028. The index entry (and possibly a rename to `0028-batch-platform.md`) is left to the maintainer, since this change writes only two files. | PLAT-1.11 |

**Re-checked 2026-12-08.** Every code row above is fixed in the trees: `README.md` no longer lists Armada; the kit derives `run.id` from the nominal slot (no `currentTimeMillis` in `adhar-kit-batch/src/main`), runs a JDBC repository with a Flyway `batch` schema, and the starter declares `adhar-kit-batch` `<optional>true</optional>`; `apps.xrd.yaml` accepts `type: batch`; the project composition has a batch readiness branch; the autoscaler honours `safe-to-evict` (`batch_rules_test.go`); `kube-prometheus` sets `metricLabelsAllowlist`. The file keeps its `0025` name and pairs with ADR-0028 through the design index. New drift found on 2026-12-08: the `Makefile` comment above `e2e-batch-volcano` still says Volcano is "disabled in every shipped profile until the production gate"; it is on in production (§15, Phase 2 gate).

---

## 20. File inventory

```
adhar-kit
  adhar-kit-batch/pom.xml                                                     (edit)
  adhar-kit-batch/src/main/java/com/adhar/kit/batch/{BatchFacade,AdharBatchApplication}.java
  adhar-kit-batch/src/main/java/com/adhar/kit/batch/{annotation,params,runtime,repository,step,fault,partition,telemetry}/**   (new)
  adhar-kit-batch/src/main/java/com/adhar/kit/batch/{config,operator,scheduler,lock,listener,metrics,event,reader,writer,partitioner,retry}/**   (edit)
  adhar-kit-batch/src/main/resources/com/adhar/kit/batch/db/postgresql/V6_0_*.sql      (new)
  adhar-kit-metrics/**  (OTLP push)   adhar-kit-test-commons/**  (batch test support)   adhar-kit-starter/pom.xml
  adhar-kit-batch/src/main/java/com/adhar/kit/batch/{scheduler/quartz,calendar}/**              (new, Q)
  adhar-kit-batch/src/main/resources/com/adhar/kit/batch/db/postgresql/quartz/V2_5_2__quartz_tables.sql   (new, Q)
adhar
  platform/controlplane/configuration/xrd/batchjob.xrd.yaml                    (new)
  platform/controlplane/configuration/compositions/batchjob/{kubernetes.yaml,README.md}  (new)
  platform/controlplane/configuration/{xrd/apps.xrd.yaml, xrd/project.xrd.yaml}          (edit)
  platform/controlplane/configuration/compositions/{apps/argocd-multienv.yaml, project/local.yaml, env/local.yaml, team/local.yaml, bucket/local-rustfs.yaml}  (edit)
  platform/controlplane/configuration/rbac/local-compose-rbac.yaml             (edit)
  platform/stack/packages/core/{adhar-batch,volcano}/**                        (new)
  platform/stack/{adhar-appset-local,adhar-appset-production,adhar-appset-gitops}.yaml, environments/{local,prod}/config.yaml  (edit)
  platform/stack/packages/observability/kube-prometheus/{values.yaml,manifests/install.yaml}   (edit, generated)
  platform/stack/packages/security/adhar-policy-packs/manifests/soc2.yaml      (edit)
  platform/stack/packages/data/kafka-operator/manifests/events-bus.yaml       (edit, P3)
  platform/events/{taxonomy.go,CONTRACT.md}                                    (edit, P3)
  platform/controllers/autoscaler/{decision.go,decision_test.go,controller.go} (edit)
  platform/controllers/batch/**                                                (new, P3)
  platform/controllers/adharplatform/{batchjob_composition_test.go,batch_delivery_test.go,argocd_health_test.go}  (new/edit)
  hack/argocd/{values.yaml,values-ha.yaml} → platform/controllers/adharplatform/resources/argocd/install*.yaml  (edit, generated)
  hack/dashboards/build-app-dashboard.py                                       (edit)
  cmd/batch/**  (new; queues.go, gang.go P2; schedules.go Q)   cmd/main.go, cmd/apps/deploy.go  (edit)
  platform/stack/packages/core/adhar-batch/manifests/volcano/**                (new, P2)
  platform/stack/packages/core/volcano/manifests/root-queue.yaml.tmpl          (new, P2, D17)
  platform/stack/packages/security/kyverno/values.yaml                         (edit, P2, D18)
  config.schema.json, examples/config.yaml, platform/config/**, platform/providers/sizing.go   (edit, P2, D17)
  tests/e2e/batch/**  (new)   README.md, CLAUDE.md, docs/BATCH.md, docs/{design,adr}/README.md  (edit/new)
adhar-templates
  templates/springboot-batch-service/**  templates/springboot-batch-partitioned/**  (new)   catalog-info.yaml (edit)
  templates/springboot-web-service/**  (edit, Q: inServiceBatch)
adhar-console
  apps/console/app/server/{templates.ts,control-plane.ts}                      (edit)
  modules/develop/src/{data/batch-model.ts,data/batch.ts,views/batch.tsx,components/batch/**}   (new)
  modules/develop/src/{home.tsx,data/nav.ts}, packages/shell-ui/src/nav-tree.tsx (edit)
  modules/develop/src/{views/batch-queues.tsx,data/batch-queues*.ts,components/batch/gang.tsx} (P2, D23)
  modules/develop/src/{data/batch-schedules*.ts,components/batch/in-service-schedules.tsx} (Q)
  apps/console/{server.ts,app/server/batch-history.ts} (P3)
```

---

## 21. Sources

### External

Accessed 2026-11-03 unless marked **(11-04)**, which means accessed 2026-11-04. "(excerpt)" marks a claim read from a search-result summary rather than a fetched page; it is lower confidence.

| # | Source | URL |
|---|---|---|
| S1 | Volcano releases | https://github.com/volcano-sh/volcano/releases |
| S2 | Volcano v1.16.0 notes (NamespaceQueue alpha, fairshare, K8s 1.36) | https://github.com/volcano-sh/volcano/releases/tag/v1.16.0 |
| S3 | Volcano v1.15.0 notes (gang-aware preemption/reclaim alpha) | https://github.com/volcano-sh/volcano/releases/tag/v1.15.0 |
| S4 | Volcano v1.13.0 notes (Cron VolcanoJob) | https://github.com/volcano-sh/volcano/releases/tag/v1.13.0 |
| S5 | Volcano Kubernetes compatibility matrix | https://github.com/volcano-sh/volcano/blob/master/README.md#kubernetes-compatibility |
| S6 | Volcano PR #6129 "Upgrade Volcano to Kubernetes v1.37" | https://github.com/volcano-sh/volcano/pull/6129 |
| S7 | Volcano v1.17.0 roadmap, issue #6166 | https://github.com/volcano-sh/volcano/issues/6166 |
| S8 | Volcano Helm values | https://github.com/volcano-sh/volcano/blob/master/installer/helm/chart/volcano/values.yaml |
| S9 | Volcano webhooks template | https://github.com/volcano-sh/volcano/blob/master/installer/helm/chart/volcano/templates/webhooks.yaml |
| S10 | Volcano CRDs (sizes) | https://github.com/volcano-sh/volcano/tree/master/installer/helm/chart/volcano/crd/bases |
| S11 | Volcano development manifest (admission ClusterRole; no requests) | https://github.com/volcano-sh/volcano/blob/master/installer/volcano-development.yaml |
| S12 | Volcano batch API: JobSpec, TaskSpec, LifecyclePolicy, CronJobSpec **(also 11-04)** | https://github.com/volcano-sh/apis/blob/master/pkg/apis/batch/v1alpha1/job.go |
| S13 | Volcano bus actions and events | https://github.com/volcano-sh/apis/blob/master/pkg/apis/bus/v1alpha1/actions.go |
| S14 | Volcano docs: Queue | https://volcano.sh/en/docs/queue/ |
| S15 | Volcano docs: actions and plugins | https://volcano.sh/en/docs/plugins/ |
| S16 | Hierarchical queues on the capacity plugin | https://github.com/volcano-sh/volcano/blob/master/docs/design/hierarchical-queue-on-capacity-plugin.md |
| S17 | Volcano CronJob controller util | https://github.com/volcano-sh/volcano/blob/master/pkg/controllers/cronjob/cronjob_controller_util.go |
| S18 | Volcano feature gates | https://github.com/volcano-sh/volcano/blob/master/pkg/features/volcano_features.go |
| S19 | Volcano PodGroup controller; scheduling annotation keys | https://github.com/volcano-sh/volcano/blob/master/pkg/controllers/podgroup/pg_controller_handler.go ; https://github.com/volcano-sh/apis/blob/master/pkg/apis/scheduling/v1beta1/labels.go |
| S20 | Volcano job controller (pods after PodGroup leaves Pending) | https://github.com/volcano-sh/volcano/blob/master/pkg/controllers/job/job_controller_actions.go |
| S21 | Volcano `svc` and `env` plugins | https://github.com/volcano-sh/volcano/blob/master/pkg/controllers/job/plugins/env/env.go |
| S22 | Volcano scheduler metrics | https://github.com/volcano-sh/volcano/blob/master/docs/design/metrics.md |
| S23 | Volcano Global (alpha; last commit 2026-03-06) | https://github.com/volcano-sh/volcano-global |
| S26 | Kubernetes blog: Headlamp Volcano plugin (2026-06-25) | https://kubernetes.io/blog/2026/06/25/visual-context-volcano-headlamp-plugin/ |
| S28 | Karmada built-in Volcano Job interpreter | https://github.com/karmada-io/karmada/blob/master/pkg/resourceinterpreter/default/thirdparty/resourcecustomizations/batch.volcano.sh/v1alpha1/Job/customizations.yaml |
| S29 | Volcano job admission (queue must be a leaf) | https://github.com/volcano-sh/volcano/blob/master/pkg/webhooks/admission/jobs/validate/admit_job.go |
| S30 | `vcctl job suspend` issues `AbortJobAction` **(11-04)** | https://github.com/volcano-sh/volcano/blob/master/pkg/cli/job/suspend.go |
| S47 | Kubernetes v1.37 workload-aware scheduling (2026-09-08) | https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/ |
| S48 | Kubernetes PodGroup API (beta 1.37, off by default) | https://kubernetes.io/docs/concepts/workloads/podgroup-api/ |
| S49 | Kubernetes Jobs: pod failure policy (stable 1.31; ordered rules; `restartPolicy: Never`), `podReplacementPolicy` (`Failed` with a failure policy), backoffLimitPerIndex (stable 1.33), managedBy (stable 1.35), suspend (SIGTERM with grace; not counted toward completions; `startTime` reset), success policy (lingering pods terminated) **(also 11-04)** | https://kubernetes.io/docs/concepts/workloads/controllers/job/ |
| S50 | Kubernetes CronJob (timeZone, startingDeadlineSeconds, concurrencyPolicy, "approximately once", 52-character names) | https://kubernetes.io/docs/concepts/workloads/controllers/cron-jobs/ |
| S51 | KEP-4026, CronJob scheduled-timestamp annotation (v1.32+) (excerpt) | https://www.kubernetes.dev/resources/keps/4026/ |
| S52 | Pod priority and preemption (negative values; `preemptionPolicy: Never`) | https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/ |
| S53 | Termination messages (4096 bytes per container; 12 KiB total) **(11-04)** | https://kubernetes.io/docs/tasks/debug/debug-application/determine-reason-pod-failure/ |
| S54 | kube-state-metrics Job metrics **(11-04)** | https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/workload/job-metrics.md |
| S55 | kube-state-metrics CronJob metrics **(11-04)** | https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/workload/cronjob-metrics.md |
| S56 | kube-state-metrics Pod metrics **(11-04)** | https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/workload/pod-metrics.md |
| S57 | kube-state-metrics `--metric-labels-allowlist` (labels off by default) **(11-04)** | https://github.com/kubernetes/kube-state-metrics/blob/main/docs/developer/cli-arguments.md |
| S58 | kube-state-metrics custom-resource state (feature-frozen) **(11-04)** | https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/extend/customresourcestate-metrics.md |
| S60 | Kueue releases (v0.20.4, 2026-10-29) | https://github.com/kubernetes-sigs/kueue/releases |
| S61 | Spring Batch 6: what's new (`recover`, graceful shutdown, local chunking, JFR) | https://docs.spring.io/spring-batch/reference/whatsnew.html |
| S62 | Spring Batch 6.0 migration guide | https://github.com/spring-projects/spring-batch/wiki/Spring-Batch-6.0-Migration-Guide |
| S63 | Spring Batch 6.1 what's new (RC1) | https://docs.spring.io/spring-batch/reference/6.1/whatsnew.html |
| S64 | Spring blog: Batch 6.1.0-RC1 and 6.0.6 (2026-10-22) | https://spring.io/blog/2026/10/22/spring-batch-6 |
| S65 | Spring Batch scaling (remote chunking middleware; partitioning once-only) | https://docs.spring.io/spring-batch/reference/scalability.html |
| S66 | Spring Batch Integration, externalizing execution (6.0.6) **(also 11-04)** | https://docs.spring.io/spring-batch/reference/spring-batch-integration/externalizing-execution.html |
| S67 | Spring Batch restart (COMPLETED steps skipped) | https://docs.spring.io/spring-batch/reference/step/chunk-oriented-processing/restart.html |
| S68 | Spring Batch testing (JUnit 5) | https://docs.spring.io/spring-batch/reference/testing.html |
| S69 | Spring Boot reference: Spring Batch (stores, `spring.batch.*`) | https://docs.spring.io/spring-boot/reference/io/spring-batch.html |
| S70 | Spring Boot how-to: batch (restart needs the same parameters) | https://docs.spring.io/spring-boot/how-to/batch.html |
| S71 | Spring Boot 4.0 migration guide (in-memory batch by default) | https://github.com/spring-projects/spring-boot/wiki/Spring-Boot-4.0-Migration-Guide |
| S73 | Spring Boot metrics (OTLP export) | https://docs.spring.io/spring-boot/reference/actuator/metrics.html |
| S74 | Spring Boot: developing auto-configuration (conditions and ordering) | https://docs.spring.io/spring-boot/reference/features/developing-auto-configuration.html |
| S75 | Spring Boot graceful shutdown (`spring.lifecycle.timeout-per-shutdown-phase`; SmartLifecycle phases; 4.1.2) **(11-04)** | https://docs.spring.io/spring-boot/reference/web/graceful-shutdown.html |
| S76 | Maven Central `spring-boot-starter-batch-jdbc` | https://repo.maven.apache.org/maven2/org/springframework/boot/spring-boot-starter-batch-jdbc/ |
| S80 | Spring Integration JDBC message store (`JdbcChannelMessageStore`, `PostgresChannelMessageStoreQueryProvider`, `DELETE…RETURNING`; 7.1.1) **(11-04)** | https://docs.spring.io/spring-integration/reference/jdbc/message-store.html |
| S81 | Spring Cloud Data Flow end of open source (2025-04-21) | https://spring.io/blog/2025/04/21/spring-cloud-data-flow-commercial |
| S82 | Maven Central `spring-cloud-deployer-kubernetes` (2.9.5) | https://repo.maven.apache.org/maven2/org/springframework/cloud/spring-cloud-deployer-kubernetes/ |
| S83 | Maven Central `spring-cloud-task-core` | https://repo.maven.apache.org/maven2/org/springframework/cloud/spring-cloud-task-core/ |
| S84 | Spring blog: Spring Batch on Kubernetes (2021-01-27) | https://spring.io/blog/2021/01/27/spring-batch-on-kubernetes-efficient-batch-processing-at-scale |
| S85 | Spring Cloud AWS S3 starter (4.2.1) (compatibility: excerpt) | https://repo.maven.apache.org/maven2/io/awspring/cloud/spring-cloud-aws-starter-s3/ |
| S86 | Argo CD health (app health from immediate resources; not inherited; CronJob Degraded on failed last job) **(11-04)** | https://argo-cd.readthedocs.io/en/stable/operator-manual/health/ |
| S88 | Kargo promotion steps `argocd-update` / `argocd-wait` (excerpt) | https://docs.kargo.io/user-guide/reference-docs/promotion-steps/argocd-update |
| S89 | Kyverno autogen | https://kyverno.io/docs/policy-types/cluster-policy/autogen |
| S90 | Grafana Alloy `mimir.rules.kubernetes` **(11-04)** | https://grafana.com/docs/alloy/latest/reference/components/mimir/mimir.rules.kubernetes/ |
| S91 | OpenJDK 25 (JEP 514/515) | https://openjdk.org/projects/jdk/25/ |
| S94 | OpenCost API (label aggregation) (excerpt) | https://www.opencost.io/docs/integrations/api |
| S95 | BMC Control-M Automation API, what's new (SLA management, calendars, resources) | https://documents.bmc.com/supportu/controlm-saas/en-US/Documentation/API_What_s_New.htm |
| S96 | Broadcom AutoSys courses (box jobs, calendars, file watchers) (excerpt) | https://academy.broadcom.com/learning-paths/getting-started-with-autosys-job-creation |
| S97 | Apache Airflow 3.0 (backfill, DAG versioning) | https://airflow.apache.org/blog/airflow-three-point-oh-is-here/ |
| S98 | Volcano `go.mod` (k8s.io 1.36.1) | https://github.com/volcano-sh/volcano/blob/master/go.mod |
| S101 | Volcano dashboard README (port-forward access; ServiceAccount can patch the scheduler ConfigMap) | https://github.com/volcano-sh/dashboard |

The sources used only for the Volcano-versus-Armada comparison (S24, S25, S27, S31–S46, S99 and S100; the numbering is shared) are listed in [ADR-0028](../adr/0028-batch-scheduler.md#sources).

### Internal evidence

- **Live cluster**: read-only reads on 2026-11-03 of the DigitalOcean cluster at `64.227.182.201`:
  - `kubectl version`, `get nodes`, `top nodes`/`pods`, `describe nodes`;
  - `api-versions`/`api-resources`, `get crd`, `get priorityclass`, `get clusterpolicies`;
  - namespaces with quotas and LimitRanges, NetworkPolicies, CronJob-created Jobs, completed Job pod conditions, Secret existence (not values);
  - `explain job.spec`.

  The server did not answer on 2026-11-04.
- **adhar** at `6035928`: paths cited inline.
- **adhar-kit** at `910ee6a`: `adhar-kit-batch/**`, `adhar-kit-starter/{pom.xml,…/AdharFacade.java}`, `adhar-kit-metrics/pom.xml`, `adhar-kit-tracing/…/OtelEnvironmentPostProcessor.java`, `adhar-kit-test-commons/**`, `adhar-kit-logging/…/BatchJobLogger.java`.
- **Spring Batch 6.0.4 sources** (`~/.m2`): `JobOperator.java`, `SimpleJobOperator.java:189-201,417-457`, `ChunkOrientedStepBuilder.java`, `StepBuilder.java:99-113`, `JobExecutionShutdownHook.java`, `schema-postgresql.sql`, `migration/6.0/migration-postgresql.sql`.
- **adhar-templates** at `9c2c404`: `templates/{springboot-web-service,function-java-service}/**`, `catalog-info.yaml`.
- **adhar-console** at `9d9877c`: paths cited inline.
