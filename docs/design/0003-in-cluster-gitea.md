# Low-Level Design — Self-hosted adhar-controlplane Gitea as the platform source of truth

Detailed design for [ADR-0003](../adr/0003-in-cluster-gitea.md). This is the authoritative as-built description of how Adhar ships **Gitea inside the cluster** as the GitOps system of record: the embedded install/post-install manifests, the bootstrap reconciler that installs it, the CLI-driven repository seeding (org → repos → `git push`), the ArgoCD↔Gitea wiring, SSO/team mapping, and password rotation. Every path and symbol below resolves in the current tree.

## 0. Context recap

GitOps needs a Git server, and the bootstrap cannot depend on an external SaaS or customer forge — those break the "one command, offline, no accounts" promise and would require credentials that don't exist yet. ADR-0003 ships **Gitea adhar-controlplane** as part of the bootstrap foundation: the controller installs it, waits for API readiness, creates the `environments`/`packages` repos, force-pushes `platform/stack/` into them, and wires ArgoCD to sync from it. Gitea is the platform's system of record; developers may still use GitHub/GitLab/Bitbucket as first-class `GitRepository` providers and mirror content, but the adhar-controlplane copy is what ArgoCD reconciles.

## 1. Invariants

- **INV-1** Gitea is the **last** step of the ordered foundation (`Gateway API CRDs → Cilium → Gateway → [CNPG, HA] → ArgoCD → Gitea`), after the data path and ArgoCD, before the GitOps handoff. Crossplane is reconciled separately, after the ApplicationSet.
- **INV-2** The install is **embedded** (`//go:embed resources/gitea`) — offline-capable, no chart fetched at runtime; applied via Server-Side Apply with `FieldManager = "adhar"`, `ForceOwnership`.
- **INV-3** Repository **seeding is a CLI-bootstrap-only capability**: it shells out to `kubectl exec`/`kubectl cp` against the `gitea` pod and requires `r.StackDir != ""`. The adhar-controlplane manager runs with an empty `StackDir` and only reconciles an already-seeded platform.
- **INV-4** All Gitea state lives in namespace **`adhar-system`** (not a dedicated `gitea` namespace); the admin credential Secret `gitea-credential` lives there too.
- **INV-5** Every seeding API call is **idempotent**: org/team creation tolerates 409/422, repo creation tolerates 409, population is a `git push -f`. Re-runs adopt existing state.

## 2. Reconciler — install (`gitea.go`)

[`platform/controllers/adharplatform/gitea.go`](../../platform/controllers/adharplatform/gitea.go) embeds the manifest tree and runs a two-manifest install:

```go
//go:embed resources/gitea
var giteaFS embed.FS

func (r *AdharPlatformReconciler) ReconcileGitea(ctx, req, resource) (ctrl.Result, error) {
    giteaManifestPath := "resources/gitea/install.yaml"
    if resource.Spec.BuildCustomization.EnableHAMode {
        giteaManifestPath = "resources/gitea/install-ha.yaml"   // replicated PG (CNPG), PDBs
    }
    // applyManifest → SSA; then apply resources/gitea/post-install.yaml (HTTPRoute, creds, token Job)
    resource.Status.Gitea.Available = true
}
```

`RawGiteaInstallResources` routes through `k8s.BuildCustomizedManifests(config.FilePath, "resources/gitea", giteaFS, …)` so a user-provided override file on disk can layer on top of the embedded base. `giteaInternalBaseUrl(config)` renders the adhar-controlplane URL used by other components — `http://gitea.<host>:<port>` (host routing) or `http://<host>:<port>/gitea` (`UsePathRouting`).

`ReconcileGitea` sets **only** `Status.Gitea.Available = true`; `syncConditions` derives `GiteaReady` from it, and `Status.Gitea.RepositoriesCreated` (set later, §5) drives the separate `GitOpsReady` condition.

## 3. Embedded install manifest (`resources/gitea/install.yaml`)

The single-node `install.yaml` (~1500 lines) is a rendered Gitea Helm chart (`gitea-12.7.0`, app `1.27.3` through `image.tag` — the chart's own appVersion is `1.27.0`) plus its bundled datastores, all pinned into `adhar-system`. It is a Go template: `{{ .Host }}`, `{{ .PortSuffix }}` and `{{ .Port }}` are rendered from the platform spec at apply time, so no host is hard-coded:

| Object | Kind | Notes |
|---|---|---|
| `gitea` | Deployment | `replicas: 1`, image `docker.gitea.com/gitea:1.27.3-rootless`; init containers + main container mount `/data` from PVC `gitea-shared-storage`; CPU limit `2` (receiving the seeding push at the chart's 200m was CFS-throttled) |
| `gitea-shared-storage` | PersistentVolumeClaim | `10Gi`, `ReadWriteOnce` (repositories, LFS, avatars) |
| `gitea-postgresql` | StatefulSet | bundled `bitnami/postgresql`, `5Gi` PVC — Gitea's metadata DB (single-node) |
| `gitea-valkey-primary` | StatefulSet | bundled `valkey` (`8Gi` PVC) — session + queue backend (redis protocol) |
| `gitea-inline-config` | Secret | non-secret `app.ini` sections consumed by the init container |
| `gitea` | Secret | rendered chart secret / init scripts |
| `gitea-http` | Service | headless ClusterIP, port `3000` — the adhar-controlplane HTTP endpoint |
| `gitea-ssh` | Service | headless ClusterIP, port `22 → 2222` — Git-over-SSH |

Key `gitea-inline-config` settings (verified at [install.yaml:186-226](../../platform/controllers/adharplatform/resources/gitea/install.yaml)):

```ini
[database]  HOST=gitea-postgresql.adhar-system.svc.cluster.local:5432  NAME=gitea USER=gitea
[server]    DOMAIN={{ .Host }}  HTTP_PORT=3000  PROTOCOL=http  LANDING_PAGE=login
            ROOT_URL=https://gitea.{{ .Host }}{{ .PortSuffix }}/   # drives link generation
            SSH_DOMAIN={{ .Host }}  SSH_LISTEN_PORT=2222  START_SSH_SERVER=true
[oauth2_client] ENABLE_AUTO_REGISTRATION=true  USERNAME=preferred_username  ACCOUNT_LINKING=login
[service]   DEFAULT_ALLOW_CREATE_ORGANIZATION=false  REQUIRE_SIGNIN_VIEW=true
[queue]/[session] TYPE/PROVIDER=redis → gitea-valkey-primary…:6379
[security] INSTALL_LOCK=true
```

`ENABLE_AUTO_REGISTRATION=true` is load-bearing for SSO (§7): the first Keycloak login auto-creates the Gitea account from OIDC claims instead of stalling on the interactive register page, which is what lets the auth source's `--group-team-map` grant org/team membership on first login. `ACCOUNT_LINKING` is `login`, not `auto` (2026-12-02): with open sign-up in Keycloak, `auto` linked a Keycloak sign-in to any local account with the same email or username, so registering `gitea@local.domain` signed in as Gitea's admin. People have no local Gitea account, so first SSO sign-in still auto-registers. `DEFAULT_ALLOW_CREATE_ORGANIZATION=false` means only the Organisation setup Job (as admin) creates organisations, so nobody can squat a future tenant's slug (`TestGiteaIsSafeForOpenSignUp`).

### 3.1 HA variant (`install-ha.yaml`)

When `EnableHAMode` is set, `ReconcileGitea` applies `install-ha.yaml` instead. Per [`ha_test.go`](../../platform/controllers/adharplatform/ha_test.go) invariants, the HA rendering: contains `PodDisruptionBudget`s; points the DB at the **CNPG-managed** cluster `HOST=gitea-db-rw.adhar-system.svc.cluster.local:5432`; and contains **no** `gitea-postgresql` chart-bundled Postgres (the CNPG operator, installed as foundation step 3.5 in HA mode, owns the database). This realizes ADR-0003's ⚠️ "production requires external PostgreSQL (CNPG), replicas, backup".

## 4. Post-install manifest (`resources/gitea/post-install.yaml`)

Applied after `install.yaml` on every pass. Three concerns:

1. **`gitea-server` HTTPRoute** — `gateway.networking.k8s.io/v1`, `parentRefs: adhar-gateway`, `hostnames: [gitea.{{ .Host }}]`, backend `gitea-http:3000`. TLS terminates at the Cilium Gateway (`adhar-cert`). Gitea is served at the root of its own host (no sub-path). The route has three rules. `GET /user/login?local=1` goes to Gitea, as break-glass for `gitea_admin`. A plain `GET /user/login` gets a `RequestRedirect` to `/user/oauth2/keycloak`, which makes sign-in click-free. The `port` must be stated, or the redirect drops to 443. Everything else goes to `gitea-http:3000`. Git and API clients never touch `/user/login`, so CLI access is unaffected.
2. **`gitea-credential` Secret** — `Opaque`, `stringData: {username: gitea_admin, password: r8sA8CPHD9!bt6d}`, mirroring `hack/gitea/values.yaml`. This is the break-glass admin, consumed by the password-sync flow (§8) and by the console's `gitea-credentials` ExternalSecret through the `gitea` ClusterSecretStore (declared in `security/keycloak/manifests/secret-gen.yaml`, kubernetes provider over `adhar-system`, served only to the `adhar-system` and `adhar-environments` namespaces). In production, `adhar-credential-rotation` rotates it once, at day 0, and updates Argo CD's repo credentials with it.
3. **`gitea-token-gen` Job (+ SA/Role/RoleBinding)** — ensures `gitea-credential` also carries a `token` key. The chart secret ships username/password only; consumers needing token auth (the preview-environments PR generator) read `token`. The Job is idempotent (exits when the key already exists), waits on `/api/healthz`, mints an `all`-scoped token via `POST /api/v1/users/${USER}/tokens`, and merge-patches it back into the Secret.

## 5. Repository seeding (`controller.go`)

Runs from `applyPlatformStack`, which the CLI bootstrap calls on every pass. The seeding itself short-circuits on `Status.Gitea.RepositoriesCreated`. Requires `r.StackDir != ""` — otherwise it errors with "GitOps repository seeding requires the CLI bootstrap (adhar up)" (INV-3). The seeding functions all live in [`controller.go`](../../platform/controllers/adharplatform/controller.go):

```
applyPlatformStack
 ├─ setupGitOpsRepositories
 │    ├─ waitForGiteaReady          (3-stage readiness gate)
 │    ├─ createGiteaOrg             (org "adhar" + teams developers/viewers)
 │    ├─ createGiteaRepository("environments")   auto_init:true, default_branch:main
 │    ├─ createGiteaRepository("packages")
 │    ├─ mirrorGiteaRepository("adhar-templates", TemplatesUpstreamURL)   pull mirror, best effort
 │    └─ populateRepositories → populateGiteaRepo × 2, concurrently   (bundle + git push -f)
 ├─ Status.Gitea.RepositoriesCreated = true
 ├─ applyArgoCDRepoAuth             (SSA platform/stack/argocd-auth.yaml)
 ├─ appSetFileForProvider(provider) → applied only if the ApplicationSet does not exist yet
 ├─ adhar-appset-source.yaml        (Application keeping it equal to packages/applicationset.yaml)
 ├─ adhar-appset-workload.yaml      if present (thin-agent profile)
 └─ adhar-services-appset.yaml      if present (service adopter)
```

### 5.1 `waitForGiteaReady` — 3-stage gate

1. **Deployment** ready — polls `Deployment/gitea` for `ReadyReplicas > 0 && AvailableReplicas > 0`, 60 × 10s (10-min budget).
2. **Pods** running — lists `app=gitea` pods, requires all `PodRunning` + `PodReady=True`, 30 × 10s.
3. **API** responding — `kubectl exec … -c gitea -- curl -sf http://localhost:3000/api/v1/version`, 30 × 10s.

This replaces a fixed sleep so seeding never races an unready API. `getGiteaPodName` resolves the pod via `client.MatchingLabels{"app": "gitea"}`.

### 5.2 `createGiteaOrg` — org + group-mapped teams

Runs all API calls as `curl -u gitea_admin:r8sA8CPHD9!bt6d` from **inside** the pod (`kubectl exec -c gitea -- sh -c`, capturing `-w "%{http_code}"`). Creates:

- Org **`adhar`** (`globals.GiteaPlatformOrg`), `visibility: public`.
- Teams **`developers`** and **`viewers`** with `permission: read`, `includes_all_repositories: true`, units `repo.code/issues/pulls/releases/wiki`. `Owners` is Gitea's built-in team.

409 (conflict) and 422 (name taken) are treated as success — the whole function is idempotent. The teams exist so Keycloak group membership (via `--group-team-map`, §6) grants repo access without per-user collaborators; write to platform config stays with `platform-admin` → `Owners`.

### 5.3 `populateGiteaRepo` — stage, bundle, force-push

The two repos are seeded concurrently (`errgroup`). For each:

1. **Stage** (`stageStack`) — copy `<StackDir>/<repo>` to a temp dir, render every `*.tmpl` file with the platform spec (host, port suffix, ACME email, DNS provider, cluster name), and rewrite the local hostname convention (`*.adhar.localtest.me:8443`) to the configured domain. For `packages`, `InjectMergedPlatformAppSet` also writes the profile's ApplicationSet as `applicationset.yaml`, merging in any `enabled` toggles the Marketplace already committed (`MergeMarketplaceToggles`).
2. **Bundle on the host** (`buildStackBundle`) — commit the staged tree into a throw-away repo with the host `git` and export a git bundle. Host git delta-packs the ~62 MB packages tree to ~6 MB, so the CPU-limited pod never recompresses it.
3. **Seed in the pod** (`seedFromBundleScript`) — `kubectl cp` the bundle into the `gitea` pod, clone the repo (or `git init -b main`), `git fetch` the bundle, `read-tree` it and commit on top of the repo history as `Adhar Platform <admin@adhar.io>` (skips on no change).
4. `branch=$(git rev-parse --abbrev-ref HEAD) && git push -f origin "$branch:main"` — the `-f … :main` handles any local branch name and makes population a force-push (idempotent).

Without a host `git`, `seedFromTreeScript` falls back to the old path: `kubectl cp` the staged tree into the pod and `git add -A` there. The CLI checklist shows this as its own "GitOps repos" stage (~16 s).

## 6. ArgoCD ↔ Gitea wiring (`applyArgoCDRepoAuth` → `platform/stack/argocd-auth.yaml`)

SSA of [`argocd-auth.yaml`](../../platform/stack/argocd-auth.yaml) creates:

- **`gitea-argocd` Service** — a dedicated ClusterIP (port 3000, selector `app.kubernetes.io/name=gitea`) giving ArgoCD a stable adhar-controlplane endpoint independent of the headless `gitea-http`. (The platform Applications themselves point at `gitea-http.adhar-system.svc.cluster.local:3000`. A Gitea push webhook carries the public `ROOT_URL` host, so it refreshes nothing, and Argo CD picks changes up on its 120s reconciliation.)
- **`repo-environments` / `repo-packages` Secrets** — labeled `argocd.argoproj.io/secret-type: repository`, `type: git`, `url: http://gitea-argocd.adhar-system.svc.cluster.local:3000/adhar/<repo>`, `username: gitea_admin`, `password: …`, `insecure: "true"` (plain HTTP adhar-controlplane).
- **`gitea-argocd-config` ConfigMap** — service/credential discovery for tooling.

ArgoCD then reconciles the provider-selected ApplicationSet (`appSetFileForProvider`: `ProviderKind`/`""` → `adhar-appset-local.yaml`, else `adhar-appset-production.yaml`), whose Applications point at these two repos. After the first create, the live ApplicationSet follows `applicationset.yaml` in the packages repo. This is the imperative→declarative boundary: after seeding, the controller stops writing workloads.

## 7. SSO / group-team mapping (GitOps phase)

Gitea's OIDC auth source is **not** created during bootstrap — it is configured by the `gitea-oauth-config` Job in the Keycloak package ([`platform/stack/packages/security/keycloak/manifests/gitea-oauth-config.yaml`](../../platform/stack/packages/security/keycloak/manifests/gitea-oauth-config.yaml)), applied via ArgoCD once Keycloak has published `keycloak-clients`. The Job `kubectl exec`s into the Gitea pod and runs `gitea admin auth add-oauth` (or `update-oauth` if a source named `keycloak` exists):

```
--provider openidConnect --auto-discover-url .../realms/adhar/.well-known/openid-configuration
--scopes 'openid profile email groups' --group-claim-name groups --admin-group platform-admin
--group-team-map '{"platform-admin":{"adhar":["Owners"]},
                   "platform-developer":{"adhar":["developers"]},
                   "platform-viewer":{"adhar":["viewers"]}}'
--group-team-map-removal
```

This maps the three Keycloak platform groups onto the org teams created in §5.2. The Job no longer swallows failure. It waits up to 10 minutes for Keycloak's discovery document, then exits non-zero if `add-oauth`/`update-oauth` fails. On 2026-10-13 a swallowed 503 left Gitea with no auth source, and a Sync hook never runs again once the app converges. Gitea local login (`/user/login?local=1`, `gitea_admin`) remains the break-glass path.

Two CronJobs in the same package keep identity current every five minutes ([`gitea-team-map.yaml`](../../platform/stack/packages/security/keycloak/manifests/gitea-team-map.yaml)):

- **Tenant teams.** The map is extended for tenants: `org-<org>-admin` → `Owners` of `<org>`, `org-<org>` → team `members`, and `ws-team-<org>.<team>` → team `<team>`. It is read from the `Organisation`/`Team` XRs and applied at each person's next sign-in.
- **Accounts.** Every person in `ConfigMap/keycloak-directory` gets a Gitea account before their first sign-in, with `source_id` = the keycloak auth source and `login_name` = their Keycloak id. Gitea admin follows `platform-admin`.

## 8. Password rotation (`StaticPassword` mode)

When `Config.StaticPassword` is set (`adhar up --dev-password`), the steady-state reconcile rotates the Gitea admin password to `developer`:

- `updateGiteaPassword` ([controller.go](../../platform/controllers/adharplatform/controller.go)) builds a `code.gitea.io/sdk/gitea` client against `utils.GiteaBaseUrl`, calls `AdminEditUser` to set the new password, then `utils.PatchPasswordSecret`.
- `utils.PatchPasswordSecret` ([`platform/utils/gitea.go`](../../platform/utils/gitea.go)) SSA-patches `gitea-credential.data.password`, and because the secret name contains `gitea`, also **re-mints** the admin API token (`GetGiteaToken` deletes the existing `admin` token and `CreateAccessToken` with `AccessTokenScopeAll`), writing it to `data.token`. This keeps token consumers valid across a rotation.

## 9. `GitRepository` CRD — Gitea is source-of-record, not the only forge

ADR-0003's "system of record, not necessarily the developers' forge" is realized by the `GitRepository` CRD, whose provider enum ([`api/v1alpha1/gitrepository_types.go`](../../api/v1alpha1/gitrepository_types.go)) is `gitea | gitlab | github | bitbucket`. Organizations can host developer content on an external forge and mirror it, while ArgoCD still syncs the platform stack from adhar-controlplane Gitea. Two-way mirror sync is the organization's responsibility (ADR ⚠️).

## 10. Data model

```go
// api/v1alpha1/adharplatform_types.go
type GiteaStatus struct {
    Available           bool   // set by ReconcileGitea → GiteaReady condition
    ExternalURL         string
    InternalURL         string
    RepositoriesCreated bool   // set by setupGitOpsRepositories → GitOpsReady condition
    // + admin secret ref
}
```

```go
// globals/project.go
GiteaPlatformOrg       = "adhar"
GitOpsRepoPackages     = "packages"
GitOpsRepoEnvironments = "environments"
GitOpsRepoTemplates    = "adhar-templates"   // pull mirror, not seeded
GiteaAdminUser         = "gitea_admin"
GiteaAdminPassword     = "r8sA8CPHD9!bt6d"
AdharSystemNamespace   = "adhar-system"

// platform/utils/gitea.go
GiteaNamespace   = "adhar-system"
GiteaAdminSecret = "gitea-credential"
```

## 11. Failure modes & idempotency

- **Gitea slow to serve** — `waitForGiteaReady`'s 10-min deployment budget + pod + API probe; seeding never races an unready API.
- **Re-run after partial seed** — `setupGitOpsRepositories` short-circuits on `RepositoriesCreated`; org/team creation tolerates 409/422; repo creation tolerates 409; population force-pushes. No manual cleanup.
- **`adhar upgrade` re-push** — the exported `ApplyPlatformStack` sets `resource.Status.Gitea.RepositoriesCreated = false` on the in-memory object before calling `applyPlatformStack`, forcing a repopulate (creation is 409-tolerant, population is `-f`). Without this the upgrade silently pushed nothing on an already-bootstrapped platform (observed live).
- **In-cluster manager without stack** — `applyPlatformStack` errors fast if `StackDir == ""`, so the continuous manager never attempts seeding it can't perform.
- **OIDC hiccup** — the `gitea-oauth-config` Job is non-fatal; local admin login is always available.

## 12. Testing

- **Unit** ([`gitea_test.go`](../../platform/controllers/adharplatform/gitea_test.go)): `TestGiteaInternalBaseUrl` locks host-vs-path URL rendering; `TestGetGiteaToken` covers the token-mint client (timeout path); `TestAdharPlatformReconciler_ReconcileGitea` drives the installer under a fake client and asserts it errors on a missing manifest.
- **HA** ([`ha_test.go`](../../platform/controllers/adharplatform/ha_test.go)): `TestGiteaHAManifestInvariants` asserts `install-ha.yaml` ships PDBs, points at `gitea-db-rw` (CNPG), and drops the bundled `gitea-postgresql`.
- **Conditions** ([`conditions_test.go`](../../platform/controllers/adharplatform/conditions_test.go)): `GiteaReady`/`GitOpsReady` derivation from `Available`/`RepositoriesCreated`.
- **E2E** (`tests/e2e/bootstrap`, `make e2e`): full `adhar up` verifies Gitea is reachable and the `adhar` org + `packages`/`environments` repos are seeded and syncing.

## 13. Code & file map

| Path | Responsibility |
|---|---|
| `platform/controllers/adharplatform/gitea.go` | `ReconcileGitea` (install/post-install, HA switch), `giteaFS` embed, `RawGiteaInstallResources`, `giteaInternalBaseUrl` |
| `platform/controllers/adharplatform/resources/gitea/install.yaml` | rendered Gitea chart (Deployment, PVC, bundled Postgres/Valkey, `gitea-inline-config`, `gitea-http`/`gitea-ssh` Services) |
| `platform/controllers/adharplatform/resources/gitea/install-ha.yaml` | HA rendering — CNPG-backed DB, PDBs, replicas |
| `platform/controllers/adharplatform/resources/gitea/post-install.yaml` | `gitea-server` HTTPRoute, `gitea-credential` Secret, `gitea-token-gen` Job/RBAC |
| `platform/controllers/adharplatform/controller.go` | `applyPlatformStack`, `setupGitOpsRepositories`, `waitForGiteaReady`, `createGiteaOrg`, `createGiteaRepository`, `mirrorGiteaRepository`, `populateRepositories`/`populateGiteaRepo`, `stageStack`, `buildStackBundle`, `seedFromBundleScript`/`seedFromTreeScript`, `applyArgoCDRepoAuth`, `appSetFileForProvider`, `ApplyPlatformStack`, `updateGiteaPassword` |
| `platform/utils/gitea.go` | `GetGiteaToken`, `GiteaBaseUrl`, `PatchPasswordSecret`, Gitea constants |
| `platform/stack/argocd-auth.yaml` | `gitea-argocd` Service, `repo-environments`/`repo-packages` ArgoCD repo Secrets, config ConfigMap |
| `platform/stack/packages/security/keycloak/manifests/gitea-oauth-config.yaml` | `gitea-oauth-config` Sync-hook Job — OIDC auth source + platform `--group-team-map` |
| `platform/stack/packages/security/keycloak/manifests/gitea-team-map.yaml` | 5-minute CronJob — tenant team map + pre-created accounts from `keycloak-directory` |
| `api/v1alpha1/gitrepository_types.go` | `GitProvider{Gitea,Gitlab,Github,Bitbucket}` — multi-forge `GitRepository` support |
| `globals/project.go` | `GiteaPlatformOrg`, `GitOpsRepo{Packages,Environments,Templates}`, `TemplatesUpstreamURL`, admin creds, `AdharSystemNamespace` |

## Drift vs. ADR-0003

- The ADR lists the foundation order ending at Gitea, and as-built it does again: Crossplane was moved out of the ordered slice and is reconciled after the ApplicationSet (see ADR-0001 design).
- The ADR says the controller "wires ArgoCD … and pushes"; the **SSO/team mapping** is actually applied in the GitOps phase by the Keycloak package's `gitea-oauth-config` Job and `gitea-team-map` CronJob, not by the bootstrap controller. The bootstrap only creates the empty teams; group→team binding lands when Keycloak converges.
- Gitea is no longer only the platform's system of record: tenant `Organisation`/`Repository` XRs create Gitea organisations, teams and repositories for teams' application code, and a per-organisation `delivery-<org>` bot holds write only on the repositories each `Repository` grants. Templates arrive as a pull mirror of GitHub (`adhar/adhar-templates`), so that repo is not editable in-cluster.
- ADR mentions production "external PostgreSQL (CNPG)"; single-node `install.yaml` ships a **chart-bundled bitnami Postgres** StatefulSet — CNPG is used only in the `EnableHAMode` `install-ha.yaml` path.
