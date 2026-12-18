# Adhar Customization Guide

How to change what the platform ships: turn a package on, retune one, add your own, add a golden path, add an environment, change the domain, extend the infrastructure APIs, or add a cloud.

The golden rule: **customizations are declarative changes to the platform stack, applied with `adhar upgrade`** — never `kubectl apply` against a managed object, which ArgoCD reverts within a minute. If you find yourself patching Go code for a routine customization, open an issue; that is an architecture gap.

Using the platform rather than changing it? [User Guide](USER_GUIDE.md). Starting from zero? [Getting Started](GETTING_STARTED.md).

**Where the stack lives.** The platform stack (`packages/`, `environments/` and the ApplicationSets) is **built into the `adhar` binary** and read-only. To change it, work on a copy and point the CLI at it — paths below are relative to that stack directory (`platform/stack/` in a source checkout):

```bash
adhar stack export ./my-stack          # an editable copy of the stack this binary ships
export ADHAR_STACK_DIR=$PWD/my-stack   # or pass --stack-dir to `adhar stack` / `adhar upgrade`
```

A source checkout is not picked up automatically: pass `--stack-dir platform/stack`.

## Contents

1. [Enable or disable a package](#1-enable-or-disable-a-package)
2. [Change a package's configuration](#2-change-a-packages-configuration)
3. [Add your own package](#3-add-your-own-package)
4. [Deploy team applications (CustomPackage)](#4-deploy-team-applications-custompackage)
5. [Add a golden path](#5-add-a-golden-path)
6. [Create or modify environments](#6-create-or-modify-environments)
7. [Platform configuration layers](#7-platform-configuration-layers)
8. [Domain, TLS, ports and Kubernetes version](#8-domain-tls-ports-and-kubernetes-version)
9. [Extend the infrastructure APIs (Crossplane)](#9-extend-the-infrastructure-apis-crossplane)
10. [Add a provider](#10-add-a-provider)
11. [Tune foundation components](#11-tune-foundation-components)
12. [Decision table](#12-decision-table)

## 1. Enable or disable a package

The catalogue is **105 packages**, wired as 115 ApplicationSet entries (a few packages ship more than one variant, e.g. `adhar-supply-chain-policies` as audit/enforce, `vllm` and `llm-d` as shared surface/cpu/gpu). The local profile enables 20 entries; production enables 84. Run `adhar stack list` for the live numbers.

Each entry carries an `enabled` gate:

```yaml
- name: "harbor"
  enabled: "false"        # ← flip to "true"
  namespace: "adhar-system"
  category: "application"
  manifestPath: "application/harbor/manifests"
```

**Where to edit.** Seeding commits the profile's ApplicationSet to the Gitea `packages` repo as `applicationset.yaml`, and the `adhar-platform-applicationset` Application keeps the live ApplicationSet equal to that file — which is how the Console's **Marketplace** toggles a package with one commit. From the CLI, edit the two files that define the profile in your stack directory, and keep them in step (a parity test enforces the match); `adhar upgrade` then pushes them:

| Profile | ApplicationSet | Mirrored environment config |
| --- | --- | --- |
| Local (Kind) | `adhar-appset-local.yaml` | `environments/local/config.yaml` |
| Production (any cloud / on-prem) | `adhar-appset-production.yaml` | `environments/prod/config.yaml` |

(`adhar-appset-gitops.yaml` is the `adhar gitops resolve` sample with `adhar://` references; bootstrap does not apply it.) `adhar upgrade` labels a Marketplace commit in its diff, because pushing your stack would revert it.

**Or let the CLI do it.** `adhar stack` performs exactly this edit — both files,
with the invariants checked — and leaves the diff for you to review:

```bash
adhar stack list                     # the catalogue: declared vs live state
adhar stack enable harbor            # edits the appset + the environment config
adhar stack disable posthog
adhar stack conflicts                # what must not be on together, and whether any is
adhar stack describe keycloak        # contract, live state, dependencies
```

It refuses an edit that would break the two rules below, and enabling in the local
profile also enables in production (the local core must stay a subset). Nothing is
committed or pushed: the files change, you review.

Then apply:

```bash
adhar upgrade --diff-only     # exactly what will change
adhar upgrade                 # converge, re-push the stack, sync
```

ArgoCD reconciles. Setting `enabled: "false"` removes the Application, and with prune on, the workload is uninstalled. Check the result with `adhar get apps` or the ArgoCD UI.

**Two rules that will bite you.**

- *Local capacity.* A single Kind node cannot run all 115 entries — the full set OOM-kills the node. Check `kubectl top nodes` before enabling anything heavy.
- *Mutual exclusion.* Some packages claim the same cluster-scoped objects in the shared `adhar-system` namespace and must not both be on. `platform/stack/packages/CONFLICTS.md` is the list; the ones you are most likely to hit:

| Group | Rule |
| --- | --- |
| `vault` / `openbao` | Exactly one. Both claim `ClusterSecretStore/vault` and `Service/vault`. Production ships `openbao`; switching means flipping **both** flags |
| `vllm` + `vllm-cpu` / `vllm-gpu` | Enable `vllm` plus exactly one profile. Both Deployments are named `vllm` and share one Service |
| `adhar-supply-chain-policies` / `-enforce` | The audit and enforce packs are identical rules differing only in their validation action. Audit findings predict exactly what enforce would block |
| `cosign` / `buildpack` | Both hardcode `Secret/webhook-certs` in the shared namespace; `cosign` stays off and signatures are verified by the `adhar-supply-chain-kyverno` policy instead |
| `agentgateway` | Hard-depends on `adhar-ai` — enable both together ([User Guide §8](USER_GUIDE.md#8-use-the-ai-layer)) |

## 2. Change a package's configuration

Packages are **pre-rendered Helm charts**, so the Git diff is the cluster diff — no adhar-controlplane Helm surprises ([ADR-0004](adr/0004-applicationset-package-model.md)). Each directory looks like this:

```text
packages/security/cert-manager/
├── adhar-package.yaml        # marketplace contract (category, compatibility, provenance)
├── values.yaml               # your configuration surface
├── generate-manifests.sh     # helm template … -f values.yaml > manifests/install.yaml
└── manifests/
    └── install.yaml          # what ArgoCD syncs (generated — never hand-edit)
```

```bash
# 1. Edit the values
vi packages/security/cert-manager/values.yaml

# 2. Re-render (CHART_VERSION in the script is also how you pin or bump the chart)
cd packages/security/cert-manager && ./generate-manifests.sh

# 3. Review the diff — it is exactly what will change in the cluster
git diff manifests/install.yaml

# 4. Push it to the platform (read `adhar upgrade --diff-only` first: the push carries the WHOLE stack)
adhar upgrade
```

Two generator gotchas that have cost real time: pass `--include-crds` when the chart ships CRDs (without it the render has none and the controller crash-loops on an unknown kind), and render with `--namespace adhar-system` so nothing bakes in a different namespace.

## 3. Add your own package

Bring any chart or raw manifests into the same GitOps flow:

```bash
# 1. Create the package directory
mkdir -p packages/application/my-tool/manifests

# 2a. From a Helm chart — copy a neighbouring generate-manifests.sh, set repo/chart/
#     CHART_VERSION, add values.yaml, run it
# 2b. From raw manifests — just place them in manifests/

# 3. Wire it into BOTH the ApplicationSet and the mirrored environment config (§1)
```

```yaml
- name: "my-tool"
  enabled: "true"
  namespace: "adhar-system"
  category: "application"
  manifestPath: "application/my-tool/manifests"
```

Conventions that keep you upgrade-safe:

- Put custom packages in their **own directories** — never inside an Adhar-shipped package dir.
- **Target `adhar-system`** ([ADR-0011](adr/0011-shared-platform-namespace.md)). A shared namespace means Kubernetes injects a `<NAME>_PORT` env var for every Service; if your pod decodes env strictly, set `enableServiceLinks: false`.
- Ship an `adhar-package.yaml` contract — CI fails a PR that adds a package without one. Validate with `hack/validate-packages.sh`; the schema is [`platform/stack/packages/marketplace.schema.json`](../platform/stack/packages/marketplace.schema.json) and the submission flow is [`platform/stack/packages/MARKETPLACE.md`](../platform/stack/packages/MARKETPLACE.md).
- If the tool has a UI, ship an `HTTPRoute` attaching to `adhar-gateway` so it gets `my-tool.<domain>` like everything else:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: my-tool
  namespace: adhar-system
spec:
  parentRefs:
    - name: adhar-gateway
      namespace: adhar-system
  hostnames: ["my-tool.adhar.localtest.me"]
  rules:
    - backendRefs:
        - name: my-tool
          port: 80
```

Write the hostname with the literal local domain. When the stack is seeded, the controller rewrites `adhar.localtest.me:8443` → `<your-host><port-suffix>` and then bare `adhar.localtest.me` → `<your-host>`, so the same manifest serves every platform.

## 4. Deploy team applications (CustomPackage)

Platform packages (§3) are for platform capabilities. **Team workloads** use the `CustomPackage` CRD, which delivers an ArgoCD Application or ApplicationSet through the platform's Gitea — so the cluster never depends on your laptop or an external forge.

```yaml
apiVersion: platform.adhar.io/v1alpha1
kind: CustomPackage
metadata:
  name: my-app
  namespace: adhar-system
spec:
  argoCD:
    applicationFile: ./my-app/app.yaml
  replicate: true
```

Ready-made resources are in `examples/`. Related: the `GitRepository` CRD manages repos across Gitea, GitHub, GitLab and Bitbucket (local, remote or embedded sources) — use it when an app's source should live in, or sync from, a specific forge.

For day-to-day deployment (CLI, golden paths, preview environments), see [User Guide §4](USER_GUIDE.md#4-deploy-an-application).

## 5. Add a golden path

Golden paths are **one collection** that both the Console's *Create* page and `adhar application deploy --template` instantiate, with the same renderer: the Gitea repository `adhar/adhar-templates`, which bootstrap creates as a **pull mirror** of [github.com/adhar-io/adhar-templates](https://github.com/adhar-io/adhar-templates) (`globals.TemplatesUpstreamURL`). The templates on offer therefore track upstream without a platform release — and a pull mirror cannot be pushed to, so a new golden path is a change to that repository:

1. Create `templates/<id>/template.yaml` — a Backstage `scaffolder.backstage.io/v1beta3` Template: parameters, then the steps — and `templates/<id>/skeleton/` (the files to generate). The renderer supports `${{ values.<key> }}` and `{% if %}…{% endif %}`; a template that reaches past that subset fails loudly rather than emitting half-rendered files.
2. Ship `.adhar/app.yaml` in the skeleton if the service should be adopted into the control plane — the `adhar-services` ApplicationSet adopts any org repo carrying that descriptor, so do **not** also create an Argo CD Application for the same resources.
3. Ship a `preview/kustomization.yaml` in the skeleton so every scaffolded repo has per-PR previews from day one ([User Guide §5](USER_GUIDE.md#5-preview-a-pull-request)).
4. Ship `catalog-info.yaml`, `mkdocs.yml` and `docs/` so the service appears in the catalog with docs.
5. Render every skeleton file offline before you merge — a file the renderer cannot parse is dropped from the scaffolded repository.

`adhar application templates` lists what a platform offers. (The older Backstage skeletons under `platform/stack/packages/application/adhar-templates/` are not served to the Console or the CLI.)

## 6. Create or modify environments

Environments live in `environments/` in the stack — one directory each (`local`, `dev`, `test`, `prod`) with a `config.yaml` declaring that environment's package set. The directory is pushed to the Gitea `environments` repo at bootstrap.

```yaml
environment: test
type: nonprod
packages:
  - name: cert-manager
    enabled: "true"
    namespace: "adhar-system"
    category: "security"
    manifestPath: "security/cert-manager/manifests"
```

To add an environment: copy the closest existing directory, adjust `environment`, `type` and the package list, and wire an ApplicationSet for it (copy `adhar-appset-local.yaml`, update the generator entries, the `environment` label in the template and the destination). Per-environment package variants use per-env manifest paths — Argo Workflows ships `manifests/dev`, for instance — so one package can carry several rendered flavours.

Promotion between environments is Git promotion, `dev` → `test` → `prod`, orchestrated by Kargo (enabled in both profiles; `adhar release create` makes a promotion an object).

## 7. Platform configuration layers

Root `config.yaml` (validated by `config.schema.json`, JSON Schema draft-07) has four layers, each overriding the previous:

```text
globalSettings          # context, default host, ports (8443), HA mode, email
  └─ providers          # per-cloud credentials & infrastructure (kind, aws, azure, gcp, do, civo, custom)
      └─ environmentTemplates   # what environments share (production, non-production)
          └─ environments       # named instances (dev, test, prod) inheriting a template
```

Put organization-wide policy in `globalSettings` and templates; keep each environment block to the minimal delta (`template: non-production` plus overrides; the environment's own settings win). **Never put secrets in `config.yaml`** — reference them through External Secrets ([User Guide §11](USER_GUIDE.md#11-secrets-and-policy)).

Select one environment at bootstrap with `adhar up -f config.yaml --env prod`. `adhar config create` writes an annotated starting file; `examples/config.yaml` and `examples/<provider>-config.yaml` are the references.

## 8. Domain, TLS, ports and Kubernetes version

| What | Local default | How to change |
| --- | --- | --- |
| Base domain | `adhar.localtest.me` (wildcard → 127.0.0.1) | `globalSettings.defaultHost` in `config.yaml`, or `adhar up --host`; production adds external-dns |
| HTTPS port | `8443` | `adhar up --port 9443` (HTTP derives as port − 363, here `9080`) |
| Extra host ports | `32222` (Gitea SSH) | `adhar up --extra-ports '22:32222,9090:39090'` |
| TLS certificate | Self-signed, generated at bootstrap | Production: a cert-manager `Issuer`/`ClusterIssuer` (ACME or private CA) referenced by the Gateway |
| Routing | One `HTTPRoute` per service on the shared `adhar-gateway` | Add or modify HTTPRoutes in packages (§3); the Gateway itself is foundation-managed |
| Kubernetes version | `v1.37.0` | See below |

**Kubernetes version precedence**, highest first:

1. an explicitly typed `adhar up --kube-version v1.36.0` — this applies to **every** provider, not just Kind;
2. the environment's `kubeVersion` (or `version`) entry in its `clusterConfig`;
3. the platform default, `globals.DefaultKubernetesVersion` = `v1.37.0`.

The flag carries the platform default as its *default value*, so only an explicitly typed flag overrides what an environment configured — otherwise every cluster would silently be pinned to the CLI's compiled-in version. A worker added later by `adhar cluster scale` or the autoscaler takes its version from the **running control plane**, so a scaled cluster cannot skew.

Domain and port values are never hardcoded in package manifests: the stack is written with the literal local domain and rewritten at seed time, and `.yaml.tmpl` files in the stack are rendered against the platform spec.

## 9. Extend the infrastructure APIs (Crossplane)

The control plane (`platform/controlplane/`) ships the composite APIs (XRDs) and their compositions on Crossplane v2, and is designed for two kinds of extension.

**a) A new implementation of an existing API** — for example your organization's opinionated PostgreSQL behind the standard `Database`. Write a new Composition (Pipeline mode) selecting on your label or parameters; consumers do not change.

**b) A new platform API** — named after the thing it is (`Queue`, not `CompositeQueue`):

1. XRD in `configuration/xrd/` — `apiextensions.crossplane.io/v2`, `scope: Namespaced`, no claims.
2. One Composition per implementation in `configuration/compositions/` (function-go-templating or function-kcl, usually ending with function-auto-ready; function-python for Operations).
3. Follow `platform/controlplane/CONVENTIONS.md`: namespaced `.m` managed resources, a shared `ClusterProviderConfig` per cloud family. Namespaced managed resources have **no `spec.deletionPolicy`** — express retention as `managementPolicies: ["Observe","Create","Update","LateInitialize"]`.
4. The control plane is embedded in the binary and applied by the controller, so a new API reaches a cluster with an Adhar **release** (`make build-control-plane` also builds the `.xpkg`). Release the controller before pushing packages that use the new API.

Namespaced composite resources mean standard RBAC governs who may request what, in which namespace ([ADR-0005](adr/0005-crossplane-v2-namespaced.md)). The full catalogue is in [Control Plane](CONTROL_PLANE.md).

## 10. Add a provider

To target a new cloud or on-prem substrate, implement the `Provider` interface (`platform/providers/interface.go`) — cluster CRUD, node groups, networking, load balancers, storage, health, metrics and cost — and register it in `platform/providers/factory.go`. `platform/providers/civo/` is a compact reference implementation. Add matching configuration and schema entries to `config.yaml` and `config.schema.json`.

Two low-effort alternatives: the **`custom` provider** builds a kubeadm cluster on hosts you already have, and **`clusterMode: provided`** (any provider) installs the platform onto a cluster that already exists and that it will never modify or delete — see [`examples/provided-config.yaml`](../examples/provided-config.yaml) and the [Provider Guide](PROVIDER_GUIDE.md).

For declarative provisioning parity, add matching Crossplane compositions (§9b) so `Cluster` works on the new provider too.

## 11. Tune foundation components

Cilium, the Gateway, ArgoCD, Gitea and Crossplane core are installed from manifests **embedded in the binary** ([ADR-0006](adr/0006-embedded-bootstrap-manifests.md)) — deterministic and offline-capable, and therefore not editable at runtime.

- **User-level knobs** (domain, ports, HA, component enablement) belong on the `AdharPlatform` CR spec. File an issue if one you need is missing.
- **Platform-developer changes** (a new Cilium flag, ArgoCD base config): edit the values under `hack/`, regenerate the embedded manifests, rebuild. See [CONTRIBUTING.md](../CONTRIBUTING.md).
- `adhar upgrade` is what converges a running platform onto a new binary's foundation.

## 12. Decision table

| I want to… | Do this | Section |
| --- | --- | --- |
| Turn on Harbor / OpenBao / Kafka / … | `adhar stack enable <pkg>` (or the Console Marketplace), then `adhar upgrade` | §1 |
| Switch the secrets backend to OpenBao | Flip `vault` off and `openbao` on — never both | §1 |
| Turn on the AI layer locally | Enable `adhar-ai` **and** `agentgateway` (on by default in production), then add the provider key | §1, [UG §8](USER_GUIDE.md#8-use-the-ai-layer) |
| Change a service's settings or version | Edit `values.yaml`, re-render, `adhar upgrade` | §2 |
| Add an internal tool to the platform | New package dir + contract + two ApplicationSet entries | §3 |
| Deploy my team's app | `CustomPackage` CR | §4 |
| Add a golden path | New template + skeleton in `adhar-io/adhar-templates` | §5 |
| Add a `qa` environment | New `environments/qa/` + its ApplicationSet | §6 |
| Use my company domain and real certs | `config.yaml` host + a cert-manager issuer | §8 |
| Pin a different Kubernetes version | `adhar up --kube-version`, or the environment's `kubeVersion` | §8 |
| Offer databases as self-service | Crossplane XRD + Compositions | §9 |
| Run on my private cloud or existing cluster | The `custom` provider, `clusterMode: provided`, or implement the interface | §10 |
