# Plane (Community Edition, Adhar build)

Project and issue tracking, routed through the platform Gateway at
`https://plane.<host>`. Chart `plane/plane-ce` 1.9.4; every app image is the
Adhar fork's build, `ghcr.io/adhar-io/plane-{backend,frontend,space,admin,live}:1.5.3-1`
(upstream release v1.5.3 plus a build number). Plane brings its own Postgres,
Valkey and RabbitMQ (`local_setup`); its object store is the platform's RustFS.

## How you log in

Two layers, in the order a browser meets them:

| Layer | What it is | Who it accepts |
|---|---|---|
| 1. Edge | Keycloak oauth2-proxy (`manifests/sso.yaml`), client `plane` | any Keycloak user — **nobody reaches Plane without this** |
| 2. Plane's own login | "Continue with Keycloak" → the fork's OIDC provider, client `plane-app` | the same Keycloak user, as a real Plane account (`last_login_medium: "keycloak"`) |

The email/password form is off, so the sign-in page shows exactly one button.
`/god-mode/` (instance settings) has the same button, and nobody has a Plane
password.

### Who owns what

| Identity | What it is | Owns / can do |
|---|---|---|
| **Keycloak platform admin** (the realm's `platform-admin` group, e.g. `user1@noreply.com`) | A real Plane account, pre-created by email with no usable password (`last_login_medium: "keycloak"`); the first "Continue with Keycloak" signs into it | Owner + admin of workspace `adhar`; owner of the console's API key (`adhar-console`), so everything the console does through Plane's API is attributed to this person; lead / admin of projects the local account used to hold |
| **Every other `platform-admin`** | A real Plane account, pre-created the same way | Instance admin (`/god-mode/`) and admin of every workspace |

The platform admin is resolved on every sync from the `keycloak-directory`
ConfigMap the keycloak package publishes (realm users and their groups, no
credentials) — never hardcoded. With several platform admins, whoever already
owns the workspace keeps it; otherwise the first by email. If nobody can be
resolved, the setup Job logs a `WARNING` and leaves the workspace and key with
whoever holds them — it never blocks sign-in and never migrates back.

**God mode signs in with Keycloak.** Upstream's god-mode sign-in is an
email/password check against `InstanceAdmin` rows, on its own admin session
(`_plane_god_mode`); a Keycloak sign-in opens only the *app* session, which
god-mode refuses. The fork adds `GET /api/instances/admins/keycloak/` and its
callback (`plane/authentication/views/admin/keycloak.py`, the `plane-app`
client's third redirect URI in `manifests/sso.yaml`). It logs a VERIFIED Keycloak
email into the admin session only when that address already belongs to an
active instance admin; it never creates an account, and anybody else gets the
god-mode sign-in page's "authentication failed". The admin front end redirects
to it straight away while the password form is off (`/god-mode/?local=1` shows
the form, for an instance with Keycloak switched off).

The setup Job makes every member of `platform-admin` an instance admin on each
sync and removes the rows of anybody who left the group. When the directory
cannot be read it leaves the instance admins as they are.

### Migrating an existing cluster

Clusters set up before 2026-12-26 have a local account, `plane-admin@adhar.local`,
with a generated password in Secret `plane-admin-credentials` (and, before
2026-12-02, the workspace and console key belonged to it). The next sync of the
package removes all of it. Argo CD prunes the `Password` generator and the
ExternalSecret, and with them the Secret. `plane-instance-setup` then:

1. pre-creates the platform admin if they never signed in to Plane, transfers
   workspace `adhar` to them and mints the console key for them (the Secret is
   written before any old key is deactivated),
2. hands everything the local account still owns to the platform admin: workspaces,
   project lead and default assignee, admin seats in its projects, and every other
   row that would be deleted with it (cycles, pages, views, comments…),
3. removes its instance-admin rows and deactivates its API tokens,
4. deletes the account, but only if Django's own deletion collector finds that
   nothing but the account's personal rows (profile, sessions, tokens, settings)
   would go with it. Otherwise it deactivates the account, removes its password and
   memberships, and logs a `WARNING` naming what is left.

`created_by` / `updated_by` on rows the local account made become empty when it
is deleted (Plane declares them `SET_NULL`). The Job runs only after the platform
admin is resolved, and it re-runs safely. Its verification fails while the
account is still active, still an instance admin or still owns the workspace,
and when no platform admin is an instance admin.

The block between `# >>> retire-local-account` and `# <<< retire-local-account`
was run against Plane v1.5.3's real models and Postgres, covering removal with
hand-over, deactivation when shared work remains, and a second run. Repeat that
after changing it.

### Why a fork

**Plane Community Edition ships no generic OIDC and no SAML provider.** Its
providers are email, magic code, Google, GitHub, GitLab and Gitea, and the
instance payload the sign-in page renders from (`/api/instances/`) has no
`is_oidc_enabled` to switch on; OIDC is a paid-edition feature.

The Adhar fork ([adhar-io/plane](https://github.com/adhar-io/plane)) adds it
end to end: `plane/authentication/provider/oauth/keycloak.py` in the backend
(discovery-driven, with a split-horizon `KEYCLOAK_INTERNAL_ISSUER_URL` so the
API talks to the realm adhar-controlplane while browsers use the public issuer, and a
hard refusal of unverified emails), the `KEYCLOAK` instance-configuration
rows, a God Mode page, and the sign-in button in the web, space and admin
front ends. **All five images must be the fork's and share one tag** — the
stock frontend cannot draw a method it does not know, and running the fork
backend under it (as this package did until 1.4.2-2) left the page unable to
show Keycloak; `plane_image_test.go` pins that.

`manifests/instance-setup.yaml` wires the provider on every sync: it waits for
the `plane-app` client that the keycloak package exports into
`keycloak-clients`, proves the realm answers discovery on the backchannel, and
writes `KEYCLOAK_ISSUER_URL` / `KEYCLOAK_INTERNAL_ISSUER_URL` /
`KEYCLOAK_CLIENT_ID` / `KEYCLOAK_CLIENT_SECRET` (Fernet-encrypted) /
`IS_KEYCLOAK_ENABLED` / `ENABLE_KEYCLOAK_SYNC`. Only then does it turn the
password form off. It also keeps two fork features off:
`KEYCLOAK_AUTO_JOIN_WORKSPACE` is empty, because it puts every Keycloak user in
one workspace whatever organisation they belong to, and
`DISABLE_WORKSPACE_CREATION` is on, because workspaces follow organisations.

### One workspace per organisation

The console opens the Plane workspace named after the organisation somebody is
working in. Every five minutes `plane-project-access`:

1. creates the workspace `<slug>` of each Organisation whose `CredentialsReady`
   is True (that condition is what refuses a slug a deleted organisation used),
2. reads `ConfigMap/keycloak-directory` and gives each workspace its people:

   | Workspace | Admin | Member | Guest |
   |---|---|---|---|
   | `adhar` | `platform-admin` | `platform-*` / `admin` / `super-admin`, `org-adhar`, `org-adhar-admin`, `ws-team-adhar.*` | `platform-viewer` |
   | any other | `platform-admin`, `org-<slug>-admin` | `org-<slug>`, `ws-team-<slug>.*` | |

3. gives every platform `Project` a project in its organisation's workspace (below),
4. makes each workspace's admins, and the console's key, members of every
   project in it.

People get a Plane account before they first sign in — pre-created by email with
no usable password, so their first "Continue with Keycloak" lands in it. Anyone
no longer in an organisation leaves its workspace; a lowered role caps their
project roles. Accounts deactivated in Plane and bots are left alone. Local
(non-Keycloak) accounts are removed from the platform workspace too. Someone added to an organisation gets in within about ten minutes
(the directory and this job each run every five); until then Plane shows them no
workspace. Deleting an Organisation does not delete its workspace.

### One Plane project per platform project

A `Project` object and its Plane project are tied by `external_source: adhar` and
`external_id: <Project name>`, so renaming either side keeps them together. The
Console creates the Plane project together with the Project; this job covers every
other way of making one, and a Plane that was down at the time.

* The name is the annotation `adhar.io/display-name`, or the Project's name without
  the organisation's prefix. Plane refuses punctuation in names, hyphens included, so
  it is replaced with spaces.
* A project of that name that is tied to nothing is taken over, not duplicated.
* The people of the owning team join once. Somebody removed in Plane stays out.
* Deleting the `Project` keeps the Plane project; one deleted in Plane is not made
  again. To get a new one, create it in Plane and link it in the Console (Define →
  project settings).
* At most 20 are created per run, because the key's rate limit is shared.

A missing workspace and a rejected API key are both 403 in Plane. The body tells
them apart: `You do not have permission to perform this action.` against `Given
API token is not valid`.

Guards: `plane_organisation_workspaces_test.go` (runs the real script),
`plane_keycloak_members_test.go`.

The Gitea-federation detour that stood in for this while
the frontend was the stock image is retired, and the Job switches
`IS_GITEA_ENABLED` off so clusters that ran it do not show two buttons.

Images are published by the fork's `Adhar GHCR Release` workflow on
`adhar-v<version>-<n>` tags or `release/<version>-<n>` branches, one native build per architecture merged into a
multi-arch manifest. Verify a tag exists before pinning it here: an
unpublished repository answers 401, which puts every pod into
`ImagePullBackOff` and does not even read as "not found".

## "No authentication methods available"

That screen is rendered purely from `GET /api/instances/`. Two independent
causes have produced it here — both are now fixed in this package, and the
PostSync Job asserts against both before it exits:

1. **The instance was never set up.** Until an instance admin exists and
   `is_setup_done` is true with an auth method enabled, the payload has no
   method to offer. `manifests/instance-setup.yaml` does that on every sync,
   idempotently, and then **re-reads `/api/instances/` and exits non-zero** if
   `is_setup_done` is false or no method is enabled. A Job that exits 0 having
   enabled nothing is exactly how this shipped broken once.

2. **`/api/instances/` never reached the API.** oauth2-proxy registers a mount
   path that ends in `/` as a prefix (mux `PathPrefix`) and one *without* a
   trailing slash as an **exact** path (mux `Path`) — see
   `pkg/upstream/proxy.go:registerHandler` in oauth2-proxy v7. So
   `--upstream=http://plane-api:8000/api` served `/api` and nothing else;
   `/api/instances/` fell through to the `/` catch-all and the frontend got its
   own HTML back instead of JSON, so it believed no auth method existed. Every
   non-root upstream now ends in `/` (`hack/gen-sso.sh` appends it), and
   oauth2-proxy 301s the bare path to the slashed form. The same mistake also
   silently broke `/auth/`, `/god-mode/`, `/spaces/`, `/live/` and `/uploads/`.

A third trap sits next to them: Plane derives `CSRF_TRUSTED_ORIGINS` from
`CORS_ALLOWED_ORIGINS` (`plane/settings/common.py`), and the chart renders both
from `ingress.appHost` **even when the Ingress is disabled**. Left at the chart
default (`plane.example.com`) the sign-in page renders fine and then every
sign-in POST fails CSRF. `values.yaml` sets `ingress.appHost` to the platform
host and `ssl.externalTermination: true` for the `https://` scheme.

## Static files and the frontends' rate limit

plane-web and plane-admin are Caddy, and upstream's Caddyfile limits static
requests per client IP. Behind the platform every request comes from the SSO
proxy, so all users share one budget. At the default 3000 a minute, Caddy held
requests for about 50 seconds, the proxy cancelled them, and pages loaded half
their assets. Since v1.5.3 the limit is read from `WEB_ASSET_RATE_LIMIT` /
`ADMIN_ASSET_RATE_LIMIT`. `generate-manifests.sh` sets both to 1000000 on the two
containers, which replaces this package's own copy of the Caddyfile (that copy
would also have dropped upstream's immutable caching of hashed assets).
Guard: `plane_static_rate_limit_test.go`.

## No API key rate limit

Plane throttles each API key (`API_KEY_RATE_LIMIT`, chart default `60/minute`).
The console reaches Plane with ONE key for every person using Define, so the
whole platform shared 60 requests a minute: one dashboard load spent it and
every Define page then said "Plane is rate-limiting the console" for a minute.
`values.yaml` sets `env.api_key_rate_limit: "1000000/second"`. The window is a
second, not a minute, because the throttle rewrites its request history into
Redis on every call, and a one-second history stays tiny. The console no longer
paces its own Plane calls either. Guard: `TestPlaneDoesNotRateLimitItsApiKeys`.

## Regenerating

```bash
./generate-manifests.sh      # manifests/install.yaml, from the chart + values.yaml
hack/gen-sso.sh platform/stack/packages/application/plane plane plane-web 3000 \
  --upstream=http://plane-space.adhar-system.svc.cluster.local:3000/spaces \
  --upstream=http://plane-admin.adhar-system.svc.cluster.local:3000/god-mode \
  --upstream=http://plane-api.adhar-system.svc.cluster.local:8000/api \
  --upstream=http://plane-api.adhar-system.svc.cluster.local:8000/auth \
  --upstream=http://plane-live.adhar-system.svc.cluster.local:3000/live \
  --upstream=http://plane-minio.adhar-system.svc.cluster.local:9000/uploads
```

`generate-manifests.sh` pins the chart's per-render `timestamp:` pod-template
annotation. The chart stamps the wall-clock time of the `helm template` run into
every pod template to force a rollout on `helm upgrade`; under GitOps that is
churn, and on the migrator Job (`plane-api-migrate-1`, whose name is stable) it
is fatal — `spec.template` is immutable, so ArgoCD retries `field is immutable`
forever and wedges the Application. The trade-off: a change confined to
`plane-app-vars` no longer rolls the pods by itself, so follow one with

```bash
kubectl -n adhar-system rollout restart deploy -l app.kubernetes.io/instance=plane
```

## Known rough edges (upstream chart defaults, not fixed here)

- `plane-app-secrets.SECRET_KEY` is the chart's placeholder; the backend logs a
  `SECURITY:` warning about it on every start. Rotating it invalidates every
  Fernet-encrypted instance-configuration row (including the Keycloak client
  secret) — the setup Job re-creates those, but sessions are lost.
