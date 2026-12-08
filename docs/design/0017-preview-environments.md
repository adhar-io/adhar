# Low-Level Design — Ephemeral preview environments per pull request

Detailed design for [ADR-0017](../adr/0017-preview-environments.md). Preview environments are built entirely from machinery the platform already runs — the **ArgoCD ApplicationSet SCM-provider and Pull Request generators** (ADR-0004), the adhar-controlplane **Gitea** forge (ADR-0003), the shared **Cilium Gateway** (ADR-0002), **Kyverno** for guardrails and the paved-road **`app-ci`** pipeline for the image — with **no preview-specific controller**. This document is the as-built description of the `application/adhar-preview-environments` package (one org-wide ApplicationSet plus a guardrail policy), and specifies the still-🔜 pieces (vcluster-backed previews, a stale-open-PR reaper) as forward-looking design.

## 0. Context recap

"Does this change work?" should be answerable at a URL, not by a reviewer checking out the branch. ADR-0017 makes **the PR the lifecycle**: an open PR (opt-in via a `preview` label) materialises one ArgoCD `Application`; every push re-syncs it at the PR head; closing the PR prunes it. CI never creates or deletes environments — it only builds the image (the Tekton `app-ci` pipeline) for the PR head. The ADR is **largely built**: namespace-scoped previews with per-PR routing and quota guardrails ship as a gated platform package; vcluster-backed previews (ADR-0016) and a reaper for abandoned-but-open PRs are designed here but not wired.

## 1. Invariants

- **INV-1 — Forge is the source of truth.** Preview state is a pure function of `{repos in org adhar shipping preview/kustomization.yaml} × {open PRs labelled preview} × Git content at each PR head`. A dead CI job cannot leak an environment because CI never owns the lifecycle (ADR-0015 pillar 2: Git-only write path).
- **INV-2 — No new controller.** Every moving part is an existing installed component; a preview is "just another ArgoCD Application" reconciled by the ApplicationSet controller.
- **INV-3 — Opt-in twice.** Previews are opt-in *per repo* (the repo ships `preview/kustomization.yaml` on its default branch) and *per PR* (the `preview` label gates generation).
- **INV-4 — Guardrails are not hand-maintained per preview.** Every namespace labelled `adhar.io/preview: "true"` gets a ResourceQuota and LimitRange from one Kyverno `GeneratingPolicy`, and is governed by the same Kyverno pack as any other namespace.
- **INV-5 — Capacity is real.** N open previews × quota must fit the target cluster; on the local profile (ADR-0012) previews contend with the platform itself, which is why the package is off in the local core.

## 2. The shipped artifact — org-wide matrix ApplicationSet (`manifests/20-preview-appset.yaml`)

One ApplicationSet, `preview-environments` in `adhar-system` (sync-wave 5), covers every repository in the `adhar` Gitea org. The generator is a **matrix**: the Gitea `scmProvider` finds participating repos, the Gitea `pullRequest` generator finds their open labelled PRs, and the template materialises one Application per (repo, PR):

```yaml
apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata:
  name: preview-environments
  namespace: adhar-system
spec:
  goTemplate: true
  goTemplateOptions: ["missingkey=error"]
  syncPolicy: { preserveResourcesOnDeletion: false }
  generators:
    - matrix:
        generators:
          - scmProvider:
              gitea:
                owner: adhar
                api: http://gitea-http.adhar-system.svc.cluster.local:3000
                allBranches: false
                tokenRef: { secretName: gitea-credential, key: token }
              filters:
                - pathsExist: ["preview/kustomization.yaml"]   # opt-in per repo
          - pullRequest:
              requeueAfterSeconds: 60                          # poll bound on "push → preview updated"
              gitea:
                owner: adhar
                repo: "{{ .repository }}"
                api: http://gitea-http.adhar-system.svc.cluster.local:3000
                tokenRef: { secretName: gitea-credential, key: token }
                labels: [ preview ]                            # opt-in per PR
  template:
    metadata:
      name: "{{ .repository }}-pr-{{ .number }}"
      labels: { adhar.io/preview: "true", adhar.io/preview-repo: "{{ .repository }}", adhar.io/preview-pr: "{{ .number }}" }
      annotations:
        adhar.io/preview-url: "https://{{ .repository }}-pr-{{ .number }}.adhar.localtest.me:8443"
        adhar.io/preview-head-sha: "{{ .head_sha }}"
      finalizers: [ resources-finalizer.argocd.argoproj.io ]   # PR close → prune resources
    spec:
      project: default
      source:
        repoURL: "http://gitea-http.adhar-system.svc.cluster.local:3000/adhar/{{ .repository }}"
        targetRevision: "{{ .head_sha }}"       # deploy the PR head; every push updates
        path: preview
        kustomize:
          namespace: "preview-{{ .repository }}-{{ .number }}"
          images: [ "harbor-core.adhar-system.svc.cluster.local/library/{{ .repository }}:{{ .head_sha }}" ]
          patches:
            - target: { group: gateway.networking.k8s.io, kind: HTTPRoute }
              patch: |-
                - op: replace
                  path: /spec/hostnames
                  value: [ "{{ .repository }}-pr-{{ .number }}.adhar.localtest.me" ]
      destination:
        server: https://kubernetes.default.svc
        namespace: "preview-{{ .repository }}-{{ .number }}"
      syncPolicy:
        automated: { prune: true, selfHeal: true }
        managedNamespaceMetadata: { labels: { adhar.io/plane: preview, adhar.io/preview: "true" } }
        syncOptions: [ CreateNamespace=true, ServerSideApply=true, SkipDryRunOnMissingResource=true ]
        retry: { limit: 5, backoff: { duration: 10s, factor: 2, maxDuration: 3m } }
```

The literal `adhar.localtest.me` is rewritten to the cluster's real host when the stack is seeded into Gitea (`stageStack`), like every other package's hostnames. `goTemplateOptions: ["missingkey=error"]` fails loudly on a typo rather than emitting an empty name.

### 2.1 Why each field is what it is

| Field | Reason |
|---|---|
| `scmProvider` + `pathsExist: preview/kustomization.yaml` | one ApplicationSet for the whole org instead of one copied per repo; the overlay file is the opt-in marker *and* what reconciles the two repo layouts (`../manifests` for golden paths, `../deploy` for Console-scaffolded repos). `pathsExist` is evaluated on the default branch, so a PR that *adds* `preview/` does not preview itself |
| `api: http://gitea-http.adhar-system.svc.cluster.local:3000` | the adhar-controlplane Gitea HTTP Service (ADR-0003) — no external forge dependency, no external TLS, no per-repo credentials |
| `tokenRef.secretName: gitea-credential`, `key: token` | the platform's Gitea admin secret (`utils.GiteaAdminSecret = "gitea-credential"`, `adhar-system`) already carries an API token under `token`, populated idempotently by the `gitea-token-gen` Job in `resources/gitea/post-install.yaml` |
| `labels: [preview]` | opt-in per PR (INV-3); removing the label tears the preview down |
| `targetRevision: "{{ .head_sha }}"` + `kustomize.images` `:<head_sha>` | pins the deploy to the PR's head commit *and* to the image `app-ci` built from it (it pushes `:latest` and `:<sha>`), so a preview never silently shows `:latest` from main |
| `kustomize.patches` on `HTTPRoute` | one preview, one hostname — the per-PR routing the earlier copy-per-repo example lacked |
| `finalizers: [resources-finalizer.argocd.argoproj.io]` + `automated.prune` + `preserveResourcesOnDeletion: false` | closing the PR removes the generator element → Application is deleted → finalizer cascades prune of every synced resource, including the Namespace the overlay declares |
| `CreateNamespace=true` + `managedNamespaceMetadata` | removes the first-sync race and stamps `adhar.io/plane: preview` / `adhar.io/preview: "true"` — the labels the guardrail policy and the route-hostname policy key on |

### 2.2 Lifecycle as a state machine

```
repo ships preview/kustomization.yaml on main
PR opened + `preview` label     ──▶  matrix yields element {repository, number, head_sha}
        │                                     │
        │                                     ▼
        │                       Application <repo>-pr-<n>  (auto-sync)
        │                                     │  CreateNamespace=true → preview-<repo>-<n>
        │                                     │  Kyverno generates preview-quota + preview-limits
   push to PR ──▶ app-ci builds :<sha> ──▶ new head_sha ──▶ targetRevision + image change ──▶ re-sync
        │
   PR closed / merged / label removed  ──▶  element disappears  ──▶  Application deleted
                                     │
                                     ▼
                    resources-finalizer prunes ns + all resources
```

No `adhar` CLI verb and no CI step touches this transition — the `requeueAfterSeconds: 60` poll is the clock.

## 3. Isolation — tiered by blast radius

The ADR splits previews by what the PR changes:

- **Application PRs (common case) → namespace-scoped preview (built).** The `Application` targets a fresh namespace `preview-<repo>-<n>` on the management cluster. Guardrails come from `kyverno/10-preview-guardrails.yaml` — a Kyverno `GeneratingPolicy` `preview-namespace-guardrails` (its own ApplicationSet element, `adhar-preview-environments-kyverno`) that stamps every namespace labelled `adhar.io/preview: "true"` with `ResourceQuota/preview-quota` (requests 2 CPU / 4Gi, limits 4 CPU / 8Gi, 20 pods) and `LimitRange/preview-limits`; a `ClusterRole` aggregated to Kyverno's background controller lets it write them. Baseline PodSecurity and image/supply-chain admission come from the **Kyverno pack** that already guards every namespace, and the tenant route-hostname policy (`adhar-tenant-route-hostnames`) admits exactly `<repo>-pr-<n>.<domain>` in a `preview-<repo>-<n>` namespace labelled plane `preview`. Nothing preview-specific is maintained per repo (INV-4).

- **Cluster-scoped PRs (operators, CRDs, webhooks) → vcluster-backed preview (🔜).** A namespace cannot contain a CRD or a validating webhook, so these previews would target a disposable **vcluster** (ADR-0016) instead. Design: the PR carries a second label (e.g. `preview-vcluster`); a matching template requests a `Cluster` with provider `VCLUSTER` (the vcluster Composition, design 0016 §7) in `preview-<repo>-<n>`, registers it as an ArgoCD cluster, and points the Application's `destination.server` at it. All the pieces now exist; only the appset branch that provisions-then-targets is new.

## 4. Routing — injected per PR, over the shared Gateway

Each preview is reachable at `https://<repo>-pr-<n>.<domain>` on the shared **`adhar-gateway`** (ADR-0002, `namespace: adhar-system`). The Gateway's listeners set `allowedRoutes.namespaces.from: All` (`resources/gateway/gateway.yaml`), so an `HTTPRoute` in a `preview-*` namespace attaches with no per-namespace grant. TLS terminates at the Gateway with the platform certificate — previews are HTTPS from the first push. The hostname is a single label under the domain (not `pr-<n>.<app>.<domain>` as first designed), so the platform's `*.<domain>` wildcard certificate covers it and the tenant route-hostname policy can recognise it by shape.

The repo's overlay ships whatever `HTTPRoute` its manifests already carry; the ApplicationSet's kustomize patch replaces its `spec.hostnames` with the per-PR name, so no app-manifest cooperation with the PR number is needed. The URL is published on the Application as `adhar.io/preview-url`.

**Not behind SSO.** Every other package's oauth2-proxy front needs a Keycloak client per hostname; preview hostnames are born and destroyed with PRs, and provisioning/reaping a client per PR is exactly the preview operator ADR-0017 rejected. Previews are reachable only on the platform Gateway (locally `localhost:8443`; in cloud whatever fronts it), so they are unauthenticated-but-internal — synthetic data only.

## 5. Data — disposable and synthetic

Previews get ephemeral dependencies, never production data (ADR-0017). A preview overlay may request a per-preview PostgreSQL as a `Database` XR, which locally composes a CNPG cluster through `compositions/database/local-cnpg.yaml` and is pruned with the namespace. Secrets flow through **ESO** like everything else (ADR-0009); committing "harmless" preview credentials to Git is exactly the anti-pattern the ADR calls out (INV-1). Previews that need shared services consume the platform's dev-grade instances, not prod.

## 6. Push→preview latency and webhooks

The generator has two clocks:

- **Poll** — `requeueAfterSeconds: 60` bounds "push → preview updated" at ~1 min, plus the `app-ci` build of the PR head (its `pull_request` trigger builds any PR labelled `preview`; a PR build never writes back to main).
- **Webhook** — a Gitea webhook to ArgoCD's `/api/webhook` can collapse the delay, but note that Gitea reports repos under their public `ROOT_URL` while the generators address the adhar-controlplane `gitea-http` Service, the same host mismatch that keeps Gitea push webhooks from refreshing Applications today. Gitea/GitHub/GitLab are all supported PR-generator providers (ADR-0003), so the same pattern works against an external forge by swapping the generator blocks.

## 7. Milestones

- **M1 — namespace previews (shipped).** PR generator against Gitea, `gitea-credential` token, `preview` label gating, prune-on-close. The copy-per-repo `examples/preview-environments-appset.yaml` is now superseded and says so.
- **M2 — first-class routing + guardrails (shipped).** Per-PR `HTTPRoute` hostname via kustomize patch; quota/limits via the Kyverno `GeneratingPolicy` rather than an `Environment` XR per preview; image pinned to the PR head SHA. The golden-path skeletons ship `preview/kustomization.yaml`.
- **M3 — reaper (partly unnecessary, rest 🔜).** Closed-PR teardown is automatic (§2.2), so no reaper is needed for it. An abandoned-but-open PR keeps its preview; a stale-PR `CronOperation` (ADR-0005, modelled on `configuration/operations/backup-cronoperation.yaml`) is the place to reap those if a fleet needs it — not built.
- **M4 — vcluster-backed previews (🔜).** Second label + a template branch that requests a vcluster `Cluster` (design 0016 §7), registers it with ArgoCD, and targets the app Application at it.
- **M5 — `enabled`-gating per environment (shipped).** The package is two ApplicationSet elements (`adhar-preview-environments`, `adhar-preview-environments-kyverno`), enabled in production, off in the local core (`adhar stack enable adhar-preview-environments` turns it on).

## 8. Risks & failure modes

- **Capacity exhaustion** — N previews × quota can starve the cluster; on local, contention is with the platform itself (ADR-0012). Mitigation: `preview-quota` per preview + off-by-default locally; abandoned open PRs are still uncapped in count (M3).
- **Stale environments on a missed poll** — the 60 s poll re-lists PRs, so a missed event only delays teardown.
- **Leaked secrets in Git** — enforce ESO-only secret flow via Kyverno; never commit preview credentials (INV-1).
- **Unauthenticated URL** — previews are internal-only by network position, not by SSO (§4).
- **Image not yet built** — the Application resolves `:<head_sha>` before `app-ci` has pushed it; the pod sits in `ImagePullBackOff` until the build lands, then recovers.
- **`missingkey=error` template break** — a malformed generator field fails the whole ApplicationSet loudly (intended).

## 9. Testing

- **Existing coverage.** The generator machinery is ArgoCD's. The guardrail policy has Kyverno fixtures (`policy-tests/preview-guardrails/`, run by `make policy-test`); the route-hostname policy's preview rule has its own fixtures under `security/adhar-kyverno-policies`. `parity_test.go` keeps the two elements in step across profiles and environment configs. The Gitea token path (`gitea-credential.token`) is exercised by the `gitea-token-gen` Job under the bootstrap e2e (`tests/e2e/bootstrap`).
- **Tests to add.**
  - *Lint*: assert the preview ApplicationSet references `gitea-credential`/`token`, uses `missingkey=error`, carries `resources-finalizer.argocd.argoproj.io`, and stamps the two namespace labels the policies key on.
  - *e2e*: open a PR labelled `preview` against a seeded repo with `preview/`, assert `Application <repo>-pr-<n>`, namespace and `preview-quota` appear and become `Healthy`; push, assert re-sync at the new `head_sha`; close, assert the namespace is pruned.

## 10. Code & file map

| Path | Responsibility |
|---|---|
| `platform/stack/packages/application/adhar-preview-environments/manifests/20-preview-appset.yaml` | the org-wide matrix ApplicationSet (scmProvider × pullRequest) |
| `platform/stack/packages/application/adhar-preview-environments/kyverno/10-preview-guardrails.yaml` | `GeneratingPolicy` `preview-namespace-guardrails` → `preview-quota` + `preview-limits` |
| `platform/stack/packages/application/adhar-preview-environments/manifests/10-preview-guardrails.yaml` | Kyverno background-controller RBAC for the generated objects |
| `platform/stack/packages/application/adhar-preview-environments/policy-tests/preview-guardrails/` | Kyverno CLI fixtures |
| `platform/stack/adhar-appset-{local,production}.yaml` | elements `adhar-preview-environments` + `-kyverno` (off locally, on in production) |
| `platform/stack/packages/application/adhar-supply-chain/manifests/70-app-ci.yaml` | `pull_request` trigger: builds the head of any PR labelled `preview` as `:<sha>` |
| `platform/stack/packages/security/adhar-kyverno-policies/manifests/tenant-route-hostnames.yaml` | admits `<repo>-pr-<n>.<domain>` only in its preview namespace |
| `platform/utils/gitea.go` | `GiteaAdminSecret = "gitea-credential"` — the secret the generators' `tokenRef` reads |
| `platform/controllers/adharplatform/resources/gitea/post-install.yaml` | `gitea-token-gen` Job — ensures `gitea-credential` carries the `token` key |
| `platform/controllers/adharplatform/resources/gateway/{gateway.yaml,gateway-cloud.yaml}` | `adhar-gateway` listeners (`allowedRoutes.from: All`), cloud wildcard host `*.{{ .Host }}` |
| `platform/controlplane/configuration/compositions/database/local-cnpg.yaml` | `Database` → CNPG for an ephemeral per-preview PostgreSQL |
| `platform/controlplane/configuration/compositions/cluster/vcluster.yaml` | vcluster `Cluster` for cluster-scoped PRs (M4, ADR-0016) |
| `examples/preview-environments-appset.yaml` | superseded copy-per-repo example, kept with a pointer to the package |
| `docs/USER_GUIDE.md` §5 | user-facing preview workflow (add `preview/`, label the PR) |

## 11. Drift & notes (as-built vs. ADR)

- **One ApplicationSet per org, not per repo.** The ADR (and the first version of this design) had teams copy an ApplicationSet per repo; the package uses an `scmProvider` × `pullRequest` matrix over org `adhar`, and opting in is a file in the repo.
- **Namespace and Application names.** ADR text says `preview-pr-<number>`; as built the namespace is `preview-<repo>-<number>` and the Application `<repo>-pr-<number>` (repo-qualified — necessary when many repos preview into one cluster).
- **Hostname shape.** Designed as `pr-<n>.<app>.<domain>`; built as `<repo>-pr-<n>.<domain>`, which the wildcard certificate covers and the tenant route policy recognises.
- **Guardrails via Kyverno, not `Environment`.** The design planned an `Environment` XR per preview; the shipped guardrail is a Kyverno `GeneratingPolicy` keyed on the namespace label, which needs no per-preview object.
- **Repo owner is the `adhar` org.** The superseded example pointed at `gitea_admin`; the package reads org `adhar` (`globals.GiteaPlatformOrg`), where golden-path repos live. Repos in tenant organisations are not previewed.
- **No reaper for closed PRs by design.** The ADR lists a TTL reaper; prune-on-close made it unnecessary for closed PRs. Abandoned open PRs remain unreaped.
- **No SSO in front of previews** (§4) — a deliberate gap the ADR does not discuss.
- **vcluster previews are 🔜** — consistent with the ADR's "namespace-scoped previews first" status.
