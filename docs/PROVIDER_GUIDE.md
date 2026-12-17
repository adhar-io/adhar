# Adhar Provider Guide

**What this is for:** how Adhar targets different infrastructure — the two
provisioning paths, what is proven on real hardware versus render-verified, node
autoscaling, the Kubernetes version rules, per-cloud setup, and how to add your
own provider.

Architectural context: [Architecture §5](ARCHITECTURE.md#5-infrastructure--control-plane).
Production posture: [PRODUCTION.md](PRODUCTION.md). Reaching a provisioned
cluster: [PRODUCTION_ACCESS.md](PRODUCTION_ACCESS.md). Failures:
[TROUBLESHOOTING.md](TROUBLESHOOTING.md).

---

## Contents

1. [The two provisioning paths](#1-the-two-provisioning-paths)
2. [Verification status: what is proven where](#2-verification-status-what-is-proven-where)
3. [Node autoscaling](#3-node-autoscaling)
4. [Cluster provisioning model: raw compute by default](#4-cluster-provisioning-model-raw-compute-by-default)
5. [Kubernetes version](#5-kubernetes-version)
6. [The provider interface](#6-the-provider-interface)
7. [DNS: delegate the platform host BEFORE `adhar up`](#7-dns-delegate-the-platform-host-before-adhar-up)
8. [Provider setup](#8-provider-setup)
9. [Configuration resolution](#9-configuration-resolution)
10. [Adding a provider](#10-adding-a-provider)

---

## 1. The two provisioning paths

| Path | Mechanism | Used for |
| --- | --- | --- |
| **Imperative** | Go provider interface (`platform/providers/`) | Day-0 cluster creation from the CLI (`adhar up`, `adhar cluster create`) and day-2 cluster ops (`scale`, `upgrade`, `delete`) |
| **Declarative** | Crossplane Compositions (`platform/controlplane/`) | Continuous, GitOps-managed infrastructure (`Cluster`, `Database`, …) |

Both share the same provider credentials. The imperative path gets you a
management cluster; the declarative path lets that cluster manage everything
else.

## 2. Verification status: what is proven where

Be explicit about this when planning: the provider code is shared, but only some
paths have run against real hardware.

| Path | Status | Evidence |
| --- | --- | --- |
| **DigitalOcean — droplets + kubeadm** | ✅ **Live-verified end to end** | Cluster creation (~5 min to a serving API), SSH-fetched admin kubeconfig, node registration, Cilium to `Ready`, worker scale-up (join) and scale-down (drain), node autoscaling in both directions, full production profile, HA mode, `adhar upgrade`, Velero backup+restore, publicly trusted wildcard TLS via DO DNS-01, clean teardown leaving no paid resources |
| **DigitalOcean — DOKS via `Cluster`** | ✅ **Live-verified** | A `Cluster` XR provisioned a real DOKS cluster in ~11 min, auto-registered it with ArgoCD (`cluster-wl-blr1`, labels `adhar.io/cluster`, `adhar.io/dataplane`, `adhar.io/dataplane-mode`), the thin workload profile landed 5/5 Healthy, teardown left nothing behind |
| **Cilium Cluster Mesh** | ✅ **Live-verified** | `adhar-mgmt` (id 1, `10.244.0.0/16`) meshed with `adhar-test` (id 2, `10.245.0.0/16`); `clustermesh status` green both sides, bidirectional traffic over a global service. See [PRODUCTION §7](PRODUCTION.md#7-cluster-mesh-t3) for the VPC rule and why SPIFFE/SPIRE is deliberately not deployed |
| **GCP — GCE instances + kubeadm** | ✅ **Live-verified** | Cluster creation on `adhar-cloud` (kubeadm on e2-standard-8, external CCM, PD CSI), a real load balancer for the Gateway, node autoscaling, the full production profile, and a clean `adhar down` that removed every instance, the forwarding rule, the target pool, the `k8s-*` firewall rules and 41 `pvc-*` disks with no manual intervention. See [GCP_PROVIDER.md](GCP_PROVIDER.md) |
| **Azure — VMs + kubeadm** | 🟡 **Live bring-ups; not every row verified** | From 2026-09-26 on `test.adhar.io`: kubeadm control plane + worker joins, a real Azure load balancer for the Gateway, Azure Disk CSI provisioning, a Let's Encrypt wildcard via Azure DNS, a 1 + 2 shape that autoscaled to 1 + 4, and (2026-10-10) a scale-up that joined a worker VM left unjoined by a controller restart. The full profile then lost its control plane on a 2-vCPU master (2026-10-11, leader-election collapse — size the control plane at ≥ 4 vCPU). No AKS (`clusterMode: managed`) run is recorded. See [AZURE_PROVIDER.md](AZURE_PROVIDER.md) |
| **AWS — EC2 + kubeadm** | 🟡 **Live bring-ups; not every row verified** | Kubeadm clusters ran in ap-southeast-1 (October 2026): the CCM's host-network requirement, the 8 GB root-disk default and the scale path's cluster-name handling were each found and fixed on a live cluster, and the 2026-10-31 teardown that left six untagged EBS volumes is why volumes now carry an install id. No EKS (`clusterMode: managed`) run is recorded. See [AWS_PROVIDER.md](AWS_PROVIDER.md) |
| **Civo** | ✅ **Live (compute)** | Compute mode (the shipped mode) ran the full production profile on `mum1` (2026-12-14): 85/85 apps Healthy, every URL served from the nodes through the host-network Gateway with a Let's Encrypt certificate. Managed k3s is refused by the preflight: Civo hosts the k3s server with a fixed memory ceiling, and a bare cluster loaded with only the platform's CRDs died at ~1.6 GB after ~60 of them (2026-12-15), the cause of all 7 failed bring-ups. See [CIVO_PROVIDER.md](CIVO_PROVIDER.md) |
| **EKS, AKS, GKE** (`clusterMode: managed`) | ⚙️ **Built, unit-tested** | Create, kubeconfig, node groups, scale, upgrade, health and delete are implemented end to end; no live run is recorded. Treat first use as a bring-up exercise |
| **`custom` (bring your own hosts)** | ✅ **Live-verified** | 2026-12-15: five hand-made Ubuntu VMs on a private network (1 + 4, kubeadm v1.37.4), full production profile in ~20 min (84/85 apps Healthy), the edge served from `edgeAddresses` with a Let's Encrypt certificate, an idempotent re-run, the cluster's own SSH key on every host for the in-cluster autoscaler, CLI scale-down and scale-up. Run `adhar up` from inside the hosts' network. See [CUSTOM_PROVIDER.md](CUSTOM_PROVIDER.md) |
| **Kind (local)** | ✅ Exercised continuously | `make e2e` runs a full `adhar up` → verify → `adhar down` cycle |

**Per-provider setup pages** — credentials, a complete configuration, the exact
commands and the limits that bite:
[DigitalOcean](DIGITALOCEAN_PROVIDER.md) (the verified reference) ·
[Kind](KIND_PROVIDER.md) · [AWS](AWS_PROVIDER.md) · [Azure](AZURE_PROVIDER.md) ·
[GCP](GCP_PROVIDER.md) · [Civo](CIVO_PROVIDER.md) ·
[Your own hosts](CUSTOM_PROVIDER.md)

Beyond the clusters themselves: the AI stack (adhar-ai, agentgateway, k8sgpt)
has run on a live AWS cluster (2026-10-09); preview environments and the ML
golden path have no recorded live run; scorecards and the package marketplace
contracts are live-verified.

### 2.1 Self-managed lifecycle parity (kubeadm on raw compute)

DigitalOcean was the reference implementation; on 2026-09-15 its worker
lifecycle moved into shared helpers in `platform/providers` (`kubeadm.go`:
`EnableExternalCloudProvider`, `JoinCommand`, `RetireWorker`,
`WorkerScalePlan`) and the other providers were rebuilt on them. What each
provider actually does today — **built** means the code path exists and is
unit-tested where it is pure; **live** means it ran on that cloud:

| Capability | DigitalOcean | AWS | Azure | GCP | Civo |
| --- | --- | --- | --- | --- | --- |
| Create control plane + workers (shared node-prep, `kubeadm init/join`) | ✅ live | ✅ live | ✅ live | ✅ live | ✅ live (full profile, 2026-12-14) |
| Scale up: fresh join token, prep, join (`ScaleNodeGroup`) | ✅ live | ✅ built; cluster-name handling fixed on a live cluster | ✅ live (incl. joining an orphaned VM) | ✅ live | ✅ built (compute; managed pools addressed by pool id) |
| Scale down: drain + delete Node, then delete the instance | ✅ live | ✅ built (terminated without draining before) | ✅ built | ✅ built | ✅ built (compute: drain, delete instance; managed: delete the pool instance, never the last) |
| `GetNodeGroup` / `ListNodeGroups` report real members | ✅ | ✅ (by tag) | ✅ (by VM prefix) | ✅ (by instance prefix) | ✅ (compute: workers grouped by name; managed: pools by node-pool label) |
| Cloud-controller-manager (`--cloud-provider=external`) | ✅ DO CCM | ✅ live (`aws-cloud-controller-manager` chart, host network) | ✅ live (`cloud-provider-azure` chart) | ✅ live (`cloud-provider-gcp` manifest) | ⛔ **none in compute mode, by design** — the Civo CCM resolves `CIVO_CLUSTER_ID` against the MANAGED Kubernetes API, which a kubeadm cluster on plain instances does not have, so it nil-panics and never clears `node.cloudprovider.kubernetes.io/uninitialized`. `clusterMode: managed` is where it works |
| CSI driver + block StorageClass (not default) | ✅ DO CSI | ✅ built (EBS CSI chart, `adhar-block` gp3) | ✅ live (Azure Disk CSI chart, `adhar-block` StandardSSD) | ✅ live (PD CSI kustomize, `adhar-block` pd-standard under the default `disk_type: auto`, else the node disk type) | ⛔ **none in compute mode** — the Civo CSI plugin needs `.spec.providerID`, which only the CCM sets. Node-local `adhar-local` is the only StorageClass; block storage needs `clusterMode: managed` |
| Default StorageClass `adhar-local` (node-local, no attach limit) | ✅ | ✅ built | ✅ live-verified | ✅ built | ✅ built |
| CSI startup taint (`node.adhar.io/csi-not-ready`, lifted by the autoscaler; CSI node DaemonSet tolerates it) | ✅ live | ✅ built | ✅ built | ✅ built | ⛔ **not requested in compute mode** — with no CSI driver to register a CSINode, the only way out is the autoscaler's 10-minute `startupTaintMaxWait`, so asking for it cost every bring-up a flat ten minutes of unschedulable workers (fixed 2026-10-06) |
| Node autoscaler (needs the two rows above) | ✅ live | built, unverified | ✅ live (1 + 2 → 1 + 4) | ✅ live | ran on the live cluster (2026-12-14) at its quota ceiling, so no scale was exercised |
| Nodes pull kpack-built images from the adhar-controlplane Harbor (containerd certs.d) | ✅ live | ✅ shared node-prep | ✅ shared node-prep | ✅ shared node-prep | ✅ shared node-prep |
| Upgrade (`adhar upgrade`, control plane then workers — shared `KubeadmUpgradeCluster`) | ✅ live | ✅ built | ✅ built | ✅ built | ✅ built |
| HA control plane (3/5/7 kubeadm control planes, stacked etcd, API load balancer — shared `BootstrapHAControlPlane`) | ✅ built (DO LB) | ✅ built (NLB) | ✅ built (Standard LB) | ✅ built (regional NLB) | ✅ built (Civo LB) |
| Managed-service mode (`clusterMode: managed`), same operations | ✅ DOKS live (via `Cluster`) | ✅ EKS built | ✅ AKS built (BYO CNI) | ✅ GKE built | ⛔ k3s refused by the preflight: the Civo-hosted control plane runs out of memory after ~60 of the platform's CRDs (measured 2026-12-15, [CIVO_PROVIDER.md](CIVO_PROVIDER.md)) |
| Platform edge (Gateway address) | ✅ CCM LoadBalancer | ✅ CCM LoadBalancer | ✅ CCM LoadBalancer (live) | ✅ CCM LoadBalancer (live) | ✅ **host-network Gateway** — no CCM in compute mode, so Envoy binds :80/:443 on every node, the firewall opens both, external-dns publishes the instances' public IPs and CoreDNS points `*.<host>` at a node-backed shim Service. **Live 2026-12-14** (the target annotation needed its own SSA field manager, `adhar-edge-dns`); the address list follows every scale; `clusterMode: managed` uses the ordinary LoadBalancer path |
| Cleanup leaves no billed resources | ✅ live | ✅ built | ✅ built | ✅ **live** | ✅ built |
| Teardown sweeps what the IN-CLUSTER controllers created (CCM load balancers, CSI volumes) — invisible to the resource tracker | ✅ live | ✅ built (classic ELB **and** NLB, target groups, `k8s-elb-*` SGs, EBS volumes) | ✅ built (resource-group delete; per-resource when the group is not ours) | ✅ **live** (forwarding rule, target pool, `k8s-*` firewall rules, PD disks) | ✅ built (load balancers by instance identity, volumes detached first) |
| Block volumes attributed at creation and deleted by `adhar down` after confirmation ([below](#block-volumes-on-adhar-down-attributed-at-creation-deleted-after-confirmation)) | ⚙️ built — the live cluster's CSI driver carries `--do-tag=adhar-cluster-id:<id>` (2026-11-03); a teardown of it not yet run | ✅ built (EBS `--extra-tags` + `adhar-block` tagSpecification; read-only discovery run against a real account) | ✅ built (`adhar-block` `tags`; missing in v0.1.66) | ✅ built (`adhar-block` `labels`) | n/a in compute mode (no block CSI) |
| `--purge-orphaned-volumes` for untagged CSI leftovers (never takes a volume carrying an install id; refused beside a provided environment) | ✅ live | ✅ built | ✅ built (incl. disks outside the resource group) | ✅ **live** (41 disks swept on a real teardown) | ✅ built |
| Teardown works with NO local state (rediscovers the cluster from the cloud) | ✅ live | ✅ built (tag-based discovery) | ✅ built (VM tag + name) | ✅ **live** | ✅ built (instance tag) |
| Quota preflight: refuse before provisioning anything, naming the limit | — | ✅ built (Service Quotas `L-1216C47A` vCPU vs running usage) | ✅ **live** (regional `cores` **and** the size family; caught a 4-vCPU subscription) | ✅ **live** (`CPUS_ALL_REGIONS` + `SSD_TOTAL_GB`/`DISKS_TOTAL_GB`) | ✅ built (instances, CPU, RAM, disk, networks, volumes) |

The `custom` (bring-your-own hosts) provider shares the same rows where they
apply: create/join, scale by moving the boundary within `workerIPs` (join the
next host, or drain + `kubeadm reset` the last one), upgrade, and — since there
is no cloud storage — the local-path provisioner as the default StorageClass.

### Storage: node-local by default

Every self-managed cloud installs **two** StorageClasses, and the default is the
node-local one:

| Class | Provisioner | Default | For |
|---|---|---|---|
| `adhar-local` | `rancher.io/local-path` | ✅ | everything that does not ask otherwise |
| `adhar-block` | the cloud's CSI driver | — | volumes that must outlive their node, or exceed a node's filesystem |

The reason is arithmetic. A block volume occupies one of the VM's data-disk
attach slots, that budget scales with machine size and is small at every size a
platform cluster would sensibly use, and the enabled packages ask for ~90
claims. Reaching 90 attach slots on four workers means buying 16-vCPU machines
purely for disk slots — roughly 64 vCPU for a workload whose pods fit in 18. A
node-local PersistentVolume is a directory, so there is no attach limit and no
per-claim cloud API call.

What that costs: a node-local volume **does not survive losing its node**, and it
cannot be expanded in place. Durability is the data owner's job — CNPG streaming
replication plus barman base backups into the object store — and a workload that
genuinely needs a network block device names `adhar-block` (RustFS's 150 GiB
volume is the one package in the stack that does). Worker disks are sized for
this: 256 GiB, shared with the containerd image cache.

The integration itself is one shared runner (`platform/providers/cloudintegration.go`):
each provider lists idempotent steps (`helm upgrade --install` with pinned chart
versions, `kubectl apply` of pinned manifests/kustomizations, create-once
Secrets for cloud credentials, the default StorageClass, the CSI DaemonSet's
startup-taint toleration) and they run over SSH on the control plane right
after the first joins; a failing step names itself. The step lists are
unit-tested (`*/cloud_integration_test.go`), the cloud calls are not.

**What "fully in sync" still needs, per cloud** is the same thing everywhere:
a live run (credentials + spend approval) of whatever is still *built* in that
column — scale-up/down, the autoscaler, `adhar upgrade` and `adhar down` on AWS,
upgrade and cleanup on Azure, nearly everything on Civo — which then flips those
rows to *live*. Known specifics to watch:

- **AWS**: the CCM chart values (`args[]`) and the EBS CSI `awsAccessSecret`
  keys follow the upstream chart pins in `aws/cloud_integration.go`; without
  static keys in the provider config no `aws-secret` is written. EKS mode needs the `aws` CLI on
  PATH wherever the kubeconfig is used (`aws eks get-token`) and IAM rights to
  create the two roles (`adhar-<cluster>-eks-cluster`, `-eks-node`).
- **Azure**: `azure.json` (kube-system/`azure-cloud-provider`) is built from
  the service-principal fields; managed identity is passed through
  `useManagedIdentityExtension`. AKS mode is created with `networkPlugin: none`
  so the bootstrap's Cilium is the CNI, as on every other cluster.
- **GCP**: the PD CSI driver takes the service-account key as `cloud-sa` (or
  application-default credentials when none is configured). GKE mode needs
  `gke-gcloud-auth-plugin` on PATH. GKE and EKS ship their own CNI/kube-proxy;
  the platform bootstrap installing Cilium on those managed planes is the
  least-verified part of managed mode.
- **Civo**: compute mode installs NEITHER the CCM nor the CSI driver — see the
  two rows above and `civoComputeHasExternalCCM` in `platform/providers/civo/compute.go`.
  It writes no API credential into the cluster (nothing there would read it),
  and makes node-local `adhar-local` the default StorageClass. The pinned CCM/CSI manifest URLs were removed on
  2026-10-06: nothing applied them, and their presence read as "this provider
  installs a CCM" to both humans and
  `TestProvidersEnableTheExternalCCMOnEveryJoinPath`.

The teardown and quota rows above came out of the GCP bring-up, where each was a
real bill or a real half-built cluster before it was code: a load balancer and 41
CSI disks survived the first `adhar down`, and an exhausted regional vCPU quota
failed a create ten minutes in. AWS, Azure and Civo now carry the same three
protections — an adhar-controlplane-resource sweep ordered before the network teardown, an
opt-in orphan-volume purge, and a preflight that refuses a create the account
cannot hold. The selection rules are unit-tested (`*/teardown_test.go`); AWS and
Azure teardowns and preflights have since run against real accounts (each run
found defects that are now fixed), and a Civo bring-up that met a 40/40 volume
quota (2026-10-17) is why Civo's preflight now checks volumes too.

The autoscaler's own logic is provider-agnostic and unit-tested; on a cloud
without a CSI driver it simply never sees `exceed max volume count`.

### Block volumes on `adhar down`: attributed at creation, deleted after confirmation

A CSI volume outlives the instance it was attached to, and until v0.1.66
nothing on it said WHICH cluster had made it. The AWS teardown of 2026-10-31
left six EBS volumes in ap-southeast-1 tagged only `CSIVolumeName` and
`ebs.csi.aws.com/cluster=true` — what every EBS CSI driver writes — in an
account that had run many clusters called `adhar` there; a week earlier 22 more
had piled up the same way. A cluster NAME is not an identity: names are reused.

**Attribution at creation.** `adhar up` generates an *install id* (16
lowercase alphanumerics) once, before the cluster exists, and writes it to
`~/.adhar/state/installs/<provider>/<region>/<cluster>.json` and to the
cluster's `adhar-cluster-spec` ConfigMap (`installID`). Each provider hands it
to its CSI driver in the cloud's own vocabulary:

| Cloud | `clusterMode: compute` (kubeadm) | `clusterMode: managed` |
|---|---|---|
| AWS | the EBS CSI driver runs with `--extra-tags adhar.io/cluster-id=<id>` (chart value `controller.extraVolumeTags`), so every volume it creates — `adhar-block`, `adhar-ci`, any class — carries it; `adhar-block` also sets `tagSpecification_1` | EKS: the EBS CSI addon is created with the same `controller.extraVolumeTags`; if EKS rejects that configuration the addon is installed without it (a cluster with no CSI driver binds nothing) and those volumes fall back to the legacy rules |
| Azure | `adhar-block` sets the disk CSI `tags: adhar-cluster-id=<id>`, and `adhar-ci` copies it. **v0.1.66 shipped this parameter empty**, so Azure disks made by v0.1.66 carry no id | AKS: the disk CSI driver puts a managed cluster's disks in its *node* resource group, which Azure deletes — disks and all — **with the cluster**. Nothing is left to list, and `--keep-volumes` is refused there before anything is deleted |
| GCP | `adhar-block` sets the PD CSI `labels: adhar-cluster-id=<id>`, and `adhar-ci` copies it | GKE: the id is a cluster resource label, which GKE copies onto the persistent disks attached to its nodes (documented, not yet verified live); boot disks carrying it are never listed as volumes |
| DigitalOcean | the CSI driver runs with `--do-tag=adhar-cluster-id:<id>` — its one tag, applied at create and attach to every volume of every class | DOKS: its own CSI driver's `k8s:<cluster uuid>` tag (not yet verified live); the UUID is recorded at create and again before the delete |
| Civo | no block-storage CSI in compute mode — nothing to attribute | Civo's CSI driver stamps the cluster's UUID into every volume's `ClusterID`: exact, and recorded at create and before the delete |

**Teardown.** `adhar down -f <config> --env <env>`:

1. Before deleting the cluster it asks the cluster for its install id
   (`adhar-cluster-spec`) and writes it down, with a managed cluster's UUID — a
   cluster created on another machine is known only to itself. An id the
   cluster reports that cannot be written down stops THAT cluster's deletion.
2. `DeleteCluster` runs with the cluster's volumes left alone (every provider
   honours `keepClusterVolumes`; Azure keeps an Adhar-created resource group
   that still holds CSI disks until they are dealt with). The moment it
   succeeds, the record says the cluster was **seen deleted** — before the
   volume step, so a teardown cut short there (a crash, a Ctrl+C) is finished
   by a re-run under `--yes`.
3. Once the instances are gone (so the volumes detach) it takes every volume
   carrying the id, without asking again: the teardown's one confirmation says
   the volumes go, and this step cannot run without it or `--yes`/`--force`.
   `--verbose` lists them — VOLUME, SIZE, PVC, CREATED, STATE, INSTALL, never
   shortened; `--keep-volumes` keeps them, lists them and prints how to delete
   them later.
4. It waits for each to detach (5 minutes at most — a volume still attached
   after that is in use by something else and is never deleted), deletes it,
   and reads it back until the cloud says it is gone (3 minutes). Only a
   volume read back as gone is reported deleted; anything else is listed by
   id with the cloud CLI command that removes it.
5. The record of an install id is dropped only when a fresh lookup finds no
   volume carrying it. Re-running the same `adhar down` after the cluster is
   gone finishes the job.

Volumes kept **on purpose** — `--keep-volumes`, or a "no" at one of the prompts
below — are
marked so in the record, and a later `adhar down --yes` (a script, or the
teardown of the next cluster of the same name) does not delete them; only a
confirmation typed at a terminal does. A volume left by a deletion that FAILED
is not a choice, and the next `--yes` finishes it.

**"Not found" is one listing call, and it is treated as such.** Several
providers' listings answer without an error when half of them failed —
DigitalOcean and Civo log a failed droplet/instance listing and return the
managed clusters alone, AWS does the same for a failed EKS listing, Azure keeps
a partial discovery, GCP lists from local state. So:

- When the lookup of ANY of an environment's candidate names could not be
  completed, the environment is a failure, never "already gone" (the loop used
  to keep only the last candidate's answer, so a 503 for `adhar` followed by a
  clean "no `dev`" read as gone).
- A cluster this machine still records as **running** that the provider no
  longer lists — deleted outside adhar, or a lookup that missed it — is never
  acted on by `--yes`. Its volumes are listed; none is offered while any of
  them is still attached (the strongest sign the cluster runs); otherwise only a
  confirmation typed at a terminal deletes them; and its record is left exactly
  as it was unless a person confirms. Marking it deleted would let the next
  `--yes` act on the same single listing.

**Volumes from before install ids** are offered only when the provider can
prove nothing that could own them is left, and only after a confirmation typed
at a terminal — `--yes` never covers them, and neither does a piped "yes":

| Cloud | Offered only when | Candidates |
|---|---|---|
| AWS | no instance in the region was created by the platform, sits in a platform VPC, or runs any Kubernetes cluster (EKS tags, `kubernetes.io/cluster/*`) — stopped and shutting-down instances count | unattached `available` volumes with `ebs.csi.aws.com/cluster=true` and `CSIVolumeName`, no install id, no other cluster's tag |
| GCP | no platform or GKE node in the region | unattached PD CSI disks (driver description or `pvc-*` name) with no install id |
| Azure | no VM left in the cluster's resource group (or the group is gone) | unattached CSI disks in that group with no install id |
| DigitalOcean | no droplet of the cluster (its name tag) is left; untagged `pvc-*` volumes only when no droplet of ANY Kubernetes cluster is left in the region | unattached volumes with the cluster's name tag (kept on purpose for this) or no tag at all |
| Civo | no Kubernetes cluster and no platform instance left | unattached `pvc-*` volumes not stamped with another cluster |

**`clusterMode: provided` never loses a volume.** The teardown reads the mode
the way `adhar up` provisioned it — the provider block AND the environment's
`clusterConfig` (v0.1.66 read the block alone, so a `clusterMode: provided` set
per environment was located and deleted). And while a provided environment in
the same file may run in the region, nothing is deleted on evidence alone: the
legacy offer is not made, and `--purge-orphaned-volumes` is refused before
anything is deleted. The teardown also looks for an environment's cluster only
in that environment's provider: v0.1.66 fell through to local Kind and deleted
the developer's local `adhar` cluster when a cloud cluster was already gone.

`--purge-orphaned-volumes` is the older, blunter tool and is unchanged
otherwise: it deletes every unattached `pvc-*` volume in the region that no
cluster tag claims, without listing them first, and is only safe when no other
Kubernetes cluster uses the region. It never takes a volume carrying an install
id. Prefer the legacy offer above, which shows the list and asks.

Code: `platform/providers/volume_attribution.go` (the id, `ReapVolumes`),
`install_registry.go` (the record), `<cloud>/volumes.go` (lookup, legacy
evidence), `cmd/down/volumes.go` (the step), `cmd/down/identity.go`. Guards:
`cmd/down/teardown_fake_cloud_test.go` drives the whole teardown loop against
a fake cloud.

### 2.2 Startup and GitOps-sync parity

Every startup fix measured on the local Kind flow applies to the cloud and
on-prem providers too, because it lives in the shared layers rather than in a
provider:

| Fix | Where it lives | Providers it covers |
| --- | --- | --- |
| Probe timeouts raised off the 1-second chart defaults (62 probes, 20 packages) | stack packages | all |
| ExternalSecrets that read `keycloak-clients` refresh at 10s, so a lost race against Keycloak's client provisioning costs seconds | stack packages | all |
| oauth2-proxy Deployments cap `progressDeadlineSeconds` at 120s instead of 600s | stack packages | all |
| `ignoreDifferences` for API- and webhook-defaulted fields, plus ArgoCD server-side diff | ApplicationSets + ArgoCD bootstrap | all |
| ArgoCD reconciliation 120s + 15s jitter (was 300s + 60s, which idled an app needing two passes for up to 12 minutes) | ArgoCD bootstrap | all |
| GitOps repos seeded from host-packed git bundles; Crossplane core started before seeding | AdharPlatform controller | all |
| `adhar up` drives Applications to Synced + Healthy and reports `n/m` progress (`--apps-timeout`) | controller + CLI | all (cloud/on-prem logs it, Kind renders it on the checklist) |
| Cilium data-path images pre-pulled in the background during node prep | `provider.CriticalPathImages` + `KubeadmNodePrepScript` | every kubeadm provider (AWS, Azure, GCP, DigitalOcean, Civo, custom) |
| Per-registry pull-through image cache | `platform/providers/kind` | Kind only — a cloud node has no host cache to pull from; the node-prep pre-pull is its equivalent |

The one deliberate asymmetry is the last row: on Kind the node shares the
developer's machine, so a local registry cache serves every run. A cloud node
is created once and thrown away, so the equivalent win is overlapping the CNI
image download with the kubeadm join, which is what node prep now does.

## 3. Node autoscaling

Live-verified in both directions on DigitalOcean. Enable it per environment (or
on an environment template, which every environment using it inherits):

```yaml
environments:
  prod:
    type: production              # production | non-production
    template: defaults            # an environmentTemplates entry (required)
    provider: digitalocean        # cluster name comes from --name (default: adhar);
    region: nyc3                  # an environment has no `name` field
    clusterConfig:
      - { key: nodeSize,  value: s-8vcpu-16gb }
      - { key: nodeCount, value: "3" }
    autoscaling:
      enabled: true
      minWorkers: 3
      maxWorkers: 10
```

| Field | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Turn the autoscaler on |
| `minWorkers` | `1` | Floor |
| `maxWorkers` | `5` | Ceiling — the spend limit |
| `nodeGroup` | `workers` | Provider node group to scale |
| `scaleUpUtilizationThreshold` | `"90%"` | CPU **or** memory at or above this adds a worker, before anything is Pending |
| `scaleDownUtilizationThreshold` | `"50%"` | CPU **and** memory must both stay under this |
| `scaleDownDelay` | `"10m"` | Time under the threshold before a node is drained |
| `scaleUpCooldown` | `"3m"` | Minimum gap between two additions |

A cloud platform is created with **1 control plane and 2 workers** by default, and
`nodeCount` overrides that. Two is the smallest shape that is really a cluster: one
worker leaves evictions, drains and node replacements nowhere to put the pods, and a
single worker reaches the kubelet's 110-pod ceiling well before it runs out of CPU.
Autoscaling then turns that starting size into a range. A node it adds takes its Kubernetes version from the running control
plane ([§5](#5-kubernetes-version)), so a scaled cluster cannot skew.

**Scale-up has two triggers, and the first is the one that matters.**

1. **Utilisation**, at or above `scaleUpUtilizationThreshold` (90% by default) on
   CPU **or** memory. Either dimension counts: a cluster at 95% CPU and 40% memory
   cannot place another CPU-bound pod, and the platform's catalogue is CPU-bound.
   This adds a worker while the cluster is merely *busy*.
2. **Pods unschedulable for capacity** — `insufficient cpu`/`memory`/`pods`/
   `ephemeral-storage`, `too many pods`, `exceed max volume count`. This is the
   backstop for a burst too large to anticipate, and it can add several workers at
   once.

Waiting only for trigger 2 meant the cluster grew after work had already stopped:
an unschedulable pod has to wait out a node create, which is minutes on every
cloud. Trigger 1 exists so that does not happen in the ordinary case.

Both are evaluated before scale-down, and a `scaleUpUtilizationThreshold` below
`scaleDownUtilizationThreshold` is clamped up to it — otherwise the autoscaler
would add a node and immediately qualify to remove it.

Taints, unsatisfiable node affinity and `volume node affinity conflict` are
deliberately not triggers: a new worker is a clone of the existing ones.

**Three guards refuse a scale-down:** a recent move in either direction (one node
per `scaleDownDelay` window, so the cluster settles), a node hosting a pod
with a **ReadWriteOnce** volume — that volume is attached to that machine — and a
node holding any node-local (`adhar-local`) PersistentVolume, wherever its pod
currently is: that volume is the node's own disk and is lost with it. A cordon
the autoscaler placed is marked (`adhar.io/autoscaler-cordoned-at`) and lifted
again if the node is not removed.

Inspect decisions at `.status.autoscaling` on the `AdharPlatform` (`workers`,
`lastScaleUp`, `lastScaleDown`, `underutilizedSince`, `lastReason`) and via
`adhar get status`. Decoding the reasons:
[TROUBLESHOOTING §5.3](TROUBLESHOOTING.md#53-the-autoscaler-is-not-scaling).

Manual scaling uses the same code path:

```bash
adhar cluster scale <cluster> --workers 8 --node-group workers -p digitalocean -f config.yaml
```

## 4. Cluster provisioning model: raw compute by default

On every cloud, Adhar's **default** is to provision plain compute instances
(Ubuntu LTS — 22.04 unless configured on DigitalOcean, Azure, GCP and Civo,
24.04 on AWS; the shipped DigitalOcean and GCP examples pick 24.04) and install
Kubernetes itself with kubeadm, driven over SSH:

1. Instances boot with a prep script: containerd (systemd cgroup driver),
   kubeadm/kubelet/kubectl from the pinned [pkgs.k8s.io](https://pkgs.k8s.io)
   minor stream, swap off, kernel prerequisites.
2. `kubeadm init` runs on the control plane with **kube-proxy skipped** — the
   platform bootstrap installs Cilium with `kubeProxyReplacement`, exactly like
   the local Kind flow. No CNI is preinstalled; nodes stay `NotReady` until
   Cilium arrives.
3. Workers join via `kubeadm join`; the admin kubeconfig is fetched over SSH and
   rewritten to the public endpoint.

A per-cluster ed25519 SSH key is generated under `~/.adhar/clusters/<name>/` and
registered with the cloud; machines are named `<cluster>-cp-<n>` and
`<cluster>-<group>-<n>` (the Kubernetes node carries the same name — two of the
cloud-controller-managers find a node's instance by name), and resources are
tagged with the cluster for discovery and cleanup. Clusters built before that
naming keep their old names. Day-2 operations work identically everywhere: **in-place
upgrades** (`kubeadm upgrade` — control plane first, then workers, package
stream switched per minor) and **worker scaling** (scale-up provisions + joins;
scale-down drains, removes the node, then deletes the instance).

**Highly available control planes.** One control plane by default; with
`clusterConfig` `controlPlaneReplicas` of 3, 5 or 7 — or `enableHAMode: true`,
which means 3 in compute mode — every cloud builds that many control planes with
stacked etcd behind an API load balancer of its own (AWS NLB, Azure Standard LB,
GCP regional passthrough NLB, DigitalOcean LB, Civo LB; the `custom` provider uses
the `controlPlaneEndpoint` you run). The shared core is
`platform/providers/kubeadm_ha.go` (`BootstrapHAControlPlane`):
`kubeadm init --control-plane-endpoint <lb>:6443 --upload-certs` on the first,
the load balancer in its SANs; each other control plane joins with
`--control-plane --certificate-key` (the key re-uploaded before every join — it
expires after two hours) and is added to the load balancer only once it serves;
workers and kubeconfigs use the endpoint. Upgrades run `upgrade apply` on the
first and `upgrade node` on the others one at a time with a drain. Even counts,
more than 7, a reduction past (n-1)/2, and turning a single-control-plane cluster
into an HA one in place are all refused before anything is created. See
[PRODUCTION.md §2](PRODUCTION.md#highly-available-control-plane-compute-mode) and
each cloud's page for its load balancer.

### The three cluster modes

`clusterMode` on the provider block says where the cluster comes from. The same
three words on every cloud, with the service implied by the provider:

| Mode | Who creates the cluster | Who can delete it |
| --- | --- | --- |
| `compute` (default) | Adhar, kubeadm on raw instances it provisions | Adhar (`adhar down`) |
| `managed` | the cloud's hosted Kubernetes, created through its API by Adhar | Adhar (`adhar down`) |
| `provided` | **nobody — it already exists** | **nobody: `adhar down` deletes nothing** |

The per-cloud spellings (`eks`, `aks`, `gke`, `doks`, `k3s`) and the
`useManagedK8s` boolean were removed on 2026-10-07 and are now REJECTED rather
than mapped. Mapping them silently was the dangerous option: a stale
`clusterMode: gke` that resolved to `compute` builds a kubeadm cluster for
someone who asked for GKE, and they find out from the bill or a missing load
balancer.

#### `managed` — the cloud's hosted Kubernetes

Every other behaviour and operation is identical to compute mode. Creating,
fetching the kubeconfig, adding/removing/scaling node groups, upgrading, health
and teardown all go through the managed API, and the network the cluster sits in
is created and cleaned up by the same code as compute mode:

```yaml
providers:
  digitalocean:
    type: digitalocean
    clusterMode: managed  # DOKS instead of droplets+kubeadm
```

| Provider | `clusterMode: compute` | `clusterMode: managed` |
| --- | --- | --- |
| digitalocean | Droplets + kubeadm | Managed DOKS |
| civo | Instances + kubeadm (the shipped mode) | Managed k3s, refused for the platform cluster (Civo-hosted control plane with a fixed memory ceiling; sizes from the `*.kube.*` family — default `g4c.kube.small` — not the `g3.*` instance sizes) |
| aws | EC2 + kubeadm | Managed EKS (needs the `aws` CLI for `eks get-token`) |
| azure | VMs + kubeadm | Managed AKS (BYO CNI, Cilium from the bootstrap) |
| gcp | GCE + kubeadm | Managed GKE (needs `gke-gcloud-auth-plugin`) |
| custom | Your machines + kubeadm (BYO) | not applicable (clear error) |
| kind | Local containers | not applicable |

#### `provided` — install onto a cluster you already have

Adhar creates nothing: no network, no instances, no managed control plane. It
reaches your cluster through your own kubeconfig and installs the platform onto
it. See `examples/provided-config.yaml` for a complete file.

```yaml
providers:
  custom:                 # or the cloud that hosts your DNS zone
    type: custom
    clusterMode: provided
    kubeconfig: ~/.kube/config        # default: $KUBECONFIG, then ~/.kube/config
    kubeContext: my-existing-cluster  # default: the file's current context
```

`region:` is not required in this mode — nothing is placed anywhere. The
kubeconfig is reduced to the named context before anything uses it, because that
file becomes `KUBECONFIG` for the whole bootstrap and is merged into your
default kubeconfig.

**Nothing about the cluster is ever deleted.** `adhar down` reads the mode before
it even looks for a cluster, reports the cluster as left running, and tells you
how to remove the platform from it (`kubectl delete adharplatform --all -n
adhar-system`). `--recreate` is refused, and the node autoscaler refuses to act:
adding capacity means creating cloud instances, which on a cluster Adhar did not
build would bill an account nobody pointed it at.

What the cluster has to provide, all checked by the preflight before anything is
installed:

| Requirement | Why | If missing |
| --- | --- | --- |
| Kubernetes ≥ 1.28, cluster-admin | the bootstrap installs CRDs and Gateway API v1 | **fail** |
| Cilium with `gatewayAPI.enabled=true`, **or no CNI at all** | the platform's data path IS Cilium with kubeProxyReplacement, and the Gateway is a Cilium Gateway | **fail** |
| at least one node | nothing can be scheduled otherwise | **fail** |
| a default StorageClass | ~90 of the platform's PVCs name no class, and this mode installs no provisioner and changes no storage defaults | warn |

A cluster running a **different** CNI (Calico, Flannel, the AWS VPC CNI,
kindnet, Antrea, Kube-OVN, Weave) is refused rather than converted: installing
would mean replacing the networking of a cluster Adhar was not given. Remove the
other CNI first, or use `compute`/`managed` and let Adhar build a cluster.

When Cilium is already there it is **left exactly as configured** — the
reconciler skips its own Cilium manifests rather than overwriting your version,
IPAM mode, kubeProxyReplacement setting or Hubble configuration. The mode is
recorded in the `adhar-cluster-spec` ConfigMap at bootstrap, which is how the
adhar-controlplane controllers know: from the inside, a provided cluster looks like any
other.

### Bring-your-own hosts (`custom` provider)

Point Adhar at machines you already own (bare metal, existing VMs):

```yaml
providers:
  custom:
    type: custom
    config:
      masterIPs: ["203.0.113.10"]        # one host, or 3/5/7 with controlPlaneEndpoint
      # controlPlaneEndpoint: "203.0.113.100"   # your LB / VIP on 6443, required with >1 master
      workerIPs: ["203.0.113.11", "203.0.113.12"]
      sshUser: "root"                     # or a passwordless-sudo user
      sshKeyPath: "~/.ssh/id_ed25519"     # your key (passphrase-less)
```

`CreateCluster` preps each host over SSH and runs the same kubeadm flow;
`DeleteCluster` runs `kubeadm reset` (your machines are never deleted).
Requirements: a kernel recent enough for Cilium/eBPF, and no conflicting CNI you
cannot remove.

## 5. Kubernetes version

Default: `globals.DefaultKubernetesVersion` = **v1.38.0**, on every provider.

When a provider cannot run the requested version yet, `adhar up` refuses before it builds anything and names the version that does work: Kind when `kindest/node:<version>` is not published (pass `--kube-version` with the newest published image, e.g. `v1.37.0`), and a managed service (EKS, AKS, GKE, DOKS) when it does not offer that minor (pin `kubeVersion` to the newest minor it offers, or use `clusterMode: compute`, which installs any released minor with kubeadm).

| Precedence (highest first) | Where |
| --- | --- |
| 1. `adhar up --kube-version v1.38.0` | CLI flag — applies to **every** provider, not just Kind |
| 2. `kubeVersion` or `version` in the environment's `clusterConfig` | `config.yaml` |
| 3. `globals.DefaultKubernetesVersion` | Compiled in |

The flag carries the platform default as its *default value*, so only an
explicitly passed `--kube-version` overrides the environment — otherwise every
cluster would be silently pinned to the CLI's compiled-in version.

**Nodes added later take the running control plane's version.** Both
`adhar cluster scale` and the node autoscaler ask the control plane
(`kubeadm version -o short`) and prepare the new worker against that minor
stream, so a newer CLI cannot introduce a version skew kubeadm would reject.

To move an existing cluster:

```bash
adhar cluster upgrade <cluster> --version 1.37.2 -p digitalocean -f config.yaml
```

## 6. The provider interface

`platform/providers/interface.go` defines a single interface every provider
implements:

- **Cluster lifecycle** — create, get, list, update, delete, kubeconfig
- **Node groups** — create/scale/delete pools, autoscaling parameters
- **Networking** — VPC/subnet management, load balancers
- **Storage** — storage classes, volumes
- **Operations** — health checks, metrics, cost reporting, addon management

Providers register in `platform/providers/factory.go`; the `ProviderManager`
selects and instantiates them from configuration. The configuration file is
validated (`platform/config/schema.go`) before any resources are created;
`config.schema.json` describes the same shape for editors and tests.

Implementations: `kind/`, `aws/`, `azure/`, `gcp/`, `digitalocean/`, `civo/`,
`custom/`.

## 7. DNS: delegate the platform host BEFORE `adhar up`

This is manual, it is required on every cloud, and the platform deliberately does
not do it for you: creating a DNS zone means taking over a name you own, and
repointing a registrar is not something a provisioning tool should do behind your
back. Ten minutes here is the difference between a platform on a publicly trusted
wildcard certificate and one that every browser warns about.

### The model

One value drives everything: `globalSettings.defaultHost`. Every app is published at
`<app>.<defaultHost>`, the wildcard certificate is `*.<defaultHost>`, and
external-dns writes one record per app into the zone for that name.

So make `defaultHost` a **subdomain you delegate**, not the domain you registered:

```
example.com              ← stays wherever it is registered (GoDaddy, Namecheap, …)
└── platform.example.com ← a PUBLIC zone in your cloud's DNS  ← defaultHost
    ├── argocd.platform.example.com   ← written by external-dns
    ├── gitea.platform.example.com
    └── …
```

Three steps, in this order:

1. **Create a public zone for exactly `defaultHost`** in your cloud's DNS service.
   The platform never creates it — `adhar up` fails at `configuring edge DNS` if it
   is missing, and external-dns has nowhere to write.
2. **Read that zone's nameservers** (the provider assigns them; they differ per
   zone on AWS, Azure and GCP).
3. **At your registrar, add NS records for the label only.** For
   `platform.example.com`, that is four (or two) NS records named `platform` in the
   `example.com` zone, pointing at the nameservers from step 2. The apex stays
   exactly where it is.

Verify before running `adhar up`:

```bash
HOST=platform.example.com        # your defaultHost
APEX=example.com                 # the domain you registered

dig +short NS "$HOST"            # → your cloud's nameservers for the zone
dig +short NS "$APEX"            # → your registrar's nameservers (unchanged)
dig +noall +comment CAA "$APEX"  # → status: NOERROR  (an EMPTY answer is correct)
```

### The trap that costs a day

**Do not point the whole registered domain at your cloud unless you also host its
apex zone there.** It looks equivalent and it is not: Let's Encrypt walks *up* the
tree reading CAA records, so issuing for `*.platform.example.com` also queries CAA
for `platform.example.com` **and for `example.com`**. If the apex is delegated to
nameservers that hold no zone for it, every one of those lookups returns SERVFAIL
and the order fails with

```
DNS problem: SERVFAIL looking up CAA for example.com
  - the domain's nameservers may be malfunctioning
```

which names CAA, not delegation — so it reads as a certificate problem when it is a
delegation problem. This happened on the first live GCP bring-up: the platform
subdomain resolved perfectly, every app was reachable, and issuance could never
succeed.

A CAA record is **not** required. No CAA means any CA may issue, which is what you
want. Add one only to pin issuance: `0 issue "letsencrypt.org"` plus
`0 issuewild "letsencrypt.org"` at the apex.

**If you are moving the apex back to your registrar**, add the delegation NS records
in the registrar's zone *first*, then change the nameservers. Do it the other way
round and the platform subdomain stops resolving for the propagation window.

### What each provider needs

| `dnsProvider` | Zone service | Trusted wildcard cert (ACME DNS-01) | Credentials the platform needs |
| --- | --- | --- | --- |
| `digitalocean` | DigitalOcean DNS | ✅ | `providers.digitalocean.token` (or `DIGITALOCEAN_TOKEN`) |
| `aws` | Route 53 | ✅ | **static** `accessKeyId` + `secretAccessKey` (+ region). An instance profile is not enough — the solver reads keys from a Secret |
| `gcp` | Cloud DNS | ✅ | `serviceAccountKey`/`serviceAccountKeyFile` **and** `projectId`. ADC alone provisions fine but fails here |
| `azure` | Azure DNS | ✅ | `clientId`, `clientSecret`, `tenantId`, `config.subscriptionId`, `config.dnsResourceGroup` |
| `cloudflare` | Cloudflare | ✅ | `config.cloudflareApiToken` (or `CLOUDFLARE_API_TOKEN`) |
| `civo` | Civo DNS | ✅ via webhook solver | `providers.civo.token`. cert-manager has no native Civo solver, so the cert-manager package renders one (`civo-dns-webhook.yaml.tmpl`, okteto/cert-manager-webhook-civo) and a `civo` branch of `adhar-letsencrypt-dns`, applied only when `dnsProvider: civo`. DNS-01 needs no public A record, so this works even in compute mode where there is no cloud load balancer |
| `none` / omitted | — | ❌ | none. Self-signed certificate, no DNS automation |

### Skipping it is supported

A platform with no delegated zone still comes up and works — it serves the
self-signed platform certificate, so browsers warn and strict clients need the
platform CA. `adhar up` says so in its closing summary, and `adhar get status`
raises it as a warning quoting cert-manager's own reason, so this is never a silent
failure. Fix the DNS later and cert-manager issues a trusted certificate on its own
within minutes.

## 8. Provider setup

### Kind (local — default)

No credentials, no cost. Adhar templates the Kind config
(`platform/providers/kind/resources/kind.yaml.tmpl`) with the default CNI and
kube-proxy **disabled** (Cilium replaces both) and host ports 8080/8443 mapped
to the Gateway NodePorts.

No configuration file is needed — `adhar up` alone builds Kind. In a file next
to cloud providers it is an ordinary environment (every environment needs a
`type` of `production` or `non-production`, a `template`, and a non-empty
`clusterConfig`; there is no `name` field):

```yaml
providers:
  kind:
    type: kind
    region: local
environments:
  local:
    type: non-production
    provider: kind
    template: defaults
    clusterConfig:
      - { key: kubeVersion, value: v1.37.0 }
```

Port conflict? `adhar up --port 9443` (HTTP auto-derives as 9080).

### DigitalOcean (droplets; DOKS via `clusterMode: managed`)

The most exercised path — see [§2](#2-verification-status-what-is-proven-where).

```bash
export DIGITALOCEAN_TOKEN="…"        # DIGITALOCEAN_ACCESS_TOKEN (doctl's) is accepted too
```

```yaml
globalSettings:
  defaultHost: platform.example.io   # a DigitalOcean DNS zone → records + wildcard TLS are automatic
  email: admin@example.io
environments:
  prod:
    type: production
    template: defaults
    provider: digitalocean
    # no `name` here: an environment has no name field; the cluster name
    # comes from --name (default: adhar)
    region: nyc3
    clusterConfig:
      - { key: nodeSize,  value: s-8vcpu-16gb }
      - { key: nodeCount, value: "10" }
```

**Sizing — volumes, not CPU.** This used to be the binding constraint on every
cloud and it is worth understanding even though the default no longer hits it.
A DigitalOcean droplet attaches at most **7 block volumes**; an Azure
`Standard_E4bds_v5` takes 8, an `E2bds_v5` only 4, and 16 arrives only at 8 vCPU.
The full profile asks for **~90 PersistentVolumeClaims**, so with block storage as
the default class a cluster ran out of *attach slots* long before CPU: the
verified DigitalOcean run needed ≥ 10 workers whatever their size, and an Azure
1 + 4 cluster stalled at 39 of 75 apps with every worker at its ceiling while the
unschedulable pods asked for 1.6 cores between them.

**Since then the default StorageClass is node-local** (`adhar-local`,
`local-path-provisioner`, see [§ Storage](#storage-node-local-by-default)), so the
attach limit no longer sizes the cluster and 1 + 4 workers hosts the full profile.
The pod ceiling is still real — the kubeadm path raises kubelet `maxPods` to 250.
Details: [TROUBLESHOOTING §5.1](TROUBLESHOOTING.md#51-exceed-max-volume-count--the-digitalocean-7-volume-wall).

**Token gotchas.** A *scoped* DO token returns 401 on `/v2/account` and
`/v2/projects` while working fine for droplets, volumes, LBs, VPCs, DNS and
Kubernetes — never judge a token by `doctl account get`. And `doctl` ignores
both `-t` and `DIGITALOCEAN_ACCESS_TOKEN` when its config has a `context:`; use
`doctl --context default -t "$TOKEN"`.
([TROUBLESHOOTING §5.5](TROUBLESHOOTING.md#55-a-scoped-digitalocean-token-401s-on-v2account).)

**external-dns.** The platform ships v0.20.0 (chart 1.24.0), which still carries the in-tree
`digitalocean` provider, and avoids its Endpoints-sync crash on large clusters
by leaving out the `service` source (it publishes `gateway-httproute` and
`ingress` only) and raising `--request-timeout`. v0.20.0 is the LAST release
with the in-tree `digitalocean` provider (v0.21.0 removed it; checked against
the tagged source on 2026-12-17): moving past it means switching to the
DigitalOcean webhook provider.

**Teardown** (`adhar down -f config.yaml --env dev`) removes everything the
cluster created in the account: droplets, the CCM-provisioned LoadBalancer(s)
in the cluster VPC, the firewall, the VPC and the SSH key — and then the block
volumes behind its PersistentVolumes, which the CSI driver tags
`adhar-cluster-id:<install id>`: listed once the droplets are gone, confirmed
(or `--yes`), deleted and read back
([block volumes on `adhar down`](#block-volumes-on-adhar-down-attributed-at-creation-deleted-after-confirmation)).
A cluster from before install ids tagged its volumes `adhar-cluster-<name>`;
that tag is kept while volumes carry it, and they are offered on that evidence.
`adhar cluster delete <name> --file config.yaml` and `adhar up … --recreate`
still delete the volumes with the cluster, unasked.

The complete verified run (exact config, commands, timings, verification,
teardown) is in [DIGITALOCEAN_PROVIDER.md](DIGITALOCEAN_PROVIDER.md).

### AWS (EC2 compute)

```bash
aws configure   # or:
export AWS_ACCESS_KEY_ID="…" AWS_SECRET_ACCESS_KEY="…"
```

```yaml
providers:
  aws:
    type: aws
    region: ap-southeast-1
    useEnvironment: true                  # the AWS SDK's default chain
    clusterMode: compute
    config:
      controlPlaneMachineType: r6i.xlarge # the defaults
      workerMachineType: r6i.2xlarge
environments:
  prod:
    type: production
    template: defaults
    provider: aws
    clusterConfig:
      - { key: nodeCount, value: "3" }
    autoscaling: { enabled: true, minWorkers: 2, maxWorkers: 4 }
```

Use IRSA for workload identity, including Crossplane's credentials
([PRODUCTION §5](PRODUCTION.md#5-security-hardening)). `clusterMode: managed`
on the provider switches to EKS (control plane + managed node groups + EBS CSI
addon). Compute mode has had live bring-ups; no EKS run is recorded
([§2](#2-verification-status-what-is-proven-where)). Full page:
[AWS_PROVIDER.md](AWS_PROVIDER.md).

### Azure (VM compute)

```bash
az login   # provisioning (useAzureCLI); the CCM/CSI inside the cluster still need a service principal:
export AZURE_CLIENT_ID="…" AZURE_CLIENT_SECRET="…" AZURE_TENANT_ID="…" AZURE_SUBSCRIPTION_ID="…"
```

```yaml
providers:
  azure:
    type: azure
    region: centralindia
    useAzureCLI: true
    clusterMode: compute
    config:
      subscriptionId: 22222222-2222-2222-2222-222222222222
      resourceGroup: adhar-rg
      controlPlaneMachineType: Standard_E4bds_v5   # the defaults
      workerMachineType: Standard_E8bds_v5
environments:
  prod:
    type: production
    template: defaults
    provider: azure
    clusterConfig:
      - { key: nodeCount, value: "3" }
    autoscaling: { enabled: true, minWorkers: 2, maxWorkers: 4 }
```

`clusterMode: managed` on the provider switches to AKS (BYO CNI, one agent
pool per node group). Compute mode has had live bring-ups; no AKS run is recorded
([§2](#2-verification-status-what-is-proven-where)). Full page:
[AZURE_PROVIDER.md](AZURE_PROVIDER.md).

### GCP (GCE compute)

```bash
gcloud auth application-default login   # or:
export GOOGLE_APPLICATION_CREDENTIALS="path-to-service-account.json"
```

```yaml
providers:
  gcp:
    type: gcp
    region: asia-southeast1
    projectId: your-gcp-project
    serviceAccountKeyFile: ~/.config/gcloud/your-service-account.json  # edge DNS needs a key
    clusterMode: compute
    config:
      zone: asia-southeast1-a
      controlPlaneMachineType: e2-highmem-8
      workerMachineType: e2-highmem-8
environments:
  prod:
    type: production
    template: defaults
    provider: gcp
    clusterConfig:
      - { key: nodeCount, value: "3" }
    autoscaling: { enabled: true, minWorkers: 2, maxWorkers: 4 }
```

Use Workload Identity for Crossplane credentials. `clusterMode: managed` on
the provider switches to GKE (zonal, one node pool per node group). Compute
mode is live-verified; no GKE run is recorded. Full page: [GCP_PROVIDER.md](GCP_PROVIDER.md).

### Civo (instances + kubeadm; k3s via `clusterMode: managed`)

```bash
export CIVO_TOKEN="…"
```

```yaml
providers:
  civo:
    type: civo
    region: LON1
    useEnvironment: true             # reads CIVO_TOKEN
    clusterMode: compute             # the shipped mode; see CIVO_PROVIDER.md
    config:
      controlPlaneMachineType: g3.2xlarge # instance sizes in compute mode
      workerMachineType: g3.2xlarge
environments:
  dev:
    type: non-production
    template: defaults
    provider: civo
    clusterConfig:
      - { key: nodeCount, value: "3" }
```

Sweet spot: fast, cheap dev/staging. Compute mode is live-verified with the full
profile — see [§2](#2-verification-status-what-is-proven-where) and
[CIVO_PROVIDER.md](CIVO_PROVIDER.md).

## 9. Configuration resolution

Provider settings resolve through the four config layers
(`globalSettings` → `providers` → `environmentTemplates` → `environments`); the
environment block wins. Keep credentials out of `config.yaml` — use the
environment variables above or workload identity.

Validate any config without touching real infrastructure:

```bash
adhar up -f config.yaml --dry-run
```

Provider-specific test configurations live under `tests/`.

Two flags worth internalising:

- `adhar up -f config.yaml` without `--env` takes **every** environment in the
  file: those with `isolation: namespace` (the default) become namespaces on ONE
  shared cluster, sized from the most demanding of them, and each
  `isolation: cluster` environment gets a cluster of its own. Pass
  `--env <name>` to build just one.
- `adhar cluster list` **requires `--file <config>`**, or it queries no provider
  and reports "No clusters found"
  ([TROUBLESHOOTING §5.6](TROUBLESHOOTING.md#56-adhar-cluster-list-says-no-clusters-found)).
  `scale`, `upgrade` and `delete` take the same file (`-f` is `--file` on all of
  them; `cluster delete --force` has no short form).

Debug verbosely with `adhar up -f config.yaml --debug` (or `-v`) and inspect the
controller logs in `adhar-system`. Provider-level symptoms:

| Symptom | Check |
| --- | --- |
| Auth errors at create | Does the provider CLI work independently? (`aws sts get-caller-identity`, `az account show`, `gcloud auth list`, `civo apikey list`) — for DigitalOcean, probe droplets rather than `doctl account get` |
| Schema validation failure | `--dry-run` reports the exact field path; compare your block against `config.schema.json` and `examples/<provider>-config.yaml` |
| Cluster created but bootstrap stalls | Node kernel/eBPF support for Cilium; security groups must allow node-to-node traffic |
| LB never gets an address | Cloud quota/permissions for load balancers; provider console events |
| Kind: ports already bound | `adhar up --port 9443` |

Everything else: [TROUBLESHOOTING.md](TROUBLESHOOTING.md), which opens with a
symptom-to-section lookup table.

## 10. Adding a provider

1. Implement the interface in `platform/providers/<name>/` (use `civo/` as the
   compact reference)
2. Register in `factory.go`; add config + schema entries
3. Add a test config under `tests/` and wire `--dry-run` validation
4. For declarative parity, add Crossplane Compositions implementing
   `Cluster` for the new provider
   ([Customization §9](CUSTOMIZATION.md#9-extend-the-infrastructure-apis-crossplane))
5. Document setup in this guide, and record its verification status in
   [§2](#2-verification-status-what-is-proven-where) — "render-verified" until
   it has actually run

The provider interface is intentionally broad but not all-or-nothing:
unimplemented capabilities should return clear "not supported" errors rather
than partial behaviour.

---

**Related**: [Getting Started](GETTING_STARTED.md) ·
[Production Guide](PRODUCTION.md) · [Production Access](PRODUCTION_ACCESS.md) ·
[Troubleshooting](TROUBLESHOOTING.md) ·
[DigitalOcean runbook](DIGITALOCEAN_PROVIDER.md) ·
[Customization §10](CUSTOMIZATION.md#10-add-a-provider)
