# Adhar Troubleshooting

**What this is for:** you have an error on screen and you want the fix. Every
section below starts with the *exact text* an operator sees, then how to
confirm it, the root cause, and the recovery. It covers the `adhar up`
bootstrap, ArgoCD/GitOps, the Crossplane control plane, cloud capacity, package
and image failures, and the storage/identity saturation modes that take the
whole platform down.

Day-0/day-1 procedures (verify-healthy checklist, safe re-run, upgrade,
teardown) live in the
[User Guide §12 — Operate the platform](USER_GUIDE.md#12-operate-the-platform).
The as-built design is
[design/0001 — Management-cluster-first](design/0001-management-cluster-first.md)
(decision record: [ADR-0001](adr/0001-management-cluster-first.md)). Production
posture is in [PRODUCTION.md](PRODUCTION.md); provider-specific setup in
[PROVIDER_GUIDE.md](PROVIDER_GUIDE.md); the full DigitalOcean runbook in
[DIGITALOCEAN_PROVIDER.md](DIGITALOCEAN_PROVIDER.md).

Unless a section says otherwise, examples assume namespace `adhar-system` and
the local Kind topology (`adhar up` with no `-f`), whose default host
`adhar.localtest.me` — and every `*.adhar.localtest.me` subdomain — resolves to
`127.0.0.1`. On cloud clusters substitute your `globalSettings.defaultHost`.

---

## Symptom lookup — what you see → where to go

| What you see | Go to |
| --- | --- |
| `curl` returns **HTTP 000**; every `*.adhar.localtest.me` URL hangs | [2.1 Gateway never Programmed](#21-gateway-never-programmed-http-000) |
| ArgoCD is up but shows **no applications at all** | [2.2 No apps in ArgoCD](#22-no-apps-in-argocd-gitops-phase-never-completed) |
| `failed installing <component>: …`, a component never `Available` | [2.3 A core installer errored](#23-a-core-installer-errored-partial-foundation) |
| `Gitea not ready` / `Gitea API not responding after 5 minutes` | [2.4 Gitea slow to serve](#24-gitea-slow-to-serve-seeding-stalls) |
| `CrossplaneReady` stays false; `adhar up` keeps requeuing | [2.5 Crossplane lags provider CRDs](#25-crossplane-lags-provider-crds) |
| Status update conflict on the last reconcile before shutdown | [2.6 Status write conflict](#26-status-write-conflict-on-the-final-local-pass) |
| App stuck at **`waiting for healthy state of <resource>`**; pushing to Gitea changes nothing; `kubectl` edits revert within a minute | [3.1 Wave-stuck sync](#31-a-wave-stuck-sync-replays-the-revision-it-started-with) |
| `415 Unsupported Media Type` when terminating an operation | [3.1 Wave-stuck sync](#31-a-wave-stuck-sync-replays-the-revision-it-started-with) |
| **Every application flips `OutOfSync`** right after a Gitea push | [3.2 Monorepo sync storm](#32-every-application-goes-outofsync-after-a-push-expected) |
| Apps `Degraded`/`Progressing` for the first few minutes after bootstrap | [3.3 First-convergence churn](#33-applications-degraded-during-first-convergence) |
| ArgoCD Keycloak login → **`Invalid redirect URL`** | [3.4 Wrong `argocd-cm.url`](#34-ha-only-invalid-redirect-url-on-keycloak-login) |
| Keycloak login succeeds but the **application list is empty** (admin sees all) | [3.5 Empty RBAC policy](#35-ha-only-empty-application-list-after-a-keycloak-login) |
| The ApplicationSet disappeared and did not come back | [3.6 Re-apply the ApplicationSet](#36-the-applicationset-was-deleted) |
| `kubectl get clusterproviderconfigs.<group>` → **`No resources found`** on a healthy platform | [4.1 Zero ProviderConfigs](#41-zero-providerconfigs-crossplane-silently-skipped-them) |
| `field not declared in schema` on `spec.deletionPolicy` | [4.2 Namespaced managed resources](#42-deletionpolicy-field-not-declared-in-schema) |
| Applications hang `Terminating` forever after deleting a `Cluster` | [4.3 Teardown finalizer trap](#43-applications-hang-terminating-after-a-cluster-is-deleted) |
| `0/N nodes are available: N node(s) exceed max volume count` | [5.1 The volume attach wall](#51-exceed-max-volume-count--the-digitalocean-7-volume-wall) |
| `node(s) had volume node affinity conflict` | [5.2 Not a capacity problem](#52-volume-node-affinity-conflict--not-a-capacity-problem) |
| Autoscaler logs `holding`, or never adds a node | [5.3 The autoscaler is not scaling](#53-the-autoscaler-is-not-scaling) |
| A node flaps `NotReady`; `SystemOOM` events; containerd died | [5.4 Node OOM flaps](#54-a-node-flaps-notready-systemoom) |
| `doctl account get` → **401**, but droplets/volumes work | [5.5 Scoped DO token](#55-a-scoped-digitalocean-token-401s-on-v2account) |
| `adhar cluster list` prints **`No clusters found`** | [5.6 `cluster list` needs `--file`](#56-adhar-cluster-list-says-no-clusters-found) |
| `ImagePullBackOff` / `manifest unknown` on a `…-debian-11-rNN` tag | [6.1 Pruned Bitnami tags](#61-imagepullbackoff-on-a-bitnami--debian-11-rnn-tag) |
| `if kind is a CRD, it should be installed before calling Start` | [6.2 Chart rendered without `--include-crds`](#62-if-kind-is-a-crd-it-should-be-installed-before-calling-start) |
| `converting 'tcp://10.x.x.x:443' to type int` / `WEBHOOK_PORT` | [6.3 Service-link env injection](#63-webhook_porttcp-crashes-a-strict-env-decoder) |
| kpack webhook: `secret "webhook-certs" not found` | [6.4 kpack and cosign cannot share a namespace](#64-kpack-webhook-secret-webhook-certs-not-found) |
| `no matches for kind OCIRepository in version source.toolkit.fluxcd.io/v1beta2` | [6.5 tf-controller API skew](#65-no-matches-for-kind-ocirepository-in-version-v1beta2) |
| Webhook `certificate signed by unknown authority`; APIService discovery broken | [6.6 A chart baked its namespace](#66-a-chart-baked-its-own-namespace) |
| Scorecard job: `jq: Argument list too long` or `DeadlineExceeded` | [6.7 Scorecards](#67-the-scorecard-job-fails-or-scores-everything-the-same) |
| **Every SSO login returns 503**; Keycloak logs `Not enough disk space` | [7.1 Keycloak database full](#71-keycloak-503-on-every-login--its-database-filled) |
| `barman-cloud-wal-archive: exit status 4`, `no space left on device` | [7.2 Shared object store (RustFS) full](#72-object-store-filled--cnpg-wal-archiving-stops-platform-wide) |
| `kubectl cluster-info` cannot reach the API server at all | [8 Management-cluster outage](#8-management-cluster-outage) |
| Anything else, locally | [9 When in doubt, re-run `adhar up`](#9-when-in-doubt-re-run-adhar-up) |

---

## Contents

1. [Is it actually healthy?](#1-is-it-actually-healthy)
2. [Bootstrap phase (`adhar up`)](#2-bootstrap-phase-adhar-up)
3. [ArgoCD and GitOps](#3-argocd-and-gitops)
4. [Crossplane control plane](#4-crossplane-control-plane)
5. [Capacity and cloud provider](#5-capacity-and-cloud-provider)
6. [Packages and images](#6-packages-and-images)
7. [Storage and identity saturation](#7-storage-and-identity-saturation)
8. [Management-cluster outage](#8-management-cluster-outage)
9. [When in doubt, re-run `adhar up`](#9-when-in-doubt-re-run-adhar-up)
10. [Testing a controller change without cutting a release](#10-testing-a-controller-change-without-cutting-a-release)

---

## 1. Is it actually healthy?

Run this before diagnosing anything. It checks each phase boundary in order:
Gateway programmed → ApplicationSet present → apps converging → Gitea org
seeded → reachable through the edge. If all pass, the platform is healthy and
the problem is elsewhere (DNS, browser, one app).

```bash
# 1. Gateway is Programmed (the data path is live)
kubectl get gateway -n adhar-system adhar-gateway \
  -o custom-columns=NAME:.metadata.name,PROGRAMMED:'.status.conditions[?(@.type=="Programmed")].status'
# want: PROGRAMMED=True

# 2. Local only: the Cilium-generated edge Service is a NodePort pinned to 30080/30443
kubectl get svc -n adhar-system cilium-gateway-adhar-gateway \
  -o custom-columns=NAME:.metadata.name,TYPE:.spec.type,PORTS:.spec.ports[*].nodePort
# want: TYPE=NodePort with 30080 and 30443 (cloud: TYPE=LoadBalancer with an ADDRESS;
# Civo compute mode and the `custom` provider use the host-network Gateway, which
# has no Service at all — Envoy listens on :80/:443 on every node)

# 3. The platform ApplicationSet(s) exist and the ArgoCD->Gitea auth landed
kubectl get applicationset -n adhar-system
kubectl get svc -n adhar-system gitea-argocd

# 4. Applications are syncing/healthy
kubectl get applications -n adhar-system \
  -o custom-columns=NAME:.metadata.name,SYNC:.status.sync.status,HEALTH:.status.health.status

# 5. The 'adhar' Gitea org and its repos were seeded
#    (the admin credential lives in Secret gitea-credential; a cloud platform
#    rotates it on day 0, so do not rely on the compiled-in bootstrap password)
GITEA_POD=$(kubectl get pod -n adhar-system -l app=gitea -o jsonpath='{.items[0].metadata.name}')
GITEA_CRED=$(kubectl -n adhar-system get secret gitea-credential \
  -o go-template='{{.data.username|base64decode}}:{{.data.password|base64decode}}')
kubectl exec -n adhar-system "$GITEA_POD" -c gitea -- \
  curl -s -o /dev/null -w '%{http_code}\n' \
  -u "$GITEA_CRED" http://localhost:3000/api/v1/orgs/adhar
# want: 200

# 6. End-to-end reachability through the Gateway
curl -sk -o /dev/null -w 'HTTP %{http_code}\n' https://argocd.adhar.localtest.me:8443
# want: 200 or 3xx. HTTP 000 = TCP connects but nothing serves -> section 2.1
```

The single best summary is `adhar get status`: it renders the `AdharPlatform`
conditions (`ArgoCDReady`, `GatewayReady`, `GiteaReady`, `CrossplaneReady`,
`GitOpsReady`, aggregate `Ready`) plus per-package ArgoCD health. The raw status
carries the phase gates:

```bash
kubectl get adharplatform -n adhar-system -o yaml | less
# key gates: .status.gateway.available, .status.gitea.repositoriesCreated,
#            .status.crossplane.controlPlaneApplied, .status.autoscaling
```

> One claim `adhar get status` does **not** verify: that Crossplane can
> actually provision. Check that separately — [section 4.1](#41-zero-providerconfigs-crossplane-silently-skipped-them).

---

## 2. Bootstrap phase (`adhar up`)

The bootstrap runs in two phases (design/0001 §4):

1. **Bootstrap (imperative)** — an ordered, embedded, Server-Side-Applied
   foundation: `Gateway API CRDs → Cilium → Gateway → [CNPG, if HA] → ArgoCD →
   Gitea`.
2. **GitOps (declarative)** — seed the Gitea `packages`/`environments` repos,
   apply the ArgoCD repo auth, apply the platform ApplicationSet, then hand
   every further change to ArgoCD. Crossplane (core + control-plane
   configuration) is reconciled *after* the ApplicationSet, so a slow or
   failing control plane never holds up app deployment.

### 2.1 Gateway never Programmed (HTTP 000)

**Symptom:**

- `curl https://argocd.adhar.localtest.me:8443` returns **HTTP 000** — the TCP
  socket connects but no HTTP response comes back.
- Browsers hang or report a connection reset on every platform URL.

**Confirm:**

```bash
kubectl get gateway -n adhar-system adhar-gateway \
  -o custom-columns=NAME:.metadata.name,PROGRAMMED:'.status.conditions[?(@.type=="Programmed")].status'
# PROGRAMMED=False

kubectl get svc -n adhar-system cilium-gateway-adhar-gateway
# TYPE=LoadBalancer  EXTERNAL-IP=<pending>  PORT(S)=80:3xxxx/TCP,443:3yyyy/TCP

kubectl get ciliumgatewayclassconfig
# No resources found   <- the root cause
```

**Root cause** — the Gateway manifest embeds a `CiliumGatewayClassConfig` that
selects `service.type: NodePort` so Kind's host port-mapping works. Its CRD
(`ciliumgatewayclassconfigs.cilium.io`) is installed asynchronously by Cilium in
the *previous* step, and `applyManifest` deliberately skips objects whose CRD is
not yet registered (a bootstrap tolerance — design/0001 §5.1). Applied too
early, the config is dropped, Cilium defaults the Service to `LoadBalancer`,
and on Kind its external IP stays `<pending>` forever.

**Fix** — the safe path is to re-run `adhar up` (the Gateway reconciler re-runs
because `Gateway.Available` was never set). The surgical recovery:

```bash
kubectl apply -f platform/controllers/adharplatform/resources/gateway/gateway.yaml
kubectl get ciliumgatewayclassconfig            # expect one entry now

# Pin the node ports Cilium will not set itself:
# port index 0 -> 30080 (HTTP), 1 -> 30443 (HTTPS), 2 -> 8443 (alt HTTPS)
kubectl patch svc -n adhar-system cilium-gateway-adhar-gateway --type=json -p='[
  {"op":"replace","path":"/spec/ports/0/nodePort","value":30080},
  {"op":"replace","path":"/spec/ports/1/nodePort","value":30443},
  {"op":"replace","path":"/spec/ports/2/nodePort","value":8443}
]'

kubectl get gateway -n adhar-system adhar-gateway -w \
  -o custom-columns=NAME:.metadata.name,PROGRAMMED:'.status.conditions[?(@.type=="Programmed")].status'
```

If the Service is still `LoadBalancer` after the apply, the CRD had not
established — wait for `kubectl get crd ciliumgatewayclassconfigs.cilium.io` and
re-apply.

### 2.2 No apps in ArgoCD (GitOps phase never completed)

**Symptom** — ArgoCD is healthy but the UI shows no applications;
`kubectl get applicationset,applications -n adhar-system` returns nothing.

**Confirm:**

```bash
kubectl get applicationset,applications -n adhar-system   # No resources found
kubectl get svc -n adhar-system gitea-argocd              # not found = repo auth never applied

GITEA_POD=$(kubectl get pod -n adhar-system -l app=gitea -o jsonpath='{.items[0].metadata.name}')
GITEA_CRED=$(kubectl -n adhar-system get secret gitea-credential \
  -o go-template='{{.data.username|base64decode}}:{{.data.password|base64decode}}')
kubectl exec -n adhar-system "$GITEA_POD" -c gitea -- \
  curl -s -o /dev/null -w '%{http_code}\n' \
  -u "$GITEA_CRED" http://localhost:3000/api/v1/orgs/adhar
# 404 -> the org was never seeded

kubectl get adharplatform -n adhar-system -o jsonpath='{.items[0].status.gitea}{"\n"}'
# repositoriesCreated will be false/absent
```

**Root cause** — the bootstrap exited (or was interrupted) before the GitOps
phase completed. In local mode the controller runs in-process with
`ExitOnSync=true` and is ephemeral: once the process is gone nothing retries
(design/0001 §4.1, §9).

**Fix** — re-run `adhar up` **without** `--recreate`. It reuses the healthy
cluster and resumes from the pending gate (`RepositoriesCreated`); satisfied
gates short-circuit.

**Prevention** — `shouldShutDown` refuses to exit until `RepositoriesCreated`,
`Gateway.Available`, `ControlPlaneApplied` *and* `isPlatformAlreadyDeployed`
(the Gitea, Argo CD server and Crossplane Deployments ready, plus ≥1
ApplicationSet) all hold, so a clean run cannot report success with an empty
ArgoCD.

### 2.3 A core installer errored (partial foundation)

**Symptom** — `adhar up` logs `failed installing <component>: …` and requeues;
one of Gateway / ArgoCD / Gitea / Crossplane never reaches `Available`.

**Confirm:**

```bash
kubectl get adharplatform -n adhar-system -o jsonpath='{.items[0].status}{"\n"}'
kubectl get pods -n adhar-system                 # find the crashlooping/pending core pod
kubectl describe pod -n adhar-system <pod>
```

**Root cause** — an installer in the ordered slice returned an error (image
pull, admission webhook, resource pressure). Installs are ordered, so an early
failure (Cilium) blocks everything after it.

**Fix** — usually self-heals on requeue: every installer is idempotent
Server-Side Apply (`FieldManager="adhar"`, `ForceOwnership`), so the whole
ordered slice re-runs and re-adopts applied objects. If it does not converge,
`adhar up`; if the node is resource-starved, `adhar up --recreate`.

### 2.4 Gitea slow to serve (seeding stalls)

**Symptom** — bootstrap sits at "Setting up GitOps repositories…" and logs
`Gitea not ready` / `Gitea API not responding after 5 minutes`.

**Confirm:**

```bash
kubectl get deploy,pods -n adhar-system -l app=gitea
GITEA_POD=$(kubectl get pod -n adhar-system -l app=gitea -o jsonpath='{.items[0].metadata.name}')
kubectl exec -n adhar-system "$GITEA_POD" -c gitea -- curl -sf http://localhost:3000/api/healthz
kubectl logs -n adhar-system "$GITEA_POD" -c gitea --tail=50
```

**Root cause** — Gitea's deployment/pod/API took longer than the seeding step's
budget (slow disk, image pull, or in HA mode a CNPG database still
initialising). Seeding never races an unready API: `waitForGiteaReady` blocks on
deployment ready (up to 10 minutes) → pods Ready → an in-pod `GET /api/healthz`
(not `/api/v1/version`, which answers 401 because Gitea requires sign-in for
every `/api/v1` route).

**Fix:**

```bash
kubectl rollout status deploy/gitea -n adhar-system --timeout=10m
adhar up                                   # resume seeding once Gitea serves
```

If Gitea is `CrashLoopBackOff`, check its logs and PVC; on HA confirm the CNPG
cluster is healthy (`kubectl get cluster -n adhar-system`).

### 2.5 Crossplane lags provider CRDs

**Symptom** — the foundation is up and ArgoCD has apps, but `adhar up` keeps
requeuing and `CrossplaneReady` stays false.

**Confirm:**

```bash
kubectl get adharplatform -n adhar-system -o jsonpath='{.items[0].status.crossplane}{"\n"}'
# available:true but controlPlaneApplied:false
kubectl get pkg -A                          # provider/configuration package health
```

**Root cause** — Crossplane reports `Available` as soon as its deployment is up,
but the kubernetes/helm `ClusterProviderConfig`s only apply once their provider
CRDs register, a minute or two later.

**Fix** — wait. The reconcile loop issues an explicit 15s requeue for this gate.
If it never clears, inspect `kubectl get pkg -A` and
`kubectl describe adharplatform -n adhar-system`. Once it *does* clear, still
verify [4.1](#41-zero-providerconfigs-crossplane-silently-skipped-them).

### 2.6 Status write conflict on the final local pass

**Symptom** — rare: the last reconcile before shutdown logs a status update
conflict, and you are unsure whether `Ready` / `RepositoriesCreated` /
`ControlPlaneApplied` survived.

**Confirm:**

```bash
kubectl get adharplatform -n adhar-system -o yaml | grep -A30 'conditions:'
```

**Fix** — none required. `postProcessReconcile` persists status through
`retry.RetryOnConflict`, re-reading and re-applying, so the flags survive the
controller exiting. If a field does look stale, a plain `adhar up` re-run
reconciles it back.

---

## 3. ArgoCD and GitOps

### 3.1 A wave-stuck sync replays the revision it started with

**Symptom** — the most confusing failure on the platform. An Application's
operation sits at:

```text
waiting for healthy state of <group>/<kind>/<name>
```

and then:

- pushing a fix to Gitea **changes nothing** — the app keeps failing on the old
  manifest;
- any `kubectl set image` / `kubectl patch` you make is **reverted within a
  minute**, which reads like `selfHeal` fighting you;
- `kubectl patch application <app> --type merge -p '{"operation":null}'` does
  **not** clear it;
- patching the `status` subresource fails with
  `applications.argoproj.io not found`.

**Root cause** — the in-flight operation is pinned to the revision it started
with and keeps **re-applying those stale manifests** until it is terminated. It
is not selfHeal, and it is not a Git problem: new commits are simply not part of
the running operation. Changing sync options on the ApplicationSet does not
affect an operation already in flight either.

**Fix — terminate through the API, then hard-refresh.** The
`content-type: application/json` header is **mandatory**; without it the
terminate returns `415 Unsupported Media Type`.

```bash
kubectl -n adhar-system port-forward svc/argo-cd-argocd-server 18455:80 >/dev/null &

PW=$(kubectl -n adhar-system get secret argocd-initial-admin-secret \
      -o jsonpath='{.data.password}' | base64 -d)
TOK=$(curl -s -X POST localhost:18455/api/v1/session \
      -H 'content-type: application/json' \
      --data "$(jq -nc --arg p "$PW" '{username:"admin",password:$p}')" | jq -r .token)

# Terminate the stuck operation (415 without the content-type header)
curl -s -X DELETE -H "Authorization: Bearer $TOK" -H 'content-type: application/json' \
  localhost:18455/api/v1/applications/<app>/operation

# Recompute from current main and re-sync
kubectl -n adhar-system annotate application <app> \
  argocd.argoproj.io/refresh=hard --overwrite
```

The next sync recomputes from current `main` and applies within a minute.

> If `.operation` was already nulled by hand and the app is wedged with
> `status.operationState.phase=Running`, some ArgoCD versions let you clear it
> with a merge patch on the status subresource
> (`{"status":{"operationState":null}}`); on others the subresource is not
> patchable and the API terminate above is the only route. Terminate first.

### 3.2 Every application goes OutOfSync after a push (expected)

**Symptom** — you push one small fix to the `adhar/packages` repo in Gitea and
**all ~80 Applications** immediately flip to `OutOfSync`, each logging
`Initiated automated sync to <new sha>`. It looks like the platform broke.

**Root cause** — it did not. Every platform Application tracks the *whole*
`adhar/packages` monorepo at `HEAD`, so one commit invalidates every app's
target revision. Apps with PostSync hooks (`harbor-oidc-config`, the Keycloak
config Jobs, …) stay `OutOfSync`/`Progressing` until their hook Jobs finish.

**Expected duration:** roughly **5–15 minutes**, ~10 minutes typical on a cloud
cluster.

Live-vs-target diffs shown during that window are API-server defaults
(HTTPRoute `group`/`kind`/`weight`, StatefulSet defaults) and disappear when the
sync completes. Server-side diff
(`argocd.argoproj.io/compare-options: ServerSideDiff=true`) does **not**
shortcut this — do not chase it.

**What to do** — wait for the wave to drain before judging app health. Only
investigate an app still `Degraded` after the storm settles.

### 3.3 Applications Degraded during first convergence

**Symptom** — after bootstrap several apps show `OutOfSync` or
`Degraded`/`Progressing` for the first few minutes.

**Root cause** — normal early convergence. The curated local profile (the apps
selected by the ApplicationSet's `enabled: "true"` filter) is still rolling out.
CNPG-backed databases wait on the operator and PVC binding; Keycloak takes 2–3
minutes for its first boot.

**Fix** — wait 3–5 minutes, then:

```bash
adhar get status
kubectl describe application -n adhar-system <app-name>
kubectl get events -n adhar-system --sort-by=.lastTimestamp | tail -30
```

Common *persistent* causes: a CNPG `Cluster` that force-fails sync without the
`ServerSideApply=true` sync option; an image pull error
([6.1](#61-imagepullbackoff-on-a-bitnami--debian-11-rnn-tag)); a PVC that cannot
bind ([5.1](#51-exceed-max-volume-count--the-digitalocean-7-volume-wall)).

### 3.4 HA only: `Invalid redirect URL` on Keycloak login

**Symptom** — on an HA cluster (`--ha` / `enableHAMode: true`), logging into
ArgoCD through Keycloak fails with **`Invalid redirect URL`**. The local admin
login works.

**Confirm:**

```bash
kubectl -n adhar-system get cm argocd-cm -o jsonpath='{.data.url}{"\n"}'
# a wrong value looks like: https://argocd.example.com
```

**Root cause** — ArgoCD builds the OIDC `redirect_uri` from `argocd-cm.url`. The
HA install manifest once shipped a placeholder host instead of the templated
`https://argocd.<host><portSuffix>`, so Keycloak rejected the callback. Fixed in
both installs; any cluster bootstrapped with an older binary still carries it.

**Fix (live)**

```bash
kubectl -n adhar-system patch cm argocd-cm --type merge \
  -p '{"data":{"url":"https://argocd.<your-defaultHost>"}}'
kubectl -n adhar-system rollout restart deploy/argo-cd-argocd-server
```

Then verify: `GET /api/v1/session/userinfo` should return `loggedIn: true` with
your Keycloak groups.

**Class of bug worth remembering:** *any* field that differs between the HA and
non-HA foundation manifests is a latent production-only defect. When editing
`hack/argocd/values*.yaml`, diff the `{{ .Host }}` markers between `install.yaml`
and `install-ha.yaml`.

### 3.5 HA only: empty application list after a Keycloak login

**Symptom** — a Keycloak user logs into ArgoCD successfully and sees **zero
applications**, while the local `admin` sees all of them. This reads exactly
like "the cluster was torn down".

**Confirm:**

```bash
kubectl -n adhar-system get cm argocd-rbac-cm -o jsonpath='{.data.policy\.csv}{"\n"}'
# empty output = the bug
```

**Root cause** — the HA install shipped an empty `argocd-rbac-cm.policy.csv`
(the HA values file lacked `configs.rbac.policy.csv`), so no Keycloak group
mapped to any role and every SSO user saw an empty, permission-filtered list.
Fixed in both installs.

**Fix (live)** — restore the shipped group→role mapping (the `policy.csv` in
`hack/argocd/values.yaml`) and restart the server:

```bash
kubectl -n adhar-system patch cm argocd-rbac-cm --type merge -p '{"data":{"policy.csv":
"p, role:platform-developer, applications, get, */*, allow\np, role:platform-developer, applications, sync, */*, allow\np, role:platform-developer, applications, action/*, */*, allow\np, role:platform-developer, logs, get, */*, allow\np, role:platform-developer, repositories, get, *, allow\np, role:platform-developer, projects, get, *, allow\np, role:platform-developer, clusters, get, *, allow\ng, platform-admin, role:admin\ng, platform-developer, role:platform-developer\ng, platform-viewer, role:readonly\n"}}'
kubectl -n adhar-system rollout restart deploy/argo-cd-argocd-server
```

### 3.6 The ApplicationSet was deleted

Since v0.1.54 the platform ApplicationSet is itself owned by an Argo CD
Application, `adhar-platform-applicationset`, which syncs `applicationset.yaml`
from the `adhar/packages` repo with `selfHeal: true` — that file is also what
the Console Marketplace commits to when it enables or disables a package. A
deleted ApplicationSet therefore comes back on that Application's next sync:

```bash
kubectl -n adhar-system get application adhar-platform-applicationset
kubectl -n adhar-system annotate application adhar-platform-applicationset \
  argocd.argoproj.io/refresh=hard --overwrite      # restore it now
```

If that Application is gone too (or the cluster predates v0.1.54), re-run the
CLI bootstrap rather than applying files by hand: `adhar up` locally, or
`adhar upgrade` on a cloud cluster. Both re-apply the ArgoCD repo auth, create
the ApplicationSet only if it is missing, and re-apply
`adhar-platform-applicationset`, the workload-cluster ApplicationSet and the
service-adopter ApplicationSet. `adhar upgrade` also force-pushes the whole
stack to Gitea, so preview it with `adhar upgrade --diff-only` first. (The stack
is built into the binary; to inspect the exact files it applies,
`adhar stack export <dir>`.)

---

## 4. Crossplane control plane

### 4.1 Zero ProviderConfigs (Crossplane silently skipped them)

**Symptom** — the platform reports healthy,
`.status.crossplane.controlPlaneApplied` is `true`, and yet **nothing can be
provisioned**. Every XR sits unready; the providers have no configuration to
use.

**Confirm** — this is the check that matters, and `adhar get status` does not
make it for you:

```bash
kubectl get clusterproviderconfigs.kubernetes.m.crossplane.io
kubectl get clusterproviderconfigs.helm.m.crossplane.io
kubectl get clusterproviderconfigs.aws.m.upbound.io       # per cloud family in use
# "No resources found" for every group == the failure
```

**Root cause** — `applyManifestOwned` treated `meta.IsNoMatchError` ("the CRD is
not registered yet") as *skip with a warning*. On a fresh cluster the
kubernetes / helm / cloud `ClusterProviderConfig`s are applied while the
provider packages are still installing, so they all NoMatch and are dropped.
`applyControlPlaneConfiguration` still returned nil, the reconciler set
`ControlPlaneApplied: true`, and that one-shot gate then prevented the step from
ever running again. The warning scrolls past in the bootstrap log and the
platform looks fine.

**Fixed in the controller** — the providers/config step now uses
`applyManifestStrict` / `applyEmbeddedManifestsStrict` (NoMatch is a hard
error), and `applyCloudProviders` is fatal rather than best-effort. The
ApplicationSet is applied earlier in the reconcile, so failing here delays
nothing else.

**Fix on an affected cluster** — re-apply the control-plane configuration with a
binary that has the strict path, or apply the ProviderConfigs directly from
`platform/controlplane/configuration/providers/`, then confirm with the commands
above.

**Rule:** on any cluster where Crossplane is expected to work, check
`kubectl get clusterproviderconfigs.<group>` before believing
`ControlPlaneApplied`.

### 4.2 `deletionPolicy: field not declared in schema`

**Symptom** — a Composition fails to render or the managed resource is rejected
with `field not declared in schema` pointing at `spec.deletionPolicy`.

**Root cause** — Crossplane v2 **namespaced** (`.m`) managed resources expose
only `forProvider`, `initProvider`, `managementPolicies`, `providerConfigRef`
and `writeConnectionSecretToRef`. There is no `deletionPolicy`.

**Fix** — express "keep it on delete" as management policies instead:

```yaml
managementPolicies: ["Observe", "Create", "Update", "LateInitialize"]
```

Every shipped composition does this now — the namespaced cluster compositions
first, and the `database/` (`aws-rds-postgresql`, `gcp-cloudsql`, `azure-sql`)
and `network/` (`aws-vpc`, `azure-vnet`, `gcp-vpc`) ones since v0.1.12, which
map the XR's `deletionPolicy: Orphan|Retain` parameter onto management
policies. If you see this error, it is from a composition of your own.

Related: **DOKS version slugs expire.** A hard-coded fallback such as
`1.33.1-do.3` eventually stops existing. Query
`doctl kubernetes options versions` rather than trusting a default.

### 4.3 Applications hang `Terminating` after a `Cluster` is deleted

**Symptom** — you delete a `Cluster`, and the ArgoCD Applications that
targeted that workload cluster hang in `Terminating` forever.

**Root cause** — deleting the XR removes the ArgoCD cluster-registration Secret
at the same instant as the cluster itself, so `resources-finalizer.argoproj.io`
on those Applications can never reach the (now gone) API server to prune.

**Fix** — clear the finalizers by hand:

```bash
kubectl -n adhar-system patch application <app> --type merge \
  -p '{"metadata":{"finalizers":[]}}'
```

**Correct order for a planned teardown:** prune the Applications first, then
deregister the cluster, then delete the XR — or drop the cascade finalizer when
the whole plane is being destroyed.

---

## 5. Capacity and cloud provider

<a id="51-exceed-max-volume-count--the-digitalocean-7-volume-wall"></a>

### 5.1 `exceed max volume count` — the per-VM volume attach wall

**Symptom:**

```text
0/3 nodes are available: 3 node(s) exceed max volume count.
```

Pods stay `Pending`; new StatefulSets never start. You check CPU and memory and
they look fine — that is the point.

**Root cause** — **every cloud caps how many block volumes one VM can attach,**
and the cap is small: 7 per DigitalOcean droplet, 4 on an Azure
`Standard_E2bds_v5`, 8 on a `Standard_E4bds_v5`, 16 only from 8 vCPU up. The
enabled packages ask for ~90 PersistentVolumeClaims, so if block storage is the
default class the cluster runs out of *attachment slots* long before CPU or
memory. **This is the platform's first capacity wall on every cloud**, and it
does not look like one: an Azure 1 + 4 cluster stalled here at 39 of 75 apps
while the unschedulable pods asked for 1.6 CPU cores between them.

**First check whether it should be happening at all.** Since the default
StorageClass became node-local this should be rare:

```bash
kubectl get sc                        # adhar-local must be the default
kubectl get pvc -A -o custom-columns='NAME:.metadata.name,SC:.spec.storageClassName,PHASE:.status.phase'
```

A Pending claim on `adhar-block` that did not ask for block storage means the
default was wrong when the claim was created. `spec.storageClassName` is
**immutable**, so such a claim has to be deleted to move — its controller
recreates it on the current default. On a cluster where many claims are already on
block, a fresh `adhar up` is cleaner than a half-migration.

**To see the real ceiling and how much of it is used:**

```bash
kubectl get csinodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.drivers[0].allocatable.count}{"\n"}{end}'
kubectl get volumeattachments -o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' | sort | uniq -c
```

If attachments equal the allocatable count, stop looking at CPU. Note the Azure
disk CSI node plugin **caches the limit at startup**: after resizing a VM you must
delete its `csi-azuredisk-node` pod or CSINode keeps reporting the old number.

**Fix** — for volumes that genuinely need block storage, add workers; each new
machine brings its own slots.

```bash
adhar cluster scale <cluster> --workers 10 -p digitalocean -f config.yaml
```

Or let the node autoscaler do it: `exceed max volume count` is in the
autoscaler's `capacityShortageMarkers`, so it is treated as a scale-up trigger.
Growing out of it with block storage alone is expensive, though — 90 attach slots
on four nodes means 16-vCPU machines bought for their disk slots, ~64 vCPU for a
workload whose pods fit in 18. That is why the default class is node-local.

### 5.2 `volume node affinity conflict` — not a capacity problem

**Symptom:**

```text
node(s) had volume node affinity conflict
… didn't find available persistent volumes to bind
```

**Root cause** — the volume is pinned to a zone/node the pod cannot use, or it
is unbound. Another identical droplet would **not** fix it, which is why the
autoscaler deliberately does *not* treat this message as a scale-up trigger.

**Fix** — look at the PV's `nodeAffinity` and the StorageClass
`volumeBindingMode`; move or recreate the claim, do not add nodes.

### 5.3 The autoscaler is not scaling

**Symptom** — pods are `Pending`, or the cluster is clearly idle, and nothing
happens. The status reason explains why:

```text
ScalingUp    1 pod(s) unschedulable for capacity (e.g. adhar-system/oncall-redis-master-0); adding a worker (4/10)
ScalingDown  cluster idle for 1h40m46s (cpu=21% memory=27%); removing adhar-dev-workers-9 (9->8 workers)
holding      cluster idle but a worker was removed recently; holding
```

**Confirm:**

```bash
kubectl get adharplatform -n adhar-system -o jsonpath='{.items[0].status.autoscaling}{"\n"}'
# workers, lastScaleUp, lastScaleDown, underutilizedSince, lastReason
```

**Reasons it legitimately does nothing:**

| `lastReason` says | Meaning |
| --- | --- |
| `… but maxWorkers=N reached` | The spend ceiling. Raise `autoscaling.maxWorkers`. |
| `… waiting out the 3m scale-up cooldown` | `scaleUpCooldown` since the last addition. |
| `utilization cpu=…% memory=…% at or above the 50% scale-down threshold` | Busy enough to keep every node. |
| `cluster idle for Xs of the required 10m` | `scaleDownDelay` has not elapsed. |
| `cluster idle … but minWorkers=N reached` | The floor. |
| `cluster idle but a worker was added/removed recently; holding` | **Guard 1** — one move per delay window, so the cluster settles. |
| `cluster idle but every worker joined too recently to retire` | A freshly joined worker is never the one removed. |
| `cluster idle but no worker is safe to drain: pod <ns>/<name> holds ReadWriteOnce volume <claim>` | **Guard 2** — a node hosting a ReadWriteOnce volume is never retired; the volume is attached to that machine. The same message names a pod annotated `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` or one not managed by a controller. |
| `… no worker is safe to drain: <node>: holds node-local volume of <claim> (its data lives on this machine)` | **Guard 3** (v0.1.76) — a node holding any bound `adhar-local` PersistentVolume is never a candidate, wherever its pod currently runs. |

**Pending pods that are deliberately not scale-up triggers** — taints, node
affinity no current worker satisfies, and `volume node affinity conflict`. A new
worker is a clone of the existing ones, so a constraint none of them satisfies
cannot be fixed by buying another.

Scale-up is always evaluated before scale-down: a cluster that is
simultaneously "idle on average" and unable to schedule a pod has a
fragmentation problem, and removing a node makes it worse.

**A worker left cordoned.** The autoscaler marks its own cordon with the
annotation `adhar.io/autoscaler-cordoned-at`, lifts it when node removal fails
after a successful drain, and on every tick lifts any of its marked cordons older
than the drain timeout plus 25 minutes (v0.1.76). A cordon *without* that annotation is
an operator's and is never touched — `kubectl uncordon <node>` it yourself. On
older releases a scale-down cut short could strand a cordoned node holding
node-local volumes (Harbor's database, for one), leaving those pods Pending; the
remedy there is the same `kubectl uncordon`.

Configuration and defaults are in [PROVIDER_GUIDE §3](PROVIDER_GUIDE.md#3-node-autoscaling).

### 5.4 A node flaps `NotReady` (SystemOOM)

**Symptom** — a worker goes `NotReady`; `kubectl get events` shows `SystemOOM`;
whatever stateful pod lived there goes down with it. On a badly saturated node
containerd itself can be the victim.

**Root cause** — eBPF agents are the usual casualties on saturated 16 GiB nodes
(beyla first, then tempo). Once the kubelet or containerd is starved the node
drops out and takes its pods with it.

**Fix:**

```bash
# on the node, over SSH
sudo systemctl restart containerd kubelet
```

Then relieve the pressure: add workers ([5.1](#51-exceed-max-volume-count--the-digitalocean-7-volume-wall))
and make sure memory-hungry agents carry limits (beyla — off by default, opt-in —
ships a 2 GiB limit for exactly this reason; 1 GiB OOM-looped it on a busy
cluster).

### 5.5 A scoped DigitalOcean token 401s on `/v2/account`

**Symptom:**

```text
doctl account get
Error: GET https://api.digitalocean.com/v2/account: 401 Unable to authenticate you
```

…while droplets, volumes, load balancers, VPCs, DNS and Kubernetes all work
fine with the same token.

**Root cause** — a **scoped** DigitalOcean token. `/v2/account` and
`/v2/projects` are outside its scopes; the endpoints the platform actually uses
are not. **Never conclude a token is revoked from an account-endpoint 401** —
probe an endpoint the platform uses.

**Second trap:** `doctl` **ignores** both `DIGITALOCEAN_ACCESS_TOKEN` and `-t`
when its config file has a `context:` set. Force the default context:

```bash
doctl --context default -t "$TOKEN" compute droplet list
```

Adhar itself accepts `DIGITALOCEAN_TOKEN` or `DIGITALOCEAN_ACCESS_TOKEN`.

> If the CLI's own token is gone, a live cluster still holds a working one in
> the `adhar-dns-provider` Secret (`DO_TOKEN`) in `adhar-system` — enough to run
> `adhar cluster delete`.

### 5.6 `adhar cluster list` says "No clusters found"

**Symptom:**

```text
$ adhar cluster list
Listing clusters across all providers...

No clusters found
```

…for a cluster you know is running.

**Root cause** — **`adhar cluster list` requires `--file <config>`.** Without
it, it loads the default config, which on most machines declares no cloud
provider at all, queries nothing, and reports "No clusters found" — which reads
like your clusters are gone.

**Fix:**

```bash
adhar cluster list --file config.yaml
```

`adhar cluster delete`, `adhar cluster scale` and `adhar cluster upgrade` take
the same config file (`--file` / `-f` on all of them; `cluster delete` spells
out `--force`, which has no short form).

---

## 6. Packages and images

### 6.1 `ImagePullBackOff` on a Bitnami `-debian-11-rNN` tag

**Symptom:**

```text
Failed to pull image "docker.io/bitnami/redis:6.2.7-debian-11-r11": manifest unknown
ImagePullBackOff
```

Typically in a Bitnami **subchart** — mariadb, rabbitmq or redis under another
package (Grafana OnCall is the one in this platform).

**Root cause** — Bitnami pruned those historical `-debian-11-rNN` tags from
`docker.io/bitnami`. The chart still pins them.

**Fix** — the identical images live in **`bitnamilegacy`** under the **same
tags**. Repoint the repository, not the tag:

```text
docker.io/bitnami/redis:6.2.7-debian-11-r11
docker.io/bitnamilegacy/redis:6.2.7-debian-11-r11
```

Already applied to the oncall package's three subchart images. Any new Bitnami
subchart with a pinned `-debian-11-*` tag needs the same treatment in its
`values.yaml` and a re-render.

### 6.2 `if kind is a CRD, it should be installed before calling Start`

**Symptom:**

```text
if kind is a CRD, it should be installed before calling Start
{"kind": "<YourKind>.<your.group>"}
```

…and the controller crash-loops forever. `kubectl get crd | grep <group>`
returns nothing.

**Root cause** — the package's manifests were rendered by `helm template`
**without `--include-crds`**. Helm omits a chart's `crds/` directory by default,
so the render contains zero CustomResourceDefinitions and the controller cannot
build a cache for a kind the API server has never heard of.

**Fix** — add `--include-crds` to the package's `generate-manifests.sh` and
re-render:

```bash
helm template --namespace adhar-system <name> <repo>/<chart> \
  -f values.yaml --version ${CHART_VERSION} --include-crds >> manifests/install.yaml
```

Then push to Gitea and let ArgoCD sync
([3.2](#32-every-application-goes-outofsync-after-a-push-expected) explains what
you will see next). Check any package whose chart ships a `crds/` directory.

### 6.3 `WEBHOOK_PORT=tcp://…` crashes a strict env decoder

**Symptom:**

```text
assigning WEBHOOK_PORT to WebhookPort: converting 'tcp://10.107.33.255:443' to type int
```

A pod that has nothing to do with webhooks panics at start-up.

**Root cause** — Kubernetes injects a `<NAME>_PORT` environment variable for
**every Service in the pod's namespace**. Since every platform package lives in
`adhar-system` (ADR-0011), cosign's policy-controller contributes
`Service/webhook`, which becomes `WEBHOOK_PORT=tcp://<clusterIP>:443`. Any pod
that decodes env strictly (envconfig reading `WEBHOOK_PORT` as an integer)
crashes. cosign hardcodes that Service name in its binary, so the *consumer* has
to opt out. (`cosign` is disabled in both shipped profiles — see
[6.4](#64-kpack-webhook-secret-webhook-certs-not-found) — so this bites when you
enable it, or when another package ships a Service with a generic name.)

**Fix** — set `enableServiceLinks: false` on the affected pod spec:

```yaml
spec:
  template:
    spec:
      enableServiceLinks: false
```

Applied to the Litmus workloads in its `generate-manifests.sh`. **Any new
package that parses environment variables strictly needs the same.** A component
that pins the variable itself as a container env var is safe — container env
beats service-link injection (that is why Tekton is fine next to cosign).

### 6.4 kpack webhook: `secret "webhook-certs" not found`

**Symptom** — `kpack-webhook` crash-loops (100+ restarts) with
`secret "webhook-certs" not found`, or a knative webhook presents a certificate
for the wrong SAN.

**Root cause** — kpack's `cmd/webhook/main.go` **and** sigstore
policy-controller's both hardcode `webhook.Options{SecretName: "webhook-certs"}`.
Two knative webhooks sharing one namespace fight over one Secret and one of them
ends up with a cert for the wrong SAN. Renaming kpack's Secret in the manifest
does not work either — the name is compiled into the binary.

**Fix / why it is designed this way** — since 2026-09-19 `buildpack` (kpack)
installs into `adhar-system` like every other package (ADR-0011), so the two
cannot coexist there. `cosign` (the policy-controller) is therefore
`stability: beta` and **disabled in both profiles**; image signatures are
enforced instead by the `adhar-supply-chain-kyverno` ImageValidatingPolicy
`verify-supply-chain-images`, against the same cosign key. If you see this
error, someone enabled `cosign` — disable it again rather than moving either
package to another namespace.

**Before moving any knative-framework webhook** (kpack, cosign, tekton,
knative-serving) into a shared namespace, check `SecretName`/`ServiceName` in
its `cmd/webhook/main.go`, and keep
`platform/stack/packages/CONFLICTS.md` and ADR-0011 in sync.

### 6.5 `no matches for kind OCIRepository in version …/v1beta2`

**Symptom:**

```text
no matches for kind "OCIRepository" in version "source.toolkit.fluxcd.io/v1beta2"
```

…and ArgoCD retries the whole application.

**Root cause** — the tf-controller chart emits an `OCIRepository` at
`source.toolkit.fluxcd.io/v1beta2` while the bundled Flux CRDs serve only `v1`.

**Fix** — fixed in v0.1.17 by moving to tofu-controller 0.16 (chart
`0.16.5`), which renders `v1`. The terraform package's `generate-manifests.sh`
still repins any `v1beta2` source object to `v1` after rendering as a guard
against a future chart bump; if you re-render the chart by hand, apply the same
rewrite.

### 6.6 A chart baked its own namespace

**Symptom** — varies by chart, and all of them are confusing:

- `certificate signed by unknown authority` from a webhook, and every
  cert-manager custom resource fails (`inject-ca-from-secret: cert-manager/…`);
- APIService discovery breaks for `kubectl` *and* ArgoCD (a chart-shipped
  APIService cert SAN still points at its old namespace);
- CRDs annotated with a foreign namespace (`kamaji-system/…`).

**Root cause** — the chart hardcodes its default namespace into CA-injection
annotations, APIService SANs or CRD annotations, so rendering it into
`adhar-system` leaves dangling references.

**Fix** — regenerate the package with `--namespace adhar-system` and `sed` the
CRD annotations, then grep the generated manifest for foreign namespaces before
committing:

```bash
grep -nE '(cert-manager|kamaji-system|kpack-system)/' manifests/install.yaml
```

### 6.7 The scorecard job fails, or scores everything the same

**Symptoms and causes:**

| Symptom | Cause and fix |
| --- | --- |
| `jq: Argument list too long` | Payloads passed with `--argjson`; real ones are megabytes (PolicyReports alone 3.6 MB). Write each payload to a file and bind with `--slurpfile` (yields an *array*, so unwrap with `[0]`). |
| `DeadlineExceeded` on the CronJob | The program rescanned every payload once per service. Project each payload to the fields used and index it in one linear pass, so per-service work is O(1); raise the container CPU limit above 250m — jq is CPU-bound. |
| Every service scores "stateful with backups, exposed" | Attribution was keyed on the destination namespace, and since every package lives in `adhar-system` each service inherited the whole platform's PolicyReports, HTTPRoutes and CNPG clusters. Attribute to `Application.status.resources` (ArgoCD's own inventory) instead. |
| A DaemonSet-only component is ungradable | The workload query listed only Deployments and StatefulSets. Include DaemonSets (alloy and the eBPF agents). |
| `jq: syntax error, unexpected end of file (Unix shell quoting issues?)` | The scoring program lives in a single-quoted bash string inside a ConfigMap; an apostrophe **in a comment** terminates the string. Keep the jq program apostrophe-free. |

**After changing the scorer, run it for real and inspect per-service
`signals[]`, not just the grades** — a plausible grade distribution hid the
attribution bug:

```bash
kubectl -n adhar-system create job --from=cronjob/adhar-scorecard-scorer scorecard-manual
kubectl -n adhar-system get cm adhar-scorecards -o yaml | less
```

---

## 7. Storage and identity saturation

These two failures are the platform's widest blast radius, and they are linked:
the second one causes the first.

### 7.1 Keycloak 503 on every login — its database filled

**Symptom** — **every SSO login on the platform returns 503.** ArgoCD, Grafana,
the Console, Harbor — everything that federates to Keycloak. Keycloak's own logs
show PostgreSQL errors; the CNPG cluster reports `Not enough disk space`.

**Confirm:**

```bash
kubectl -n adhar-system get cluster keycloak-db -o yaml | grep -A5 'conditions:'
kubectl -n adhar-system get pvc | grep keycloak
kubectl -n adhar-system logs keycloak-db-1 -c postgres --tail=50
```

**Root cause** — usually *not* Keycloak: WAL archiving stopped
([7.2](#72-object-store-filled--cnpg-wal-archiving-stops-platform-wide)), so unarchived
WAL accumulated on the database volume until it filled. Keycloak archives
roughly **2.2 GiB of WAL per day**; a 5 GiB volume fills in days.

**Fix** — clear the archiving failure first, then look at which StorageClass
the claim is on (`kubectl -n adhar-system get pvc keycloak-db-1 -o
jsonpath='{.spec.storageClassName}'`):

- **`adhar-local`** (the default on self-managed clouds since v0.1.27, and
  Kind's `standard`) — a node-local directory. The class does not allow
  expansion and the size request is not enforced: the volume shares the node's
  filesystem, so "full" means the *node's disk* is full. Free space on that node
  (once archiving works CNPG retires the WAL itself) or move to workers with
  larger disks.
- **`adhar-block`** or a cloud CSI class — expand the claim online:

  ```bash
  kubectl -n adhar-system patch pvc keycloak-db-1 --type merge \
    -p '{"spec":{"resources":{"requests":{"storage":"20Gi"}}}}'
  ```

  CNPG's own `resizeInUseVolumes` does nothing while the cluster is in the
  disk-space phase — patch the PVC directly. To make it stick, raise
  `storageSize` on the package's `Database` (`keycloak-db` in the keycloak
  package) as well.

### 7.2 Object store filled → CNPG WAL archiving stops platform-wide

**Symptom:**

```text
barman-cloud-wal-archive: exit status 4
… PutObject … no space left on device
```

on **every** CNPG database at once.

**Root cause** — the shared adhar-controlplane RustFS object store (bucket
`adhar-backups`) is the default backup target for every platform database and
for Velero. When its `rustfs-data` PVC fills, every `barman-cloud-wal-archive`
fails, so no database can retire WAL, so every Postgres volume starts filling —
and the first one to hit zero takes its service down
([7.1](#71-keycloak-503-on-every-login--its-database-filled)). The same store
also holds Loki chunks and Mimir blocks, so logs and metrics stop too. (History:
a 10 GiB MinIO, the previous object store, filled in **two days** on a full
platform; RustFS once hit 100 % when Velero file-copied the object store's own
volume into itself, which is why Velero file backup is now opt-in.)

**Confirm:**

```bash
kubectl -n adhar-system get pvc rustfs-data
kubectl -n adhar-system exec deploy/rustfs -- df -h /data
kubectl -n adhar-system get cluster -o custom-columns=\
NAME:.metadata.name,STATUS:.status.phase,LASTFAILED:.status.lastFailedBackup
```

**Fix:**

1. Expand `rustfs-data` (the request in
   `platform/stack/packages/data/rustfs/manifests/install.yaml`, plus a live
   PVC patch so it takes effect now; PVCs can grow but never shrink). It is the
   one platform volume that names `adhar-block` rather than the node-local
   default, so on AWS/Azure/GCP/DigitalOcean the live patch expands a real
   block volume. Where `adhar-block` is only an alias of a node-local default
   (Kind, Civo) the volume shares the node's disk instead — free space there.
2. Keep a CNPG `retentionPolicy` (7d is the platform default) on **every**
   platform database so WAL is actually retired.
3. Expand any Postgres PVC that already filled ([7.1](#71-keycloak-503-on-every-login--its-database-filled)).
4. In production, point the BackupStorageLocation at real object storage rather
   than the adhar-controlplane store — see [PRODUCTION §8](PRODUCTION.md#8-backup-and-disaster-recovery).

**Alert on this before it happens:** PVC usage > 80% on the `rustfs-data` claim, and
CNPG `lastFailedBackup` on any cluster.

---

## 8. Management-cluster outage

**Symptom** — `kubectl cluster-info` cannot reach the API server; `adhar`
commands fail to connect.

**Confirm:**

```bash
kubectl cluster-info
docker ps | grep adhar          # local: is the Kind node container running?
```

**Root cause** — the management cluster is a critical dependency
(ADR-0001). Its outage degrades the platform to "no changes" — ArgoCD cannot
reconcile and `adhar` cannot drive it — but **already-running workloads on other
clusters are unaffected**.

**Fix:**

- **Local** — restart Docker / the Kind node container, or `adhar up --recreate`
  to rebuild it. State is reconstructable: the platform re-bootstraps and ArgoCD
  re-syncs from Gitea.
- **Production** — an HA/DR concern; see
  [PRODUCTION §8.3](PRODUCTION.md#83-management-cluster-recovery-runbook). The
  adhar-controlplane `adhar-controller-manager` Deployment self-heals the foundation
  once the cluster returns.

---

## 9. When in doubt, re-run `adhar up`

For nearly every local failure above, the correct first move is to run
`adhar up` again — **without `--recreate`**. This is safe by design:

- **Idempotent Server-Side Apply** — every foundation manifest is applied with
  `FieldManager="adhar"` and `ForceOwnership`. Re-applying an installed
  component re-adopts the existing objects; nothing is duplicated.
- **Status-gated, resumable phases** — each phase keys on a status flag
  (`Available`/`ControlPlaneApplied` for the foundation, `RepositoriesCreated`
  for GitOps). Satisfied gates short-circuit; the pending one runs.
- **Cluster reuse** — without `--recreate`, `Cluster.Reconcile(recreate=false)`
  returns early on the existing healthy node. Data, repos and running apps are
  preserved.
- **The exit gate verifies usability** — a clean run cannot report success while
  the Gateway is unprogrammed, the ApplicationSet is missing, or the repo auth
  is absent.

```bash
adhar up              # safe resume — reuse the cluster, resume from the pending gate
adhar up --recreate   # destructive — delete the node and rebuild
```

Use `--recreate` only to discard local state deliberately. On a cloud
environment the equivalent is
`adhar up -f config.yaml --env <name> --recreate`, which deletes that
environment's cluster first.

> Two production caveats: re-running `adhar up` against a *live, already
> deployed* cloud cluster adopts its machines but does not re-seed what is
> already there — use `adhar upgrade --yes` (or `--diff-only` to preview) to
> roll out changed edge settings or a newer stack. And `adhar up -f config.yaml`
> acts on **every** environment in the file: the `isolation: namespace` ones
> (the default) become namespaces on ONE shared cluster, and each
> `isolation: cluster` environment gets a cluster of its own. Pass
> `--env <name>` to act on one.

---

## 10. Testing a controller change without cutting a release

The adhar-controlplane manager runs the **released** image, so a locally built
controller never runs there — and pushing a dev image needs Harbor, which needs
volumes, which needs nodes. Run the manager out-of-cluster instead:

```bash
# kubeconfig: the cluster is `adhar` unless --name was passed; --platform-name is
# the AdharPlatform resource, which is named after the environment.
kubectl -n adhar-system get adharplatform        # read the name, e.g. `prod`
# Stop the released one first, or leader election keeps the lease and your build idles
kubectl -n adhar-system scale deploy adhar-controller-manager --replicas=0

./adhar controller \
  --kubeconfig ~/.adhar/clusters/adhar/kubeconfig \
  --platform-name prod \
  --leader-elect=false \
  --log-level debug
```

`--platform-name` must match the `AdharPlatform` CR, which is named after the
**environment** that built the cluster, not the default `adhar`. When several
`isolation: namespace` environments share one cluster, that is the first
`type: production` one (else the first by name). The manager reads everything it needs from
the cluster — the cloud token from the provider credentials Secret, the join key
from `adhar-cluster-ssh`, and provider/region/size from the
`adhar-cluster-spec` ConfigMap `adhar up` wrote — so a laptop-run manager
provisions real cloud nodes.

Restore the cluster afterwards:

```bash
kubectl -n adhar-system scale deploy adhar-controller-manager --replicas=1
```

---

**Related**: [User Guide](USER_GUIDE.md) · [Production Guide](PRODUCTION.md) ·
[Production Access](PRODUCTION_ACCESS.md) · [Provider Guide](PROVIDER_GUIDE.md) ·
[DigitalOcean runbook](DIGITALOCEAN_PROVIDER.md) ·
[design/0001 §9](design/0001-management-cluster-first.md)
