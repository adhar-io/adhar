# `batchjob-kubernetes` — a `BatchJob` on Kubernetes, natively or on Volcano

The default composition for `BatchJob` (design
[0025](../../../../../docs/design/0025-batch-platform.md) §6.4 and §4; user guide
[docs/BATCH.md](../../../../../docs/BATCH.md)). Pipeline mode: `function-go-templating`
renders, `function-auto-ready` reads readiness. Everything it composes lands in the
XR's own namespace, composed directly — no provider-kubernetes, because nothing here
leaves the namespace. The native path is the permanent fallback; the Volcano path is
taken only where Volcano runs (see *Scheduler*).

## What one `BatchJob` becomes

| Object | Name | Composed when | Ready |
|---|---|---|---|
| ServiceAccount | `<name>-batch` | `serviceAccountName` is unset | once observed |
| Role + RoleBinding | `<name>-batch` | always | once observed (the Role also waits for the prerequisites) |
| ConfigMap, the **run template** | `<name>-run` | always | once observed |
| CronJob (batch/v1), resource `schedule-native` | `<name>` | `schedule.cron` is set, and the run is not a gang | once observed |
| CronJob (batch.volcano.sh/v1alpha1), resource `schedule-volcano` | `<name>` | `schedule.cron` is set, and the run is a gang (`mode: partitioned` or `chunked` on Volcano) | once observed |
| PrometheusRule | `<name>-batch` | `alerts.enabled` (default) | once observed |
| ConfigMap, the **calendar copy** | `<name>-calendar` | `schedule.calendar` names a calendar that resolves (or, while it does not, a copy made before exists and is kept) | once observed |
| ExternalSecret, resource `s3-credentials` | `<name>-s3` | `bucket` is set (D26) | once observed |
| ExternalSecret, resource `broker-credentials` | `<name>-batch-broker` | `mode: chunked` (R15): the broker's password through ClusterSecretStore `platform-messaging` | once observed |

Statusless kinds publish no `Ready` condition and `function-auto-ready` would hold
the XR unready forever because of one, so each carries
`gotemplating.fn.crossplane.io/ready: "True"` once its UID has been observed: the
XR is Ready on the second reconcile, never the first.

The run is one of three shapes, written as `kind` in the run template:

| `kind` | When | The run object |
|---|---|---|
| `Job` | `mode: single` | a batch/v1 Job. On Volcano only its pod changes: `schedulerName: volcano`, the annotation `scheduling.volcano.sh/queue-name: <leaf>`, and the class `adhar-batch-volcano` / `-critical`. The CronJob stays batch/v1. |
| `IndexedJob` | `mode: partitioned` or `chunked`, natively | a batch/v1 Job with `completionMode: Indexed`, `completions` = `parallelism` = workers + 1, `successPolicy` `succeededIndexes: "0"` (the manager finishing ends the run and the Job controller ends the workers), the same `podFailurePolicy`; `ADHAR_BATCH_ROLE=indexed` and `JOB_COMPLETION_INDEX` from the downward API, so index 0 is the manager. One pod template serves every index, so it takes the larger of the manager's and the workers' resources per axis. |
| `VolcanoJob` | `mode: partitioned` or `chunked` on Volcano | a batch.volcano.sh/v1alpha1 Job (§4.5): `queue` the leaf, `minAvailable` workers + 1 (all or nothing), `maxRetry`, `ttlSecondsAfterFinished`, `plugins: {env: []}`, TerminateJob on exit codes 2, 3, 4, 6, 7 then RestartJob on `PodEvicted`/`PodFailed`; tasks `manager` (1, CompleteJob on its TaskCompleted) and `worker` (N), each pod with `schedulerName: volcano`, `restartPolicy: Never`, its own `activeDeadlineSeconds` (a Volcano Job has none of its own) and `ADHAR_BATCH_ROLE=manager|worker`. The Job's labels (workload, environment, batch-job, scale-up) are the ones Volcano copies onto its PodGroup, which the node autoscaler reads. |

The run template and the CronJob's `jobTemplate` are the SAME object built by one
loop, differing only in `adhar.io/batch-trigger` and `ADHAR_BATCH_TRIGGER`, so a run
a person starts cannot drift from a run the clock starts. The Kyverno policy
`adhar-batch-run-integrity` (package `core/adhar-batch`) refuses a run that differs
from the template in anything but the fields §6.5 lets a client set; the defaults
the API server adds to a Job on its way in (`fieldRef.apiVersion`,
`onPodConditions[].status`, `schedulerName`) are therefore written out here too.

## Extra resources it reads

| Resource | Why |
|---|---|
| The XR's Namespace | `adhar.io/organisation|team|project|environment` decide where the job belongs. A BatchJob outside an environment namespace, or in `adhar-system`, is refused. |
| PriorityClass `adhar-batch` or `adhar-batch-critical` | Prerequisite of the native path: absent means `core/adhar-batch` is not installed → `PrerequisitesReady=False`, schedule suspended. |
| PriorityClass `adhar-batch-volcano` or `adhar-batch-volcano-critical` | Prerequisite of the Volcano path (DEC-1): absent, `auto` runs natively. |
| ConfigMap `adhar-system/adhar-batch-scheduler` | The scheduler descriptor (D7): `scheduler`, `gang`. See *Scheduler*. |
| CRDs `jobs.batch.volcano.sh`, `cronjobs.batch.volcano.sh`, `queues.scheduling.volcano.sh` | A descriptor without them is not Volcano: composing, or requiring, a kind the cluster does not serve fails the whole reconcile. |
| Queue `<organisation>-<team>-<tier>` | Asked for only where Volcano runs and the namespace has a tier: the leaf the run is bound to, its owner labels, its state and its `deserved` share (QueueFits). |
| Queue (platform.adhar.io) `<chunking.requestQueue>` and `<chunking.replyQueue>` in the XR's namespace (`mode: chunked` only) | D11: each must exist and publish its connection as `<queue>-queue`, else `PrerequisitesReady=False` (`ChunkQueueUnavailable`). |
| Bucket (platform.adhar.io) `<bucket>` in the XR's namespace (`bucket` only) | D26: it must exist and publish its connection as `<bucket>-bucket`, else `PrerequisitesReady=False` (`BucketUnavailable`). Its readiness is not required. |
| Service `adhar-system/openmetadata` (`lineage.enabled` without `lineage.url` only) | Absent is a warning on `status.message`: the lineage has no receiver. |
| ConfigMap `<schedule.calendar>` in the XR's namespace, then in `adhar-system` (D5) | The business calendar. The first one labelled `adhar.io/batch-calendar: "true"` with a non-empty `calendar.yaml` wins; none is `PrerequisitesReady=False` (`CalendarUnresolvable`), schedule suspended. Its content is the runner's to judge (an invalid file is exit 2): a template cannot parse YAML without failing the reconcile on a typo. `core/adhar-batch` ships `weekdays`. |
| ResourceQuota `<namespace>-quota` (`mode: partitioned` and `chunked` only) | The gang-fit refusal: every key of `spec.hard` it sets among `requests.cpu`, `limits.cpu`, `requests.memory`, `limits.memory`, `cpu`, `memory` and `pods`. |

## Every parameter and what it becomes

Defaults are the XRD's. "Run" means both the CronJob's `jobTemplate` and
`template.yaml` in the run template.

| Parameter | Becomes |
|---|---|
| `displayName` | Nothing on the cluster; the Console and `adhar batch list` show it. |
| `application` | Label `adhar.io/application` on every object and run pod (default: the XR's name), `OTEL_RESOURCE_ATTRIBUTES` `adhar.application`, alert label `adhar_application`. |
| `job` | `ADHAR_BATCH_JOB` on the run container. Required. |
| `image` | The run container's image. Kargo pins it per environment. Required. |
| `imagePullSecrets` | `spec.template.spec.imagePullSecrets` of the run (default `[harbor-dockercfg]`; `[]` names none). |
| `mode` | The run's shape: `single` (a Job), `partitioned` (an Indexed Job natively, a Volcano gang on Volcano) or `chunked` (Phase 4, D11: remote chunking in exactly the partitioned shape — same kinds, roles, policies and quota check — with `ADHAR_BATCH_DISTRIBUTION=chunked` and `ADHAR_BATCH_CHUNKING_TIMEOUT` instead of the partition channel; never `ADHAR_BATCH_MODE`). Deferred at closure (design 0025 §15.2): `status.message` warns "remote chunking needs a kit with KIT-4.1; this kit refuses the run with exit 2 unsupported-distribution" on a chunked job. |
| `workers` | `partitioned` and `chunked` only: the workers besides the manager — `completions`/`parallelism` − 1 of the Indexed Job, the `worker` task's `replicas` and `minAvailable` − 1 of the gang. Counted in the quota check. |
| `gridSize` | `ADHAR_BATCH_PARTITION_GRIDSIZE` (`adhar.batch.partition.grid-size`) on every pod of a partitioned run; default 4 × `workers`. With `ADHAR_BATCH_PARTITION_TRANSPORT=jdbc` and `ADHAR_BATCH_PARTITION_TIMEOUT` (the deadline less five minutes, or half the deadline when that is shorter). Refused with `mode: chunked` (the XRD's rule), which has no partitions. |
| `chunking` | `mode: chunked` only, and required there (the XRD's rules both ways): the two RabbitMQ `Queue` XRs (`compositions/queue`) in the job's namespace that carry the chunks. Both are read as extra resources; one that does not exist, or publishes its connection under another name than `<queue>-queue`, is `PrerequisitesReady=False` (`ChunkQueueUnavailable`), schedule suspended. Readiness is not required: the Queue composition's Secret is statusless and never reports Ready. |
| `chunking.requestQueue` | `envFrom` `{prefix: ADHAR_BATCH_CHUNKING_REQUESTS_, secretRef: <requestQueue>-queue}` on every pod of the run (manager and workers alike): `…_host`, `_port`, `_vhost`, `_queue`, `_deadLetterQueue`, `_username` (and `_exchange`/`_routingKey` when the Queue binds one); the manager sends chunks there. Plus `ADHAR_BATCH_CHUNKING_PASSWORD` from Secret `<name>-batch-broker`, key `rabbitmq-password`: the one connection value the Queue's Secret only references (`passwordSecret`/`passwordKey`), which is key `rabbitmq-password` of Secret `rabbitmq` in adhar-system. R15 (resolved 2026-11-21): the job projects that key beside itself with ExternalSecret `<name>-batch-broker` through ClusterSecretStore `platform-messaging` (which serves `adhar.io/plane` workload/preview namespaces and can read Secret `rabbitmq` only), as it projects the organisation's object-store keys as `<name>-s3`. It does not read the request Queue's own `<queue>-broker` copy, so it depends on nothing about how the Queue composition names that copy, and the `-batch-` keeps a Queue and a BatchJob of one name from composing the same ExternalSecret (Crossplane adopts no object another XR controls; ESO refuses a target another ExternalSecret owns). A BatchJob is refused in adhar-system, so there is no in-place case. |
| `chunking.replyQueue` | `envFrom` `{prefix: ADHAR_BATCH_CHUNKING_REPLIES_, secretRef: <replyQueue>-queue}`, the same keys; the workers answer there. Must differ from `requestQueue`. |
| `scheduler` | `status.scheduler` (and `status.queue` on Volcano). `kubernetes` is native; `auto` is Volcano where the descriptor names it, its CRDs are served, the leaf queue is the team's and open and the Volcano class exists (and, for a gang, the descriptor does not say `gang: "false"`), native otherwise; `volcano` without all of that is `PrerequisitesReady=False` (reason `SchedulerUnavailable`, `QueueUnavailable` or `PriorityClassMissing`), schedule suspended. |
| `schedule` | A CronJob exists at all. Absent: on-demand only, `ScheduleReady` reason `OnDemand`. |
| `schedule.cron` | `CronJob.spec.schedule`. Firing more often than every 10 minutes is accepted and reported on `Placement` (a JVM start per run). |
| `schedule.timeZone` | `CronJob.spec.timeZone` and `ADHAR_BATCH_TIME_ZONE`. |
| `schedule.startingDeadlineSeconds` | `CronJob.spec.startingDeadlineSeconds` (the misfire window). |
| `schedule.concurrencyPolicy` | `CronJob.spec.concurrencyPolicy`. `Replace` is refused. |
| `schedule.suspend` | `CronJob.spec.suspend` (OR'd with the hold and with missing prerequisites); `ScheduleReady` reason `SuspendedInGit`. |
| `schedule.calendar` | D5: the calendar copied into ConfigMap `<name>-calendar` (annotation `adhar.io/batch-calendar-source: <namespace>/<name>`, no calendar label of its own), mounted read-only on every run pod as volume `calendar` at `/etc/adhar/batch/calendar` (`optional: true`: a calendar that never resolved has no copy, and a run started from the template anyway finds no file and exits 2 rather than sitting in FailedMount until its deadline), and `ADHAR_BATCH_CALENDAR=/etc/adhar/batch/calendar/calendar.yaml`; `status.calendar` names the source. On a day that is not a business day the runner exits 0 `skipped` (reason `calendar`) for the triggers `schedule`, `dependency` and `backfill`. |
| `parameters` | `parameters.json` in the run template, every default written out so a client needs no schema. `source: schedule` and `identifying` are what the runner and the run name (§8.3, `naming: v1`) read. |
| `resources` | The run container's `resources`. |
| `resources.cpu` | `requests.cpu`. |
| `resources.memory` | `requests.memory` AND `limits.memory`: a run overcommitted on memory is the one the kernel kills. |
| `resources.cpuLimit` | `limits.cpu` on every pod. Unset, `limits.cpu` is the pod's CPU request: an environment's LimitRange defaults a missing CPU limit to 500m and its ResourceQuota counts `limits.cpu`, so a pod with no limit and a 1-CPU request is rejected when the Job controller creates it. A `cpuLimit` below a CPU request is refused. |
| `resources.workerCpu` | A partitioned run's worker `requests.cpu`; default `resources.cpu`, which then sizes the manager alone. |
| `resources.workerMemory` | A partitioned run's worker `requests.memory` and `limits.memory`; default `resources.memory`. |
| `resources.tmpSize` | `sizeLimit` of the `tmp` emptyDir mounted at `/tmp`. |
| `jvm` | What the Paketo memory calculator reserves before any heap. |
| `jvm.threads` | `BPL_JVM_THREAD_COUNT`. |
| `jvm.codeCache` | `-XX:ReservedCodeCacheSize=<codeCache>` in `JAVA_TOOL_OPTIONS`. |
| `jvm.options` | Appended to `JAVA_TOOL_OPTIONS`. |
| `retry` | How Kubernetes retries a run. |
| `retry.maxRetry` | The gang's `maxRetry`: how often Volcano restarts the whole gang (RestartJob) before the run is Failed. |
| `retry.backoffLimit` | `Job.spec.backoffLimit` (the native shapes). Counts only exit codes the failure policy does not fail outright (1, 5, a kill); 2, 3, 4, 6 and 7 are `FailJob` (§5.7). |
| `timeouts` | The two clocks of a run; grace must be shorter than the deadline (refused otherwise). |
| `timeouts.activeDeadlineSeconds` | `Job.spec.activeDeadlineSeconds`, the hard stop; also the default of `sla.maxDuration`. |
| `timeouts.terminationGracePeriodSeconds` | `terminationGracePeriodSeconds` of the run pod; `ADHAR_BATCH_SHUTDOWN_TIMEOUT` is 30 s less (never under 10 s), so the runner records STOPPED before the kubelet kills it. |
| `history` | What stays behind after a run. |
| `history.successfulJobsHistoryLimit` | `CronJob.spec.successfulJobsHistoryLimit`. |
| `history.failedJobsHistoryLimit` | `CronJob.spec.failedJobsHistoryLimit`. |
| `history.ttlSecondsAfterFinished` | `Job.spec.ttlSecondsAfterFinished` on every run, however it started. |
| `priority` | `priorityClassName`: `standard` → `adhar-batch`, `critical` → `adhar-batch-critical`, neither of which preempts anything; on Volcano `adhar-batch-volcano` / `adhar-batch-volcano-critical`, with which Volcano reclaims and preempts among batch only (DEC-1; kube-scheduler never schedules those pods). `critical` outside a `prod` namespace is refused. |
| `disruption` | `avoid` (default) annotates the run pod `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`, which the node autoscaler honours; `allow` leaves the annotation off. |
| `scaleUp` | Label `adhar.io/scale-up: "true"` on the run pod, which lets a Pending run buy a node. Outside `prod` it is refused. |
| `database` | Where Spring Batch keeps its JobRepository. Required. |
| `database.secretRef` | `SPRING_DATASOURCE_URL|USERNAME|PASSWORD` from that Secret's `jdbc-uri`, `username`, `password`. |
| `database.schema` | `ADHAR_BATCH_REPOSITORY_SCHEMA`. |
| `bucket` | D26: a `Bucket` XR in the job's namespace, read as an extra resource; absent, or publishing its connection as another Secret than `<bucket>-bucket`, is `PrerequisitesReady=False` (`BucketUnavailable`), schedule suspended. Every run pod (each role, both triggers) gets `ADHAR_S3_ENDPOINT`, `ADHAR_S3_REGION` and `ADHAR_S3_BUCKET` from Secret `<bucket>-bucket` (keys `endpoint`, `region`, `bucket`), and `ADHAR_S3_ACCESS_KEY` / `ADHAR_S3_SECRET_KEY` from Secret `<name>-s3`: an ExternalSecret composed beside the job that projects the ORGANISATION's object-store keys (`s3AccessKey`, `s3SecretKey` of `tenant-<org>-delivery`) through the organisation's own ClusterSecretStore `tenant-<org>` (2026-11-29; the organisation is read from the namespace's labels). That identity reaches only buckets `<org>.*` and `adhar-backups/<org>/`. A job in `adhar-system` reads `root-creds` through the platform-only `platform` store instead (R5, platform namespaces only). The kit's `AdharS3EnvironmentPostProcessor` turns the five into Spring Cloud AWS's settings; an `env` entry starting `ADHAR_S3_` beside `bucket` is refused. |
| `env` | Extra env on the run container. The caller wins over the platform's defaults, except `OTEL_RESOURCE_ATTRIBUTES`, which is merged (the platform's attributes come last). Names the runner owns (`ADHAR_BATCH_*`, `POD_*`, `NODE_NAME`, `ADHAR_ENVIRONMENT`, the datasource) are refused. |
| `envFrom` | The run container's `envFrom`, verbatim (a `Bucket` Secret, for example), followed by a chunked run's two Queue entries. A `prefix` that can produce an `ADHAR_BATCH_*` name, or `OPENLINEAGE_*` while lineage is on, is refused, as the same names in `env` are. |
| `lineage` | OpenLineage, opt-in (D11): the client's own variables on every run pod, after the platform's env. A user `env` entry named `OPENLINEAGE_*` is refused while it is enabled. Lineage is advisory: a receiver that is missing is a warning in `status.message`, never a refusal. Deferred at closure (design 0025 §15.2): `status.message` warns "lineage emission is not in the kit; no events are sent" while it is enabled. |
| `lineage.enabled` | `true` adds `OPENLINEAGE_URL`, `OPENLINEAGE_ENDPOINT` (when known) and `OPENLINEAGE_NAMESPACE` = `adhar/<organisation>/<team>[/<project>]/<environment>` from the namespace's labels. Without `url` the composition also reads Service `adhar-system/openmetadata` and warns when it is absent (open-metadata is opt-in in every profile). |
| `lineage.url` | `OPENLINEAGE_URL`; unset, the platform's OpenMetadata, `http://openmetadata.adhar-system.svc.cluster.local:8585`. |
| `lineage.endpoint` | `OPENLINEAGE_ENDPOINT`; unset, `/api/v1/openlineage/lineage` (OpenMetadata's OpenLineage receiver; the client's own default `/api/v1/lineage` is OpenMetadata's NATIVE lineage API and refuses an OpenLineage event) when `url` is unset, and nothing (the client's default) when it is set. |
| `lineage.credentialsSecretRef` | `OPENLINEAGE_API_KEY` from that Secret's `key` (default `token`; for OpenMetadata a bot JWT with `EditLineage`), `optional: true`: a missing Secret sends unauthenticated events, it never keeps a run from starting. |
| `serviceAccountName` | The run pod's ServiceAccount instead of the composed `<name>-batch`, which is then not composed. The RoleBinding still grants it the runner's Role. |
| `sla` | Alert thresholds, not a hard stop. |
| `sla.maxDuration` | Threshold of `BatchRunTooLong`, in seconds; defaults to `timeouts.activeDeadlineSeconds`. |
| `sla.finishBy` | Nothing composed: the batch observer reads it from the BatchJob (§11.4) and emits `deadline.endangered` / `deadline.missed`. |
| `sla.timeZone` | The zone of `sla.finishBy` (observer); default `schedule.timeZone`, else UTC. |
| `alerts` | The PrometheusRule. |
| `alerts.enabled` | `false` composes no PrometheusRule. |
| `alerts.staleAfter` | Threshold of `BatchNoRecentSuccess`. |
| `alerts.severity` | Label `severity` on every alert; `auto` is `critical` in `prod`, `warning` elsewhere. |
| `dependsOn` | Nothing composed: the batch observer starts a `dependency` run once every listed job has succeeded (for the same business date unless `sameBusinessDate: false`, §12). Naming the job itself is refused, and so is any dependency of a job with no business-date parameter for the observer to set (`businessDate`, else a `date` the schedule supplies), because the date is the dependency run's identity. |
| `retention` | D4, the JobRepository's housekeeping, done by the runner after a completed run. |
| `retention.days` | `ADHAR_BATCH_RETENTION_DAYS` on every run (default 90). Not client-settable: the integrity policy compares it. |
| `retention.keepLast` | `ADHAR_BATCH_RETENTION_KEEP_LAST` on every run (default 30). |
| `smoke` | D6: the Project composition's test-environment verification runs `<name>-smoke-<sha7>` through `adhar batch run --smoke` (metric `<name>-smoke-run`). Nothing is composed here. |
| `smoke.parameters` | The smoke run's values; a name the job does not declare in `parameters` is refused, and so is a set the CLI would refuse (below). |
| `organisation` | Never needed: the namespace's label decides. A value that disagrees is ignored and reported on `Placement` (reason `ParameterOverridden`). |
| `team` | As `organisation`. |
| `project` | As `organisation`. |
| `environment` | As `organisation`. |

Always set, with no parameter: the labels `adhar.io/workload: batch`,
`adhar.io/batch-job: <name>`, `adhar.io/batch-role: single`, `adhar.io/component: app`
(Alloy derives the log stream's component from it) and `adhar.io/plane: workload`;
`restartPolicy: Never`, `enableServiceLinks: false`, `runAsNonRoot`, `RuntimeDefault`
seccomp, all capabilities dropped; `parallelism: 1`, `completions: 1`,
`podReplacementPolicy: Failed` and the `podFailurePolicy` of §5.7 (a
`DisruptionTarget` is ignored, exit codes 2, 3, 4, 6 and 7 fail the Job); the env
`ADHAR_BATCH_NAME`, `ADHAR_BATCH_ROLE`, `ADHAR_BATCH_TRIGGER`, `ADHAR_BATCH_PARAMS`
(`"{}"` until a client sets it), `ADHAR_BATCH_RETENTION_DAYS` and `_KEEP_LAST` (their
defaults when `retention` is unset), `ADHAR_BATCH_K8S_JOB` and `ADHAR_BATCH_ACTOR` (field
refs), `POD_NAME`, `POD_UID`, `NODE_NAME`, `ADHAR_ENVIRONMENT`, and OTLP to Alloy
(`OTEL_EXPORTER_OTLP_ENDPOINT`, `http/protobuf`, `OTEL_METRICS_EXPORTER=otlp`).

## Refusals

Each is `fail` with a readable message on `Synced=False`, instead of a definition
that is accepted and breaks at run time in the middle of a night:

- the name is not a DNS-1035 label of at most 40 characters (CronJob names are at
  most 52 and every run name adds a suffix);
- the namespace is `adhar-system` or carries no `adhar.io/environment` label;
- `priority: critical` or `scaleUp: true` outside `prod`;
- `schedule.concurrencyPolicy: Replace`;
- `timeouts.terminationGracePeriodSeconds` not shorter than `activeDeadlineSeconds`;
- `job`, `image` or `database.secretRef` missing;
- an `env` name the runner owns (including `JOB_COMPLETION_INDEX`);
- `resources.cpuLimit` below a CPU request (`cpu`, or `workerCpu` when partitioned):
  the API server rejects such a pod, and only once the Job controller creates it;
- `mode: chunked` without both `chunking` Queues, or with the same Queue twice (the XRD
  refuses both first);
- an `env` name `OPENLINEAGE_*` while `lineage.enabled` sets them;
- an `envFrom` `prefix` that can produce an `ADHAR_BATCH_*` name (one starting
  `ADHAR_BATCH_`, or one `ADHAR_BATCH_` starts with, such as `ADHAR_`), or an
  `OPENLINEAGE_*` name while `lineage.enabled`: a Secret key `MODE` under `ADHAR_BATCH_`
  is `ADHAR_BATCH_MODE`, which a partitioned or chunked run must never carry, and the
  template is what Kyverno holds every run to;
- `mode: partitioned` or `chunked` whose pods together need more than the namespace's
  ResourceQuota `<namespace>-quota` allows on ANY key it sets (`requests.cpu`,
  `limits.cpu`, `requests.memory`, `limits.memory`, bare `cpu`/`memory`, `pods`): a
  gang that could never start (its leaf admits it, its pods are created and the last
  are forbidden, holding the rest of the quota), or an Indexed Job that would start
  only some workers;
- `smoke.parameters` naming a parameter the job does not declare;
- `dependsOn` naming the job itself, or on a job with no business-date parameter
  (`businessDate`, else a `date` the schedule supplies) for the observer to set;
- a run the platform starts that the CLI and the observer would refuse: the smoke
  run (only `smoke.parameters`) or a dependency run (only the business date), when
  another parameter is required with no default, is schedule-supplied and not a date,
  or is given a value outside `allowed` or not of its `type`
  (`TestPlatformStartedRunsOnlyUseParametersTheyCanFill`).

`TestBatchJobRefusals` pins every message.

## Conditions and status

| Condition | Meaning |
|---|---|
| `PrerequisitesReady` | `Met` (naming the calendar's source when there is one), or `PriorityClassMissing` / `SchedulerUnavailable` / `QueueUnavailable` / `CalendarUnresolvable` / `ChunkQueueUnavailable` with the schedule suspended. Argo CD reports `False` as Degraded. |
| `QueueFits` | DEC-3, a warning (Argo CD does not read it): `NativeScheduler`; `Fits` (the leaf); `LeafQueueUnavailable` — the leaf is missing (Volcano refused a prod leaf the batch ceiling cannot admit), another team's, closed, or the namespace has no tier, so `auto` runs natively instead of being denied; `ExceedsCapability` — a run larger than the leaf's `capability` in any dimension, which Volcano never admits (its PodGroup stays `Pending` and `BatchGangQueueRejected` fires); checked first, on every tier; `ExceedsDeserved` — a prod run larger than the leaf's `deserved` in every dimension it declares, which starts only on idle room and can never reclaim. Also appended to `status.message`. |
| `SchedulerSwitch` | `Settled`, or `WaitingForRuns` while a schedule's kind switch waits for the run in flight (see *Scheduler*). |
| `TemplateReady` | `Published` once `<name>-run` is observed. |
| `ScheduleReady` | `OnDemand`, `Scheduled`, `Held`, `SuspendedInGit`, `Creating`, `SwitchPending` or `PrerequisitesMissing`. |
| `Held` | `True`/`OnHold` while the XR carries `adhar.io/batch-hold`. |
| `Placement` | Where the job runs and why; `ParameterOverridden` when a placement parameter disagreed with the namespace; carries the cadence note. |

`status.scheduler`, `queue` (on Volcano), `runTemplate`, `cronJob`, `calendar`, `lastScheduleTime`,
`lastSuccessfulTime` and `activeRuns` are copied from the resolved values and the
observed CronJob; `status.held.{reason,since}` from the annotation; `status.message`
is the one-line summary the CLI prints.

## The hold

Operators set `adhar.io/batch-hold: "<reason>"` on the BatchJob (`adhar batch hold`,
the Console, or `kubectl annotate`); the composition sets `CronJob.spec.suspend`. Argo
CD does not revert it, because the annotation is not in Git and Argo CD compares only
the fields it applies under server-side apply. Kyverno (`adhar-batch-hold-only`) lets
anyone but Argo CD and Crossplane change ONLY that annotation.

## Scheduler

`kubernetes` is native. `auto` runs on Volcano when ALL of these hold, and natively
otherwise — so removing Volcano (its descriptor) leaves every BatchJob running with no
edit, a partitioned job degrading to the Indexed Job (A2.10):

1. the descriptor `ConfigMap adhar-system/adhar-batch-scheduler` exists and names
   `scheduler: volcano` (D7);
2. Volcano's Job, CronJob and Queue CRDs are served;
3. the namespace's leaf `<adhar.io/organisation>-<adhar.io/team>-<adhar.io/tier>` exists,
   is labelled as this team's and is not Closed/Closing — the same leaf
   `adhar-batch-queue-binding` computes, so a run is never composed onto a queue Kyverno
   would deny (DEC-8: the tier, not the environment's name);
4. the class `adhar-batch-volcano(-critical)` exists;
5. for a gang, the descriptor does not say `gang: "false"`.

`volcano` insists: if any fails, `PrerequisitesReady=False` names it and the schedule is
suspended. When the queue is the reason, `QueueFits=False` says so either way (DEC-3).

**Switching kind.** In single mode a switch only changes the pod template. In
partitioned mode it changes the schedule's KIND (`schedule-native` ↔ `schedule-volcano`),
and Crossplane deleting a CronJob cascades to its runs. So while the old CronJob reports
a run in flight (`status.active`) the switch waits: the old object is composed as
observed with `suspend: true`, the new one is not composed, `SchedulerSwitch=False`
(`WaitingForRuns`) and `ScheduleReady=False` (`SwitchPending`) name the run. Once it has
finished the switch happens. Holding the job first (`adhar batch hold`) keeps the clock
from starting another run in between — hold → switch → release (§6.4). A Volcano
CronJob is kept only while its CRD is served.

**Alerts on the gang path.** A Volcano Job is invisible to kube-state-metrics' Job
series, so a gang's `BatchRunFailed`, `BatchNoRecentSuccess` (composed only while the
schedule is not suspended — Volcano publishes no suspension series) and the per-job
P2 alerts `BatchGangPending` (PodGroup `Inqueue` for 30 m: admitted, no room) and
`BatchGangQueueRejected` (PodGroup `Pending` for 30 m: the queue has not admitted it)
read the `kube_volcano_*` custom-resource-state series of `observability/kube-prometheus`
(`custom-resource-state.yaml`). `BatchRunTooLong` reads the pods; `BatchRunStuckPending`
and `BatchRunOOMKilled` are pod-based on every path. There is no `BatchScheduleMissed`
for a Volcano CronJob, which publishes no next-schedule time.

**The kit's side of the contract** (KIT-2.x): `ADHAR_BATCH_ROLE` is `single`, `indexed`,
`manager` or `worker`; a gang pod's `ADHAR_BATCH_K8S_JOB` is its `volcano.sh/job-name`
label (a Volcano Job, whose owner lookup is `batch.volcano.sh/v1alpha1`); the partition
channel is `ADHAR_BATCH_PARTITION_{TRANSPORT,GRIDSIZE,TIMEOUT}`; a chunked run (KIT-4.x) has
`ADHAR_BATCH_DISTRIBUTION=chunked`, `ADHAR_BATCH_CHUNKING_TIMEOUT`, `ADHAR_BATCH_CHUNKING_PASSWORD`
and the two prefixed Queue Secrets instead (design 0025 §5.11). There is deliberately
no `ADHAR_BATCH_MODE`: Spring would bind it to `adhar.batch.mode`
(`auto|kubernetes|embedded`).

## Tests

`batchjob_composition_test.go`: the refusals, the ready annotations, the hold, the
alerts, template ↔ CronJob equality, the exit-code failure policy, and a real
`crossplane render` of the fixtures in `testdata/batchjob/`.
`volcano_composition_test.go`: the scheduler resolution, each shape, the switch, QueueFits,
the quota check, the gang alerts against the stack's series, Crossplane's grants, a golden
render per branch (`testdata/batchjob-volcano/golden-*.yaml`; `ADHAR_UPDATE_GOLDEN=1`
rewrites them) and a real `crossplane render` of every branch.
`volcano_composition_capability_test.go`: QueueFits `ExceedsCapability`.
`calendar_composition_test.go`: the calendar lookup order, copy, mount and env, the kept
copy while a source is gone, retention on every run, the Phase-3 refusals, and a real
`crossplane render` of a calendar job; `smoke_gate_test.go`: the Project composition's
smoke metric.
`chunked_composition_test.go`: mode chunked on both paths, the Queue prerequisites,
lineage, the XRD's rules on a real API server
(envtest), golden renders (`testdata/batchjob-chunked/golden-*.yaml`) and a real
`crossplane render`.
`broker_credential_test.go` (R15): the broker's password projected beside every Queue and
every chunked job through `platform-messaging`, the password contract with the Queue
composition, no render reading Secret `rabbitmq` outside adhar-system, one credential per
object, the store's Role limited to `rabbitmq`, and a real `crossplane render` of a Queue.
`volcano_composition_quota_test.go`: the gang fit on every quota key, the CPU limit on every
run pod and its refusal, and (opt-in, `ADHAR_LIVE_DRY_RUN=1`) a server dry run of the run
pods against an environment's LimitRange.
`TestBatchJobCompositionReadmeMapsEveryParameter` keeps this file and the XRD in step
both ways.
