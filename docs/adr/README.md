# Architecture Decision Records

Decisions with lasting consequences for the Adhar platform are recorded here in the lightweight [ADR format](https://adr.github.io): context, decision, consequences. ADRs are immutable once **Accepted** — a change of direction gets a new ADR that supersedes the old one.

| # | Title | Status |
|---|-------|--------|
| [0001](0001-management-cluster-first.md) | Management-cluster-first with two-phase bootstrap | Accepted |
| [0002](0002-cilium-cni-and-gateway.md) | Cilium as CNI, kube-proxy replacement, and Gateway API implementation | Accepted |
| [0003](0003-in-cluster-gitea.md) | Self-hosted adhar-controlplane Gitea as the platform source of truth | Accepted |
| [0004](0004-applicationset-package-model.md) | Single ApplicationSet with enabled-gated package list | Accepted |
| [0005](0005-crossplane-v2-namespaced.md) | Crossplane v2 namespaced XRs for self-service infrastructure | Accepted |
| [0006](0006-embedded-bootstrap-manifests.md) | Embedded, pre-rendered manifests for bootstrap | Accepted |
| [0007](0007-dual-provisioning-paths.md) | Dual provisioning paths: imperative provider interface + declarative Crossplane | Accepted |
| [0008](0008-keycloak-platform-identity.md) | Keycloak as the platform identity provider (OIDC everywhere) | Accepted |
| [0009](0009-secrets-eso-vault.md) | Secrets: ESO as sync plane, Vault as source of truth, never Git | Accepted |
| [0010](0010-observability-lgtm-otel.md) | Observability: OTel collection, Grafana LGTM storage, hub-and-spoke | Accepted |
| [0011](0011-shared-platform-namespace.md) | Single shared namespace (`adhar-system`) for platform packages | Accepted |
| [0012](0012-single-node-resilience-tuning.md) | Resilience tuning for single-node local clusters | Accepted |
| [0013](0013-sso-bootstrap-config-job.md) | SSO bootstrap via idempotent adhar-controlplane config job | Accepted |
| [0014](0014-package-lifecycle-operations.md) | Package lifecycle operations: toggling, verification, clean removal | Accepted |
| [0015](0015-idp-critical-pillars.md) | Critical pillars of the IDP — the tests every addition must pass | Accepted |
| [0016](0016-vcluster-local-first-development.md) | vCluster as the virtual-cluster primitive for local-first development and tenancy | Accepted |
| [0017](0017-preview-environments.md) | Ephemeral preview environments per pull request | Accepted |
| [0019](0019-secure-supply-chain-chainguard.md) | Secure software supply chain: Chainguard images, Sigstore signing, policy admission | Accepted |
| [0020](0020-iceberg-data-lakehouse.md) | Data lakehouse on Apache Iceberg over platform object storage | Accepted |
| [0021](0021-day2-operations-first-class.md) | Day-2 operations as a first-class product surface | Accepted |
| [0022](0022-custom-clusters-no-managed-k8s.md) | Custom clusters on raw cloud infrastructure — no managed Kubernetes | Accepted |
| [0023](0023-control-dataplane-separation.md) | Control-plane / data-plane separation with a first-class DataPlane API | Accepted |
| [0024](0024-agentic-ai-platform.md) | Agentic AI platform — MCP-native tools and a GitOps-safe agent runtime | Accepted |
| [0025](0025-ai-gateway-agentgateway.md) | agentgateway as the platform’s AI data plane (LLM routing, federated MCP, guardrails) | Accepted |
| [0026](0026-concept-hierarchy.md) | Organisation → Team → Project → Application → Environment → Release as one declarative control plane (XRDs, one label vocabulary, Kargo-backed releases) | Accepted |
| [0027](0027-functions-on-knative.md) | Functions standardize on Knative Serving/Eventing; OpenFunction removed from the platform stack | Accepted |
| [0028](0028-batch-scheduler.md) | Volcano is the batch scheduler; Armada is not adopted ([design 0025](../design/0025-batch-platform.md)) | Accepted (2026-11-19) |
| [0029](0029-temporal-alongside-argo-workflows.md) | Temporal runs durable workflows alongside Argo Workflows ([design 0029](../design/0029-temporal-durable-workflows.md)) | Accepted (2026-12-07) |
| [0030](0030-argo-workflows-orchestration-engine.md) | Argo Workflows is the platform's orchestration engine; game days are plans compiled to WorkflowTemplates ([design 0026](../design/0026-workflows-and-gamedays.md)) | Accepted (engine) · Proposed (game days) |
| [0031](0031-observability-tenancy.md) | One observability tenant per organisation in Mimir, Loki and Tempo; staff read across tenants by federation ([design 0030](../design/0030-observability-tenancy.md); amends ADR-0010) | Accepted (2026-12-09) · live-verified on GKE, 2026-12-09 |

## Proposing an ADR

1. Copy the format of an existing ADR into `docs/adr/NNNN-short-title.md` (next free number), status **Proposed**
2. Open a PR; discussion happens on the PR
3. On merge with maintainer approval, set status to **Accepted** and add it to the table above

ADR number 0018 is retired and not reused. The next free number is **0032**.
