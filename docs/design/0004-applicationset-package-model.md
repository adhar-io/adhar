# Low-Level Design — Single ApplicationSet with an enabled-gated package list

Detailed design for [ADR-0004](../adr/0004-applicationset-package-model.md). This is the authoritative as-built description of how every platform package reaches the cluster: one ArgoCD `ApplicationSet` per environment, whose list generator carries one element per package, gated by a `selector` on `enabled: "true"`. It maps the real appset files, the element schema, the pre-rendered-manifest convention, the provider-driven appset selection in the controller, the parity tests that stop the imperative/declarative boundary from drifting, and the day-2 toggle path.

## 0. Context recap

The stack ships 105 packages (each with an `adhar-package.yaml` contract) and wires them as 115 ApplicationSet elements; some packages contribute more than one element, e.g. a separate `-kyverno` or `-enforce` manifest path. ADR-0004 rejected one-Application-per-package (69 files of boilerplate), the Git directory generator ("everything in the repo deploys" — no gating), and app-of-apps (still per-package manifests) in favour of **one `ApplicationSet` with an explicit list generator**: each package is a single list element carrying `{name, enabled, namespace, category, manifestPath}`. A generator `selector` on `enabled: "true"` means *everything is wired, only enabled entries deploy* — which makes partial enablement (a single Kind node OOMs on the full set) first-class rather than an afterthought. Packages are **pre-rendered manifests** (`helm template` output), so ArgoCD syncs plain YAML and Git diffs are the exact cluster diff.

## 1. The element schema

Every generator element carries five string fields (`platform/stack/adhar-appset-local.yaml`), plus an optional sixth, `plane: "control"`, on the 11 elements (in each appset) that run control-plane services (ADR-0023). The template does not read `plane`; it marks which packages a data-plane split would keep on the control plane:

```yaml
- name: "cert-manager"
  enabled: "false"            # ← the gate; matched by the generator selector
  namespace: "adhar-system"   # per-element destination ns (ADR-0011 shared ns)
  category: "security"        # ai|security|data|observability|application|core|infrastructure
  manifestPath: "security/cert-manager/manifests"  # path within the packages repo
```

The Go struct that pins this contract is `appSetElement` in [`parity_test.go`](../../platform/controllers/adharplatform/parity_test.go):

```go
type appSetElement struct {
    Name         string `json:"name"`
    Enabled      string `json:"enabled"`        // string "true"/"false", not bool — ArgoCD list generators are string-only
    Namespace    string `json:"namespace"`
    Category     string `json:"category"`
    ManifestPath string `json:"manifestPath"`
}
```

`enabled` is a **string**, not a boolean: ArgoCD list-generator elements are `map[string]string`, and the selector matches label values, which are strings. `wiring(e)` (the same file) is the 4-tuple `{Name, Namespace, Category, ManifestPath}` — the package's *identity*, everything except enablement. Parity is defined over `wiring`; enablement is the only field allowed to differ across environments.

## 2. The ApplicationSet body (`adhar-appset-local.yaml`)

One `ApplicationSet` per environment, all in namespace `adhar-system`:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata: { name: helm-charts-local, namespace: adhar-system }
spec:
  generators:
    - list:
        elements: [ …115 package elements… ]
      selector:                 # ← the gate: only enabled: "true" elements template an Application
        matchLabels: { enabled: "true" }
  goTemplate: true
  goTemplateOptions: [ missingkey=error ]   # a typo'd/absent field fails the render, never renders empty
  template:
    metadata:
      finalizers: [ resources-finalizer.argocd.argoproj.io ]
      labels:
        adhar.io/package-name: "{{ .name }}"      # day-2 selector handle (§6)
        adhar.io/category: "{{ .category }}"
        environment: "local"
      name: "{{ .name }}"                          # Application name == package name
    spec:
      destination:
        namespace: "{{ .namespace }}"              # per-element; every element sets adhar-system
        server: https://kubernetes.default.svc
      project: default
      ignoreDifferences: [ …HTTPRoute status/defaults, ExternalSecret status, Deployment replicas,
                           CRD caBundle/status, storage-class pins on a few PVCs… ]
      sources:
        - path: "{{ .manifestPath }}"
          repoURL: http://gitea-http.adhar-system.svc.cluster.local:3000/adhar/packages
          targetRevision: main
      syncPolicy:
        automated: { prune: true, selfHeal: true }
        retry: { backoff: { duration: 5s, factor: 2, maxDuration: 30s }, limit: -1 }
        syncOptions: [ ServerSideApply=true, SkipDryRunOnMissingResource=true, RespectIgnoreDifferences=true ]
```

Salient points:

- **`selector` is a sibling of `list`, not nested inside it.** It filters the generated parameter set: elements whose `enabled` value isn't `"true"` never produce an Application. Wiring 115 elements but templating only the enabled subset is the whole mechanism.
- **`repoURL` is the adhar-controlplane Gitea** `adhar/packages` repo seeded during bootstrap ([ADR-0001 §6](0001-management-cluster-first.md)) — not an upstream chart repo. `path` is the element's `manifestPath`; `targetRevision: main`.
- **`namespace` is templated per-element**, and platform packages land in the shared `adhar-system` ([ADR-0011](../adr/0011-shared-platform-namespace.md)).
- **`selfHeal: true` + `prune: true`** — kubectl edits to a synced package are reverted; toggling must go through Git (that is the operational rule in [ADR-0014](../adr/0014-package-lifecycle-operations.md)).
- **`ServerSideApply=true` + `SkipDryRunOnMissingResource=true` + `RespectIgnoreDifferences=true`** on every Application, and **no** `CreateNamespace` (every element targets the existing `adhar-system`). The retry is **unlimited** (`limit: -1`; 5s×2 backoff capped at 30s locally, 20s in production). On a fresh cluster a package's CRs routinely precede the CRD another package installs, and a finite limit left them Failed forever. Combined with `SkipDryRunOnMissingResource`, valid resources apply at once and CRD-dependent ones retry. CNPG `Cluster`s in particular need server-side apply, or a sync drops the workload.

## 3. Pre-rendered manifests

Each package directory holds three things: `values.yaml`, `generate-manifests.sh`, and the checked-in `manifests/` the appset points at. The script is `helm template` piped to disk — e.g. [`security/cert-manager/generate-manifests.sh`](../../platform/stack/packages/security/cert-manager/generate-manifests.sh):

```bash
helm repo add jetstack https://charts.jetstack.io --force-update
helm template --namespace adhar-system cert-manager jetstack/cert-manager \
  -f values.yaml --version v1.20.2 --set crds.enabled=true >> manifests/install.yaml
```

78 of the packages carry a `generate-manifests.sh`. The consequence chain from ADR-0004: ArgoCD syncs **plain YAML** (no adhar-controlplane Helm evaluation, no chart-repo network dependency at sync time), Git diffs are the literal cluster diff (reviewable), and installs are reproducible. Version bumps mean re-running the script and committing the regenerated `manifests/` — a `⚠️` the ADR accepts as automatable in CI. Per-profile variants are handled by manifest sub-paths, e.g. `argo-workflows` points at `application/argo-workflows/manifests/platform`, and `adhar-supply-chain-policies` ships `manifests/audit` and `manifests/enforce` as two elements. A second convention sits beside plain YAML: files named `*.yaml.tmpl` are rendered by the CLI at seed time with the cluster's host, port suffix, email and DNS provider (`stageStack`), so no package hardcodes a domain. Argo CD still sees plain YAML.

## 4. The appset family (as-built: six files, ADR describes one)

The ADR describes "a single ApplicationSet per environment." As built there are **six** ApplicationSet/Application files under `platform/stack/`. The controller applies the profile file plus up to three companions per bootstrap:

| File | `metadata.name` | Generator | Selected by | Enabled |
|---|---|---|---|---|
| `adhar-appset-local.yaml` | `helm-charts-local` | `list` (115 elements) | `appSetFileForProvider` for `kind`/unset | 20 |
| `adhar-appset-production.yaml` | `helm-charts-production` | `list` (115 elements) | `appSetFileForProvider` for any cloud/on-prem provider | 84 |
| `adhar-appset-source.yaml` | Application `adhar-platform-applicationset` | — (syncs `applicationset.yaml` from the packages repo) | always applied (§5) | — |
| `adhar-appset-workload.yaml` | `adhar-workload-clusters` | `matrix` (clusters × list), two generators | always applied if present (§5) | thin agent set |
| `adhar-services-appset.yaml` | service adopter | Gitea SCM generator (repos carrying `.adhar/app.yaml`) | always applied if present | — |
| `adhar-appset-gitops.yaml` | `helm-charts-gitops` | `list` (92 elements) | **not** applied by the controller | 69 |

`local` and `production` are the parity-locked pair: identical 115-element wiring, differing **only** in the `enabled` field (local enables 20; production enables 84). Production leaves off conflict exclusions (`vault` vs `openbao`, `cosign` vs `buildpack`, `minio`), heavy opt-in services and the local-only `adhar-local-budget`. The `namespace` on every element in both is `adhar-system`.

`adhar-appset-gitops.yaml` is the odd one out — see Drift (§8). It now sets `adhar-system` on all 92 of its elements, but it wires fewer packages than the profile pair. It is referenced only as the input to `adhar gitops resolve` ([`cmd/gitops/resolve.go`](../../cmd/gitops/resolve.go), [`platform/stack/gitops_resolver.go`](../../platform/stack/gitops_resolver.go)), not by the reconcile path.

`adhar-appset-workload.yaml` uses a **matrix** generator (`clusters × list`) with `packageName` (not `name`) elements, still enabled-gated by a sibling `selector` — the same ADR-0004 shape projected onto every ArgoCD-registered workload cluster (roadmap P2.2). Its two generators (physical clusters and vcluster planes) carry a thin agent set: `metrics-server` (not on vcluster planes), `kyverno`, `kyverno-policies`, `alloy`, `external-secrets`.

## 5. Provider-driven selection & apply (`controller.go`)

The appset is applied during the GitOps-seeding step of the `AdharPlatform` reconcile, after Gitea is populated and ArgoCD repo auth is in place ([`controller.go`](../../platform/controllers/adharplatform/controller.go) `applyPlatformStack`):

```go
appSetFile := appSetFileForProvider(resource.Spec.Provider)
appSetBytes, _ := os.ReadFile(filepath.Join(r.StackDir, appSetFile))
appSetBytes = withAppSetToggles(appSetBytes, AIAppSetToggles(r.Config))   // config-decided flags (adhar-models)
exists, _ := r.platformAppSetExists(ctx, appSetBytes)
if !exists {                                 // created once; afterwards Git owns it
    r.applyManifestNoOwner(ctx, appSetBytes, resource, "Platform stack ApplicationSet")
}
r.applyManifestNoOwner(ctx, sourceBytes, resource, "Platform ApplicationSet source") // adhar-appset-source.yaml
```

```go
// controller.go — Kind (and unset) ⇒ curated local core; everything else ⇒ production.
func appSetFileForProvider(provider v1alpha1.EnvironmentProvider) string {
    if provider == v1alpha1.ProviderKind || provider == "" {
        return "adhar-appset-local.yaml"
    }
    return "adhar-appset-production.yaml"
}
```

The platform ApplicationSet is SSA-applied (`FieldManager="adhar"`, `ForceOwnership`) **only when it does not exist yet**. Re-applying the CLI's file on every pass used to force each `enabled` flag back to the checkout, re-creating packages the console's Marketplace had disabled. Seeding also commits the profile's ApplicationSet to the packages repo as `applicationset.yaml` (`InjectMergedPlatformAppSet`, which keeps Marketplace toggles already committed there). The `adhar-platform-applicationset` Application (`adhar-appset-source.yaml`: self-heal, `prune: false`, no finalizer) keeps the live object equal to that copy. A Marketplace toggle is therefore one commit. Then the workload appset is applied best-effort if the file exists. It generates zero Applications until a workload cluster registers, so applying it unconditionally on a single-cluster platform is harmless. `adhar-services-appset.yaml` follows the same rule:

```go
workloadAppSetPath := filepath.Join(r.StackDir, "adhar-appset-workload.yaml")
if workloadBytes, err := os.ReadFile(workloadAppSetPath); err == nil {
    r.applyManifestNoOwner(ctx, workloadBytes, resource, "Workload cluster ApplicationSet")
} else if !os.IsNotExist(err) { return fmt.Errorf(...) }
```

`r.StackDir` is the absolute path of the stack on the bootstrapping CLI host: `--stack-dir`, `$ADHAR_STACK_DIR`, or by default the stack embedded in the binary (`platform/stack/embed.go`), extracted to the user cache and verified. This is a CLI-bootstrap capability (the adhar-controlplane manager runs with an empty `StackDir`). Once applied, the controller stops writing workloads — ArgoCD reconciles the 20 (local) or 84 (production) enabled Applications from the seeded Gitea repo. This is the imperative→declarative boundary.

## 6. Day-2 toggling & the environment configs

The `template.metadata.labels` (`adhar.io/package-name`, `adhar.io/category`, `environment`) are stamped onto every generated Application so day-2 tooling can select by package. Runtime enable/disable **changes one `enabled` line in Git** rather than re-applying the whole file, because `selfHeal: true` reverts any live kubectl edit. There are two writers. The console's Marketplace commits to `applicationset.yaml` in the Gitea packages repo, and annotates the owning Application `argocd.argoproj.io/refresh` so it syncs in seconds. `adhar stack enable|disable` edits a stack directory (`SetEnabled` changes one line and keeps every comment; companions such as `volcano` + `adhar-batch-volcano` are switched together), and `adhar upgrade` pushes it. The embedded stack is read-only, so the CLI points at `adhar stack export <dir>` plus `ADHAR_STACK_DIR`. `adhar upgrade` labels Marketplace commits in its diff, since pushing a local stack would revert them. The operational rules (wave-by-wave enablement, verification, removal) live in [ADR-0014](../adr/0014-package-lifecycle-operations.md).

Each environment additionally carries the **same package schema** in `environments/<env>/config.yaml` under a top-level `packages:` list (`local` and `prod`, which pair with the local and production profiles, plus `dev` and `test`). This is the per-environment enablement source of record; `environments/local/config.yaml` mirrors `adhar-appset-local.yaml` element-for-element and says so in its header comment ("Regenerate from the appset when it changes; the parity tests enforce the match").

## 7. Testing — parity is the load-bearing invariant

[`parity_test.go`](../../platform/controllers/adharplatform/parity_test.go) is the guard that keeps the explicit list honest (pillar 4, [ADR-0015](../adr/0015-idp-critical-pillars.md)):

**`TestLocalProductionAppSetParity`** — loads both appsets' generator elements and asserts:

- The `wiring` sets are **equal** in both directions — a package wired locally but absent from production (or vice versa) fails. Same names, namespaces, categories, manifest paths.
- Every package `enabled` locally is also `enabled` in production — the curated local core is a strict **subset** of production, never a divergence. The one exception is `adhar-local-budget` (caps CPU requests so the platform schedules on one Kind node), which exists only because the local cluster is a single small node.
- Every `enabled: "true"` element has a real manifests directory on disk (`os.Stat` of `stack/packages/<manifestPath>`).

**`TestEnvironmentConfigsMatchAppSets`** — for `{local → adhar-appset-local.yaml, prod → adhar-appset-production.yaml}`, asserts the `environments/<env>/config.yaml` `packages:` list matches the appset element-for-element, *including* the `enabled` value (`want[wiring]==enabled`), and that the counts are equal (`appset wires N, config lists N`).

Both tests parse YAML directly (`sigs.k8s.io/yaml`) with no cluster — they run under plain `go test`. They cover only `local` + `production`; the `workload` and `gitops` appsets are **not** parity-tested (§8). Broader coverage: `TestAppSetFileForProvider` (in the controller suite) locks the provider→appset selection; `cmd/stack` tests pin the one-line toggle, companion switching (`TestTheShippedProfilesKeepCompanionsInStep`) and the embedded-stack refusal; the e2e bootstrap (`make e2e`) applies the local appset live and verifies the enabled Applications reach `Synced/Healthy`.

## 8. Drift & notes (as-built vs. ADR / CLAUDE.md)

- **Counts.** ADR-0004 says "69 packages wired"; as of v0.1.82 the appsets wire **115** elements each over **105** packages. Local enables **20**: `external-secrets, argo-rollout, buildpack, adhar-batch, cert-manager, cnpg, kyverno, keycloak, tekton, adhar-console, harbor, nexus, adhar-supply-chain, adhar-local-budget, adhar-supply-chain-kyverno, adhar-libraries, kargo, rustfs, metrics-server, kube-prometheus` (`temporal` and `valkey` became opt-in locally on 2026-12-08). Production enables **84**. Treat the ADR's numbers as illustrative, not current.
- **Undocumented appsets.** The ADR frames "one ApplicationSet per environment"; the repo has six files. `adhar-appset-workload.yaml` (matrix, thin agent), `adhar-services-appset.yaml` (service adopter), `adhar-appset-source.yaml` (the GitOps owner of the platform ApplicationSet) and `adhar-appset-gitops.yaml` are additive to the model.
- **The ApplicationSet is itself under GitOps.** The ADR has the controller apply the file. As built, the controller only *creates* it, and from then on Git (`packages/applicationset.yaml`) is its source. That is what lets the console's Marketplace toggle packages with a commit.
- **`adhar-appset-gitops.yaml` is stale.** Its namespaces were brought into `adhar-system` (it no longer contradicts ADR-0011), but it wires 92 elements against the profile pair's 115, still labels `environment: "local"` in its template, and keeps `CreateNamespace=true` and a finite `limit: 30` retry. It is unreferenced by the controller (only `adhar gitops resolve` and `platform/stack/gitops_resolver.go`) and is neither parity-tested nor applied — effectively an unmaintained variant that has drifted from the local/production pair.
- **Production is a curated profile, not "everything."** `adhar-appset-production.yaml` disables 31 of 115 elements, each with an inline reason comment: CONFLICTS.md exclusions, opt-in heavy services (`open-metadata`, `mlflow`, `kubeflow`, `jupyterhub`, `n8n`, `spark-operator`, `llm-d`, …) and `adhar-local-budget`.
- **Retry budgets differ by file** (not called out in the ADR): local and production retry without limit (`limit: -1`; backoff capped at 30s and 20s); gitops `limit: 30`/`maxDuration: 20s`; workload `limit: -1`/`maxDuration: 5m`.

## 9. Code & file map

| Path | Responsibility |
|---|---|
| `platform/stack/adhar-appset-local.yaml` | `helm-charts-local` — 115 wired, 20 enabled; created for `kind`/unset |
| `platform/stack/adhar-appset-production.yaml` | `helm-charts-production` — 115 wired, 84 enabled; created for cloud/on-prem |
| `platform/stack/adhar-appset-source.yaml` | Application `adhar-platform-applicationset` — keeps the live ApplicationSet equal to `packages/applicationset.yaml` |
| `platform/stack/adhar-services-appset.yaml` | service adopter — syncs each org repo's `.adhar/` descriptor |
| `platform/stack/embed.go` | embeds packages, environments and the ApplicationSets into the binary |
| `platform/stack/adhar-appset-workload.yaml` | `adhar-workload-clusters` — matrix (clusters × thin agent list), roadmap P2.2 |
| `platform/stack/adhar-appset-gitops.yaml` | `helm-charts-gitops` — stale 92-element variant; input to `adhar gitops resolve` only |
| `platform/stack/packages/<category>/<pkg>/{values.yaml,generate-manifests.sh,manifests/}` | one directory per package: chart values, the `helm template` renderer, and the checked-in rendered YAML the appset syncs |
| `platform/stack/packages/CONFLICTS.md` | shared-namespace object/env-var collisions → the mutual-exclusion rationale behind `enabled: false` |
| `platform/stack/environments/<env>/config.yaml` | per-environment `packages:` list — the enablement source of record, parity-checked against the appset |
| `platform/controllers/adharplatform/controller.go` | `applyPlatformStack` (creates the selected appset if missing; applies the source Application, workload and services appsets), `appSetFileForProvider`, `InjectMergedPlatformAppSet` |
| `cmd/stack/` | `adhar stack` list, status, describe, enable, disable, sync, conflicts, verify, export |
| `platform/controllers/adharplatform/parity_test.go` | `appSetElement`, `wiring`, `TestLocalProductionAppSetParity`, `TestEnvironmentConfigsMatchAppSets` |
| `platform/controllers/adharplatform/helpers.go` | `applyManifest` — SSA (`FieldManager="adhar"`, `ForceOwnership`) used to apply the appset idempotently |
| `cmd/gitops/resolve.go` | `adhar gitops resolve` — resolves `adhar://` refs in appset manifests (uses the gitops appset as its example) |
