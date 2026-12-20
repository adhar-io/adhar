# Sign-up, onboarding and tenant provisioning

How a person who has never used the platform ends up owning a working
organisation, and what the platform half of that journey guarantees. The
Console drives the journey (invitation token, onboarding wizard, Settings →
Email); this page is the contract it builds on.

```
sign up (Keycloak)  →  invitation token (Console)  →  Organisation XR
                                                     →  Team XR  <org>-core
                                                     →  Project XR  <org>
                                                     →  wait: Ready on all three
```

## 1. Signing up

The `adhar` realm allows self-registration; the address is the username, one
account per address, no renames — Gitea, Argo CD and the Console map people by
email. A new account lands in group `base-user`, which grants nothing: authority
comes only from an organisation (`org-<org>`, `org-<org>-admin`) or a team
(`ws-team-<org>.<team>`), which the Console assigns after the invitation token is
accepted.

What the realm enforces on every profile (keycloak `configure.sh`, `harden_realm`):

| Setting | Value | Why |
|---|---|---|
| `sslRequired` | `external` | Keycloak's hostname is a fixed `https://` URL, so this never refuses a real request; it keeps the guard if that ever changes |
| brute-force detection | 10 failures, wait 60 s growing to 15 min, never permanent | a public sign-up page takes guessing from anyone; a permanent lockout would let anyone lock someone out |
| password policy | `length(12) and maxLength(128) and notUsername and notEmail` | Keycloak has none by default |
| reserved addresses | `@local.domain`, `*.invalid` refused | Gitea links a login to an existing Gitea account with the same email; those are Gitea's admin and the delivery bots |
| `verifyEmail`, password reset | follow the mail settings (§2) | neither works without mail |

## 2. Mail: Secret `adhar-system/adhar-smtp`

The Console's Settings → Email writes it, or `adhar up` from
`globalSettings.smtp`; nothing else should.

| Key | Meaning |
|---|---|
| `enabled` | `"true"` turns mail on; anything else turns it off |
| `host`, `port` | the SMTP server; port defaults to 587 / 465 / 25 by `security` |
| `security` | `starttls` (default), `ssl` or `none` |
| `from`, `fromDisplayName` | the sender |
| `username`, `password` | authentication; no username means no auth |

The realm follows the Secret within **five minutes** (the
`keycloak-client-reconcile` CronJob applies it first on every run; the keycloak
Sync hook does too). No Secret: the realm's mail is left as it is and
verification is off — the platform works as before. `enabled=true` with a host
and a from address: `smtpServer` is set and `verifyEmail` is **on**. Disabled:
`smtpServer` is cleared and verification is off. Enabled but incomplete: nothing
is applied and verification stays off (a WARNING in the job log names the
missing key). "Forgot password?" is offered exactly when the realm has a mail
host. The password is never logged.

**If no mail arrives, check the port first.** Many clouds drop outgoing SMTP on
their own network, whatever the cluster's firewall allows, and the only symptom
is a timeout: verification stays off, "Forgot password?" is not offered, and
invitations are not mailed.

| Cloud | Blocked by default | Source |
|---|---|---|
| Civo | 25, 465, 587 | measured from a pod, 2026-12-19: the same test server answered on 588 and not on 587 |
| DigitalOcean | 25, 465, 587 | [its documentation](https://docs.digitalocean.com/support/why-is-smtp-blocked/) |
| AWS, Azure, GCP | 25 | their defaults; some accounts differ |

`adhar up` names the blocked port in its closing output, and Settings → Email
shows a notice when the saved server cannot be reached. There are two ways out:

* ask the cloud to lift the block for the account, and keep the settings; or
* use a mail provider that also listens on another port: 2525 with `starttls`
  (SendGrid, Mailgun, Brevo, Postmark) or 2587 (Amazon SES, Resend). Verify the
  sender's domain with that provider and add it to the domain's SPF record and
  DKIM keys. A domain whose SPF ends in `-all` and names only its old mail host
  has the relay's mail rejected.

GoDaddy's `smtpout.secureserver.net` did not answer on any alternate port we
tried (80, 443, 2465, 2525, 2587, 3535), so on Civo and DigitalOcean it needs the
first way.

To confirm, the Console reads the realm (`view-realm`): `smtpServer.host` and
`verifyEmail`. Turning verification on affects existing unverified accounts at
their next sign-in: Keycloak sends them a verification mail.

## 3. What an Organisation gives you

`Organisation <org>` (in adhar-system) composes:

* the home namespace `<org>` with quota, container defaults, a default-deny
  ingress NetworkPolicy (itself + adhar-system), and RBAC: `org-<org>-admin` →
  `admin`, `org-<org>` → `view`;
* one setup Job, which creates the Gitea organisation, its `delivery` team and
  bot, its `members` team (no repositories), the private Harbor project `<org>`
  (org groups as members) with a pull-only robot and the push robot its builds
  use (`ci-<org>`, Secret `app-ci-<org>-registry`), the RustFS user `org-<org>`
  (buckets `<org>.*`), the RabbitMQ vhost `<org>`, and Secret
  `tenant-<org>-delivery`;
* the KafkaUser `org-<org>` on the shared `adhar-kafka` (SCRAM-SHA-512; ACLs on
  topics `<org>.*` and its environments' Dapr prefixes) and the organisation's own
  Dapr state store `dapr-state-<org>`;
* the ClusterSecretStore `tenant-<org>`, which serves that Secret to the
  organisation's namespaces only;
* the CI Trigger `app-push-<org>`, which has the paved-road CI build pushes to
  `main` of the organisation's repositories (not for `adhar`, which has its own;
  only where Tekton Triggers is installed);
* the test sandbox `adhar-ci-sandbox-<org>` and the account its test suites run as,
  `app-ci-org-<org>` (same condition).

**Builds.** `<org>/<repo>` is published as the image `<org>/<repo>` in the
organisation's private Harbor project, and a Project's `imageRegistry` defaults to
that. A Project created before 2026-12-18 carries the old default, `library`, which
is read as unset, so it needs no edit; manifests already in its repositories do: name
`harbor-core.adhar-system.svc.cluster.local/<org>/<repo>` there. `adhar application
deploy --template` and the Console write that name for new applications. The repository's own scripts
run without the platform's credentials: see
`application/adhar-supply-chain/manifests/78-app-ci-tenants.yaml` for what they can
reach. They resolve packages with the organisation's own read-only Nexus account
(below), which a pull request's scripts may see.

**Integration tests.** The Testcontainers of the organisation's repositories run as pods
in `adhar-ci-sandbox-<org>`: 20 pods, 4 CPU and 8 GiB requested, 12 CPU and 24 GiB at
most, and no privileged containers. Only its own test suites can start containers there
or connect to them, and the containers reach nothing but each other and DNS. Suites of
the same organisation share it, so tests still use throwaway data.

**Translations.** An application that declares `localisation: {provider: tolgee}` gets a
project in the organisation's own Tolgee organisation, and every build of `main` pushes
new texts and pulls translations, as for the platform's applications. Its keys are in
Secrets `<org>.<app>-tolgee-ci` and `<org>.<app>-tolgee` in adhar-system and
`<app>-tolgee` in its environments. This needs the `tolgee` package.

**Signed images only.** A pod in the organisation's namespaces may run an image from the
platform's Harbor only if the platform's pipeline signed it
(`verify-tenant-images`). The pipeline signs what it builds, so this is felt by an image
pushed by hand or one whose pipeline stopped early: the Deployment shows
`ReplicaFailure` with the reason. Images from other registries are not affected. A new
pod needs Harbor to answer, so that the signature can be read; running pods do not.

**Pull-request previews.** A pull request in one of the organisation's repositories
that carries the label `preview` and a `preview/` overlay is built at its head commit
and served at `https://<org>--<repo>-pr-<n>.<domain>` until it is closed. It runs in
namespace `preview-<org>--<repo>-<n>`, which the platform creates (quota, network
policy, pull Secret, the organisation's own secret store; the organisation's
administrators manage it, its members look), under the Argo CD project
`<org>.previews`. The Organisation composes this only where the
`adhar-preview-environments` package runs, which is not the local profile. The
templates ship the overlay, except agent services, functions and batch jobs.

**Packages (Nexus).** Each organisation has private repositories beside the shared ones:

| Repository | For |
|---|---|
| `<org>.maven-hosted`, `<org>.npm-hosted`, `<org>.pypi-hosted` | what the organisation publishes |
| `<org>.maven-public`, `<org>.npm-public`, `<org>.pypi-public` | one address for all of it: its own first, then the platform's, then the public registries |

| Who | May |
|---|---|
| `org-<org>` | read |
| `ws-team-<org>.<team>` | read and publish |
| `org-<org>-admin` | read, publish and delete |
| everybody else, and other organisations | nothing (the shared repositories stay readable) |

Builds resolve from `<org>.*-public` with no configuration in the repository. To publish
from the organisation's namespaces, read `tenant-<org>-packages` through its store
`tenant-<org>`; a Repository with package formats puts it in Secret
`<name>-repository-packages`. `nexus-reconcile` applies all this within ten minutes.

**Cloud environments (Coder).** Members of an organisation have a Coder account, made
when they first open an environment in the Console and otherwise within five minutes
(`coder-access`). Signing in to Coder alone makes none: anybody may register, and an
environment is a shell inside the cluster. Somebody who is in no organisation and no
platform group any more is suspended and their environments stopped; the files are kept,
and everything works again when they are back. An environment reaches Git, Nexus, Harbor,
Keycloak, the shared services that ask for the organisation's own credentials, the
internet, the Kubernetes API with the person's own rights, and its owner's organisations'
namespaces except production. It reaches no other environment and no other organisation;
the platform's other services answer 403 even at their public address.

**Readiness the Console waits on:** the composite's `Ready`, plus
`CredentialsReady` — `Provisioning`, `Retrying` (with the failure count: read the
Job log), or `True`. A **Team** reports `GiteaTeamReady` the same way; a
**Project** reports `TenancyReady` (its organisation and team exist).

**Gitea accounts and membership** come from Keycloak: every five minutes the
keycloak package's `gitea-team-map` job pre-creates each person's Gitea account
(linked to their Keycloak identity, so the first sign-in needs no password) and
keeps the mapped teams on their groups (`gitea-team-map.yaml`):
`org-<org>-admin` → Owners, `org-<org>` → `members`, `ws-team-<org>.<team>` → the
team `<team>`. `platform-admin` → Owners of every organisation, as in the
Console: a tenant sees the platform admins among its Gitea owners. (They are
Gitea site admins, so this gives them no new access. Without it, an organisation
declared with `kubectl` or GitOps, which has nobody in its groups yet, is a
private Gitea organisation in nobody's dashboard.) Each Repository grants its owning team (and the delivery bot)
exactly that repository. `owners`, `members` and `delivery` are reserved team
names.

Observability is per organisation too: one Mimir / Loki / Tempo tenant and one
Grafana org each ([design 0030](design/0030-observability-tenancy.md); built, not
yet live-verified).

So is planning: each organisation has the Plane workspace `<org>`, with its
admins as admins and its people as members, and only they (and the platform
admins) are in it. `plane-project-access` creates it within five minutes of the
Organisation becoming ready.

Every platform Project has a project in that workspace too. The Console creates it
together with the Project; one made with the CLI, `kubectl` or Git gets it within
five minutes, and so do Projects that existed before. Its team joins as members. A
Plane project of the same name is taken over rather than duplicated. Deleting the
Project keeps the Plane project, and one deleted in Plane is not made again.

### One ceiling for the whole organisation

A team's allowance bounds one team, and an organisation's admins create teams. To
bound the organisation, add an entry to ConfigMap `adhar-tenant-quotas`
(`security/adhar-tenant-quotas/manifests/allowances.yaml`):

```yaml
data:
  organisation_default: |   # every organisation but `adhar`
    cpu: "128"
    memory: 256Gi
    pods: "800"
    projects: 20
  organisation_acme: |      # `acme` needs more
    cpu: "256"
    memory: 512Gi
```

Nothing is enforced until there is an entry. The total is what the cluster lets the
organisation use: the quota of **every** namespace of its Projects, Environments and
AgentWorkloads. A Project with `cpuQuota: 16` and dev, test and prod has four
namespaces and counts as 64. (A team's allowance counts the same Project as 16.)
A change that would go over is refused with the numbers. Lowering a ceiling takes
nothing away: it stops further growth, and deletions and reductions still go through.

### Reusing an organisation name

Deleting an Organisation removes its namespace, store and RBAC, but not what the
setup Job made through APIs: the Gitea organisation and repositories, the Harbor
project and images, the RustFS user and buckets, the RabbitMQ vhost, and Secret
`tenant-<org>-delivery`; nor its Plane workspace, nor its translations, nor its Nexus
repositories (its two Nexus accounts are disabled and its former members lose their
rights). A NEW Organisation with the same name refuses to adopt
them (its setup Job stops with `CredentialsReady=False`), because they hold the
previous tenant's code and data. To free the name, a platform admin removes them
— Gitea org `<org>`, Harbor project `<org>` and robots `kargo-<org>` and
`ci-<org>`, RustFS user and policy `org-<org>` (and buckets `<org>.*`), RabbitMQ
vhost and user, Plane workspace `<org>`, Tolgee organisation `<org>`, Nexus repositories `<org>.*`, roles `org.<org>.*`
and accounts `ci-<org>` and `publish-<org>`, then Secrets `app-ci-<org>-registry`,
`app-ci-<org>-nexus`, `<org>.*-tolgee` and `<org>.*-tolgee-ci`, `tenant-<org>-packages` and `tenant-<org>-delivery`
— and deletes the stuck Job so it runs again.

A name can also be held by a Gitea **account**: users and organisations share
one name space there, and a person's username is the part of their email before
the `@`. The setup Job then stops with "the name `<org>` is held in Gitea by a
user account" rather than adopt it. Choose another name, or have a platform
admin rename that Gitea account and delete the stuck Job.

## 4. Self-service kinds

Every kind below has a `defaultCompositionRef`, so a request that names no
composition (the Console's generic form, a bare manifest, the CLI) is composed
the same way everywhere. Tenant-facing compositions take the organisation from
the namespace label `adhar.io/organisation` and use the organisation's own
credentials, never a platform admin's.

| Kind | CLI | Notes |
|---|---|---|
| Bucket | `adhar bucket` | `<org>.<name>` in a team namespace; data kept on delete by default |
| Cache | `adhar cache` | Valkey; Secret `<name>-cache` |
| Repository | `adhar repo` | private by default; only the namespace's organisation; Harbor project `<org>`, `<org>-*` or `library` |
| Release | `adhar release` | promotes only the namespace organisation's projects; the prod path |
| Database, NoSqlDatabase, GraphDatabase, Search, Vector, Queue, Topic, Table | `adhar database` (Database only) / manifest | |
| Secret | `adhar secrets` | generic data lives in the XR; `type: external` reads through `tenant-<org>` (or `platform` in adhar-system) |
| Organisation, Team, Project, Environment | Console / `adhar project` | |
