# Adhar Roadmap

This roadmap tracks the platform direction by delivery phase, with an explicit
status for every item.

**Legend:**  ✅ live · 🟡 partial ·
🔜 not started. "Built" means in the tree and unit-tested; "live" means it ran on a
real cluster. Evidence names the package, command, API or document that proves it.
Per-provider evidence lives in [Provider Guide §2](PROVIDER_GUIDE.md#2-verification-status-what-is-proven-where);
package enablement in `adhar stack list`.

## Current focus

- Release the fixes from the 2026-12-10 acceptance runs (controller release, then a stack push).
- Close the remaining batch/workflow open items and run `clusterMode: provided` live.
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
| Civo (kubeadm on instances) | ✅&nbsp;live | Compute mode, full profile (2026-12-14, `mum1`, 1 + 3 × g3.2xlarge): 85/85 apps Healthy, every URL served from the nodes through the host-network Cilium Gateway with a Let's Encrypt certificate, edge DNS through external-dns. Civo **managed** k3s is refused by the preflight: its Civo-hosted control plane has a fixed memory ceiling, and a bare cluster loaded with only the platform's CRDs died at ~1.6 GB after ~60 of them and never recovered (2026-12-15), the cause of all 7 failed bring-ups. Civo exposes no prices, so `adhar cost` reads OpenCost ([CIVO_PROVIDER.md](CIVO_PROVIDER.md)) |
| Managed Kubernetes (`clusterMode: managed`: EKS / AKS / GKE / DOKS) | ✅&nbsp;live | Live on GKE (2026-12-09), AKS, DOKS and EKS (2026-12-10): `adhar up` (AKS 84/84 and EKS 90/90 apps Synced/Healthy), trusted TLS, Keycloak SSO and Harbor pulls; `adhar down` removes the cluster, disks and IPs. DOKS needs DigitalOcean's HA control plane (now the default). On EKS, `adhar down` left the VPC behind; the fix (wait for the load balancer's interfaces, read the VPC back before reporting success) is shared by both AWS modes and verified live on AWS kubeadm (2026-12-10). Civo k3s is tracked in the Civo row (not usable for the platform cluster). Gap: `adhar down` leaves DNS records until the next `adhar up` |
| Install onto an existing cluster (`clusterMode: provided`) | 🟡&nbsp;partial | Built and unit-tested (`platform/providers/provided.go`, `examples/provided-config.yaml`); no live run recorded |
| Bring your own hosts (`custom`) | ✅&nbsp;live | Five hand-made Ubuntu 22.04 hosts on a private network (2026-12-15, 1 + 4 × 8 vCPU / 32 GiB, kubeadm v1.37.4), production profile: platform ready in ~20 min, 84/85 apps Healthy, Let's Encrypt on every URL through `edgeAddresses`; the per-cluster SSH key lets the in-cluster autoscaler reach the hosts; Volcano batch canary and scaffold (A1.7, A2.9, A2.10) passed. Fixed on the way: the CLI no longer retires a node holding node-local volumes, `minWorkers` is restored as a floor, a lowered batch ceiling lands leaves-first, and a restarted OpenBao is unsealed by its reconcile CronJob ([CUSTOM_PROVIDER.md](CUSTOM_PROVIDER.md)) |
| Identity, SSO, edge TLS | ✅&nbsp;live | Keycloak SSO across apps; cert-manager + external-dns; per-app oauth2-proxy sessions |
| Node autoscaling | ✅&nbsp;live | `platform/controllers/autoscaler` drives each provider's `ScaleNodeGroup` (AWS, Azure, GCP, DigitalOcean, Civo, custom); ran live on DigitalOcean, GCP and Azure |
| Upgrades | ✅&nbsp;live | `adhar upgrade` (foundation converge + reviewed stack diff) |
| Backup and restore | ✅&nbsp;live | Velero package, `adhar backup` / `adhar restore`, CNPG barman backups to RustFS |
| Multi-master control plane (compute mode) | 🟡&nbsp;partial | Built 2026-12-15 (`platform/providers/kubeadm_ha.go`): `enableHAMode` asks for three control planes with stacked etcd behind an API load balancer Adhar creates and `adhar down` deletes, on AWS, Azure, GCP, DigitalOcean and Civo; `custom` takes `masterIPs` + `controlPlaneEndpoint`; `controlPlaneReplicas: "1"` keeps one. Unit-tested, not yet run end to end ([PRODUCTION.md](PRODUCTION.md)) |

## Phase 2 — Multi-Cluster Platform

| Item | Status | Evidence |
| --- | --- | --- |
| Control-plane / data-plane separation | ✅&nbsp;live | [ADR-0023](adr/0023-control-dataplane-separation.md); `adhar upgrade split-planes` |
| DataPlane API — `vcluster` and `adopt` modes | ✅&nbsp;live | `platform/controllers/dataplane` runs in the management cluster, so it is the same on every provider; `adhar get dataplanes` |
| DataPlane API — `composite` mode | ✅&nbsp;live | Live on GKE (2026-12-09), AKS and DOKS (2026-12-10): a composite `DataPlane` builds the cloud's cluster, registers it with Argo CD and Karmada and places the workload profile; deleting it removes all of that. On AKS the Crossplane identity must be able to create resource groups. EKS planes (2026-12-15): built and render-verified — the composition now composes a `ClusterAuth` (provider-aws-eks v2's `Cluster` publishes no connection details), an access entry for the creating identity and a two-AZ network, and the controller mints EKS tokens in-process for an `aws` exec kubeconfig; the token was checked live against an EKS 1.37 cluster in `ap-southeast-2` (accepted, and refused for another cluster's name). A full composite EKS plane awaits a controller release |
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
| Batch | ✅&nbsp;live | `BatchJob` XR, `adhar batch`, Volcano on in production ([ADR-0028](adr/0028-batch-scheduler.md), [BATCH.md](BATCH.md)); live on EKS and AWS kubeadm (2026-12-10) and on bring-your-own hosts (2026-12-15): A1.7, Volcano A2.1, A2.4/A2.7, A2.5, A2.9, A2.10 (the scheduler descriptor now ships in `adhar-batch-volcano`), §10.3, DEC-3, and the CLI half of AQ.8. Open: A2.6 scale-up, the Console half of AQ.8 |
| Orchestration — Argo Workflows | ✅&nbsp;live | W0–W5 live on EKS and AWS kubeadm (2026-12-10); fixes for HTTP steps, project repos, event relay and catalogue sync await a release. Open: team CLI access to argo-server, tenant memoization ([design 0026](design/0026-workflows-and-gamedays.md)) |
| Game days | ✅&nbsp;live | G0–G2 guardrails, lever, sweeper and refusals live on AWS kubeadm (2026-12-10); step runs await a signed platform image ([GAMEDAYS.md](GAMEDAYS.md)). G3's month-long program waived |
| Durable workflows — Temporal | ✅&nbsp;live | T1–T6 live on EKS and AWS kubeadm (2026-12-10); step Jobs await a signed platform image, people-token checks await Keycloak users. Nexus, payload codec, Airbyte on Temporal, wait-for-event declined ([ADR-0029](adr/0029-temporal-alongside-argo-workflows.md), [design 0029](design/0029-temporal-durable-workflows.md)) |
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

1. **Release** the acceptance fixes (gameday app kind, project repo Job, event relay lease, catalogue diff), then a signed platform image for game-day and Temporal step runs.
2. **Providers**: a `clusterMode: provided` run; a live scale-up and scale-down on Civo compute (the 2026-12-14 cluster sat at its quota ceiling); the `provider-civo` Cluster composition has not yet run live.
3. **Multi-master control plane** for compute-mode clusters (load balancer + stacked etcd).
4. **Batch / workflows open items**: A2.6 scale-up, A2.10, AQ.8; team CLI access to argo-server; tenant memoization (design 0026).
5. **DataPlane `composite` mode on EKS**: bootstrap the plane identity with AWS credentials (the provider kubeconfig carries only an `aws` exec plugin).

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
