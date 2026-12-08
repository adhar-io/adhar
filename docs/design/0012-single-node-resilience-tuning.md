# Low-Level Design — Resilience tuning for single-node local clusters

Detailed design for [ADR-0012](../adr/0012-single-node-resilience-tuning.md). This is the
as-built account of exactly which knobs Adhar overrides — on the Kind node, in the embedded
ArgoCD install, and in the Keycloak package — to keep the full platform (~100 pods on one Kind
node inside an 8-CPU Docker VM) from collapsing into the three cascades the ADR names: probe
death-spirals, the pod-capacity ceiling, and sync stampedes. Every value is quoted from the
file that ships it; the closing section records where the as-built numbers diverge from the ADR
prose.

## 0. Context recap

`adhar up` runs etcd, Cilium, ArgoCD, Gitea, Keycloak and the enabled package set on a single
Kind node whose etcd data dir sits on a virtualized (fsync-slow) filesystem. Upstream defaults
for probes, `maxPods`, leader-election windows, and ArgoCD concurrency assume dedicated
multi-node headroom; under local convergence load they interact into cluster-wide failure.
ADR-0012 makes the platform **own the tuning of everything on the bootstrap critical path**
rather than shipping upstream defaults, and sizes those values for the worst supported
environment so cloud/HA inherits them harmlessly. The tuning lives at three sites, plus an HA
gate that swaps in richer renderings.

## 1. Kind node tuning (`platform/providers/kind/resources/kind.yaml.tmpl`)

The node template carries a single `kubeadmConfigPatches` block, now written against the kubeadm
**v1beta4** API, where `extraArgs` is a list of `{name, value}` pairs (the YAML below keeps the
older map shorthand for readability). Three
groups of overrides, each with an inline rationale so a template regeneration review preserves
them:

```yaml
kubeadmConfigPatches:
  - |
    kind: KubeletConfiguration
    maxPods: 250                 # default 110 is a hard scheduling ceiling; core stack ~100 pods
    serializeImagePulls: false   # default serial queue stalls first-up behind one slow pull
    maxParallelImagePulls: 8
  - |
    kind: ClusterConfiguration
    etcd:
      local:
        extraArgs:
          unsafe-no-fsync: "true"   # throwaway cluster trades crash-durability for stable latency
    apiServer:
      extraArgs:
        service-node-port-range: "8443-32767"   # keep Gateway 8443 pinnable (gateway.go)
        oidc-issuer-url: "{{ .OIDCIssuerURL }}"  # ADR-0008 (unrelated to 0012)
        # …oidc-* + extraVolumes for the PKI mount…
    controllerManager:
      extraArgs:
        leader-elect-lease-duration: "60s"
        leader-elect-renew-deadline: "45s"
        leader-elect-retry-period: "5s"
    scheduler:
      extraArgs:
        leader-elect-lease-duration: "60s"
        leader-elect-renew-deadline: "45s"
        leader-elect-retry-period: "5s"
```

- **`maxPods: 250`** lifts the pod-capacity ceiling (failure mode 2). At the default 110,
  platform components that restart cannot reschedule ("Too many pods" `FailedScheduling`), which
  surfaces as unrelated ArgoCD/metrics outages.
- **Leader-election windows** (renew-deadline 45s vs. kube default 10s) let the
  controller-manager and scheduler ride out etcd fsync spikes instead of losing their lease,
  crashlooping, and stalling every sync (failure mode 1, control-plane variant).
- **`unsafe-no-fsync: "true"`** removes the root cause of those spikes on Docker Desktop —
  apiserver writes no longer wait on a slow virtualized `fsync`.
- **Parallel image pulls** (`serializeImagePulls: false`, `maxParallelImagePulls: 8`) are a
  convergence-speed override, not a resilience one: the first `adhar up` fetches 60+ images.

`networking` disables the default CNI and kube-proxy (Cilium replaces both). The template is
rendered by the Kind provider (`platform/providers/kind/`) before the cluster is created.

## 2. ArgoCD tuning (embedded install manifests)

ArgoCD is applied by `ReconcileArgo` in
[`platform/controllers/adharplatform/argocd.go`](../../platform/controllers/adharplatform/argocd.go),
which reads one of two embedded, pre-rendered files:

```go
argocdManifestPath := "resources/argocd/install.yaml"
if resource.Spec.BuildCustomization.EnableHAMode {
    argocdManifestPath = "resources/argocd/install-ha.yaml"
}
```

Both are generated from the same chart version by `hack/argocd/generate-manifests.sh` out of
`hack/argocd/values.yaml` (non-HA, the source of truth for the tuning) and
`hack/argocd/values-ha.yaml`. Chart 10.20.0, image `quay.io/argoproj/argocd:v3.6.3`.

### 2.1 Concurrency budget — `ConfigMap/argocd-cmd-params-cm` (non-HA)

```yaml
controller.status.processors: "16"           # chart default 20
controller.operation.processors: "8"         # chart default 10
controller.kubectl.parallelism.limit: "4"    # bounds concurrent kubectl fork/execs
controller.diff.server.side: "true"
controller.self.heal.timeout.seconds: "5"
controller.repo.server.timeout.seconds: "60"
reposerver.parallelism.limit: "0"
# argocd-cm
timeout.reconciliation: 120s                 # + 15s jitter
resource.ignoreResourceUpdatesEnabled: "true"
```

The reconciliation period is the second stampede lever: at 30 s the application controller
re-diffed every app continuously and held `kube-apiserver` near a 2-core control plane's limit,
which ended in leader-election loss on 2026-10-11. `TestArgoCDReconciliationMatchesItsGeneratorValues`
pins these keys across both values files and both rendered manifests.

The `values.yaml` comment states the intent: *"Throttled below the chart defaults (20/10): the
non-HA profile runs on single-node local clusters where the controller at full concurrency can
saturate kube-apiserver during initial convergence of the ~69-app ApplicationSet, starving every
other controller's leader-election lease."* This is the direct mitigation for failure mode 3
(sync stampedes) — steady progress over collapse.

### 2.2 Probes (non-HA)

Both the **argocd-server** and the **repo-server** probes are relaxed from the chart defaults
(`timeout 1s / 3 failures`). From `install.yaml`, container `server`:

```yaml
readinessProbe: { path: /healthz,               timeoutSeconds: 5, failureThreshold: 3, initialDelaySeconds: 10, periodSeconds: 10 }
livenessProbe:  { path: /healthz?full=true,     timeoutSeconds: 5, failureThreshold: 6, initialDelaySeconds: 30, periodSeconds: 10 }
```

The **repo-server** probes are now `timeoutSeconds: 5 / failureThreshold: 3` on both readiness
and liveness. Both components also carry CPU-weight resource *requests*:

```yaml
# repo-server container
resources: { requests: { cpu: 100m, memory: 512Mi } }
# application-controller container
resources: { requests: { cpu: 500m, memory: 2560Mi } }
```

The requests give the two components a scheduler share so they are not starved under
convergence load. No platform probe may ship `timeoutSeconds: 1` any more
(`TestNoProbeShipsAOneSecondTimeout`, `TestNoBootstrapProbeShipsAOneSecondTimeout` in
`stack_invariants_test.go`).

### 2.3 HA rendering (`install-ha.yaml`)

`EnableHAMode` swaps to a rendering that:

- Keeps the **same concurrency** as non-HA (`controller.operation.processors: "8"`,
  `controller.status.processors: "16"`). It used to restore upstream 10/20; the values are now
  pinned equal across both files.
- Scales components with `replicas: 2/3` and adds `PodDisruptionBudget`s.
- Enables the bundled Redis-HA, whose probes are the ones actually carrying
  `timeoutSeconds: 15, failureThreshold: 5` (plus a `startupProbe`) — sized for a StatefulSet
  quorum that must not be probe-killed mid-election.

The `ha_test.go` invariants (§5) assert both files exist, are the same chart version, both keep
the Keycloak `oidc.config` block, and that the HA file actually carries PDBs and >1 replica.

## 3. Keycloak probes (`platform/stack/packages/security/keycloak/manifests/install.yaml.tmpl`)

Keycloak (`quay.io/keycloak/keycloak:26.8.2`, `start-dev`) boots in 2–3 minutes (JVM + realm
init), longer on first boot while Liquibase migrates the database. A short probe once killed it
mid-migration and wedged the database, so the Deployment ships a long **startup** probe and
widened readiness/liveness probes, all on the management interface (port 9000):

```yaml
startupProbe:   { httpGet: { path: /health/started, port: 9000 }, initialDelaySeconds: 30, periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 90 }   # up to ~15 min
readinessProbe: { httpGet: { path: /health/ready,   port: 9000 }, periodSeconds: 20, timeoutSeconds: 10, failureThreshold: 6 }
livenessProbe:  { httpGet: { path: /health/live,    port: 9000 }, periodSeconds: 30, timeoutSeconds: 10, failureThreshold: 6 }
```

This is a package manifest (GitOps phase), not an embedded bootstrap manifest — but Keycloak is
identity, whose failure is cluster-wide, so it falls under the same "size probes for the worst
environment" principle.

## 4. Package enablement gate & sync policy (`platform/stack/adhar-appset-local.yaml`)

The operational half of the ADR — "enable packages in small batches" — is mechanized by the
local ApplicationSet (`metadata.name: helm-charts-local`). Every package is wired as a `list`
generator element carrying an `enabled` string; a generator `selector` filters to the curated
core:

```yaml
generators:
  - list:
      elements:
        - { name: "external-secrets", enabled: "true",  namespace: "adhar-system", category: "security", manifestPath: "security/external-secrets/manifests" }
        - { name: "knative",          enabled: "false", ... }
        # …115 elements total…
      selector:
        matchLabels: { enabled: "true" }     # only enabled packages become Applications
goTemplate: true
goTemplateOptions: [ missingkey=error ]
```

As built (2026-12-08), **20 of 115 elements are `enabled: "true"`** locally — a delivery-capable
core (adhar-console, cnpg, keycloak, external-secrets, rustfs, tekton, buildpack, harbor,
the supply chain, kyverno, metrics-server, kube-prometheus, nexus, adhar-libraries, kargo,
cert-manager, argo-rollout, …); production enables 84. The comment is
explicit: *"A single Kind node cannot run all packages (the full set OOM-kills the node)."*

The template's `syncPolicy` also encodes resilience choices relevant to the sync-stampede
failure mode:

```yaml
syncPolicy:
  automated: { prune: true, selfHeal: true }
  retry:
    backoff: { duration: 5s, factor: 2, maxDuration: 30s }
    limit: -1                       # unlimited: a finite budget left first-boot CRD races Failed forever
  syncOptions:
    - ServerSideApply=true          # server-side apply — the ADR's "server-side" intent, at sync level
    # no CreateNamespace: it deadlocked syncs on Namespace/adhar-system health (design 0011 §3)
```

Each Application also carries the `resources-finalizer.argocd.argoproj.io` finalizer, so flipping a
package to `enabled: "false"` prunes its resources — **including any cluster-scoped
`ValidatingWebhookConfiguration`** — which is the ADR's "package removal must clean up admission
webhooks" rule realized through ArgoCD prune rather than bespoke code (there is no webhook
cleanup in `cmd/apps/delete.go`). The generically-named webhook-Service collisions this guards
against are catalogued in [`platform/stack/packages/CONFLICTS.md`](../../platform/stack/packages/CONFLICTS.md).

`appSetFileForProvider` in
[`controller.go`](../../platform/controllers/adharplatform/controller.go) selects
`adhar-appset-local.yaml` for Kind/empty provider and `adhar-appset-production.yaml` for the
clouds.

## 5. The HA gate — one boolean, pre-rendered variants

`EnableHAMode` is a `BuildCustomizationSpec` field
([`api/v1alpha1/adharplatform_types.go`](../../api/v1alpha1/adharplatform_types.go)) — immutable
after cluster creation — sourced from `GlobalSettings.EnableHAMode`
([`platform/config/config.go`](../../platform/config/config.go)) and plumbed onto the
`AdharPlatform` CR in `cmd/up/bootstrap.go` / `cmd/up/local.go`; `cmd/config/{get,set}.go` read
and toggle it; `cmd/upgrade/upgrade.go` branches on it.

The gate never renders at runtime: it selects one of two files that `hack/*/generate-manifests.sh`
produced from the same chart version. In HA mode:

| Component | Non-HA (single node) | HA (`install-ha.yaml`) |
|---|---|---|
| ArgoCD | replicas 1, capped concurrency (8/16), server + repo-server probes 5s | replicas 2/3, PDBs, same concurrency (8/16), Redis-HA 15s probes |
| Gitea | replicas 1, chart-bundled PostgreSQL | replicas 3, PDBs, DB → CNPG `gitea-db-rw` (`resources/cnpg/gitea-db.yaml`, `instances: 2`) |

This is the "cloud/HA inherits harmlessly" principle inverted where it matters: the *safe local*
defaults are the base file, and HA opts **up** into headroom (more processors, more replicas)
that the single-node profile deliberately withholds.

## 6. Failure-mode → mitigation map

| ADR failure mode | Root cause on single node | Mitigation (site) |
|---|---|---|
| 1. Probe death-spiral | CPU saturation makes healthy `/healthz` take >1s; kubelet kills, cold restart is slower | argocd-server/repo-server probes 5s (§2.2); Keycloak startup 90×10s + readiness 10s/6 (§3); Redis-HA 15s/5 (§2.3); no 1 s probe anywhere (guard tests); controller/scheduler leader-election 45s renew (§1) |
| 2. Pod-capacity ceiling | kubelet `maxPods: 110` < ~100-pod working set | `maxPods: 250` (§1) |
| 3. Sync stampede | ArgoCD full concurrency + unbounded kubectl saturates one apiserver | processors 8/16, kubectl.parallelism 4, 120 s reconciliation (§2.1); batched `enabled` gate (§4) |
| control-plane flap | etcd fsync spikes push apiserver writes past lease timeouts | `unsafe-no-fsync` + widened leader-election windows (§1) |
| webhook amplification | orphaned `ValidatingWebhookConfiguration` on a dead service degrades every write | ArgoCD prune on package disable via `resources-finalizer` (§4) |

## Testing

- **`platform/controllers/adharplatform/ha_test.go`** — `TestArgoCDHAManifestInvariants` /
  `TestGiteaHAManifestInvariants` guard that the HA variants exist, match the base chart version,
  carry PDBs + `replicas: 2|3`, keep the `oidc.config` block on both variants, and point Gitea-HA
  at the CNPG `gitea-db-rw` service with no chart-bundled PostgreSQL. `TestCNPGBootstrapManifests`
  checks `gitea-db.yaml` (`instances: 2`). `TestAppSetFileForProvider` pins local↔production
  appset selection.
- **`platform/controllers/adharplatform/parity_test.go`** — ApplicationSet/package parity (every
  wired element resolves to a real `manifestPath`), which keeps the 115-element list honest.
- **`stack_invariants_test.go`** — `TestNoProbeShipsAOneSecondTimeout` /
  `TestNoBootstrapProbeShipsAOneSecondTimeout`; **`datastores_test.go`** —
  `TestArgoCDReconciliationMatchesItsGeneratorValues` pins the Argo CD tuning keys.
- **e2e** (`make e2e`, `tests/e2e/bootstrap`) — the ultimate test of this ADR is that a full
  `adhar up` converges on a laptop without the cascades; the bootstrap suite runs that cycle.
- **Tests to add** — assertions on the Kind node values (`maxPods` ≥250, leader-election renew
  ≥45s), which no test pins yet.

## Code & file map

| Path | Responsibility |
|---|---|
| `platform/providers/kind/resources/kind.yaml.tmpl` | node tuning: `maxPods`, `unsafe-no-fsync`, leader-election windows, parallel image pulls |
| `hack/argocd/values.yaml` / `values-ha.yaml` | source-of-truth ArgoCD concurrency + probe + resource overrides (non-HA / HA) |
| `hack/argocd/generate-manifests.sh` | renders `values*.yaml` → embedded `install*.yaml` |
| `platform/controllers/adharplatform/resources/argocd/install.yaml` | embedded non-HA render (concurrency 8/16, 120 s reconciliation, server/repo-server probes 5s) |
| `platform/controllers/adharplatform/resources/argocd/install-ha.yaml` | embedded HA render (replicas/PDBs, concurrency 8/16, Redis-HA 15s probes) |
| `platform/controllers/adharplatform/argocd.go` | `ReconcileArgo` selects install vs install-ha by `EnableHAMode` |
| `platform/controllers/adharplatform/resources/gitea/{install,install-ha}.yaml`, `resources/cnpg/gitea-db.yaml` | Gitea non-HA (bundled PG) vs HA (CNPG `gitea-db`, PDBs) |
| `platform/stack/packages/security/keycloak/manifests/install.yaml.tmpl` | Keycloak startup/readiness/liveness probes on port 9000 |
| `platform/stack/adhar-appset-local.yaml` | `enabled` gate + `selector`, unlimited retry, prune-on-remove, ServerSideApply |
| `platform/stack/packages/CONFLICTS.md` | catalogue of shared-namespace / webhook-Service collisions the removal rule guards |
| `api/v1alpha1/adharplatform_types.go`, `platform/config/config.go` | `EnableHAMode` field + config plumbing |
| `platform/controllers/adharplatform/ha_test.go` | HA/appset invariants |
| `platform/controllers/adharplatform/{stack_invariants,datastores}_test.go` | probe-timeout guards; Argo CD tuning-key guard |

## Drift (as-built vs. ADR)

The ADR's Decision bullet on ArgoCD is where the prose and the shipped manifests diverge; the
*principle* holds but the numbers have moved (updated 2026-12-08):

1. **"repo-server and server probes widened to `timeoutSeconds: 15, failureThreshold: 5` (from
   `1s/3`)."** As built, both are widened to **`5s`** (argocd-server liveness `failureThreshold: 6`,
   the rest `3`). The literal `15s/5` values live only on the Redis-HA probes in `install-ha.yaml`.
2. **"controller concurrency capped (`operation.processors: 5`, `status.processors: 10`,
   `kubectl.parallelism.limit: 8`)."** Both renderings ship **8 / 16 / 4**. (An earlier version of
   this note recorded 4/8/4 non-HA and 10/20 HA.)
3. **"server-side diff enabled."** It is now: `controller.diff.server.side: "true"` (this note used
   to say it was absent).
4. **Reconciliation period** is not in the ADR at all, and turned out to be the biggest stampede
   lever: 120 s + 15 s jitter (ADR-0012 status note).
5. **Package counts.** The local appset wires **115 elements with 20 enabled** (84 in production).
6. **Keycloak** moved from 22.0.3 with an 8080 readiness probe to 26.8.2 with startup, readiness
   and liveness probes on the 9000 management port.

None of these weaken the ADR's thesis — the platform still owns critical-path tuning — but the
embedded manifests are the authority, and the guards in `stack_invariants_test.go` and `datastores_test.go` now hold the
values and their generator inputs together.
