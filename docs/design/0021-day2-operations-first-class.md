# Low-Level Design — Day-2 operations as a first-class CLI surface

Detailed design for [ADR-0021](../adr/0021-day2-operations-first-class.md). This is the authoritative as-built description of how Adhar realises "the platform owns day-2 *mechanism*, the operator owns day-2 *policy*": the `adhar` CLI day-2 command surface (`cmd/`), the load-bearing flows that are actually implemented (status, upgrade, package churn, cluster scale/upgrade, backup/restore reads), the packaged mechanics that ship the schedules/alerts (Velero, CNPG, OpenCost, OnCall, Crossplane Operations), and the GitOps-first write discipline that governs all of them. An earlier revision named a large scaffolded tail of day-2 verbs that printed success without acting; that tail has since been implemented against real APIs (§2, §12).

## 0. Context recap

A 50-tool catalog is a 50-tool liability if each tool carries its own upgrade/backup/failure semantics. [ADR-0021](../adr/0021-day2-operations-first-class.md) fixes the stance: **the platform automates mechanism** (how to check, upgrade, back up, remove) while **the operator retains policy** (timing, retention, what's enabled where), expressed declaratively through environment configs and the `AdharPlatform` CR — never by editing platform internals. The six mechanisms it names each map to a concrete code path:

| ADR mechanism | Primary code path |
|---|---|
| 1. Status is one command | `cmd/get/status.go` + `cmd/get/platform_health.go` |
| 2. Backup/DR shipped | `platform/stack/packages/core/velero/`, CNPG `ScheduledBackup`s composed by every `Database` XR, `platform/controlplane/configuration/operations/*.yaml`; CLI `cmd/backup/`, `cmd/restore/`, `cmd/db/` |
| 3. Upgrades converge-and-diff | `cmd/upgrade/upgrade.go` → `AdharPlatformReconciler.ApplyPlatformStack` |
| 4. Package churn (ADR-0014) | `cmd/stack/` (`enable`/`disable`/`verify`/`sync`), appset `enabled`-gating in `platform/stack/adhar-appset-*.yaml` |
| 5. Cost & incident in the box | `platform/stack/packages/observability/{opencost,oncall,kube-prometheus}/`; CLI `cmd/cost/`, `cmd/compliance/` |
| 6. Runbooks in definition-of-done | `docs/PRODUCTION.md` |

## 1. Invariants

- **INV-1 (mechanism/policy split).** CLI commands invoke platform *mechanism*; retention windows, schedules, upgrade timing, and enablement live in Git (`platform/stack/environments/*`, package manifests) and on the `AdharPlatform` CR — the CLI never hard-codes policy.
- **INV-2 (one status pane).** "Is the platform OK and where do I look next" is answered by exactly one command, `adhar get status`, with no per-tool archaeology.
- **INV-3 (GitOps-first writes).** Durable change to platform packages goes through Git (`adhar upgrade` → force-push → ArgoCD sync); direct `kubectl`/API writes to ArgoCD-managed objects are reverted by ArgoCD `selfHeal`. Bootstrap/foundation components are the exception (patched directly, then converged by `adhar upgrade`). Read/observe commands hit the API server directly.
- **INV-4 (restore-from-Git DR).** The DR model is *re-bootstrap + data restore*, not snapshot archaeology — Git + secret store + object storage hold everything (pillar 2), so `adhar up` + a Velero/CNPG data restore reconstructs a cluster.
- **INV-5 (parity laptop↔prod).** The same day-2 command paths run on a Kind laptop and a cloud management cluster; only size/policy differ.

## 2. The command surface (`cmd/`, registered in `cmd/main.go`)

`cmd/main.go`'s `AddCommand(...)` wires **45** top-level commands onto `rootCmd`, grouped in help (`GroupAdminister`, `GroupUtilities`, …); the staged migrations (`split-planes`) hang off `adhar upgrade`. The day-2 subset is now a two-tier system — the former third tier of `// TODO: Implement` stubs is gone (no `cmd/` package contains one; §12).

**Tier A — CLI verbs, implemented.** These do real work against the cluster/providers/Git:

| Command | Verbs | Platform action | Write path |
|---|---|---|---|
| `adhar get status` (aliases `st`, `health`) | — | single-pane health: nodes/pods/core services + `AdharPlatform` conditions + ArgoCD package health + access URLs (+ `get agents`, `get dataplanes`, autoscaling) | read-only |
| `adhar upgrade` | `split-planes` (staged migration) | converge foundation (SSA) + stack diff + push + ArgoCD refresh | **GitOps** (via Gitea) + direct SSA (foundation) |
| `adhar stack` | `list`, `status`, `describe`, `enable`, `disable`, `sync`, `verify`, `conflicts`, `export` | platform-package catalog: toggle (file edit), hard refresh, record verification, show exclusions (ADR-0014, design 0014) | files (then `adhar upgrade`) / Application annotate |
| `adhar get secrets` / `applications` / `cluster` / `environments` / `all` | — | read platform admin creds & resource inventory | read-only |
| `adhar application` (aliases `apps`, `app`) | `deploy`, `bind`, `scale`, `restart`, `delete`, `list`, `status`, `templates` | app lifecycle via the `platform.adhar.io/v1alpha1` `Application` XR (templates from the Gitea `adhar-templates` mirror) + Deployment scale/restart | XR / direct |
| `adhar cluster` | `scale`, `upgrade` (+ `create`/`delete`/`list`/`status`/`kubeconfig`/`oidc`/`debug`/`investigate`) | worker scale & K8s version upgrade via the provider (kubeadm-over-SSH or cloud API) | provider API |
| `adhar fleet` | `list`, `drift`, `upgrade` | every registered data plane as one fleet; version drift vs. the hub; canary-wave version rollout | provider API / DataPlane |
| `adhar backup` | `create`, `list`, `status`, `verify`, `delete`, `schedule {create,list,delete,enable,disable}` | Velero `Backup`/`Schedule` CRs in the discovered Velero namespace | Velero CR |
| `adhar restore` | `create`, `list`, `status`, `full`, `selective`, `database`, `config`, `verify` | Velero `Restore` CRs (whole-cluster, selective, or scoped) | Velero CR |
| `adhar database` (alias `db`) | `create`, `list`, `status`, `health`, `backup`, `restore`, `migrate`, `delete` | `Database` XRs; on-demand CNPG `Backup` | XR / CNPG CR |
| `adhar env` | `create`, `list`, `switch`, `config`, `backup`, `restore`, `delete` | environments; Velero backups scoped to one | XR / Velero CR |
| `adhar secrets` | `list`, `get`, `create`, `encrypt`, `rotate`, `audit` | Secrets, `Secret` XRs, `SecretRotation` XRs | read / XR |
| `adhar cost` | `breakdown` | showback per namespace/team against declared budgets (OpenCost) | read-only |
| `adhar compliance` | `export` | control posture from PolicyReports → Markdown/JSON evidence | read-only |
| `adhar events` | `tail`, `list`, `topics` | the platform CloudEvents bus on Kafka (through the API-server service proxy) | read-only |
| `adhar gitops` | `status`, `sync`, `rollback`, `repo`, `workflow`, `resolve` | Argo CD Application operations | Application patch |
| `adhar metrics` / `logs` / `traces` | `list`, `alert`, `dashboard`, `export` / `stream`, `search`, `export` / `search`, `list`, `analyze`, `export`, `config` | Prometheus/Mimir, Loki, Tempo reads | read-only |
| `adhar health` | `check`, `checks`, `report`, `history` | component-level readiness probes | read-only |
| `adhar policy` | `list`, `status`, `apply`, `validate`, `export`, `delete` | Kyverno inventory & results; apply through the control plane | read / XR |
| `adhar batch`, `adhar workflow`, `adhar release` | run/hold/restart… / submit/approve/retry… / promote | batch jobs (design 0025), Argo Workflows runs (0026), Kargo promotions | API calls as the user |

**Tier B — packaged mechanics (no CLI verb needed).** The ADR's "shipped, not suggested" mechanisms are *installed via the GitOps ApplicationSet* and run on schedules:

- **Velero** (`packages/core/velero/`) — cluster-state backup to object storage; on in production, off in the local core. Installs into `adhar-system` (ADR-0011); the CLI discovers the namespace (`k8s.VeleroNamespace()`, overridable by env).
- **CNPG** — every platform `Database` XR composes its CNPG `Cluster` **and** a `ScheduledBackup` with barman WAL + base backups into the object store (`s3://adhar-backups/cnpg/<name>`), so PITR is per database (`compositions/database/local-cnpg.yaml`).
- **Crossplane Operations** (`platform/controlplane/configuration/operations/`) — `backup-cronoperation.yaml` (`0 2 * * *`, emits a `velero.io/v1` Backup), `secret-rotation-cronoperation.yaml`, `reconstructability-drill.yaml` (the < 1h rebuild SLO drill), `table-maintenance-cronoperation.yaml`, `drift-watchoperation.yaml` — see [design 0005 §5](0005-crossplane-v2-namespaced.md).
- **OpenCost / OnCall / kube-prometheus** (`packages/observability/`) — cost attribution per namespace, incident routing, alert rules shipped *with* the packages.
- **`adhar-credential-rotation`** — the day-0 rotation of bootstrap credentials (on in production).

## 3. Status is one command (`cmd/get/status.go`, `platform_health.go`)

`runGetStatus` builds a `*kubernetes.Clientset`, calls `collectPlatformStatus`, and renders a table (or `--output json|yaml`). The aggregate model:

```go
// cmd/get/status.go
type PlatformStatus struct {
    OverallStatus  string
    CoreServices   []ServiceStatus   // ArgoCD, Gitea, Cilium Gateway (envoy DS), Cilium, Crossplane
    Nodes          NodeStatus
    Workloads      WorkloadStatus
    Resources      ResourceStatus
    NetworkStatus  NetworkStatus
    HealthScore    int               // 100, minus penalties per NotReady node / degraded service / failed pod
    Warnings, CriticalIssues []string // CrashLoopBackOff → critical; ImagePullBackOff/Failed → warn
    Platform []PlatformConditionInfo  // AdharPlatform CR conditions
    Packages *PackageHealthSummary    // ArgoCD Application health roll-up
    URLs     []AccessURL              // HTTPRoute hostnames → browsable https URLs
}
```

`collectCoreServicesStatus` probes fixed selectors in `adhar-system` (e.g. `app.kubernetes.io/name=argocd-server`, `app=gitea`, `app.kubernetes.io/name=cilium-envoy` for the Gateway data path, `app=crossplane`), preferring a Deployment and falling back to DaemonSet (Cilium/Envoy). `attachPlatformHealth` then enriches the struct **best-effort** (15s budget) via a controller-runtime client with the platform scheme (`platform/k8s.GetScheme()`):

- `collectPlatformConditions` — reads `AdharPlatformList[0].Status.Conditions` (`Ready`, `ArgoCDReady`, `GatewayReady`, `GiteaReady`, `CrossplaneReady`, `GitOpsReady`) — returns `nil` on a non-Adhar cluster so `get status` still works everywhere.
- `collectPackageHealth` — lists `argov1alpha1.ApplicationList` in `adhar-system` and rolls up `Healthy`/`Progressing`/`Degraded` counts (the ADR's "per-package ArgoCD health"). This is the same condition set derived by the controller's `syncConditions` ([design 0001 §7](0001-management-cluster-first.md)).
- `collectAccessURLs` — enumerates `gateway.networking.k8s.io/v1` `HTTPRoute` hostnames, skipping wildcards/`localhost`, and formats `https://<host>:<port>` using `AdharPlatform.Spec.BuildCustomization.Port` (default `8443`).

This is INV-2 in code: one command, three enrichment sources, graceful degradation. Deep diagnosis (`--events`, or Grafana/Hubble/Headlamp per ADR-0010) is a next hop, never a prerequisite.

## 4. Upgrades — converge-and-diff (`cmd/upgrade/upgrade.go`)

`adhar upgrade` is the flagship as-built realisation of ADR §3 and is fully implemented. It reuses the controller's reconcilers directly rather than reimplementing install logic. `runUpgrade`:

1. **Resolve the platform.** Load `~/.kube/config`, build a `client.Client` with `k8s.GetScheme()`, `Get` the `AdharPlatform` (default name `adhar`; if absent and exactly one platform exists, adopt it — else demand `--name`).
2. **Phase 1 — converge foundation** (unless `--skip-foundation`/`--diff-only`). Construct an `adharplatform.AdharPlatformReconciler{Client, Scheme, Config: platform.Spec.BuildCustomization, TempDir, StackDir, RepoMap}` and run `controllers.EnsureCRDs` then the embedded-manifest reconcilers **in the same fixed order as bootstrap** ([design 0001 §5](0001-management-cluster-first.md)):
   ```go
   steps := []step{{"gateway-api-crds", r.ReconcileGatewayAPICRDs}, {"cilium", r.ReconcileCilium}, {"gateway", r.ReconcileGateway}}
   if platform.Spec.BuildCustomization.EnableHAMode { steps = append(steps, step{"cnpg", r.ReconcileCNPG}) }
   steps = append(steps, step{"argocd", r.ReconcileArgo}, step{"gitea", r.ReconcileGitea}, step{"crossplane", r.ReconcileCrossplane})
   ```
   Each is idempotent Server-Side Apply (`FieldManager="adhar"`, `ForceOwnership`): unchanged manifests are no-ops; changed components roll to this binary's embedded versions. This is why "foundation and catalog are one platform version."
3. **Phase 2 — stack diff.** The stack is resolved first (`--stack-dir` → `$ADHAR_STACK_DIR` → the stack embedded in the binary). `diffStack` reads Gitea admin creds (`utils.GetSecretByName(..., GiteaAdminSecret)`), then for `packages` and `environments` clones the adhar-controlplane Gitea repo through the Gateway (self-signed TLS tolerated), stages the local tree **exactly as seeding would** (`reconciler.StageStackAsSeeded` — host rewrite, templates, and for `packages` the merged platform ApplicationSet with marketplace toggles via `InjectMergedPlatformAppSet`) and runs `gitDiffNames` between the clone and the staged tree, classifying each change. Because the stack is pre-rendered manifests ([ADR-0004]), **the Git diff *is* the cluster diff**. The summary prints per-repo changed-file counts (capped at 40). `--diff-only` stops here.
4. **Phase 3 — push + sync.** On confirmation (`--yes` skips the `[y/N]` prompt), `reconciler.ApplyPlatformStack(ctx, &platform)` clears `Status.Gitea.RepositoriesCreated` in memory and re-runs `applyPlatformStack` — pushing the staged stack to Gitea (a push carries the **whole** tree: read `git status -- platform/stack/` first, because `prune: true` deletes what the tree no longer declares), re-applying the provider-selected ApplicationSet, and requesting an ArgoCD refresh ([design 0001 §6](0001-management-cluster-first.md)). Progress is then tracked with `adhar get status`.

Credentials are never echoed: `cloneGiteaRepo` errors are passed through `sanitize(out, password)`. Tests: `TestGitDiffNames`, `TestGitDiffNamesIdentical`, `TestSanitize`, `TestUpgradeOnlyWarnsAboutChurnWhenItPushed` (`cmd/upgrade/upgrade_test.go`), plus `stage_parity_test.go` (the diff uses the same staging as the push) and `logger_guard_test.go`.

## 5. Package churn follows ADR-0014 (`cmd/stack/`, `cmd/apps/`)

Enable/disable of *platform* packages is the `enabled: "true"` selector gate in `platform/stack/adhar-appset-*.yaml`, edited by `adhar stack enable|disable` and pushed via `adhar upgrade` — never a live imperative change (ADR §4: ad-hoc `kubectl delete` of platform packages is off the paved road; ArgoCD `selfHeal` reverts it). For *user* applications, `cmd/apps/` provides the sanctioned lifecycle:

- `application deploy <name>` (`--template` + `--param`, `--repo`, `--file`, `--wait`) — builds a `platform.adhar.io/v1alpha1` **`Application`** XR ([design 0005](0005-crossplane-v2-namespaced.md); every Application composes a `Repository` for its source) and SSA-applies it; `--wait` polls health via `waitForApplicationReady`. Templates are the Backstage-format templates of the Gitea `adhar/adhar-templates` mirror, the same collection the Console offers (`application templates` lists them).
- `application bind <app> <service>` — binds a backing service's connection Secret into the application.
- `application scale <name> --replicas=N` / `restart <name>` — issue a Deployment `UpdateScale` subresource call / rolling restart (imperative; appropriate for user workloads in their own namespaces, subject to the app's own ArgoCD policy if managed).
- `application delete <name>` — deletes the `Application` XR via the dynamic client (`applicationGVR = platform.adhar.io/v1alpha1/applications`), with a `[y/N]` confirmation.
- `application list`/`status` — read `Application` XRs and summarise sync/health (including the paved-road CI state).

## 6. Cluster day-2 (`cmd/cluster/{scale,upgrade}.go`)

Infrastructure-level day-2 (distinct from the platform `adhar upgrade`) is delegated to the provider abstraction (`platform/providers`, [ADR-0022](../adr/0022-custom-clusters-no-managed-k8s.md)):

- `adhar cluster scale <name> --workers=N [--node-group workers] [-p provider]` → `resolveClusterProvider` locates the cluster by name/ID across configured providers, then `prov.ScaleNodeGroup(ctx, clusterID, nodeGroup, N)`. Scale-up provisions instances and joins them with kubeadm; scale-down drains, removes, then deletes.
- `adhar cluster upgrade <name> --version=X.Y.Z` → `prov.UpgradeCluster(ctx, clusterID, version)` — kubeadm-over-SSH (control plane first, then workers) for self-managed clusters, or the cloud API for managed ones.

`adhar fleet upgrade` rolls a version across every registered data plane in canary waves, and `adhar fleet drift` lists planes whose version differs from the hub. All are direct provider-API mutations (there is no GitOps representation of node counts / K8s version for imperatively-managed clusters); policy (target counts, versions) is the operator's, supplied by flag or `--file` config.

## 7. Backup / DR — shipped, read via CLI (`cmd/backup/`, `cmd/restore/`)

Per ADR §2 the *mechanism* is packaged and scheduled (Tier B, §2); the CLI is a **read/trigger** surface over Velero and CNPG:

- `adhar backup create` / `list` / `status` / `verify` / `delete` — `velero.io/v1` `Backup` CRs (`backupGVR`) in the discovered Velero namespace, via the dynamic client; a missing CRD yields a friendly "velero not present" error (`cmd/backup/`).
- `adhar backup schedule create|list|delete|enable|disable` — Velero `Schedule`s.
- `adhar restore create --from-backup <b>` / `list` / `status`, and the scoped `full` / `selective` / `database` / `config` / `verify` — `velero.io/v1` `Restore` CRs (`cmd/restore/`), the imperative half of the DR runbook.
- `adhar database backup|restore` — on-demand CNPG `Backup` / recovery for one `Database`; `adhar env backup|restore` — a Velero backup scoped to one environment.

The **DR model itself is INV-4**: because Git (via Gitea) + the secret store + object storage hold all durable state, restore = `adhar up` (re-bootstrap the foundation + re-seed the ApplicationSet, [design 0001](0001-management-cluster-first.md)) + a Velero/CNPG data restore. The `reconstructability-drill.yaml` CronOperation exercises the < 1h SLO on a schedule. Barman backups survive a prune in the object store, which is what made the 2026-10-11 recovery of nine pruned databases possible.

## 8. Cost & incident — in the box (packaged)

No imperative command is required (ADR §5):

- **OpenCost** (`packages/observability/opencost/`) — per-namespace/workload spend attribution, on in production (off in the local core); `adhar cost` / `adhar cost breakdown` read it against declared budgets.
- **OnCall + kube-prometheus** (`packages/observability/{oncall,kube-prometheus}/`) — Grafana alerting routes incidents; alert rules ship with packages, not as operator homework. `adhar metrics list --query <promql>` gives an ad-hoc read into the same Prometheus.

## 9. Runbooks — definition-of-done

`docs/PRODUCTION.md` carries the operational procedures (HA, hardening, backup/DR, upgrade). ADR §6 makes a capability without its runbook section *incomplete*; the roadmap's cross-cutting commitment is that every feature ships with docs. This design doc + PRODUCTION.md are the day-2 documentation pair.

## 10. GitOps-first write discipline (summary)

| Command | Effect | Reverted by ArgoCD selfHeal? |
|---|---|---|
| `adhar upgrade` | Gitea push + foundation SSA | No — Git *is* the source of truth |
| `adhar stack enable/disable` | local file edit only | N/A — nothing reaches the cluster until `adhar upgrade` |
| `adhar stack sync`, `gitops sync` | Application refresh / sync operation | No — requests ArgoCD to act |
| `adhar application deploy/delete`, `database`, `bucket`, `cache`, `repo`, `secrets create/rotate` | XR create/delete (control plane) | No — reconciled by Crossplane, not the platform appset |
| `adhar application scale/restart` | Deployment `UpdateScale` / restart | Only if that Deployment is ArgoCD-managed with selfHeal |
| `adhar backup create`, `restore create/full/…` | Velero `Backup`/`Restore` CR | No — Velero, not appset-managed |
| `adhar cluster scale/upgrade`, `fleet upgrade` | provider API | N/A — no GitOps representation |
| `adhar get *`, `health`, `metrics`, `logs`, `traces`, `cost`, `compliance`, `events` | read-only | N/A |

The rule: platform *packages* must be changed through Gitea (kubectl edits are reverted); *bootstrap* components (Cilium/Gitea/ArgoCD/foundation) are patched directly and then converged by `adhar upgrade`.

## Testing

- **`cmd/upgrade/`** — `TestGitDiffNames`/`TestGitDiffNamesIdentical` cover the diff-name extraction (exit-code-1 handling, temp-prefix stripping); `TestSanitize` asserts credentials never leak into error output; `stage_parity_test.go` pins the diff to the push's staging.
- **`cmd/stack/`** — toggle, companions, verify verdict and contract writing (design 0014 §8).
- **`cmd/apps/`** — scaffold/deploy/template/delete tests (`scaffold_*_test.go`, `deploy_template_test.go`, `delete_keeper_test.go`, `paved_road_test.go`).
- **`cmd/auth/credentials_test.go`** — `TestSessionRoundTrip`, `TestParseClaims` (auth token/session plumbing).
- **`cmd/get/status.go`** paths are exercised live/e2e (`get status` runs in the bootstrap e2e as a smoke check) — the reconciler-side condition derivation it renders is unit-tested in `platform/controllers/adharplatform/conditions_test.go` (`TestSyncConditions`) and the pillar/parity suite (`parity_test.go`, ADR-0015).
- **e2e** (`tests/e2e/bootstrap`, `make e2e`) — a full `adhar up` → verify → `adhar down` cycle; `adhar get status`/`adhar backup list`/`adhar restore velero list` degrade gracefully when a mechanism (e.g. Velero) is absent.
- **Tests to add** — a `backup`/`restore` fake-dynamic-client test, and a guard that no `cmd/` package reintroduces a `TODO: Implement` body that prints success without acting.

## Code & file map

| Path | Responsibility |
|---|---|
| `cmd/main.go` (`AddCommand`) | registers all 45 top-level commands incl. the day-2 surface |
| `cmd/get/status.go` | `runGetStatus`, `PlatformStatus`, core-service/node/workload collection, table/JSON/YAML render |
| `cmd/get/platform_health.go` | `attachPlatformHealth`, `collectPlatformConditions`, `collectPackageHealth`, `collectAccessURLs` |
| `cmd/get/{secrets,applications,cluster,environments,all}.go` | read-only inventory/credential views |
| `cmd/upgrade/upgrade.go` | `runUpgrade` (converge foundation → `diffStack` → `ApplyPlatformStack`), `cloneGiteaRepo`, `gitDiffNames`, `sanitize` |
| `cmd/stack/` | platform-package catalog: `enable`/`disable`/`sync`/`verify`/`conflicts`/`list`/`status`/`describe`/`export` |
| `cmd/{fleet,cost,compliance,events}/` | fleet rollout/drift, showback, compliance evidence, event bus reads |
| `cmd/apps/{apps,deploy,bind,scale,restart,delete,list,status,templates,scaffold}.go` | user-app lifecycle via the `platform.adhar.io/v1alpha1` `Application` XR + Deployment scale/restart |
| `cmd/cluster/{scale,upgrade,helpers}.go` | `ScaleNodeGroup`/`UpgradeCluster` via provider; `resolveClusterProvider` |
| `cmd/backup/{create,delete,list,status,verify,schedule,helpers}.go` | Velero `Backup`/`Schedule` CRs (namespace via `k8s.VeleroNamespace()`) |
| `cmd/restore/{velero,full,selective,database,config,verify}.go` | Velero `Restore` create/list/status + scoped restores |
| `cmd/db/`, `cmd/env/` | `Database` XRs + CNPG backups; environment-scoped Velero backups |
| `cmd/metrics/list.go`, `cmd/health/{check,checks,report,history}.go`, `cmd/secrets/{list,get}.go`, `cmd/policy/{list,status}.go` | read/observe verbs (PromQL, component checks, secret & policy inventory) |
| `platform/controllers/adharplatform/controller.go` | `ApplyPlatformStack` (the upgrade push path), `installCorePackagesSync`, `syncConditions` |
| `platform/stack/adhar-appset-{local,production}.yaml` | `enabled`-gated package churn (ADR-0014) |
| `platform/stack/packages/core/velero/`, `.../data/cnpg/`, `.../observability/{opencost,oncall,kube-prometheus}/` | packaged backup/cost/incident mechanics + schedules/alerts |
| `platform/controlplane/configuration/compositions/database/local-cnpg.yaml` | per-`Database` CNPG cluster + `ScheduledBackup` |
| `platform/controlplane/configuration/operations/{backup-cronoperation,secret-rotation-cronoperation,reconstructability-drill,table-maintenance-cronoperation,drift-watchoperation}.yaml` | scheduled backup / rotation / DR-drill Operations ([design 0005 §5](0005-crossplane-v2-namespaced.md)) |
| `docs/PRODUCTION.md` | operational runbooks (definition-of-done, ADR §6) |

## 11. Failure modes & idempotency

- **`adhar upgrade` on a partially-diverged cluster** — foundation convergence is SSA-idempotent (re-adopts existing objects); the stack push is a force-push + 409-tolerant repo create ([design 0001 §6](0001-management-cluster-first.md)); safe to re-run.
- **Mechanism not installed** (Velero/CNPG absent, non-Adhar cluster) — every reader (`get status`, `backup list`, `restore list`, `collect*Health`) degrades to a friendly message or `nil` rather than crashing (best-effort enrichment, CRD-missing guards).
- **Direct write to an ArgoCD-managed package** — reverted by `selfHeal` on the next sync; the sanctioned path is `adhar stack …` + `adhar upgrade`.
- **`adhar upgrade` carries unintended edits** — the push is the whole staged tree; with `prune: true` a half-finished refactor in the working tree is deployed and can delete live objects (the 2026-10-11 database prune). Mitigation is procedural (read the printed diff and `git status -- platform/stack/`).
- **`adhar upgrade` credential exposure** — cloned Gitea URLs embed basic-auth creds; output is always run through `sanitize` before surfacing.

## 12. Drift & notes (as-built vs. ADR)

- **The Tier-C stub tail is gone.** An earlier revision of this doc recorded a large scaffolded tail (`backup create`, `secrets rotate`/`encrypt`/`audit`, all of `gitops`, `restore full`/`database`/`config`/`selective`, `db backup`/`restore`/`migrate`, `env backup`/`restore`, `pipeline create`, the `auth` sub-verbs) with `// TODO: Implement` bodies that printed success without acting. All of them now act on real APIs (Velero CRs, CNPG `Backup`s, `Secret`/`SecretRotation` XRs, Argo CD Applications, Keycloak's admin API); where an action is impossible through an API the command says so instead (e.g. `auth mfa verify` points at interactive login). The ADR's "every mechanism has a supported command" now roughly holds.
- **`backup create` is a Velero Backup now**, not the filesystem stub it was, so the backup surface is symmetric.
- **`gitops sync`/`rollback` act on Argo CD Applications**; `adhar upgrade` remains the only path that pushes Git.
- **`apps` GVR mismatch resolved.** The CLI targets `applications.platform.adhar.io` and that XRD (`apps.xrd.yaml`, kind `Application`) now exists; the command is `adhar application` with aliases `apps`/`app`. The short-name collision with Argo CD's `Application` is a deliberate trade-off (CLAUDE.md).
- **Package churn has its own command group** (`adhar stack`), which the ADR did not anticipate (design 0014).
- **Velero runs in `adhar-system`**, not `velero` (ADR-0011); the CLI discovers the namespace instead of hard-coding it.
- **Many day-2 packages are production-only.** Velero, OpenCost and OnCall are off in the local core, so INV-5 (laptop↔prod parity of day-2 paths) holds for the commands, not for the mechanisms behind them.
- **Two commands named "upgrade".** Top-level `adhar upgrade` (platform converge-and-diff) and `adhar cluster upgrade` / `adhar fleet upgrade` (K8s version via provider) are different operations; the ADR's "upgrades are a converge-and-diff flow" refers only to the former.
- **`get status` alias `health` shadows the `adhar health` command** — both still exist and overlap; one canonical entry point remains to be chosen.
