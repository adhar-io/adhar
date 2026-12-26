# Adhar CLI command landscape (CloudFoundry-inspired)

Status: design + phased implementation; **re-verified against the cobra tree in `cmd/` at v0.1.82
(2026-12-08)**. This document defines the developer- and
operator-facing command surface for Adhar, modelled on CloudFoundry's famed
simplicity (`cf push`), mapped onto Adhar's Crossplane control plane so **every
command — from the CLI or the Console — goes through the same control-plane
layer**. It also defines the tenancy hierarchy the commands are scoped by.

Legend: ✅ implemented (command exists and acts) · 🟡 implemented differently from
this design · 🔜 proposed, no command yet. The command spellings below are the
real `Use:` strings; aliases are noted where the design used one.

## Principles

1. **One obvious command per intent.** `adhar push` to ship code; `adhar application
   deploy` (alias `apps`/`app`) to deploy a template; `adhar logs`/`metrics`/`traces` to observe.
2. **Same path for CLI and Console.** Commands create Crossplane composite
   resources (`Application`, `Pipeline`, `Database`, `Bucket`, `Cache`,
   `Repository`, `Project`, `Release`) or trigger the shared supply-chain pipeline — never a
   bespoke CLI-only code path.
3. **Templates + source of truth live in Gitea.** Templates are served from the
   Gitea repo `adhar/adhar-templates` (a pull mirror of github.com/adhar-io/adhar-templates,
   created by the adhar-platform controller); scaffolded services get their own Gitea repo.
4. **Guardrails, not gates.** Signed images (cosign) + Kyverno admission are
   automatic; developers never wire them by hand.

## Hierarchy: Organisation → Team → Project → Application → Environment → Release

As built ([ADR-0026](../adr/0026-concept-hierarchy.md)); the original draft of this
document ordered it Org → Project → Team → Application. Every level is a
`platform.adhar.io` XR and every object a hierarchy composition emits carries the
`adhar.io/organisation|team|project|application|environment` labels.

| Level | Backing primitive | Notes |
|---|---|---|
| Organisation | `Organisation` XR (Keycloak groups `org-<org>`/`org-<org>-admin`, Gitea org, per-org delivery credentials) | tenancy boundary; RBAC root |
| Team | `Team` XR (`ws-team-<org>.<team>` Keycloak group, Gitea team) | owns projects; onboarding + isolation unit |
| Project | `Project` XR + namespace(s), Argo CD AppProject, Kargo project | quota, network policy, GitOps scope |
| Application | `Application` XR (+ `Repository`, `Pipeline` for build) | deployed via Argo CD; observability auto-covered |
| Environment / Release | `Environment` XR (dev/test/prod), `Release` XR (Kargo Promotion) | promotion through Kargo |

`adhar target --org <o> --project <p>` (🔜) would set the active scope (like `cf target`),
persisted in CLI config so subsequent commands are scoped automatically. Today scope
is passed per command (`--org`, `--team`, `--project`, `--namespace`), and
`adhar environment switch <env>` (alias `use`) only sets the kubeconfig context's
default namespace.

## Command landscape

### Ship & deploy (developer core)
| Command | Intent | Control-plane path | Status |
|---|---|---|---|
| `adhar push <name> --git-url … [--subpath] [--wait]` | Create the Deployment + Service for a service app-ci builds | supply-chain `new-service` pipeline. It does **not** build: app-ci (buildpacks → Trivy → cosign → Harbor) builds on every push to the Gitea repo; `--git-url`/`--subpath` are only logged | 🟡 implemented, narrower than designed |
| `adhar application deploy <name> --template <t> [--param k=v] [--path]` | Scaffold a Gitea repo from a golden-path template and deploy it | `adhar/adhar-templates` → new Gitea repo → `Application` XR (which composes its `Repository`) | ✅ implemented |
| `adhar application deploy <name> --repo <url> [--path] [--version]` / `--file <xr.yaml>` | Deploy manifests/Helm from a repo, or apply an Application manifest | `Application` XR | ✅ implemented (`--project`, `--env`, `--dest-namespace`, `--wait`, `--timeout` too) |
| `adhar application templates [t]` | List / describe golden-path templates | Gitea `adhar/adhar-templates` | ✅ implemented |
| `adhar service new --name <n> --git-url …` | Originally: scaffold a repo from a skeleton → build → deploy | Implemented as the same `new-service` pipeline as `adhar push`; scaffolding moved to `application deploy --template` | 🟡 |
| `adhar dev [name]` | Inner-loop development against the platform | — | ✅ implemented |
| `adhar function create\|list\|status\|delete` | Serverless functions (Knative) | `Function` XR | ✅ implemented |

### Lifecycle & scale
| Command | Intent | Status |
|---|---|---|
| `adhar application list` / `status <name>` | Inventory + health (via `Application` status) | ✅ |
| `adhar application scale <name> --replicas N` | Scale one app | ✅ (top-level `adhar scale` is cluster/node scaling: `up\|down\|auto\|optimize\|status`) |
| `adhar application restart <name>` | Roll a deployment | ✅ |
| `adhar application delete <name>` | Remove (prunes the XR) | ✅ |
| `adhar logs` / `adhar metrics` / `adhar traces` | Observe (Loki / Prometheus / Tempo) | 🟡 platform-wide with filters (`logs --component/--namespace/--search/--follow`, `logs stream\|search\|export`; `metrics alert\|export\|dashboard`; `traces list\|search\|analyze\|export\|config`) rather than `<name>`-scoped |
| `adhar release create\|list\|status` | Promote a version through environments | ✅ (`Release` XR → Kargo Promotion) |
| `adhar pipeline create\|list\|run\|status\|template list` | CI pipelines | ✅ |
| `adhar batch …` / `adhar workflow …` | Batch jobs (`BatchJob` XR) and Argo / durable workflows | ✅ |

### Backing services (bind data/cache/bucket)
| Command | Intent | Control-plane path | Status |
|---|---|---|---|
| `adhar database create --name <n> --engine postgresql\|mysql\|mariadb\|mongodb\|redis` (alias `db`) | Provision a database in the project namespace | `Database` XR | ✅ (designed as `service create --engine`; also `list\|status\|backup\|restore\|migrate\|health\|delete`) |
| `adhar cache create <name>` | Provision a Valkey cache | `Cache` XR | ✅ (also `list\|status\|connection\|delete`) |
| `adhar bucket create <name>` | Object bucket on RustFS | `Bucket` XR | ✅ (designed as `service create --type object` / `Storage`; also `list\|status\|credentials\|delete`) |
| `adhar repo create <name>` | Gitea repo + Harbor project (+ Nexus repos) | `Repository` XR | ✅ |
| `adhar repo push <name> --from <dir>` | Commit a folder's content to the repository as the organisation's delivery bot (no Gitea token; never force-pushes; keeps Kargo's overlay images and `--keep` paths) | reads the `Repository` XR + `tenant-<org>-delivery` | ✅ |
| `adhar application bind <app> <service> [--secret]` | Inject the connection secret into an app (`envFrom`, then roll) | secret ref wiring (`<service>-app` by convention) | ✅ (designed as top-level `adhar bind`) |
| `adhar service create --name … --type ClusterIP\|NodePort` | — | plain Kubernetes `Service`, **not** a backing service | note: the name collides with the design's backing-service verb |

### Hierarchy & tenancy (operator core)
| Command | Intent | Status |
|---|---|---|
| `adhar organisation create/list/status` (alias `org`) | Manage organisations (`Organisation` XR + its Platform Team + default `Project`, as the Console's onboarding declares them) | ✅ (2026-12-26) — server-side apply as `adhar-cli`, identity by parameters, never over the platform's or the Console's XRs; the Console adopts it and creates its Keycloak groups. No `delete`: that is the Console's (groups, directory, name reservation) |
| `adhar project create --org <o> --team <t> --name <n> [--tier] [--cpu --memory --pods] [--no-repo]` | Manage projects (`Project` XR) | ✅ create only; no `project list` |
| `adhar team create/list/status --org <o>` | Manage teams (`Team` XR, object `<org>-<team>`, the Console's disambiguation on collision) | ✅ (2026-12-26). Membership stays in Keycloak: `adhar auth group add-member\|remove-member ws-team-<org>.<team>` and `adhar auth role assign\|revoke`; no `team add --role` |
| `adhar target --org --project` | Set active scope (`cf target`) | 🔜 |
| `adhar login` | OIDC login to the platform (Keycloak) | ✅ as `adhar auth login [username]` (+ `logout`, `whoami`, `token`) |

### Beyond this design (implemented, listed for completeness)
Platform and day-2 groups that grew alongside the developer surface — see
[design 0021](0021-day2-operations-first-class.md) for their contracts:
`up`, `down`, `upgrade` (incl. `upgrade split-planes`), `stack`, `cluster`, `fleet`,
`get`, `health`, `environment`, `backup`, `restore`, `secrets`, `security`, `policy`,
`compliance`, `cost`, `network`, `storage`, `gitops`, `webhook`, `events`, `ai`,
`config`, `controller`, `version`.

## Phased plan
1. **Phase 1 (done):** `adhar push`, `application deploy --template` (Gitea-served), unified `Application` path for CLI + Console.
2. **Phase 2 (done, differently):** template scaffolding lives in `application deploy --template` (one batch commit to a new Gitea repo, then the `Application` XR), not in a `scaffold-repo` Tekton Task behind `service new`.
3. **Phase 3 (partly):** `adhar auth login` ✅ and `project create --org --team` ✅; `adhar target` and `org`/`team` verbs 🔜 — every command is still scoped by flags, not by an active target.
4. **Phase 4 (mostly done):** `application bind` ✅, `application restart` ✅; Console parity is tracked in the Console repo.

## Non-goals / notes
- The Console lives in a separate repo; it must target the same XRDs + the Gitea
  `adhar/adhar-templates` repo + the `new-service` pipeline. Keep this document as the shared
  contract both surfaces implement.
- `cf`-style app manifests (`adhar.yaml`) that declare push + services + routes
  in one file are a Phase 3/4 convenience layered over these commands (🔜). The
  nearest thing today is a template's `.adhar/app.yaml` descriptor, which the
  scaffolder reads, and `application deploy --file <xr.yaml>`.
