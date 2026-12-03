# Upgrade notes — November 2026 component bumps and the Kyverno CEL migration

This is the operator's guide to rolling the November 2026 upgrades onto a
platform that is already running. It covers what each component moves to,
what changes at runtime, the order to roll it out, how to check each one
afterwards and how to roll it back.

Everything here was rendered, unit-tested and fixture-tested offline. The
Kyverno 1.20 engine and every CEL policy were also proven on a throwaway Kind
cluster. **Nothing else has run on a real cluster yet.** Each section lists
the live checks it still owes.

## 1. What changes

| Component | From | To | Delivered by | Newer version not taken |
|---|---|---|---|---|
| **Kyverno** (engine) | v1.19.0, chart 3.9.0 | **v1.20.0**, chart 3.10.0 | stack push (`security/kyverno`) | none: 3.10.0 is the newest chart |
| Kyverno policies | legacy `kyverno.io` ClusterPolicy / Policy / PolicyException | **CEL** `policies.kyverno.io` types (see §4) | stack push (many packages) and the foundation step for the CompliancePolicy/Policy compositions | — |
| kyverno-policies chart (PSS baseline) | 3.9.0 | 3.10.0 | stack push (`security/adhar-kyverno-policies`) | — |
| policy-reporter | chart 3.10.0 | chart 3.10.0 (new values: the CEL report sources) | stack push | — |
| kyverno CLI (`make policy-test`) | v1.19.0 | v1.20.0 | developer tooling | — |
| cert-manager | v1.21.1 | **v1.21.3** | stack push | v1.22.0-alpha.0, a pre-release |
| external-secrets | 2.10.0 | **2.15.0** | stack push | — |
| Cilium | v1.20.0 (envoy v1.37.5) | **v1.20.5** (envoy v1.39.6, hubble-ui v0.13.6, certgen v0.4.14) | foundation (`adhar upgrade` phase 1) | — |
| Harbor | v2.15.2, chart 1.19.2 | **v2.15.4**, chart 1.19.4 | stack push | v2.15.5: its images are amd64-only and do not run on an arm64 Kind node. v2.16.0: a .0 release with one-way schema migrations and no published chart |
| Kargo | v1.11.4 | **v1.12.7** | stack push | — |
| Gitea | 1.27.0, chart 12.7.0 | **1.27.3**, chart 12.7.0 (`image.tag` pinned ahead of the chart's appVersion) | foundation | v28: no chart packages it, and it removes the `external` webhook host preset this platform uses |
| Tekton | Pipelines v0.65.0 / Triggers v0.30.0 / Dashboard v0.52.0 | **Pipelines v1.18.0 / Triggers v0.37.3 / Dashboard v0.74.0** | stack push | Triggers v0.38.0: no Dashboard release supports it yet |
| Argo CD | v3.6.1 | v3.6.3 | foundation | — |
| Crossplane | v2.4.2 | v2.5.0 | foundation | — |
| CloudNativePG | 1.30.0 | 1.30.2 | stack push (`data/cnpg`); also the foundation in HA mode | — |
| Keycloak | 26.8.0 | 26.8.2 | stack push | — |

**Foundation** means the manifests built into the binary. `adhar upgrade`
applies them in its first phase: Gateway API CRDs, Cilium, Gateway, CNPG (HA
only), Argo CD, Gitea, then Crossplane and the control-plane configuration (the
XRDs and Compositions). **Stack push** means the second phase of the same
command, which force-pushes the stack to Gitea for Argo CD to sync.

## 2. Before you start

1. **Run a release that includes the batch run-template fix.** Kyverno 1.20
   refuses `yaml.parse` input over 4,882 bytes, and the limit is hard-coded.
   The batch run-integrity policies read the run template from ConfigMap
   `<batch-job>-run`, and real run templates are 5.2 to 12 KB. On 1.20 the
   policies need the `template.json` key that
   `compositions/batchjob/kubernetes.yaml` renders. Without it, **every
   manual BatchJob run is refused** (the policy fails closed). This was shown
   live on the throwaway cluster. ⚠️ Releases v0.1.74 and v0.1.75 shipped the
   1.20 engine **without** this composition change. On a cluster already on
   one of those releases, manual runs of any BatchJob whose template is over
   the limit are refused now. Scheduled CronJob runs are not affected.
   Guard: `TestTheRunTemplateIsComposedAsJSONForKyverno`
   (`platform/controllers/adharplatform/batch_run_template_json_test.go`).
2. **Back up Harbor's database.** v2.15.4 runs a schema migration on first
   start, and there is no way back without a restore. Its volume is node-local
   and the package backs it up nowhere:

   ```bash
   kubectl -n adhar-system exec harbor-database-0 -c database -- pg_dumpall -U postgres > harbor-db-$(date +%F).sql
   ```

3. **Empty `kargo-cluster-secrets`.** Kargo 1.12 no longer renders that
   namespace, so Argo CD prunes it. Check it holds nothing that is not also in
   `kargo-system-resources` or `kargo-shared-resources`:
   `kubectl get secrets -n kargo-cluster-secrets`.
4. **List the legacy Kyverno objects.** The platform ships none any more. Any
   object a team created by hand holds the engine on 1.19 (see §4.2) until it
   is migrated to a CEL type or deleted:

   ```bash
   kubectl get clusterpolicies.kyverno.io,policies.kyverno.io -A
   kubectl get policyexceptions.kyverno.io,cleanuppolicies.kyverno.io,clustercleanuppolicies.kyverno.io -A
   ```

   Platform-owned ones are expected before the push and are pruned by it
   (the names match the CEL replacements). Anything else is a team's.
5. **Read what the push carries.** If you push from a source tree with
   `--stack-dir`, run `git status -- platform/stack/` first. The push deploys
   the whole tree, and Argo CD prunes. Then run `adhar upgrade --diff-only`.
6. **Upgrade any operator `kargo` CLI to v1.12.x.** Older CLIs call the gRPC
   API, which 1.12 removed.

## 3. Rollout order on an existing cluster

1. **Point the in-cluster controller at the new release.** `adhar upgrade`
   keeps whatever image the `adhar-controller-manager` Deployment already runs,
   so it does not change the image for you. Set it explicitly so the
   controller's own Crossplane, autoscaler and DataPlane logic match the
   binary:

   ```bash
   kubectl -n adhar-system set image deploy/adhar-controller-manager manager=ghcr.io/adhar-io/adhar:<version>
   kubectl -n adhar-system rollout status deploy/adhar-controller-manager
   ```

2. **`adhar upgrade --diff-only`, then `adhar upgrade`** with the new binary.
   - Phase 1 (foundation) rolls Cilium 1.20.5, Gitea 1.27.3, Argo CD 3.6.3 and
     Crossplane 2.5.0, then re-applies the control-plane configuration. That
     includes the CEL CompliancePolicy/Policy compositions and the batch
     composition with `template.json`, so it must land **before** the stack's
     Kyverno 1.20 engine.
   - Phase 2 (stack) pushes everything else in one push: the Kyverno 1.20
     chart and every CEL policy together, plus cert-manager, external-secrets,
     Harbor, Kargo, Tekton, CNPG, Keycloak and the dashboards.
3. **Restart the Cilium agents once** after phase 1. Hubble options are read
   only at start-up:
   `kubectl -n adhar-system rollout restart ds/cilium`.
4. **Watch Argo CD until it settles** (`adhar get status`). The usual
   ~10-minute OutOfSync storm after a push is expected. The `kyverno`
   Application may sit in a retrying PreSync hook for a while; §4.2 explains
   why.

The Kyverno engine and its policies **must** arrive in the same push. The 1.20
engine enforces, mutates, generates and reports **nothing** for a legacy
ClusterPolicy. The CEL policies run on 1.19 as well as on 1.20, so CEL policies
on the old engine are safe; a legacy policy on the new engine is not.

## 4. Kyverno 1.20 and the CEL migration

### 4.1 What changed

- **The legacy engine is gone.** Kyverno 1.20 stores `kyverno.io`
  ClusterPolicy, Policy, (Cluster)CleanupPolicy and v2 PolicyException objects
  but acts on none of them, and it refuses creating or updating them. Deleting
  them still works.
- **Every platform policy is now a CEL type** of the same name:
  ValidatingPolicy, MutatingPolicy, ImageValidatingPolicy, GeneratingPolicy,
  DeletingPolicy, and `policies.kyverno.io/v1` PolicyException. On 1.20 that is
  roughly 53 ValidatingPolicies, 11 MutatingPolicies, 4 ImageValidatingPolicies,
  2 GeneratingPolicies, 1 DeletingPolicy and 17 PolicyExceptions when every
  policy package is enabled.
- **Reports and metrics look different.** A CEL policy writes ONE result per
  resource, not one per rule, and the result's `source` is
  `KyvernoValidatingPolicy`, `KyvernoImageValidatingPolicy` or
  `KyvernoMutatingPolicy` instead of `kyverno`. The `kyverno_policy_*` metrics
  no longer exist: the dashboards now read
  `kyverno_{validating,image_validating,mutating,generating}_policy_results_total`
  and `kyverno_legacy_policies_total`. Some exclusions now report `skip` where
  they used to report nothing.
- **New webhook names.** CEL validating policies register as
  `vpol.validate.kyverno.svc-(fail|ignore)-finegrained-<policy>`. The batch
  fail-open alert matches both forms.
- **New webhook `protect-generation-labels.kyverno.svc`** (upstream default).
  It is `failurePolicy: Fail` on objects labelled
  `generate.kyverno.io/policy-name`, so while the admission controller is down,
  writes to generated copies fail. The affected copies are the env-namespace
  `harbor-dockercfg`/`root-creds` and the preview quotas.
- **PolicyExceptions are honoured only in `adhar-system`**
  (`--exceptionNamespace`). Verified live: an exception in a team namespace is
  ignored and the API server warns.
- **The CLI and the Console read the CEL kinds.** `adhar policy list|delete|export`
  and `adhar security policies` list the CEL kinds and count any legacy
  objects that are left. The Console's policy views and its Audit⇄Enforce
  toggle write `validationActions`.

### 4.2 What an operator sees during the push

1. The policy Applications sync. Argo CD prunes each legacy ClusterPolicy and
   creates the CEL policy of the same name. While the engine is still 1.19
   these CEL policies already enforce.
2. Phase 1 replaced the CompliancePolicy compositions, so Crossplane deletes
   the old `baseline-*` Objects. provider-kubernetes then deletes their
   ClusterPolicies, and the new `*-vpol` Objects create ValidatingPolicies.
3. The `kyverno` Application runs the chart's
   `kyverno-check-legacy-policies` **PreSync hook**. The hook fails while
   any legacy object remains, and Argo CD retries the sync, so the engine stays
   on 1.19. Once the last legacy object is gone the hook exits 0 and the engine
   rolls to 1.20.0. The gate is deliberately left ON
   (`upgrade.acknowledgeLegacyPoliciesNotEnforced: false`, pinned by
   `TestKyvernoLegacyPolicyGateStaysOn`). A team's hand-made ClusterPolicy
   therefore holds the engine on 1.19 until it is migrated or deleted. Do not
   "fix" that by acknowledging the gate, which accepts silent non-enforcement.

### 4.3 Checking enforcement afterwards

```bash
# Engine version, and no legacy objects left
kubectl -n adhar-system get deploy -l app.kubernetes.io/part-of=kyverno \
  -o custom-columns=NAME:.metadata.name,IMAGE:.spec.template.spec.containers[0].image
kubectl get clusterpolicies.kyverno.io,policies.kyverno.io -A     # expect: none

# Every CEL policy Ready
kubectl get validatingpolicies,mutatingpolicies,imagevalidatingpolicies,generatingpolicies \
  -o custom-columns=KIND:.kind,NAME:.metadata.name,READY:.status.conditionStatus.ready

# The webhooks exist
kubectl get validatingwebhookconfigurations,mutatingwebhookconfigurations | grep -i kyverno

# Reports are produced by the new sources
kubectl get policyreports -A -o jsonpath='{range .items[*].results[*]}{.source}{"\n"}{end}' | sort | uniq -c
```

To prove a Deny policy refuses, use a server-side dry run, which writes nothing:

- **Batch** (every profile). Annotating a BatchJob's CronJob is refused by
  `adhar-batch-hold-only` unless you are Argo CD or Crossplane:
  `kubectl -n <ns> annotate cronjob <job> adhar.io/probe=1 --dry-run=server`.
- **Tenant routes** (production profile). An HTTPRoute in a team namespace
  claiming `keycloak.<domain>` is refused by `adhar-tenant-route-hostnames`.
- **Image signatures.** A pod in a team namespace running an unsigned Harbor
  image is refused by `verify-supply-chain-images`.

In Grafana, Security / Policy & Compliance should show data in "Results by
outcome", "Policies failing most" and "Policy execution p99". The "legacy"
counter should read 0. A stat panel reading 0 is not proof: query
`kyverno_validating_policy_results_total` in Prometheus directly.

### 4.4 Rollback

- **Engine only**, keeping the CEL policies: roll `security/kyverno` back to
  chart 3.9.0 (v1.19.0) with the previous binary's stack, or by reverting
  that one package in Gitea. Kyverno 1.19 runs the CEL types. One gap: 1.19 only
  autogenerates pod-controller variants for policies whose resources are
  exactly `["pods"]`. The ImageValidatingPolicies that also match
  `pods/ephemeralcontainers` then verify Pods but not Deployments and other
  controllers.
- **Back to legacy policies**: the previous binary's `adhar upgrade` pushes the
  old stack (1.19 chart plus legacy ClusterPolicies). While a 1.20 engine is
  still running, it refuses to **create** the legacy objects, so the policy
  Applications fail until the `kyverno` Application has synced back to 1.19.
  Sync the `kyverno` Application first, then the rest.

## 5. Per component

### cert-manager v1.21.1 → v1.21.3

Patch releases. The Certificate CRD gains `status.acme.ari.certID`, which fixes
an ARI renewal loop that could hit the CA's rate limit. Gateway-shim de-duplicates
`dnsNames` when listeners share a Secret.

**Check:** the controller, webhook and cainjector run v1.21.3; the
`startupapicheck` Job completes; the platform Gateway's wildcard Certificate
stays Ready. On Civo, ACME DNS-01 issuance through the okteto 0.5.4 webhook
solver has never been verified live on any version.
**Rollback:** the previous stack; the CRD addition is harmless to v1.21.1.

### external-secrets 2.10.0 → 2.15.0

No breaking change affects this repository. ExternalSecret status messages are
now shortened to "could not get secret data from provider"; the provider's
detail is only in the external-secrets controller log.

**Check:** the three Deployments run v2.15.0. The `keycloak-clients`
consumers go from SecretSyncedError to Ready once the wave-20 Job writes the
Secret. The `refreshPolicy: CreatedOnce` generator-backed Secrets (database and
SCRAM passwords) are **not** regenerated; compare one Secret's
`resourceVersion` before and after. In production, `ClusterSecretStore/vault`
on OpenBao stays Ready.
**Rollback:** the previous stack. The CRDs are served at v1 in both versions.

### Cilium v1.20.0 → v1.20.5 (foundation)

- Envoy moves from 1.37 to 1.39.
- **The Envoy xDS mode changes from `ads` to `split`.** Chart 1.20.5 dropped
  the `ads` default for new installs. The agent and the Envoy bootstrap switch
  together as the `cilium` and `cilium-envoy` DaemonSets roll
  (`TestCiliumEnvoyXDSModeAgreesWithTheBootstrap`). To stay on ADS, set
  `envoy.xdsMode: ads` in `hack/cilium/values.yaml` and regenerate.
- The manifest is rendered for Kubernetes 1.37 (`securityContext.appArmorProfile`,
  `hostUsers`). A `clusterMode: provided` cluster below 1.30 with no CNI would
  reject it.

**Check:** after both DaemonSets roll, the Gateway is Programmed and platform
URLs answer. Session holders still reach Argo CD: the `argocd.token` cookie
regex route (Envoy `safeRegex`) keeps them on `argo-cd-argocd-server` under
Envoy 1.39. On Kind, node ports 30080/30443 stay pinned and the Hubble
relay and UI are up. Cluster Mesh peers on the previous release still connect.
**Rollback:** the previous binary's `adhar upgrade` re-applies 1.20.0, and
with it `ads` mode. Restart the agents afterwards.

### Harbor v2.15.2 → v2.15.4

v2.15.3 includes thirteen security advisories and tightens robot account
scopes. **Database migration 0181 runs when the new core first starts, and
it is one-way.**

**Check:** all Harbor pods run v2.15.4 on every node architecture you use. One
kpack build pushes, and one node pulls a kpack-built image. One app-ci run
passes end to end: Trivy image scan, cosign sign and verify. The kpack and CI
robot accounts still authenticate. Keycloak sign-in to Harbor works.
**Rollback:** restore the `pg_dumpall` from §2, then push the previous stack.
Pushing the old manifests alone leaves v2.15.2 running against a migrated
schema.

### Kargo v1.11.4 → v1.12.7

- The Connect (gRPC) API is removed. The click-free sign-in page now reads
  `GET /v1beta1/system/public-server-config`
  (`TestKargoSignInPageReadsTheRESTAPI`).
- The git push integration policy is pinned to `AlwaysRebase`, so promotion
  branches stay linear (`TestKargoKeepsPromotionBranchesLinear`).
- Namespace `kargo-cluster-secrets` is removed and pruned (see §2).
- Image creation time is now read differently, so a Warehouse's first
  discovery after the upgrade may re-rank images and auto-promote one into dev.

**Check:** `https://kargo.<host>` signs in through Keycloak without a Kargo
login screen. One dev → test promotion succeeds and verification runs. Watch
each Warehouse's first discovery. `kargo-cluster-secrets` finishes
terminating.
**Rollback:** the previous stack. The CRD changes are additions only. The old
chart recreates the namespace empty.

### Gitea 1.27.0 → 1.27.3 (foundation)

Patch releases, pinned ahead of the chart's appVersion through `image.tag`.
1.27.3 tightens hook directory permissions (#39008) and token scopes (#39007).

**Check:** on an existing volume the database migration completes and the pod
is not killed. The chart's liveness probe ships `timeoutSeconds: 1`, so watch
for restarts. Then check: the stack push succeeds; the `adhar-templates` pull
mirror syncs; the app-ci webhook fires; the Console scaffolder can create a repo
and commit through the batch contents API.
**Rollback:** the previous binary's `adhar upgrade`. Patch releases carry no
schema change to undo.

### Tekton Pipelines v0.65.0 → v1.18.0, Triggers v0.30.0 → v0.37.3, Dashboard v0.52.0 → v0.74.0

- **The `tekton.dev` CRDs are structural.** The API server type-checks every
  field, and Argo CD's server-side apply rejects a whole Application over one
  undeclared field. Every shipped object is checked against the new schemas
  (`TestEveryShippedTektonObjectFitsItsCRDSchema`).
- **Metrics moved to OpenTelemetry.** The work-queue series are
  `kn_workqueue_*`, `reconcile_*` is gone, and pod latency is a histogram. The
  Delivery/CI dashboard has been moved to the new names.
- `disable-affinity-assistant` and ClusterTask no longer exist. The platform
  uses `coschedule: workspaces`.
- `install.yaml` is about 1.66 MB. The `taskruns` CRD is 6.7 KB short of the
  annotation limit, so a manual recovery must use `kubectl apply --server-side`.
- The Pipeline XR composition still emits `tekton.dev/v1beta1`. v1.18 still
  serves it, but it is the next version to be removed.

**Check:** every Tekton Deployment goes Ready. A push fires app-ci and the full
graph completes. The adhar-kit and adhar-ui release pipelines each run once.
The affinity assistant runs as `app-ci`. Every Tekton panel on the dashboard
returns data. The Dashboard lists runs behind Keycloak. The run pruner still
deletes old runs.
**Rollback:** the previous stack. v0.65 serves v1 and v1beta1, so stored
objects stay readable. Runs in flight are lost.

### Argo CD 3.6.3, Crossplane 2.5.0, CloudNativePG 1.30.2, Keycloak 26.8.2

These were bumped separately; see their entries in `CLAUDE.md`. Two things
matter for this rollout. Argo CD 3.6.3 has built-in health checks for all ten
CEL policy kinds, so a policy Kyverno cannot make Ready holds its sync wave
Degraded. Crossplane 2.5.0 runs safe-start provider runtimes at zero replicas
until one of their CRDs is used; that is idle, not broken.

## 6. Live checks still owed (consolidated)

| Area | Check |
|---|---|
| Kyverno | PreSync gate on a 1.19 cluster being migrated, then the roll to 1.20; every CEL policy Ready; the gate's ServiceAccount, ClusterRole and ClusterRoleBinding cleaned up |
| Kyverno | ImageValidatingPolicy `mutateDigest` pins the digest before `verifyDigest`; the admission controller can read Secret `adhar-system/cosign-key` |
| Kyverno | The GeneratingPolicies adopt the existing `harbor-dockercfg`/`root-creds` and preview-quota copies rather than deleting them |
| Kyverno | Console scan flows: reviewer approval works; a developer's expiry sweep is now refused, by design |
| Kyverno | `kubectl debug` with an unsigned image in a team namespace is refused |
| Kyverno | A BatchJob's manual run is admitted once `template.json` is present |
| cert-manager | Rollout, gateway-shim certificate, Civo DNS-01 |
| external-secrets | Rollout; `CreatedOnce` Secrets survive; OpenBao store |
| Cilium | ads → split roll; Argo CD cookie route on Envoy 1.39; host-network Gateway on Civo compute; Cluster Mesh with a mixed-version peer; Gateway secret-sync refresh |
| Harbor | Pull and start on arm64 and amd64; kpack build and node pull; app-ci; robot accounts; OIDC |
| Kargo | Click-free sign-in; promotion; first Warehouse discovery; namespace prune |
| Gitea | Migration on an existing volume; seeding push; pull mirror; webhooks; scaffolder |
| Tekton | CRD upgrade in place; app-ci end to end; library releases; affinity assistant; dashboards; pruner; Pipeline XR on v1beta1 |

## 7. Appendix — legacy Kyverno behaviour with no exact CEL equivalent

| Legacy behaviour | What replaced it |
|---|---|
| `validate.allowExistingViolations` (an UPDATE of an object that already violated was let through) | Written out in CEL with `oldObject` on the Enforce image policies, `adhar-batch-pod-standards` and Litmus. **Not** carried to `scan-governance`: the hole let non-reviewers update scan ConfigMaps and flip decided reviews, so the CEL policy refuses both |
| `verifyImages` skipped an unchanged, already-verified image on UPDATE | A matchCondition skips an UPDATE that changes no image. If any image changes, every image is re-verified |
| `exclude.clusterRoles: [cluster-admin]` | `scan-governance` lists ClusterRoleBindings and RoleBindings to cluster-admin. The batch prod-jobs policies exempt the `system:masters` and `kubeadm:cluster-admins` groups |
| Keyed `attestors` with `count: 1` over key or keyless | `verifyImageSignatures(...) > 0` for the key first, then the keyless identity |
| `keys.secret` | `resource.Get` of `adhar-system/cosign-key`, base64-decoded |
| Configmap/apiCall context with a default | `resource.List` then a filter, so a missing object gives the old default rather than an error. `ai-workload-isolation` now requires the passthrough ConfigMap to carry `app.kubernetes.io/name: gpu-operator` |
| `patchStrategicMerge` | JSONPatch or ApplyConfiguration. Legacy moved patched containers to the front of the list; CEL keeps the original order |
| JSON6902 `add /spec/tolerations/-` creating a missing list | Adds the whole list when it is absent |
| Autogen for ReplicationController | Not available in CEL. Pods are still checked; `agent-workload-guardrails` names RCs explicitly. Nothing on the platform ships RCs |
| Per-rule match/exclude/preconditions, one result per rule | One policy-wide match, guarded validations, and one result per policy. The refusal message names only the first failing check |
| `exclude.subjects` and wildcard `Equals` | matchConditions on `request.userInfo`, using `contains()` or an anchored regex |
| Two independent generate rules | Two ordered entries in one GeneratingPolicy. A missing `harbor-dockercfg` now also delays `root-creds` |
| Generate `clone` + `synchronize` reverting hand edits of the copy | **Not reproduced on 1.20.** A hand-edited cloned copy stayed edited for over five hours on the throwaway cluster. Deleted copies are regenerated and source changes still propagate |
| Generate with label selector deleting downstream when the trigger loses the label | Needs an explicit matchCondition re-checking the label (`TestSynchronizedGeneratingPoliciesRecheckTheirSelector`) |
| `to_lower`, `to_number` (JMESPath) | `lowerAscii()` with the two non-ASCII runes mapped by hand; type checks plus a bounded regex before `double()` |
| Kyverno 1.20 `yaml.parse` 4,882-byte cap (new) | The batch run templates are also rendered as `template.json` |
| ImageValidatingPolicy attestation path ignores `ctlog.insecureIgnoreTlog` (upstream 1.20.0 bug) | None yet. The Audit-only `verify-scan-attestation` reports every image as unattested until upstream fixes it |
