# Adhar Roadmap

This roadmap tracks the platform direction by delivery phase, with an explicit
status for every item.

**Legend:**  ✅ live · 🟡 partial ·
🔜 not started. "Built" means in the tree and unit-tested; "live" means it ran on a
real cluster. Evidence names the package, command, API or document that proves it.
Per-provider evidence lives in [Provider Guide §2](PROVIDER_GUIDE.md#2-verification-status-what-is-proven-where);
package enablement in `adhar stack list`.

## Current focus

- Live acceptance of what is built but unproven on a cluster: batch, Argo Workflows,
  Temporal beyond Kind, and the Civo and managed-Kubernetes rows still marked "built".
- Workflows: game days (G1+) and the Temporal console and schedules (T2+).
- Keep local startup predictable while preserving production parity.

## Phase 0 — Local Excellence

| Item | Status | Evidence |
| --- | --- | --- |
| One-command local platform | ✅&nbsp;live | `adhar up` on Kind; `make e2e` runs up → verify → down |
| Deterministic bootstrap order | ✅&nbsp;live | Gateway API CRDs → Cilium → Gateway → ArgoCD → Gitea → Crossplane, embedded manifests ([ADR-0006](adr/0006-embedded-bootstrap-manifests.md)) |
| Resumable, repeatable GitOps seeding | ✅&nbsp;live | Re-running `adhar up` resumes; the ApplicationSet is re-created when missing |
| Stack built into the binary (no clone needed) | ✅&nbsp;live | `platform/stack/embed.go`; `adhar stack export`, `--stack-dir` / `ADHAR_STACK_DIR` |
| Fast repeat bring-ups | ✅&nbsp;live | Local pull-through registry caches; host-side git bundle seeding |
| Local profile that can run the delivery chain | ✅&nbsp;live | Tekton, buildpacks, Harbor, Nexus, Kargo and Argo Rollouts on locally; `adhar up` on Kind in ~13 min with 10 CPU / 20 GB |
| Health surfaces | ✅&nbsp;live | `AdharPlatform` conditions; `adhar get status`, `adhar stack status` |

## Phase 1 — Single-Cluster Production

| Item | Status | Evidence |
| --- | --- | --- |
| DigitalOcean (kubeadm on droplets) | ✅&nbsp;live | Full production profile, HA mode, autoscaling both ways, `adhar upgrade`, Velero backup + restore, trusted TLS, clean teardown |
| GCP (kubeadm on GCE) | ✅&nbsp;live | Real LB, autoscaling, full profile, clean `adhar down` ([GCP_PROVIDER.md](GCP_PROVIDER.md)) |
| Azure (kubeadm on VMs) | ✅&nbsp;live | Full profile on kubeadm VMs, autoscaling (scale-up, orphaned-VM join); needs a 4+ vCPU control plane — a 2-vCPU one collapsed under the full profile ([AZURE_PROVIDER.md](AZURE_PROVIDER.md)) |
| AWS (kubeadm on EC2) | ✅&nbsp;live | Full profile on kubeadm EC2, AI gateway and agents live (2026-10-09) ([AWS_PROVIDER.md](AWS_PROVIDER.md)) |
| Civo | 🟡&nbsp;partial | Managed k3s lost its API server in the GitOps phase; fixes and the host-network edge not yet live-verified ([CIVO_PROVIDER.md](CIVO_PROVIDER.md)) |
| Managed Kubernetes (`clusterMode: managed`: EKS / AKS / GKE / DOKS / k3s) | 🟡&nbsp;partial | Built and unit-tested; DOKS live only through a `Cluster` XR. GKE live (2026-12-09): brought up, torn down with `adhar down` (cluster, firewall rules, subnet, VPC and all 71 claim disks deleted; nothing left in the project) and recreated from scratch in 59 min (`adhar up` exit 0, 83/84 apps Synced + Healthy, every URL on a trusted certificate, SSO through Keycloak). GKE's containerd ignores `certs.d`, so the harbor package's `harbor-gke-registry-mirror` DaemonSet mirrors the in-cluster Harbor to its public endpoint on every GKE node; platform-built images pull with no manual step. Known gap: `adhar down` leaves the platform's DNS records pointing at the released load-balancer address until the next `adhar up` takes them over. AKS / EKS / DOKS / k3s managed mode not yet live |
| Install onto an existing cluster (`clusterMode: provided`) | 🟡&nbsp;partial | Built and unit-tested (`platform/providers/provided.go`, `examples/provided-config.yaml`); no live run recorded |
| Bring your own hosts (`custom`) | 🟡&nbsp;partial | Render-verified ([CUSTOM_PROVIDER.md](CUSTOM_PROVIDER.md)) |
| Identity, SSO, edge TLS | ✅&nbsp;live | Keycloak SSO across apps; cert-manager + external-dns; per-app oauth2-proxy sessions |
| Node autoscaling | ✅&nbsp;live | `platform/controllers/autoscaler` drives each provider's `ScaleNodeGroup` (AWS, Azure, GCP, DigitalOcean, Civo, custom); ran live on DigitalOcean, GCP and Azure |
| Upgrades | ✅&nbsp;live | `adhar upgrade` (foundation converge + reviewed stack diff) |
| Backup and restore | ✅&nbsp;live | Velero package, `adhar backup` / `adhar restore`, CNPG barman backups to RustFS |
| Multi-master control plane (compute mode) | 🔜 | One control-plane node only; providers reject more ([PRODUCTION.md](PRODUCTION.md)) |

## Phase 2 — Multi-Cluster Platform

| Item | Status | Evidence |
| --- | --- | --- |
| Control-plane / data-plane separation | ✅&nbsp;live | [ADR-0023](adr/0023-control-dataplane-separation.md); `adhar upgrade split-planes` |
| DataPlane API — `vcluster` and `adopt` modes | ✅&nbsp;live | `platform/controllers/dataplane` runs in the management cluster, so it is the same on every provider; `adhar get dataplanes` |
| DataPlane API — `composite` mode | ✅&nbsp;live | GKE, 2026-12-09: a `DataPlane` (`mode: composite`, `provider: gcp`) composed a GKE cluster in another region, reached it with a Google token, created its own ServiceAccount there (`<dp>-access`), registered it with Argo CD, joined the Karmada fleet and placed the thin profile (4/4 Synced + Healthy; GKE keeps its own metrics-server). Deleting the DataPlane retired the apps, left the fleet and deleted the GKE cluster. Repeated end to end on the recreated platform (create → Ready in 20 min, delete → GKE cluster gone in 9 min). Not yet: an EKS plane, whose kubeconfig authenticates with the `aws` exec plugin the controller does not have |
| Workload clusters from a `Cluster` XR | ✅&nbsp;live | DOKS provisioned, auto-registered with ArgoCD, thin profile 5/5 Healthy |
| Cilium Cluster Mesh | ✅&nbsp;live | `adhar-mgmt` ↔ `adhar-test` on DigitalOcean |
| Multi-cluster control plane | ✅&nbsp;live | `core/karmada` on in production (replaced open-cluster-management). GKE, 2026-12-09: the composite plane joined in Push mode (`Ready`), a `ClusterPropagationPolicy` placed a Deployment on it and Karmada reported it back `applied` + `Healthy`; deleting the policy withdrew it; `adhar fleet list` and `adhar fleet drift` showed the plane and its version skew to the hub. Repeated on the recreated platform |
| Shared observability hub | ✅&nbsp;live | Data planes run collectors; the control plane hosts Mimir / Loki / Tempo |

## Phase 3 — Developer Experience & Ecosystem

| Item | Status | Evidence |
| --- | --- | --- |
| Developer portal | ✅&nbsp;live | `core/adhar-console` (catalog, Marketplace, cloud shell, batch and workflow views) |
| Golden-path templates | ✅&nbsp;live | `adhar/adhar-templates`, mirrored from github.com/adhar-io/adhar-templates: web services, SPAs, functions, batch, Temporal worker, agent service |
| Scaffolding from CLI and Console (same renderer) | ✅&nbsp;live | `adhar application templates` / `deploy --template` |
| Paved-road CI with signing | ✅&nbsp;live | `application/adhar-supply-chain` (`app-ci`: build → scans → sign → attest → verify → writeback) |
| Progressive delivery and promotion | ✅&nbsp;live | `kargo`, `argo-rollout`; `adhar release create` |
| Preview environments | ✅&nbsp;live | `application/adhar-preview-environments` on in production. GKE, 2026-12-09, on a freshly recreated platform and with no manual step: a `preview`-labelled PR was built, scanned and signed by `app-ci`; the ApplicationSet created `preview-demo-pr-<n>` with its quota and limits; the Application retried while the image was unsigned and synced once signing finished; the node pulled the image from Harbor; and `https://preview-demo-pr-<n>.<domain>` served the PR's build. Closing the PR deleted the Application, the namespace and the route within about a minute. The run found that a bounded sync retry (5, about 9.5 min) ran out before a slow build signed its image and left the preview empty for good; previews now retry without limit, capped at one attempt every 3 minutes |
| Scorecards | ✅&nbsp;live | `application/adhar-scorecards`, fed by k6 and Litmus |
| Cloud development environments | ✅&nbsp;live | `application/coder` on in production |
| Inner loop | ✅&nbsp;live | `adhar dev`, `adhar push` |
| Functions | ✅&nbsp;live | `Function` XR on Knative ([ADR-0027](adr/0027-functions-on-knative.md)); `adhar function` |

## Phase 4 — Data & Intelligence Platform

| Item | Status | Evidence |
| --- | --- | --- |
| Object store + lakehouse | ✅&nbsp;live | `data/rustfs` (S3 + Iceberg REST catalog), `data/trino` on in production ([ADR-0020](adr/0020-iceberg-data-lakehouse.md)) |
| Self-service data services | ✅&nbsp;live | XRs `Database`, `Cache`, `Bucket`, `Table`, `Topic`, `Queue`, `Search`, `Vector`, `GraphDatabase`, `NoSqlDatabase` |
| Data pipelines and BI | ✅&nbsp;live | `airbyte`, `dagster`, `metabase` on in production |
| ML tooling (MLflow, Kubeflow, JupyterHub, OpenMetadata) | 🟡&nbsp;partial | Wired, off in every profile (opt-in) |
| AI data plane and agents | ✅&nbsp;live | `ai/agentgateway`, `ai/adhar-ai`, `ai/k8sgpt`, `ai/pr-agent` on in production ([ADR-0025](adr/0025-ai-gateway-agentgateway.md)); live on AWS (2026-10-09) |
| Self-hosted models | ✅&nbsp;live | `ai/adhar-models` — `Model` XRs on llama.cpp (CPU) / vLLM (GPU); `adhar ai models add` serves any open Hugging Face model |
| Distributed / bare inference | 🟡&nbsp;partial | `ai/llm-d`, `ai/vllm` built, opt-in |
| GPU and microVM isolation | 🟡&nbsp;partial | `infrastructure/gpu-operator`, `infrastructure/kata-containers` built, off until a GPU / bare-metal pool exists |
| Batch | 🟡&nbsp;partial | `BatchJob` XR, `adhar batch`, Volcano on in production ([ADR-0028](adr/0028-batch-scheduler.md), [BATCH.md](BATCH.md)); live acceptance owed |
| Orchestration — Argo Workflows | 🟡&nbsp;partial | W0–W2 built, on in production; W3–W5 not started ([design 0026](design/0026-workflows-and-gamedays.md)) |
| Game days | 🟡&nbsp;partial | G0 half built (console); G1–G3 not started |
| Durable workflows — Temporal | 🟡&nbsp;partial | T0–T1 built and accepted on Kind, on in production (opt-in locally); T2 partial; T3, T5, T6 not started; T4 platform + template built, kit not ([ADR-0029](adr/0029-temporal-alongside-argo-workflows.md), [design 0029](design/0029-temporal-durable-workflows.md)) |
| Event bus | ✅&nbsp;live | CloudEvents on Kafka via the Strimzi bridge; `adhar events` |

## Phase 5 — Enterprise Readiness & Scale

| Item | Status | Evidence |
| --- | --- | --- |
| Tenancy hierarchy | ✅&nbsp;live | `Organisation` / `Team` / `Project` / `Environment` / `Application` / `Release` XRs ([ADR-0026](adr/0026-concept-hierarchy.md)) |
| Per-organisation credentials | ✅&nbsp;live | Gitea bot, Harbor robot, RustFS user, RabbitMQ vhost, Kafka user and Dapr state store per organisation |
| Tenant route isolation | ✅&nbsp;live | `adhar-tenant-route-hostnames` ValidatingPolicy (production) |
| Open sign-up with invitations | ✅&nbsp;live | [ONBOARDING.md](ONBOARDING.md) |
| Observability tenancy | ✅&nbsp;live | One tenant per organisation across Mimir / Loki / Tempo; verified at the reader on GKE (2026-12-09) with `hack/verify-observability-tenancy.sh`, 28/28 checks against a second organisation ([ADR-0031](adr/0031-observability-tenancy.md), [design 0030](design/0030-observability-tenancy.md)) |
| Secrets backend | ✅&nbsp;live | `security/openbao` in production (MPL-2.0 Vault fork) + External Secrets |
| Policy | ✅&nbsp;live | Kyverno 1.20 CEL policy types only; audit + enforce supply-chain packs on in production |
| Runtime security and scanning | ✅&nbsp;live | `falco`, `tetragon`, `trivy` on in production |
| Credential rotation | ✅&nbsp;live | `security/adhar-credential-rotation`; weekly rotation Operation |
| Cost controls | ✅&nbsp;live | `opencost`, `adhar-cost-governance`, `adhar cost` |
| Compliance reporting | 🟡&nbsp;partial | `adhar compliance`, `adhar-policy-packs` (CIS / SOC 2) built, off by default |

## Next

Derived from the open items recorded in the provider guide, the ADRs and the designs:

1. **Live acceptance** of batch (design 0025 §15), Argo Workflows W0–W2, and Temporal on a cloud cluster (ADR-0029 Verification: replay corpus, scale to zero).
2. **Providers**: an EKS / AKS / GKE run, the Civo managed-k3s fixes and host-network edge, and a `clusterMode: provided` run.
3. **Multi-master control plane** for compute-mode clusters (load balancer + stacked etcd).
4. **Game days** G1–G3 (`GameDay` XRD, step library, `adhar gameday`) and the G0 platform half.
5. **Temporal** T2 (console read routes and runs), T3 (designer), T4 kit, T5 schedules, T6.
6. **Argo Workflows** W3–W5 (GitOps publishing, schedules / triggers pages, events relay) and user docs (`docs/WORKFLOWS.md`).
7. **DataPlane `composite` mode on EKS**: bootstrap the plane identity with AWS credentials (the provider kubeconfig carries only an `aws` exec plugin).

## Cross-cutting commitments

- GitOps-first reconciliation and reviewable change history.
- Security baseline and policy enforcement with explicit exceptions only.
- Observable operations with actionable diagnostics and runbooks.
- Backward-compatible upgrade posture whenever practical.

## How to influence this roadmap

- Open or comment on [GitHub Issues](https://github.com/adhar-io/adhar/issues)
  for feature requests and bugs.
- Start design discussions in
  [GitHub Discussions](https://github.com/adhar-io/adhar/discussions).
- Propose long-lived architectural changes through
  [ADRs](./adr/README.md).
