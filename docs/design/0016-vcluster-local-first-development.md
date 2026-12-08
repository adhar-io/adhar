# Low-Level Design — vCluster for local-first development and tenancy

Detailed design for [ADR-0016](../adr/0016-vcluster-local-first-development.md).

## 0. Context recap

ADR-0016 makes **vCluster the platform's virtual-cluster primitive**: a certified virtual
cluster (its own API server, controller-manager, CoreDNS, and datastore run as pods in a host
namespace) whose workloads sync down to the host and share its nodes, Cilium CNI, storage, and
images. It gives a developer a clean, disposable cluster in seconds for the things a namespace
cannot isolate — CRDs, admission webhooks, cluster-scoped RBAC, and API-server version — while
reusing the host's capacity. It is the isolation boundary for *Kubernetes itself* (namespaces
isolate workloads; vclusters isolate the cluster), the **local data plane** of ADR-0023, and the
laptop-weight backing for a `Cluster` "give me a cluster" claim (ADR-0005 / ADR-0007).
This doc documents the shipped `core/vcluster` package, the DataPlane controller's `mode: vcluster`
path and the self-service `Cluster` vcluster Composition as built, and how they wire into the rest
of the platform.

## 1. Package layout

The package is a standard Adhar GitOps package under `platform/stack/packages/core/vcluster/`:

| File | Responsibility |
|---|---|
| `values.yaml` | The Helm value overrides the platform sets (ingress off; syncer CPU request 80m). |
| `generate-manifests.sh` | `helm template` the upstream chart → `manifests/install.yaml`. |
| `manifests/install.yaml` | Auto-generated, GitOps-applied render of the vcluster control plane. |
| `adhar-package.yaml` | Marketplace contract (ADR-0014), incl. its `verification:` evidence. |
| `.gitkeep` / `manifests/.gitkeep` | Keep the (otherwise generated) tree in git. |

`generate-manifests.sh` pins the chart and renders it into the shared `adhar-system` namespace:

```bash
CHART_VERSION="0.36.1"
helm repo add loft https://charts.loft.sh --force-update
helm repo update loft
helm template --namespace adhar-system vcluster loft/vcluster \
  -f values.yaml --version ${CHART_VERSION} --include-crds >> manifests/install.yaml
```

This follows the platform's embedded/rendered-manifest convention (ADR-0006 for bootstrap
components; the GitOps packages render statically so ArgoCD applies plain YAML, not a Helm hook
chain). To bump vCluster, re-run the script and commit the regenerated `install.yaml`.

`values.yaml` is deliberately minimal — everything else is the chart default:

```yaml
# vCluster control plane. Ingress is disabled; external access (if needed) is
# routed through the Cilium Gateway API, never nginx.
controlPlane:
  ingress:
    enabled: false
  # cpu request 200m -> 80m: the syncer measured max 50m on the AWS cluster
  # (2026-10-24), the request was 4x use.
  statefulSet:
    resources:
      requests:
        cpu: 80m
```

The rendered `ingress` block confirms it (`enabled: false`, with the chart's stray nginx
`ssl-passthrough` annotations left inert). External reach, when a vcluster needs it, is an
`HTTPRoute` on the Cilium Gateway (ADR-0002) — consistent with every other platform service; the
chart's own ingress path is never used.

## 2. Rendered control plane (`manifests/install.yaml`)

`helm template` produces a self-contained control plane in `adhar-system`:

- **ServiceAccounts** `vc-vcluster` (the syncer identity) and `vc-workload-vcluster` (identity
  stamped onto synced workload pods on the host).
- **`vc-config-vcluster` Secret** — the full vcluster config (key `config.yaml`, base64), mounted at
  `/var/lib/vcluster`; its hash is pinned into the StatefulSet pod annotation
  `vClusterConfigHash` so a config change rolls the pod.
- **RBAC** (§4).
- **Services** `vcluster` (ClusterIP: `443→8443` https, `10250→8443` kubelet) and
  `vcluster-headless` (`publishNotReadyAddresses: true`, for the StatefulSet).
- **StatefulSet `vcluster`** (§3).

### 2.1 Effective vcluster config (decoded from `vc-config-vcluster`)

| Area | Setting | Effect |
|---|---|---|
| Distro | `distro.k8s` image `ghcr.io/loft-sh/kubernetes:v1.36.0` | API server / controller-manager run **embedded in the syncer** (real upstream k8s, v1.36.0). |
| Backing store | `backingStore.database.embedded`, `.etcd.deploy`, `.external` all **false** | Default embedded datastore, persisted to the `data` PVC (§3) — SQLite/embedded, no separate etcd pod. |
| CoreDNS | `coredns.enabled: true`, `embedded: false` | The vcluster runs its **own** CoreDNS deployment (`k8s-app: vcluster-kube-dns`). |
| Networking | `podCIDR: 10.244.0.0/16`, `clusterDomain: cluster.local`, `proxyKubelets.byHostname/byIP: true` | Virtual pod network; kubelet calls (logs/exec) proxied through the syncer. |
| Proxy | `controlPlane.proxy.port: 8443`, `bindAddress: 0.0.0.0` | API server exposed on 8443 inside the pod, fronted by the `vcluster` Service. |
| Service | `controlPlane.service.spec.type: ClusterIP` | No NodePort/LB; reachable adhar-controlplane and via Gateway only. |
| Integrations | cert-manager / external-secrets / istio / kubeVirt / metrics-server all **false** | Off by default; enable per vcluster when a workload needs host↔vcluster sync. |
| Policies | `limitRange: auto`, `resourceQuota: auto`, `networkPolicy: false` | Auto LimitRange/ResourceQuota inside the vcluster; NetworkPolicy off. |
| Telemetry | `telemetry.enabled: true` | Loft anonymous telemetry (chart default). |

### 2.2 Resource-sync directions (`sync`)

The syncer projects a subset of resources between the virtual and host clusters — this is the
"shared nodes, own control plane" mechanic and the source of the ADR's synced-resource caveats:

- **`toHost` (virtual → host, enabled):** `pods`, `services`, `endpoints`/`endpointSlices`,
  `configMaps`, `secrets`, `persistentVolumeClaims`. `pods.rewriteHosts.enabled: true` (an alpine
  init container rewrites `/etc/hosts` on synced pods). **Disabled:** `ingresses`, `namespaces`,
  `networkPolicies`, `persistentVolumes`, `priorityClasses`, `serviceAccounts`, `storageClasses`.
- **`fromHost` (host → virtual):** `events: true`, `csiDrivers/csiNodes/csiStorageCapacities:
  auto`, `storageClasses: auto`. **`nodes.enabled: false`** — the vcluster sees virtual (fake)
  nodes, not the host's, keeping the node view isolated while pods still schedule onto real host
  nodes.

Because pod names are rewritten on the host and some `*.enabled: false` resources are not
projected, packages must be *tested* in a vcluster before being certified "runs in vcluster"
(ADR-0016 consequence), not assumed.

## 3. StatefulSet — the control-plane pod

`StatefulSet/vcluster` (`replicas: 1`, `serviceName: vcluster-headless`,
`podManagementPolicy: Parallel`, `serviceAccountName: vc-vcluster`):

- **initContainer `kubernetes`** (`ghcr.io/loft-sh/kubernetes:v1.36.0`) copies the k8s binaries
  into the shared `binaries` emptyDir — this is where the **virtual API-server version** comes
  from, independent of the host Kind node version (ADR-0016's version-skew testing story).
- **container `syncer`** (`ghcr.io/loft-sh/vcluster-pro:0.36.1`): serves the API on `:8443`
  (`/healthz` liveness, `/readyz` readiness + startup probe, HTTPS). Env includes `VCLUSTER_NAME`,
  `POD_NAME/IP`, `NODE_NAME/IP` (downward API). `securityContext: runAsUser/Group 0`,
  `allowPrivilegeEscalation: false`.
- **Storage:** `volumeClaimTemplates` `data` (`5Gi`, RWO) mounted at `/data`,
  `persistentVolumeClaimRetentionPolicy.whenDeleted: Retain` — the embedded datastore lives here;
  on the local Kind host this binds to `local-path`. Plus emptyDirs `binaries`, `certs`, `tmp`,
  `helm-cache`, and the `vcluster-config` secret mount.
- **Footprint (fits the 8-CPU local profile, ADR-0012):** `requests cpu:80m mem:256Mi ephemeral-storage:1Gi` (CPU lowered from the chart's 200m in `values.yaml`),
  `limits mem:4Gi ephemeral-storage:10Gi`. One helm-sized control plane, seconds to start —
  namespace-grade cost for cluster-grade isolation.

## 4. RBAC

Two tiers, because the syncer manages workloads in its own namespace but reads a few
cluster-scoped objects:

- **Namespaced `Role/RoleBinding vc-vcluster`** (in `adhar-system`): full CRUD on the resources
  it syncs to the host — `pods` (+`attach`/`exec`/`portforward`/`log`/`status`/
  `ephemeralcontainers`), `services`, `configmaps`, `secrets`, `persistentvolumeclaims`,
  `endpoints`, `endpointslices`, `events`, and `apps` (`deployments`/`replicasets`/
  `statefulsets`). This is the syncer's blast radius: **its own namespace only**.
- **`ClusterRole/ClusterRoleBinding vc-vcluster-v-vcluster`**: read `persistentvolumes`
  (get/list) and manage `snapshot.storage.k8s.io` `volumesnapshotclasses`/`volumesnapshotcontents`
  — the minimum cluster scope for CSI/PV awareness. No broad cluster write; the vcluster is an
  *operational* isolation tool, **not** a hostile-tenant security boundary (ADR-0016 ⚠️).

## 5. ApplicationSet wiring & enablement

vcluster is a **wired, `enabled`-gated** package: off in the curated local core, **on in production**
(and dev):

| Generator element source | `enabled` | `manifestPath` |
|---|---|---|
| `platform/stack/adhar-appset-local.yaml` | `"false"` | `core/vcluster/manifests` |
| `platform/stack/adhar-appset-production.yaml` | `"true"` | `core/vcluster/manifests` |
| `platform/stack/environments/local/config.yaml` | `"false"` | `core/vcluster/manifests` |
| `platform/stack/environments/prod/config.yaml` | `"true"` | `core/vcluster/manifests` |
| `platform/stack/environments/dev/config.yaml` | `true` | `core/vcluster` (older unquoted shape; dev/test configs are not under the parity test) |

All target `namespace: adhar-system`, `category: core`. `adhar stack enable vcluster` (then
`adhar upgrade`) is what turns the package on locally — the standard package-lifecycle path
(ADR-0014; a kubectl edit is reverted by ArgoCD selfHeal). The ApplicationSet `selector` on
`enabled: "true"` keeps it out of the curated local core until opted in.

Note that this package and the two paths below are **independent installs of the same chart**:
the package runs one `vcluster` in `adhar-system`; each data plane and each self-service
`Cluster` gets its own vcluster in its own namespace, whether or not the package is enabled.

## 6. Relationship to ADR-0023 (control/data-plane separation) — built

vcluster is the **T1 (local) data plane** in the fleet design, and the path is implemented in
`platform/controllers/dataplane/` ([ADR-0023](../adr/0023-control-dataplane-separation.md)
/ [design 0023](0023-control-dataplane-separation.md)):

- `DataPlaneReconciler.ensureInfra` dispatches on `spec.infrastructure.mode`; for `vcluster`,
  `ensureVCluster` (`infra.go`) applies an **Argo CD Application** `dp-<name>-vcluster` that
  installs the same `loft/vcluster` chart (`vclusterChartVersion = "0.36.1"`, kept in step with
  this package) into the host namespace `dp-<name>` — through Argo CD rather than Helm-in-process,
  so the install is visible, retried and cascade-deleted with the Application. It then waits for
  vcluster's `vc-<name>` kubeconfig Secret and mirrors it for the rest of the controller.
- The host stays the **control plane** (platform services in `adhar-system`); the vcluster is the
  **data plane** where application packages run — so "apps run on a data plane" holds even on a
  laptop, and the registration/placement code paths are exercised at T1 (ADR-0023 decision
  point 5, parity).
- The vcluster is registered as an **ArgoCD destination cluster** (`ensureArgoRegistration`,
  `register.go`) with placement labels including `adhar.io/dataplane-mode: vcluster`; the
  `adhar-workload-clusters` ApplicationSet (`platform/stack/adhar-appset-workload.yaml`) places
  the thin agent set onto it (vcluster planes get `metrics.k8s.io` from vcluster's own
  metrics-server proxy rather than a metrics-server package).

## 7. Relationship to ADR-0005 / ADR-0007 (one API across sizes) — built

The vcluster is the ephemeral/local realization of the durable `Cluster` abstraction.
`platform/controlplane/configuration/xrd/cluster.xrd.yaml` defines
`clusters.platform.adhar.io` (`kind: Cluster`, `scope: Namespaced`, `v1alpha1`), and
`platform/controlplane/configuration/compositions/cluster/vcluster.yaml` is the vcluster-backed
Composition ADR-0016 deferred to Roadmap Phase 2: a team's `Cluster` with provider `VCLUSTER`
composes a `<name>-info` ConfigMap and a provider-helm `Release` of `loft/vcluster` `0.36.1` **in
the XR's own namespace** (a namespaced XR may not own cluster-scoped objects, and keeping the
virtual control plane beside the team's other resources keeps its RBAC and quota inside the team
boundary), exporting its kubeconfig as `vc-<name>` and enabling vcluster's metrics-server
integration. The same claim shape resolves to EKS/AKS/GKE/DOKS/Civo k3s/Kind through the sibling
compositions in `compositions/cluster/`. Its chart, version and values deliberately mirror the
DataPlane controller so the self-service and operator paths produce the same vcluster.

## 8. Adjacent primitives (why vcluster, not the others)

- **`core/Kamaji`** (package present) — hosted control planes as pods, but each still needs
  *worker nodes* joined; right for multi-tenant production node pools, wrong for laptop-scale
  ephemeral clusters. vcluster shares the host's nodes, so it has none to join.
- **Namespaces** (ADR-0011 shared `adhar-system`) — isolate workloads, not CRDs/webhooks/API
  version. Anything installing cluster-scoped machinery belongs in a vcluster.

## 9. Failure modes & day-2

- **Datastore is state.** The embedded datastore lives on the `5Gi data` PVC (`Retain` on delete).
  Ephemeral vclusters should be **rebuilt, not backed up**; a durable one must declare a real
  datastore/backup story (ADR-0021). Deleting the StatefulSet keeps the PVC (retention policy) —
  a stale PVC can shadow a fresh install; delete it explicitly to truly reset.
- **Version skew:** the virtual API server is v1.36.0 (initContainer image; the `Cluster` Composition can override the tag via `spec.parameters.version`) regardless of the host
  Kind version — intended, and the supported way to test workloads against an upcoming k8s minor.
- **Sync edges:** disabled `toHost` resources (ingresses, namespaces, networkPolicies, PVs) and
  host-visible pod-name rewriting are the known fidelity gaps; certify packages *in* a vcluster.
- **Not a hard security boundary:** shared kernel/nodes — hostile-tenant isolation needs Kamaji or
  separate clusters/node pools.

## 10. Testing

- **Parity (`platform/controllers/adharplatform/parity_test.go`):** enforces appset ↔ environment
  generator parity, so the `vcluster` element (path/namespace/category/`enabled`) must stay
  identical across `adhar-appset-local.yaml` and `environments/*/config.yaml` — the drift that
  test guards is exactly the four-row table in §5.
- **Regeneration check (manual/CI):** re-running `generate-manifests.sh` with the pinned
  `CHART_VERSION=0.36.1` must reproduce `manifests/install.yaml` byte-for-byte (modulo the config
  hash) — the guard against hand-edited renders.
- **DataPlane controller** unit tests (`platform/controllers/dataplane/*_test.go`) cover the
  vcluster Application and registration; the vcluster DataPlane mode is live-verified on
  DigitalOcean (vcluster and adopt Ready; composite untested).
- **Still to add:** an e2e assertion in `tests/e2e/bootstrap` that a sample app's
  pods run inside the vcluster (data plane) and **not** directly in `adhar-system`, and that the
  vcluster StatefulSet reaches Ready — see design 0023 §10 (e2e T1).

## 11. Code & file map

| Path | Responsibility |
|---|---|
| `platform/stack/packages/core/vcluster/values.yaml` | Overrides: `controlPlane.ingress.enabled: false`, syncer CPU request 80m. |
| `platform/stack/packages/core/vcluster/generate-manifests.sh` | Render `loft/vcluster` `0.36.1` → `manifests/install.yaml`. |
| `platform/stack/packages/core/vcluster/manifests/install.yaml` | Rendered control plane (SA/RBAC/Services/StatefulSet/config secret). |
| `platform/stack/adhar-appset-{local,production}.yaml` | ApplicationSet generator element (`"false"` local / `"true"` production). |
| `platform/stack/environments/{local,prod,dev}/config.yaml` | Env generator elements (local off; prod, dev on). |
| `platform/controlplane/configuration/xrd/cluster.xrd.yaml` | `Cluster` XRD (ADR-0005). |
| `platform/controlplane/configuration/compositions/cluster/vcluster.yaml` | Self-service vcluster `Cluster` Composition (provider-helm `Release`). |
| `platform/controllers/dataplane/infra.go` | `ensureInfra` → `ensureVCluster`: Argo CD Application installing the chart into `dp-<name>`. |
| `platform/controllers/dataplane/register.go` | `ensureArgoRegistration` — the vcluster as an Argo CD destination with placement labels. |
| `platform/stack/adhar-appset-workload.yaml` | `adhar-workload-clusters` ApplicationSet placing the agent set onto registered planes. |
| `platform/stack/packages/core/Kamaji/` | Hosted-control-plane alternative for node-pool multi-tenancy. |
</content>
</invoke>

## 12. Drift from the ADR (as-built notes)

- **Composition wiring has landed.** ADR-0016 shipped the package and deferred "Composition wiring" to Roadmap Phase 2; both halves now exist — the DataPlane controller's `mode: vcluster` (operator-driven, cluster-scoped `DataPlane`) and the `compositions/cluster/vcluster.yaml` Composition (self-service, namespaced `Cluster`).
- **Three installs of one chart.** The ADR speaks of *the* vcluster package; as built the `core/vcluster` package (one vcluster in `adhar-system`), the DataPlane controller (`dp-<name>`) and the Composition (the XR's namespace) each install `loft/vcluster` 0.36.1 independently. They are kept in step by hand-pinned versions in three places (`generate-manifests.sh`, `infra.go`, the Composition) — no test pins them equal.
- **The package is on in production, off locally.** The ADR's framing is "local-first", but in the shipped profiles the standalone package is enabled in production and opt-in in the local core; local data-plane vclusters come from a `DataPlane`/`Cluster` object, not from the package.
- **The DataPlane controller installs through Argo CD, not `helm template` in-process** as design 0023 originally sketched.
