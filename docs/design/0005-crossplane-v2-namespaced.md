# Low-Level Design — Crossplane v2 namespaced XRs for self-service infrastructure

Detailed design for [ADR-0005](../adr/0005-crossplane-v2-namespaced.md). This is the authoritative
as-built design for the Adhar control plane: the API surface (XRDs), the implementation layer
(Compositions + functions), managed-resource/ProviderConfig wiring, the `.xpkg` packaging and
embedded install path, the controller reconcile flow, day-2 Operations, and tests. The narrative
companion is [`docs/CONTROL_PLANE.md`](../CONTROL_PLANE.md); the rule book is
[`platform/controlplane/CONVENTIONS.md`](../../platform/controlplane/CONVENTIONS.md).

## 0. Context recap

Self-service infrastructure ("give me a database/cluster/bucket") needs a Kubernetes-native API with
guardrails. Crossplane v1's claim/XR split doubled the object model and muddied RBAC. ADR-0005 adopts
**Crossplane v2's namespaced composite-resource model** (`apiextensions.crossplane.io/v2`,
`scope: Namespaced`, no claims): a team's XR lives in *their* namespace so ordinary RBAC/quotas apply.
The control plane ships as one versioned Configuration package and is installed by the `AdharPlatform`
controller. It is no longer a foundation component: the core Deployment is started early (best
effort, so its image pull overlaps the GitOps repo seeding), and the control-plane configuration is
reconciled **after** the platform ApplicationSet, so applications never wait on Crossplane (§4).

All content lives under `platform/controlplane/`:

```text
platform/controlplane/
├── CONVENTIONS.md                         # authoritative rule book
├── embed.go                               # //go:embed all:configuration → ConfigurationFS
├── configuration/
│   ├── crossplane.yaml                    # Configuration package meta + dependsOn (NOT applied at runtime)
│   ├── LOCAL-SELF-SERVICE.md              # which kinds work on a local (no-cloud) platform
│   ├── rbac/*-compose-rbac.yaml           # local/model/temporal compose RBAC (applied FIRST)
│   ├── xrd/*.xrd.yaml                      # 44 XRDs — the platform API surface
│   ├── compositions/<domain>/*.yaml       # 66 Compositions in 46 domain dirs — one per provider/impl
│   ├── functions/functions.yaml           # 5 composition/operation functions
│   ├── providers/                         # provider packages + runtime RBAC + ClusterProviderConfigs + cred templates
│   └── operations/*.yaml                  # day-2 CronOperation/WatchOperation (5 files)
├── features/registry.yaml
├── policy-tests/                          # Kyverno CLI fixtures for policies the compositions emit
└── dist/adhar-control-plane-<version>.xpkg # gitignored build artifact (v0.1.82 at the time of writing)
```

## 1. The API layer — XRDs (`configuration/xrd/`, 44 files + README)

Every file defines one platform API in group `platform.adhar.io`, version `v1alpha1`. All use the v2
namespaced shape. From `xrd/database.xrd.yaml`:

```yaml
apiVersion: apiextensions.crossplane.io/v2      # v2: only the XRD moved to /v2
kind: CompositeResourceDefinition
metadata: { name: databases.platform.adhar.io }
spec:
  group: platform.adhar.io
  scope: Namespaced                              # v2 model — XR lives in the user's namespace, no claims
  names: { kind: Database, plural: databases }
  defaultCompositionRef: { name: database-local-cnpg }   # local-safe default; pick a cloud by selector
  versions:
    - name: v1alpha1
      served: true
      referenceable: true
      schema:
        openAPIV3Schema:                         # spec.{compositionSelector,parameters,writeConnectionSecretToRef} + status only
          ...
```

Schema conventions enforced across all 44 XRDs ([CONVENTIONS §1](../../platform/controlplane/CONVENTIONS.md)):

- **No `spec.crossplane`** in the schema — Crossplane injects that reserved stanza
  (`compositionRef`, `compositionSelector`, `compositionRevisionRef`, `compositionUpdatePolicy`) into
  every XR. 22 of the 44 XRDs additionally expose a `spec.compositionSelector` (with a
  `default.matchLabels`, e.g. `{feature: database}`) for provider choice; all expose `spec.parameters`
  (the user-facing contract) and a `status` block. Crossplane 2.5 also reserves `status.crossplane`,
  which no XRD declares.
- **Every XRD names a `defaultCompositionRef` of its own kind** (`xrd_defaults_test.go`), so an XR
  with no selector still composes.
- **Kinds are named after the thing, with no `Composite` prefix** (renamed 2026-10-07;
  `TestNoXRDKindCarriesTheCompositePrefix` and `TestCompositionsAndXRDsAgreeOnKinds` in
  `platform/controllers/adharplatform/xrd_naming_test.go`). The accepted cost: `Secret`, `Service`,
  `Cluster`, `Application`, `Project`, `Release` and `Restore` share a short name with core/v1, CNPG,
  Argo CD, Kargo, provider-helm or Velero kinds — use the full `<plural>.platform.adhar.io` name in
  `kubectl` when it matters.
- **No `connectionSecretKeys`** — v2 XRs have no native connection propagation; Compositions that
  surface credentials create a `Secret` explicitly. The database XRD exposes an optional
  `spec.writeConnectionSecretToRef` the KCL program honours.
- Schema is **platform vocabulary** (`engine`, `engineVersion`, `storageSize`, `multiAZ`,
  `backupRetentionDays`, `deletionPolicy`, `skipFinalSnapshot`), not cloud vocabulary — cloud
  specifics get defaulted inside each Composition.

### The 44 APIs by domain

| Domain | XRD file → kind |
|---|---|
| Tenancy hierarchy (ADR-0026) | `organisation`→Organisation, `team`→Team, `project`→Project, `apps`→Application, `env`→Environment, `release`→Release, `agentworkload`→AgentWorkload |
| Workloads | `service`→Service, `function`→Function, `pipeline`→Pipeline, `webhook`→Webhook, `batchjob`→BatchJob, `durableworker`→DurableWorker, `temporalnamespace`→TemporalNamespace, `model`→Model, `repository`→Repository |
| Infrastructure | `cluster`→Cluster, `network`→Network, `storage`→Storage |
| Data services | `database`→Database, `nosql-database`→NoSqlDatabase, `graph-database`→GraphDatabase, `cache`→Cache, `bucket`→Bucket, `table`→Table, `search`→Search, `vector`→Vector, `topic`→Topic, `queue`→Queue, `messaging`→Messaging |
| Environments / GitOps | `config`→PlatformConfig, `gitops`→GitOps |
| Security | `auth`→AuthStack, `secrets`→Secret, `secretrotation`→SecretRotation, `compliancepolicy`→CompliancePolicy |
| Observability | `metrics`→Metrics, `logs`→Logging, `traces`→Trace, `health`→Health, `costtracker`→CostTracker |
| Operations | `backup`→BackupPolicy, `restore`→Restore, `scale`→Scale |

## 2. The implementation layer — Compositions (`configuration/compositions/`, 66 in 46 dirs)

One directory per domain; one file per implementation (e.g. `compositions/database/{aws-rds-postgresql,azure-sql,gcp-cloudsql}.yaml`;
`compositions/cluster/` carries all six providers plus `vcluster`). Compositions stay on the **v1 API** — v2 has no
`/v2` Composition kind — and are **`mode: Pipeline` only** (native patch & transform is gone):

```yaml
apiVersion: apiextensions.crossplane.io/v1
kind: Composition
metadata:
  name: database-aws-rds-postgresql
  labels: { feature: database, provider: aws, engine: postgresql }   # dispatch labels
spec:
  compositeTypeRef: { apiVersion: platform.adhar.io/v1alpha1, kind: Database }
  mode: Pipeline
  pipeline:
    - step: render-rds
      functionRef: { name: function-kcl }
      input: { apiVersion: krm.kcl.dev/v1alpha1, kind: KCLRun, spec: { source: "<KCL program>" } }
```

**Selector-based dispatch.** Every Composition is labeled `feature: <domain>` + `provider: <aws|gcp|azure|kind|kubernetes|kyverno|...>`
(database adds `engine:`). Selection is driven per-request by `spec.crossplane.compositionSelector`
(matching those labels) or the XRD's `defaultCompositionRef`. Several Compositions implement one XRD —
one per cloud — which is exactly how the same `Database` becomes RDS on AWS, Cloud SQL on GCP,
Azure SQL on Azure, or a Kubernetes-native database locally.

**Functions in use** (declared in `crossplane.yaml`, installed via `functions/functions.yaml`):

| Function (package, pinned version) | Where it runs | Notes |
|---|---|---|
| `function-go-templating` (`function-go-templating:v0.12.1`) | 42 of 66 Compositions — every Composition added since mid-2026 (tenancy hierarchy, data services, batch, durable workflows) plus `cluster/*` | Go-template `GoTemplate`/`Inline` rendering |
| `function-kcl` (`function-kcl:v0.12.1`) | 24 of 66 Compositions — the original cloud/infra set (database, network, env, …) | KCL program reads `option("params").oxr`, computes MRs/native objects |
| `function-auto-ready` (`function-auto-ready:v0.6.5`) | last step in 51 of 66 Compositions | derives XR `Ready` from composed-resource readiness |
| `function-python` (`function-python:v0.4.0`) | day-2 Operations only (§5) | `operate(req, rsp)` entrypoint |
| `function-patch-and-transform` (`function-patch-and-transform:v0.10.7`) | **installed but currently unreferenced** | available for declarative P&T (see Drift) |

The other 15 Compositions **compute their own XR status in KCL** (returning a
`platform.adhar.io/v1alpha1` status object as the last item in the `ResourceList`) and so omit
`function-auto-ready` — e.g. `database/aws-rds-postgresql.yaml` maps `dbInstanceStatus` →
`{phase, ready, endpoint, port}` itself; `env/kubernetes-namespace.yaml` sets
`phase: Available` after emitting the Namespace.

### Two composition idioms ([CONVENTIONS §2](../../platform/controlplane/CONVENTIONS.md))

1. **Native Kubernetes objects** (adhar-controlplane resources): emit the object directly with `metadata.namespace`
   omitted — Crossplane v2 manages natives and stamps the XR's namespace. `env/kubernetes-namespace.yaml`
   emits a `v1/Namespace`, `v1/ResourceQuota`, `v1/LimitRange`, and (conditionally) a
   `networking.k8s.io/v1/NetworkPolicy` straight from KCL.
2. **Managed resources** (cloud/remote): use the **namespaced `.m` MR groups** and reference a
   cluster-scoped `ClusterProviderConfig`. `database/aws-rds-postgresql.yaml` emits
   `rds.aws.m.upbound.io/v1beta1` `Instance`/`SubnetGroup` and `iam.aws.m.upbound.io/v1beta1` `Role`,
   each with `spec.providerConfigRef = {name: "default", kind: "ClusterProviderConfig"}`.

## 3. Managed resources & ProviderConfigs (`configuration/providers/`)

Namespaced MRs add **`.m`** to the domain and reset to **`v1beta1`** (provider-kubernetes `Object` is
`v1alpha1`), referencing a shared cluster-scoped config by kind `ClusterProviderConfig`:

| Purpose | Namespaced group used |
|---|---|
| K8s object | `kubernetes.m.crossplane.io/v1alpha1` `Object` → config **`kubernetes-provider`** |
| Helm release | `helm.m.crossplane.io/v1beta1` `Release` → config **`helm-provider`** |
| AWS / Azure / GCP | `<svc>.{aws,azure,gcp}.m.upbound.io/v1beta1` → config **`default`** per cloud family |

- `providers/provider-packages.yaml` — `pkg.crossplane.io/v1` `Provider` for `provider-kubernetes:v1.2.1`
  and `provider-helm:v1.2.0` (the only providers needed for local/adhar-controlplane compositions);
  `providers/provider-runtime-rbac.yaml` grants their runtimes what composed Objects need (e.g.
  `clustersecretstores` for the tenant stores).
- `providers/config/{kubernetes,helm}-providerconfig.yaml` — the `kubernetes-provider`
  (`credentials.source: InjectedIdentity`) and `helm-provider` `ClusterProviderConfig`s, plus a
  `kubernetes-external` variant reading a kubeconfig Secret.
- `providers/cloud/` — 15 Upbound cloud `Provider` packages (`provider-packages.yaml`) + per-cloud
  `ClusterProviderConfig`s (`aws.m.upbound.io/v1beta1` `ClusterProviderConfig`, …) + a
  `credential-secrets-template.yaml`. Applied **only on cloud platforms** (see §4) because the images
  are hundreds of MB and crash-loop without credentials.
- **DigitalOcean & Civo** community providers (v0.x) have no namespaced MRs yet, so their compositions
  stay legacy cluster-scoped and reference plain `ProviderConfig` (`digitalocean` / `civo`).

Production credentials use workload identity (IRSA / GCP Workload Identity / Azure Managed Identity);
the credential Secret templates are the fallback.

## 4. Install & reconcile flow (`platform/controllers/adharplatform/crossplane.go`)

The control plane is embedded, not fetched: `platform/controlplane/embed.go` exposes
`ConfigurationFS` via `//go:embed all:configuration`, so the controller applies the same tree whether
it runs in-process during `adhar up` or adhar-controlplane — no registry, `kubectl`, or on-disk source needed
(same philosophy as [ADR-0006](../adr/0006-embedded-bootstrap-manifests.md)).

Crossplane is no longer in the foundation installer list in `controller.go` (`Gateway API CRDs →
Cilium → Gateway → [CNPG if HA] → ArgoCD → Gitea`). Instead, in each `Reconcile` pass:

- `InstallCrossplaneCore` is called **before** `applyPlatformStack` while
  `Status.Crossplane.Available` is false — best effort, so the core image pull and startup overlap
  the repo seeding;
- `ReconcileCrossplane` runs **after** `applyPlatformStack` (i.e. after the ApplicationSet), while
  `Available` or `ControlPlaneApplied` is false, so a Crossplane failure can never keep the
  ApplicationSet from being applied; the reconcile requeues at `defaultRequeueTime` until
  `ControlPlaneApplied` is true.

`ReconcileCrossplane`:

1. **Installs Crossplane core** (`InstallCrossplaneCore`) — SSA of the embedded
   `resources/crossplane/install.yaml` (or `install-ha.yaml` when `EnableHAMode`; `//go:embed
   resources/crossplane` in `crossplane.go`) into namespace `adhar-system`
   ([ADR-0011 shared namespace](../adr/0011-shared-platform-namespace.md)). Core image is
   `crossplane:v2.5.0`; the values in `hack/crossplane/values*.yaml` set `--enable-operations`, and
   `hack/crossplane/generate-manifests.sh` re-applies `enableServiceLinks: false` and the raised
   limits after every `helm template`, because the chart carries neither.
2. **Waits** up to 5 minutes, polling every 2 s (`crossplaneReadyPoll`), for `Deployment/crossplane`
   (in `globals.AdharSystemNamespace`) to have `ReadyReplicas > 0`, then sets
   `Status.Crossplane.Available = true`.
3. **Applies the configuration tree** once (gated on `Status.Crossplane.ControlPlaneApplied`) via
   `applyControlPlaneConfiguration`, in strict order — each step does Server-Side Apply
   (`applyManifest`, `ForceOwnership`, `FieldManager="adhar"`) of every YAML doc:

   ```
   configuration/rbac             (non-recursive)               # compose RBAC aggregated into Crossplane's SA
   configuration/xrd              (non-recursive)  → waitForXRDsEstablished (≤30s, polled)
   configuration/compositions     (recursive)                   # nested per-domain dirs
   configuration/functions        (non-recursive)               # Function CRD ships with core
   configuration/providers        (non-recursive)               # provider-kubernetes/helm packages + runtime RBAC (no descent)
   configuration/providers/config (non-recursive, requireCRDs)  # ClusterProviderConfigs — a NoMatch is NOT success
   configuration/operations       (non-recursive)               # day-2 ops
   if isCloudProvider(spec.Provider):
     applyCloudProviders: THIS cloud's family only, from providers/cloud/provider-packages.yaml,
       then <family>-providerconfig.yaml via applyManifestStrict   # fatal; retried
   ```

   `crossplane.yaml` is package metadata (`meta.pkg.crossplane.io/v1`) and is **intentionally not
   applied** at runtime. Cloud is `isCloudProvider` = AWS/Azure/GKE/DO/Civo (empty ⇒ local kind, skipped).

`applyEmbeddedManifests` / `applyEmbeddedManifestsStrict(fsys, dir, resource, label, recursive,
bestEffort, requireCRDs)` walk the embedded FS, `fs.SkipDir`-ing subdirectories when `!recursive`, and
abort on the first failure so the reconcile retries. `requireCRDs` exists because treating "CRD not
registered yet" as applied once produced a live platform with providers installed and no
ProviderConfig at all. Only the selected cloud family is installed because the upjet families
together register ~3,000 CRDs, which pushed a single control-plane API server into timeouts.

**Idempotency / retry.** ProviderConfigs and Operations reference CRDs that register a minute or two
after their Provider packages install; first-pass failures return an error, `ReconcileCrossplane`
swallows it (returns no-requeue) and the outer reconcile requeues because
`Status.Crossplane.ControlPlaneApplied` stays `false`. `controller.go`'s `ExitOnSync` shutdown gate
requires `ControlPlaneApplied == true`, so `adhar up` will not report success until the whole tree
applies cleanly.

### Status & conditions

`api/v1alpha1/adharplatform_types.go`:

```go
type CrossplaneStatus struct {
    Available           bool `json:"available,omitempty"`           // core Deployment up
    ControlPlaneApplied bool `json:"controlPlaneApplied,omitempty"` // XRDs+Compositions+Providers+Ops applied
}
```

`conditions.go` derives `ConditionCrossplaneReady = Available && ControlPlaneApplied` and folds both
into the aggregate `Ready`. `adhar get status` surfaces it alongside ArgoCD/Gateway/Gitea/GitOps.

## 5. Day-2 Operations (`configuration/operations/`)

Crossplane v2's `ops.crossplane.io/v1alpha1` (`Operation`/`CronOperation`/`WatchOperation`, alpha,
gated by the core `--enable-operations` flag) covers scheduled/triggered actions that don't fit the
"reconcile a desired-state XR" model, reusing the same function machinery via `function-python`:

| File | Kind(s) | What it does |
|---|---|---|
| `backup-cronoperation.yaml` | CronOperation (`0 2 * * *`, `concurrencyPolicy: Forbid`, history 5/3, `startingDeadlineSeconds: 900`) | `function-python` emits a `velero.io/v1` `Backup` of `adhar-system` (there is no `crossplane-system`); run recorded in `rsp.output` |
| `secret-rotation-cronoperation.yaml` | CronOperation | rotates platform-managed credentials on a schedule |
| `drift-watchoperation.yaml` | WatchOperation | watches ConfigMaps, reacts to out-of-band drift |
| `reconstructability-drill.yaml` | CronOperation + WatchOperation | periodic restore/rebuild drill |
| `table-maintenance-cronoperation.yaml` | CronOperation (nightly) | asks RustFS S3 Tables to plan and run Iceberg maintenance for every table in the `lakehouse` warehouse |

An Operation pipeline's `function-python` `operate(req, rsp)` places resources in
`rsp.desired.resources` (Crossplane force-applies them, no owner refs) and writes `rsp.output` — so
every run is inspectable as an `Operation` object.

## 6. A request's life (end-to-end)

```
Developer applies Database (namespaced) in team-orders
  → API server admits it (RBAC on the namespace + XRD schema validation)
  → Crossplane selects the Composition by labels {feature=database, provider=aws, engine=postgresql}
  → function-kcl pipeline renders rds.aws.m.upbound.io Instance/SubnetGroup (+ connection Secret)
     into team-orders, each with providerConfigRef {name: default, kind: ClusterProviderConfig}
  → provider-aws converges RDS; MR status flows back; KCL maps dbInstanceStatus → XR status.{phase,ready,endpoint,port}
  → Developer reads status, mounts the connection Secret
```

Operating-model properties: continuous reconciliation (console drift is reverted); environment dispatch
(same manifest → RDS / Cloud SQL / CNPG by selector or `defaultCompositionRef`); deletion discipline
(XR delete cascades to MRs honouring each MR's `deletionPolicy`; the database XRD exposes
`deletionPolicy` + `skipFinalSnapshot` as parameters); tenancy for free (namespace RBAC + quotas +
Kyverno govern XRs like any resource).

## 7. Packaging — the `.xpkg` (`make build-control-plane`)

The same `configuration/` tree ships two ways: **embedded** (§4) and a **Crossplane Configuration
package** for standalone/versioned installs. The Makefile target:

```make
build-control-plane:                       # part of `make build`
  crossplane xpkg build \
    --package-root=platform/controlplane/configuration \
    --examples-root=platform/controlplane/dist/examples \
    -o platform/controlplane/dist/adhar-control-plane-$(VERSION).xpkg
```

`VERSION` derives from the latest git tag (`git describe --tags --abbrev=0`, fallback `v0.1.0`); if the
`crossplane` CLI is absent the target falls back to a `tar -czf` of the same tree. Output lands in the
**gitignored** `platform/controlplane/dist/` (e.g. `adhar-control-plane-v0.1.82.xpkg`) and is
published as a GoReleaser release asset. `crossplane.yaml`'s `spec.crossplane.version: ">=v2.3.0"` and
`dependsOn` (Upbound AWS/Azure/GCP families ≥v2, DO/Civo contrib, provider-kubernetes/helm ≥v1.2.0,
the five functions) are the package constraints the registry resolves.

## Testing

- **Unit / envtest** — `platform/controllers/adharplatform/conditions_test.go` asserts
  `ConditionCrossplaneReady` reflects `Available && ControlPlaneApplied`, and the aggregate `Ready`
  gating. `crossplane.go`'s `isYAML`/`isCloudProvider` helpers are covered indirectly by the reconcile
  path (envtest installs the ArgoCD CRD; Crossplane core CRDs aren't present under envtest, so the
  cloud/provider apply steps are exercised on live/e2e clusters).
- **e2e** (`make e2e`, `tests/e2e/bootstrap`) — a full `adhar up` waits on `ControlPlaneApplied`;
  post-up checks per `docs/CONTROL_PLANE.md`: `kubectl get xrd` (44), `kubectl get compositions`
  (66), `kubectl get providers,functions` Installed/Healthy, and applying an `examples/*` XR into a
  scratch namespace and watching `SYNCED/READY`.
- **Static guards** (`platform/controllers/adharplatform/`) — `xrd_naming_test.go` (no `Composite`
  prefix; every Composition's `compositeTypeRef` names a kind an XRD defines),
  `xrd_defaults_test.go` (every XRD has a default Composition of its own kind), `examples_test.go`
  (every platform object has a schema-valid example), `crossplane_manifest_test.go`, and per-domain
  composition tests that render with `crossplane render` (e.g. `batchjob_composition_test.go`,
  `tenancy_hierarchy_names_test.go`, `kafka_tenancy_test.go`).
- **Package build** — `make build-control-plane` (invoked by `make build`) validates the tree renders
  into a `.xpkg` without `crossplane xpkg build` errors.
- **Tests still to add** — that no Composition references a `functionRef.name` absent from
  `functions/functions.yaml`, and that no XRD schema declares `spec.crossplane` (the XRD↔Composition
  kind parity above now exists).

## Code & file map

| Path | Responsibility |
|---|---|
| `platform/controlplane/CONVENTIONS.md` | authoritative v2 rules (scope, `.m` groups, ProviderConfig names, function names) |
| `platform/controlplane/embed.go` | `//go:embed all:configuration` → `ConfigurationFS` |
| `platform/controlplane/configuration/crossplane.yaml` | Configuration package meta + `dependsOn` (build-time only) |
| `platform/controlplane/configuration/rbac/*-compose-rbac.yaml` | compose RBAC applied before anything composes |
| `platform/controlplane/configuration/xrd/*.xrd.yaml` | 44 XRDs (`apiextensions/v2`, `Namespaced`) |
| `platform/controlplane/configuration/compositions/<domain>/*.yaml` | 66 Pipeline Compositions (v1) |
| `platform/controlplane/configuration/functions/functions.yaml` | 5 `pkg.crossplane.io/v1` Functions |
| `platform/controlplane/configuration/providers/{provider-packages,config/*,cloud/*}.yaml` | Provider packages + `ClusterProviderConfig`s + cred templates |
| `platform/controlplane/configuration/operations/*.yaml` | CronOperation/WatchOperation (day-2) |
| `platform/controllers/adharplatform/crossplane.go` | `InstallCrossplaneCore`, `ReconcileCrossplane`, `applyControlPlaneConfiguration`, `applyEmbeddedManifests(Strict)`, `applyCloudProviders`, `waitForXRDsEstablished`, `isCloudProvider` |
| `platform/controllers/adharplatform/resources/crossplane/install{,-ha}.yaml` | embedded Crossplane v2.5.0 core install (namespace `adhar-system`) |
| `platform/controllers/adharplatform/controller.go` | early core install, Crossplane after the ApplicationSet; `ExitOnSync` gate on `ControlPlaneApplied` |
| `platform/controllers/adharplatform/conditions.go` | `ConditionCrossplaneReady` derivation + aggregate `Ready` |
| `api/v1alpha1/adharplatform_types.go` | `CrossplaneStatus{Available, ControlPlaneApplied}`, `CrossplanePackageName` |
| `hack/crossplane/values.yaml`, `values-ha.yaml`, `generate-manifests.sh` | core Helm values incl. `--enable-operations`; re-applies `enableServiceLinks: false` and limits after `helm template` |
| `Makefile` (`build-control-plane`) | `crossplane xpkg build` → `dist/adhar-control-plane-<version>.xpkg` |
| `docs/CONTROL_PLANE.md` | narrative guide + hands-on/debugging |

## Drift & notes (as-built vs. ADR / docs)

- **Crossplane is no longer the last foundation component** (it was when this design was written).
  It moved after the ApplicationSet so app deployment never waits on it; only the core Deployment is
  started early, best effort (§4).
- **The API grew from 25 to 44 XRDs and from 34/47 to 66 Compositions**: the ADR-0026 tenancy
  hierarchy (Organisation → Team → Project → Application → Environment → Release, AgentWorkload),
  the data services (Cache, Bucket, Table, Search, Vector, Topic, Queue, NoSqlDatabase,
  GraphDatabase), Repository, Function, BatchJob, Model, and the Temporal kinds. `Database` now
  defaults to `database-local-cnpg`, not RDS.
- **`function-go-templating` overtook `function-kcl`** as the main generator (42 vs 24
  Compositions). CONVENTIONS.md's function table still calls `function-kcl` the "primary resource generation" function; both are supported.
- **Crossplane 2.5 constraints** (core v2.5.0; `crossplane.yaml` still says `>=v2.3.0`): a namespaced
  XR can no longer compose a cluster-scoped resource by setting `metadata.namespace` — such objects go
  through a provider-kubernetes `Object` — and `status.crossplane` is reserved. Under 2.4+ server-side
  apply of runtimes, a safe-start provider at 0 replicas is idle, not broken.
- **Resolved: core namespace.** The earlier note that the backup Operation, connection-secret defaults
  and `docs/CONTROL_PLANE.md` debug commands referenced `crossplane-system` no longer applies — none
  of the XRDs, Compositions or Operations mention it, and CONTROL_PLANE.md states the platform never
  creates it.
- **`function-patch-and-transform` is installed but unused** — declared in `crossplane.yaml` +
  `functions.yaml`, referenced by zero Compositions today. ADR-0005/CONVENTIONS list it as available
  ("declarative P&T"); it is scaffolding, not in the active path.
- **Operations count** — CLAUDE.md says "4 Operations"; there are **5 files** defining 6 Operation
  objects (`reconstructability-drill.yaml` holds both a CronOperation and a WatchOperation;
  `table-maintenance-cronoperation.yaml` was added for the lakehouse).
- **`function-auto-ready` is not universal** — used in 51/66 Compositions; the other 15 compute XR
  readiness themselves and omit it, which CONVENTIONS §2 explicitly permits. A composed resource that
  never reports `Ready` (a statusless kind) holds the XR unready forever when auto-ready is used.
