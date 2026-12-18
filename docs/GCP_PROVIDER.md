# GCP provider

Adhar on Google Cloud: Compute Engine instances bootstrapped with kubeadm, the full adhar platform on GCP.

> **Status: live-verified in compute mode** — cluster creation, a real load
> balancer for the Gateway, node autoscaling, the full production profile and a
> clean `adhar down` ([§6](#6-what-the-first-live-bring-up-cost-and-why) is what
> that took). No GKE (`clusterMode: managed`) run is recorded. Matrix:
> [PROVIDER_GUIDE §2](PROVIDER_GUIDE.md#2-verification-status-what-is-proven-where).

| | |
|---|---|
| Provisioning model | kubeadm on Compute Engine instances (default); GKE via `clusterMode: managed`; an existing cluster via `clusterMode: provided` |
| Kubernetes | `globals.DefaultKubernetesVersion` (v1.37.0) unless pinned |
| DNS | Cloud DNS, or any zone you point at the load balancer |

## 1. One-time Google Cloud setup

Do this once per project, before the first `adhar up`. A brand-new Google Cloud
project has every API switched off and a service account with no permissions, and
the failures that follow are indirect enough to be worth walking through in order.

### 1.1 Project and billing

```bash
PROJECT=adhar-cloud           # your project id
REGION=asia-southeast1        # pick one close to your users
ZONE=$REGION-a
```

Create the project and **attach a billing account** to it. Billing is not
optional and not only about cost: the Cloud DNS and Compute APIs refuse to serve
a project without it, and the error names billing only sometimes, so a
provisioning run can fail in a way that looks like a permissions problem.

Verify, as a user with access to the billing account:

```bash
gcloud billing projects describe $PROJECT --format='value(billingEnabled)'
# must print: True
```

### 1.2 Service account and key

Adhar needs a **service account key file**, not only Application Default
Credentials. Provisioning works from ADC alone, but the edge DNS step mounts a
key into external-dns and the cert-manager DNS-01 solver, so a deployment with a
real `defaultHost` fails at `configuring edge DNS (gcp)` without one.

```bash
SA=adhar@$PROJECT.iam.gserviceaccount.com

gcloud iam service-accounts create adhar \
  --project $PROJECT --display-name "Adhar platform provisioner"

gcloud iam service-accounts keys create ~/.config/gcloud/$PROJECT-adhar.json \
  --iam-account $SA --project $PROJECT
```

Keep the key out of Git. Point `serviceAccountKeyFile` at its path; `~` is
expanded.

### 1.3 IAM roles

Grant all four, and `roles/container.admin` as well for `clusterMode: managed`
(GKE). The preflight asks GCP which of the permissions the chosen mode's create
uses the account holds (`projects.testIamPermissions`) and refuses before
anything is created, naming each missing permission and the role that grants
it. The last of the four is the one that is easy to miss and the one whose
absence is hardest to read, because the resulting error blames the API rather
than the role:

```bash
for role in \
  roles/compute.admin \
  roles/dns.admin \
  roles/iam.serviceAccountUser \
  roles/serviceusage.serviceUsageAdmin
do
  gcloud projects add-iam-policy-binding $PROJECT \
    --member="serviceAccount:$SA" --role="$role" --quiet
done
```

| Role | Why |
| --- | --- |
| `roles/compute.admin` | Instances, disks, networks, subnets, firewall rules, addresses, forwarding rules, health checks, backend services |
| `roles/dns.admin` | external-dns writes one record per app; cert-manager writes the ACME TXT records |
| `roles/iam.serviceAccountUser` | Needed when the nodes themselves run as a service account |
| `roles/container.admin` | **`clusterMode: managed` only.** Creates, upgrades and deletes the GKE cluster, and — through GKE's IAM authorizer — lets `adhar up` install the platform's CRDs and cluster-wide RBAC inside it. `roles/container.clusterAdmin` is not enough: it manages clusters but cannot write inside them |
| `roles/serviceusage.serviceUsageAdmin` | Lets the account enable and read the APIs below. Without it, `gcloud services enable` fails with `PERMISSION_DENIED: serviceusage.services.enable` while `gcloud services list` fails with `AUTH_PERMISSION_DENIED` — both of which read like the API is off rather than the role being absent |

**How to tell the two apart.** The distinction matters because the remedy is
different, and the message is not obvious:

```bash
gcloud services list --project $PROJECT        # AUTH_PERMISSION_DENIED -> role missing
gcloud compute zones list --project $PROJECT   # SERVICE_DISABLED       -> API off
```

### 1.4 Enable the APIs

```bash
gcloud services enable \
  serviceusage.googleapis.com \
  cloudresourcemanager.googleapis.com \
  compute.googleapis.com \
  container.googleapis.com \
  dns.googleapis.com \
  iam.googleapis.com \
  --project $PROJECT
```

Two traps here.

**`container.googleapis.com` is required even in kubeadm mode.** The provider
constructs its GKE client unconditionally, so a disabled Container API fails
provider construction before a single instance is created. It is not only for
`clusterMode: managed`.

**Service Usage cannot bootstrap itself.** On a project where it has never been
used, nothing can enable it, including the command above — the API needed to turn
APIs on is itself off. Break the cycle once from the console, with a user account:

```
https://console.developers.google.com/apis/api/serviceusage.googleapis.com/overview?project=<PROJECT_NUMBER>
```

After that, everything else can be enabled from the CLI.

### 1.5 Quota

Two CPU quotas apply and either can stop a create: `CPUS` per region (a new
project commonly caps it between 8 and 24) and the project-wide
`CPUS_ALL_REGIONS`, which is often the lower of the two. The shipped `examples/gcp-config.yaml`
— an `e2-highmem-8` control plane and 3 `e2-highmem-8` workers, autoscaling to
4 — asks for 32 vCPU at rest and 40 at full size. `pd-balanced` and `pd-ssd`
boot disks also count against `SSD_TOTAL_GB`. The preflight checks these before
anything is created and refuses naming the limit, but raise them before the first
run:

```bash
gcloud compute regions describe $REGION --project $PROJECT \
  --format='table(quotas.metric,quotas.limit,quotas.usage)' | grep -E 'CPUS|DISKS|SSD|ADDRESSES'
gcloud compute project-info describe --project $PROJECT \
  --format='table(quotas.metric,quotas.limit,quotas.usage)' | grep CPUS_ALL_REGIONS
```

### 1.6 Cloud DNS zone and registrar delegation

Nothing in Adhar creates the zone. Create it, then delegate the subdomain at your
registrar — this is the only step that happens outside Google Cloud.

```bash
HOST=cloud.example.com        # must equal globalSettings.defaultHost

gcloud dns managed-zones create adhar-platform \
  --project $PROJECT --dns-name "$HOST." \
  --description "Adhar platform zone for $HOST"

gcloud dns managed-zones describe adhar-platform \
  --project $PROJECT --format='value(nameServers)'
```

That prints four nameservers of the form `ns-cloud-XX.googledomains.com.`. At your
registrar, on the **parent** zone, add one `NS` record per nameserver for the
subdomain label only:

| Field | Value |
| --- | --- |
| Type | `NS` |
| Name / host | the subdomain label alone, e.g. `cloud` for `cloud.example.com` |
| Value | each of the four nameservers, one record each |
| TTL | 1 hour |

Nothing else at the registrar changes: the parent apex and its existing records
are untouched. Delegating a subdomain rather than moving the whole domain means a
mistake here cannot take your main site down.

Confirm delegation before deploying. It can take up to the parent zone's TTL:

```bash
dig +short NS $HOST      # must return the four googledomains.com nameservers
```

If you would rather not delegate, you can skip this section, set
`dnsProvider: none`, and add a wildcard `A` record for `*.<host>` by hand once the
Gateway has its external IP. You then give up automatic records and wildcard
certificates, and the platform stays on self-signed TLS.

#### The trap: the APEX must resolve too, even though nothing of yours lives there

Delegate the **subdomain**, and leave the registrable domain (`example.com`) served
by whoever holds it. Pointing the whole domain at Cloud DNS while only the subdomain
zone exists there is the one mistake that looks like it worked: every app resolves,
every URL loads, and certificates can never be issued.

This platform hit it. `cloud.adhar.io` resolved perfectly from the Cloud DNS zone,
but `adhar.io` had been delegated to the same Google nameservers with no apex zone
behind them, so the apex had no authoritative server. Let's Encrypt walks **up** the
tree reading CAA records, so issuing `*.cloud.adhar.io` also queries CAA for
`cloud.adhar.io` *and* `adhar.io`; the apex lookup returned SERVFAIL and every order
failed with:

```
DNS problem: SERVFAIL looking up CAA for adhar.io
  - the domain's nameservers may be malfunctioning
```

The message names CAA, so it reads as a certificate fault. It is a delegation fault.
Either layout is fine as long as the apex is served by *something*:

- apex at the registrar, subdomain delegated to Cloud DNS (the layout above); or
- an apex zone in Cloud DNS as well, with the registrar pointing at **that zone's**
  nameservers, and an `NS` record for the label inside it.

A CAA record is not required — no CAA means any CA may issue. Add one only to pin
issuance (`0 issue "letsencrypt.org"`, `0 issuewild "letsencrypt.org"`).

**If you are moving the apex back to your registrar**, add the delegation `NS`
records in the registrar's zone *first*, then change the nameservers. The other order
leaves the platform subdomain unresolvable for the propagation window, and the
registry itself can lag its own database — check what is actually published with
`dig +norecurse NS example.com @a0.nic.io` (substitute your TLD's nameserver) rather
than trusting a resolver's cache.

### 1.7 Verify readiness

All five must pass before `adhar up`:

```bash
gcloud auth activate-service-account --key-file ~/.config/gcloud/$PROJECT-adhar.json
gcloud config set project $PROJECT

gcloud billing projects describe $PROJECT --format='value(billingEnabled)'  # True
gcloud services list --enabled --project $PROJECT | grep -E 'compute|container|dns'
gcloud compute zones list --project $PROJECT --limit 1                      # no SERVICE_DISABLED
gcloud dns managed-zones list --project $PROJECT                            # your zone
dig +short NS $HOST                                                          # googledomains
dig +noall +comment CAA "${HOST#*.}"          # status: NOERROR — NOT SERVFAIL
```

That last line is the one that is easy to skip and expensive to miss: it checks the
REGISTRABLE domain, not the platform host, because Let's Encrypt reads CAA up the
tree. An empty answer is correct; `SERVFAIL` means the apex is delegated to
nameservers that hold no zone for it and no certificate can ever be issued.

## 2. Credentials

```yaml
providers:
  gcp:
    type: gcp
    region: us-central1
    primary: true
    projectId: my-gcp-project
    useApplicationDefault: true          # gcloud auth application-default login
    # serviceAccountKeyFile: /path/to/key.json   # needed for edge DNS, see below
    # useComputeMetadata: true           # when Adhar runs on a GCE instance
    # impersonateServiceAccount: adhar@project.iam.gserviceaccount.com
```

With a key file you may instead set the standard environment variable, which the
provider reads:

```bash
export GOOGLE_APPLICATION_CREDENTIALS=/path/to/key.json
```

The service account needs Compute Admin (instances, disks, networks, subnets,
firewall rules, routers and Cloud NAT, addresses, forwarding rules, health
checks, backend services) and, for DNS, DNS Administrator on the zone. Add
Service Account User if the nodes themselves run as a service account.

**Application Default Credentials are not enough when `dnsProvider` is set.**
Provisioning works from ADC alone, but the edge DNS step needs a key file it can
mount into external-dns and the cert-manager DNS-01 solver, so a deployment with
a real `defaultHost` fails at `configuring edge DNS (gcp)` unless you give it
`serviceAccountKeyFile` (or `GOOGLE_APPLICATION_CREDENTIALS`) together with
`projectId`.

**Enable these APIs on the project before the first run**, because a brand-new
project has all of them off and the one that turns the others on is itself off:

```bash
# Service Usage first, from the console if the CLI cannot reach it:
#   https://console.developers.google.com/apis/api/serviceusage.googleapis.com/overview?project=<PROJECT>
gcloud services enable \
  serviceusage.googleapis.com cloudresourcemanager.googleapis.com \
  compute.googleapis.com container.googleapis.com \
  dns.googleapis.com iam.googleapis.com --project <PROJECT>
```

`container.googleapis.com` is required **even in kubeadm mode**: the provider
constructs its GKE client unconditionally, so a disabled Container API fails
provider construction before any instance is created.

A service account cannot enable Service Usage on a project where it has never
been used. Do that one from the console, or with a user account.

## 3. Configuration

```yaml
globalSettings:
  adharContext: adhar-mgmt
  defaultHost: platform.example.com
  defaultHttpPort: 80
  defaultHttpsPort: 443
  enableHAMode: true
  email: admin@example.com

providers:
  gcp:
    type: gcp
    region: us-central1
    primary: true
    projectId: my-gcp-project           # required (or config.project_id)
    serviceAccountKeyFile: ~/.config/gcloud/my-gcp-project-adhar.json
    clusterMode: compute
    config:
      zone: us-central1-a
      vpc_name: adhar-vpc
      subnet_name: adhar-subnet
      subnet_cidr: 10.6.0.0/16          # firewall rules are built from this
      controlPlaneMachineType: e2-highmem-4   # the default
      workerMachineType: n2-standard-8        # 8 vCPU / 32 GiB (default e2-highmem-8)
      disk_type: auto                   # the default; see below
      disk_size_gb: 256
      image_family: ubuntu-2404-lts-amd64   # default ubuntu-2204-lts
      image_project: ubuntu-os-cloud
      # Who may reach SSH (22) and the API server (6443). Omitting it opens both
      # to the internet and logs a warning at provisioning time.
      # admin_source_ranges: ["203.0.113.4/32"]

# What every non-production environment shares; add a `production` template
# the same way. An environment names one in `template:` and its own settings win.
environmentTemplates:
  non-production:
    type: non-production
    provider: gcp
    isolation: namespace

environments:
  dev:
    template: non-production
    clusterConfig:
      - key: name                       # the Cilium cluster-mesh name
        value: adhar-mgmt
      - key: nodeCount
        value: "3"
    autoscaling:
      enabled: true
      minWorkers: 3
      maxWorkers: 10
```

Keys in the nested `config:` block are read as if they were at the provider
level (a root-level key wins). `disk_type: auto` (the default since 2026-12-05)
gives boot disks `pd-balanced` when the region's `SSD_TOTAL_GB` quota has room
for them, and `pd-standard` with a warning otherwise; PersistentVolumes on `adhar-block` then stay on
`pd-standard` so they cannot exhaust `SSD_TOTAL_GB` at runtime.

Three things about this block used to behave differently from how it reads, and
were fixed on 2026-09-19:

- **`subnet_cidr` is now actually used by the firewall rules.** The internal rule
  hardcoded `10.0.0.0/24` as its source range, so any cluster on a different
  subnet had node-to-node traffic dropped and never finished joining. The
  recommended `10.6.0.0/16` above was one such value.
- **`disk_type` and `disk_size_gb` are now honoured.** Both were parsed, defaulted
  and then ignored: every node got 50 GB of `pd-standard` whatever you asked for.
- **`clusterConfig` keys are matched ignoring case and separators.** `node_count`
  and `nodeCount` are the same key. Only camelCase matched before, so the
  snake_case spellings used in this document and in the shipped test fixtures
  were silently dropped and the worker count fell back to its default.

Firewall rules are also scoped to a per-cluster network tag now, and the rule set
includes HTTP/HTTPS, the NodePort range, and Google's load balancer health-check
ranges — without the last of those the Gateway's LoadBalancer has backends that
never turn healthy, so the platform is unreachable even with every pod running.

The project id has no sensible default — set it. A missing or placeholder project
id is the most common first-run failure, and the shipped sample configs
historically carried `YOUR_PROJECT_ID` placeholders that create an orphan
instance before failing.


### Managed mode (GKE)

The default is kubeadm on compute. One switch on the provider hands the control
plane to GKE instead; every other operation (`adhar up`, node groups,
`adhar cluster scale`, `adhar upgrade`, `adhar down`) works the same way:

```yaml
providers:
  gcp:
    type: gcp
    clusterMode: managed     # GKE instead of kubeadm on GCE
```

What it creates: the VPC network and subnet (same helpers as compute mode),
then a zonal GKE cluster in the provider's `zone` with one node pool per
`nodeGroups` entry (VPC-native; REGULAR release channel unless a version is
pinned). The kubeconfig authenticates through `gke-gcloud-auth-plugin`, so it
**must be on PATH** (`gcloud components install gke-gcloud-auth-plugin`) on the
machine running `adhar up` and wherever the kubeconfig is used. Teardown
deletes the cluster, the `gke-<cluster>-*` firewall rules GKE adds, then the
subnet and network.

What compute mode installs on the control plane after the first joins
(`gcp/cloud_integration.go`): the `cloud-provider-gcp` manifest, the
Persistent Disk CSI driver (remote kustomization; `gce-pd-csi-driver/cloud-sa`
from the service-account key, or application-default credentials), the
`adhar-block` StorageClass — installed but **not** the default — the CSI
startup-taint toleration, and `local-path-provisioner` with the **default**
node-local `adhar-local` StorageClass
([why node-local](PROVIDER_GUIDE.md#storage-node-local-by-default)).

### Highly available control plane (compute mode)

By default compute mode builds one control plane, and the cluster's API
endpoint is that machine's own public address. To get several control planes,
set `controlPlaneReplicas` in the environment's `clusterConfig`. Without it,
`globalSettings.enableHAMode: true` gives three. The count must be odd and at
most 7, because etcd needs a majority of its members to agree: 4 members
tolerate no more failures than 3, and 2 tolerate none. A count of 1 builds
exactly what it always did.

```yaml
environments:
  prod:
    clusterConfig:
      controlPlaneReplicas: 3
```

**What it builds.** Each control plane is a kubeadm member with stacked etcd
(`<cluster>-cp-0..N-1`). In front of them is a regional external passthrough
Network Load Balancer on TCP 6443. Its address is the cluster's
`controlPlaneEndpoint`: it is in the API server certificate, in every node's
kubeconfig and in the one the CLI saves. Losing one control plane therefore
changes nothing a client can see. It has five parts:

| Resource | Name | Notes |
| --- | --- | --- |
| Static external address | `<cluster>-api-ip` | Reserved first, before any instance. Labelled `adhar-cluster=<cluster>` |
| Forwarding rule | `<cluster>-api-fr` | TCP 6443 to the backend service. Labelled `adhar-cluster=<cluster>` |
| Regional backend service | `<cluster>-api-be` | `EXTERNAL`, TCP, balancing mode `CONNECTION` |
| Regional health check | `<cluster>-api-hc` | TCP 6443 |
| Unmanaged instance group | `<cluster>-api-cp` | The control-plane instances, in the provider's zone |

The backend service is used rather than a target pool because target pools
only take legacy HTTP health checks. The API server serves HTTPS only, so a
target pool could not tell a dead API server from a live one. The health check
is TCP rather than HTTPS `/readyz`, because an API server with anonymous
authentication turned off answers `/readyz` with 401.

**Join order.** GCP's guest agent routes the forwarding rule's address locally
on every backend, so a control plane's own traffic to the load balancer reaches
its own API server. The first control plane therefore goes behind the load
balancer before `kubeadm init`. Every other control plane joins through the
load balancer and is added to it only after it serves. Workers join through the
load balancer as well.

**Firewall.** No new rule is needed.

- `<cluster>-allow-k8s-api` admits 6443 from the admin ranges. A passthrough
  load balancer keeps the client's source address.
- `<cluster>-allow-health-checks` admits Google's health-check ranges.
- `<cluster>-allow-internal` admits etcd (2379-2380) and the kubelet (10250)
  between control planes on the node subnet.

A highly available cluster is refused when `admin_source_ranges` restricts the
API. Workers reach the load balancer from their own public addresses, so a
restricted API would build a control plane no worker can join.

**Before anything is created**, `adhar up` refuses if any of these is true:

- the control-plane count is even, or greater than 7;
- `admin_source_ranges` restricts the API;
- the load-balancer clients could not be built;
- the cluster name is too long to name the load balancer (at most 56
  characters).

The preflight also checks the load-balancer permissions (`compute.addresses.*`,
`forwardingRules`, `regionBackendServices`, `regionHealthChecks` and
`instanceGroups`; `roles/compute.admin` grants all of them). The quota check
counts every control plane's vCPUs and disks, plus one `STATIC_ADDRESSES` and
`IN_USE_ADDRESSES` for nodes + 2: the API address and the Gateway's.

**Re-running `adhar up` on an existing cluster:**

| Existing cluster | Configured count | What happens |
| --- | --- | --- |
| One control plane | 1 | Nothing changes. The cluster is not touched |
| One control plane | More than 1 | **Refused.** Its certificates and kubeconfigs name the machine's own address, so it cannot become highly available in place. Build a new cluster |
| Highly available | More than it has, e.g. 3 to 5 | Creates the missing control planes and joins each one through the load balancer. Existing members go first, so `kubeadm init` never runs on a new machine |
| Highly available | Same as it has | Finishes an interrupted create and adds any member missing from the load balancer. Safe to repeat |
| Highly available | Fewer than it has | Allowed only if etcd keeps its quorum. 5 to 3 is allowed. 3 to 1 is refused: it removes two members from a cluster that tolerates losing one |

When control planes are removed, the highest-numbered one goes first. Its etcd
member and node are removed through a surviving control plane. Only then is it
taken out of the load balancer and its instance deleted.

**Upgrade.** `adhar upgrade` runs `kubeadm upgrade apply` on the first control
plane, then `kubeadm upgrade node` on each other control plane, one at a time.
It refuses to start if any control plane has no reachable address, because a
member left on the old version cannot be upgraded across the next minor.

**Teardown.** `adhar down` deletes the load balancer after the instances and
before the network, in this order: forwarding rule, backend service, health
check, instance group, address. It finds each piece by name and by the
`adhar-cluster` label. It follows the backend service, health check and instance
group the found pieces reference. It deletes only resources marked as this
cluster's, by label or description. A cluster whose only remnant is its API
address is still discovered and removed.

Not yet verified on a live GCP project. It is built and unit-tested against
fakes.

## 4. Run it

Section 1 must be complete first. `examples/gcp-config.yaml` is a working starting
point for a kubeadm cluster with autoscaling.

```bash
# The key file, not `gcloud auth application-default login`: the edge DNS step
# needs a key it can mount. Activating it also makes the CLI act as the same
# identity the provisioner will use, so a permissions problem surfaces here
# rather than halfway through a create.
gcloud auth activate-service-account --key-file ~/.config/gcloud/$PROJECT-adhar.json
gcloud config set project $PROJECT

# Validates the config and prints the resolved cluster shape. Creates nothing.
./adhar up -f config.yaml --env prod --dry-run

./adhar up -f config.yaml --env prod
```

Without `--env`, `adhar up` takes **every** environment in the file: the
`isolation: namespace` ones (the default — dev, test and prod in the shipped
example) become namespaces on ONE cluster sized from the most demanding of them,
and each `isolation: cluster` environment gets a cluster of its own. Check the
file for leftover blocks before running it bare.

Then:

```bash
export KUBECONFIG=~/.adhar/clusters/adhar/kubeconfig   # cluster is `adhar` unless --name is passed
./adhar get status                     # platform conditions + per-package health
./adhar get apps                       # application sync/health
./adhar get secrets                    # service credentials
```

Teardown:

```bash
./adhar down -f config.yaml --env prod
```

Read the teardown output rather than assuming it was complete — see
[section 5](#5-what-to-watch-on-a-first-run) for the resources the controllers
inside the cluster created, and how the teardown treats them.

## 5. What to watch on a first run

- **Node disk, not disk attachments.** The default StorageClass is node-local
  (`adhar-local`), so most PersistentVolumes live on each node's boot disk
  (`disk_size_gb`) next to the containerd image cache. Only claims that name
  `adhar-block` take a persistent-disk attachment; `exceed max volume count`
  should not appear, and the autoscaler acts on it if it does.
- **Quotas: CPUs per region, `CPUS_ALL_REGIONS`, in-use IP addresses, SSD total
  GB.** These are the usual cause of a create that fails partway; the preflight
  checks the CPU and disk ones first.
- **Forwarding rules and disks bill continuously.** Two classes of resource are
  created by controllers *inside* the cluster and are therefore not in Adhar's
  own state file: the load balancer the cloud controller manager provisions for
  the Gateway Service, and one persistent disk per `adhar-block`
  PersistentVolume from the CSI driver. Confirm the teardown removed them rather
  than assuming:

  ```bash
  gcloud compute forwarding-rules list --project <PROJECT>
  gcloud compute disks list --project <PROJECT> --filter='-users:*'
  ```

- **Teardown removes the load balancer and, on request, the disks.** The cloud
  controller manager's forwarding rule, target pool and `k8s-*` firewall rules are
  deleted unconditionally: they hold no data, nothing records them, and the
  firewall rule pins the VPC so the network cannot be deleted while it exists.
  The cluster's own PD CSI disks carry its install id (`adhar-block` and
  `adhar-ci` label them `adhar-cluster-id=<id>`; on GKE the id is a cluster
  resource label GKE copies onto attached disks): once the instances are gone
  they are deleted under the teardown's confirmation (or `--yes`) and read
  back, and
  `--keep-volumes` keeps them. Unattached `pvc-*` disks with NO install id are
  offered — behind a confirmation typed at a terminal — only when no platform or
  GKE node is left in the region, or deleted unlisted with
  `--purge-orphaned-volumes`, which never takes a disk carrying an install id.
  The full rules are in the
  [Provider Guide](PROVIDER_GUIDE.md#block-volumes-on-adhar-down-attributed-at-creation-deleted-after-confirmation).

  ```bash
  adhar down -f config.yaml --env prod
  adhar down -f config.yaml --env prod --purge-orphaned-volumes
  ```

- **Teardown no longer depends on local state.** A missing
  `~/.adhar/state/gcp/clusters.json` used to abort `adhar down` entirely, which
  left live instances with no supported way to remove them. The provider now
  rediscovers the cluster from the project using its network tag and naming
  convention.
- **No Cloud NAT is created.** Every node gets an ephemeral external IP instead.
  That works, but it means nodes are internet-facing, so set
  `admin_source_ranges` unless you are deliberately leaving SSH and the API
  server open.

## 6. What the first live bring-up cost, and why

Every item here failed in a way that pointed somewhere other than its cause, which
is the only reason they are worth writing down. All are fixed; this is a map for
reading similar symptoms next time.

### Configuration that was silently ignored

The nested `providers.gcp.config:` block reached the provider for `project_id` and
`zone` only. Every other key fell back to a built-in default, so a cluster
configured for 100 GB `pd-balanced` disks on `10.20.0.0/16` quietly got 20 GB
`pd-standard` on `10.0.0.0/24`, and the VPC was named `default-vpc`. Root-level
keys now win and both are read.

`clusterConfig` keys matched camelCase literally, so the snake_case spellings used
in this document and in the shipped test fixtures were dropped and the worker count
fell back to its default. Keys are now matched ignoring case and separators.

### Firewall rules that matched nothing

The internal rule hardcoded `10.0.0.0/24` as its source range, so any other
`subnet_cidr` dropped node-to-node traffic and workers never finished joining.
Rules also targeted the whole network while instances carried a *per-instance* tag,
so no rule applied to any node. And there were no rules for 80/443 or Google's
health-check ranges (`130.211.0.0/22`, `35.191.0.0/16`), so a LoadBalancer's
backends could never turn healthy.

### The cloud-controller-manager needed five separate fixes

This is the one to read before debugging a pending LoadBalancer.

1. **The upstream manifest cannot be applied as published.** It ships
   `args: [] # args must be replaced by tooling`, so the binary started with no
   flags and exited printing its usage.
2. **Nodes had no service account**, so even with flags it had no identity for the
   GCP API. They now carry one with `cloud-platform` scope.
3. **`KUBERNETES_SERVICE_HOST` is hardcoded to `127.0.0.1`**, a GKE assumption. A
   kubeadm apiserver listens on 6443, not 443.
4. **Its serving certificate does not cover `127.0.0.1`** either, so pointing at
   the right port then failed TLS. The adhar-controlplane Service address (`10.96.0.1`) is
   in the certificate by default and is what the manifest is rewritten to.
5. **`--allocate-node-cidrs=false` is fatal.** The node-ipam controller refuses to
   start and takes the whole manager down with
   `the AllocateNodeCIDRs is not enabled`. Disable the controller instead:
   `--controllers=*,-node-ipam-controller`.

Then a sixth: with all of that fixed it still refused to build the load balancer's
firewall rule, because the GCE provider needs node tags from a `cloud.config` that
nothing wrote. The provider writes `/etc/kubernetes/cloud.config` before applying
the manifest, and grants the extra RBAC the manifest omits — without
`services/status` patch permission the controller allocates an address and cannot
write it back, so the Service stays `<pending>` forever.

### A certificate for the wrong hostname

The bootstrap caches a self-signed certificate on disk and returned it whatever
hostname the new cluster used, so a cloud platform served a certificate generated
for `adhar.localtest.me` months earlier. Browsers warn, but the damage is
server-side: Coder's OIDC discovery failed on
`certificate is valid for adhar.localtest.me, not keycloak.cloud.adhar.io`, and a
name mismatch cannot be worked around by trusting the CA. The cache is now checked
against the names being requested.

Separately, cert-manager's `cloudDNS` solver **requires** a `project` field. Without
it the API server rejects the ClusterIssuer outright, so the DNS-01 issuer never
applied and the wildcard certificate was never issued.

### Autoscaling that could scale down but never up

The adhar-controlplane controller inherited `serviceAccountKeyFile` — a path on the machine
that ran `adhar up` — and preferred it over the inline credential it had been given.
Every scale-up failed with `credentials file not found`, so a cluster could be
scaled down and never recover. Credential *paths* are now stripped from the
recorded provider config.

`scaleWorkers` also derived the cluster name by trimming `-master-1` from the first
master. Masters are numbered from zero, so `production-master-0` was treated as the
cluster name: the SSH key was looked up in a directory that did not exist, a fresh
key was generated that no node had seen, and a scale *down* was computed as a scale
*up*.

### The adhar-controlplane manager had no platform host

The manager reads the platform host from the AdharPlatform resource, but was
deployed without `--platform-name`, which defaults to `adhar`. On a platform named
anything else the lookup missed, and not-found is treated as "start with an empty
build configuration". Every host-derived manifest then rendered nonsense — the Argo
CD SSO proxy became `https://keycloak./realms/adhar` and crash-looped, *replacing*
the correct one the CLI had rendered. The install now passes the name, and the
reconciler falls back to the resource's own build customization.

### Two application-level traps worth knowing

**Nexus serves nothing until its EULA is accepted.** Community Edition answers
every `/repository/...` request with 403 and the text "You must accept the End User
License Agreement", while the admin REST API works normally — so repositories are
created, the instance looks healthy, and builds fail on artifacts that plainly
exist. The config job accepts it now. It also *upserts* `maven-central` rather than
creating it, because Nexus pre-creates that repository with a 24-hour negative
cache, and a create-only call left those defaults in place.

**A `WaitForFirstConsumer` PVC must not be in an earlier sync wave than the
workload that mounts it.** It cannot bind until a pod mounts it, and Argo CD will
not apply the next wave until the current one is healthy. The result is a permanent
deadlock reporting `waiting for healthy state of /PersistentVolumeClaim/<name>`.
Invisible on clusters whose StorageClass binds immediately, which is why it only
showed up here. Guarded by a test across every package.

## 7. Related

[Provider guide](PROVIDER_GUIDE.md) ·
[DigitalOcean provider](DIGITALOCEAN_PROVIDER.md) (the verified reference) ·
[Production guide](PRODUCTION.md) ·
[Troubleshooting](TROUBLESHOOTING.md)
