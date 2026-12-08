<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/branding/adhar-logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="docs/images/branding/adhar-logo.svg">
  <img alt="Adhar — Open Cloud-Native Foundation" src="docs/images/branding/adhar-logo.svg" width="300">
</picture>


<h1>Open Foundation for Cloud-Native Platform Engineering</h1>

[![Adhar Version](https://img.shields.io/badge/version-0.1.82-blue?logo=data:image/svg+xml;base64,PHN2ZyB3aWR0aD0iMjQiIGhlaWdodD0iMjQiIHZpZXdCb3g9IjAgMCAyNCAyNCIgZmlsbD0ibm9uZSIgeG1sbnM9Imh0dHA6Ly93d3cudzMub3JnLzIwMDAvc3ZnIj48cGF0aCBkPSJNMTIgMkw0IDhWMTVDNCAxOC4zMSA2LjY5IDIxIDEwIDIxQzEzLjMxIDIxIDE2IDE4LjMxIDE2IDE1VjhMMTIgMloiIGZpbGw9IndoaXRlIi8+PC9zdmc+)](https://github.com/adhar-io/adhar/releases)
[![Kubernetes](https://img.shields.io/badge/kubernetes-1.37-blue?logo=kubernetes)](https://kubernetes.io)
[![Crossplane](https://img.shields.io/badge/crossplane-2.5-blue?logo=data:image/svg+xml;base64,PHN2ZyB3aWR0aD0iMjQiIGhlaWdodD0iMjQiIHZpZXdCb3g9IjAgMCAyNCAyNCIgZmlsbD0ibm9uZSIgeG1sbnM9Imh0dHA6Ly93d3cudzMub3JnLzIwMDAvc3ZnIj48cGF0aCBkPSJNMTIgMkwzIDdWMTdMMTIgMjJMMjEgMTdWN0wxMiAyWiIgZmlsbD0id2hpdGUiLz48L3N2Zz4=)](https://www.crossplane.io)
[![Go Version](https://img.shields.io/badge/go-1.26%2B-blue?logo=go)](https://golang.org)
[![License](https://img.shields.io/badge/license-Apache%202.0-green?logo=apache)](LICENSE)
[![Slack](https://img.shields.io/badge/slack-join_community-4A154B?logo=slack)](https://join.slack.com/t/adhar-io/shared_invite/zt-4e93jrspf-HpEo6FRHwi1LA05TEJUCVg)

<h3>Adhar • Built with ❤️ for developers!</h3>

</div>

---

## 🎯 What is Adhar?

**Sanskrit: अधार (Adhāra) – Foundation**

**Adhar is an Open Internal Developer Platform that eliminates the trade-off between developer freedom and organizational governance.**

Traditional platforms force organizations to choose: either give developers freedom (leading to inconsistent architectures and security gaps) or enforce governance (creating bottlenecks and slowing teams down). Adhar takes a fundamentally different approach—**standardization as enablement, not constraint.**

Adhar delivers battle-tested architectural patterns with 100+ production-grade packages—from Cilium and ArgoCD to Keycloak, OpenBao, Crossplane, Prometheus and beyond—all pre-configured, security-hardened, and ready to use. A single `adhar up` command provisions complete platforms across **AWS, Azure, GCP, DigitalOcean, Civo, or local Kind clusters in minutes**. No infrastructure tickets, no security reviews, no integration projects. Developers get instant self-service access to everything they need, while organizations get consistent, secure, compliant infrastructure enforced automatically through code.

**The result:** Teams spend 100% of their time on business value, zero time on undifferentiated infrastructure work. 100% open source (Apache 2.0) with no vendor lock-in. This is the foundation modern engineering teams deserve.

> **Status (v0.1.82, December 2026):** pre-1.0 and in active development. APIs and configuration may still change between releases.
>
> | Provider | Status |
> | --- | --- |
> | Local Kind | ✅ live: the local profile (20 packages, delivery chain included) comes up in about 13 minutes on a 10-CPU / 20 GB VM |
> | DigitalOcean | ✅ live: full production profile, HA, autoscaling, upgrade, backup and restore |
> | GCP, Azure, AWS (compute mode) | ✅ live |
> | Civo | 🟡 partial |
> | Your own hosts, existing cluster (`provided`), managed Kubernetes | ⚙️ built and unit-tested; no recorded live run |
>
> Details: [Provider Guide §2](docs/PROVIDER_GUIDE.md#2-verification-status-what-is-proven-where) and the [Roadmap](docs/ROADMAP.md).

---

## Platform Capabilities

| Capability | Description |
|------------|-------------|
| **📐 Standardized Architecture** | Organizational and application patterns that enforce best practices automatically |
| **🚀 Self-Service with Guardrails** | Instant provisioning within security/compliance boundaries - no approval workflows |
| **🎯 Golden Paths** | Templates for services, frontends, data pipelines and ML, built by a signed CI path (Tekton + Buildpacks + Cosign) and promoted with Kargo |
| **🏗️ True Multi-Cloud** | Consistent experience across AWS, Azure, GCP, DigitalOcean, Civo, your own hosts, or an existing cluster (`clusterMode: provided`) |
| **🔄 GitOps Native** | Declarative infrastructure and application management via Git and ArgoCD |
| **🛡️ Security Built-In** | Keycloak SSO everywhere, OpenBao + External Secrets, Kyverno (CEL) policies, signed images, runtime detection |
| **📊 Complete Observability** | Prometheus, Grafana, Loki, Tempo, Mimir and Hubble, with every composed resource wired into dashboards |
| **🔁 Workflows & Automation** | Argo Workflows for DAGs, schedules and approvals (`adhar workflow`); durable workflows on Temporal with human tasks, signals and compensation (`DurableWorkflow`); Argo Events triggers; chaos and load tests with Litmus and k6 |
| **🧠 AI Model Hosting** | The platform serves its own models — a default chat model, a fast model and an embedding model — with llama.cpp on CPU or vLLM on GPU, declared as `Model` resources; `adhar ai models add` serves any open Hugging Face model; llm-d for distributed inference |
| **🤖 AI Agents & Gateway** | agentgateway routes every model call by name (self-hosted or Anthropic/OpenAI), federates MCP tools and enforces SSO, guardrails and budgets; the Adhar AI runtime, K8sGPT and PR-Agent build on it (`adhar ai ask / agent / diagnose`) |
| **🗄️ Data Platform** | An Iceberg lakehouse on RustFS with Trino, plus Airbyte, Dagster, Prefect, Metabase, Kafka, OpenSearch, MongoDB and Neo4j |
| **🧩 Self-Service APIs** | 44 Crossplane APIs: `Organisation`, `Team`, `Project`, `Application`, `Database`, `Cache`, `Bucket`, `Topic`, `BatchJob`, `Model`, `DurableWorker`, `AgentWorkload` and more |
| **📦 105 Packages Integrated** | Each with a marketplace contract; switch one on from the Console's Marketplace, or with `adhar stack enable` + `adhar upgrade` |

---

## 🚀 Quick Start

### Prerequisites

The local provider runs Kubernetes in containers, so it needs a **container
engine**. Any one of these works — Adhar detects which is present and uses it
for everything: creating the cluster, running the local image cache and tearing it down.

| Requirement | Version | Purpose |
|-------------|---------|---------|
| **A container engine** — one of:<br>[Docker](https://docs.docker.com/get-docker/) · [Podman](https://podman.io/docs/installation) · [nerdctl](https://github.com/containerd/nerdctl) · [Finch](https://runfinch.com/) | Docker v20.10+<br>Podman v4+ | Hosts the local Kubernetes nodes |
| **kubectl** | v1.24+ | Kubernetes CLI |
| **RAM** | 8GB min, 16GB+ recommended | Platform resources |
| **Storage** | 20GB+ free | Images and data |
| **CPU** | 4+ cores | Processing power |

Adhar follows Kind's own rule for picking an engine: `KIND_EXPERIMENTAL_PROVIDER`
if set, otherwise the first one installed and responding, in the order above.

```bash
adhar version                                  # shows the engine actually in use
export KIND_EXPERIMENTAL_PROVIDER=podman       # force a specific engine
```

> Cloud targets need no container engine at all — they provision real machines. See the [provider pages](docs/README.md#providers).


### Install the CLI

**1. Homebrew (macOS and Linux)** — from the `adhar-io/homebrew-tap` tap:

```bash
brew install adhar-io/tap/adhar
```

Then verify, upgrade, or remove it:

```bash
adhar version                  # also reports the container engine in use
brew upgrade adhar
brew uninstall adhar           # and: brew untap adhar-io/tap
```

**2. Install script** — the same released archives, without Homebrew:

```bash
curl -fsSL https://raw.githubusercontent.com/adhar-io/adhar/main/scripts/install.sh | bash
```

**3. From source** — needs Go 1.26+, and gives you exactly the working tree:

```bash
git clone https://github.com/adhar-io/adhar.git
cd adhar
make build                     # builds ./adhar with version metadata
```

> Homebrew and the install script put `adhar` on your `PATH`; a source build
> leaves it in the repo root, so the commands below become `./adhar up`.

### Local Development (Under 10 Minutes)

```bash
#1. Install the CLI (see above — e.g. brew install adhar-io/tap/adhar)

#2. Create local cluster with core platform services
adhar up

#3. Access the platform, Adhar Console (each UI has its own subdomain)
open https://console.adhar.localtest.me:8443

#4. Retrieve application secrets
adhar get secrets

#5. Check platform usage
adhar help

#6. Destroy Adhar platform
adhar down
```

### Cloud Environment

The example below uses DigitalOcean, the provider with the most live runs. The steps
are identical for the others — only the credentials and the `providers:` block
change. Pick your target from the [provider pages](docs/README.md#providers).

**1. Delegate a DNS zone to your cloud's DNS.** Every platform URL is
`<app>.<your-domain>`, and ACME solves DNS-01 challenges there.

**2. Export a token** with read/write on compute, networking, load balancers,
block storage, SSH keys and DNS.

```bash
export DIGITALOCEAN_ACCESS_TOKEN="dop_v1_…"
```

**3. Build the CLI and copy the example configuration.**

```bash
git clone https://github.com/adhar-io/adhar.git && cd adhar
make build
cp examples/digitalocean-config.yaml config.yaml
```

Edit three fields: `globalSettings.defaultHost` (your zone),
`globalSettings.email` (ACME address) and `providers.digitalocean.region`.

**4. Check the plan, then provision.**

```bash
./adhar up -f config.yaml --env dev --dry-run   # resolves config, creates nothing
./adhar up -f config.yaml --env dev             # ~13 min to a usable platform
```

`--env` matters: without it, **every** environment in the file is provisioned.

**5. Verify and get in.**

```bash
export KUBECONFIG=~/.adhar/clusters/adhar/kubeconfig   # cluster is `adhar` unless --name is passed
kubectl get nodes
./adhar get status
./adhar get secrets -p argocd
```

The catalogue keeps converging for another 30–45 minutes after the CLI returns,
and the autoscaler adds workers while it does.

**6. Remove everything.**

```bash
./adhar down -f config.yaml --env dev --purge-orphaned-volumes
```

> `adhar down` without `--file` only tears down a local Kind cluster. A cloud
> environment needs its configuration file, or nothing is deleted.

Full reference, including day-2 operations and the limits that actually bite:
[DigitalOcean provider](docs/DIGITALOCEAN_PROVIDER.md).

---

## 📦 Integrated Packages (105)

Every package lives in [`platform/stack/packages/`](platform/stack/packages/) with an
`adhar-package.yaml` contract. A profile decides which ones run: **●** = on in the
local (Kind) development profile, **◆** = on in the production profile, no mark =
available but opt-in. Run `adhar stack list` for the live state of your platform and
the Console's Marketplace (or `adhar stack enable <package>` on an exported stack, then
`adhar upgrade`) to switch one on.

<details>
<summary><b>Foundation (installed by <code>adhar up</code> before GitOps takes over)</b></summary>

- **Cilium** — eBPF CNI, kube-proxy replacement and Hubble
- **Cilium Gateway API** — the platform edge (Gateway `adhar-gateway`)
- **Argo CD** — GitOps engine; one ApplicationSet deploys every enabled package
- **Gitea** — self-hosted Git holding the platform's `packages` and `environments` repos
- **Crossplane v2** — the control plane behind the 44 self-service APIs

</details>

<details>
<summary><b>Core (7)</b></summary>

- **Adhar Console** ●◆ — the platform's web console: catalog, scaffolding, delivery, policy and cloud shell
- **Adhar Batch** ●◆ — `BatchJob`s for Spring Batch: priority classes, policies, alerts ([guide](docs/BATCH.md))
- **Karmada** ◆ — multi-cluster control plane for the fleet
- **vCluster** ◆ — virtual clusters as lightweight data planes
- **Velero** ◆ — backup and restore of platform state
- **Volcano** ◆ — batch scheduler: queues, fair share, gang scheduling
- **Kamaji** — hosted tenant control planes

</details>

<details>
<summary><b>Security (16)</b></summary>

- **Keycloak** ●◆ — identity provider; OIDC single sign-on for every app
- **External Secrets** ●◆ — syncs secrets from OpenBao and cloud secret managers
- **Kyverno** ●◆ — policy engine (CEL policy types)
- **cert-manager** ●◆ — certificate lifecycle, ACME DNS-01
- **OpenBao** ◆ — the production secrets backend (Vault-compatible)
- **Adhar Kyverno Policies** ◆ — always-on pod-security and tenancy baseline
- **Adhar Supply-Chain Policies** ◆ — signature verification, no `:latest`, registry allow-list
- **Adhar Policy Reporter** ◆ — policy and vulnerability reports in one UI
- **Adhar Tenant Quotas** ◆ — per-team ceilings above namespace quotas
- **Adhar Credential Rotation** ◆ — rotates the day-0 bootstrap credentials
- **Falco** ◆ — runtime threat detection
- **Tetragon** ◆ — eBPF process audit and enforcement
- **Trivy** ◆ — continuous vulnerability and misconfiguration scanning
- **Adhar Policy Packs** — opt-in CIS and SOC 2 profiles
- **Cosign** (policy-controller) · **Vault** — alternatives, off by default

</details>

<details>
<summary><b>Application delivery</b></summary>

- **Tekton** ●◆ — CI pipelines, triggers and dashboard
- **Buildpack** (kpack) ●◆ — source to OCI image without Dockerfiles
- **Adhar Supply Chain** ●◆ — the signed build path: build, scan, SBOM, sign, write back
- **Harbor** ●◆ — OCI registry with scanning
- **Nexus** ●◆ — Maven, npm and PyPI repository
- **Adhar Libraries** ●◆ — release pipelines for the shared libraries
- **Kargo** ●◆ — promotion across dev, test and prod
- **Argo Rollouts** ●◆ — canary and blue-green delivery
- **Knative** ◆ — serverless functions (Serving + Eventing)
- **Dapr** ◆ · **KEDA** ◆ — application runtime and event-driven autoscaling
- **External DNS** ◆ — publishes Gateway hostnames to your DNS
- **Preview Environments** ◆ — ephemeral environments per pull request
- **Scorecards** ◆ — production-readiness grades per service
- **Coder** ◆ — cloud development environments
- **Plane** ◆ · **Penpot** ◆ · **PostHog** ◆ · **Strapi** ◆ · **Tolgee** ◆ — project tracking, design, product analytics, CMS, localisation
- **Baserow** · **ToolJet** — opt-in

</details>

<details>
<summary><b>Workflows & automation</b></summary>

- **Argo Workflows** ◆ — the orchestration engine: DAGs of containers, Kubernetes resources, HTTP calls and approvals; runs, schedules and archive through `adhar workflow`
- **Temporal** ◆ — durable workflows: human tasks, signals, timers and sagas, driven by `DurableWorkflow` / `DurableRun` objects
- **Argo Events** ◆ — event sources and sensors that start workflows
- **Litmus** ◆ · **k6** ◆ — chaos experiments and load tests
- **n8n** — integration automation, opt-in

</details>

<details>
<summary><b>Data (25)</b></summary>

- **CloudNativePG** ●◆ — PostgreSQL clusters with scheduled backups
- **RustFS** ●◆ — the platform S3 store and Iceberg REST catalog
- **Valkey** ◆ — Redis-compatible caches; **Valkey Admin** ◆ — its UI
- **Kafka** (Strimzi) ◆ · **Kafka UI** ◆ · **RabbitMQ** ◆ — messaging
- **OpenSearch** ◆ · **MongoDB** ◆ · **Neo4j** ◆ — search, documents, graph
- **LibreDB Studio** ◆ — browser SQL IDE over every platform database
- **Airbyte** ◆ · **Dagster** ◆ · **Prefect** ◆ · **Metabase** ◆ — ELT, orchestration, BI
- **Trino** ◆ — SQL over the Iceberg lakehouse
- **MLflow** · **Kubeflow** · **JupyterHub** · **OpenMetadata** · **Spark Operator** — ML and data catalogue, opt-in
- **MariaDB Operator** · **MySQL Operator** · **Redis** · **MinIO** — alternatives, opt-in

</details>

<details>
<summary><b>Observability (18)</b></summary>

- **kube-prometheus** ●◆ — Prometheus, Alertmanager, Grafana
- **metrics-server** ●◆ — `kubectl top` and autoscaling metrics
- **Loki** ◆ · **Tempo** ◆ · **Mimir** ◆ · **Alloy** ◆ — logs, traces, long-term metrics, collection
- **Hubble** ◆ · **Headlamp** ◆ — network flows and a Kubernetes UI
- **OpenCost** ◆ · **Adhar Cost Governance** ◆ — cost attribution and budgets
- **OnCall** ◆ · **Faro** ◆ · **Langfuse** ◆ — on-call, browser RUM, LLM tracing
- **Beyla** · **Pyroscope** · **Pixie** · **Fluent Bit** · **VictoriaMetrics** — opt-in

</details>

<details>
<summary><b>AI & model hosting (7)</b></summary>

- **Adhar Models** ◆ — the platform's own models (default chat, fast, embedding) on a dedicated models node pool, served by llama.cpp (CPU) or vLLM (GPU) as `Model` resources
- **agentgateway** ◆ — the AI data plane: routes by model name to self-hosted or external models, federated MCP, guardrails, budgets
- **Adhar AI** ◆ — the agent runtime behind the Console's assistant and `adhar ai`
- **K8sGPT** ◆ — explains unhealthy cluster objects
- **PR-Agent** ◆ — automated review on every Gitea pull request
- **vLLM** · **llm-d** — dedicated and distributed GPU inference, opt-in
- **GPU Operator** · **Kata Containers** (Infrastructure) — GPU nodes and sandboxed model runtimes, opt-in

</details>

<details>
<summary><b>Infrastructure (4)</b></summary>

- **Crossplane** ◆ — GitOps copy of the bootstrap install
- **GPU Operator** · **Kata Containers** · **Terraform** (tf-controller) — opt-in

</details>

---

## 📚 Documentation

| Resource | Description |
|----------|-------------|
| [Documentation Home](docs/README.md) | Complete documentation index and navigation |
| [Getting Started Guide](docs/GETTING_STARTED.md) | Quick start and installation walkthrough |
| [User Guide](docs/USER_GUIDE.md) | Platform capabilities, configuration, and CLI reference |
| [Architecture Overview](docs/ARCHITECTURE.md) | System design, components, and technical details |
| [Provider Guide](docs/PROVIDER_GUIDE.md) | Choosing a target and what is proven where |
| [DigitalOcean](docs/DIGITALOCEAN_PROVIDER.md) · [Kind](docs/KIND_PROVIDER.md) · [AWS](docs/AWS_PROVIDER.md) · [Azure](docs/AZURE_PROVIDER.md) · [GCP](docs/GCP_PROVIDER.md) · [Civo](docs/CIVO_PROVIDER.md) · [Own hosts](docs/CUSTOM_PROVIDER.md) | One page per provider: credentials, full config, exact commands, limits |
| [Production Guide](docs/PRODUCTION.md) | HA, hardening, backup/DR, upgrades, and day-2 operations |
| [Customization Guide](docs/CUSTOMIZATION.md) | Every supported extension point, from package toggles to new providers |
| [Roadmap](docs/ROADMAP.md) | Phased path to the full multi-cluster platform vision |
| [Troubleshooting](docs/TROUBLESHOOTING.md) | Failure signatures, confirmation commands and fixes, phase by phase |
| [Batch](docs/BATCH.md) · [Onboarding](docs/ONBOARDING.md) | `BatchJob`s end to end · open sign-up, invitations and organisations |
| [ADRs](docs/adr/README.md) · [Design docs](docs/design/README.md) | Why each architectural decision was made, and how it is built |
| [Release Guide](docs/RELEASE_GUIDE.md) | Release process, versioning, and GoReleaser automation |
| [Contributing Guide](CONTRIBUTING.md) | How to contribute to the Adhar project |

---

## 🤝 Community & Support

| Channel | Purpose | Link |
|---------|---------|------|
| 💬 **Slack** | Real-time chat & support | [Join Workspace](https://join.slack.com/t/adhar-io/shared_invite/zt-4e93jrspf-HpEo6FRHwi1LA05TEJUCVg) |
| 🐛 **GitHub Issues** | Bug reports & feature requests | [Open Issue](https://github.com/adhar-io/adhar/issues) |
| 📖 **Documentation** | Comprehensive guides | [docs/README.md](docs/README.md) |
| 💡 **Discussions** | Ideas, questions & feedback | [GitHub Discussions](https://github.com/adhar-io/adhar/discussions) |
| 📦 **Examples** | Sample configs & apps | [examples/](examples/) |

---

## 🤝 Contributing

We welcome contributions from the community! Here's how to get started:

### Development Setup

```bash
# Clone repository
git clone https://github.com/adhar-io/adhar.git
cd adhar

# Install dependencies
go mod download

# Build from source
make build

# Run tests
make test

# Run linter
make lint

# Test Adhar platform
./adhar up
```

### Contributing Guidelines

- **Code Contributions:** See our [Contributing Guide](CONTRIBUTING.md) for detailed instructions
- **Bug Reports:** Open an issue with detailed reproduction steps
- **Feature Requests:** Discuss new ideas in [GitHub Discussions](https://github.com/adhar-io/adhar/discussions)
- **Documentation:** Help improve our docs - PRs welcome!

---

## 🙏 Acknowledgments

Adhar is built on the shoulders of giants. We're grateful to the open-source community and the maintainers of these incredible projects:

<div align="center">

<table>
<tr>
<td align="center" width="20%">
<a href="https://kubernetes.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/kubernetes/icon/color/kubernetes-icon-color.svg" width="80px" alt="Kubernetes"/>
<br/><b>Kubernetes</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://cilium.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/cilium/icon/color/cilium_icon-color.svg" width="80px" alt="Cilium"/>
<br/><b>Cilium</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://argoproj.github.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/argo/icon/color/argo-icon-color.svg" width="80px" alt="ArgoCD"/>
<br/><b>ArgoCD</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://crossplane.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/crossplane/icon/color/crossplane-icon-color.svg" width="80px" alt="Crossplane"/>
<br/><b>Crossplane</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://prometheus.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/prometheus/icon/color/prometheus-icon-color.svg" width="80px" alt="Prometheus"/>
<br/><b>Prometheus</b>
</a>
</td>
</tr>
<tr>
<td align="center" width="20%">
<a href="https://grafana.com">
<img src="https://www.vectorlogo.zone/logos/grafana/grafana-icon.svg" width="80px" alt="Grafana"/>
<br/><b>Grafana</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://www.keycloak.org">
<img src="https://www.keycloak.org/resources/images/icon.svg" width="80px" alt="Keycloak"/>
<br/><b>Keycloak</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://strimzi.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/strimzi/icon/color/strimzi-icon-color.svg" width="80px" alt="Strimzi"/>
<br/><b>Strimzi</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://goharbor.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/harbor/icon/color/harbor-icon-color.svg" width="80px" alt="Harbor"/>
<br/><b>Harbor</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://gitea.io">
<img src="https://raw.githubusercontent.com/go-gitea/gitea/refs/heads/main/assets/logo.svg" width="80px" alt="Gitea"/>
<br/><b>Gitea</b>
</a>
</td>
</tr>
<tr>
<td align="center" width="20%">
<a href="https://cert-manager.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/cert-manager/icon/color/cert-manager-icon-color.svg" width="80px" alt="cert-manager"/>
<br/><b>cert-manager</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://falco.org">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/falco/icon/color/falco-icon-color.svg" width="80px" alt="Falco"/>
<br/><b>Falco</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://kyverno.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/master/projects/kyverno/icon/color/kyverno-icon-color.svg" width="80px" alt="Kyverno"/>
<br/><b>Kyverno</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://kargo.io">
<img src="https://raw.githubusercontent.com/akuity/kargo/main/docs/static/img/kargo.png" width="80px" alt="Kargo"/>
<br/><b>Kargo</b>
</a>
</td>
<td align="center" width="20%">
<a href="https://cloudnative-pg.io">
<img src="https://raw.githubusercontent.com/cncf/artwork/refs/heads/main/projects/cloudnativepg/icon/color/cloudnativepg-icon-color.svg" width="80px" alt="CloudNativePG"/>
<br/><b>CloudNativePG</b>
</a>
</td>
</tr>
</table>

<p><i>...and many more incredible open-source projects that make cloud-native possible.</i></p>

</div>

---

<div align="center">

**Adhar • Built with ❤️ for developers!**

[🎯 Get Started](docs/GETTING_STARTED.md) • [📖 Documentation](docs/README.md) • [🗺️ Roadmap](docs/ROADMAP.md) • [🤝 Contribute](CONTRIBUTING.md) • [💬 Slack](https://join.slack.com/t/adhar-io/shared_invite/zt-4e93jrspf-HpEo6FRHwi1LA05TEJUCVg) • [🐛 Issues](https://github.com/adhar-io/adhar/issues)

© 2026 Anvita Systems Pvt Ltd • Licensed under [Apache License 2.0](LICENSE)

</div>
