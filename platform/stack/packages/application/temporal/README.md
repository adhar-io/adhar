# temporal — the durable workflow engine

Temporal **1.32.2** (chart `temporalio/temporal` 1.8.0, UI 2.58.1) beside Argo
Workflows. Design: [docs/design/0029](../../../../../docs/design/0029-temporal-durable-workflows.md);
decision: [ADR-0029](../../../../../docs/adr/0029-temporal-alongside-argo-workflows.md).
Disabled in both profiles until T1 acceptance (D-30); local stays opt-in (Q-6).

Pins chosen on 2026-12-02 under D-38 (newest release at least 14 days old):
server 1.32.2 (2026-11-02), chart 1.8.0 (2026-11-03), UI 2.58.1 (2026-11-06);
the T0 load generator uses Go SDK v1.51.0 (2026-11-10; v1.52.0 is eligible from
2026-12-08).

## Layout

| Path | What |
|---|---|
| `values.yaml` | the only place a chart knob changes |
| `generate-manifests.sh` | `helm template` + post-render + **assertions on the rendered config** (refuses a run whose output does not say what `values.yaml` asks for) |
| `manifests/base/` | generated: server (5 services) and web UI |
| `manifests/platform/schema-job.yaml` | generated: schema setup/update, Argo CD Sync hook, wave −2 |
| `manifests/platform/*` | Database, archive bucket + scoped user, TLS, Keycloak clients, SSO gate + route, descriptor, network policy, metrics, rules, admission (P5, P6) |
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
- **Restore** of `temporal-db` (barman, `s3://adhar-backups/cnpg/temporal-db`)
  rewinds EVERY tenant (§5.4): activities completed after the restore point run
  again, decisions made after it are lost while their request objects keep a final
  status. Treat it as a platform event (drill: T6-12).

## Purge (destroys histories)

Disabling the element keeps the Database, its credential, the archive bucket and
its credential, and the descriptor (INV-T11). To remove everything: deprecate
every namespace, then delete `Database/temporal-db` (barman backups stay),
`Bucket/temporal-archive`, `ConfigMap/adhar-temporal` and the two credential
ExternalSecrets.
