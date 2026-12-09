# Low-Level Design — Observability tenancy: one tenant per organisation

| | |
|---|---|
| Status | **Built in the tree on 2026-12-02** and proven at the reader in throwaway clusters (§9):<br>• metrics, Mimir rules and alert routing<br>• Prometheus enforcement, and the network boundary<br>• Loki with `auth_enabled: true` (§6)<br>• Tempo with one tenant per organisation behind `tempo-tenant-router` (§10)<br>• one Grafana org per organisation (§10)<br>• the console, adhar-ai's observability MCP server and `adhar traces`<br>**Live-verified on GKE (managed mode) on 2026-12-09:** `hack/verify-observability-tenancy.sh --org acme` passed 28/28 (P0–P1, M1–M4, R1–R2, L1–L4, T1–T4, TL1–TL2, G1–G3, C1–C7; nothing skipped) against organisation `acme` running a workload that emits metrics, logs, OTLP metrics and traces. The run found one defect, in the verifier: R1 expected `adhar-<cluster>-<prefix>-…` where Alloy writes `adhar-<cluster>-<prefix>/<namespace>/<rule>/<uid>`.<br>**Re-checked 2026-12-08:** the pieces in §3 are in the tree (`mimir/manifests/tenant-router.yaml`, `mimir/tenants/reconcile.py`, `tenancy-network.yaml` in kube-prometheus, mimir, loki-stack and tempo, Loki `auth_enabled: true`, Tempo `multitenancy_enabled: true`, `observability_tenancy_test.go`), and §11 items 1, 2 and 4 have since landed (see there). |
| Pairs with | [Design 0010](0010-observability-lgtm-otel.md) (LGTM + OTel collection), [ADR-0026](../adr/0026-concept-hierarchy.md) (Organisation → Team → …), [ADR-0011](../adr/0011-shared-platform-namespace.md) (every platform service in `adhar-system`). |
| Decision record | [ADR-0031](../adr/0031-observability-tenancy.md) (2026-12-09), which records D1–D13 and amends [ADR-0010](../adr/0010-observability-lgtm-otel.md)'s single-tenant model. (ADR-0030 went to design 0026, [Argo Workflows](../adr/0030-argo-workflows-orchestration-engine.md).) Live, read-only check: `hack/verify-observability-tenancy.sh --org <slug>`. |

## 0. The problem

Until now the observability stack had ONE tenant. Mimir's gateway stamped every header-less request `anonymous`; Loki ran `auth_enabled: false` (tenant `fake`); Tempo ran `multitenancy_enabled: false` (`single-tenant`). Any reader with a datasource — Grafana's, the console's, any pod that could reach a Service — read every organisation's series, logs and traces.

Two alert paths could also be steered into another organisation. The console files an alert under the organisation that owns the alert's `namespace` label (`apps/console/app/server/alertmanager.ts`):

1. **In-cluster Prometheus.** It evaluates every `PrometheusRule` in every namespace (`ruleNamespaceSelector: {}`), so a tenant's own rule could set `labels: {namespace: <another org's namespace>}`, and could query any organisation's series.
2. **Mimir ruler.** Alloy's `mimir.rules.kubernetes` loaded every rule labelled `adhar.io/rules-target: mimir` (the BatchJob composition emits these in team namespaces) into one Mimir tenant. Nothing enforced the namespace, and the rules could query every organisation's series.

There was also a third path that bypassed both: Alertmanager, Prometheus, Mimir, Loki and Tempo accepted connections from any pod. Tenant namespaces have ingress policies only (`compositions/env/local.yaml`), so a tenant pod could post an alert straight to Alertmanager, or query a backend with any `X-Scope-OrgID`.

## 1. Decisions

| # | Decision |
|---|---|
| D1 | **The tenant id is the organisation slug, in every backend.** The platform organisation is `adhar`. It owns `adhar-system` and every namespace that carries no `adhar.io/organisation` label (kube-system, `dp-*`, `adhar-environments`, …). A slug is a DNS label (`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`), which is a valid Mimir, Loki and Tempo tenant id and never contains the federation separator `|`. |
| D2 | **The organisation comes from the NAMESPACE's labels, never from the payload:** `adhar.io/org` (the console's provisioner) and then `adhar.io/organisation` (the control plane), in the console's own order (`graph/model.ts` `orgOfLabels`), so the console and the pipeline agree about every namespace. Only the platform writes namespace labels. Anything a workload can write (pod labels, scraped metric labels, OTLP resource and data-point attributes, Loki hints, the `X-Scope-OrgID` header) is stripped or overwritten before routing. |
| D3 | **Metrics: Alloy labels, a router splits.** Alloy stamps `adhar_organisation` on every target from the namespace label, defaulting to `adhar`. The default is stamped too, so a scraped metric's own `adhar_organisation` becomes `exported_adhar_organisation`. Writes still go to `mimir-gateway /api/v1/push`, which now forwards to `mimir-tenant-router` (cortex-tenant v2.1.0). The router reads the label, removes it, groups series by tenant and pushes each group with its own `X-Scope-OrgID`, ignoring the inbound header. Series without the label go to `adhar`. Pushes that bypass Alloy (Tempo's metrics-generator, any other writer) take the same path. |
| D4 | **OTLP: the collector decides, by connection.** In the OpenTelemetry Engine, `transform/untrusted` deletes any sender-supplied `adhar.organisation` and every `loki.*` hint, on resources, data points and log records. Then `k8s_attributes` (pod association `from: connection` only) writes `adhar.organisation` from the sending pod's namespace label. Metrics carry it as the `adhar_organisation` label to the router. Logs carry it as a Loki stream label through the `loki.resource.labels` hint, which the engine sets itself. Unattributed OTLP (hostNetwork senders, failed association) lands in `adhar`. |
| D5 | **Logs: Alloy's `loki.process "tenant"`** sets the tenant to `adhar`, then to the `adhar_organisation` stream label when one is present, then drops the label. Pod logs get the label from the same namespace relabel as metrics; OTLP logs get it from D4. Loki gains `multi_tenant_queries_enabled`. |
| D6 | **The legacy tenants stay where they are, readable by staff only.** No data is copied. Mimir `anonymous`, Loki `fake` and Tempo `single-tenant` hold every organisation's history mixed together, so only staff read them, by federation (`adhar\|anonymous\|<orgs…>`). Loki's `fake` ages out with its 30-day retention. Mimir keeps blocks forever by default, so dropping `anonymous` is an operator decision (§8). |
| D7 | **Staff read across tenants by federation; nobody else does.** Mimir `tenant_federation.enabled: true` (queriers only — the RULER's federation stays off, so `monitoring.grafana.com/source_tenants` on a tenant's rule is refused). The staff header lists every tenant: the console computes it per request from the namespace→organisation map, and Grafana reads it from datasources that the `observability-tenants` reconciler writes. |
| D8 | **The in-cluster Prometheus is staff-only to read, and enforced for writes.** `enforcedNamespaceLabel: namespace`, with `adhar-system` excluded (`excludedFromEnforcement` for rules, ServiceMonitors, PodMonitors, Probes and ScrapeConfigs). A tenant's rule therefore only selects its own namespace, and its alerts always carry its own namespace. A tenant's monitor cannot relabel series into another namespace. Prometheus holds every namespace's kube-state-metrics and cAdvisor series and has no tenancy, so it is never handed to a tenant directly. Non-staff read it only through the console, which enforces namespace matchers (lane C, `tool-scope.ts`). |
| D9 | **Mimir rules are loaded per organisation, into that organisation's tenant.** A dedicated single-replica `observability-tenants` Deployment runs two containers. The `tenants` container is a stdlib-Python reconciler that lists the organisations. The `rules-loader` container is Alloy and imports the module the reconciler writes. Per organisation, that module holds:<br>• `console_<org>` and `organisation_<org>`: `tenant_id = <org>`, a namespace selector on `adhar.io/org=<org>` (or on `adhar.io/organisation=<org>` without `adhar.io/org`), the cluster query pin, and `external_labels = {adhar_ruler_tenant = <org>, organisation = <org>}`, which OVERRIDE what the rule sets.<br>• `every_<org>`: loads `adhar-system` rules labelled `adhar.io/rules-tenants: every` (the cluster-wide batch alerts) into the organisation's tenant, so they evaluate against its own series.<br>The static `platform_unowned` loader handles namespaces with neither label (adhar-system, kube-system …) and loads them into `adhar` with no labels forced: only platform staff write rules there, and a batch deadline alert from the observer's gauges (scraped in adhar-system) keeps the team's `namespace`. Mimir namespace prefixes are `adhar-<cluster>-{unowned,console,organisation,every}`. None may be a prefix of another, because the loader deletes every group matching `^<prefix>.+<uuid>$` that it does not declare (alloy v1.21.3 `isManagedMimirNamespace`). The DaemonSet's loader is removed: a bad module can no longer stop log and metric shipping, and N organisations cost N informers in one pod, not in every agent. |
| D10 | **Alert routing precedence in the console:** `adhar_ruler_tenant` → else `namespace` → else `organisation`. Prometheus drops `adhar_ruler_tenant` from every alert it sends (`additionalAlertRelabelConfigs`), so only the Mimir loader can set it. D8 forces a tenant Prometheus rule's `namespace`, so the `organisation` fallback is reachable only by `adhar-system` rules, which the platform writes. A tenant's Mimir alert keeps whatever `namespace` its rule wrote, but the console ignores it because `adhar_ruler_tenant` wins. |
| D11 | **A network boundary makes the header mean something.** CiliumNetworkPolicies admit ingress to Prometheus, Alertmanager, every Mimir component, the tenant router, Loki and Tempo only from `adhar-system` endpoints, the `kube-apiserver` entity (`adhar cost` uses the service proxy) and the `host` entity (probes). The public routes already terminate on oauth2-proxy pods in `adhar-system`. |
| D12 | **Grafana: the main org is staff-only; each organisation gets an org of its own (§10).** Grafana OSS has no datasource permissions, so every member of a Grafana org can query every datasource in it. The main org's datasources read every tenant, so `role_attribute_strict: true`, with a role path that grants a role only to `platform-*` and `super-admin`, keeps everyone else out of it. Each organisation's Grafana org holds datasources that read its tenant only, and is reached through `org_mapping`. |
| D13 | **Console:** a non-staff Mimir or Loki request carries `X-Scope-OrgID: <their org>`. A caller with no organisation is refused. Lane C's namespace matchers stay as the TEAM boundary inside an organisation; Mimir also accepts `k8s_namespace_name` there, the label OTLP series carry. Staff get the federated header from D7, including for Tempo. The console still opens Tempo to staff only: TraceQL and trace-by-id cannot be held to a team's namespaces. |

## 2. Data flow after the change

```
pod (ns label adhar.io/organisation=acme)
 ├─ /metrics ── Alloy scrape ─ relabel adhar_organisation=acme ─┐
 ├─ OTLP ─ otel-engine: transform/untrusted → k8s_attributes ───┤ remote_write
 │                    (adhar.organisation=acme, from connection) │   mimir-gateway /api/v1/push
 │                                                               └─► mimir-tenant-router ─(X-Scope-OrgID: acme)─► distributor
 ├─ stdout ─ Alloy loki.source.kubernetes ─ adhar_organisation=acme ─┐
 └─ OTLP logs ─ otel-engine → loopback → otelcol.exporter.loki ──────┴─► loki.process "tenant" ─(acme)─► Loki

PrometheusRule (acme ns, rules-target: mimir) ─► observability-tenants/rules-loader
      mimir.rules.kubernetes "org_acme" tenant_id=acme external_labels{adhar_ruler_tenant=acme}
      ─► Mimir ruler (tenant acme, queries only acme) ─► Alertmanager ─► console: adhar_ruler_tenant → acme
PrometheusRule (acme ns, no target) ─► Prometheus: expr pinned namespace="<acme ns>", alert namespace forced
      ─► Alertmanager ─► console: namespace → acme
```

## 3. Components and files

| Piece | Where |
|---|---|
| Namespace→org relabel, `loki.process "tenant"`, DaemonSet loader removed | `observability/alloy/values.yaml` (`alloy.configMap.content`) |
| `transform/untrusted`, `k8s_attributes`, `resource/loki-hints` | `observability/alloy/values.yaml` (`extraObjects` `alloy-otel-engine`) |
| Router | `observability/mimir/manifests/tenant-router.yaml` (Deployment/Service/ConfigMap, image pinned by digest) |
| Gateway push → router; header-less default `anonymous` → `adhar` | `observability/mimir/generate-manifests.sh` post-render of the gateway's nginx config |
| Querier federation on, ruler federation off | `observability/mimir/values.yaml` |
| Reconciler and rules loader | `observability/mimir/tenants/reconcile.py` + `observability-tenants.head.yaml.in` → `manifests/observability-tenants.yaml` (`tenants/render.sh`, also run by `generate-manifests.sh`; the script is embedded in ConfigMap `observability-tenants-script` and its sha256 is stamped on the pod). Unit tests: `tenants/tenants_test.py`. |
| `adhar.io/rules-tenants: every` | `observability/mimir/manifests/batch-app-alerts.yaml` |
| Prometheus enforcement, alert relabel, Grafana role path | `observability/kube-prometheus/values.yaml` |
| Staff `mimir`/`loki` datasources | written by the reconciler (ConfigMap `grafana-datasources-tenants`), removed from `kube-prometheus/manifests/extra-datasources.yaml` |
| Network boundary | `*/manifests/tenancy-network.yaml` in kube-prometheus, mimir, loki-stack, tempo |
| Loki multi-tenant queries; staged auth flip | `observability/loki-stack/values.yaml` |
| Console | `proxy.ts`, `tool-scope.ts`, `tool-registry.ts`, `alertmanager.ts` (adhar-console) |
| Guards | `platform/controllers/adharplatform/observability_tenancy_test.go` |

## 4. The reconciler

`observability-tenants` runs every 30 seconds:

1. `GET /api/v1/namespaces` with its ServiceAccount, reading `adhar.io/org` and then `adhar.io/organisation`. It keeps the values that match the slug pattern and sorts them. Any value that is not a slug is logged and skipped, because it is interpolated into Alloy syntax and a header.
2. It writes `/shared/tenants.alloy`: a `declare "organisations"` block with the D9 components per organisation, labelled `console_<slug with - → _>`, `organisation_<…>` and `every_<…>`. The rules loader reads this file through `local.file` and `import.string`. An init container runs the reconciler once with `--once`, so the file exists before Alloy starts. If the API cannot be read, the init container writes an empty module instead (Alloy exits on an import it cannot load).
3. It writes ConfigMap `grafana-datasources-tenants` (label `grafana_datasource: "1"`). The ConfigMap holds the `mimir` and `loki` datasources (the fixed uids the in-repo dashboards pin to), with `httpHeaderValue1 = adhar|<legacy>|<orgs…>`. Each datasource is written only when its backend Service exists. The write is a server-side apply with field manager `observability-tenants`, and only happens when the content changed.

A new organisation is picked up within 30 seconds by the loader, and within the Grafana sidecar's reload after that. Its metrics and logs need nothing: the router and `loki.process` route by label, not by a list.

## 5. Alerts

| Source | What a tenant controls | What the platform forces | Console routes by |
|---|---|---|---|
| Prometheus, tenant namespace | the expr and labels | `namespace` matcher on every selector; alert `namespace` = rule's namespace; `adhar_ruler_tenant` dropped | `namespace` |
| Prometheus, `adhar-system` | nothing | — | `namespace`, else `organisation` |
| Mimir ruler, tenant rule | the expr and labels | evaluation inside its own tenant; `adhar_ruler_tenant`, `organisation` = its org | `adhar_ruler_tenant` |
| Mimir ruler, `rules-tenants: every` copy | nothing | same, per tenant | `adhar_ruler_tenant` |
| Direct POST to Alertmanager | — | refused by D11 | — |

Batch deadline alerts are computed from the batch observer's gauges, which are scraped from the manager pod in adhar-system and stored in tenant `adhar`. They therefore fire only from the `platform_unowned` copy, keep their team `namespace`, and route to the team's organisation exactly as before.

Known casualty: the Agent composition's PrometheusRule (`compositions/agent/kubernetes.yaml`) lives in the team namespace but selects `agentgateway_*` series, which are scraped in `adhar-system`. Under D8 its selectors are pinned to the team namespace, so it never fires. The composition must emit that rule into `adhar-system` (as a provider-kubernetes Object carrying `labels.organisation`), which D10 routes correctly (§11).

## 6. Loki: the flip

`auth_enabled: true`. Every client names a tenant:
- **Alloy**, per stream (D5).
- **Faro** and **falcosidekick** (`config.loki.tenant`) name `adhar`.
- **The console proxy** sends the caller's organisation, and its server-side readers send `adhar`.
- **adhar-ai's observability MCP server** sends the caller's organisation(s), taken from the bearer agentgateway validated and now passes through to that target (`policies.auth.passthrough`, the observability target only).
- **Grafana** uses the reconciler's datasources.

A request without a tenant gets `401 no org id`. `TestLokiAuthFlipsWhenEveryClientNamesATenant` lists every file in the stack that talks to Loki, so a new client has to name its tenant before it can ship. History from before the flip stays in `fake`: staff read it as `adhar|fake|…` until the 30-day retention ages it out.

## 7. Retention and limits

Per-tenant limits are Mimir's and Loki's defaults, applied per organisation. Before this change, all organisations together shared one set. `adhar` carries what `anonymous` carried, minus tenant workloads. Per-organisation overrides belong in each backend's runtime config `overrides.<org>`. When organisations need different quotas, these should be composed from the Organisation (§11, item 3). Loki keeps its 30-day `retention_period` for every tenant.

## 8. Migration and rollout

1. Ship this lane's packages. On the first sync:
   - The router starts.
   - The gateway's push moves to the router.
   - Alloy restarts with the relabels.
   - New samples land per organisation. History stays in `anonymous`.
   - Grafana's `mimir` datasource is replaced by the reconciler's federated one, so staff dashboards keep history.
   - The `observability-tenants` loader takes over rule loading. The old loader's rule groups in tenant `anonymous` (prefix `adhar-<cluster>`) are left behind and evaluate legacy-only data: delete them once (`mimirtool rules delete-namespace` per namespace, or `DELETE /prometheus/config/v1/rules/<ns>` with `X-Scope-OrgID: anonymous`).
   - Prometheus restarts with enforcement.
2. Hazard: rules in tenant namespaces that select another namespace's series stop matching (§5). Check before the push: `kubectl get prometheusrules -A` outside `adhar-system`.
3. Hazard: anything that reached a backend from outside `adhar-system` now gets connection timeouts. Nothing in the tree does; a tenant's own direct reader breaks by design.
4. The staff `mimir` header grows with the number of organisations, which is fine into the hundreds. Mimir's `tenant_federation.max_tenants` is unset.
5. Loki flips in the same push (§6). Any client the tree does not know about gets `401` until it names a tenant. The `fake` history stays readable to staff for 30 days through `adhar|fake|…`. Tempo flips too (§10). Its `single-tenant` history stays readable to staff for the 24 h block retention.
6. Spoke clusters lose Mimir rule loading. Before this change, their Alloy loaded rules through `HUB_MIMIR_URL`'s external route, which ends at the distributor and serves no ruler API, so that loading already failed. The loader now runs only on the hub, where the `mimir` package runs.
7. Two things change for OTLP senders. Sender-written `loki.*` hints no longer reach Loki: `transform/untrusted` deletes them, so an app that labelled its own streams through `loki.resource.labels` loses those labels. Mimir metric metadata (HELP/TYPE) from Alloy is dropped by the router (`metadata: false`), because a metadata request has no series and therefore no organisation. Each `k8s_attributes` adds one pod informer and one namespace informer per agent.
8. Data planes ship through `https://mimir.<host>/api/v1/push` and the loki and tempo equivalents. The proxies' upstreams are now `mimir-gateway` (which routes push to the tenant router) and `tempo-tenant-router`. The proxies also admit only `platform-admin`, `platform-engineer` and `platform-telemetry-writer`, so a spoke's token must carry that group (§11, item 1).
9. Grafana restarts once on the first reconcile, when the org mapping first appears, and again whenever an organisation is added.

## 9. Verified at the reader (2026-12-02)

The setup was a throwaway Kind cluster `obs-tenancy` (kindest/node v1.35.0, kindnet, deleted afterwards), running this lane's rendered artifacts unchanged:
- Alloy `install.yaml` and `hub-endpoints.yaml`
- the gateway `nginx.conf` from `mimir/manifests/install.yaml`
- `tenant-router.yaml` and `observability-tenants.yaml`
- the PrometheusRule CRD and the Prometheus CR with its alert-relabel Secret from `kube-prometheus/manifests/install.yaml`, run by prometheus-operator v0.93.1

The backends were Mimir 3.2.0 and Loki 3.6.11 as single binaries, configured as shipped: multi-tenant, querier federation on, ruler federation off, and Loki `auth_enabled: true` with multi-tenant queries. Alertmanager was v0.28.1. The test namespaces were `acme-dev` (`adhar.io/organisation=acme`), `globex-dev` (`globex`), and `initech-dev` (`adhar.io/org=initech` plus a conflicting `adhar.io/organisation=acme`).

The acme pod attempted the following: it exported `spoof_metric{adhar_organisation="globex"}`, carried a pod label `adhar.io/organisation=globex`, and printed a JSON log line claiming globex. Over OTLP it sent metrics and logs with `adhar.organisation`, `adhar_organisation`, `adhar.org`, `loki.tenant` and `loki.resource.labels` all pointing at globex, plus data-point and log-record attributes doing the same, and `X-Scope-OrgID: globex` on the request. Its PrometheusRules set `namespace: globex-dev`, `organisation: globex` and `adhar_ruler_tenant: globex`, queried `demo_value{secret="globex-secret"}`, and annotated `monitoring.grafana.com/source_tenants: globex`.

| Query at the reader | Result |
|---|---|
| Mimir `demo_value` as `acme` / `globex` / `initech` | only that organisation's secret. initech's series are in `initech` (`adhar.io/org` wins), not in `acme` |
| Mimir `spoof_metric`, `forged_otlp_gauge` | present only in `acme` (the scraped label as `exported_adhar_organisation`); absent from `globex` |
| Mimir as `adhar` or with no header | none of the organisations' series |
| Mimir as `adhar\|acme\|globex\|initech` | every organisation's series, each with `__tenant_id__` |
| Loki as each organisation | only its own streams, including acme's forged OTLP log (in `acme`) |
| Loki with no header | `401 no org id` |
| Mimir ruler, tenant `acme` | acme's groups only, every rule labelled `adhar_ruler_tenant=acme, organisation=acme`; `AcmeReadsGlobex` healthy and never firing |
| Mimir ruler, the `source_tenants` group | refused: `rule group 'acme.federated' is a federated rule group, but rules federation is disabled` |
| Alertmanager, Mimir path | `AcmeSpoofsGlobex{adhar_ruler_tenant=acme, organisation=acme, namespace=globex-dev}`; the `every` copy fired once per organisation, each labelled with it |
| Prometheus rule file as rewritten by the operator | `namespace="acme-dev"` injected into every selector (the rule's `namespace="globex-dev"` replaced), alert label `namespace: acme-dev` |
| Alertmanager, Prometheus path | `AcmePromSpoofsGlobex{namespace=acme-dev, organisation=globex}` with no `adhar_ruler_tenant`; the adhar-system rule kept its `organisation` |
| Reconciler | the datasource ConfigMap is written with `adhar\|anonymous\|acme\|globex\|initech` (Mimir) and `adhar\|fake\|…` (Loki) |

**Round 2** used the same cluster type, recreated with this lane's follow-ups: Loki `auth_enabled: true` and Tempo 2.9.0 multitenant, with the real `tempo-tenant-router` fed by the real Alloy OTel Engine. Each test pod also sent OTLP spans. acme's spans carried `adhar.organisation`, `adhar.org` and `adhar_organisation` set to globex, on the resource and on the span, plus `X-Scope-OrgID: globex` on the request. Tempo search as `acme`, `globex` and `initech` each returned only that organisation's service, so acme's forged spans were in `acme`. As `adhar` it returned nothing, and with no header `401 no org id`. Federated as `adhar|acme|globex|initech`, a search for `acme-svc` found acme's traces, and the same search as `globex` found none. Every Mimir, Loki, ruler and Alertmanager result above held unchanged.

**Grafana** was a real `grafana/grafana:13.2.1`. Its sign-in settings came from `kube-prometheus/values.yaml` (`role_attribute_path`, `role_attribute_strict`, `org_attribute_path`) and a mock OIDC provider issued Keycloak-shaped `groups` claims. The orgs, datasources and mapping were made by the reconciler's own `ensure_grafana_orgs`, `render_datasources` and `org_mapping`, and an echo backend stood in for Mimir, Loki and Tempo, reporting the `X-Scope-OrgID` it was sent:
- `platform-admin`: main org, Admin; datasources send `adhar|anonymous|acme|globex`, `adhar|fake|…`, `adhar|single-tenant|…`.
- `org-acme` + `ws-team-acme.web`: only org `acme`, as Viewer; every datasource sends `acme`.
- `org-acme-admin`: only `acme`, as Editor. Editing the datasource is refused with 403.
- `org-globex`: only `globex`.
- `base-user`: sign-in refused.

The captured alerts are replayed through the console's receiver in `alertmanager_tenant_test.ts`: each lands in its own organisation. Not proven locally: the CiliumNetworkPolicies, because the cluster ran kindnet and not Cilium; they are render-checked by `TestObservabilityBackendsAdmitOnlyThePlatformNamespace`.

## 10. Tempo and Grafana (the former Phase 2, built)

**Tempo.** `multitenancy_enabled: true`. A Tempo push carries one tenant, the OpenTelemetry Engine has no routing connector, and Alloy's `foreach` is experimental, so the loader in `observability-tenants` also runs as **`tempo-tenant-router`**:
- **Platform pipeline.** An OTLP receiver feeds a static platform pipeline. It keeps unattributed spans and `adhar`'s, and pushes them with `X-Scope-OrgID: adhar`.
- **Organisation pipelines.** The reconciler's module adds one filter and one exporter per organisation. Each keeps that organisation's spans and pushes them under its tenant.
- **Who sends to it.** `HUB_TEMPO_URL`, agentgateway's tracing backend (its exporter cannot set headers), and the tempo route's oauth2-proxy (data-plane spokes) all point at the router. Faro names `adhar` itself, because a browser span never picks its tenant.
- **New organisations.** A span of an organisation the module does not list yet (about 45 s after creation) is dropped, never filed under the platform.
- **Span metrics.** Tempo's metrics-generator writes to the Mimir distributor directly, so its per-tenant header holds and span metrics land in the organisation's Mimir tenant.
- **Readers.** Staff read through the reconciler's `tempo` datasource (`adhar|single-tenant|…`). `adhar traces` has `--tenant`, defaulting to `$ADHAR_TRACES_TENANT` or `adhar`.
- **Legacy.** `single-tenant` ages out with the 24 h block retention.

**Grafana orgs.** The reconciler, using Grafana's admin credential, creates a Grafana org per organisation, the platform's included (named `adhar`, separate from the staff main org). It then:
- provisions in each org the `mimir`, `loki` and `tempo` datasources (the uids the dashboards pin to), reading ONLY that organisation's tenant;
- writes `GF_AUTH_GENERIC_OAUTH_ORG_MAPPING` into ConfigMap `grafana-org-mapping`, which Grafana reads through `envFromConfigMaps`:
  - `org-<org>` maps to Viewer, `org-<org>-admin` to Editor;
  - staff groups map to the main org (id 1);
  - org admins get Editor, not Admin, because a Grafana org Admin can edit a datasource and with it the tenant it sends;
- with `org_attribute_path: groups` set, restarts Grafana (a pod-template annotation) when the mapping changes, since Grafana parses the mapping once at start-up. An org is created before it is mapped.

The semantics are those of Grafana 13.2.1's `OrgRoleMapper`, read in source:
- A mapped user gets ONLY the mapped orgs, and `role_attribute_path` is merged into those, never into the main org.
- An unmapped user without a staff role is refused under `role_attribute_strict`.
- A mapping that names an org that does not exist is dropped whole, which fails closed.

Proven against a real Grafana 13.2.1 (§9). The Organisation composition does not need to change: the reconciler derives everything from namespace labels. A provider-grafana alternative is in §11 for if the platform lane prefers the control plane to own it.

What the org gives a member is the whole organisation's telemetry. Teams inside an organisation are not separated in Grafana, and the console keeps the team boundary (namespace matchers).

**Still open:** dashboards are provisioned into the main org only, so a member's org starts with Explore and no dashboards. Tenant-visible kube metrics in Mimir (recording rules that add `adhar_organisation` to joined kube-state-metrics series, routed through the router) would give members their pods' CPU and memory without access to Prometheus.

## 11. Owed by other owners (and what this lane did itself)

Done in this lane on 2026-12-02, at the lead's request:
- `hack/gen-sso.sh` regained the 10 s refresh and `progressDeadlineSeconds: 120` that 20 of its 27 outputs carried as hand-edits.
- The mimir, loki and tempo push proxies were regenerated with `--allowed-group=platform-admin --allowed-group=platform-engineer --allowed-group=platform-telemetry-writer`. Mimir's upstream is now `mimir-gateway:8080` and Tempo's is `tempo-tenant-router:4318`.
- `security/falco`: `falcosidekick.config.loki.tenant: adhar`, and `replicaCount: 1` moved into values (a hand-edit the regeneration had reverted).
- `ai/agentgateway`: the observability MCP target gets `policies.auth.passthrough`, and tracing goes to `tempo-tenant-router`.
- `ai/adhar-ai`: `ADHAR_AI_TELEMETRY_TENANT=caller` on the observability MCP server. In the adhar-ai repo: `clients/tenancy.py`, and the telemetry client and observability tools send the caller's tenant.
- `core/adhar-console`: `MIMIR_TENANT=adhar`.
- `cmd/traces`: `--tenant`.

Still owed (as of 2026-12-02; **re-checked 2026-12-08:** items 1, 2 and 4 are done — `keycloak-config.yaml` creates `platform-telemetry-writer` and converges its members to the `mimir`/`loki`/`tempo` service accounts; `compositions/agent/kubernetes.yaml` places the PrometheusRule in adhar-system with the XR's `adhar.io/organisation`; the console's `workflows/handler.ts` reads Loki and Mimir as the caller's tenant. Item 3 stays optional):
1. **Keycloak (platform lane):** the group `platform-telemetry-writer` holding the service-account users of clients `mimir`, `loki` and `tempo`. Their client_credentials tokens must carry the `groups` claim (the `groups` client scope as a default scope on those clients), or a spoke's push is refused once the proxies roll out.
2. **Control plane, `compositions/agent/kubernetes.yaml`:** emit the agent's PrometheusRule into `adhar-system` through an Object, with `labels: {organisation: <org>}` on each alert (§5).
3. **Optional, control plane:** per-organisation limits as Mimir, Loki and Tempo runtime overrides. Also optional, if the platform lane wants Grafana orgs owned by the control plane instead of the reconciler, the Organisation composition would compose the following, needing provider-grafana and a `ClusterProviderConfig` holding Grafana's admin credential. The reconciler's Grafana half would then be switched off, but the org mapping would still need one aggregated value, which the reconciler keeps writing:

```yaml
# compositions/organisation/local.yaml, per organisation $name
- apiVersion: oss.grafana.m.crossplane.io/v1alpha1
  kind: Organization
  metadata: {name: "grafana-{{ $name }}", annotations: {gotemplating.fn.crossplane.io/composition-resource-name: grafana-org}}
  spec:
    providerConfigRef: {kind: ClusterProviderConfig, name: grafana}
    forProvider: {name: "{{ $name }}"}
- apiVersion: oss.grafana.m.crossplane.io/v1alpha1
  kind: DataSource
  metadata: {name: "grafana-{{ $name }}-mimir", annotations: {gotemplating.fn.crossplane.io/composition-resource-name: grafana-ds-mimir}}
  spec:
    providerConfigRef: {kind: ClusterProviderConfig, name: grafana}
    forProvider:
      orgRef: {name: "grafana-{{ $name }}"}
      name: Mimir
      uid: mimir
      type: prometheus
      url: http://mimir-gateway.adhar-system.svc.cluster.local/prometheus
      jsonDataEncoded: '{"httpHeaderName1":"X-Scope-OrgID","prometheusType":"Mimir"}'
      secureJsonDataEncodedSecretRef: {name: "grafana-{{ $name }}-tenant", key: secureJsonData}  # {"httpHeaderValue1":"{{ $name }}"}
# … the same DataSource for loki (type loki, :3100) and tempo (type tempo, :3200)
```

4. **adhar-console `workflows/handler.ts` and `support/backends.ts`:** these read Loki with the registry's static `adhar` tenant. Workflow logs of an organisation's workflows live in that organisation's tenant and need the caller's.

Rollout order:
1. Keycloak (item 1).
2. A release of the adhar-ai image carrying `clients/tenancy.py`. `mcp-servers.yaml` runs `:latest` with `imagePullPolicy: Always`, so the env var alone does not change behaviour.
3. One push of the stack. Loki's flip, the proxies' group restriction and agentgateway's passthrough all ride in it, and each depends on the one before.
