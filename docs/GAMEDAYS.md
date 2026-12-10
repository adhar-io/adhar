# Game days

A **game day** is a planned, time-boxed chaos experiment with a hypothesis: "if
one checkout pod dies, checkout keeps answering and is back to full strength
within a minute". The platform runs it in one of your project's environments,
watches the hypothesis while it runs, stops it the moment it hurts more than
planned, and writes a report your scorecard reads.

This page is the user guide and the **contract** the console and the CLI
share. The design is [docs/design/0026](design/0026-workflows-and-gamedays.md)
§8; workflows in general are [docs/WORKFLOWS.md](WORKFLOWS.md).

Game days need the `litmus` and `argo-workflows` packages. Both are on in the
production profile and off locally (enable them from the Marketplace).

## In five commands

```bash
adhar gameday templates                                   # what you can start from
adhar gameday plan new first-game-day checkout-basics \
  --app checkout --env test > plan.yaml                   # a plan from a template
adhar gameday plan apply -f plan.yaml -n shop             # the platform validates it
adhar gameday plan show checkout-basics -n shop           # validation, estimate, target
adhar gameday run checkout-basics -n shop --wait          # start it and wait for the verdict
```

While it runs: `adhar gameday status RUN`, `adhar gameday approve RUN` (a
checkpoint), `adhar gameday abort RUN --reason "…"`.

## Concepts

| Thing | What it is | Where it lives |
|---|---|---|
| `GameDay` (a **plan**) | the experiment: environment, steady state, abort conditions, stages of faults, checkpoints, recovery | your project's home namespace (`platform.adhar.io/v1alpha1`, [`examples/gameday.yaml`](../examples/gameday.yaml)) |
| WorkflowTemplate `gameday-<plan>` | the plan compiled into steps; written ONLY by Crossplane | the home namespace |
| CronWorkflow `gameday-<plan>` | a recurring program (unattended, non-production plans with `schedule.cron`) | the home namespace |
| Workflow (a **run**) | one execution | the home namespace |
| ChaosEngine | one fault of one stage | `adhar-system` |
| ConfigMap `gameday-results-<plan>` | the last ten reports | the **target environment** namespace |

## The plan

The full schema is `platform/controlplane/configuration/xrd/gameday.xrd.yaml`.
The fields that matter most:

| Field | Meaning |
|---|---|
| `environment` | `dev`, `test` or `prod` — an environment of THIS project; the platform finds its namespace |
| `mode` | `attended` (default; checkpoints, people in the room) or `unattended` (no checkpoints; may recur) |
| `dryRun` | run every step except the injection |
| `steadyState.holdFor`, `steadyState.slis[]` | what "healthy" means, and how long it must hold before anything is broken. SLI kinds: `http-availability`, `http-latency-p95`, `ready-replicas`, `promql` |
| `abortWhen[]` | stop the run: an SLI below/above a value `for` a while, a firing alert of a severity, a deploy during the run, a checkpoint timeout |
| `load[]` | a constant-rate request generator during the faults (`rate: 20/s`, `path`) |
| `stages[]` | in order; each has `faults[]` (scenario + `app` / `database` / `batchJob`, `mode` one/percent/all, `duration`, `params` = the fault's knobs, `expect.recoveryWithin`), an optional `checkpoint` and `onHypothesisFailure` (`stop`, `ask`, `continue`) |
| `recovery` | `between` stages and `steadyStateFor` after the last |
| `schedule.cron[]`, `program` | a recurring program (see [Programs](#programs)) |
| `runbooks`, `dashboards`, `actionItems` | carried into the report |

### What the platform checks before anything runs

The composition validates every plan and writes the result to
`status.validation` (`level` block / confirm / warn, `path`, `message`) and the
`PlanValid` condition. **A blocked plan renders no WorkflowTemplate**, so it
cannot be run at all. It blocks when:

- the namespace is not a project's home, or the environment is not one of that
  project's (same project and organisation labels);
- the catalogue is missing, a scenario is unknown or a node fault, a `params`
  key is not a knob of that fault, a `database` / `batchJob` target is missing;
- a fault is longer than 10 minutes, or the whole plan is estimated longer than
  `maxRunMinutes` (status `estimatedDuration`);
- an attended plan has `schedule.cron`, or an unattended one has checkpoints;
- it is a production plan that does not meet [Production](#production).

It warns when the safety lever is engaged, there is no `abortWhen`, no owner,
or the plan is a dry run; high-blast scenarios need a confirmation in the
console.

## Running

`adhar gameday run PLAN` creates a Workflow from `gameday-<plan>` **as you**:
your Kubernetes rights in the home namespace decide whether you may. The run's
steps run as the project's `adhar-gameday` ServiceAccount. Flags: `--wait`
(block until the verdict; exit code 0 passed, 1 failed/aborted), `--timeout`,
`--allow-failure`, `--out DIR` (write the report), `--parent ns/name` (used by
the `run-gameday` step, below).

Each run takes the Argo mutex `chaos-<environment namespace>`: two game days on
one environment queue, they never overlap.

### The run graph

```
guard (daemon) ─► preflight ─► [checkpoint] ─► stage 1 faults (+ load) ─► stage 1 recover ─► … ─► finalize: revert ─► collect
```

- **guard** heartbeats and watches `abortWhen` every few seconds; on a breach it
  stops the run's engines and Stops the Workflow (never Terminate: the revert is
  the exit handler).
- **preflight** refuses unless: the lever is released, no blackout covers the
  environment, the chaos lock `adhar-chaos-lock` is free, no critical alert
  fires there, every SLI held for `holdFor`, and each target has its minimum
  replicas.
- **checkpoint** suspends and asks a person (`adhar gameday approve RUN`, or
  `--abort`). An unanswered checkpoint **aborts** when it times out.
- A later stage runs only if the earlier one passed, or a person said proceed.

### Steps

The step library is the ClusterWorkflowTemplate `adhar-gameday-steps`. Every
step runs `adhar gameday step <name>` from the platform image; this is its
contract.

| Step | Outputs (`/tmp/out/<name>`) | Exit codes |
|---|---|---|
| `guard` | — (readiness `:8080/ready` once its first check passed) | 0 stopped cleanly · 1 aborted the run · 2 error |
| `preflight` | `targets` (JSON), `preflight` (JSON checks) | 0 pass · 1 refused, reason on stderr · 2 error |
| `checkpoint` (suspend) | `decision` (`proceed`/`abort`, default `abort`), `note`, `approver` | — |
| `fault` | `verdict` (Pass/Fail/Error), `probeSuccess`, `engine`, `startedAt`, `endedAt` | 0 / 1 refused (no fresh guard, lever) / 2 |
| `load` | `summary` (JSON), `thresholdsPassed` | 0 / 2 |
| `recover` | `verdict`, `recoverySeconds` | 0 / 2 |
| `revert` | `leftovers` (JSON) | 0 / 2 — idempotent |
| `collect` | `report` (JSON), `verdict`, `score` | 0 / 2 |
| `run-gameday` | `report`, `verdict` — starts a plan from another workflow and waits | 0 / 1 / 2 |

Environment every step reads: `ADHAR_GAMEDAY_PLAN`, `ADHAR_GAMEDAY_RUN`,
`ADHAR_GAMEDAY_RUN_UID`, `ADHAR_GAMEDAY_NAMESPACE`, `ADHAR_GAMEDAY_DRY_RUN`,
`ADHAR_EVENTS_BRIDGE_URL`, `ADHAR_GAMEDAY_PROMETHEUS_URL`. The plan snapshot
the steps run from is the template's `plan` argument, enum-locked to the
rendered value (`platform/gameday/testdata/snapshot-example.json`).

### From another workflow

The palette's game-day node is `adhar-gameday-steps/run-gameday` with
`plan`, `namespace`, `timeout` and `allow-failure`: it runs
`adhar gameday run PLAN --wait --parent <workflow>` so a release pipeline can
gate on a game day. Its report records the parent workflow.

<a id="catalogue"></a>

## The catalogue

ConfigMap `adhar-system/adhar-gameday-catalogue` (from
`application/litmus/manifests/gameday-catalogue.yaml`) is the single source of
truth for what a plan may ask for. Two keys:

- `catalogue.json` — `{version, scenarios[], faults[]}`. A **scenario**
  (`id`, `title`, `family`, `fault`, `blast` low/medium/high, `hypothesis`,
  `rationale`, `seconds`, `env`, `target` app/database/batchjob, `nodeLevel`,
  `minReplicas`, `probe`) is what a plan names. A **fault** (`id`, `family`,
  `label`, `blast`, `blurb`, `node`, `knobs[] {env, label, default, hint}`) is
  an installed Litmus experiment; `params` may set only its knobs.
- `planTemplates.json` — `{version, templates[]}`: `id`, `title`, `type`,
  `description`, `needs` (app/database/batchJob) and partial `parameters` with
  `$APP`, `$DATABASE`, `$BATCHJOB` placeholders. `adhar gameday plan new` and
  the console's "new from template" fill them in.

Templates shipped: `first-game-day`, `dependency-failures`,
`network-resilience`, `database-failover` (kills the CNPG primary;
`cnpg.io/cluster=<db>,cnpg.io/instanceRole=primary`), `batch-restartability`
(kills a `BatchJob` worker mid-run; `adhar.io/batch-job=<name>`) and
`monthly-resilience` (an unattended program).

## Safety

Every layer below acts on its own; none depends on another being alive.

| Layer | What stops chaos | How fast |
|---|---|---|
| Probe | Litmus fails the fault when the steady-state probe fails (attended plans stop the fault) | seconds |
| Guard | an `abortWhen` breach, a critical alert, a deploy, a checkpoint timeout | ≤ 5 s + revert |
| Person | `adhar gameday abort RUN --reason …` (reason required), the console's Abort | seconds |
| [Safety lever](#the-safety-lever) | everything, everywhere | ≤ 60 s |
| Deadline + [sweeper](#the-sweeper) | `activeDeadlineSeconds` (estimate + checkpoints + 10 min), stranded engines | minutes |

Every fault is also bounded by its own `TOTAL_CHAOS_DURATION`, which Litmus
enforces without Argo.

**Admission** (Kyverno, `application/litmus/manifests/policies.yaml`):

- `adhar-chaosengine-guardrails` (#8): a ChaosEngine from anyone but platform
  staff runs exactly one installed fault, as `k8s-chaos-admin`, with no image,
  secret, sidecar or command override, only HTTP/Prometheus probes, no
  reserved env (`TARGETS`, `APP_*`, `TARGET_NODE(S)`, `NODE_LABEL`,
  `LIB_IMAGE*`, `SOCKET_PATH`, `CONTAINER_RUNTIME`, `CHAOS_NAMESPACE`), no
  node fault, and a game-day or resilience label. It is refused while the
  lever is engaged (starting engines only — stopping one is always allowed).
  **Tenancy:** a project's `adhar-gameday` account may aim only at an
  environment namespace of the same project and organisation, labelled with
  the application, and at production only while production game days are
  allowed. Fail-open (`failurePolicy: Ignore`, the platform default) —
  RBAC on `adhar-system` and the steps' own checks still hold during a
  Kyverno outage.
- `adhar-gameday-templates-crossplane-only` (#9): a WorkflowTemplate or
  CronWorkflow labelled `adhar.io/gameday-plan` is written only by Crossplane.
  Change the plan, not its template.

**Identity.** Steps run as `<home>/adhar-gameday`, bound by the Project
composition to Role `adhar-system/adhar-gameday-engines` (chaosengines,
chaosresults, chaosexperiments, and `get` on the two ConfigMaps) and to its
environments. Nobody's game day reaches another project.

### The safety lever

ConfigMap `adhar-system/adhar-chaos-settings`:

| Key | Default | Meaning |
|---|---|---|
| `safetyLever` | `released` | `engaged` stops every game day. **Missing or unreadable reads as engaged.** |
| `reason`, `by`, `at` | — | why, who, when (set by the console/CLI) |
| `allowProductionGameDays` | `false` | see [Production](#production) |
| `maxRunMinutes` | `240` | the longest plan the composition renders |
| `maxConcurrentGameDays` | `3` | preflight refuses beyond this many active runs |
| `blackouts` | `[]` | JSON `[{start, end, reason, environments[]}]`; invalid JSON is a blackout |

```bash
adhar gameday safety                         # status
adhar gameday safety engage --reason "INC-42 in progress"
adhar gameday safety release --reason "INC-42 resolved"
```

Engaged: every guard aborts its run, preflight and fault refuse, Kyverno denies
new engines, the sweeper stops every game-day engine and Stops every running
game-day Workflow, and the resilience runner skips chaos.

### The sweeper

The adhar controller manager polls every 30 s (`platform/controllers/chaos`):

- lever engaged → `engineState: stop` on every active `adhar.io/chaos-gameday`
  engine and `shutdown: Stop` (with `adhar.io/abort-reason`) on every running
  game-day Workflow;
- otherwise → stops **stranded** engines only: their run is gone or finished,
  or they outlived `TOTAL_CHAOS_DURATION` + 5 minutes.

It emits `io.adhar.resilience.fault.reverted` (`by: sweeper|lever`) and the
counter `adhar_chaos_sweeper_stopped_total{kind, by}`. The alert
`GameDayStrandedFaultStopped` (warning) fires when it had to stop a stranded
fault in the last 10 minutes: something that should have reverted it did not
— read the run's report and the event. A failed read of the settings is NOT
treated as engaged (a struggling API server must not stop every game day); the
next tick decides.

### One chaos actor per environment

A run holds Lease `adhar-chaos-lock` (holder `gameday/<home>/<run>`) in the
environment it is breaking. While it is fresh, the hourly resilience runner
**skips** that application (recorded under `.skipped` in
`adhar-resilience-results`; its previous evidence stands) and a promotion gate
**waits** up to `chaos_lock_wait_seconds` (20 minutes) and then **fails
closed** with `environment <ns> under game day <run>`. It never passes silently
and never injects into a game day.

## Production

Off by default (decision D-14). A production plan renders only when **all** of
these hold:

1. `adhar-chaos-settings` `allowProductionGameDays: "true"`;
2. a platform approver set `status.productionApproved {by, at, generation}`
   with `generation` equal to the plan's current `metadata.generation` — any
   edit needs a new approval (the composition never writes the approval, it
   only carries it);
3. the plan is `attended`, has `abortWhen`, has no `schedule.cron`, and every
   stage after the first has a checkpoint.

The project's `adhar-gameday` account also needs its rights in the production
namespace from the Project composition; without them the run's preflight is
refused by RBAC. Kyverno refuses its engines there unless production game days
are allowed.

## Programs

An unattended, non-production plan with `schedule.cron` (and optionally
`schedule.timezone`, `program`) becomes CronWorkflow `gameday-<plan>`:
`concurrencyPolicy: Forbid`, `startingDeadlineSeconds: 600`, and it stops
itself after three failed runs (`stopStrategy`). Each run is labelled
`adhar.io/gameday-program`, so the console groups a program's history.

## Drafting a plan from an incident

```bash
adhar gameday draft --from-incident postmortem.md --app checkout --env test checkout-from-inc42
```

The platform model (through agentgateway, `ADHAR_AI_ENDPOINT`) proposes a plan.
The CLI keeps only catalogue scenarios, at most three stages of two faults,
forces `mode: attended`, `dryRun: true` and never `prod`, and stamps
`adhar.io/drafted-by`, `adhar.io/draft` and `adhar.io/from-incident`. **A draft
is written to a file and never run**; you review it and `plan apply` it.

<a id="results"></a>

## The report

`collect` writes the report and updates ConfigMap
`gameday-results-<plan>` in the **environment** namespace (labels
`adhar.io/gameday-results: "true"`, `adhar.io/gameday-plan`,
`adhar.io/project`, `adhar.io/environment`):

- `latest.json` — the newest report;
- `history.json` — the last 10 reports, oldest first; a retried `collect`
  replaces its run's entry rather than adding one.

Report fields (`platform/gameday/report.go`, golden:
`platform/gameday/testdata/report-golden.json`): `run`, `plan`, `project`,
`organisation`, `team`, `environment`, `namespace`, `program`, `generation`,
`dryRun`, `verdict` (Passed / Failed / Aborted / Error), `score` (0–100),
`scoreParts[] {name, weight, value, applies, why}`, `startedAt`, `finishedAt`,
`reason`, `parent`, `stages[] {name, verdict, recoverySeconds}`,
`faults[] {stage, index, scenario, fault, app, blast, engine, verdict,
probeSuccess, recoverySeconds, recoveryWithin, startedAt, endedAt}`,
`checkpoints[] {stage, decision, approver, note}`, `leftovers[]`. A report is
capped at 64 KiB.

**Verdict.** Aborted wins; then Failed if any hypothesis broke; then Error if a
fault produced no verdict (or none ran); else Passed.

**Score.** Hypotheses 40 (weighted by blast), detection 20 (expected alerts
fired, no unexpected critical one), recovery 20 (within `recoveryWithin`), SLO
impact 10, process 10 (the console's, at finalize). Parts that do not apply
are left out and the rest are renormalised.

The scorecard's resilience signals read these ConfigMaps; the console's report
page reads them and freezes the finalized report.

## Events

On the `adhar.resilience` topic ([platform/events/CONTRACT.md](../platform/events/CONTRACT.md)),
subject `gameday/<home>/<plan>/<run>` unless noted:

| Type | Emitted by | Data |
|---|---|---|
| `io.adhar.resilience.gameday.started` | preflight | `run, plan, environment, namespace, dryRun` |
| `io.adhar.resilience.fault.injected` | fault | `run, engine, scenario, fault, app, namespace` |
| `io.adhar.resilience.fault.reverted` | recover (`by: recover`), sweeper (`by: sweeper|lever`, subject `<env-ns>/<engine>`) | `run, stage, recoverySeconds` / `scenario, app, engine, reason` |
| `io.adhar.resilience.gameday.aborted` | guard, abort, collect | `run, plan, reason` / the report |
| `io.adhar.resilience.gameday.completed` | collect | the report |
| `io.adhar.resilience.report.finalized` | collect | the report |
| `…gameday.scheduled`, `…checkpoint.requested/decided`, `…safetylever.engaged/released` | the console | — |

## Parity fixtures

The console and the platform build the same objects from the same input:

- `platform/gameday/testdata/gameday-engines/*.json` — `{name, input, engine}`:
  the console's ad-hoc ChaosEngine (`NewChaosEngine` → `engineManifest`),
  generated from `platform/gameday/adhoc.go` and compared byte for byte by the
  console (`gamedays/data/parity_test.ts`);
- `platform/gameday/testdata/snapshot-example.json`, `engine-golden.yaml`,
  `report-golden.json` — a plan's snapshot, its first engine and its report.

Regenerate with `ADHAR_UPDATE_GOLDEN=1 go test ./platform/gameday/` and copy
the engine fixtures into the console.
