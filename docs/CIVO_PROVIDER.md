# Civo provider

Adhar on Civo: kubeadm on Civo instances (`clusterMode: compute`, the shipped
mode). Civo's managed k3s cannot hold the platform: `adhar up` refuses it. Civo is the closest
analogue to DigitalOcean in this repository — small, flat API, cheap instances.

> **Status: compute mode is live-verified.** On `mum1` (2026-12-14, a
> g3.2xlarge control plane + 3 × g3.2xlarge workers, kubeadm 1.37.4) the full
> production profile came up with 84 of 85 apps Healthy in about 20 minutes and
> the 85th shortly after; every URL served from the nodes with a Let's Encrypt
> certificate, and the control plane peaked at ~4 cores / 7 GiB with no restarts.
> **Managed k3s cannot hold the platform, and the preflight refuses it.** Civo
> hosts the k3s server off the cluster with a fixed memory ceiling; it died in
> 7 of 7 bring-ups (2026-10-09 to 2026-12-14), and a bare cluster loaded with
> nothing but the platform's CRDs reproduced it on 2026-12-15 (§ "Why managed
> k3s is refused" below). See
> [PROVIDER_GUIDE.md](PROVIDER_GUIDE.md#2-verification-status-what-is-proven-where)
> for the matrix, and the [DigitalOcean provider guide](DIGITALOCEAN_PROVIDER.md)
> for everything that is not cloud-specific.

| | |
|---|---|
| Provisioning model | kubeadm on Civo instances (`clusterMode: compute`: the code default and the shipped `examples/civo-config.yaml`), Civo managed k3s (`clusterMode: managed`) is refused by the preflight: its hosted control plane dies under the platform's CRDs |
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
  enableHAMode: true                   # HA platform manifests — and, in compute mode, 3 control
                                       # planes behind a Civo load balancer (§2.1)
  email: admin@example.com

providers:
  civo:
    type: civo
    region: LON1
    primary: true
    useEnvironment: true
    clusterMode: compute               # kubeadm on instances; `managed` = Civo k3s
    config:
      network_label: adhar-network     # compute mode; or network_id: an existing network
      controlPlaneMachineType: g3.2xlarge   # 8 vCPU / 32 GB — a 2-core control plane cannot run this platform
      workerMachineType: g3.2xlarge         # compute: an INSTANCE size; managed: a *.kube.* size
      # image: ubuntu-jammy           # compute-mode instance image (the default)
      tags:                            # every instance (compute) or pool (managed)
        - adhar
        - adhar-mgmt
      # firewall_rules:                # compute: extra rules on the cluster firewall
      #   - { protocol: tcp, start_port: "5432", cidr: "198.51.100.0/24" }

# What every non-production environment shares; add a `production` template
# the same way. An environment names one in `template:` and its own settings win.
environmentTemplates:
  non-production:
    type: non-production
    provider: civo
    isolation: namespace

environments:
  dev:
    template: non-production
    clusterConfig:
      - key: name                     # the Cilium cluster-mesh name
        value: adhar-mgmt
      - key: nodeCount
        value: "3"
      # - key: controlPlaneReplicas   # 1, 3, 5 or 7; wins over enableHAMode (which means 3)
      #   value: "1"
    autoscaling:
      enabled: true
      minWorkers: 2
      maxWorkers: 3                   # the most a 70-core / 1000 GB account holds here
```

Instance sizes and image names differ per region. Confirm them with the Civo CLI
before the first run rather than copying these values verbatim. Two keys that
look meaningful are not: `disk_image` has never been read by either mode (the
compute image is `image`), and the old `cluster_mode: k3s` spelling is rejected —
use `clusterMode: managed`. The preflight names every key that is given and not
acted on (`disk_image`, `ssh_key_ids`, `reuse_existing_network`, and in managed
mode `firewall_rules`) instead of dropping it silently. The legacy single `size` still sizes every node the
role sizes above do not. Note that the node autoscaler can only grow compute-mode
clusters (it creates an instance and kubeadm-joins it).

### 2.1 Highly available control plane (compute mode)

With `controlPlaneReplicas` of 3, 5 or 7 — or `enableHAMode: true` and no count,
which means 3 — a compute cluster gets that many kubeadm control planes with
**stacked etcd** behind a Civo load balancer, instead of one control-plane
instance on its own address. Losing one control plane (two, of five) stops
nothing: the API stays reachable through the load balancer and etcd keeps quorum.
An even count, or more than 7, is refused before anything is created.

| | |
|---|---|
| Control-plane instances | `<cluster>-cp-0` … `<cluster>-cp-<n-1>`, tagged `adhar-cluster-<cluster>` and `adhar-role-master`, size `controlPlaneMachineType` |
| API load balancer | `adhar-<cluster>-api`, in the cluster's network, `round_robin`, one TCP backend per control plane: its **private** IP, 6443 → 6443, health check on 6443 (TLS passes through to the API server) |
| Firewall | the load balancer uses the cluster's own firewall `adhar-<cluster>-fw`, which already opens 6443 to the internet and everything (etcd 2379-2380, the kubelet's 10250) inside the network |
| Endpoint | the load balancer's public IP: kubeadm's `controlPlaneEndpoint`, the API certificate's SANs, every kubeconfig and the workers' `kubeadm join` |
| etcd | one member per control plane, peering over the private network |

How it is built, in order: `<cluster>-cp-0`, then the load balancer with cp-0 as
its only backend (Adhar waits for its public IP), then the other control planes
and the workers; every machine is prepared in parallel, `kubeadm init
--control-plane-endpoint <lb>:6443 --upload-certs` runs on cp-0 (reaching its own
API through the load balancer — hence the 10-minute API timeout while the health
check turns green), and each other control plane joins with `--control-plane
--certificate-key` (a key minted fresh before each join, since kubeadm's expires
after two hours) and is added to the load balancer only **after** it serves.

Day 2: `adhar cluster upgrade` runs `kubeadm upgrade apply` on cp-0 and `kubeadm
upgrade node` on each other control plane, one at a time with a drain, then the
workers. Scaling only ever touches workers. Re-running `adhar up` with a smaller
odd count retires the youngest control planes one at a time — out of etcd through
cp-0, out of the load balancer, then deleted — and refuses a reduction that could
cost etcd its quorum (more than (n-1)/2 at once, so 3 → 1 is refused, 5 → 3 is
not). Two things are refused outright: a cluster **built with one control plane
cannot become highly available in place** (its certificates and kubeconfigs name
that instance's own address; Adhar reads the endpoint kubeadm was initialised
with over SSH before creating anything), and a single-control-plane run over a
cluster that has several. Managed k3s has no HA control plane at all.

The load balancer counts against the account's load-balancer quota; the preflight
refuses a highly available compute cluster when none is left (§3, Quota
preflight).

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
| provider (highly available control plane) | the API load balancer `adhar-<cluster>-api` | yes — by its exact name, so it is found on a re-run whose instances are already gone |
| cloud-controller-manager | one load balancer per `LoadBalancer` Service | yes |
| CSI driver (managed k3s) | volumes Civo stamped with this cluster's UUID (`ClusterID`) | yes — under `adhar down`, after the cluster is gone: deleted under the teardown's confirmation (or `--yes`) and read back; `--keep-volumes` keeps them. `adhar cluster delete` detaches and deletes them with the cluster |
| CSI driver | unattached `pvc-*` volumes claimed by nobody | offered behind a confirmation typed at a terminal when no Kubernetes cluster and no platform instance is left in the region; or `--purge-orphaned-volumes` (unlisted) |
| anything | a volume attached elsewhere, or tagged for another cluster | never |

Load balancers are matched by **identity, not by name**: the cluster's instance tag,
one of its instance names, one of its instance IPs, or its Civo cluster id. Prefix
matching was tried and is wrong in a way that matters — a load balancer called
`adhar-mgmt-gateway` is indistinguishable from cluster `adhar` fronting a service
called `mgmt-gateway`, so tearing down `adhar` would have deleted cluster
`adhar-mgmt`'s load balancer and taken its traffic down with it. The one name
match is exact, not a prefix: `adhar-<cluster>-api`, the API load balancer
Adhar itself creates — `adhar-adhar-api` can never be `adhar-mgmt`'s
`adhar-adhar-mgmt-api`.

### Quota preflight

Civo's limits are per-account and modest by default, so `adhar up` reads them
(`GetQuota`) and refuses before provisioning anything if the cluster will not fit,
naming each exhausted limit: instances, CPU cores, RAM, disk and networks, each
counted at `maxWorkers` — every node's ROOT disk counts against the disk quota, and
on a compute cluster that is the limit reached first (a g3.2xlarge is 200 GB of a
1000 GB account). The **load-balancer** quota is checked only for a highly
available compute cluster, whose API load balancer is not optional (a re-run
whose load balancer already exists needs none); a single-control-plane compute
cluster uses none, and on managed an exhausted one leaves the Gateway Service
`Pending`, with no URL answering until a load balancer frees up. A token that cannot read the
quota logs a warning and proceeds.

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
- **On managed k3s Civo HOSTS the control plane (CORRECTED 2026-12-14).** The
  k3s server is not on any of the cluster's nodes: the nodes run `k3s agent`
  against `192.168.1.2`, and the cluster's `master_ip` is merely one worker's
  public IP that the API endpoint is forwarded through. Its size cannot be
  chosen and there is no HA option. It cannot hold the platform's CRDs (the
  next bullet), so the preflight refuses managed mode for `adhar up`. Before a
  managed upgrade of a cluster that exists anyway, `adhar` names the
  claims on node-local volumes: Civo does not document whether an upgrade
  replaces nodes, and if it does that data goes with them — `adhar backup`
  first.
- **Why managed k3s is refused: the hosted control plane runs out of memory
  on the platform's CRDs (measured 2026-12-15).** A bare managed cluster (one
  g4s.kube.medium node, k3s 1.35.0, Cilium) was loaded with nothing but the
  platform's 281 CRDs, 25 every 20 s, while the k3s server's own `/metrics` was
  sampled every 5 s. Idle it held ~560 MB RSS and ~5,000 goroutines; the first
  two batches took it to 1.27 GB and 1.37 GB, and during the third (about 60
  CRDs, ~5.4 MB of the corpus's 17 MB of JSON schema) it reached ~1.6 GB and
  stopped answering. It never came back: TLS handshakes to `:6443` time out,
  the nodes lose it too, and Civo reports the cluster `ACTIVE` with every
  condition `True`. The CRDs are already persisted, so every restart reloads
  them and dies again, which is why reboots never helped. That is the same
  signature as all seven failed bring-ups, and it explains their timing: the
  bootstrap alone (Argo CD 4 MB, CNPG 1.3 MB, Gateway API 1.4 MB, Crossplane and
  45 XRDs) sits at that edge, and the GitOps phase goes far past it. Stripping
  every schema description leaves 5.5 MB, still at the ceiling, before a single
  object or watch. Nothing we control changes this (the size is not selectable;
  the only other cluster type, Talos, forces Flannel), so `adhar up` refuses
  `clusterMode: managed` on Civo in the preflight, before anything bills. A Civo
  k3s **workload** plane (the `provider-civo` Cluster composition) receives
  Kyverno, External Secrets and Alloy, ~47 CRDs and ~4 MB of schema, just below
  where the probe died: untested, and not a safe margin.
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

  **Civo ships `compute`, like every other cloud (since 2026-12-14).** It
  shipped `managed` from 2026-10-08, because compute mode has no CCM and so no
  load balancer; the edge from the nodes (§4.1) closes that gap, compute came up
  healthy on the first full run, and managed never did.

### 4.1 The edge in compute mode (host-network Gateway)

Compute mode has no load balancer for the edge (a highly available control
plane's API load balancer forwards 6443 only), so the Gateway is reachable on
the nodes themselves. Three things inside Cilium have to agree, and the platform sets all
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

The target annotation is applied under its OWN server-side-apply field manager,
`adhar-edge-dns`, and re-applied on every reconcile from the recorded addresses.
Applied under the manager that owns the rest of the Gateway (`adhar`), an
annotation-only apply asked the API server to drop the Gateway's spec, which it
refused (`spec: Required value`) — so until 2026-12-14 no host-network cluster
ever published a record, and the zone kept a previous cluster's addresses.

The recorded addresses follow the node set: the node autoscaler and
`adhar cluster scale` both re-record them after a scale, so a removed node's IP
leaves the round-robin and an added node starts serving.

The firewall opens 22, 6443, 80 and 443 to the internet and nothing else: the
NodePort range is closed (an existing firewall has the old `nodeports-*` rules
removed) — on the first full run it had published Airbyte's unauthenticated
connector builder on :31089. Members reach each other on every port and ICMP
(Cilium's node health checks ping).

TLS is unaffected: the certificate comes from the Civo DNS-01 webhook solver, so
`*.<host>` is a real Let's Encrypt wildcard in both modes. external-dns's (observed on v0.15.1; the provider is unchanged in v0.20.0)
Civo provider rewrites every multi-address A record each cycle (~120 writes every
3 minutes); the records stay correct, and Civo accepts the `*` in a wildcard
route's ownership record (`a-*.coder`), so it needs none of DigitalOcean's
`--txt-wildcard-replacement`.

Trade-off worth knowing: there is one Envoy per node and DNS round-robins
between them, so losing a node removes one A record's worth of capacity until
the scale that replaces it rewrites the target list. A cloud load balancer
(`clusterMode: managed`) health-checks instead.

### 4.2 Outgoing mail

Civo drops outgoing connections on ports 25, 465 and 587 on its own network; the
cluster's firewall already allows all egress, so no rule changes that. Ask Civo
to lift it for the account, or use a mail provider that listens on 2525 or 2587:
[Onboarding §2](ONBOARDING.md#2-mail-secret-adhar-systemadhar-smtp).

## 5. Related

[Provider guide](PROVIDER_GUIDE.md) ·
[DigitalOcean provider](DIGITALOCEAN_PROVIDER.md) (the verified reference) ·
[Production guide](PRODUCTION.md) ·
[Troubleshooting](TROUBLESHOOTING.md)
