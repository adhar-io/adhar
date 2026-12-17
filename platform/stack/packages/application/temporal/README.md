# temporal — the durable workflow engine

Temporal **1.32.3** (chart `temporalio/temporal` 1.9.0, UI 2.59.0) beside Argo
Workflows. Design: [docs/design/0029](../../../../../docs/design/0029-temporal-durable-workflows.md);
decision: [ADR-0029](../../../../../docs/adr/0029-temporal-alongside-argo-workflows.md).
Disabled in both profiles until T1 acceptance (D-30); local stays opt-in (Q-6).

Pins chosen on 2026-12-02 under D-38 (newest release at least 14 days old):
server 1.32.2 (2026-11-02), chart 1.8.0 (2026-11-03), UI 2.58.1 (2026-11-06).
Re-checked 2026-12-17: server 1.32.3 / chart 1.9.0 (2026-12-08) adopted under
D-38's security exemption (1.32.3 is a security release), UI 2.59.0
(2026-12-03, the newest at least 14 days old; 2.61.0 is eligible 2026-12-30);
the T0 load generator uses Go SDK v1.51.0 (2026-11-10; v1.52.0 is eligible from
2026-12-08).

## Layout

| Path | What |
|---|---|
| `values.yaml` | the only place a chart knob changes |
| `generate-manifests.sh` | `helm template` + post-render + **assertions on the rendered config** (refuses a run whose output does not say what `values.yaml` asks for) |
| `manifests/base/` | generated: server (5 services) and web UI |
| `manifests/platform/schema-job.yaml` | generated: schema setup/update, Argo CD Sync hook, wave −2 |
| `manifests/platform/*` | Database, archive bucket + scoped user, TLS, Keycloak clients, SSO gate + route, descriptor, network policy, metrics, rules, admission (P5, P6), tenancy sweeper, token-size check |
| `manifests/ha/` | the HA profile (T6-5): `../platform` plus two replicas, a node spread and a PodDisruptionBudget for each server service (UI stays at one); for the production element |
| `policy-tests/` | `make policy-test` fixtures for P5 and P6 |

Sync order: credentials −6 → Database, Bucket −5 → TLS −4 → archive user Job −3
→ schema Job −2 → server 0 → UI secrets 4 → UI, SSO gate 5 → route, descriptor,
monitor, rules 6 → policies 8.

## Things that cannot change after the first install

- **`numHistoryShards: 128`.** Measured against 512 in T0 (V-6): 512 holds ~0.8 GiB
  in the history service idle (128: ~0.1 GiB) and buys nothing at this platform's
  scale. Changing it later means a new database and a migration.
- **The archival URI** `s3://temporal-archive` is fixed on every namespace when it is
  created (F-10). Every namespace is created with it, archival on or off.

## Identity

Temporal authorises on the JWT claim `permissions` (`<namespace>:<read|write|admin>`),
audience `temporal`, keys from the in-cluster realm only. The realm wiring is the
`temporal` block of `security/keycloak/manifests/keycloak-config.yaml`, which runs
while `ConfigMap/adhar-temporal` exists: client `temporal` (holds the roles),
client scope `temporal`, `temporal-system:read` for platform-admin/-engineer/-viewer
(never platform-developer), the console's token exchange, and the provisioner
(`temporal-system:admin`, secret in `Secret/temporal-provisioner`, never in
`keycloak-clients`). **No human holds write or admin anywhere.**

The native UI (`https://temporal.<host>`) is staff only: an oauth2-proxy admits the
three platform groups and injects nothing; the UI signs the person in itself and
refuses writes (`TEMPORAL_DISABLE_WRITE_ACTIONS`, enforced by the UI server: 405).

## Upgrades

One minor at a time (the generator refuses a skip); patches may be skipped. Never
below 1.32.0 (CVE-2026-87858). The schema Job (wave −2) migrates before the server
pods roll (wave 0). Security releases are adopted within 14 days (R-9): bump
`APP_VERSION`, the chart pin and its sha256 in the generator, regenerate, review
the diff, push.

## Operations

- **Certificate rotation** is automatic: cert-manager renews, the server re-reads
  the files every minute (`global.tls.refreshInterval`; without it the server
  served the old certificate indefinitely — V-13).
- **Namespace lifecycle** (T1): created by the `TemporalNamespace` composition's
  provisioner; a deleted project's namespaces are deprecated and their roles
  removed by the sweeper. Deprecation does NOT stop new runs (V-14) — revocation is
  the role removal. The CLI has no deprecate flag; it is `UpdateNamespace` with
  `state: NAMESPACE_STATE_DEPRECATED` (HTTP `POST /api/v1/namespaces/<ns>/update`).
- **Break-glass**: a platform admin mints a provisioner token
  (`client_credentials`, client `temporal-provisioner`, secret in
  `Secret/temporal-provisioner`) and uses the `temporal` CLI against
  `temporal-frontend.adhar-system.svc:7233` with the CA from
  `Secret/temporal-frontend-ca`. Every call is attributed (principal propagation).
- **Interpreter client secrets rotate monthly** (T6-13):
  `security/adhar-credential-rotation/manifests/temporal-client-rotation.yaml`
  writes `clientSecretNext`/`clientSecretPrevious`, waits for kubelet, then
  `clientSecret`; the keycloak tenancy reconciler moves the client within five
  minutes, and the interpreter tries all three values plus the last that worked on
  each refresh, so nothing restarts. It may touch only the Secrets each
  TemporalNamespace grants it by name. Worker (`DurableWorker`) secrets are not
  rotated yet: their client is the team's code, which must re-read the secret per
  token first.
- **Token size** (R-6): `manifests/platform/token-size.yaml` rebuilds every
  person's `permissions` claim hourly from the TemporalNamespace XRs and
  `ConfigMap/keycloak-directory` (the tenancy reconciler's mapping) and fails its
  Job when a token is estimated over `MAX_TOKEN_BYTES` (8 KiB, a stand-in until the
  console → frontend limit is measured) or its inputs cannot be read;
  `TemporalTokenSizeCheckFailing` fires after 3 hours without a pass. The Job log's
  `OVER:` lines name the people.
- **Restore** of `temporal-db` (barman, `s3://adhar-backups/cnpg/temporal-db`)
  rewinds EVERY tenant (§5.4): activities completed after the restore point run
  again, decisions made after it are lost while their request objects keep a final
  status. Treat it as a platform event: the runbook and the drill that proves it
  are [below](#point-in-time-restore-runbook-and-drill-t6-12).

## Point-in-time restore: runbook and drill (T6-12)

**Status: drill run 2026-12-10 on a scratch AWS compute cluster (production
profile, two-instance `temporal-db`, platform v0.1.83) for the database half;
the interpreter half waits for a release** (see "Drill results" below). Steps
marked (drill) were run as written or corrected by the drill.

What a restore rewinds and what it does not:

| Thing | After restoring to time T | What to do |
|---|---|---|
| Executions, timers, signals, Updates (`temporal`), visibility (`temporal_visibility`) | as at T | — |
| Activities that completed after T | run again. A step Job is named from run, node and attempt (`d-<hash>`), so one that still exists is adopted with its result; one already gone (TTL 1 h after it finished) is re-created and the step **executes a second time** | steps must be idempotent (§7.3); tell the teams whose runs crossed T |
| Argo delegations after T | adopted by name (`da-<hash>`) while the Workflow exists, else submitted again | as above |
| `DurableRun` objects accepted after T | their workflow no longer exists: the watcher's wait ends in `NotFound` and the object settles `Done` / `Failed` with that message, never re-started (`TestARunLostToARestoreSettlesAsFailed`) | re-create the request if the run is still wanted |
| `DurableApproval` / `DurableRunAction` settled after T | the decision or action is lost from the history, the object keeps its final status, and the watcher does **not** re-apply a settled request (`TestCodeApprovalRedeliveryIsHarmless`) | the run waits again at its approval node; the approver (or an operator, as them) creates a new request |
| Schedules created, changed or deleted after T | as at T | the interpreter's reconcile loop restores every declared schedule within a minute of its next wake |
| Temporal namespaces of `TemporalNamespace`s created after T | missing (the provisioner Job is hash-named and ran once) | delete that provisioner Job: the composition re-creates it and it re-provisions |
| Keycloak roles, Kubernetes objects, archives in `temporal-archive`, external side effects | current, not rewound | — |

Runbook (operator holds cluster-admin; nothing here is GitOps-driven, so record
every command):

1. **Freeze.** (drill) Add a deny sync window for the `temporal` Application to
   its AppProject (`default`): `kubectl -n adhar-system patch appproject default
   --type merge -p '{"spec":{"syncWindows":[{"kind":"deny","schedule":"* * * * *",
   "duration":"24h","applications":["temporal"],"manualSync":true}]}}'`. Do NOT
   edit the Application's `syncPolicy`: the ApplicationSet controller regenerates
   it. Annotate `Database/temporal-db` `crossplane.io/paused=true`, so Crossplane
   does not re-compose the Cluster while it is gone.
2. **Back up the present.** (drill: 2 s) A `Backup` object for `temporal-db`
   (`method: barmanObjectStore`); wait for `completed`. It is the way back if T
   was wrong.
3. **Stop the writers.** (drill) Scale `temporal-frontend`,
   `temporal-internal-frontend`, `temporal-history`, `temporal-matching` and
   `temporal-worker` to zero BY NAME — `app.kubernetes.io/name=temporal` also
   selects Airbyte's own `airbyte-temporal` — and every `interp-*` Deployment
   (pause its KEDA `ScaledObject` with `autoscaling.keda.sh/paused-replicas: "0"`).
   DurableWorkers retry their pollers and need nothing.
4. **Recover.** (drill) Set `spec.parameters.restore` on the paused XR —
   `{targetTime: "<T, RFC 3339>", serverName: temporal-db-r<n>}`, plus
   `fromServerName: temporal-db-r<n-1>` after an earlier restore — then delete
   the Cluster (`kubectl delete cluster.postgresql.cnpg.io temporal-db`) and
   remove the pause annotation: Crossplane re-creates it with
   `bootstrap.recovery` from the archive and archives the new timeline to
   `serverName` (CNPG refuses a non-empty path). Do not re-create the Cluster by
   hand: unpaused, the composition re-applies `bootstrap.initdb` beside a
   hand-set recovery, CNPG refuses two bootstrap methods, and the XR stays
   `Synced=False` (the drill's finding; the `restore` parameter exists because
   of it, from the release after v0.1.83). Put the same `restore` block into
   `manifests/platform/db.yaml` in Git before step 5 lifts the window, and keep
   it: Argo CD would remove it, and the archiver would go back to the old path.
5. **Restart.** (drill) Wait for the Cluster to be healthy, scale the five
   server Deployments back to their replicas (2 each in production), wait for
   `temporal operator cluster health` = SERVING, unpause the ScaledObjects,
   scale the interpreters back, remove the sync window.
6. **Repair.** For every `TemporalNamespace` created after T, delete its
   provisioner Job (`-l app.kubernetes.io/component=temporal-provisioner`).
   List the requests settled after T (`status.settledAt`) for the teams.

**Drill results (2026-12-10, database half).** A base backup, then T, with
marker executions in `dev` and `dev.adhar` (admin-tools pod using the
provisioner's credential): `t612-before` started 7 s before T and signalled 7 s
after it, `t612-after` started 5 s after T. After recovery to T:
`t612-before` is Running with only its two pre-T events (the signal is gone),
`t612-after` is `workflow not found`, `t612-before-canvas` is intact, and
visibility lists exactly what existed at T. CNPG recovery took 1 min 52 s
(two instances, 10Gi); Temporal was unavailable 225 s from stopping the
writers to SERVING. The restored cluster is on timeline 2 and archives to
`temporal-db-r1`. The rendered `restore` Cluster passes CNPG's admission webhook
as an update of the restored one (server-side dry-run). **Not yet run** —
they need an interpreter from the release after v0.1.83: step-Job adoption and
re-execution, an approval waiting again, a `DurableRun` accepted after T
settling Failed, schedules re-declared, and step 6.

The drill on a scratch cluster checks, with numbers in this README:
a run with a step that finished between T and the restore re-adopts its Job
(Job younger than 1 h) and re-executes one older than 1 h; an approval decided
after T is waiting again and its `DurableApproval` is untouched; a `DurableRun`
accepted after T settles `Failed` (not found); a schedule declared after T exists
again within one minute of the interpreter waking; a `TemporalNamespace` created
after T is usable after step 6; total downtime of steps 3–5.

## Purge (destroys histories)

Disabling the element keeps the Database, its credential, the archive bucket and
its credential, and the descriptor (INV-T11). To remove everything: deprecate
every namespace, then delete `Database/temporal-db` (barman backups stay),
`Bucket/temporal-archive`, `ConfigMap/adhar-temporal` and the two credential
ExternalSecrets.
