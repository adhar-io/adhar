# Civo provider

Adhar on Civo: Civo's managed k3s (the shipped mode), or instances bootstrapped
with kubeadm — the same code path that is live-verified on DigitalOcean. Civo is
the closest analogue to DigitalOcean in this repository — small, flat API, cheap
instances.

> **Status: partial live runs, no complete one.** Compute mode reached Cilium,
> the Gateway, Argo CD and Gitea on `mum1` (2026-10-02) — six provider defects
> were fixed to get there — but that run predates the host-network edge
> ([§4.1](#41-the-edge-in-compute-mode-host-network-gateway)), which is built and
> unit-tested, not live-verified. Managed k3s runs (2026-10-09 to 2026-10-20)
> created clusters with Cilium as their CNI, then lost the k3s API server a few
> minutes into the GitOps phase with the node still answering ping; the fixes
> (reserving the k3s server node before anything installs, sparing it the
> Cilium restart) are not yet live-verified. See
> [PROVIDER_GUIDE.md](PROVIDER_GUIDE.md#2-verification-status-what-is-proven-where)
> for the matrix, and the [DigitalOcean provider guide](DIGITALOCEAN_PROVIDER.md)
> for everything that is not cloud-specific.

| | |
|---|---|
| Provisioning model | Civo managed k3s (`clusterMode: managed`, the shipped default in `examples/civo-config.yaml`), or kubeadm on Civo instances (`clusterMode: compute`, the code default when unset) |
| Kubernetes | `globals.DefaultKubernetesVersion` (v1.37.0) unless pinned |
| DNS | Civo DNS, or any zone you point at the load balancer |

## 0. DNS: delegate the platform host (do this first)

`globalSettings.defaultHost` drives every URL, so it must be a subdomain you
delegate to a Civo DNS zone. The platform never creates the zone.

```bash
# 1. a zone for exactly your defaultHost
civo domain create platform.example.com

# 2. read the nameservers Civo lists for it (dashboard → DNS, or)
civo domain list
```

3. At your registrar, in the `example.com` zone, add **NS records named `platform`**
   pointing at Civo's nameservers. The apex stays where it is.

**Certificates on Civo use a webhook solver.** external-dns publishes records
through the Civo API, and cert-manager issues the trusted wildcard over DNS-01
through the Civo webhook solver: cert-manager has no *built-in* Civo provider, so
the cert-manager package renders `civo-dns-webhook.yaml.tmpl`
(okteto/cert-manager-webhook-civo, image pinned) and a `civo` branch of the
`adhar-letsencrypt-dns` ClusterIssuer, both applied only when `dnsProvider: civo`.
The webhook reads the same `adhar-dns-provider` Secret (`CIVO_TOKEN`) external-dns
uses. DNS-01 needs no public A record, so this works in compute mode too.

The webhook is a third-party component in the certificate path. If you would
rather not run it, host the platform zone at a provider cert-manager supports
natively and point `dnsProvider` there (`cloudflare` is the lightest option — one
API token), while the cluster itself stays on Civo:

```yaml
globalSettings:
  defaultHost: platform.example.com
  dnsProvider: cloudflare      # certificates + records; the cluster is still Civo
providers:
  civo:
    token: "…"
    config:
      cloudflareApiToken: "…"  # Zone:Read + DNS:Edit on the zone
```

**Verify before `adhar up`** (an empty CAA answer is correct; SERVFAIL is not):

```bash
dig +short NS platform.example.com      # → the nameservers from step 2
dig +short NS example.com               # → your registrar's, unchanged
dig +noall +comment CAA example.com     # → status: NOERROR
```

**Do not delegate the whole registered domain here unless you also host its apex
zone here.** Let's Encrypt reads CAA up the tree, so issuance for
`*.platform.example.com` also queries CAA for `example.com`; if that name is
delegated to nameservers holding no zone, every lookup SERVFAILs and the order fails
with a message naming CAA rather than delegation. Full explanation and the
capability table: [Provider guide §7](PROVIDER_GUIDE.md#7-dns-delegate-the-platform-host-before-adhar-up).

Skipping this is supported: the platform comes up on its self-signed certificate,
`adhar up` says so in its closing summary and `adhar get status` warns, and
cert-manager issues a trusted certificate on its own once the DNS is fixed.

## 1. Credentials

```bash
export CIVO_TOKEN="…"
```

```yaml
providers:
  civo:
    type: civo
    region: LON1
    primary: true
    useEnvironment: true        # read CIVO_TOKEN
    # token: "…"                # or inline (avoid in a committed file)
```

With `useEnvironment: true` the provider reads `CIVO_TOKEN` only; the DNS and
Crossplane credential steps also accept `CIVO_API_KEY`, so set `CIVO_TOKEN`.

## 2. Configuration

```yaml
globalSettings:
  adharContext: adhar-mgmt
  defaultHost: platform.example.com
  defaultHttpPort: 80
  defaultHttpsPort: 443
  enableHAMode: true
  email: admin@example.com

providers:
  civo:
    type: civo
    region: LON1
    primary: true
    useEnvironment: true
    clusterMode: managed               # Civo k3s; `compute` = kubeadm on instances
    config:
      network_label: adhar-network     # compute mode; or network_id: an existing network
      reuse_existing_network: true
      controlPlaneMachineType: g3.2xlarge   # compute mode only (an instance size)
      workerMachineType: g4c.kube.small     # managed: a *.kube.* size; compute default g3.2xlarge
      # image: ubuntu-jammy           # compute-mode instance image (the default)
      tags:                            # managed pools only
        - adhar
        - adhar-mgmt

environmentTemplates:
  nonprod-defaults:
    coreServices:
      cilium:
        chart:
          repoURL: https://helm.cilium.io/
          name: cilium
          version: 1.15.7

environments:
  dev:
    type: non-production
    provider: civo
    template: nonprod-defaults
    clusterConfig:
      - key: name                     # the Cilium cluster-mesh name
        value: adhar-mgmt
      - key: nodeCount
        value: "3"
    autoscaling:
      enabled: true
      minWorkers: 2
      maxWorkers: 4
```

Instance sizes and image names differ per region. Confirm them with the Civo CLI
before the first run rather than copying these values verbatim. Two keys that
look meaningful are not: `disk_image` has never been read by either mode (the
compute image is `image`), and the old `cluster_mode: k3s` spelling is rejected —
use `clusterMode: managed`. The legacy single `size` still sizes every node the
role sizes above do not. Note that the node autoscaler can only grow compute-mode
clusters (it creates an instance and kubeadm-joins it).

## 3. Run it

```bash
export CIVO_TOKEN="…"
./adhar up -f config.yaml --env dev --dry-run
./adhar up -f config.yaml --env dev

export KUBECONFIG=~/.adhar/clusters/adhar/kubeconfig   # cluster is `adhar` unless --name is passed
./adhar get status
```

Teardown:

```bash
./adhar down -f config.yaml --env dev

# Keep the cluster's volumes (and their data); prints how to delete them later
./adhar down -f config.yaml --env dev --keep-volumes

# Also delete unattached pvc-* volumes that no other cluster claims, unlisted
./adhar down -f config.yaml --env dev --purge-orphaned-volumes
```

Compute mode installs no block-storage CSI driver, so a compute cluster makes no
Civo volumes of its own. The managed (k3s) cluster's volumes are found by the
cluster UUID Civo's CSI driver stamps on each, which `adhar up` records next to
the install id and `adhar down` records again before the delete; the full rules
are in the [Provider Guide](PROVIDER_GUIDE.md#block-volumes-on-adhar-down-attributed-at-creation-deleted-after-confirmation).

### What teardown removes, and what it deliberately leaves

In compute mode the provider creates the instances, firewall, network and SSH key
and removes all four. The controllers running **inside** the cluster create two more
things that no tracker knows about, and both are swept **before** the network is
deleted — a load balancer holds a reference to the network, so leaving one behind
makes the network deletion fail and the next run inherits it:

| Created by | Resource | Removed by teardown |
| --- | --- | --- |
| provider | instances, firewall, network, SSH key | yes |
| cloud-controller-manager | one load balancer per `LoadBalancer` Service | yes |
| CSI driver (managed k3s) | volumes Civo stamped with this cluster's UUID (`ClusterID`) | yes — under `adhar down`, after the cluster is gone: deleted under the teardown's confirmation (or `--yes`) and read back; `--keep-volumes` keeps them. `adhar cluster delete` detaches and deletes them with the cluster |
| CSI driver | unattached `pvc-*` volumes claimed by nobody | offered behind a confirmation typed at a terminal when no Kubernetes cluster and no platform instance is left in the region; or `--purge-orphaned-volumes` (unlisted) |
| anything | a volume attached elsewhere, or tagged for another cluster | never |

Load balancers are matched by **identity, not by name**: the cluster's instance tag,
one of its instance names, one of its instance IPs, or its Civo cluster id. Prefix
matching was tried and is wrong in a way that matters — a load balancer called
`adhar-mgmt-gateway` is indistinguishable from cluster `adhar` fronting a service
called `mgmt-gateway`, so tearing down `adhar` would have deleted cluster
`adhar-mgmt`'s load balancer and taken its traffic down with it.

### Quota preflight

Civo's limits are per-account and modest by default, so `adhar up` reads them
(`GetQuota`) and refuses before provisioning anything if the cluster will not fit,
naming each exhausted limit: instances, CPU cores, RAM, disk and networks. The
**load-balancer** quota is deliberately not a blocker — an exhausted one leaves the
Gateway Service `Pending` while the platform still comes up on its node ports, so
refusing to build the cluster over it would turn a recoverable inconvenience into a
hard failure. A token that cannot read the quota logs a warning and proceeds.

## 4. What to watch on a first run

- **The account's volume quota, not attachments.** On managed k3s every Civo
  volume counts against an account-wide quota (40 on the account measured), so
  the platform makes node-local `adhar-local` the default there too and demotes
  `civo-volume`; the stores that must outlive a node ask for `adhar-block`,
  which on Civo is an alias of the default class. Unattached `pvc-*` volumes of a
  cluster deleted outside `adhar down` keep counting — a bring-up on 2026-10-17
  found the quota at 40/40 from them and Gitea Pending. Sweep them with
  `adhar down --purge-orphaned-volumes`.
- **Account quotas.** Civo accounts start with modest instance, RAM and volume
  quotas; the full profile will exceed a default account. `adhar up` checks
  instances, CPU, RAM, disk, networks and volumes before provisioning anything
  (see the quota preflight above) and names what is short, so this surfaces as a
  refusal in the first seconds rather than a half-built cluster ten minutes in.
- **On managed k3s the control plane runs on one of YOUR nodes.** The k3s server
  (API + datastore) lives on the pool's first node — the one with the public IP.
  The platform taints and labels that node as the control plane before it
  installs anything else, because a k3s server sharing its node with the
  platform stopped answering ~30 minutes into the sync. If port 6443 stops
  answering while the node still pings, it is the k3s server, not the network;
  Civo managed has no SSH, so recreate rather than wait.
- **No cloud integration on `compute`, by design.** The Civo
  cloud-controller-manager resolves `CIVO_CLUSTER_ID` against the MANAGED
  Kubernetes API, which a kubeadm cluster on plain instances does not have: it
  nil-panics and never clears `node.cloudprovider.kubernetes.io/uninitialized`.
  The Civo CSI plugin then needs `.spec.providerID`, which only the CCM sets. So
  compute mode runs with no CCM and no CSI: node-local `adhar-local` is the only
  StorageClass, and block storage needs `clusterMode: managed`
  (`civo/cloud_integration.go`).
- **The platform edge comes from the NODES on `compute`.** No CCM means no
  `LoadBalancer` Service, so the Cilium Gateway runs in **host-network mode**:
  Envoy binds :80 and :443 in each node's own network namespace, the firewall
  opens both ports, and external-dns publishes the instances' public IPs as the
  platform's A records (see §4.1). `clusterMode: managed` keeps the ordinary
  Service + load-balancer path.
- **`clusterMode`.** Three values, the same on every cloud: `compute` (the
  Adhar-managed kubeadm path this documentation describes), `managed` (Civo's
  own k3s — Civo runs the control plane, and the node sizes come from the
  `*.kube.*` family, default `g4c.kube.small`, not the `g3.*` instance sizes)
  and `provided` (a cluster that
  already exists; Adhar installs onto it and never deletes it). The old
  `cluster_mode: k3s` spelling is rejected rather than mapped.

  **Civo is the one cloud whose shipped config sets `managed`** (every other
  provider's ships `compute`, 2026-10-08). The reason is the CCM above: on AWS,
  Azure, GCP and DigitalOcean compute mode installs a cloud-controller-manager
  and the Gateway gets a real load-balancer address, and on Civo it cannot. Civo
  compute mode works — the edge comes from the nodes instead (§4.1) — but it is
  the newer path and the managed one is what has been exercised here.

### 4.1 The edge in compute mode (host-network Gateway)

Compute mode has no load balancer, so the Gateway is reachable on the nodes
themselves. Three things inside Cilium have to agree, and the platform sets all
three (`rewriteCiliumGatewayHostNetwork`) — the first attempt set only the first
and produced a Gateway that reported `Programmed` while nothing listened on 443:

1. `gateway-api-hostnetwork-enabled: "true"` in `cilium-config`,
2. `NET_BIND_SERVICE` on the `cilium-envoy` container — a port below 1024 cannot
   be bound without it,
3. `--keep-cap-net-bind-service` on `cilium-envoy-starter`, which otherwise drops
   that capability before it execs Envoy.

And three outside it:

- the cluster firewall opens **80** and **443** (`gateway-http`/`gateway-https`
  rules; an existing firewall is reconciled, so re-running `adhar up` adds them
  to a cluster built before they existed),
- external-dns publishes the instances' **public** IPs, handed to it as
  `external-dns.alpha.kubernetes.io/target` on the Gateway. Its own status
  carries the PRIVATE addresses, and `--policy=upsert-only` means a private
  record is never retracted — 140 of them had to be deleted through the API on
  2026-10-06,
- CoreDNS resolves `*.<host>` adhar-controlplane to a selector-less shim Service whose
  EndpointSlice lists the nodes' internal addresses. Pods must not be sent to
  the public address: it is NAT'd back to a node and hairpinning generally fails,
  and every oauth2-proxy does OIDC discovery against `https://keycloak.<host>`
  at start-up and exits if it cannot resolve.

TLS is unaffected: the certificate comes from the Civo DNS-01 webhook solver, so
`*.<host>` is a real Let's Encrypt wildcard in both modes.

Trade-off worth knowing: there is one Envoy per node and DNS round-robins
between them, so losing a node removes one A record's worth of capacity until
the next reconcile rewrites the target list. A cloud load balancer
(`clusterMode: managed`) health-checks instead.

## 5. Related

[Provider guide](PROVIDER_GUIDE.md) ·
[DigitalOcean provider](DIGITALOCEAN_PROVIDER.md) (the verified reference) ·
[Production guide](PRODUCTION.md) ·
[Troubleshooting](TROUBLESHOOTING.md)
