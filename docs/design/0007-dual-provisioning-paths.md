# Low-Level Design — Dual provisioning paths (imperative provider interface + declarative Crossplane)

Detailed design for [ADR-0007](../adr/0007-dual-provisioning-paths.md). This is the authoritative
as-built design for how Adhar provisions infrastructure through **two deliberate paths**: the Go
`Provider` interface (`platform/providers/`) used to create and operate the management cluster from the
CLI, and the Crossplane control plane (ADR-0005, [design 0005](0005-crossplane-v2-namespaced.md)) used
to manage everything after the management cluster exists. The two meet at a single hand-off point in
`cmd/up/bootstrap.go`.

## 0. Context recap

Adhar provisions in two irreconcilable situations: **day-0** (no cluster exists — something outside
Kubernetes must create the management cluster; a chicken-and-egg no adhar-controlplane controller can solve)
and **day-1+** (the management cluster exists and should manage all further infrastructure
declaratively with reconciliation/drift correction). ADR-0007 keeps **two paths with a defined
hand-off**: the imperative `Provider` interface owns bootstrap + CLI-driven day-2 cluster ops; the
declarative Crossplane control plane owns steady-state workload clusters, databases, networks. The
hand-off rule: *the imperative path's job ends when the management cluster is bootstrapped; anything
that should stay managed belongs to Crossplane.*

## 1. The imperative path — the `Provider` interface

`platform/providers/interface.go` defines a single broad interface every cloud implements. It is
deliberately wide (far beyond "create a cluster") so the CLI is useful standalone without a running
platform:

```go
type Provider interface {
    Name() string
    Region() string
    Authenticate(ctx, *types.Credentials) error
    ValidatePermissions(ctx) error
    // Cluster: Create/Delete/Update/Get/List + GetKubeconfig
    // Node groups: Add/Remove/Scale/Get/List
    // Infra: CreateVPC/CreateLoadBalancer/CreateStorage (+Delete/Get)
    // Lifecycle: UpgradeCluster/BackupCluster/RestoreCluster
    // Health/metrics, Addons, Cost, InvestigateCluster
}
```

The provider-agnostic request/response types (`ClusterSpec`, `Cluster`, `NodeGroupSpec`,
`ControlPlaneSpec`, `NetworkingSpec`, `DomainConfig`, `Credentials`, …) live in
`platform/types/cluster.go`. `ClusterSpec` carries `Provider`, `Region`, `Version`, `ControlPlane`,
`NodeGroups`, `Networking`, `Security`, `Addons`, `Domain`, `Tags`.

### Seven implementations, self-registering

`platform/providers/{aws,azure,gcp,digitalocean,civo,kind,custom}/`. Each `init()` registers a
constructor with the global `DefaultFactory` (`platform/providers/factory.go`), keyed by lowercased
type — this indirection avoids an import cycle between `provider` and the impls:

```go
// platform/providers/kind/provider.go
func init() {
    provider.DefaultFactory.RegisterProvider("kind", func(config map[string]interface{}) (provider.Provider, error) { … })
}
```

Registration only happens for packages that are blank-imported. `cmd/main.go` and
`cmd/up/production.go` pull in all seven (`_ "adhar-io/adhar/platform/providers/aws"` …) so the
factory is fully populated before provisioning. `Factory.CreateProvider(type, config)` looks up the
constructor; `SupportedProviders()`/`IsSupported()`/`GetProviderInfo()` back the `adhar provider
list|info` commands defined in `platform/providers/provider.go` (`NewProviderCommand`) — which no
command tree mounts any more (see Drift).

An eighth implementation, **`ProvidedProvider`** (`platform/providers/provided.go`), is not
factory-registered: `ProvisionEnvironment` substitutes it for the cloud provider when the environment
says `clusterMode: provided` (§1.1). `GetProviderInfo` is a static capability catalog (per-cloud
`Capabilities`, `RequiredCredentials`, `SupportedRegions`, `CostModel`) — the parity/capability doc
ADR-0007 asks for, in code.

### 1.1 Cluster modes: compute, managed, provided (ADR-0022)

The default provisioning strategy across all real clouds is **raw compute + kubeadm**, not the managed
Kubernetes service. Shared machinery lives in `platform/providers/kubeadm.go`: `KubeadmNodePrepScript`
(containerd + `pkgs.k8s.io` kubelet/kubeadm/kubectl, swap off, no CNI, kube-proxy skipped),
`EnsureClusterSSHKey`/`SSHRun`, `WaitForNodePrep`, `KubeadmInitMaster`, `KubeadmJoinWorker`,
`FetchAdminKubeconfig`, `KubeadmUpgradeCluster`. AWS's `provider_cluster.go` drives exactly this:
provision EC2 → `WaitForNodePrep` → `KubeadmInitMaster` → `KubeadmJoinWorker`, yielding a cluster whose
nodes stay `NotReady` until the platform bootstrap installs Cilium (identical to the Kind flow;
`KubeadmPodCIDR = 10.244.0.0/16` matches Cilium's expectation).

Every provider understands the same three words, `clusterMode: compute | managed | provided`
(`platform/providers/managed.go`: `ClusterModeCompute/Managed/Provided`, `NormalizeClusterMode`,
`ParseClusterMode`). The service name is implied by the provider:

| Mode | Meaning | Providers |
|---|---|---|
| `compute` (default when unset) | kubeadm on raw instances; `cloudintegration.go` installs the cloud CCM/CSI/StorageClass over SSH after the first joins | AWS, Azure, GCP, DigitalOcean, Civo, custom (custom is compute-only) |
| `managed` | the cloud's hosted Kubernetes: EKS, AKS, GKE, DOKS, Civo k3s; each provider's `managed.go` dispatches create/kubeconfig/node groups/scale/upgrade/health/delete by mode | AWS, Azure, GCP, DigitalOcean, Civo |
| `provided` | the cluster already exists; `ProvidedProvider` adopts it via `kubeconfig:`/`kubeContext:` and refuses every lifecycle call | any `type:` (the cloud still supplies DNS, the DNS-01 solver and Crossplane credentials) |

The old per-cloud spellings (`eks|aks|gke|doks|k3s`) and the `useManagedK8s` boolean were removed on
2026-10-07 and are **rejected** with an error naming the replacement, not mapped (guard:
`platform/providers/clustermode_test.go`). Every shipped `examples/<cloud>-config.yaml` sets
`compute` except Civo's, which sets `managed` (Civo's CCM panics on a kubeadm cluster).

## 2. The CLI entry points (day-0 and day-2)

**Day-0 / bootstrap** — two front doors, both ending at the same controller-driven bootstrap:

- **Local**: `adhar up` → `cmd/up/local.go` `LocalProvisioner` creates the Kind cluster directly
  (Cilium/kube-proxy disabled in `kind.yaml.tmpl`), installs platform CRDs, starts the controller
  manager, and creates the `AdharPlatform` CR.
- **Production/cloud**: `adhar up --config …` → `cmd/up/production.go` builds a `ProviderManager`
  (`NewProviderManager(DefaultFactory)`) and calls `ProvisionEnvironment` /
  `provisionCompletePlatformNew`.

`ProviderManager.ProvisionEnvironment` (`platform/providers/provider.go`) is the imperative
orchestration core: resolve provider type → `buildProviderConfig` → `factory.CreateProvider` →
(dry-run short-circuit) → `buildClusterSpec` → `Authenticate` → `RunPreflight` (quota, image,
volume-attach and capacity checks; a failing check stops before anything is created) or
`ValidatePermissions` → `CreateCluster`, returning a `ProvisionResult{Provider, Cluster}`. The mode is
parsed **before** the provider is built, because `provided` swaps in `ProvidedProvider` and refuses
`--recreate`.

`buildClusterSpec(envConfig)` (same file) is where environment config becomes a `ClusterSpec`:
`ControlPlane.Replicas = 1` (the kubeadm providers bootstrap a single control plane and reject >1 — HA
control planes are roadmap P1); `workerReplicas` comes from `DefaultWorkerCount` in `sizing.go` —
2 on every cloud, 0 for Kind (2 for Kind/custom only in production) — and `nodeGroups:` adds extra pools;
`Networking = {CNI: cilium, PodCIDR: 10.244.0.0/16, ServiceCIDR: 10.96.0.0/12}`; then per-key overrides
from `ResolvedClusterConfig` (`kubeVersion`/`version`, `controlPlaneReplicas`, `workerReplicas`,
`nodeInstanceType`). `buildDomainConfig` and `buildCredentials` complete the spec (credentials here are
placeholder-level — real creds flow through the provider config map / env / secret stores).

**Day-2** — `cmd/cluster/*` (`create`, `list`, `status`, `scale`, `upgrade`, `delete`, `kubeconfig`,
`debug`, `investigate`, `oidc`) all resolve a provider via `DefaultFactory.CreateProvider(name,
providerCfg.ToProviderMap())` and call interface methods directly (`ScaleNodeGroup`, `UpgradeCluster`,
`GetClusterHealth`, `InvestigateCluster`, …). This is the "CLI useful standalone" property: create /
inspect / scale / destroy clusters with no platform running. The in-cluster node autoscaler
(`platform/controllers/autoscaler/`) uses the same interface from inside the management cluster to
grow and shrink compute-mode workers, so day-2 scaling is no longer CLI-only.

## 3. The hand-off — where imperative stops and declarative begins

`cmd/up/bootstrap.go` `bootstrapPlatformOnCluster(ctx, result, envConfig, cfg)` is the single seam. It
takes the `ProvisionResult` from the imperative path and runs the **same** controller-driven bootstrap
used for local Kind:

1. `result.Provider.GetKubeconfig(ctx, result.Cluster.ID)` → write to a temp file → set `KUBECONFIG`
   (the controller's GitOps seeding shells out to `kubectl`, so the env must point at the new cluster).
2. Build a REST config + controller-runtime client (`k8s.GetScheme()`).
3. Install platform CRDs + TLS secret, then create an `AdharPlatform` CR.

Creating that CR is the hand-off: the `AdharPlatform` controller
(`platform/controllers/adharplatform/`) drives **Gateway API CRDs → Cilium → Gateway → ArgoCD → Gitea**,
seeds the GitOps repos and applies the ApplicationSet, then applies the Crossplane control plane, then the adhar-controlplane manager keeps reconciling after the CLI exits. From this
point **the imperative path is done** — nothing it created is continuously reconciled by it; the
management cluster and everything downstream is owned declaratively.

```
adhar up --config                cmd/cluster/*  (day-2, standalone)
   │                                   │
   ▼  ProviderManager                  ▼  DefaultFactory.CreateProvider
CreateCluster (EC2+kubeadm / DOKS…)   Scale/Upgrade/Delete/Investigate
   │  ProvisionResult{Provider,Cluster}
   ▼
bootstrapPlatformOnCluster ── GetKubeconfig ──▶ create AdharPlatform CR   ◀── HAND-OFF
                                                     │
          Cilium → Gateway → ArgoCD → Gitea → ApplicationSet → Crossplane  (adhar-controlplane, reconciled)
                                                     │
                                            ┌────────┴─────────┐
                                    ApplicationSet stack   Crossplane control plane
                                    (105 packages)         (44 XRDs / 66 Compositions)
                                                     │
                              Developer applies Cluster / Database …
                                    (declarative, drift-corrected — ADR-0005)
```

## 4. The declarative path (steady state)

Everything after the hand-off is the Crossplane control plane — fully covered in
[design 0005](0005-crossplane-v2-namespaced.md). What matters for ADR-0007 is the **scope split and
the parity contract**:

- Workload clusters are a namespaced **`Cluster`** XR
  (`platform/controlplane/configuration/xrd/cluster.xrd.yaml`), implemented by one Composition per
  cloud in `configuration/compositions/cluster/`: `aws-eks.yaml`, `azure-aks.yaml`, `gcp-gke.yaml`,
  `digitalocean-doks.yaml`, `civo-k3s.yaml`, `kind-kubernetes.yaml`, plus `vcluster.yaml` (a virtual
  cluster inside the management cluster, ADR-0016). A `DataPlane` (ADR-0023) in `composite` mode
  composes one of these; `vcluster` and `adopt` modes do not. A developer requesting a cluster
  applies a namespaced XR; Crossplane reconciles and corrects drift — exactly what the imperative path
  cannot do.
- Databases/networks/storage/etc. are likewise XRs (`Database`, `Network`, …), never
  the imperative interface. The imperative `CreateVPC`/`CreateStorage`/`CreateLoadBalancer` methods
  exist to support bootstrap and standalone CLI use, **not** as the steady-state API.

**Parity contract (ADR-0007 review checklist).** A new provider must land in *both* places: a
`Provider` implementation (interface + factory registration) **and** a `compositions/cluster/<cloud>`
Composition (plus a `ClusterProviderConfig`). The `GetProviderInfo` capability table and this design
doc are where per-provider capability gaps between the two paths get recorded.

## 5. Ordering, idempotency, failure modes

- **Ordering** is enforced by the hand-off: imperative `CreateCluster` must fully succeed (API server
  answering) before `bootstrapPlatformOnCluster` runs; the `AdharPlatform` controller must finish the
  foundation install and the ApplicationSet before any `Cluster` can be applied (the Crossplane
  control plane is applied after the ApplicationSet).
- **Idempotency**: imperative cluster state is tracked per-provider (e.g. Kind persists a cluster
  registry; kubeadm providers keep SSH keys/state via `ClusterStateDir`/`RemoveClusterState`, and
  rediscover the cluster from cloud tags when the state file is absent — the in-cluster autoscaler
  has no state file).
  Re-running the declarative path is naturally idempotent (SSA + reconciliation).
- **Failure modes**: a failed `CreateCluster` returns before the hand-off, so no half-bootstrapped
  platform. A failed foundation install leaves `AdharPlatform` un-`Ready` and the CLI does not report
  success (see design 0005 §4 — `ControlPlaneApplied` gate). Cloud provisioning failures clean up
  partial infra (AWS `cleanupPartialInfrastructure`).
- **Shared credentials**: both paths consume the same provider credential material (config map / env /
  secret store); ADR-0007's convergence target is workload identity (IRSA / GCP WI / Azure MI), already
  the production default on the Crossplane side (design 0005 §3).

## Testing

- **Unit**: `platform/providers/clustermode_test.go` (mode parsing, removed spellings rejected),
  `provided_test.go`/`provided_wiring_test.go` (the `provided` gates), `managed_test.go`,
  `preflight_test.go`, `pinned_refs_test.go` (`ADHAR_NET_TESTS=1` resolves every pinned upstream
  manifest URL); `platform/providers/digitalocean/compute_test.go` covers the DO compute-mode path;
  `kubeadm.go` helpers (`K8sMinorFromVersion`, script/version derivation) are exercised via provider
  tests. Factory registration is validated implicitly by the blank-import set in `cmd/up/production.go`
  compiling and `SupportedProviders()` returning all seven.
- **e2e** (`make e2e`, `tests/e2e/bootstrap`): the local branch runs the full imperative-Kind →
  hand-off → controller bootstrap → GitOps sync cycle. Cloud provisioning + hand-off is validated
  against live clusters (see MEMORY "DO live verification").
- **Parity/declarative**: the Crossplane side is covered by design 0005's tests (`kubectl get
  compositions` shows the seven `cluster/*`); `platform/controllers/adharplatform/parity_test.go` guards
  the ApplicationSet package parity.
- **Tests to add**: a lint check that every `Provider` factory key has a matching
  `compositions/cluster/<cloud>.yaml`, and that `GetProviderInfo` lists a provider iff it's registered.

## Code & file map

| Path | Responsibility |
|---|---|
| `platform/providers/interface.go` | `Provider` + `ProviderFactory` interfaces, `ProviderConfig`/`ProviderStatus` |
| `platform/providers/factory.go` | `Factory`, `DefaultFactory`, `CreateProvider`/`RegisterProvider`, static `GetProviderInfo` catalog |
| `platform/providers/provider.go` | `adhar provider` CLI; `ProviderManager.ProvisionEnvironment`, `buildProviderConfig`/`buildClusterSpec`/`buildDomainConfig`/`buildCredentials` |
| `platform/providers/kubeadm.go` | compute-mode shared machinery (node-prep script, SSH, kubeadm init/join/upgrade, drain/retire, scale plan, state dir) |
| `platform/providers/managed.go` | `clusterMode` parsing (`NormalizeClusterMode`/`ParseClusterMode`), version normalisation, exec-plugin kubeconfigs |
| `platform/providers/cloudintegration.go` | idempotent CCM/CSI/StorageClass steps over SSH for compute mode |
| `platform/providers/provided.go` | `ProvidedProvider` — adopts an existing cluster, refuses lifecycle calls |
| `platform/providers/preflight.go` | `RunPreflight` — checks before anything billable is created |
| `platform/providers/{aws,azure,gcp,digitalocean,civo,kind,custom}/` | seven impls; each `init()` self-registers; per-provider `managed.go` dispatches by mode |
| `platform/types/cluster.go` | provider-agnostic `ClusterSpec`/`Cluster`/`NodeGroupSpec`/… |
| `cmd/up/production.go` | cloud/production `adhar up`: `ProviderManager`, `provisionCompletePlatformNew`, blank-imports all providers |
| `cmd/up/local.go` | local `adhar up`: `LocalProvisioner` (Kind) + in-process controller manager |
| `cmd/up/bootstrap.go` | `bootstrapPlatformOnCluster` — **the hand-off** (kubeconfig → CRDs/TLS → `AdharPlatform` CR) |
| `cmd/cluster/*.go` | day-2 imperative CLI (create/list/status/scale/upgrade/delete/kubeconfig/debug/investigate/oidc) |
| `platform/config/config.go` | provider config → `ToProviderMap` |
| `platform/controllers/autoscaler/` | in-cluster node autoscaler; drives `ScaleNodeGroup` through the provider interface |
| `platform/controlplane/configuration/xrd/cluster.xrd.yaml` | declarative `Cluster` API |
| `platform/controlplane/configuration/compositions/cluster/*.yaml` | six per-cloud cluster Compositions + `vcluster` (declarative path) |
| `platform/controllers/adharplatform/` | consumes the hand-off's `AdharPlatform` CR; drives foundation + installs Crossplane |

## Drift & notes (as-built vs. ADR)

- **The two paths use *different* provisioning strategies per cloud, not the same one.** The imperative
  path defaults to **raw compute + kubeadm** (ADR-0022); `clusterMode: managed` now offers EKS too
  (this note used to say AWS rejected it). The declarative `compositions/cluster/` implementations are
  all **managed services**
  (`aws-eks.yaml`, `azure-aks.yaml`, `gcp-gke.yaml`, `digitalocean-doks.yaml`, `civo-k3s.yaml`). So a
  cluster created by `adhar up` on AWS (EC2+kubeadm) is *not* reproducible via `Cluster` on
  AWS (EKS) — the "parity" ADR-0007 asks for is API-surface parity (both paths know each cloud), not
  provisioning-strategy parity. Worth documenting per-provider as ADR-0007's "capability gaps" note
  anticipates.
- **`buildCredentials` is a placeholder.** `platform/providers/provider.go` fills AWS/GCP/Azure creds
  with literal `"placeholder"` values; real credential resolution happens in each provider's config
  parsing (env vars / config file / secret stores), not here. The ADR's "share credentials" claim is
  true at the config-map level, but the `ProviderManager` credential builder itself is a stub.
- **Local `adhar up` bypasses `ProviderManager`.** The Kind path uses a dedicated `LocalProvisioner`
  (`cmd/up/local.go`) rather than `ProviderManager.ProvisionEnvironment`; only the cloud/production
  path (`cmd/up/production.go`) goes through the factory-driven provisioning core. Both converge on the
  same `AdharPlatform`-CR hand-off.
- **`adhar provider` is not reachable.** `NewProviderCommand` (`platform/providers/provider.go`) is
  defined but no command tree mounts it (`cmd/main.go` registers no `provider` command), so
  `adhar provider list|info|configure|test` does not exist in the binary; `configure`/`test` were
  stubs anyway ("will be implemented in a future version" / a hard-coded success). Provider onboarding
  is config-file driven (`adhar config create`, `examples/<cloud>-config.yaml`).
- **A third mode, `provided`, adds a path with no provisioning at all.** It sits outside both of
  ADR-0007's paths: nothing is created imperatively and nothing is composed; `adhar down`, `--recreate`
  and the autoscaler all refuse to act on the cluster.
- **Stale comment**: `platform/providers/aws/managed.go` still says "`useManagedK8s: true` (or
  `clusterMode: eks`)" although both are now rejected.
