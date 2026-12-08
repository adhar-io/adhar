# Low-Level Design — Custom clusters on raw cloud compute (no managed Kubernetes)

Detailed design for [ADR-0022](../adr/0022-custom-clusters-no-managed-k8s.md). This is the authoritative
as-built description of how Adhar builds a conformant Kubernetes cluster from raw cloud VMs — SSH-driven
**kubeadm** on containerd, kube-proxy skipped so the platform's Cilium install replaces it — across every
cloud provider, selected by `clusterMode: compute` (the default). The cloud's managed Kubernetes is the
explicit `clusterMode: managed` opt-in, now offered on every cloud, and `clusterMode: provided` installs onto
a cluster the platform does not own. It maps the shared `kubeadm.go` / `cloudintegration.go` / `managed.go`
machinery, the per-provider compute flows (DigitalOcean as the reference), cloud integration (CCM/CSI and the
node-local default StorageClass), idempotent adoption, and the day-2 scale/upgrade/delete paths.

> **As-built status (re-verified against v0.1.82, 2026-12-08).** Compute mode is the default on all five
> clouds plus `custom`; only DigitalOcean is live-verified end to end, AWS/Azure/GCP/Civo were brought up live
> at least once and are unit-tested. The `useManagedK8s` boolean this document originally described was
> **removed on 2026-10-07** and is now refused (see §2).

## 0. Context recap

Managed control planes (EKS/AKS/GKE/DOKS/Civo) cost money per cluster, differ per provider, and hide the
API-server flags the platform most needs — above all the OIDC issuer trust for the platform's own Keycloak
([ADR-0008](../adr/0008-keycloak-platform-identity.md)). ADR-0022 decides Adhar clusters are **custom
clusters built from cloud primitives** (VMs + network + LB) with a lightweight, upstream-conformant
Kubernetes, so every cluster — local Kind, cloud, on-prem — runs the same distribution and the platform
owns every flag. The as-built distribution is **kubeadm** (not the ADR's proposed k3s — see Drift), which
makes cloud clusters bit-for-bit identical to the local Kind flow: containerd + systemd cgroups, no CNI,
`--skip-phases=addon/kube-proxy`, and Cilium installed later by the platform bootstrap with
`kubeProxyReplacement`.

## 1. Invariants

- **INV-1** Raw compute is the **default** on every cloud (`clusterMode` unset ⇒ `compute`); the cloud's
  managed Kubernetes is the opt-in `clusterMode: managed` (EKS, AKS, GKE, DOKS, Civo k3s). `provided` builds
  nothing and owns nothing. Every shipped example config sets `compute` except Civo's, which sets `managed`.
- **INV-2** A compute cluster is byte-compatible with the Kind flow: containerd + systemd cgroup driver,
  swap off, **kube-proxy skipped**, **no CNI preinstalled**. Nodes report `NotReady` until the platform
  bootstrap installs Cilium; the cluster is "created" the moment the API server answers.
- **INV-3** Every kubeadm step is **idempotent** and every VM is **adoptable** — an interrupted `adhar up`
  re-runs without duplicating infrastructure (guards keyed on `/etc/kubernetes/*.conf`, droplet/instance
  tags, and the cloud-init marker).
- **INV-4** The per-cluster SSH key is generated once and persisted under `~/.adhar/clusters/<name>/`; all
  kubeadm orchestration is SSH from the CLI host, never an adhar-controlplane agent.
- **INV-5** The Kubernetes minor is pinned from `spec.Version` (falling back to `KubeadmDefaultK8sMinor`,
  which is now DERIVED from `globals.DefaultKubernetesVersion` — `v1.37.0` ⇒ `1.37` — so the two cannot
  drift; `TestKubeadmDefaultMinorMatchesGlobals`), and the same pin drives node prep, join, and upgrade. A
  node added later by `adhar cluster scale` or the node autoscaler takes its version from the running control
  plane (`ControlPlaneVersion`).

## 2. Mode selection — `clusterMode: compute | managed | provided`

`config.yaml` → the provider block's `clusterMode` (or `cluster_mode`, top level or nested under `config:`)
is the single canonical switch. Every provider reads it through the same parser in
[platform/providers/managed.go](../../platform/providers/managed.go):

```go
// platform/providers/managed.go
func NormalizeClusterMode(raw string) (string, error) {
    switch m := strings.ToLower(strings.TrimSpace(raw)); m {
    case "", ClusterModeCompute:  return ClusterModeCompute, nil   // DEFAULT
    case ClusterModeManaged:      return ClusterModeManaged, nil
    case ClusterModeProvided:     return ClusterModeProvided, nil
    case "eks", "aks", "gke", "doks", "k3s":                       // REJECTED, not mapped
        return "", fmt.Errorf("clusterMode %q names a cloud service; ... use %q ...", m, ..., ClusterModeManaged)
    ...
}
// ParseClusterMode refuses a `useManagedK8s` key outright:
//   "useManagedK8s has been removed: set "clusterMode": "managed" (or "compute") instead"
```

Rejecting rather than mapping is deliberate: a stale `clusterMode: gke` that silently resolved to compute
would build a kubeadm cluster for someone who asked for GKE. Helpers: `ClusterModeIsManaged`,
`ClusterModeIsProvided`, `ClusterLifecycleIsOurs` (false for `provided` — every destructive caller checks
it), `ManagedVersion`, `ExecKubeconfig`.

| Provider | Default (compute) | `clusterMode: managed` | Cloud integration (compute, §5) |
|---|---|---|---|
| digitalocean | droplets + kubeadm (`compute.go`) | DOKS (`provider.go`) | CCM v0.1.62 + CSI v4.14.0, `adhar-block` (demoted) + `adhar-local` default |
| civo | instances + kubeadm (`compute.go`) | Civo k3s — **the shipped default** in `examples/civo-config.yaml` | API Secret + `adhar-local` only; **no CCM/CSI** (they need the managed API); edge via host-network Gateway |
| aws | EC2 + kubeadm (`provider_cluster.go`, `provider_compute.go`) | EKS (`managed.go`) | AWS CCM chart 0.0.9 + EBS CSI chart 2.40.0 + `adhar-local` default |
| azure | VMs + kubeadm (`provider.go`) | AKS (`managed.go`) | cloud-provider-azure 1.32.0 (image v1.32.9) + Azure Disk CSI v1.32.0 + `adhar-local` default |
| gcp | GCE + kubeadm (`provider.go`) | GKE (`managed.go`) | cloud-provider-gcp manifest + PD CSI + `adhar-local` default |
| custom | BYO hosts + kubeadm (`provider.go`) | n/a — always self-managed | local-path-provisioner v0.0.31; edge via host-network Gateway |
| any (`provided`) | — | — | none: `ProvidedProvider` (`provided.go`) adopts an existing cluster and refuses every lifecycle call |
| kind (local) | Kind node, CNI/kube-proxy off | n/a | local-path storage |

The two modes that BUILD a cluster share the same operations: each cloud's `managed.go` (DigitalOcean and
Civo inside `provider.go`) dispatches create / kubeconfig / node groups / scale / upgrade / health / delete
by mode. `provided` is covered in CLAUDE.md and `examples/provided-config.yaml`; it replaces the cloud
provider for cluster operations only (DNS, DNS-01 and Crossplane credentials still come from the configured
cloud).

## 3. Shared kubeadm machinery (`platform/providers/kubeadm.go`)

One provider-agnostic file holds the "compute mode" toolkit; every cloud's compute path imports it as
`provider`, together with `cloudintegration.go` (§5) and `managed.go` (§2). The pieces:

**Version pinning.** `K8sMinorFromVersion("v1.34.2") == "1.34"` (empty/garbage → `KubeadmDefaultK8sMinor`,
derived from `globals.DefaultKubernetesVersion`, today `"1.37"`). Selects the
`pkgs.k8s.io/core:/stable:/v<minor>` apt stream.

**Node prep (user-data).** `KubeadmNodePrepScript(k8sMinor)` returns the bash the cloud runs as VM
user-data / startup script (or, for `custom`, uploaded base64 over SSH). It: loads `overlay`/`br_netfilter`,
sets the bridge-nf + `ip_forward` sysctls, `swapoff -a`, installs **containerd** with
`SystemdCgroup = true`, installs `kubelet/kubeadm/kubectl` from the pinned minor stream and `apt-mark hold`s
them, then `touch`es the completion marker `KubeadmCloudInitMarker` (`/var/lib/adhar/cloud-init-done`).
No CNI, no kube-proxy — deliberately identical to the Kind node. Since then it also pre-pulls the Cilium
`CriticalPathImages` in the background (so the download overlaps `kubeadm join`), writes an issuer-less
structured authentication config for the API server (`nodePrepAuthnConfig`, ≥ 1.34), and `TuneImagePulls`
raises kubelet image-pull parallelism and `maxPods: 250` (the default 110 was a hard ceiling for this
platform).

**Per-cluster SSH key.** `EnsureClusterSSHKey(name)` loads-or-generates an ed25519 keypair under
`ClusterStateDir` (`~/.adhar/clusters/<name>/id_ed25519`, `0600`) and returns an `ssh.Signer` plus the
`authorized_keys`-format public key the provider registers on the VMs. `LoadClusterSSHKey` fails loudly if
the cluster was created from another machine; `RemoveClusterState` cleans up on delete.

**SSH exec.** `SSHRun(signer, user, ip, cmd, timeout)` dials `<ip>:22`, wraps in `sudo bash -c '…'` when the
user is not root, uses `InsecureIgnoreHostKey` (hosts are freshly minted by us), and enforces the timeout via
a goroutine + `select`. `WaitForNodePrep` polls `test -f <marker>` until the prep script has finished.

**Control-plane init** — `KubeadmInitMaster(signer, user, publicIP, privateIP, podCIDR, apiServerExtraArgs,
nodeName...)`. When node prep wrote the authentication-config file, init runs from a generated
`kubeadm init --config=/var/lib/adhar/kubeadm-init.yaml` (`kubeadmInitConfigYAML`, `kubeadm.k8s.io/v1beta4`)
carrying `--authentication-config` and its hostPath mount; otherwise it falls back to the flag form:

```
test -f /etc/kubernetes/admin.conf || kubeadm init \
  --pod-network-cidr=10.244.0.0/16 \        # KubeadmPodCIDR (default; env `podCIDR` wins — Cluster Mesh)
  --skip-phases=addon/kube-proxy \          # Cilium's kubeProxyReplacement takes over
  --control-plane-endpoint=<publicIP> \
  --apiserver-cert-extra-sans=<publicIP>,<privateIP>
```

The `test -f … ||` guard makes re-init a no-op (INV-3). It then idempotently patches the static-pod
`kube-apiserver.yaml` to add `--kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname` (cloud node
hostnames are not DNS-resolvable by the API server, so `kubectl logs/exec` would break without it), applies
any `ApplyAPIServerExtraArgs` and the longer leader-election lease settings (`ApplyControlPlaneLeaseArgs`,
for kube-controller-manager and kube-scheduler), and returns a fresh
`kubeadm token create --print-join-command`.

**Worker join** — `KubeadmJoinWorker` runs `test -f /etc/kubernetes/kubelet.conf || <joinCmd>` (idempotent).
`KubeadmJoinedNodes` asks the control plane which nodes exist (by name AND address), so a re-run skips
already-joined workers without SSHing to them, and `PlanJoinedWorkers`/`PlanJoinedGroup` reconcile the VM list
against the node list (a VM that is not a node is joined or discarded — see §7).

**Kubeconfig** — `FetchAdminKubeconfig` cats `/etc/kubernetes/admin.conf` and rewrites
`https://127.0.0.1:6443` → `https://<masterIP>:6443` so the CLI/bootstrap can reach the API server from
outside.

**Upgrade** — `KubeadmUpgradeCluster(ctx, signer, user, masterIP, workerIPs, targetVersion)` switches the apt
stream to the target minor, then control-plane-first: `apt-get install kubeadm` → `kubeadm upgrade apply -y
v<target>` → `apt-get install kubelet kubectl` + `systemctl restart kubelet`; each worker then runs
`kubeadm upgrade node` + the kubelet/kubectl swap. Because init records `--authentication-config` in the
stored ClusterConfiguration, the flag survives `kubeadm upgrade apply`. `LastLines(out, n)` trims SSH output
for error context. Also here: `RetireWorker` (drain + delete node), `WorkerScalePlan`, `JoinCommand`,
`ControlPlaneVersion`, `EnableWorkerKubelet`/`EnableExternalCloudProvider` (§5), and the batch/model pool
registrations (`BatchPoolRegistration`, `WorkerRegistration`).

## 4. Per-provider compute flow (DigitalOcean reference — `digitalocean/compute.go`)

`createComputeCluster(ctx, spec)` is the canonical shape; AWS/Azure/GCP/Civo mirror it with their own
network/instance primitives.

1. **Guard HA** — `spec.ControlPlane.Replicas > 1 || HighAvailability` → error ("compute mode currently
   supports a single control-plane node"). True on every provider today (stacked-etcd HA + LB is not built;
   DO, Civo and `custom` use that wording, AWS "HA control plane not yet supported").
2. **Prep material** — `userData := KubeadmNodePrepScript(K8sMinorFromVersion(spec.Version))`; per-cluster
   tag `adhar-cluster-<name>` (`computeClusterTagPrefix`) plus role tags `adhar-role-master` /
   `adhar-role-worker`.
3. **Cloud fabric (idempotent, adopt-or-create)**:
   - `ensureSSHKey` — `EnsureClusterSSHKey` + register the pubkey with DO (`Keys.Create`, reused by name).
   - `ensureComputeVPC` — configured VPC or a per-cluster `adhar-<name>-vpc`; on CIDR overlap it walks
     alternative `/16`s rather than failing.
   - `ensureComputeFirewall` — creates the cluster tag first (the firewall references it as source/target),
     then opens `22`, `6443`, NodePort `30000-32767` (tcp+udp), `80`/`443` and `10256` from anywhere and
     **all** traffic between tagged members (etcd, kubelet, Cilium VXLAN/health) and within the VPC, all
     egress.
4. **Instances** — control-plane droplet `adhar-<name>-master-1`, then workers from `spec.NodeGroups`
   (default pool = 2 workers when none declared). Droplets already present (matched by name) are **adopted**
   with a log line, not recreated (INV-3).
5. **Bootstrap over SSH** — `WaitForNodePrep` (15-min budget) → `provider.EnableExternalCloudProvider` (§5) →
   `KubeadmInitMaster` on the master; for each worker `WaitForNodePrep` → `provider.EnableWorkerKubelet` →
   `KubeadmJoinWorker` (skipped when `KubeadmJoinedNodes` already lists it).
6. **Cloud integration** — `installDOCloudIntegration` (§5).
7. **Return** a `types.Cluster{Status: Running, Endpoint: https://<masterIP>:6443,
   Metadata:{mode:"compute", …}}` and cache it. The final log reminds that **nodes stay NotReady until the
   platform bootstrap installs Cilium**.

Provider parity (all drive the same `kubeadm.go` helpers, differ only in SSH user and cloud SDK):

| Provider | SSH user (`ComputeSSHUser()`, `<cloud>/compute_ssh_user.go`) | Instance/network primitives | Notes |
|---|---|---|---|
| digitalocean | `computeSSHUser` | godo Droplets / VPC / Firewall, tag-based discovery | reference impl, live-verified |
| aws | `awsSSHUser` | EC2 + VPC/subnets/SGs (`provider_cluster.go`, `nodeUserData` base64) | HA rejected; CCM + EBS CSI (`cloud_integration.go`) |
| azure | `azureSSHUser` | VMs via OSProfile | CCM + Disk CSI; scaled workers take the node group's VM size (`pickWorkerVMSize`) |
| gcp | `gcpSSHUser` | GCE instances + startup-script metadata | CCM + PD CSI |
| civo | `computeSSHUser` | civogo Instances / Network / Firewall | no CCM/CSI in compute mode; host-network Gateway |
| custom | `p.config.SSHUser` | **none — user-supplied hosts**; script uploaded base64; delete = `kubeadm reset -f` | HA rejected; machines never deleted; host-network Gateway |

## 5. Cloud integration — CCM/CSI and storage (the replacement the ADR calls for)

Managed Kubernetes bundled a cloud-controller-manager and CSI driver; a custom cluster must install them so
that (a) `Service type=LoadBalancer` — which the platform's **cloud Gateway** uses
(`resources/gateway/gateway-cloud.yaml`, `type: LoadBalancer`) — yields a real cloud LB, and (b) stateful
platform components get storage. This is now automated on **every** self-managed cloud.

**Kubelet external mode (before init/join).** `provider.EnableExternalCloudProvider` (control plane) and
`provider.EnableWorkerKubelet` (workers) write `KUBELET_EXTRA_ARGS=--cloud-provider=external
--node-ip=<privateIP> …` (`kubeletExtraArgs` in `kubeadm.go`) and restart the kubelet. `--node-ip` is
essential: in external mode the kubelet registers **no** InternalIP until the CCM initialises the node, which
would deadlock scheduling (Cilium can't start without a node IP; the CCM can't schedule until Cilium clears the
`uninitialized` taint) and break `kubectl logs/exec`. Workers also take a CSI startup taint that the CSI node
DaemonSet clears (`StepTolerateCSIStartupTaint`). The external-CCM flag is passed only where a CCM will
actually be installed — Civo compute claims none (`civoComputeHasExternalCCM`), because an absent CCM leaves
every node permanently tainted; `TestProvidersEnableTheExternalCCMOnEveryJoinPath` pins the consistency.

**In-cluster wiring.** [`platform/providers/cloudintegration.go`](../../platform/providers/cloudintegration.go)
provides idempotent `IntegrationStep`s (`StepApplyURL`, `StepApplyKustomize`, `StepHelmInstall`, `StepSecret`,
`StepStorageClass`, `StepClearDefaultStorageClass`, `StepNodeLocalStorageClass`, `StepWaitDaemonSet`, …) that
`ApplyCloudIntegration` runs over SSH on the master with `kubectl --kubeconfig /etc/kubernetes/admin.conf` (no
local tooling). Each cloud lists its own steps in `<cloud>/cloud_integration.go` (DigitalOcean's are in
`compute.go`, `installDOCloudIntegration`):

| Cloud | CCM | CSI | Block class | Default class |
|---|---|---|---|---|
| digitalocean | manifest v0.1.62 + `DO_CLUSTER_VPC_ID` | csi-digitalocean v4.14.0 | `adhar-block` (`dobs.csi.digitalocean.com`), not default | `adhar-local` |
| aws | chart `aws-cloud-controller-manager` 0.0.9 | chart `aws-ebs-csi-driver` 2.40.0 | `adhar-block` | `adhar-local` |
| azure | chart `cloud-provider-azure` 1.32.0 (image v1.32.9) | chart `azuredisk-csi-driver` v1.32.0 | `adhar-block` | `adhar-local` |
| gcp | cloud-provider-gcp manifest (+ cloud config, RBAC) | PD CSI (kustomize ref) | `adhar-block` (`pd.csi.storage.gke.io`, disk type follows the node disk) | `adhar-local` |
| civo (compute) | **none** (needs the managed API) | **none** | — | `adhar-local` |
| custom | none | local-path-provisioner v0.0.31 | — | local-path |

**The default StorageClass is node-local (`adhar-local`, `globals.DefaultStorageClass`), not the cloud's block
class.** `StepNodeLocalStorageClass` installs local-path-provisioner and makes `adhar-local` the default;
`adhar-block` stays installed but demoted. A block volume consumes one of the VM's few data-disk attach slots
(7–8 per VM on DO/Azure) while the enabled packages ask for ~90 PVCs — a live Azure bring-up stalled at 39/75
apps on `exceed max volume count`. Worker disks are 256 GiB for this reason; durability is CNPG replication +
barman backups into the object store, and anything needing a real block device names `adhar-block`. Guards:
`storage_default_test.go`, `storageclass_coverage_test.go`.

**No cloud LB (Civo compute, `custom`).** `provider.GatewayHostNetworkRequired` selects Cilium's Gateway API
host-network mode; the provider reports node public IPs (`GatewayAddressProvider`, Civo's
`GatewayAddresses`) which external-dns publishes, and CoreDNS points `*.<host>` at the nodes' internal
addresses. Built and unit-tested (`gateway_exposure_test.go`); not yet live-verified on Civo.

**Pinned URLs rot.** `ADHAR_NET_TESTS=1 go test ./platform/providers/ -run TestPinnedUpstreamRefs` fetches
every pinned manifest/kustomize ref; the first live Civo bring-up failed after billing because both pins had
404ed.

## 6. Idempotency, adoption & discovery

Compute clusters carry no server-side registry beyond cloud tags, so discovery and re-entrancy are tag- and
file-driven:

- **Adoption** — `computeClusterDroplets` (list by cluster tag) builds a name→droplet map; existing
  master/workers are reused. Combined with the `test -f /etc/kubernetes/*.conf` guards in kubeadm, a
  half-finished `adhar up` resumes cleanly.
- **Discovery** — `listComputeClusters` scans all droplets for the `adhar-cluster-` tag prefix and folds
  them into `types.Cluster`s; `isComputeCluster(id)` (tag-prefix or droplet lookup) is the branch every
  lifecycle method uses to choose the compute vs. managed path (e.g. `GetKubeconfig`, `DeleteCluster`,
  `UpgradeCluster`, `ScaleNodeGroup`, `GetClusterHealth`).
- **Kubeconfig** — `computeGetKubeconfig` finds the master IP by role tag, `LoadClusterSSHKey`s, and
  `FetchAdminKubeconfig`s.

## 7. Day-2 operations on compute clusters

- **Scale** — `ScaleNodeGroup` → `scaleComputeWorkers(ctx, id, nodeGroup, desired)`: plans from the
  control plane's NODE list, not the VM list (`PlanJoinedWorkers`/`PlanJoinedGroup`; an empty node list means
  "could not ask", never "every VM is an orphan"), so a VM that exists but never joined is joined or discarded
  before the "already at N" early return. To grow, mint droplets, `WaitForNodePrep`, `EnableWorkerKubelet`, and
  `KubeadmJoinWorker` with a fresh token (version from `ControlPlaneVersion`); to shrink, `RetireWorker`
  (drain + delete node), then delete the droplet (highest-indexed first). The same node-based planning lives in
  `aws/scale_joined.go`, `gcp/scale_joined.go`, `civo/compute_scale_joined.go`, Azure's `ScaleNodeGroup`, and
  DO's `compute_scale_reconcile.go`.
- **Autoscale** — the **node autoscaler** controller (`platform/controllers/autoscaler/`) moves the worker
  count between `minWorkers` and `maxWorkers` on compute clusters (upstream cluster-autoscaler has no provider
  for kubeadm-on-raw-compute): it adds a node when pods are Pending for capacity (including `exceed max volume
  count`), drains and removes the emptiest idle node, never retires a node holding a node-local volume, and
  lifts its own stale cordons. It also manages the batch and model pools. It refuses a `provided` cluster.
- **OIDC (day 2)** — `provider.EnableClusterOIDC` (`apiserver_oidc.go`) writes Keycloak's issuer into the
  structured authentication config once Keycloak is serving, so Headlamp and `kubectl` can use platform
  identities. `adhar up` runs it after the bootstrap (`cmd/up/production.go`, never fatal) and
  `adhar cluster oidc` re-runs it. Setting `oidcAuth` at creation time is refused (an issuer that does not
  exist yet kept the API server from starting).
- **Upgrade** — `UpgradeCluster` → `upgradeComputeCluster` → `KubeadmUpgradeCluster` (§3): control plane, then
  every worker, in place.
- **Delete** — `adhar down` reads the mode first and leaves a `provided` cluster running. DigitalOcean's
  `deleteComputeCluster`: `Droplets.DeleteByTag`, wait for droplets to vanish, then firewall,
  per-cluster VPC (retrying the 409 while DO still reports membership), cluster/role tags, the registered SSH
  key, and `RemoveClusterState`. The `custom` provider instead runs `kubeadm reset -f && rm -rf /etc/cni/net.d`
  on each host and never deletes the machines.

## 8. Integration with `adhar up` and the platform bootstrap

Day-0 of the management cluster uses the **Go provider interface**, not Crossplane compositions (the
`Cluster` compositions exist for workload clusters — see Drift). `createProductionCluster` → `ProviderManager.ProvisionEnvironment`
([platform/providers/provider.go](../../platform/providers/provider.go)) builds the provider from
`buildProviderConfig(envConfig)`, `Authenticate`s, `ValidatePermissions`, runs the provider `Preflight`
(quota, credentials, CNI for `provided`), and calls `CreateCluster(spec)` — returning a
`ProvisionResult{Provider, Cluster}`. `--recreate` is refused for `provided`. `bootstrapPlatformOnCluster`
([cmd/up/bootstrap.go](../../cmd/up/bootstrap.go)) then `GetKubeconfig`s the cluster, writes it to a temp
`KUBECONFIG`, and runs the identical two-phase bootstrap as local
([ADR-0001](../adr/0001-management-cluster-first.md)): `EnsureCRDs` → self-signed TLS → start the bootstrap
manager → create the `AdharPlatform` CR (`Provider` mapped by `providerNameToEnvironmentProvider`) →
`EnsureControllerManager`, then the day-2 OIDC step above. The controller's foundation installer brings up Cilium with
`kubeProxyReplacement`, which is exactly why node prep skips kube-proxy and installs no CNI — the compute
cluster is deliberately incomplete until the platform completes it, making cloud and Kind converge on one
data path.

## Testing

- **Unit (shared)** — `platform/providers/`: `kubeadm_test.go` (`TestKubeadmDefaultMinorMatchesGlobals`, worker
  scale plan, critical-path pre-pull, kubelet tuning/`maxPods`), `clustermode_test.go` (exactly three modes,
  cloud-service spellings and `useManagedK8s` refused, `provided` never ours), `cloudintegration_test.go`,
  `storage_default_test.go` (`adhar-local` default, `adhar-block` demoted), `external_ccm_consistency_test.go`,
  `joined_scale_plan_test.go`, `gateway_exposure_test.go`, `apiserver_oidc_test.go`, `provided_test.go` /
  `provided_wiring_test.go`, `pinned_refs_test.go` (network-gated by `ADHAR_NET_TESTS=1`).
- **Unit (per cloud)** — `digitalocean/compute_test.go` (`TestComputeK8sMinor`, `TestComputeClusterNameAndTag`,
  `TestLastLines`, `TestAComputeProviderNeverMistakesItsClusterForDOKS`), each cloud's
  `cloud_integration_test.go`, `managed_test.go`, `scale_joined_test.go`, and Azure's
  `scale_discovery_test.go` / `worker_vmsize_test.go`; `platform/controllers/autoscaler/*_test.go` for the
  autoscaler.
- **Compile-time** — `var _ provider.Provider = (*Provider)(nil)` in each provider guarantees the full
  interface (including the compute lifecycle branches) is satisfied.
- **Live** — DigitalOcean is the live-verified reference; AWS, Azure, GCP and Civo have had live bring-ups
  whose defects were fixed back into the code above. There is still no automated cloud e2e (`make e2e` is
  Kind only).

## Code & file map

| Path | Responsibility |
|---|---|
| `platform/providers/kubeadm.go` | shared compute toolkit: `K8sMinorFromVersion`, `KubeadmNodePrepScript`, `EnsureClusterSSHKey`/`LoadClusterSSHKey`/`ClusterStateDir`/`RemoveClusterState`, `SSHRun`/`WaitForNodePrep`, `KubeadmInitMaster`/`KubeadmJoinWorker`/`KubeadmJoinedNodes`/`FetchAdminKubeconfig`, `KubeadmUpgradeCluster`, `RetireWorker`, `PlanJoinedWorkers`, `EnableExternalCloudProvider`/`EnableWorkerKubelet`, `ApplyControlPlaneLeaseArgs`; consts `KubeadmDefaultK8sMinor`, `KubeadmPodCIDR`, `KubeadmCloudInitMarker` |
| `platform/providers/cloudintegration.go` | idempotent CCM/CSI/StorageClass steps run over SSH; `StepNodeLocalStorageClass` |
| `platform/providers/managed.go` | `NormalizeClusterMode`/`ParseClusterMode`, `ClusterModeIsManaged`/`IsProvided`, `ClusterLifecycleIsOurs`, `ManagedVersion`, `ExecKubeconfig` |
| `platform/providers/provided.go` | `ProvidedProvider`: adopt an existing cluster, CNI preflight, refuse every lifecycle call |
| `platform/providers/apiserver_oidc.go` | day-2 Keycloak trust via structured authentication config (`EnableClusterOIDC`) |
| `platform/providers/gateway_exposure.go` | `GatewayHostNetworkRequired`, `GatewayAddressProvider` |
| `platform/providers/digitalocean/compute.go` | reference compute flow: SSH key/VPC/firewall/droplets, `createComputeCluster`, adopt/discover, scale/upgrade/delete, `installDOCloudIntegration` (CCM v0.1.62 / CSI v4.14.0) |
| `platform/providers/digitalocean/provider.go` | `clusterMode` dispatch in `CreateCluster`, DOKS managed path, lifecycle branching on `isComputeCluster` |
| `platform/providers/civo/{compute.go,provider.go,cloud_integration.go}` | Civo compute (kubeadm, no CCM/CSI) + managed k3s |
| `platform/providers/aws/{provider_cluster.go,provider_compute.go,managed.go,cloud_integration.go,scale_joined.go}` | EC2 compute via kubeadm; EKS managed; CCM + EBS CSI |
| `platform/providers/azure/{provider.go,managed.go,cloud_integration.go}` | Azure VM compute via kubeadm; AKS managed; CCM + Disk CSI |
| `platform/providers/gcp/{provider.go,managed.go,cloud_integration.go,scale_joined.go}` | GCE compute via kubeadm; GKE managed; CCM + PD CSI |
| `platform/providers/custom/{provider.go,cloud_integration.go}` | bring-your-own hosts: `prepareHost` (uploaded prep script), kubeadm init/join, local-path, `kubeadm reset` teardown |
| `platform/providers/interface.go`, `factory.go`, `provider.go` | `Provider` interface, factory registration, `ProvisionEnvironment` day-0 entry (preflight, `provided` and `--recreate` gates) |
| `platform/controllers/autoscaler/` | node autoscaler for compute clusters (general, batch and model pools) |
| `cmd/up/{production.go,bootstrap.go}` | production `adhar up -f`: provision → `GetKubeconfig` → platform bootstrap → day-2 OIDC |
| `cmd/cluster/{scale.go,oidc.go,upgrade.go}` | `adhar cluster scale\|oidc\|upgrade` |
| `platform/controllers/adharplatform/resources/gateway/gateway-cloud.yaml` | LoadBalancer Gateway Service that depends on a CCM in compute mode |

## Drift & notes (as-built vs. ADR)

- **Distribution is kubeadm, not k3s.** ADR-0022's Decision names **k3s (server + agents)** as the
  distribution. The entire as-built compute path uses **kubeadm + containerd + Cilium** (chosen for
  byte-parity with the Kind flow). "k3s" survives only as Civo's *managed* service — which is also the mode
  Civo's shipped config selects, because Civo's CCM/CSI work only against its managed API.
- **The management cluster is provisioned by the Go provider interface; Crossplane `Cluster` compositions
  exist for workload clusters.** `compositions/cluster/` now carries `aws-eks`, `azure-aks`, `gcp-gke`,
  `digitalocean-doks`, `civo-k3s`, `kind-kubernetes` and `vcluster` — all MANAGED or virtual clusters. There is
  no Crossplane composition for a kubeadm-on-raw-compute cluster, so the ADR's "swap under an unchanged
  `Cluster` API" holds only between managed services and vcluster, not for the custom path.
- **Managed Kubernetes is now opt-in on every cloud** (`clusterMode: managed`; EKS/AKS/GKE `managed.go`, DOKS,
  Civo k3s). This document previously said AWS/Azure/GCP rejected it — that was true of the removed
  `useManagedK8s` boolean only.
- **CCM/CSI replacement exists on every cloud except Civo compute** (§5); `custom` gets local-path only. The
  ADR's "CCM per cloud" consequence is met. Storage diverges from the ADR's implicit assumption: the default
  class is node-local, and the cloud block class is opt-in by name.
- **No HA control plane anywhere.** Every provider hard-errors on `Replicas > 1`/`HighAvailability`
  (single control-plane node only); stacked-etcd + API LB is the acknowledged missing piece. Size the control
  plane at 4+ vCPU: a 2-core master collapses on leader election (CLAUDE.md, 2026-10-11).
- **Keycloak OIDC on the API server is built, as a day-2 step.** The control plane starts with an
  issuer-less `--authentication-config`; `EnableClusterOIDC` adds Keycloak's issuer once it serves (run by
  `adhar up` and `adhar cluster oidc`). Setting the flags at `kubeadm init` time is refused, because an issuer
  that does not exist yet kept the API server from starting.
- **Only DigitalOcean is live-verified end to end**; the other clouds' compute paths are built, unit-tested and
  have each had at least one live bring-up (`docs/PROVIDER_GUIDE.md` §2.1).
