# Getting Started with Adhar

By the end of this page you will have a complete Internal Developer Platform running on your laptop — GitOps, identity, CI, a container registry, observability and a developer portal — and you will have deployed a service onto it. It takes about 10 minutes, most of it waiting.

This is the fast path. [User Guide](USER_GUIDE.md) is the task reference for everything you do afterwards; [Customization Guide](CUSTOMIZATION.md) is how you change the defaults.

## Contents

1. [Before you start](#1-before-you-start)
2. [Install the CLI](#2-install-the-cli)
3. [Start the platform](#3-start-the-platform)
4. [Open the consoles](#4-open-the-consoles)
5. [Deploy your first service](#5-deploy-your-first-service)
6. [Turn on another capability](#6-turn-on-another-capability)
7. [Run it on a cloud](#7-run-it-on-a-cloud)
8. [Tear it down](#8-tear-it-down)
9. [If something goes wrong](#9-if-something-goes-wrong)
10. [Where to go next](#10-where-to-go-next)

## 1. Before you start

| Requirement | Version | Why |
| --- | --- | --- |
| **Docker** | v20.10+ | Runs the Kind node. Give it at least 12 CPUs and 24 GB of RAM |
| **kubectl** | v1.24+ | Not required to bootstrap — Adhar drives the cluster — but you will want it |
| **RAM** | 24 GB minimum, allocated to the container engine | The curated local profile runs 20 of the catalogue's 115 entries (`adhar stack list` shows which) |
| **Disk** | 200 GB free | Container images, the local registry cache and volumes |
| **CPU** | 12 cores minimum, allocated to the container engine | |

Adhar provisions Kubernetes **v1.37.0** by default. Override it with `adhar up --kube-version v1.36.0` — the flag applies to every provider, not just Kind.

## 2. Install the CLI

```bash
# Linux / macOS
curl -fsSL https://raw.githubusercontent.com/adhar-io/adhar/main/scripts/install.sh | bash

# or Homebrew
brew install adhar-io/tap/adhar
# equivalently: brew tap adhar-io/tap && brew install adhar
# only if you have HOMEBREW_REQUIRE_TAP_TRUST set, trust the tap once first:
#   brew trust --tap adhar-io/tap

# or download an archive from https://github.com/adhar-io/adhar/releases

adhar version
```

## 3. Start the platform

```bash
adhar up
```

Progress streams to your terminal. When the success banner appears the platform is converged.

What just happened, in order:

1. A Kind node was created with the default CNI and kube-proxy disabled, host ports `8443`/`8080` mapped to the Gateway, and a local pull-through image cache started so the next `adhar up` pulls its images from disk.
2. The foundation was installed from manifests **embedded in the binary** (no network fetch): Gateway API CRDs → Cilium → the Cilium Gateway → ArgoCD → Gitea → Crossplane.
3. Two Git repositories were created in the adhar-controlplane Gitea under the `adhar` org and seeded from the platform stack built into the binary: **`packages`** (every package's rendered manifests) and **`environments`** (per-environment package sets). A third, **`adhar-templates`** (the golden-path templates), is a pull mirror of [github.com/adhar-io/adhar-templates](https://github.com/adhar-io/adhar-templates).
4. An ArgoCD ApplicationSet wiring the whole catalogue (**105 packages, 115 entries**) was applied. Locally only the curated local profile is enabled — the delivery chain (Tekton, buildpacks, Harbor, Nexus, Kargo), identity, data basics and monitoring; a single node cannot run the full catalogue. ArgoCD synced them from Gitea.

Variants worth knowing:

| Command | Effect |
| --- | --- |
| `adhar up --port 9443` | Different HTTPS host port (HTTP auto-derives as port − 363, here `9080`) |
| `adhar up --recreate` | **Destructive.** Delete the existing Kind node and rebuild |
| `adhar up --dry-run` | Preview without creating anything |
| `adhar up --kube-version v1.36.0` | Pin the Kubernetes version |
| `adhar up --dev-password` | Set the ArgoCD and Gitea admin passwords to `developer` |
| `adhar up` (again) | Safe. Resumes an interrupted bootstrap from the gate that was pending |

## 4. Open the consoles

Every service is a subdomain of `adhar.localtest.me`, which resolves to `127.0.0.1` — no `/etc/hosts` editing. `adhar up` signs the platform certificate with a local CA and trusts it for your user the first time (macOS asks you to confirm once), so browsers open every URL without a warning. See [Kind provider](KIND_PROVIDER.md).

| Service | URL | What it is |
| --- | --- | --- |
| Adhar Console | `https://console.adhar.localtest.me:8443` | The developer portal — catalog, golden paths, cloud shell |
| ArgoCD | `https://argocd.adhar.localtest.me:8443` | Every deployed package, as an Application |
| Gitea | `https://gitea.adhar.localtest.me:8443` | The platform's source of truth |
| Keycloak | `https://keycloak.adhar.localtest.me:8443` | Identity for every other service |
| Grafana | `https://grafana.adhar.localtest.me:8443` | Metrics and dashboards |
| Harbor | `https://harbor.adhar.localtest.me:8443` | Container registry |
| Nexus | `https://nexus.adhar.localtest.me:8443` | Language artifact repository |
| Tekton | `https://tekton.adhar.localtest.me:8443` | CI pipeline runs |
| Kargo | `https://kargo.adhar.localtest.me:8443` | Promotions between environments |
| RustFS | `https://rustfs.adhar.localtest.me:8443` | Object storage |

The full list for your platform is whatever ships an `HTTPRoute`: `kubectl get httproute -A`.

Credentials:

```bash
adhar get secrets                 # every service credential the CLI knows about
adhar get secrets -p argocd       # just ArgoCD (user: admin)
adhar get secrets -p keycloak     # admin + first user
```

`-p` accepts `argocd`, `gitea`, `keycloak`, `adhar-console`, `openbao`, `vault`, `postgres`, `redis`, `harbor`, `rustfs`. Gitea's day-0 default is `gitea_admin` / `r8sA8CPHD9!bt6d` — rotate it before anyone else can reach the platform.

Check health at any time:

```bash
adhar get status      # AdharPlatform conditions + per-package health
adhar get apps        # ArgoCD application sync/health states
```

`adhar get apps` lists your platform and your own workloads. Kubernetes' and
Kind's own namespaces are left out, because they hold nothing you deployed:
`kube-system`, `kube-public`, `kube-node-lease` and `local-path-storage`. Add
`--include-system` to see them, or ask for one directly with `-n kube-system`.

## 5. Deploy your first service

The quickest real deployment uses a golden-path template from the Gitea `adhar-templates` repo:

```bash
adhar application templates                         # what this platform offers
adhar application deploy hello --template go-web-service --wait
adhar application status hello
```

That rendered the template's skeleton into a new Gitea repository `hello`, built it through the supply chain and deployed it through Argo CD into the `dev` environment. `adhar application templates <id>` shows one template's parameters (pass them with `--param key=value`).

Already have a repo? Point ArgoCD straight at it:

```bash
adhar application deploy my-app \
  --repo https://github.com/org/repo \
  --path manifests/ \
  --dest-namespace my-team \
  --project default \
  --wait
```

(`--project default` because the default Argo CD project `adhar` admits only the `adhar`, `dev`, `test` and `prod` namespaces.)

Or build from source through the platform's signed supply chain (buildpacks → Harbor → Trivy → Cosign → deploy):

```bash
adhar push my-app --git-url https://github.com/org/repo --wait
```

The richer paths — the Console's golden paths (Spring Boot, Go, Node.js, Python and Quarkus services, SPAs, functions, batch jobs, Temporal workers) and per-pull-request preview environments — are in [User Guide §4](USER_GUIDE.md#4-deploy-an-application) and [§5](USER_GUIDE.md#5-preview-a-pull-request).

## 6. Turn on another capability

Most wired entries are off locally (`adhar stack list` shows which). Turning one on is a platform change, and platform changes are edits to the Adhar stack followed by `adhar upgrade`. The stack is built into the `adhar` binary and read-only, so export an editable copy first:

```bash
adhar stack export ./my-stack                 # once: an editable copy of the built-in stack
export ADHAR_STACK_DIR=$PWD/my-stack          # (or pass --stack-dir to each command)
adhar stack enable libredb-studio             # flips the package in the ApplicationSet AND the
                                              # environment config, checking the invariants
adhar upgrade --diff-only                     # see exactly what would change
adhar upgrade                                 # converge, re-push the stack, sync
```

The Console's Marketplace does the same toggle as one commit to the packages repo.

ArgoCD picks the new Application up and deploys it; when it reports `Healthy` it is live at `https://<name>.adhar.localtest.me:8443` if it ships an HTTPRoute.

> A single Kind node cannot run the whole catalogue. Check `kubectl top nodes` before enabling anything heavy, and read the mutual-exclusion notes in `platform/stack/packages/CONFLICTS.md` — a few packages (`vault`/`openbao`, `vllm-cpu`/`vllm-gpu`) must not both be on — `adhar stack conflicts` lists them.

Full details, including changing a package's values and adding your own: [Customization Guide](CUSTOMIZATION.md).

## 7. Run it on a cloud

The same binary and the same package stack target AWS, Azure, GCP, DigitalOcean and Civo — by default as a self-managed cluster on the cloud's own VMs (`clusterMode: compute`), or on the cloud's managed Kubernetes (EKS, AKS, GKE, DOKS, Civo k3s) with `clusterMode: managed` — or any conformant cluster you already run (`clusterMode: provided`). Declare a config file and pass it with `-f`:

```bash
adhar config create            # writes an annotated ./config.yaml (or start from examples/<provider>-config.yaml)
adhar up -f config.yaml --env prod
adhar get status
```

Cloud runs use the production profile (84 of the 115 entries enabled, AI and workflows included; `adhar stack list` for the live count), install the controller manager adhar-controlplane for continuous reconciliation, render the foundation in HA mode, and put the Gateway behind a real LoadBalancer with cert-manager-issued TLS.

Credentials, regions, node pools and per-cloud caveats: [Provider Guide](PROVIDER_GUIDE.md). Before real workloads: [Production Guide](PRODUCTION.md).

## 8. Tear it down

```bash
adhar down              # remove the local Kind node and Adhar state
                        # (a cloud environment needs its config:
                        #  adhar down -f config.yaml --env dev)
adhar up --recreate     # or: destroy and rebuild in one step
```

The platform is fully reconstructable from the binary plus your config, so rebuilding is a routine move, not a last resort.

## 9. If something goes wrong

| Symptom | First thing to try |
| --- | --- |
| `adhar up` fails immediately | `docker ps` — is Docker running? Port taken? `adhar up --port 9443` |
| Bootstrap stopped part-way (Ctrl-C, sleep, timeout) | Just run `adhar up` again — it resumes from the pending gate |
| A URL does not load | `adhar get apps` — the app must be `Healthy` and ship an HTTPRoute |
| Browser TLS warning | The cluster predates local CA signing, or the trust confirmation was declined: `adhar up --recreate`. Production uses cert-manager |
| Pods `Pending`, node under pressure | Disable packages you enabled, or give Docker more RAM |
| Everything wedged | `adhar up --recreate` |

Deeper failure signatures — Gateway never `Programmed`, empty ArgoCD, wave-stuck syncs — are in [Troubleshooting](TROUBLESHOOTING.md). Community: [Issues](https://github.com/adhar-io/adhar/issues) · [Slack](https://join.slack.com/t/adhar-io/shared_invite/zt-4e93jrspf-HpEo6FRHwi1LA05TEJUCVg)

## 10. Where to go next

| You want to… | Read |
| --- | --- |
| Use the running platform day to day | [User Guide](USER_GUIDE.md) |
| Change what the platform ships | [Customization Guide](CUSTOMIZATION.md) |
| Understand how it works | [Architecture](ARCHITECTURE.md) |
| Go to a cloud | [Provider Guide](PROVIDER_GUIDE.md) |
| Run it for real | [Production Guide](PRODUCTION.md) |
