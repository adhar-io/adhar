# Low-Level Design — Data lakehouse on Apache Iceberg

Detailed design for [ADR-0020](../adr/0020-iceberg-data-lakehouse.md). This is the single, authoritative design document for the lakehouse: the table contract, the platform-operated Iceberg REST catalog (the integration keystone — **built**, inside the RustFS object store), how the shipped data packages (RustFS, Trino, Dagster, OpenMetadata, CNPG) wire to it, the tenant self-service API (`Table`, `Bucket`), day-2 maintenance, milestones, risks, and tests down to file and manifest level. Status tracking lives in the [Roadmap](../ROADMAP.md) (Phase 3/4).

## 0. Context recap

ADR-0020 makes **Apache Iceberg the platform's table format** — the data analogue of the Gateway API routing contract and the OTel telemetry contract. Storage is the platform object store over the S3 API (RustFS adhar-controlplane, native S3/GCS/Blob in cloud — the same seam as observability, ADR-0010). The interoperability point is **one platform-operated Iceberg REST catalog**: every engine (Trino, PyIceberg, Spark, Flink) speaks the same REST protocol, so a table written by one engine is immediately, safely readable by the rest. Engines are pluggable consumers; ad-hoc per-team Hive metastores are rejected. Maintenance (compaction, snapshot expiry, orphan cleanup) is platform-owned day-2 (CronOperations, ADR-0005/0021), not per-team homework.

The decisive as-built change from the original design: the catalog is **not a separate service backed by CNPG**. RustFS — the platform's primary S3 store, which replaced MinIO — ships **S3 Tables**, an Iceberg REST catalog and maintenance engine *inside* the object store. Enabling the warehouse is one admin call; there is no catalog Deployment, no catalog database, and no second credential.

**What exists today:**

| Component | State | Path |
|---|---|---|
| RustFS (S3 object store, primary) | ✅ shipped, on in every profile; publishes `root-creds`; buckets Job creates the platform buckets incl. the `lakehouse` table bucket | `platform/stack/packages/data/rustfs/` |
| **Iceberg REST catalog** | ✅ **RustFS S3 Tables** at `http://rustfs.adhar-system.svc.cluster.local:9000/iceberg` (prefix `/iceberg/v1`), warehouse `lakehouse`, SigV4 (signing name `s3`) with the S3 keys | `data/rustfs/manifests/buckets.yaml` (`PUT /iceberg/v1/buckets/lakehouse`) |
| Trino (SQL engine) | ✅ chart `1.42.2` / server `480`; `iceberg` catalog on the REST catalog (+ `tpch`/`tpcds` for smoke queries); on in production, off locally | `platform/stack/packages/data/trino/` |
| Dagster (orchestration) + PyIceberg | ✅ the writer in the data golden path (`adhar-templates/data-pipeline` skeleton); on in production | `data/dagster/`, `application/adhar-templates/data-pipeline/` |
| OpenMetadata (discovery/lineage) | ✅ registers a `lakehouse` database service and ingests it daily **through Trino's `iceberg` catalog**; off in every profile since 2026-10-24 | `data/open-metadata/manifests/iceberg-governance.yaml` |
| `Table` XR (tenant self-service) | ✅ `xrd/table.xrd.yaml` + `compositions/table/local-iceberg.yaml` — DDL through Trino, `IF NOT EXISTS` | `platform/controlplane/configuration/` |
| Table maintenance CronOperation | ✅ `adhar-lakehouse-maintenance`, nightly, asks S3 Tables to plan + run maintenance per table | `configuration/operations/table-maintenance-cronoperation.yaml` |
| Spark Operator | ⚠️ shipped, **disabled in every profile**, no Iceberg job templates | `data/spark-operator/` |
| lakeFS (data branching) | ❌ removed from the catalog | — |
| MinIO | ⚠️ shipped, disabled in every profile (opt-in alternative to RustFS) | `data/minio/` |
| Kafka → Iceberg sink | 🔜 not built | — |

## 1. Component topology

```
  engines ──REST (SigV4)──►  RustFS S3 Tables  /iceberg/v1   (catalog + maintenance engine, in the object store)
   Trino (query, dbt)             │  warehouse "lakehouse" (a table bucket)
   PyIceberg via Dagster (write)  │
   Spark/Flink (🔜)               │  same host, same keys
        │                         v
        └── S3 read/write ──►  RustFS :9000   (root-creds; per-organisation users org-<org> for tenants)

  OpenMetadata ──Trino iceberg catalog──► lakehouse service (tables, schemas, lineage)
  CronOperation adhar-lakehouse-maintenance ──► POST …/maintenance/scheduler/run, …/worker/run per table
  Table XR ──Job (trino CLI)──► CREATE SCHEMA/TABLE IF NOT EXISTS iceberg.<schema>.<table>
```

There is **no new stateful service**: the catalog's truth lives in the object store with the data, so the object store's durability (and its backups) is the catalog's.

## 2. The catalog — RustFS S3 Tables (`data/rustfs/manifests/buckets.yaml`)

The rustfs package's buckets Job (curl-only, `rustfs/rc` where a client is needed) creates the platform buckets — `adhar-backups mlpipeline penpot loki airbyte mlflow mimir-* lakehouse strapi plane tolgee adhar-batch-archive` — and turns `lakehouse` into a **table bucket** with one admin call:

```bash
code=$(s3 -X PUT "${S3_ENDPOINT}/iceberg/v1/buckets/${w}")      # w=lakehouse; idempotent
s3 "${S3_ENDPOINT}/iceberg/v1/config?warehouse=${w}"             # verify the REST config answers
```

`s3` is `curl --aws-sigv4 "aws:amz:us-east-1:s3"` with the `root-creds` keys. From then on every engine talks to `http://rustfs:9000/iceberg` with ordinary S3 keys. RustFS documents Trino against its catalog as **read-verified, write not claimed**, which shapes the engine roles in §3.

### 2.1 Why not a standalone `iceberg-rest` + CNPG

The original design (an `apache/iceberg-rest-fixture` Deployment, a CNPG `iceberg-catalog-db` cluster with WAL archiving, an OIDC sidecar, a `catalog.<domain>` route) would have added a stateful tier-1 service and a second credential path. S3 Tables gives the same REST protocol and also carries the maintenance engine (§6), so the platform runs none of that. The trade-off is that catalog maturity is now RustFS's (§12).

## 3. Engine wiring — the pluggability payoff

### 3.1 Trino `iceberg` catalog (built)

`data/trino/values.yaml` keeps the chart's `tpch`/`tpcds` and adds:

```properties
connector.name=iceberg
iceberg.catalog.type=rest
iceberg.rest-catalog.uri=http://rustfs.adhar-system.svc.cluster.local:9000/iceberg
iceberg.rest-catalog.warehouse=lakehouse
iceberg.rest-catalog.security=SIGV4
iceberg.rest-catalog.signing-name=s3
iceberg.rest-catalog.vended-credentials-enabled=false
fs.native-s3.enabled=true
s3.endpoint=http://rustfs.adhar-system.svc.cluster.local:9000
s3.region=us-east-1
s3.path-style-access=true
s3.aws-access-key=${ENV:S3_ACCESS_KEY}
s3.aws-secret-key=${ENV:S3_SECRET_KEY}
```

The keys arrive as env on coordinator and workers from Secret `trino-s3-credentials` (`envFrom`, `manifests/platform-storage.yaml`), derived from `root-creds`. Trino is the **query and dbt layer** (dbt-trino CTAS/INSERT is the one write path to watch on a fresh RustFS release); `SELECT * FROM iceberg.<schema>.<table>` resolves through the shared catalog. Trino sits behind the platform SSO proxy (`manifests/sso.yaml`).

### 3.2 PyIceberg via Dagster (built — the writer)

Because Trino writes are not claimed by RustFS, the **data golden path** (`application/adhar-templates/data-pipeline/skeleton/`) writes with PyIceberg from a Dagster pipeline against the same REST catalog and warehouse, then models/serves through Trino.

### 3.3 Spark (🔜)

`SparkApplication`s would carry the Iceberg Spark runtime with `spark.sql.catalog.adhar.type=rest`, `uri=http://rustfs…:9000/iceberg`, `warehouse=lakehouse` and SigV4. The Spark Operator package exists but is disabled in every profile, and no job template ships.

### 3.4 Streaming & pipelines

Airbyte (ingest), Dagster and Prefect (orchestration) are enabled in production and compose on top. A Kafka → Iceberg sink is 🔜.

## 4. Tenant self-service — `Table` and `Bucket` XRs

The planned `CompositeLakehouse` XR was not built; the self-service surface is two narrower kinds named after the thing (no `Composite` prefix):

- **`Table`** (`xrd/table.xrd.yaml`, `compositions/table/local-iceberg.yaml`) — an Iceberg table created by a Job in the XR's namespace that runs the `trino` CLI (`--user adhar-control-plane`) against the coordinator: `CREATE SCHEMA IF NOT EXISTS iceberg.<schema>; CREATE TABLE IF NOT EXISTS …`. DDL rather than the REST API because DDL is the one path every engine (Spark, Dagster, Metabase, OpenMetadata) agrees about, and it needs no SigV4 in shell. It deliberately **never ALTERs** an existing table: schema evolution on a table with data is a decision, not a diff.
- **`Bucket`** (`compositions/bucket/local-rustfs.yaml`) — a RustFS bucket with versioning/quota/lifecycle, `deletionPolicy: Orphan` by default. Tenant buckets are named `<org>.<name>` and created by a Job in `adhar-system`; each Organisation gets a RustFS user `org-<org>` scoped to buckets `<org>.*` (tenancy, 2026-11-29).

Per-team **catalog namespace isolation** is not built: the warehouse is one `lakehouse` and Trino reaches it with the root credential.

## 5. Data versioning (🔜, lakeFS removed)

The lakeFS package — which shipped on the local block adapter and in-memory KV and was never wired to the object store — has been removed. Iceberg's own snapshots and tags provide time travel; a branch→validate→merge golden path (the data analogue of preview environments, ADR-0017) would now be built on Iceberg branches rather than lakeFS.

## 6. Day-2 maintenance — `adhar-lakehouse-maintenance` (built)

RustFS S3 Tables carries the maintenance engine (snapshot expiration, orphan and metadata cleanup, compaction planning) inside the object store, so there is **no Spark job to schedule**. The CronOperation, shaped like `backup-cronoperation.yaml` (`function-python` emits a Kubernetes Job that Crossplane server-side applies), runs nightly at 03:00 and, for every table in every namespace of the `lakehouse` warehouse, makes two idempotent calls in order:

```
POST /iceberg/v1/{warehouse}/namespaces/{ns}/tables/{table}/maintenance/scheduler/run
POST /iceberg/v1/{warehouse}/namespaces/{ns}/tables/{table}/maintenance/worker/run
```

authenticating with `root-creds` over SigV4 (`curl --aws-sigv4`). A missed night costs nothing. Requires the core `--enable-operations` flag (`hack/crossplane/values*.yaml`). The three operations the ADR names collapse into this one: the scheduler decides compaction/expiry/orphan work from each table's maintenance config.

## 7. Integration points (inherited platform properties)

| Concern | Wiring | Source of truth |
|---|---|---|
| SSO | Trino behind the platform oauth2-proxy (Keycloak, per-app cookie); catalog access is by S3 key, not token | ADR-0008; `data/trino/manifests/sso.yaml` |
| Secrets | `root-creds` (RustFS) → `trino-s3-credentials` via ESO; no plaintext in Git | ADR-0009 |
| Buckets / tables | `Bucket` / `Table` XRs | ADR-0005; `configuration/xrd/{bucket,table}.xrd.yaml` |
| Gateway | Trino/RustFS `HTTPRoute`s on `adhar-gateway`; the catalog itself is reached adhar-controlplane only | ADR-0002 |
| GitOps | All manifests seeded to Gitea `packages` repo, synced by the ApplicationSet | ADR-0003/0004 |
| Discovery | OpenMetadata `lakehouse` service via Trino (`iceberg-governance.yaml`) | — |
| Backup | Catalog state lives in the object store with the data; object-store backup covers both | ADR-0021 |

## 8. ApplicationSet gating (ADR-0004/0012/0014)

RustFS and CNPG are in the local core; **Trino, Dagster, Airbyte, Prefect, Metabase and Kafka are on in production and off locally**; OpenMetadata, MLflow, Spark Operator and MinIO are off in every profile. There is no `iceberg` element — the catalog is part of `rustfs`. To exercise the lakehouse locally: `adhar stack enable trino` (and `dagster` for the golden path), then `adhar upgrade`.

## 9. Ordering & idempotency

1. RustFS ready → buckets Job creates `lakehouse` and enables it as a warehouse (idempotent `PUT`)
2. Trino ready → `iceberg` catalog resolves (connection is per-query, so catalog restarts are tolerated)
3. `Table` XRs → DDL Job, `IF NOT EXISTS`, named by the declaration
4. OpenMetadata (if enabled) registers and ingests on sync and daily
5. CronOperation registered (no-op until tables exist)

## 10. Failure modes

- **Object store down** → catalog *and* data unavailable together (they are one service now); no split-brain between metadata and files.
- **RustFS release regresses Trino writes** → writes move to PyIceberg (already the golden path's writer); reads keep working.
- **Maintenance skipped** → gradual small-file/snapshot growth; surfaced only by object-store usage today.
- **Two engines writing the same table** → Iceberg optimistic-concurrency commit via the REST catalog serializes them (one retries).
- **Schema change in a `Table` XR** → intentionally ignored by the composition; the operator runs the `ALTER`.

## 11. Testing

- **Offline render**: the `Table` composition is verified with `crossplane render`; `TestCompositionsAndXRDsAgreeOnKinds` / `TestNoXRDKindCarriesTheCompositePrefix` keep XRD and composition kinds aligned; `examples_test.go` requires a schema-valid example per XRD.
- **Package parity** (`parity_test.go`): trino/rustfs elements present with resolvable `manifestPath`s and env configs in step.
- **Live**: the lakehouse (RustFS catalog, Trino, OpenMetadata ingestion, MLflow) was brought up on DigitalOcean (2026-09-15).
- 🔜 **e2e**: create a table via a `Table` XR, write with PyIceberg, read via Trino, assert identical rows; run the maintenance CronOperation and assert the REST calls succeed.
- 🔜 **Security**: per-team namespace isolation, once it exists.

## 12. Code & file map

| Path | State | Responsibility |
|---|---|---|
| `platform/stack/packages/data/rustfs/manifests/buckets.yaml` | ✅ | platform buckets + `lakehouse` table bucket (S3 Tables warehouse) |
| `platform/stack/packages/data/trino/values.yaml` | ✅ | `iceberg` REST catalog over SigV4 (+ tpch/tpcds) |
| `platform/stack/packages/data/trino/manifests/platform-storage.yaml` | ✅ | `trino-s3-credentials` from `root-creds` |
| `platform/stack/packages/data/open-metadata/manifests/iceberg-governance.yaml` | ✅ | `lakehouse` service registration + scheduled ingestion via Trino |
| `platform/stack/packages/application/adhar-templates/data-pipeline/` | ✅ | Dagster + PyIceberg golden path |
| `platform/controlplane/configuration/xrd/table.xrd.yaml` + `compositions/table/local-iceberg.yaml` | ✅ | `Table` self-service (Trino DDL) |
| `platform/controlplane/configuration/xrd/bucket.xrd.yaml` + `compositions/bucket/local-rustfs.yaml` | ✅ | `Bucket` self-service |
| `platform/controlplane/configuration/operations/table-maintenance-cronoperation.yaml` | ✅ | nightly S3 Tables maintenance |
| `platform/stack/packages/data/spark-operator/` | ⚠️ disabled | Spark engine, no Iceberg templates yet |

## 13. Milestones

- **M1 — Catalog keystone (done)**: RustFS S3 Tables warehouse `lakehouse`; Trino `iceberg` catalog; create/read a table.
- **M2 — Multi-engine (partly done)**: PyIceberg (Dagster) writes, Trino reads, OpenMetadata indexes via Trino. Spark not wired.
- **M3 — Self-service (partly done)**: `Table` and `Bucket` XRs instead of `CompositeLakehouse`; per-org RustFS users. Per-team catalog namespaces and scoped catalog credentials 🔜.
- **M4 — Data branching (re-scoped)**: lakeFS removed; Iceberg branches/tags are the path. Kafka→Iceberg sink 🔜.
- **M5 — Day-2 hardening (partly done)**: nightly maintenance CronOperation on by default; table-health dashboard and restore drill 🔜.

## 14. Risks

- **Catalog maturity is RustFS's** — S3 Tables is young (1.0.x); Trino writes are not claimed upstream, and a RustFS regression affects catalog and storage at once. Pin the RustFS version and re-verify the Trino read/PyIceberg write path on each bump.
- **One credential for the whole warehouse** — Trino and the maintenance Job use `root-creds`; tenant isolation inside the lakehouse does not exist yet (the per-org RustFS users cover buckets, not the warehouse).
- **Local resource weight** — Trino and Dagster are off in the local core; the lakehouse is a production-profile feature unless enabled by hand.
- **OpenMetadata is off in every profile** — discovery/lineage exists only where an operator opts in.
- **Maintenance not visibly running** — no table-health SLO yet; a failed CronOperation is the only signal.

## 15. Drift from the ADR (as-built notes)

- **No separate catalog service or catalog database.** The ADR's "platform-operated Iceberg REST catalog backed by CNPG Postgres" is RustFS S3 Tables, inside the object store.
- **MinIO → RustFS.** The ADR names MinIO locally; RustFS is now the primary store in every profile and MinIO is disabled.
- **Maintenance is the object store's engine, triggered by one CronOperation**, not three Spark-backed operations.
- **Self-service is `Table` + `Bucket`, not `CompositeLakehouse`**; no `Composite` prefix anywhere (2026-10-07 rename).
- **lakeFS is gone**, and Spark — the ADR's batch/ML engine — is disabled everywhere; PyIceberg via Dagster is the writer.
