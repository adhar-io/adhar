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
  Temporal beyond Kind, and the Civo row still marked "built".
- Workflows: game days (G1+); Temporal T2–T6 built, awaiting a release and live acceptance.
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
| AWS (kubeadm on EC2) | ✅&nbsp;live | Full profile on kubeadm EC2, AI gateway and agents live (2026-10-09). Re-verified 2026-12-10 in `ap-southeast-2`: 85/85 apps Synced/Healthy, short node names, autoscaling up to `maxWorkers`, Volcano batch canary, Temporal restore drill, and an `adhar down` that leaves no VPC, instance, volume, IP or load balancer ([AWS_PROVIDER.md](AWS_PROVIDER.md)) |
| Civo | 🟡&nbsp;partial | Managed k3s lost its API server in the GitOps phase; fixes and the host-network edge not yet live-verified ([CIVO_PROVIDER.md](CIVO_PROVIDER.md)) |
| Managed Kubernetes (`clusterMode: managed`: EKS / AKS / GKE / DOKS) | ✅&nbsp;live | Live on GKE (2026-12-09), AKS, DOKS and EKS (2026-12-10): `adhar up` (AKS 84/84 and EKS 90/90 apps Synced/Healthy), trusted TLS, Keycloak SSO and Harbor pulls; `adhar down` removes the cluster, disks and IPs. DOKS needs DigitalOcean's HA control plane (now the default). On EKS, `adhar down` left the VPC behind; the fix (wait for the load balancer's interfaces, read the VPC back before reporting success) is shared by both AWS modes and verified live on AWS kubeadm (2026-12-10). Civo k3s is tracked in the Civo row. Gap: `adhar down` leaves DNS records until the next `adhar up` |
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
| DataPlane API — `composite` mode | ✅&nbsp;live | Live on GKE (2026-12-09), AKS and DOKS (2026-12-10): a composite `DataPlane` builds the cloud's cluster, registers it with Argo CD and Karmada and places the workload profile; deleting it removes all of that. On AKS the Crossplane identity must be able to create resource groups. Not yet: EKS planes (the `aws` exec kubeconfig) |
| Workload clusters from a `Cluster` XR | ✅&nbsp;live | DOKS provisioned, auto-registered with ArgoCD, thin profile 5/5 Healthy |
| Cilium Cluster Mesh | ✅&nbsp;live | `adhar-mgmt` ↔ `adhar-test` on DigitalOcean |
| Multi-cluster control plane | ✅&nbsp;live | `core/karmada`, on in production. Live on GKE (2026-12-09), AKS and DOKS (2026-12-10, composite + vcluster planes): a plane joins the fleet, Karmada places and withdraws workloads on it, and `adhar fleet list` / `drift` report it |
| Shared observability hub | ✅&nbsp;live | Data planes run collectors; the control plane hosts Mimir / Loki / Tempo |

## Phase 3 — Developer Experience & Ecosystem

| Item | Status | Evidence |
| --- | --- | --- |
| Developer portal | ✅&nbsp;live | `core/adhar-console` (catalog, Marketplace, cloud shell, batch and workflow views) |
| Golden-path templates | ✅&nbsp;live | `adhar/adhar-templates`, mirrored from github.com/adhar-io/adhar-templates: web services, SPAs, functions, batch, Temporal worker, agent service |
| Scaffolding from CLI and Console (same renderer) | ✅&nbsp;live | `adhar application templates` / `deploy --template` |
| Paved-road CI with signing | ✅&nbsp;live | `application/adhar-supply-chain` (`app-ci`: build → scans → sign → attest → verify → writeback) |
| Progressive delivery and promotion | ✅&nbsp;live | `kargo`, `argo-rollout`; `adhar release create` |
| Preview environments | ✅&nbsp;live | `application/adhar-preview-environments`, on in production. Live on GKE (2026-12-09), AKS and DOKS (2026-12-10): a `preview`-labelled PR is built, signed and served at `<repo>-pr-<n>.<domain>` with no manual step; closing the PR removes it within a minute |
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
| Batch | 🟡&nbsp;partial | `BatchJob` XR, `adhar batch`, Volcano on in production ([ADR-0028](adr/0028-batch-scheduler.md), [BATCH.md](BATCH.md)). Live on EKS (2026-12-10): A1.4, A1.6, A1.8 (no scale-up), A1.10 (CI → Kargo dev/test/prod), A4.26, Volcano A2.1–A2.3, A2.5, A2.9. Live on AWS kubeadm (2026-12-10): Volcano A2.1–A2.5, A2.7 (prod reclaims, the run stops gracefully and completes), A2.9, DEC-3, TPL-2.1/KIT-2.1, stop/resume. Open: A1.5 (template fix awaits its push), A2.6 (cluster was at maxWorkers), A2.10, AQ.8 ([design 0025](design/0025-batch-platform.md)) |
| Orchestration — Argo Workflows | 🟡&nbsp;partial | W0 live on EKS (2026-12-10; browser SSO check open); W1–W5 built, live checks after the controller and console release; W3's two-week Enforce soak waived ([design 0026](design/0026-workflows-and-gamedays.md)) |
| Game days | 🟡&nbsp;partial | G0–G3 built (platform and console, [GAMEDAYS.md](GAMEDAYS.md)); live after the release; G3's month-long unattended program waived |
| Durable workflows — Temporal | 🟡&nbsp;partial | T1 live on EKS (2026-12-10) except criteria 1–2 (two Keycloak users), 4 (fixed, needs the platform image) and 8. T2–T6 built (Nexus, payload codec, Airbyte on Temporal and the wait-for-event node declined); T6-12 restore drill run on AWS kubeadm for the database, the interpreter half awaits a release ([ADR-0029](adr/0029-temporal-alongside-argo-workflows.md), [design 0029](design/0029-temporal-durable-workflows.md)) |
| Event bus | ✅&nbsp;live | CloudEvents on Kafka via the Strimzi bridge; `adhar events` |

## Phase 5 — Enterprise Readiness & Scale

| Item | Status | Evidence |
| --- | --- | --- |
| Tenancy hierarchy | ✅&nbsp;live | `Organisation` / `Team` / `Project` / `Environment` / `Application` / `Release` XRs ([ADR-0026](adr/0026-concept-hierarchy.md)) |
| Per-organisation credentials | ✅&nbsp;live | Gitea bot, Harbor robot, RustFS user, RabbitMQ vhost, Kafka user and Dapr state store per organisation |
| Tenant route isolation | ✅&nbsp;live | `adhar-tenant-route-hostnames` ValidatingPolicy (production) |
| Open sign-up with invitations | ✅&nbsp;live | [ONBOARDING.md](ONBOARDING.md) |
| Observability tenancy | ✅&nbsp;live | One tenant per organisation across Mimir / Loki / Tempo; verified at the reader on GKE (2026-12-09), AKS and DOKS (2026-12-10) with `hack/verify-observability-tenancy.sh`, 28/28 checks against a second organisation ([ADR-0031](adr/0031-observability-tenancy.md), [design 0030](design/0030-observability-tenancy.md)) |
| Secrets backend | ✅&nbsp;live | `security/openbao` in production (MPL-2.0 Vault fork) + External Secrets |
| Policy | ✅&nbsp;live | Kyverno 1.20 CEL policy types only; audit + enforce supply-chain packs on in production |
| Runtime security and scanning | ✅&nbsp;live | `falco`, `tetragon`, `trivy` on in production |
| Credential rotation | ✅&nbsp;live | `security/adhar-credential-rotation`; weekly rotation Operation |
| Cost controls | ✅&nbsp;live | `opencost`, `adhar-cost-governance`, `adhar cost` |
| Compliance reporting | 🟡&nbsp;partial | `adhar compliance`, `adhar-policy-packs` (CIS / SOC 2) built, off by default |

## Next

Derived from the open items recorded in the provider guide, the ADRs and the designs:

1. **Live acceptance** of batch (design 0025 §15), Argo Workflows W0–W2, and Temporal on a cloud cluster (ADR-0029 Verification: replay corpus, scale to zero).
2. **Providers**: the Civo managed-k3s fixes and host-network edge, and a `clusterMode: provided` run.
3. **Multi-master control plane** for compute-mode clusters (load balancer + stacked etcd).
4. **Game days** G1–G3 (`GameDay` XRD, step library, `adhar gameday`) and the G0 platform half.
5. **Temporal**: release the built T2–T6, then live acceptance (the T6-12 interpreter half, replay corpus, scale to zero).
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
