# Custom provider — bring your own hosts

Adhar on machines you already own: bare metal, a private cloud, VMs from a
provider Adhar has no integration for. Adhar reaches the hosts over SSH and
bootstraps Kubernetes with kubeadm — the same code path that is live-verified on
DigitalOcean.

> **Status: render-verified, not live-verified.** The kubeadm flow is shared with
> the DigitalOcean path that has run end to end, but no full run against
> bring-your-own hosts has been completed. See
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
| Control plane | Exactly one host is supported today |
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
        - 192.0.2.10           # exactly one control plane is supported
      workerIPs:
        - 192.0.2.11
        - 192.0.2.12
        - 192.0.2.13
      sshUser: ubuntu
      sshKeyPath: ~/.ssh/id_ed25519       # passphrase-less
      sshPort: 22                         # only 22 is supported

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
    provider: custom
    template: nonprod-defaults
    clusterConfig:
      - key: name                       # the Cilium cluster-mesh name
        value: adhar-mgmt
      - key: nodeCount
        value: "3"             # must match the number of workerIPs
```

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
  from `masterIPs`/`workerIPs`, and CoreDNS resolves `*.<defaultHost>` inside the
  cluster to the nodes' internal addresses. Open 80/443 to the hosts. If they
  sit behind a NAT or a load balancer of your own, point DNS at that instead.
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
