# TemporalNamespace (`temporalnamespace-local`)

The Temporal side of ONE Kubernetes namespace a Project owns
([design 0029 §6.2–§6.3](../../../../../docs/design/0029-temporal-durable-workflows.md),
ADR-0029). Not self-service: only the Project composition declares one, in
`adhar-system`, and admission policy P6 (`adhar-temporal-tenancy-origin`,
temporal package, fail-closed) refuses every other creator.

## What it composes for namespace `<ns>`  (`h` = first 10 hex of sha256(`<ns>`))

| Where | Object | Why |
|---|---|---|
| adhar-system | Job `tns-<ns>-<hash8(declaration)>` (admin-tools 1.32.2) | creates Temporal namespaces `<ns>` and `<ns>.adhar` with `--data adhar.io/project-uid="<uid>"` (JSON text, V-14), retention by tier (72h/168h/720h), archival state + the fixed URI, the §4.7 search attributes. Token: `temporal-provisioner` (temporal-system:admin); refuses BEFORE any call on a reserved name or a namespace whose data does not carry this uid (T-11); "could not describe" is never "absent" |
| adhar-system | ConfigMap `temporal-req-<h>` (label `adhar.io/temporal-tenancy-request`) | the Keycloak half (T0 V-9): the keycloak package's reconciler creates `<ns>:read` / `<ns>.adhar:read`, their composites into `team.<org>.<team>` and `orgadmin.<org>`, and client `temporal-w-<ns>-interpreter`. Only provider-kubernetes may write it (keycloak `temporal-tenancy-policy.yaml`) |
| `<ns>` | SA `adhar-durable-step` (no token), SA `adhar-durable-resource` (no Role) | step identities the interpreter fixes (INV-T15) |
| `<ns>` | ConfigMap `adhar-temporal-ca` | the frontend CA (from Secret `temporal-frontend-ca`, CA only) for team workers |
| `<ns>` | ResourceQuota `adhar-durable-requests` | 2000 each of the three request kinds |
| `<ns>` | RoleBinding `adhar-durable-approver` | `approverGroups` → ClusterRole `adhar-durable-approver` (the Project resolves Q-12) |
| `<ns>` | Role + RoleBinding `adhar-interpreter` | jobs, pods, pods/log, the four workflow kinds + status, durableworkers — **no Secrets** |
| adhar-system | SA, Password + ExternalSecret `temporal-w-<h>-interp`, Deployment `interp-<h>`, PodMonitor, CiliumNetworkPolicy, (KEDA) ScaledObject | the interpreter, only while wanted |
| adhar-system | Deployment `interp-<h>-<b8>` + Job `tns-<h>-drained-<b8>` per previous build still draining | Pinned Worker Versioning (below) |

The Namespace itself is never patched here; the Project composition stamps
`adhar.io/project-uid` and `adhar.io/temporal-namespace` on the namespaces it
already manages.

## Identity checks (the parameters are hints)

Before anything is composed: the name is not reserved (`default`, `adhar-system`,
`temporal-*`, `kube-*`, not a DNS label); the XR is in adhar-system; its
controller reference is a `Project` whose uid equals `projectUID`; that Project
(read back) has the same name, organisation and team; and the target Namespace
carries the same organisation, project (absent only on the home namespace of a
project named after its organisation), team and — when it has one — project
uid. Any mismatch is a `fail`: nothing is applied. Until the Project and the
Namespace have been read, nothing targets the namespace.

## The interpreter (D-37)

`interpreter: auto` (default) deploys it once the namespace holds a
`DurableWorkflow` or a `DurableWorker`, and keeps it from then on (sticky, read
from this XR's observed resources). `"on"` always, `"off"` removes it only after
the `tns-<h>-drain` Job finds no open execution in either namespace
(`status.interpreter.blockedBy` says so meanwhile). Quote `"on"`/`"off"` in YAML.
The image is the `manager` container of `adhar-controller-manager` (the release
the cluster runs). The KEDA ScaledObject ships with `minReplicaCount: 1` until
V-23/V-28 are verified.

## Pinned Worker Versioning (D-20, T6-4)

Every interpreter registers as a version of the Worker Deployment
`adhar-interpreter` in `<ns>.adhar`, and every run is **pinned** to the build it
started on. The build id is the platform image's last path element with `:` and
`@` made `-` (`ghcr.io/adhar-io/adhar:0.1.90` → `adhar-0.1.90`), set as
`ADHAR_TEMPORAL_BUILD_ID` with `ADHAR_TEMPORAL_DEPLOYMENT_NAME` and
`ADHAR_INTERPRETER_ROLE` (`platform/workflows/durable/versioning.go`).

- `interp-<h>` is the **current** build: the worker, the request watcher, and,
  once it polls, it makes its own version the deployment's Current Version
  (`SetWorkerDeploymentCurrentVersion` is a namespace write, which its client
  holds; the server refuses a version that is not polling yet). Its selector is
  unchanged from before versioning (selectors are immutable).
- When the image changes, the build the observed `interp-<h>` ran is kept as
  `interp-<h>-<b8>` (`b8` = first 8 hex of sha256(build id), pods named
  `adhar-interpreter-draining` so no selector overlaps), role **draining**: the
  worker only — no watcher, never promotes itself — for the runs pinned to it.
  A rollback makes the old build current again and keeps the newer one draining.
- `tns-<h>-drained-<b8>` polls `temporal worker deployment describe-version`
  every 5 minutes as the interpreter's own client and succeeds when the version
  is `drained`, `inactive` (never current) or unknown to the server; its success
  removes the draining Deployment and itself. Anything else, errors included,
  waits. It is Ready from the start: a drain lasts as long as the longest pinned
  run (continue-as-new keeps the pin), and the namespace is not unready meanwhile.
- An observed interpreter without a build id predates versioning: its runs are
  unversioned and follow the Current Version, so nothing is kept for them.
- The PodMonitor and the CiliumNetworkPolicy select both roles by
  `app.kubernetes.io/component: adhar-interpreter`. KEDA scales only the
  current build; a draining build runs one pod.

## Not here

Deletion: Crossplane runs no pipeline on delete, so the Temporal namespaces are
deprecated by the package's `temporal-tenancy-sweeper` and the Keycloak roles and
clients removed by the keycloak reconciler, each after two runs without their
XR/request. `rps` is recorded only (per-namespace RPS is server dynamic config).

Guards: `platform/controllers/adharplatform/temporal_controlplane_test.go`.
