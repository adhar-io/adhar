# Low-Level Design — Single shared platform namespace (`adhar-system`)

Detailed design for [ADR-0011](../adr/0011-shared-platform-namespace.md). This is the authoritative as-built description of how every platform package lands in one namespace: the constant and its creation, the per-element ApplicationSet destination that keeps an escape hatch, the two collision failure-classes that sharing a namespace turns into platform invariants, the mitigations wired into the stack (`enableServiceLinks: false`, no vendored `Namespace`, PodSecurity posture), and the parity test that pins it all.

## 0. Context recap

Upstream charts default to a namespace-per-package layout (`cert-manager`, `harbor`, `monitoring`, …). ADR-0011 rejects that for *platform* components: fragmenting ~30 namespaces spreads credentials/RBAC/NetworkPolicies/troubleshooting across `kubectl get -A` archaeology, and every cross-package reference (Grafana→Loki, ArgoCD→Gitea, oauth2-proxy→Keycloak) becomes a fully-qualified cross-namespace name that breaks whenever one side moves. The decision: **all platform packages deploy into `adhar-system`, the same namespace as the bootstrap foundation**, with a per-element opt-out for genuinely incompatible packages. Tenant/app workloads still get their own namespaces (that boundary is the concern of the control-/data-plane split, [ADR-0023](../adr/0023-control-dataplane-separation.md)).

## 1. Invariants

- **INV-1** There is exactly one platform namespace, named by one constant: `globals.AdharSystemNamespace = "adhar-system"` ([globals/project.go](../../globals/project.go)). Bootstrap foundation and GitOps packages share it.
- **INV-2** The namespace a package targets is **data**, not hardcoded — the ApplicationSet destination is `namespace: "{{ .namespace }}"`, per list element. A package can opt out of the shared namespace by carrying a different value.
- **INV-3** A shared namespace is only safe under two hygiene rules that become platform invariants: **no two enabled packages define the same `kind/name`** (object-name collisions), and **any component that reads config from env sets `enableServiceLinks: false`** (service-link collisions). Both are audited by the scan in [CONFLICTS.md](../../platform/stack/packages/CONFLICTS.md).
- **INV-4** No package ever ships `Namespace/adhar-system` — pruning it would delete the platform. (A few packages do ship a namespace of their OWN — Knative, Kargo, the CI sandbox; §3.)
- **INV-5** PodSecurity on `adhar-system` is **baseline, not restricted** — eBPF/system packages (Cilium, Falco, Tetragon) need privileged pods.
- **INV-6** `adhar-system` carries `adhar.io/plane: control` (ADR-0023), stamped by the controller, not by Argo CD.

## 2. The namespace constant and where it is created

`adhar-system` is a compile-time constant, referenced ~everywhere the controller talks to the cluster:

```go
// globals/project.go
AdharSystemNamespace string = "adhar-system"
```

It is created imperatively during bootstrap, before any manifest is applied, by `k8s.EnsureNamespace` ([platform/k8s/client.go](../../platform/k8s/client.go)) — a get-or-create with no PodSecurity labels, invoked from the Kind TLS setup path ([platform/providers/kind/tls.go](../../platform/providers/kind/tls.go)) and the edge-certificate path ([platform/domain/edgecert.go](../../platform/domain/edgecert.go)) so the platform cert and ArgoCD TLS secrets have a home. On every reconcile, `ReconcilePlatformNamespace` ([controller.go](../../platform/controllers/adharplatform/controller.go)) create-or-updates `adhar-system` and stamps `adhar.io/plane: control`. The `AdharPlatform` CR itself is created **in** `adhar-system` (`Namespace: globals.AdharSystemNamespace`, [cmd/up/bootstrap.go](../../cmd/up/bootstrap.go); the local path targets the same via `types.NamespacedName{Name: name, Namespace: globals.AdharSystemNamespace}` in [cmd/up/local.go](../../cmd/up/local.go)). Every embedded foundation manifest hardcodes `namespace: adhar-system` (e.g. `resources/gitea/install.yaml`, `resources/argocd/install.yaml`), and readiness/health probes list Deployments in it (`gitea`, `argo-cd-argocd-server`, `crossplane` — `isPlatformAlreadyDeployed`, [controller.go](../../platform/controllers/adharplatform/controller.go)).

> **Resolved — the vestigial project namespace.** An earlier version of this note described `ReconcileProjectNamespace` creating an unused `adhar-<CR-name>` namespace via `globals.GetProjectNamespace`. Both are gone; the reconciler is now `ReconcilePlatformNamespace` and acts on `adhar-system` only.

## 3. Per-element destination and the one escape hatch (`adhar-appset-local.yaml`)

The ApplicationSet is a `list` generator: one element per package, each carrying its own `namespace`. The template's destination reads that field rather than pinning a literal, which is what preserves INV-2:

```yaml
# platform/stack/adhar-appset-local.yaml (template.spec.destination)
destination:
  # Per-element so a package that cannot share adhar-system can opt out.
  # Platform packages use adhar-system (ADR-0011).
  namespace: "{{ .namespace }}"
  server: https://kubernetes.default.svc
syncOptions:
  - ServerSideApply=true      # NOT CreateNamespace (see below)
```

Of the 115 wired elements, **all set `namespace: "adhar-system"`** in both `adhar-appset-local.yaml` and `adhar-appset-production.yaml` — including `buildpack` (kpack), which joined on 2026-09-19.

**`CreateNamespace=true` was removed.** Every element targets `adhar-system`, which exists before any app syncs, so the option could create nothing; it only added the namespace to each sync's wave 0 and made the sync wait on its health. Argo CD does not manage that namespace (it was created imperatively, no managedFields), so the health never resolved: on 2026-10-14 ten Applications sat at `waiting for healthy state of /Namespace/adhar-system`. Enablement is orthogonal to placement — the generator `selector: matchLabels.enabled: "true"` filters which of the 115 elements deploy (20 locally, 84 in production); the namespace field is unaffected.

**Namespaces some packages own.** A few components still need their own namespace, which the package ships as a `kind: Namespace`: Knative Serving/Eventing (`knative-serving`, `knative-eventing` — their `config-*` ConfigMaps collide with Tekton's by fixed name), Kargo (`kargo-shared-resources`, `kargo-system-resources`) and the supply chain's `adhar-ci-sandbox` (Testcontainers; every other organisation's `adhar-ci-sandbox-<org>` is composed by its Organisation). CoreDNS stays in `kube-system` (relocating it took cluster DNS down). Tenant namespaces are composed by the ADR-0026 hierarchy, not by packages.

## 4. Failure class 1 — object-name collisions

Two enabled packages defining the same `kind/name` in `adhar-system` each get an ArgoCD Application claiming ownership; they flap OutOfSync↔Synced and overwrite each other every sync. The known pairs and how each was resolved ([CONFLICTS.md](../../platform/stack/packages/CONFLICTS.md)):

| Object | Packages | Resolution |
|---|---|---|
| `ConfigMap/config-logging`, `config-observability` | knative, tekton (and kpack) | Knative runs in its own namespaces; kpack's copies are renamed `buildpack-config-*` by its generator |
| `Secret/webhook-certs` | cosign, tekton | tekton reads the name from `WEBHOOK_SECRET_NAME`; its generator renames it `tekton-webhook-certs` |
| `Secret/webhook-certs` | cosign, buildpack (kpack) | both binaries hard-code the name; **cosign is disabled** (`stability: beta`) and kpack lives in `adhar-system`. Image signatures are enforced by a Kyverno `ImageValidatingPolicy` instead |
| workflow-controller objects + `argoproj.io` CRDs | kubeflow / litmus vs. argo-workflows | kubeflow's generator strips its bundled controller; Litmus's bundled one is refused by Kyverno policy |
| `ClusterSecretStore/vault`, `Service/vault` | openbao, vault | mutually exclusive — exactly one backend enabled |
| `ServiceAccount/minio-sa` | mimir, minio | minio is disabled in every profile |

Where renaming is impossible (a name compiled into a binary), the invariant is: treat the pair as **mutually exclusive** in one namespace.

## 5. Failure class 2 — service-link env collisions

Kubernetes injects `<SERVICE_NAME>_PORT=tcp://…` env vars into every pod for every Service in the same namespace. With one shared namespace, a generically-named Service can hijack an unrelated component whose flag parser reads env of that shape. This is not hypothetical:

> cosign's policy-controller ships `Service/webhook`, injecting `WEBHOOK_PORT=tcp://<ip>:443` into every pod in `adhar-system`. Crossplane parses `WEBHOOK_PORT` as its `--webhook-port` flag and crashloops with `expected a valid 64 bit int`.

The fix is disabling service links on every component that reads config from env — carried directly in the bootstrap manifests:

```yaml
# platform/controllers/adharplatform/resources/crossplane/install.yaml
# Platform components share the adhar-system namespace, so kube injects a
# <SVC>_PORT env var for every Service in it. cosign's policy-controller
# ships a Service named "webhook", yielding WEBHOOK_PORT=tcp://<ip>:443 —
# which crossplane parses as its own --webhook-port flag and fails to start.
enableServiceLinks: false
```

`enableServiceLinks: false` appears across ~57 stack packages plus the embedded crossplane (`install.yaml` + `install-ha.yaml`, re-applied by `hack/crossplane/generate-manifests.sh` after every render) and gitea foundation manifests; the Crossplane `default` `DeploymentRuntimeConfig` sets it for provider and function pods too. Generically-named Services are standing hazards: `webhook` (cosign when enabled, buildpack), `controller` (buildpack), `proxy` (jupyterhub). The CONFLICTS.md instance that actually bit was Litmus's graphql server parsing cosign's `WEBHOOK_PORT` as an integer. The standing ADR-0011 rule: **any component that parses `*_PORT`-shaped env must set `enableServiceLinks: false`** — service links are almost never used, and disabling them erases the whole failure class.

## 6. Package-author rules (enforced by review + scan)

1. **Never ship a `kind: Namespace`.** An app tracking `Namespace/adhar-system` deletes the platform namespace on prune (INV-4); a vendored Namespace carrying `pod-security.kubernetes.io/enforce: restricted` would block pod creation platform-wide.
2. **Namespace references hide in env values and CLI flags**, not just `namespace:` fields. A stale `OPERATOR_NAMESPACE: trivy-system` survived the consolidation sweep and crashlooped trivy-operator. When importing a chart, grep for `value: <name>-system` and `--*namespace=`, not only `namespace:`.
3. **Run the collision scan before enabling a package** — the Python one-liner at the bottom of [CONFLICTS.md](../../platform/stack/packages/CONFLICTS.md) walks `*/*/manifests/*.yaml`, groups by `(kind, name)` for Service/Deployment/StatefulSet/DaemonSet/ConfigMap/Secret/ServiceAccount, and prints any `(kind,name)` owned by >1 package.

## 7. PodSecurity posture

`adhar-system` is created with **no** `pod-security.kubernetes.io/*` labels (`EnsureNamespace`, §2; `ReconcilePlatformNamespace` adds only `adhar.io/plane`), which leaves the cluster default. It must remain **baseline** and never be tightened to `restricted`: the platform runs privileged, host-networked, eBPF-based system components (Cilium, and optionally Falco/Tetragon) that a `restricted` policy rejects — enforcement on the shared namespace must be a deliberate, baseline choice (ADR-0011 consequence ⚠️). This is the trade-off of consolidation: one namespace cannot carry the strict PSA level a per-app namespace could, so isolation between platform packages drops to **label/NetworkPolicy** granularity — accepted because these are *platform* components under one operator.

## 8. What consolidation buys — short, stable cross-package names

Every cross-package reference resolves to a local Service name that survives refactors, instead of an N² web of fully-qualified cross-namespace DNS:

| Consumer → producer | Reference used |
|---|---|
| ArgoCD → Gitea (repo URL) | `http://gitea-http.adhar-system.svc.cluster.local:3000/adhar/packages` (appset `sources[].repoURL`) |
| Grafana → Loki / Mimir / Tempo | in-namespace Service names (`loki`, `mimir`, `tempo`) |
| oauth2-proxy / apps → Keycloak | `keycloak:8080` adhar-controlplane; external issuer via HTTPRoute for browser flows |

One RBAC boundary, one ResourceQuota target, one backup label selector, and one `kubectl get pods -n adhar-system` answers "what is the platform running." The `adhar.io/*` label set (`adhar.io/package-name`, `adhar.io/category`, plus `environment`) stamped by the ApplicationSet template gives the intra-namespace selectors that replace the lost namespace boundary.

## 9. Relation to the plane split (ADR-0023)

ADR-0011 collapses *platform* packages into one namespace on **one** cluster. ADR-0023 layers the next boundary on top: `adhar-system` becomes the **control plane** (fleet/platform services), while **application** workloads move off it onto data planes (vcluster locally, provisioned clusters in production). The two are complementary, not contradictory — 0011 says "platform components share a namespace"; 0023 says "app workloads don't run in that namespace at all." The `adhar.io/plane` labels (`control` on `adhar-system`; `workload`, `ci`, `preview` and `data` elsewhere, audited by `require-namespace-plane-label`) and the control-plane Kyverno policy from [design/0023](0023-control-dataplane-separation.md) are the mechanism that keeps app workloads *out* of the shared `adhar-system`, which is what lets the baseline-PSA, low-isolation trade-off of §7 stay acceptable.

## Testing

- **Parity — namespace is part of the wiring identity** (`parity_test.go`, [platform/controllers/adharplatform/parity_test.go](../../platform/controllers/adharplatform/parity_test.go)): `wiring(e) = {Name, Namespace, Category, ManifestPath}`. `TestLocalProductionAppSetParity` asserts local and production ApplicationSets wire the **identical** package set including the `namespace` field, and no package can silently drift to a different namespace in one environment. `TestEnvironmentConfigsMatchAppSets` mirrors the same tuple against the per-env `config.yaml` package lists.
- **Collision scan** (manual/CI, [CONFLICTS.md](../../platform/stack/packages/CONFLICTS.md)): the Python scan enumerates `(kind,name)` owned by >1 package; a non-empty result is a merge blocker for the affected pair.
- **E2E** (`tests/e2e/bootstrap`, `make e2e`): a full `adhar up` brings the whole enabled core up in `adhar-system` and verifies foundation + GitOps health — the practical proof that the 20 locally enabled co-tenant packages coexist without object/service-link clashes.

## Code & file map

| Path | Responsibility |
|---|---|
| `globals/project.go` | `AdharSystemNamespace = "adhar-system"` constant |
| `platform/k8s/client.go` | `EnsureNamespace` — get-or-create of `adhar-system` at bootstrap (no PSA labels) |
| `platform/providers/kind/tls.go` | calls `EnsureNamespace(adhar-system)` before writing cert/TLS secrets |
| `cmd/up/{bootstrap,local}.go` | creates the `AdharPlatform` CR **in** `adhar-system` |
| `platform/controllers/adharplatform/controller.go` | `adhar-system`-scoped health/list checks; `ReconcilePlatformNamespace` (create-or-update + `adhar.io/plane: control`) |
| `platform/controllers/adharplatform/resources/{gitea,argocd,crossplane,cnpg}/*.yaml` | embedded foundation, all pinned to `namespace: adhar-system`; crossplane/gitea set `enableServiceLinks: false` |
| `platform/stack/adhar-appset-local.yaml` / `-production.yaml` | per-element `namespace` destination (no `CreateNamespace`); all 115 elements set `adhar-system` |
| `platform/stack/packages/CONFLICTS.md` | the two failure classes, the unrenamable-pair table, package-author rules, the collision scan |
| `platform/stack/packages/**/manifests/*.yaml` | ~57 packages set `enableServiceLinks: false`; only knative, kargo and adhar-supply-chain ship a `kind: Namespace` (their own) |

## Drift & notes (2026-12-08)

- **buildpack is no longer an exception** (ADR-0011 amendment). Two stale texts still say it is: the comment above the `buildpack` element in both ApplicationSets ("the ONE package outside adhar-system", "ArgoCD creates (CreateNamespace=true)") and the first `Secret/webhook-certs` row of `CONFLICTS.md` ("kept in its own `kpack-system` namespace").
- **`CreateNamespace=true` is gone** (§3); this doc previously showed it in the template.
- **INV-4 narrowed**: packages may ship their own namespaces, never `adhar-system`.
| `platform/controllers/adharplatform/parity_test.go` | namespace is part of the parity `wiring` tuple; both appsets must agree |
