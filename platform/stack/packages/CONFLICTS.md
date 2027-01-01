# Package conflicts in the shared `adhar-system` namespace

Every platform package deploys into `adhar-system` — there are no per-package
namespace opt-outs left (ADR-0011). The only namespaces outside `adhar-system`
that the platform creates are the two sanctioned ones:

- **Kargo `Project` namespaces** (`adhar-environments`) — Kargo *requires* one
  namespace per Project; the namespace *is* the Project.
- **Data-plane vclusters** (`dp-<name>`) — separate clusters, not platform
  packages (ADR-0023).

Sharing one namespace removes the boundary upstream charts assume, which
produces two classes of conflict. Both are checked by the collision scan at the
bottom of this file — run it before enabling a new package.

## 1. Object name collisions

Two packages that define the same `kind/name` will fight: each one's ArgoCD
Application claims ownership, so they flap between OutOfSync and Synced and
overwrite each other's content on every sync.

| Object | Packages | Status |
|---|---|---|
| `Secret/webhook-certs` | cosign, buildpack (kpack) | RESOLVED by namespace — both binaries hardcode the name (`webhook.Options{SecretName: "webhook-certs"}` in sigstore's and kpack's `cmd/webhook/main.go`), so buildpack is the one package kept in its own `kpack-system` namespace (ADR-0011 exception). Never move it into adhar-system while cosign is enabled. |
| `Secret/webhook-certs` | cosign, tekton | RESOLVED — tekton reads the name from `WEBHOOK_SECRET_NAME`, so its generator renames it to `tekton-webhook-certs`. |
| `ConfigMap/config-logging`, `config-observability` | knative, **tekton** | RESOLVED by namespace isolation — Knative runs in `adhar-serving` and `adhar-eventing` (see below); kpack's copies are renamed `buildpack-config-*` (and its `CONFIG_*_NAME` env vars repointed) by its generator. |
| `Service/webhook` → `WEBHOOK_PORT` env | **cosign** (policy-controller) vs. any pod that parses env with a strict decoder | RESOLVED per-consumer — Kubernetes injects `WEBHOOK_PORT=tcp://<ip>:443` for every pod in the namespace, and Litmus's graphql server reads `WEBHOOK_PORT` as an integer, so it crash-looped with `converting 'tcp://10.107.33.255:443' to type int`. cosign hardcodes the Service name in its binary, so the consumer opts out: `enableServiceLinks: false` on affected workloads (applied in each package's generate-manifests.sh). Any future package that decodes env strictly needs the same. |
| `Deployment/workflow-controller`, `ConfigMap/workflow-controller-configmap`, `ServiceAccount/argo`, `argoproj.io` CRDs | kubeflow, **argo-workflows** | RESOLVED — kubeflow's generator strips its bundled Argo Workflows control plane and runs on the shared controller. Its Workflows run in adhar-system and take that namespace's default artifact repository (`argo-artifacts`, argo-workflows' `artifact-repositories` ConfigMap); there is no controller-wide one (docs/design/0026 D-12). |
| `Deployment/workflow-controller`, `ConfigMap/workflow-controller-configmap`, `Service/workflow-controller-metrics`, `argoproj.io` workflow CRDs | litmus (a ChaosCenter "chaos infrastructure", 3.33.0, bundles Argo Workflows v3.3.1), **argo-workflows** | REFUSED by policy — never enrol a ChaosCenter chaos infrastructure. Kyverno `adhar-argo-single-controller` (argo-workflows) refuses the Litmus Argo images on any Pod or workload, and any write to the controller, its ConfigMap or the eight CRDs that is not Argo CD's (INV-1). Game days run Litmus faults on the platform's own engine; Litmus is the fault engine only. The platform ships no `workflow-controller-metrics` Service (a PodMonitor scrapes the controller pod), so that name claims nothing of ours. |
| `ServiceAccount/minio-sa` | mimir, **minio** | mimir bundles its own MinIO. |
| `ClusterSecretStore/vault`, `Service/vault` | **openbao**, vault | MUTUALLY EXCLUSIVE — exactly one secrets backend may be enabled. Production enables `openbao`; `vault` is disabled. See below. |

**A name a package hardcodes in its binary cannot be fixed by renaming the
manifest** — a renamed object is simply never read or populated. When two
packages hardcode the same name they are mutually exclusive in one namespace.

### cosign ↔ buildpack (resolved: separate namespaces)

Both controllers use the knative webhook framework, which reconciles a Secret
named `webhook-certs` in `SYSTEM_NAMESPACE` and populates it with a serving cert
whose SANs cover **its own** Service (`webhook.<ns>.svc` for cosign,
`kpack-webhook.<ns>.svc` for kpack). Whichever controller writes first wins and
the other serves a cert the API server rejects, so one admission webhook fails
TLS. Neither name is configurable, and renaming the manifest does not help: the
binary keeps looking for `webhook-certs` (the earlier `buildpack-webhook-certs`
rename left kpack's webhook crash-looping with `secret "webhook-certs" not
found`). So buildpack keeps `kpack-system` and cosign lives in `adhar-system`;
Tekton pins `WEBHOOK_PORT` explicitly, so cosign's `Service/webhook` service
link in adhar-system is harmless.

### vault ↔ openbao (unresolved by design: enable exactly one)

[OpenBao](https://openbao.org) is the Linux Foundation / OpenSSF fork of
HashiCorp Vault, released under MPL-2.0 rather than Vault's BUSL-1.1. It is
wire-compatible with Vault's HTTP API, and the platform deliberately keeps every
downstream name identical so consumers never have to know which backend is
running:

| Name | Owned by | Why it is shared |
|---|---|---|
| `ClusterSecretStore/vault` | both packages | Consumers reference the store **by name** (`adhar-ai/manifests/llm-secret-external.yaml.tmpl`, `vllm/manifests/hf-token.yaml`). Renaming it would silently wedge each of their ExternalSecrets in `SecretSyncedError`. The External Secrets provider is `vault:` either way. |
| `Service/vault` | vault (from its chart) / openbao (`manifests/vault-compat.yaml`) | Consumers address the backend by DNS name: `core/adhar-console` (`VAULT_URL`) and `security/adhar-credential-rotation` (break-glass write). |
| `vault_*` Prometheus metrics | both | OpenBao keeps Vault's metric namespace, so `observability/kube-prometheus/manifests/dashboard-vault.yaml` works for either. |
| `MutatingWebhookConfiguration/*-agent-injector-cfg` | both (distinct names) | Two agent injectors in one namespace would both mutate pods; only one belongs. |

Because both packages define `ClusterSecretStore/vault` and `Service/vault`,
enabling both makes two ArgoCD Applications claim the same objects: they flap
between OutOfSync and Synced and overwrite each other every sync, and the store
alternates between pointing at `vault` and at `openbao`. **Enable exactly one.**

- `adhar-appset-production.yaml` / `environments/production/config.yaml`:
  `openbao` enabled, `vault` disabled.
- `adhar-appset-local.yaml` / `environments/local/config.yaml`: both disabled
  (a single Kind node does not need a secrets backend).

Switching backends is not a data migration: OpenBao starts on empty `file`
storage under `/openbao/data`. Export from Vault and re-import before flipping
the flags — see `security/openbao/README.md`.

### Knative's namespaces: `adhar-serving` and `adhar-eventing` (2027-01-01)

Knative Serving and Eventing keep namespaces of their own (the collisions above
and in `application/knative/manifests/serving.yaml`), named by the platform
rather than upstream's `knative-serving` / `knative-eventing`. The operator
installs each into the namespace of its CR and rewrites what it knows to be
namespace-bound: object namespaces, RBAC subjects, webhook services, Kourier's
`KOURIER_GATEWAY_NAMESPACE` and the xDS address in `kourier-bootstrap`
(operator v1.24). The one reference it leaves alone is `config-br-defaults`,
whose default channel names the literal `knative-eventing`;
`manifests/eventing.yaml` overrides it. `TestKnativeRunsInThePlatformNamedNamespaces`
holds the package, the Function composition and the broker default together.

**Moving an existing cluster is two halves that must land together.** The
namespaces, CRs and ServiceMonitor come with the stack push; the Function
composition (its HTTPRoute backend `kourier.adhar-serving`, the ReferenceGrant
in `adhar-serving`, the NetworkPolicy admitting `adhar-serving` and `adhar-eventing`) comes with a
controller RELEASE. `adhar upgrade` does them in that order; between the two a
public function answers 5xx. What the push does: Argo CD creates the new
namespaces and CRs, the operator installs a second copy there, then the prune
deletes the old CRs and namespaces. Cluster-scoped objects survive the old
CR's finalizer because another CR of the kind still exists, and Knative's CRDs
are never deleted, so every function's Knative Service, revisions and
DomainMapping stay and the new controllers adopt them. Check afterwards:
`kubectl get ns knative-serving knative-eventing` (gone),
`kubectl -n adhar-serving get deploy` (all available), and that the
`mutatingwebhookconfiguration webhook.serving.knative.dev` points at
`adhar-serving`.

## 2. Service-link environment variable collisions

Kubernetes injects `<SERVICE_NAME>_PORT` env vars into every pod for every
Service in the same namespace. With all packages sharing one namespace, a
generically-named Service can hijack an unrelated component's configuration,
because many controllers read their flags from env vars of exactly that shape.

Observed: cosign's policy-controller ships `Service/webhook`, which sets
`WEBHOOK_PORT=tcp://<clusterIP>:443` on every pod in `adhar-system`. Crossplane
reads `WEBHOOK_PORT` as its `--webhook-port` flag and crashlooped with
`expected a valid 64 bit int`. The Service name is hardcoded in the
policy-controller binary (it is the cert SAN), so the fix is on the consumer
side: crossplane sets `enableServiceLinks: false`.

Generically-named Services in the stack: `webhook` (cosign), `controller`
(buildpack), `mysql` / `cache-server` / `ml-pipeline` (kubeflow),
`proxy` (jupyterhub).

**Set `enableServiceLinks: false` on any platform component that reads
configuration from env vars** (or set the variable explicitly — an explicit
container env always wins over an injected service link). This is the standing
ADR-0011 rule.

## 3. Volcano in the shared namespace (2026-11-07)

`core/volcano` was checked against this file before it was offered in the
Marketplace. It is a plain client-go binary, not a knative-framework one, so none
of the compiled-in collisions above apply: its certificate Secret is
`volcano-admission-secret` (a flag), its webhooks are `volcano-admission-service-*`,
its ConfigMaps are `volcano-*`, and with one replica of each it holds no Leases. The
object-name scan below finds nothing shared with another package.

**Re-scanned 2026-11-14 (Phase 2, design 0025 PLAT-2.1), and now a test**
(`TestVolcanoObjectNamesConflictWithNoOtherPackage`), wider than the scan below:

| What | Volcano's names | Result |
|---|---|---|
| Namespaced objects | ServiceAccounts, ConfigMaps, Services and Deployments `volcano-{admission,controllers,scheduler}*`; Issuers `volcano-selfsign`, `volcano-admission-ca`; Certificates `volcano-admission-ca`, `volcano-admission`; PrometheusRule `volcano`; ServiceMonitors `volcano-scheduler`, `volcano-controllers` | No other package declares any of them. |
| Secrets it never declares | `volcano-admission-ca`, `volcano-admission-secret` (cert-manager writes them) | Unclaimed. Volcano does not use the knative webhook framework, so `webhook-certs` (cosign, kpack, tekton, knative, spark-operator) is not its name. |
| Cluster-scoped objects | ClusterRoles/-Bindings `volcano-*`, seven `volcano-admission-service-*` webhook configurations, ten `*.volcano.sh` CRDs, `Queue/adhar-batch` | No collision. `adhar-batch` is also a PriorityClass and a package name, which are different kinds. The upstream `vcjob-editor-role`/`vcjob-viewer-role` are no longer shipped: `core/adhar-batch`'s roles are the only user-facing Volcano grants. |
| Service-link variables | `VOLCANO_{ADMISSION,CONTROLLERS,SCHEDULER}_SERVICE_*` / `_PORT*`, injected into every pod in `adhar-system` | No package reads them. The other direction cannot happen: every Volcano pod has `enableServiceLinks: false`, so `WEBHOOK_PORT` and friends never reach it. |
| Leases | `vc-scheduler`, `vc-controller-manager` (only if leader election is turned on) | None held: leader election is off, and the ClusterRoles no longer grant leases at all. |
| Hidden namespaces | the binaries default `--leader-elect-resource-namespace` and `--sharding-configmap-namespace` to `volcano-system` | Pinned to `adhar-system` by the generator, though both features are off, so the day leader election is turned on its Lease lands in the platform namespace (`TestVolcanoLivesInThePlatformNamespace`). |

Three things are still worth knowing:

| Name | Against | What happens |
|---|---|---|
| `queues` (plural) | `queues.platform.adhar.io`, the self-service `Queue` XRD | Same plural in two API groups. Nothing breaks, but `kubectl get queues` is ambiguous once Volcano is on. Write `queues.scheduling.volcano.sh` or `queues.platform.adhar.io`, as with the other names in CLAUDE.md's short-name note. |
| `jobs`, `cronjobs` (plural) | `batch/v1` | The built-in wins: rehearsed on 1.37, `kubectl get jobs` still lists `job.batch`. A Volcano Job is `vcjob`, a Volcano CronJob is `cronvcjob`. |
| `kinds: [Job, CronJob]` with no group | Kyverno rules in `adhar-policy-packs` | A rule that names a kind with no group matches Volcano's Job and CronJob too, and their pod template is at `spec.tasks[]`, not `spec.template`. All of those rules are `Audit` today, so the cost is report noise. An `Enforce` rule written that way would refuse Volcano Jobs. |

**Its webhooks use `failurePolicy: Fail`, on Volcano's own kinds only.** The binary's
built-in default also enables `/pods/mutate` and `/pods/validate`; `--enabled-admission`
leaves them out. That flag is what stops an admission outage becoming an outage of
every workload namespace (`TestVolcanoWebhooksCannotBlockAnythingButVolcanoObjects`).

## Checking for new collisions

```bash
cd platform/stack/packages
python3 - <<'PYSCAN'
import glob, re, collections
owners = collections.defaultdict(set)
for f in glob.glob('*/*/manifests/**/*.yaml', recursive=True):
    pkg = f.split('/')[1]
    for doc in open(f, errors='ignore').read().split('\n---'):
        k = re.search(r'^kind:\s*(\S+)', doc, re.M)
        n = re.search(r'^metadata:\s*\n(?:\s+\S.*\n)*?\s+name:\s*(\S+)', doc, re.M)
        if k and n and k.group(1) in ('Service','Deployment','StatefulSet',
                                      'DaemonSet','ConfigMap','Secret','ServiceAccount'):
            owners[(k.group(1), n.group(1).strip('"\''))].add(pkg)
for (kind, name), pkgs in sorted({k: v for k, v in owners.items() if len(v) > 1}.items()):
    print(f'{kind}/{name}: {", ".join(sorted(pkgs))}')
PYSCAN
```

## Related invariants

- **Packages must never ship a `kind: Namespace` object.** An app that tracks
  `Namespace/adhar-system` will delete the entire platform namespace when it is
  pruned, and a Namespace carrying `pod-security.kubernetes.io/enforce:
  restricted` blocks pod creation platform-wide. kpack, Kubeflow Pipelines
  and Tekton all vendor one; all three generators drop it (Tekton's was found
  live on 2026-09-15 as an *intermittent* "violates PodSecurity" — present only
  between a tekton sync and the next Application that rewrote the namespace's
  labels).
- **Never bundle a capability the platform already provides.** Kubeflow
  Pipelines shipped its own MinIO *and* its own Argo Workflows; both are stripped
  at generation time so it consumes the platform's.
- **Namespace references hide in env var values, CLI flags and ConfigMap data**,
  not just `namespace:` fields. A stale `OPERATOR_NAMESPACE: trivy-system`
  survived the consolidation sweep and crashlooped trivy-operator; kpack's
  `CONFIG_LOGGING_NAME` kept pointing at `config-logging` after the ConfigMap was
  renamed, which would have made it read tekton's. Grep for `value: <name>-system`,
  `--*namespace=` and `.<old-namespace>:` when adding packages.

## Object store: RustFS is primary, MinIO is disabled (2026-09-15)

RustFS (`data/rustfs`) is the platform's one S3 endpoint
(`rustfs.adhar-system.svc.cluster.local:9000`) and publishes the `root-creds`
credential every consumer reads. `data/minio` is disabled in every profile and
kept only as an opt-in alternative; its `secret-sync` Job adopts an existing
`root-creds` rather than minting one, so enabling both does not fork the
credential — but do not make both the default store. lakeFS was removed. Mimir
no longer ships its bundled MinIO (three RustFS buckets instead). Plane still
bundles `plane-minio` — the one remaining ADR-0011 exception on the data side.

RustFS S3 Tables is also the Iceberg REST catalog (`…:9000/iceberg`, prefix
`/iceberg/v1`, SigV4 with the S3 keys, warehouse = the `lakehouse` table bucket).
Trino's `iceberg` catalog, the data golden path, MLflow artifacts, OpenMetadata
ingestion and the nightly table-maintenance Operation all point there.

## Temporal Service-link env vars (2026-12-02)

`application/temporal` adds Services `temporal-frontend` and `temporal-web` to
`adhar-system`, so every pod in the namespace that keeps service links on gets
`TEMPORAL_FRONTEND_PORT=tcp://…`, `TEMPORAL_WEB_PORT=tcp://…` and siblings.
Nothing read a `TEMPORAL_*` variable when this was written, but a Temporal SDK
or CLI configured from the environment (`TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`,
…) shares that prefix: any pod in `adhar-system` that runs a Temporal client
from env must set `enableServiceLinks: false`, as cosign's `WEBHOOK_PORT`
already taught. The Temporal package's own pods already do.
