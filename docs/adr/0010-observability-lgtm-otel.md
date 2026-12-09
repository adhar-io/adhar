# ADR-0010: Observability — OpenTelemetry collection, Grafana LGTM storage, hub-and-spoke at scale

**Status**: Accepted (hub topology lands in Roadmap Phase 2); tenancy amended by [ADR-0031](0031-observability-tenancy.md) · **Date**: 2026-07

## Context

The platform promises "everything observable" (metrics, logs, traces, profiles, network flows) as a built-in output. The stack must be fully open-source, run scaled-down on a laptop, scale out to multi-cluster production, and avoid coupling application code to any vendor. A grab-bag of per-signal tools with separate UIs would fragment the operator experience.

## Decision

Standardize on **OpenTelemetry as the collection contract and the Grafana stack as storage/UX**:

- **Collection**: Grafana **Alloy** (OTel-native collector) is the single shipping agent for metrics, logs, and traces; **Beyla/Pixie** provide eBPF auto-instrumentation without code changes; **Hubble** covers network flows from the Cilium data path (ADR-0002)
- **Storage**: Prometheus for cluster-local metrics, **Mimir** for long-term/multi-cluster metrics, **Loki** for logs, **Tempo** for traces — all object-storage-backed in production so retention is policy, not disk size
- **UX**: Grafana is the single pane (dashboards, Explore, alerting); Alertmanager/Grafana OnCall route alerts; OpenCost attributes spend
- **Topology**: single-cluster (T1/T2) runs the full stack adhar-controlplane; multi-cluster (T3) is **hub-and-spoke** — workload clusters run only collectors, the management cluster hosts storage and query
- All of it ships as ordinary packages (ADR-0004): swap or disable components per environment (e.g. `victoria-metrics` exists as an alternative package)

## Consequences

- ✅ Apps instrument once against OTel — no vendor coupling; eBPF options mean value before any instrumentation
- ✅ One UI and one query experience across signals and clusters; local and production observability are the same skills
- ⚠️ The full stack is heavy — the local curated core enables a subset (metrics-server, Hubble, Headlamp by default); enabling Mimir/Tempo locally needs resources
- ⚠️ Hub-and-spoke makes the management cluster's object storage the observability system of record — capacity planning and backup live there ([Production Guide](../PRODUCTION.md))
- ⚠️ Package-level pluggability means alternatives (e.g. VictoriaMetrics) are wired but not integration-tested to the same depth as the default path

## Status note (2026-12-08)

The stack is as decided, with two drifts from the text. First, the local profile now enables only `metrics-server` and `kube-prometheus` from this family. Hubble UI and Headlamp are off locally (Headlamp since 2026-11-22), and Loki, Tempo, Mimir, Alloy, OnCall and OpenCost are on in production. Beyla and Pixie are opt-in in every profile. Second, the hub-and-spoke topology is wired. `adhar-appset-workload.yaml` gives registered workload clusters `metrics-server`, `kyverno` and `alloy`, and Alloy reads its hub endpoints from the `observability-hub` ConfigMap. The DataPlane controller (ADR-0023) wires a data plane's telemetry to the hub. Tenant-scoped observability is designed in design 0030.

**Amended by [ADR-0031](0031-observability-tenancy.md) (2026-12-09):** the stack and topology above stand, but the single-tenant model does not. Mimir, Loki and Tempo hold one tenant per organisation, decided from the namespace's labels; only platform staff read across tenants, by federation; Grafana's main org is staff-only and each organisation gets a Grafana org of its own ([design 0030](../design/0030-observability-tenancy.md)).
