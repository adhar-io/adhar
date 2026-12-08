# ADR-0022: Custom Kubernetes clusters on raw cloud infrastructure — no managed Kubernetes services

**Status**: Accepted (direction; compositions land incrementally, EKS/AKS/GKE paths remain until parity) · Amended 2026-12-08 (kubeadm, not k3s; managed Kubernetes kept as an opt-in mode) · **Date**: 2026-07

## Context

Today `Cluster` provisions managed Kubernetes (EKS/AKS/GKE/DOKS/Civo), and the management cluster on cloud is likewise managed. Managed control planes cost real money per cluster, differ per provider (version cadence, admission defaults, CNI constraints, API server flags you cannot set — e.g. OIDC issuer trust for the platform's own Keycloak, ADR-0008), and put the platform's most identity-critical component behind a vendor abstraction. The platform already replaces most managed add-ons (CNI, ingress, observability) anyway — the managed control plane is the last vendor-shaped piece. Alternatives considered: keep managed K8s (status quo — least effort, most drift between providers), Cluster API (a second large management-plane framework alongside Crossplane), or **build clusters from raw infrastructure with Crossplane** (VMs, networks, load balancers via the existing providers) with a lightweight distribution.

## Decision

**Adhar clusters are custom clusters built from cloud primitives; managed Kubernetes services are not used.**

- **Distribution**: k3s (server + agents) — single-binary, embedded etcd HA, upstream-conformant, air-gap friendly; installed via instance user-data with the join token passed through provider secret machinery
- **Workload clusters**: `Cluster` compositions provision network + instances + LB per cloud family (compute/VPC/LB APIs of the existing Upbound providers) and bootstrap k3s; ArgoCD auto-registration (P2.1) reuses the generated kubeconfig connection details — the Cluster API is unchanged, only Compositions swap, so tenants notice nothing (ADR-0005's portability promise)
- **Management cluster**: `adhar up -f config.yaml` provisions the same shape imperatively through the provider interface (ADR-0007's day-0 path targets VMs instead of managed-K8s APIs), then bootstraps the platform on it as today
- **Full API-server control**: OIDC flags trusting the platform Keycloak realm (completing the k8s-rbac.yaml story), audit policy, admission configuration — all become platform-ownable configuration
- **Kamaji stays the special case**: hosted control planes for hostile-tenant isolation (Phase 5) — complementary, not competing

## Consequences

- ✅ Identical Kubernetes everywhere (local Kind, cloud, on-prem run the same conformant distribution) — the strongest possible form of pillar 4 parity, and no per-provider control-plane quirks
- ✅ Control-plane cost drops to instance cost; API server flags (OIDC!) finally belong to the platform
- ✅ Reconstructability (P2.6) covers the control plane itself — it is just instances built from Git-declared infrastructure
- ⚠️ The platform inherits control-plane operations: etcd health/backup, version upgrades, node lifecycle — mitigated by k3s's operational simplicity, the existing backup machinery (ADR-0021), and upgrade automation that must land with the compositions
- ⚠️ Large migration surface: five cloud composition families to rewrite plus provider-interface cluster CRUD; managed-K8s paths remain supported until each cloud's custom path reaches parity (tracked per cloud on the Roadmap)
- ⚠️ Managed-K8s conveniences (cloud-controller integrations, IAM-for-pods) need explicit replacements (CCM per cloud, workload identity via SPIFFE — ADR-0024 territory)

## Amendment (2026-12-08): kubeadm compute by default, managed and provided as opt-in modes

The direction holds: self-built clusters are the default. The as-built shape differs from the Decision in three ways.

- **The distribution is kubeadm, not k3s.** `clusterMode: compute`, the code default, builds the cluster with kubeadm on raw instances over SSH (`platform/providers/kubeadm.go`). On AWS, Azure, GCP and DigitalOcean it installs the cloud's CCM, CSI driver and StorageClasses itself (`cloudintegration.go`), so the Gateway still gets a real load balancer. The API server trusts the platform Keycloak (`apiserver_oidc.go`), which delivers the "OIDC flags belong to the platform" consequence.
- **Managed Kubernetes was kept, as an explicit mode.** `clusterMode: managed` builds EKS/AKS/GKE/DOKS/Civo k3s, and `clusterMode: provided` installs onto an existing cluster the platform does not own. The per-cloud spellings and `useManagedK8s` are rejected rather than mapped (`provider.ParseClusterMode`). Civo ships `managed`, because its CCM works only against Civo's managed Kubernetes API. Civo compute reaches the edge through a host-network Gateway instead.
- **The `Cluster` Compositions are not yet rewritten.** `compositions/cluster/` still provisions managed services (`aws-eks`, `azure-aks`, `gcp-gke`, `digitalocean-doks`, `civo-k3s`), plus `vcluster` and `kind-kubernetes`. Custom-built workload clusters through Crossplane remain the open half of this ADR. The day-0 management cluster and the node autoscaler (`platform/controllers/autoscaler`, compute mode only) take the provider-interface path (ADR-0007).
