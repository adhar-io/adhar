# Low-Level Design — SSO bootstrap via idempotent adhar-controlplane config job

Detailed design for [ADR-0013](../adr/0013-sso-bootstrap-config-job.md). This is the as-built description of the Keycloak bootstrap `config` Job that provisions the `adhar` realm, groups, test users and OIDC clients on a fresh cluster, exports every confidential client secret into the `keycloak-clients` Secret, and reconciles that state on every ArgoCD sync — the first link in the SSO chain established by [ADR-0008](../adr/0008-keycloak-platform-identity.md) and [ADR-0009](../adr/0009-secrets-eso-vault.md).

## 0. Context recap

Keycloak is the platform IdP, but on a fresh `adhar up` nothing exists inside it — no realm, no clients, no `keycloak-clients` Secret for downstream `ExternalSecret`s to read. ADR-0013 chose a **scripted bash Job shipped with the keycloak package**, run as an **ArgoCD Sync hook**, over a Keycloak Operator / realm CRs (covers creation but not secret *export*) or a Terraform/Crossplane Keycloak provider (heavy bootstrap dependency). The job does both halves — provision *and* export credentials back into Kubernetes — in one reviewable file: `platform/stack/packages/security/keycloak/manifests/keycloak-config.yaml`.

## 1. The SSO chain

```
config Job (Sync hook, wave 20) ─┐
keycloak-client-reconcile        ├─writes─> Secret keycloak-clients (adhar-system)
  CronJob (*/5, wave 25)        ─┘                    |
      |                                               | read via ClusterSecretStore "keycloak"
      | (creates realm+clients in Keycloak)           v
      v                                  per-service ExternalSecret (wave 40 in keycloak;
  Keycloak "adhar" realm                 each consumer package's own waves elsewhere)
      ^                                               |
      | client.json from ConfigMaps labelled          v
      | adhar.io/keycloak-client=true    grafana-oidc / argocd-secret / gitea-oauth /
      | (shipped by ~40 app packages)    <app>-oauth2-proxy / harbor / rustfs / …
                                                      |
                                                      v
                                       oauth2-proxy or native OIDC login
```

`keycloak-clients` is the single hand-off point. Producers: one script, `configure.sh`, run in two modes — `full` by the Sync-hook Job and `clients` by the CronJob — whose `ensure_client` writes each client's live secret into the Secret as it registers it (a package's own fast-path job, e.g. jupyterhub's, may also write its own keys). Consumers: `ExternalSecret`s that read it through the kubernetes-backed `ClusterSecretStore` named `keycloak` (defined in `secret-gen.yaml`).

## 2. Package objects (`security/keycloak/manifests/keycloak-config.yaml`)

| Object | Kind | Purpose |
|---|---|---|
| `keycloak-config` | ServiceAccount | identity both the Job and the CronJob run as |
| `keycloak-config` | Role / RoleBinding | in `adhar-system`: `secrets: get,create,update,patch` (writes `keycloak-clients`); `configmaps: get,list,create` + write on `keycloak-directory` (client/IdP discovery, directory publication); `externalsecrets: get,list,patch` (nudging waiting consumers); `applicationsets: list` (reading the profile for the seeded test users) |
| `config-job` | ConfigMap | all Admin-API JSON payloads (realm, groups, group-mapper, users, one `*-client-payload.json` per built-in client) **and the script itself, `configure.sh`**, mounted read-only at `/var/config/` |
| `config` | Job | `KEYCLOAK_CONFIG_MODE=full` — the full realm pass (Sync hook, wave 20) |
| `keycloak-client-reconcile` | CronJob | `KEYCLOAK_CONFIG_MODE=clients`, `*/5 * * * *`, `concurrencyPolicy: Forbid`, `activeDeadlineSeconds: 240` (wave 25) — the client/mail/federation pass only |

Both run `["/bin/bash","/var/config/configure.sh"]` in `docker.io/alpine/k8s:1.31.0` (ships `bash`+`curl`+`jq`+`kubectl` — chosen to avoid the per-sync `apt`/`kubectl`-download cost of the previous `ubuntu:22.04` image), with `priorityClassName: adhar-critical-path`. Volumes:

- `keycloak-config` — the `keycloak-config` **Secret** (produced by `secret-gen.yaml`, see §6) mounted at `/var/secrets/`; the script reads `KEYCLOAK_ADMIN_PASSWORD` and `USER_PASSWORD` from files there.
- `keycloak-user2` (Job only) — user2's own password at `/var/secrets-user2/`.
- `config-payloads` — the `config-job` ConfigMap at `/var/config/`.
- `smtp` — the **optional** `adhar-smtp` Secret at `/var/smtp/` (the realm's mail settings, written by the Console).

## 3. Ordering — sync waves & hook semantics

The Job carries:

```yaml
annotations:
  argocd.argoproj.io/hook: Sync
  argocd.argoproj.io/hook-delete-policy: BeforeHookCreation
  argocd.argoproj.io/sync-wave: "20"
```

Wave layout inside the keycloak package (all in `adhar-system`):

| Wave | Object | Kind |
|---|---|---|
| 0 | `oidc-loopback-proxy` | DaemonSet |
| 0 | `keycloak-idp-okta`, `keycloak-idp-entra`, `keycloak-idp-saml` | IdP federation ConfigMaps (`identity-federation.yaml`) |
| 4 | `adhar-sso-cookie` | Password generator + ExternalSecret |
| 5 | `keycloak-db` | `Database` XR (`platform.adhar.io`) — composes the CNPG `Cluster` and its `ScheduledBackup` (`compositions/database/local-cnpg.yaml`) |
| 10 | `keycloak` | Deployment (+ Service, ConfigMap) — rendered from `install.yaml.tmpl` |
| 15 | `keycloak` HTTPRoute | Gateway route |
| **20** | **`config`** | **Job (Sync hook)** — realm/clients + writes `keycloak-clients` |
| 25 | `keycloak-client-reconcile` | CronJob — every 5 min, clients mode |
| 30 | `gitea-oauth-config` | Job (Sync hook) — registers the Gitea login source |
| 31 | `gitea-team-map` | CronJob — Gitea accounts and team membership from `keycloak-directory` |
| 40 | `argocd-oidc`, `gitea-oauth`, `grafana-oidc` | ExternalSecrets consuming `keycloak-clients` |

The Job **must** run at wave 20 as a `Sync` hook rather than `PostSync`: as a `PostSync` hook it only ran after the whole sync succeeded, but the sync could never succeed because the wave-0/wave-40 `ExternalSecret`s failed with *"could not get secret data from provider"* (`keycloak-clients` did not yet exist) — a deadlock that left Keycloak permanently `OutOfSync`. Running mid-sync at wave 20 writes `keycloak-clients` before the wave-40 consumers are reconciled.

**Hook diff caveat (from the ADR):** hook manifests are not part of ArgoCD's desired-state diff, so editing the Job alone never triggers auto-sync — rolling out a script change requires an explicit `adhar` / ArgoCD sync (or any non-hook change in the same package). Two things soften this now: the script lives in the `config-job` **ConfigMap**, which *is* diffed, so a script edit makes the app OutOfSync and the next sync re-runs the hook; and the CronJob re-runs the client half every five minutes regardless. `BeforeHookCreation` deletes the prior Job instance before each run so a re-sync always executes a fresh Job.

## 4. Script control flow (`configure.sh`)

`set -e -o pipefail`, **no xtrace, ever** — the script holds the master admin password, user passwords, an Argo CD session and every client secret, and a traced line printed them into a pod log every platform-viewer can read (it did, every 5 minutes, until 2026-11-03; `TestKeycloakJobsNeverTraceTheirCredentials`). `restartPolicy: Never`. `KEYCLOAK_URL=http://keycloak.adhar-system.svc.cluster.local:8080` (adhar-controlplane plaintext; TLS is terminated at the Cilium Gateway). `MODE=${KEYCLOAK_CONFIG_MODE:-full}`.

### 4.1 Token acquisition & lifetime fix (both modes)

1. Password-grant an admin token from the **master** realm (`username=adhar-admin`, `client_id=admin-cli`), `jq -e -r '.access_token'`.
2. `set +e` — everything after is best-effort/non-fatal until full provisioning.
3. **Raise `accessTokenLifespan` to 1800** on the master realm, then **re-fetch** the token so it carries the new lifespan. Master admin tokens default to 60s, but the Job spends minutes between API calls; without this, later calls got HTTP 401 and the Job died half-provisioned.

### 4.2 Clients mode (CronJob)

Exits 0 if the `adhar` realm does not exist yet. Otherwise, in order: `reconcile_smtp` (first, so the client pass's deadline cannot starve a mail change made in the Console), `ensure_clients_secret`, `reconcile_clients_and_nudge`, `reconcile_telemetry_writers`, `reconcile_app_groups`, `reconcile_idps`, `reconcile_temporal_identity`, `publish_directory`. This is what lets an app package ship its own Keycloak client and have it provisioned without a keycloak re-sync.

### 4.3 TLS relaxation and realm hardening (full mode, every sync)

`PUT {"sslRequired":"NONE"}` on `admin/realms/master` only, so the admin console login keeps working behind the Gateway (which forwards over plain HTTP and does not guarantee `X-Forwarded-Proto`). The **`adhar` realm is no longer relaxed**: it is created — and on every sync re-PUT by `harden_realm` — with `sslRequired: external`, the `adhar` login theme, open registration with email-as-username and no duplicate emails, brute-force lockout (`failureFactor` 10, waits up to 900s), `passwordPolicy` `length(12) and maxLength(128) and notUsername and notEmail`, and explicit session/token lifespans (`accessTokenLifespan` 1800). Open sign-up is safe only because an account alone grants nothing (§4.6 base-user, and `docs/ONBOARDING.md`).

### 4.4 Client reconcile (`reconcile_clients` → `ensure_client`, both modes)

```
collect: /var/config/*-client-payload.json            # built-in clients
       + every ConfigMap -l adhar.io/keycloak-client=true with a client.json key
for each payload:
  cid=.clientId; id=$(GET clients?clientId=$cid | .[0].id)
  if id present:  PUT clients/$id  <- payload    # reconcile redirect URIs/scopes/webOrigins
  else:           POST clients      <- payload    # create missing client
  attach the "groups" default-client-scope       # tokens carry the groups claim
  if not publicClient:
    patch keycloak-clients {KP}_CLIENT_ID=$cid, {KP}_CLIENT_SECRET=<live .secret>
                                                   # KP = clientId upper-cased, '-' -> '_'
```

The built-in payloads are `argo` (clientId `argo-workflows`), `adhar-console`, `headlamp`, `grafana`, `argocd`, `gitea`, `prometheus`, `vault`, `harbor`, `rustfs`, `minio`, `adhar-cli` (public), `tekton`, `nexus`, `argo-rollout`, `policy-reporter`. Everything else — ~40 packages (jupyterhub, plane, coder, kargo, litmus, mimir, loki-stack, tempo, openbao, opensearch, trino, …) — ships a labelled ConfigMap, usually generated by `hack/gen-sso.sh`. The reconcile PUT is what makes config changes (e.g. the move to per-app subdomains) reach an **already-provisioned** realm, and the per-client patch replaces the former separate "secret resync loop": client secrets live in Keycloak and can drift from `keycloak-clients` (a reconcile PUT, a manual regenerate, a partial realm rebuild), and re-pushing the live secret on every run keeps every downstream OIDC `ExternalSecret` correct (drift was observed on Grafana). The key prefix is derived from the clientId, so `argo-workflows` → `ARGO_WORKFLOWS_*` with no hand-maintained pair list.

`reconcile_clients_and_nudge` runs the pass with a background loop that, every 20 s, annotates (`force-sync`) each not-Ready `ExternalSecret` that reads `keycloak-clients`: ESO does not watch the Secrets it reads, and a failed read backs off to 7 minutes, so consumers that had been failing while Keycloak booted noticed the Secret up to 7 minutes late (`TestTheRealmJobNudgesKeycloakClientConsumers`).

### 4.5 Idempotency gate — sentinel client, not bare realm

```
REALM_OK=1
realm_exists                       || REALM_OK=0
if REALM_OK and no "argocd" client: "half-provisioned"; DELETE admin/realms/adhar; REALM_OK=0
if !REALM_OK:  full provisioning (set -e) — §4.6
# then, on a fresh AND an existing realm alike:
ensure_clients_secret; reconcile_clients_and_nudge; telemetry writers; app groups; IdPs; temporal identity;
console service-account roles; publish_directory
```

Bare realm existence is **not** proof of provisioning: a Job killed mid-run once left a clientless realm, and a naive early-exit then rebuilt `keycloak-clients` with empty values, breaking every login. The gate therefore requires the **`argocd` sentinel client** to be present; if the realm exists but the sentinel is missing it deletes the partial realm and re-provisions from scratch. There is no early exit any more: the same data-driven client pass runs on a fresh and an existing realm, so the former "rebuild-if-missing" branch is now `ensure_clients_secret` — if `keycloak-clients` is absent it is created with a (possibly empty) `ARGOCD_SESSION_TOKEN`, and if present the token key is guaranteed to exist **in either mode** (the console's `console-oidc` lists it as required, and a missing key failed the whole Secret — `TestKeycloakAlwaysCreatesTheArgoCDTokenKey`).

### 4.6 Full provisioning (fresh realm only, `set -e`) and per-sync realm state

Executed only when `REALM_OK=0`. Fatal on error (a genuinely fresh realm must fully succeed):

1. `POST admin/realms` ← `realm-payload.json` (hardened as §4.3), then `harden_realm`.
2. `POST client-scopes` ← `client-scope-groups-payload.json` (the `groups` scope).
3. Create groups: `admin`, `base-user`, then the platform RBAC groups `platform-admin`, `platform-developer`, `platform-viewer`, `platform-engineer`, `application-admin`.
4. Add the `oidc-group-membership-mapper` (`group-mapper-payload.json`) onto the `groups` scope so tokens carry a flat `groups` claim.
5. On the local profile only (`seed_test_users_wanted`: the platform ApplicationSet is `*-local`), create test users `user1@noreply.com` (→`/platform-admin`) and `user2@noreply.com` (→`/platform-developer`) and set their passwords (`USER_PASSWORD`; user2 from its own `keycloak-user2` Secret). The usernames are the emails because the realm enables `registrationEmailAsUsername`.

Clients are **not** created here any more — the shared pass in §4.4 creates them. After this block, on every full run:

- on any non-local cluster `retire_seed_user` disables an existing seed user that still accepts a seeded password;
- `reconcile_smtp` (mail follows `adhar-smtp`; `verifyEmail` and password reset follow whether mail works);
- the user profile refuses platform-reserved addresses (`@local.domain`, `.invalid`);
- groups `security-reviewer`, `security-admin`, `application-developer` are ensured on existing realms too;
- `base-user` is the realm's default group (it has no ClusterRoleBinding) and `platform-viewer` is removed as a default group — new sign-ups hold no Kubernetes authority until an organisation/team grants it;
- the `adhar-console` client's service account is granted `view-realm`, `manage-users`, `view-users`, `query-users`, `query-groups` on `realm-management` (and `manage-realm` revoked), plus the optional `kc-admin-api` client scope Keycloak 26.8 requires for Admin-API tokens — retried six times and read back;
- `publish_directory` writes `ConfigMap/keycloak-directory` (each enabled user's id, username, email, name, groups — no credentials), from which Plane, Gitea and Nexus pre-create accounts.

### 4.7 Other per-run reconcilers

- `reconcile_telemetry_writers` — converges group `platform-telemetry-writer` to exactly the service accounts of clients `mimir`, `loki`, `tempo` (design 0030).
- `reconcile_app_groups` — groups an application declares in its client ConfigMap, under a `groups.json` key: `[{"name": "...", "attributes": {"key": ["value"]}}]`. A user-attribute mapper falls back to the attributes of the user's groups, so a group can hand an application attribute (Pariksha's `tenant_id`) to the people an administrator puts in it, which users cannot choose for themselves. Each group is created with `adhar.io/declared-by=<ConfigMap>`, and only a group carrying that ConfigMap's marker is updated (declared attributes authoritative, others kept); a same-named group without it is left alone with a warning. Names the platform owns (`platform-*`, `ws-*`) and non-lower-case names are refused. Membership is never touched.
- `reconcile_idps` — every ConfigMap labelled `adhar.io/keycloak-idp=true` with an `idp.json` becomes an identity provider (Okta/Entra/SAML examples in `identity-federation.yaml`), **with its group mappers** reconciled by name.
- `reconcile_temporal_identity` — the `temporal` client and its `permissions` claim (design 0029).

## 5. Clients and where their secrets land

| clientId | Type | `keycloak-clients` keys | Downstream consumer (ExternalSecret / target) |
|---|---|---|---|
| `argo-workflows` | confidential | `ARGO_WORKFLOWS_CLIENT_ID/SECRET` | `application/argo-workflows/manifests/platform/sso.yaml` |
| `adhar-console` | confidential (BFF) | `ADHAR_CONSOLE_CLIENT_ID/SECRET` | `core/adhar-console` `console-oidc` → `console-env-vars`; tokens carry `aud=kubernetes` + `groups` for kube-apiserver impersonation |
| `headlamp` | confidential | `HEADLAMP_CLIENT_ID/SECRET` | `observability/headlamp/manifests/oidc.yaml` |
| `grafana` | confidential | `GRAFANA_CLIENT_ID/SECRET` | `grafana-oidc-external-secret.yaml` → `grafana-oidc` |
| `argocd` | confidential (sentinel) | `ARGOCD_CLIENT_ID/SECRET` + `ARGOCD_SESSION_TOKEN` | `argocd-oidc-external-secret.yaml` → `argocd-secret` (`creationPolicy: Merge`) |
| `gitea` | confidential | `GITEA_CLIENT_ID/SECRET` | `gitea-oauth-external-secret.yaml` → `gitea-oauth`; login source registered by `gitea-oauth-config` Job (wave 30) |
| `prometheus` | confidential | `PROMETHEUS_CLIENT_ID/SECRET` | `kube-prometheus/.../prometheus-oauth2-proxy.yaml` |
| `vault` | confidential | `VAULT_CLIENT_ID/SECRET` | `security/vault/manifests/oidc.yaml` (the `vault` package is disabled; OpenBao is the production secrets backend and registers its own `openbao` client via a labelled ConfigMap) |
| `harbor` | confidential | `HARBOR_CLIENT_ID/SECRET` | `application/harbor/manifests/oidc.yaml` |
| `rustfs` | confidential | `RUSTFS_CLIENT_ID/SECRET` | `data/rustfs/manifests/console-sso.yaml` |
| `minio` | confidential | `MINIO_CLIENT_ID/SECRET` | `data/minio/manifests/oidc.yaml`; hardcoded `policy=consoleAdmin` claim mapper (MinIO is disabled in every profile) |
| `tekton` | confidential | `TEKTON_CLIENT_ID/SECRET` | `application/tekton/manifests/dashboard-sso.yaml` |
| `nexus` | confidential | `NEXUS_CLIENT_ID/SECRET` | `application/nexus/manifests/dashboard-sso.yaml` |
| `argo-rollout` | confidential | `ARGO_ROLLOUT_CLIENT_ID/SECRET` | `application/argo-rollout/manifests/dashboard-sso.yaml` |
| `policy-reporter` | confidential | `POLICY_REPORTER_CLIENT_ID/SECRET` | `security/adhar-policy-reporter/manifests/dashboard-sso.yaml` |
| `adhar-cli` | **public** | none (public client) | `adhar auth login/token/whoami` password-grant; `groups` claim drives kube-RBAC |
| *labelled ConfigMaps* (~40 packages, e.g. `jupyterhub`, `plane`, `coder`, `kargo`, `mimir`) | mostly confidential | `{KP}_CLIENT_ID/SECRET` | `client.json` in a ConfigMap labelled `adhar.io/keycloak-client=true` in the consumer package (e.g. `data/jupyterhub/manifests/jupyterhub-config.yaml`); registered by §4.4 like a built-in client |

`adhar-console` and `headlamp` and `adhar-cli` payloads also add an `oidc-audience-mapper` injecting `aud=kubernetes` (matching the kube-apiserver `--oidc-client-id`). Note the inline warning in the ConfigMap: a client `description` over 255 chars makes creation fail with an opaque 500, the non-fatal create silently skips the client, and the exported secret is empty — keep descriptions short.

## 6. Secret source & store (`secret-gen.yaml`)

- A `generators.external-secrets.io/v1alpha1 Password` generator `keycloak` (36 chars) feeds an `ExternalSecret` `keycloak-config` whose `target` Secret `keycloak-config` holds `KEYCLOAK_ADMIN_PASSWORD`, `KC_DB_PASSWORD`, `USER_PASSWORD`, etc. — this is the Secret the Job mounts at `/var/secrets/`.
- A second `ExternalSecret`, `keycloak-user2`, gives user2 its own password (Secret `keycloak-user2`).
- Two `ClusterSecretStore`s (`keycloak`, `gitea`) use the **kubernetes** provider with `remoteNamespace: adhar-system`, CA from the `kube-root-ca.crt` ConfigMap, and the `eso-store` ServiceAccount (RBAC: `secrets get/list/watch` + `selfsubjectrulesreviews create`). Every downstream OIDC `ExternalSecret` reads `keycloak-clients` through `secretStoreRef: {name: keycloak, kind: ClusterSecretStore}`.

## 7. Kubernetes RBAC hand-off (`k8s-rbac.yaml`)

The realm's platform groups map onto ClusterRoles via `ClusterRoleBinding`s keyed on the `groups` claim (prefixed `oidc:`): `platform-admin → cluster-admin`, `platform-engineer → cluster-admin`, `application-admin → admin`, `platform-developer → edit` (+ `adhar-platform-function-edit`), `platform-viewer → view`, and `security-reviewer`/`security-admin`/`super-admin → adhar-scan-reviewer`. `base-user` — every new sign-up's default group — has **no** binding; tenant authority comes from `org-<org>` and `ws-team-<org>.<team>` bindings the Organisation/Project compositions emit. This is why the config Job attaches the `groups` scope to every client and (locally) stamps `user1`/`user2` into the platform groups — the group claim is the authorization currency for `adhar auth` + kube-apiserver OIDC.

## 8. Failure modes & how the Job defends against each

| Failure | Defense in the script |
|---|---|
| Admin token expiry mid-run (60s default) | raise `accessTokenLifespan=1800`, re-fetch token first (§4.1) |
| Credentials printed in pod logs | no `set -x`, secrets patched inside `{ set +x; …; } 2>/dev/null` (§4) |
| Realm created but clients missing (killed mid-run) | sentinel `argocd` client gate → delete + re-provision (§4.5) |
| `keycloak-clients` lost but realm healthy | `ensure_clients_secret` recreates it, then the client pass refills it (§4.5) |
| Client secret drift (regenerate/PUT/partial rebuild) | `ensure_client` patches the live secret on every run, both modes (§4.4) |
| Config drift (redirect URIs/scopes) on existing realm | reconcile PUT on every run, and every 5 min from the CronJob (§4.4) |
| A package's client added after Keycloak synced | labelled-ConfigMap discovery by the 5-min CronJob (§4.2, §4.4) |
| Consumers backing off for minutes on a missing Secret | `nudge_waiting_consumers` every 20 s during the pass (§4.4) |
| `HTTPS required` on the admin console behind the Gateway | `sslRequired=NONE` on master every sync; the `adhar` realm stays `external` (§4.3) |
| ArgoCD briefly down when minting session token | `ARGOCD_SESSION_TOKEN` key created empty rather than missing, in both modes (§4.5) |
| Wave-40 ExternalSecrets read before Secret exists | Job is a `Sync` hook at wave 20, not `PostSync` (§3) |

## 9. Testing

The bash itself has no envtest, but the script is pinned by static guards over the shipped manifest in `platform/controllers/adharplatform/` — `keycloak_realm_test.go` (lifespans, hardening order), `keycloak_signup_test.go` (open sign-up hardening, SMTP contract, reserved addresses), `keycloak_seed_users_test.go` (test users local-only, retirement), `keycloak_clients_key_test.go` (`ARGOCD_SESSION_TOKEN` always present), `keycloak_consumer_nudge_test.go`, `keycloak_telemetry_writers_test.go`, `keycloak_app_groups_test.go`, `keycloak_credentials_trace_test.go` (no xtrace) — some of which execute extracted `# >>> … # <<<` blocks of `configure.sh` in a shell. Behavioural coverage:

- **e2e** `tests/e2e/bootstrap` — a full `adhar up` → verify → `adhar down` cycle; a green run implies the realm job produced `keycloak-clients` and the wave-40 ExternalSecrets resolved (otherwise Keycloak stays `OutOfSync` and the platform never reports deployed).
- **parity** `platform/controllers/adharplatform/parity_test.go` — asserts appset/package wiring integrity that keeps the keycloak package present and enabled.
- **Manual/`adhar get`** — `adhar get secrets` surfaces `keycloak-clients`; ArgoCD app health for `keycloak` gates on the hook Job succeeding.

Still suggested: a lint/CI check that every `*-client-payload.json` / `client.json` `description` is ≤255 chars; a smoke test that `keycloak-clients` contains a non-empty `*_CLIENT_SECRET` for each confidential client after `adhar up`.

## 10. Code & file map

| Path | Responsibility |
|---|---|
| `platform/stack/packages/security/keycloak/manifests/keycloak-config.yaml` | SA/Role/RoleBinding, `config-job` ConfigMap (all payloads + `configure.sh`), the `config` Job and the `keycloak-client-reconcile` CronJob (this design) |
| `platform/stack/packages/security/keycloak/manifests/install.yaml.tmpl` | Keycloak Deployment (wave 10) + `Database` XR `keycloak-db` (wave 5; CNPG cluster + backup composed) |
| `platform/stack/packages/security/keycloak/manifests/secret-gen.yaml` | Password generator, `keycloak-config` + `keycloak-user2` Secrets, `keycloak`/`gitea` ClusterSecretStores, `eso-store` SA/RBAC |
| `platform/stack/packages/security/keycloak/manifests/identity-federation.yaml` | example IdP ConfigMaps (`adhar.io/keycloak-idp`) |
| `platform/stack/packages/security/keycloak/manifests/gitea-team-map.yaml` | wave-31 CronJob: Gitea accounts + team map from `keycloak-directory` |
| `hack/gen-sso.sh` | generates a package's labelled client ConfigMap + oauth2-proxy front |
| `platform/stack/packages/security/keycloak/manifests/k8s-rbac.yaml` | group→ClusterRole bindings (`oidc:` prefixed) |
| `platform/stack/packages/security/keycloak/manifests/{argocd-oidc,gitea-oauth,grafana-oidc}-external-secret.yaml` | wave-40 consumers of `keycloak-clients` |
| `platform/stack/packages/security/keycloak/manifests/gitea-oauth-config.yaml` | wave-30 Job registering the Gitea login source from `keycloak-clients` |
| `platform/stack/packages/security/keycloak/manifests/httproute.yaml` | Keycloak Gateway route (wave 15) |
| `platform/stack/packages/{application/harbor,data/minio,data/rustfs,security/vault,observability/headlamp,observability/kube-prometheus,application/tekton,application/argo-workflows,application/nexus,application/argo-rollout,security/adhar-policy-reporter,core/adhar-console}/manifests/*` | per-service OIDC ExternalSecrets / oauth2-proxy wiring reading `keycloak-clients` |
| `platform/stack/packages/data/jupyterhub/manifests/jupyterhub-config.yaml` | labelled `jupyterhub` client ConfigMap + the package's own fast-path Job writing the same client |

## 11. Drift from the ADR (as-built notes)

- **Clients are data, not a list in the script.** The ADR describes "one OIDC client per integrated service" created by this job. As built, 16 built-in payloads ship in `config-job` and ~40 more arrive as ConfigMaps labelled `adhar.io/keycloak-client=true` in their own packages, registered by the same `ensure_client`; the 5-minute `keycloak-client-reconcile` CronJob (not in the ADR) is what makes a package's client appear without a keycloak re-sync.
- **`jupyterhub` is no longer split-brain.** It used to be created only by the jupyterhub package's own job, so a fresh `keycloak-clients` had no `JUPYTERHUB_*` keys. Its payload is now also a labelled ConfigMap, so the keycloak pass registers it like any other; the package's own Job remains as a fast path writing the same client. Two writers of one Secret is still a mild coupling.
- **The three producers are now one.** The full-provision build, the rebuild-if-missing branch and the resync loop each wrote a slightly different key set; all three are replaced by `ensure_clients_secret` + `ensure_client`, so every path writes the same keys.
- **The `adhar` realm is hardened, not relaxed.** The ADR-era job set `sslRequired=NONE` on both realms; only `master` is relaxed now, and the `adhar` realm carries open-sign-up hardening (§4.3).
- **Scope grew beyond clients.** The job also owns the realm's mail (`adhar-smtp`), IdP federation, the telemetry-writer group, groups applications declare, Temporal's identity, the console service account's realm-management roles and the `keycloak-directory` publication — all reconciled on every run, none in the ADR.
- **Gitea SSO is not purely an ExternalSecret.** The ADR frames the credential hand-off as "ESO → per-service secrets". For Gitea the `gitea-oauth` ExternalSecret exists, but the actual login source is registered imperatively by the separate `gitea-oauth-config` Job (wave 30) running `gitea admin auth ...` inside the Gitea pod, and team membership by the `gitea-team-map` CronJob (wave 31).
