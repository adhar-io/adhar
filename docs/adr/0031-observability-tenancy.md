# ADR-0031: One observability tenant per organisation in Mimir, Loki and Tempo; the organisation comes from the namespace, and only staff read across tenants

- **Status**: Accepted (2026-12-09) for the design as built in the tree on 2026-12-02 and proven at the reader in throw-away Kind clusters ([design 0030 §9](../design/0030-observability-tenancy.md#9-verified-at-the-reader-2026-12-02)). **Live-verified on GKE on 2026-12-09**: `hack/verify-observability-tenancy.sh --org acme` passed 28/28 (see [Verification](#verification)).
- **Date**: 2026-12-02 (written 2026-12-09)
- **Owners**: Platform Engineering
- **Design**: [docs/design/0030-observability-tenancy.md](../design/0030-observability-tenancy.md), §1 (D1–D13). File references are in the design's §3.
- **Amends**: [ADR-0010](0010-observability-lgtm-otel.md). Its stack (OpenTelemetry collection, Grafana LGTM storage, hub-and-spoke) stands. Its implicit single-tenant model, in which every reader read every organisation, is replaced.
- **Related**: [ADR-0008](0008-keycloak-platform-identity.md) (Keycloak groups), [ADR-0011](0011-shared-platform-namespace.md) (every platform service in `adhar-system`), [ADR-0023](0023-control-dataplane-separation.md) (spokes ship to the hub), [ADR-0026](0026-concept-hierarchy.md) (Organisation → Team → …)

## Context

ADR-0010 built the observability stack with ONE tenant (design 0030 §0):

- **Every reader read everyone.** Mimir's gateway stamped every header-less request `anonymous`, Loki ran `auth_enabled: false` (tenant `fake`), and Tempo ran `multitenancy_enabled: false` (`single-tenant`). Grafana, the console and any pod that could reach a Service read every organisation's series, logs and traces.
- **Alerts could be steered into another organisation.** The console files an alert under the organisation that owns the alert's `namespace` label. The in-cluster Prometheus evaluated every `PrometheusRule` in every namespace, so a tenant's rule could set `namespace: <another org's namespace>` and query any organisation's series. Alloy loaded every rule labelled `adhar.io/rules-target: mimir` into one Mimir tenant, with the same two gaps.
- **Nothing stood in front of the backends.** Alertmanager, Prometheus, Mimir, Loki and Tempo accepted connections from any pod, and tenant namespaces carry ingress policies only. A tenant pod could post an alert or pick its own `X-Scope-OrgID`.

ADR-0026 made the organisation the platform's tenant, and every other shared service already gives an organisation its own credentials (Gitea bot, Harbor robot, RustFS user, RabbitMQ vhost, Kafka user, Dapr state store). Observability was the last shared store without a tenant boundary.

## Decision

1. **The tenant is the organisation, in every backend** (D1). The tenant id is the organisation's slug, a DNS label, which is a valid Mimir, Loki and Tempo tenant id and never contains the federation separator `|`. The platform organisation is `adhar`. It owns `adhar-system` and every namespace that carries no organisation label.
2. **The organisation is read from the NAMESPACE, never from the payload** (D2). `adhar.io/org` (the console's provisioner) wins over `adhar.io/organisation` (the control plane), in the console's own order, so the pipeline and the console agree about every namespace. Only the platform writes namespace labels. Anything a workload can write is stripped or overwritten before routing: pod labels, scraped metric labels, OTLP resource, data-point and log-record attributes, `loki.*` hints, and the `X-Scope-OrgID` header.
3. **Each signal is split where it enters the platform** (D3–D5, §10):
   - **Metrics.** Alloy stamps `adhar_organisation` on every scrape target from the namespace label, the default `adhar` included, so a metric's own copy becomes `exported_adhar_organisation`. Every push through `mimir-gateway /api/v1/push` goes to `mimir-tenant-router` (cortex-tenant, pinned by digest), which ignores the inbound header, removes the label and pushes each group under its own tenant.
   - **OTLP.** The OpenTelemetry Engine deletes any sender-supplied organisation and every `loki.*` hint (`transform/untrusted`), then sets `adhar.organisation` from the sending pod's namespace, found by the CONNECTION only (`k8s_attributes`). Unattributed OTLP lands in `adhar`.
   - **Logs.** Alloy's `loki.process "tenant"` makes `adhar` the default tenant, takes the stream's `adhar_organisation` when present, and drops the label. Loki runs `auth_enabled: true`; a request without a tenant gets `401 no org id`, and every client in the stack names its tenant.
   - **Traces.** Tempo runs `multitenancy_enabled: true`. A push carries one tenant, so mixed senders go through `tempo-tenant-router`, which keeps one pipeline per organisation and pushes each organisation's spans under its tenant. A span of an organisation the router does not list yet is dropped, never filed under the platform.
4. **Legacy data stays where it is, readable by staff only** (D6). Mimir `anonymous`, Loki `fake` and Tempo `single-tenant` mix every organisation's history, so nothing is copied out of them. Staff read them by federation. Loki's and Tempo's age out with retention; dropping Mimir's `anonymous` blocks is an operator decision.
5. **Only platform staff read across tenants, by federation** (D7). Mimir's queriers federate; its ruler does not, so a rule's `monitoring.grafana.com/source_tenants` is refused. Loki enables multi-tenant queries. The staff header (`adhar|<legacy>|<orgs…>`) is computed by the console per request and written for Grafana by the `observability-tenants` reconciler.
6. **The in-cluster Prometheus is staff-only to read, and enforced for writes** (D8). `enforcedNamespaceLabel: namespace`, with only `adhar-system` excluded: a tenant's rule selects and labels only its own namespace, and a tenant's monitor cannot relabel into another. Non-staff reach Prometheus only through the console, which adds namespace matchers.
7. **Mimir rules are loaded per organisation, into that organisation's tenant** (D9). A single-replica `observability-tenants` Deployment lists the organisations every 30 s and drives an Alloy rules loader with, per organisation, loaders whose `external_labels` (`adhar_ruler_tenant`, `organisation`) override what the rule set, and a copy of the platform's `adhar.io/rules-tenants: every` rules evaluated against the organisation's own series. Namespaces with no organisation are loaded into `adhar`. The DaemonSet no longer loads rules.
8. **Alerts route by who evaluated them** (D10). The console routes by `adhar_ruler_tenant`, else `namespace`, else `organisation`. Prometheus drops `adhar_ruler_tenant` from every alert it sends, so only the Mimir loader can set it.
9. **A network boundary makes the header mean something** (D11). CiliumNetworkPolicies admit ingress to Prometheus, Alertmanager, every Mimir component, both tenant routers, Loki and Tempo only from `adhar-system` endpoints, the `kube-apiserver` entity and the `host` entity. The public push routes admit only `platform-admin`, `platform-engineer` and `platform-telemetry-writer` (the data-plane service accounts).
10. **Grafana: the main org is staff-only; each organisation gets an org of its own** (D12, §10). Grafana OSS has no datasource permissions, so `role_attribute_strict: true` keeps everyone without a platform role out of the main org, whose datasources read every tenant. The reconciler creates one Grafana org per organisation (the platform's included), provisions in it `mimir`, `loki` and `tempo` datasources that read only that tenant, and writes the org mapping: `org-<org>` → Viewer, `org-<org>-admin` → Editor (not Admin, which could edit the datasource and with it the tenant it sends).
11. **The console reads as the caller's organisation** (D13). A non-staff request carries `X-Scope-OrgID: <their org>`, and a caller with no organisation is refused. Namespace matchers remain the TEAM boundary inside an organisation. Tempo stays staff-only in the console, because TraceQL and trace-by-id cannot be held to a team's namespaces.

## Alternatives considered

| Alternative | Why not |
|---|---|
| Keep one tenant and inject namespace matchers at every reader | Every reader would have to be trusted to inject the matcher. Grafana OSS cannot scope a datasource to a user, and a ruler evaluating in one tenant still reads every organisation's series and labels its alerts as it likes. |
| One tenant per team or per namespace | Teams are the isolation unit INSIDE an organisation (ADR-0026) and the console already holds that line with namespace matchers. Per-team tenants would multiply rule loaders, Grafana orgs, per-tenant limits and the staff federation header, for a boundary the organisation does not need from the backends. |
| Take the tenant from the payload (a pod label, a resource attribute, the sender's header) | A workload writes all of those. The §9 run forged each of them and each was ignored only because the namespace decides. |
| A backend instance per organisation | N copies of Mimir, Loki and Tempo for a platform whose control plane is already its binding constraint. The backends are built for multi-tenancy. |
| Copy history into per-organisation tenants | The legacy tenants cannot be attributed reliably after the fact (a namespace's labels may have changed). Staff keep reading them by federation until they age out. |
| Alloy's `foreach` or per-organisation `remote_write` instead of a router | `foreach` is experimental, and per-organisation writers would need the organisation list on every agent. A router that reads one label needs no list. Tempo uses the loader's per-organisation pipelines because Tempo has no routing equivalent of cortex-tenant. |
| Grafana orgs owned by the control plane (provider-grafana in the Organisation composition) | Adds a provider and a ClusterProviderConfig holding Grafana's admin credential, and the org mapping still needs one aggregated value. The reconciler derives everything from namespace labels. Kept as an option (design §11, item 3). |
| Rely on Kubernetes NetworkPolicy for the boundary | Only Cilium can name the `kube-apiserver` and `host` entities the backends must still admit. |

## Consequences

### Positive

- An organisation reads, alerts on and is alerted about its own telemetry only, and that holds at the reader, not by convention in each client.
- Nothing a workload writes can pick a tenant or steer an alert into another organisation's inbox.
- A new organisation needs nothing: its data routes by label at once, its rules loader and Grafana org appear within about 30 s.
- Platform staff keep one cross-tenant view, legacy history included, through the same Grafana and console they used before.

### Trade-offs and risks

- **Per-tenant limits are each backend's defaults, per organisation** (§7). An organisation that needs more gets a runtime override by hand until overrides are composed from the Organisation (design §11, item 3).
- **The legacy tenants are staff-only**, and Mimir's `anonymous` blocks stay until an operator drops them. The old loader's rule groups in `anonymous` must be deleted once (design §8, step 1).
- **Loki refuses any client that names no tenant** with `401`. `TestLokiAuthFlipsWhenEveryClientNamesATenant` keeps the stack's own clients honest; an out-of-tree client breaks by design.
- **OTLP senders lose two things**: their own `loki.*` stream hints, and Mimir metric metadata, which the router drops because a metadata request names no organisation.
- **Spokes need the `platform-telemetry-writer` group** on their service accounts, or their pushes are refused at the hub's proxies.
- **A tenant rule that selected another namespace's series stops matching** under Prometheus enforcement (§5). The Agent composition's rule moved into `adhar-system` for this reason.
- **An organisation's Grafana org starts with Explore and no dashboards**, and teams inside an organisation are not separated in Grafana. Members cannot see kube-state-metrics or cAdvisor series, which live only in staff-only Prometheus (design §10, "Still open").
- **Grafana restarts** when the org mapping changes, that is once per new organisation, because Grafana parses the mapping at start-up.
- **The network boundary is Cilium-only and unproven on a real cluster.** The §9 clusters ran kindnet. The CiliumNetworkPolicies are render-checked by `TestObservabilityBackendsAdmitOnlyThePlatformNamespace`.

## Verification

- **At the reader, in throw-away Kind clusters** (design §9, 2026-12-02): two rounds with forged labels, attributes, headers and rule labels from an `acme` pod, Mimir 3.2.0, Loki 3.6.11, Tempo 2.9.0, Alertmanager v0.28.1 and a real Grafana 13.2.1. Each organisation read only its own data, `adhar` and header-less reads saw no organisation's, the staff header saw all, and every alert landed in its own organisation.
- **Guards**: `platform/controllers/adharplatform/observability_tenancy_test.go`, `observability/mimir/tenants/tenants_test.py` (the reconciler), and the console's `alertmanager_tenant_test.ts`.
- **Live, read-only**: `hack/verify-observability-tenancy.sh --org <slug>` proves the same isolation on a real cluster against a second organisation, for Mimir, Loki, Tempo, the Mimir ruler and Grafana. `TestTheObservabilityTenancyVerifierMatchesTheStack` pins its Service names, ports, header and tenant-list locations to the manifests.

## Status (2026-12-09)

Built in the tree, on in the production profile (Mimir, Loki, Tempo and Alloy are off locally). Design 0030 §11 items 1, 2 and 4 landed by 2026-12-08; item 3 stays optional. Live-verified on 2026-12-09 on a GKE cluster (managed mode) with a second organisation, `acme`: the verifier passed 28/28, and the Roadmap row is live.
