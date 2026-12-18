# Custom provider — bring your own hosts

Adhar on machines you already own: bare metal, a private cloud, VMs from a
provider Adhar has no integration for. Adhar reaches the hosts over SSH and
bootstraps Kubernetes with kubeadm — the same code path that is live-verified on
DigitalOcean.

> **Status: live-verified (2026-12-15).** Five Ubuntu 22.04 hosts on a private
> network (1 control plane + 4 workers, 8 vCPU / 32 GiB each, provisioned by hand
> as plain VMs on Civo `mum1` with no Adhar integration involved) ran the full
> production profile on kubeadm v1.37.4: platform ready in ~20 min, 84/85 apps
> Healthy, every URL served from `edgeAddresses` with a Let's Encrypt
> certificate and its records published by external-dns. A re-run of `adhar up`
> was idempotent, the cluster's own SSH key was authorised on every host and
> mirrored for the in-cluster autoscaler, and a scale-up joined a retired
> worker back. The CLI scale-down that retired it stranded the 24 pods whose
> `adhar-local` volumes were on that host; `adhar cluster scale` now REFUSES to
> retire a node holding node-local volumes (and names them), leaving shrinking
> to the node autoscaler, which picks a node without any. The Volcano batch
> canary (A2.9 preflight, A2.10 native-path fallback) and the golden-path
> scaffold (A1.7) passed against it. See
> [PROVIDER_GUIDE.md](PROVIDER_GUIDE.md#2-verification-status-what-is-proven-where).

**Adhar never creates or deletes these machines.** It configures them. That has
two consequences worth stating plainly:

- There is no autoscaling beyond the hosts you listed: Adhar cannot buy a host,
  so scaling only moves the boundary within `workerIPs` (see §3). Size the
  cluster up front.
- `adhar down` removes the Kubernetes layer and local state; it does not
  decommission your servers.

| | |
|---|---|
| Provisioning model | kubeadm over SSH against hosts you provide |
| Control plane | One host, or an odd number (3, 5, 7) behind a `controlPlaneEndpoint` you provide (§2.1) |
| Kubernetes | `globals.DefaultKubernetesVersion` (v1.37.0) unless pinned |

## 1. Host requirements

- Ubuntu 22.04 or 24.04 LTS (the apt-based node prep every provider shares).
- A user with passwordless `sudo`, reachable over SSH with a key you hold.
- Hosts able to reach each other on the cluster network, and outbound to the
  internet for image pulls.
- Swap off, and a kernel that supports the Cilium eBPF data path.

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
  custom:
    type: custom
    region: on-prem            # a label; nothing is looked up from it
    primary: true
    config:
      masterIPs:
        - 192.0.2.10           # one host, or 3 / 5 / 7 with controlPlaneEndpoint (§2.1)
      # controlPlaneEndpoint: 192.0.2.100   # your TCP load balancer or virtual IP in front of
      #                                     # every masterIPs host on 6443 (required with >1)
      workerIPs:
        - 192.0.2.11
        - 192.0.2.12
        - 192.0.2.13
      sshUser: ubuntu
      sshKeyPath: ~/.ssh/id_ed25519       # passphrase-less
      sshPort: 22                         # only 22 is supported
      # Only when the hosts are reached from the internet on OTHER addresses
      # than the ones above (a NAT, a cloud's floating IPs, your own load
      # balancer): what DNS should carry. Default: masterIPs + workerIPs.
      # edgeAddresses: [203.0.113.10, 203.0.113.11]

# What every non-production environment shares; add a `production` template
# the same way. An environment names one in `template:` and its own settings win.
environmentTemplates:
  non-production:
    type: non-production
    provider: custom
    isolation: namespace

environments:
  dev:
    template: non-production
    clusterConfig:
      - key: name                       # the Cilium cluster-mesh name
        value: adhar-mgmt
      - key: nodeCount
        value: "3"             # must match the number of workerIPs
```

**Run `adhar up` from where the host addresses are reachable.** Adhar dials the
`masterIPs`/`workerIPs` over SSH and the hosts join each other on the same
addresses, so on a cloud that NATs public addresses (Civo, most VPCs) list the
PRIVATE addresses, run `adhar up` from a machine inside that network (the
control-plane host itself works), and put the public ones in `edgeAddresses`.

**The cluster gets an SSH key of its own.** `adhar up` generates one per cluster
(`~/.adhar/clusters/<name>/id_ed25519`), adds its public half to the SSH user's
`authorized_keys` on every host with your key, and mirrors it into the cluster
as Secret `adhar-system/adhar-cluster-ssh`. That is what lets the node
autoscaler, which runs inside the cluster where your `sshKeyPath` does not
exist, join and retire the listed hosts. A host added to `workerIPs` later is
opened to it by the `adhar cluster scale` that first joins it. `adhar down`
removes exactly that line again on every host (run it from the machine that
holds `~/.adhar/clusters/<name>`; elsewhere it says which line to remove).

### 2.1 Highly available control plane

List three (or five, or seven) hosts in `masterIPs` and name the address in front
of them as `controlPlaneEndpoint`, and Adhar builds a kubeadm control plane with
**stacked etcd** on those hosts behind that address: `kubeadm init
--control-plane-endpoint <endpoint>:6443 --upload-certs` on the first host, `kubeadm
join --control-plane --certificate-key` on each of the others (a key minted fresh
before each join), and every worker joins through the endpoint. The endpoint is in
the API certificate's SANs and in every kubeconfig, so losing any one control plane
(two, of five) leaves the API reachable and etcd at quorum.

```yaml
      masterIPs: [192.0.2.10, 192.0.2.20, 192.0.2.30]
      controlPlaneEndpoint: 192.0.2.100      # or api.example.com, optionally :6443
      workerIPs: [192.0.2.11, 192.0.2.12, 192.0.2.13]
```

**The endpoint is yours, as every load balancer is on this provider.** It can be
HAProxy or nginx in TCP mode, a hardware load balancer, or a virtual IP the
control-plane hosts hold themselves (keepalived, kube-vip). It must:

- forward **TCP 6443** to port 6443 of every host in `masterIPs`, passing TLS
  through (the API server terminates it), with a TCP or `/readyz` health check on
  6443 so a dead control plane leaves the rotation;
- already reach the **first** host when `adhar up` starts — that host's `kubeadm
  init` reaches its own API through the endpoint (it waits up to 10 minutes for
  the health check to turn green);
- be reachable from every host and from where you run `adhar`; and
- not be one of the control-plane hosts' own addresses (refused: that host's
  failure would take the API with it).

The control-plane hosts must reach each other on 2379-2380 (etcd), 6443 and 10250.

What is checked before anything runs on a host: an odd number of control planes
(`1, 3, 5, 7`), every host once, no host in both `masterIPs` and `workerIPs` (worker
scaling would drain and reset it), the endpoint required with more than one, and on
port 6443 only. A spec's `controlPlaneReplicas` is checked against `masterIPs` —
the hosts are the control plane here, and `enableHAMode` does not change their
number.

A **single host with an endpoint** is initialised behind it too. Unlike a single
host without one — whose certificates and kubeconfigs name the host itself, so it
cannot grow in place — it can become highly available later: add two hosts to
`masterIPs` and re-run `adhar up`; Adhar joins the new ones (the first host in
the list must stay one already in the cluster, or the run is refused rather than
initialising a second cluster on a new first host). Removing a control plane is
manual: drain it, `kubeadm reset -f` on it, `etcdctl member remove` its member
through another control plane, delete its Node, then take it out of `masterIPs`
and your load balancer — never more than (n-1)/2 at once.

`adhar cluster upgrade` runs `kubeadm upgrade apply` on the first host and
`kubeadm upgrade node` on each other control plane, one at a time with a drain,
then the workers. `adhar down` resets the workers, then the control planes, the
first one last.

`nodeIPs` is the legacy host list — its first entry is the control plane and the
rest are workers — used only when `masterIPs` is empty; `username` is the legacy
name for `sshUser`. Prefer the current names.

## 3. Run it

```bash
./adhar up -f config.yaml --env dev --dry-run
./adhar up -f config.yaml --env dev

export KUBECONFIG=~/.adhar/clusters/adhar/kubeconfig   # cluster is `adhar` unless --name is passed
./adhar get status
```

Because Adhar owns no infrastructure here, the create step is the SSH bootstrap
only: no VPC, no load balancer, no volumes.

Scaling moves the cluster boundary within `workerIPs` rather than creating
machines: `adhar cluster scale adhar --workers N -f config.yaml` (the cluster
name, `adhar` unless `--name` was passed) joins the first N hosts that
are not members yet (prep + `kubeadm join`) and retires the ones beyond N
(drain, delete the Node, `kubeadm reset` on the host). To go past the list,
add hosts to `workerIPs` first.

## 4. Load balancing, storage and DNS are yours

The cloud providers get these from the cloud. On your own hosts you supply them:

- **Ingress.** There is no load balancer to give the Gateway an address, so the
  Cilium Gateway runs in **host-network mode**: Envoy binds :80 and :443 on every
  host (control plane included), external-dns publishes the hosts' addresses
  from `masterIPs`/`workerIPs` — or `edgeAddresses` when set — and CoreDNS
  resolves `*.<defaultHost>` inside the cluster to the nodes' internal
  addresses. Open 80/443 to the hosts. Behind a NAT or a load balancer of your
  own, list its addresses in `edgeAddresses` so DNS carries them: a private host
  address in a public zone resolves and never connects.
- **Storage.** There is no cloud block storage, so the create step installs the
  [local-path provisioner](https://github.com/rancher/local-path-provisioner)
  (pinned in `custom/cloud_integration.go`) and marks `local-path` the default
  StorageClass: PersistentVolumes are node-local hostPath directories — fine
  for a lab, not replicated. Install a storage provider that suits your
  hardware (Longhorn, Rook/Ceph, your SAN's CSI) before trusting the full
  catalogue with data.
- **DNS and TLS.** Point `*.<defaultHost>` at the hosts (or your load balancer). Two routes to a
  publicly trusted wildcard certificate:

  1. **Delegate the platform host to a DNS service the platform can solve DNS-01
     with** — `digitalocean`, `aws`, `gcp`, `azure` or `cloudflare` — and set
     `globalSettings.dnsProvider` to it with that provider's credentials. The
     cluster stays on your own hosts; only the zone lives there. Cloudflare is the
     lightest (one API token). This is the only path that works for a host that is
     not reachable from the internet, because DNS-01 never contacts the cluster.
  2. **Bring your own certificate**: leave `dnsProvider` unset and replace the
     platform certificate Secret with yours.

  Either way, create the zone first and delegate **only the platform label** at your
  registrar — `platform` for `platform.example.com` — leaving the apex where it is.
  Let's Encrypt reads CAA *up* the tree, so a registrable domain delegated to
  nameservers that hold no zone for it makes every order fail with a SERVFAIL on CAA
  while every app still resolves perfectly. Steps, verification and the capability
  table: [Provider guide §7](PROVIDER_GUIDE.md#7-dns-delegate-the-platform-host-before-adhar-up).

## 5. Related

[Provider guide](PROVIDER_GUIDE.md) ·
[DigitalOcean provider](DIGITALOCEAN_PROVIDER.md) (the verified reference) ·
[Production guide](PRODUCTION.md) ·
[Troubleshooting](TROUBLESHOOTING.md)
