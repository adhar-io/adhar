# Kyverno half of the supply chain

Applied by the `supply-chain-kyverno` ApplicationSet element, separate from
`supply-chain` so the build path can be enabled without Kyverno (the local
curated core turns Kyverno off). Requires the `kyverno` package:

- `10-kpack-build-ca-trust.yaml` — mutates kpack build pods to trust the
  adhar-controlplane Harbor CA. Without it, builds cannot push to Harbor over TLS.
- `40-verify-images.yaml` — the enforce policy that admits only images signed
  by the platform's cosign key. Without it, unsigned images are admitted.
- `42-verify-tenant-images.yaml` — the same for every other organisation's
  namespaces: an image from the platform's Harbor runs only with the platform's
  signature. Pods only, so a tag in a Deployment stays as Git has it.
- `45-verify-scan-attestation.yaml` — AUDIT only: reports workloads whose image
  has no signed Trivy `vuln` attestation, one older than 7 days, or unwaived
  CRITICAL findings in it. Never blocks; the signature policy decides admission.
- `50-scan-governance.yaml` — only security reviewers / platform admins may
  write the `scan-policy` / `scan-waivers` ConfigMaps or approve/reject a scan
  review (`adhar.io/scan-approval` on a PipelineRun). Without Kyverno, RBAC
  alone applies — and platform-developer's cluster-wide `edit` can write both.
- `51-scan-review-attribution.yaml` — stamps `adhar.io/scan-approval-by` /
  `-at` from the request whenever a scan review is decided.

## CEL migration (Kyverno 1.20)

Kyverno 1.20 deleted the `kyverno.io` ClusterPolicy engine: a ClusterPolicy left
behind enforces nothing, silently. Every policy here is now a CEL type
(`policies.kyverno.io/v1`) of the SAME name, so Argo CD prunes the old object and
creates the new one in one sync of this directory:

| Policy | Was | Is |
| --- | --- | --- |
| `kpack-build-ca-trust` | mutate `patchStrategicMerge` | `MutatingPolicy`, JSON patches |
| `verify-supply-chain-images` | `verifyImages`, Enforce | `ImageValidatingPolicy`, `[Deny]` |
| `verify-scan-attestation` | `verifyImages` attestation + JMESPath conditions, Audit | `ImageValidatingPolicy`, `[Audit]` |
| `scan-governance` | two `deny: {}` rules, Enforce | one `ValidatingPolicy`, `[Deny]` |
| `scan-review-attribution` | mutate `patchStrategicMerge` | `MutatingPolicy` (moved to its own file: the kyverno CLI drops every DELETE result of a run that also loads a MutatingPolicy, which would leave the ConfigMap-deletion guard unprovable) |

The proof is `../policy-tests/` (`make policy-test`):

- `kpack-build-ca-trust` — the expected pods were produced by the LEGACY
  policy under the 1.19 CLI, so list order (the strategic merge put patched
  entries FIRST) and the fields a merged entry keeps are held byte for byte.
- `scan-governance/*` — one suite per identity (developer creating, updating,
  deleting; each reviewer group; cluster-admin by group, user and service
  account; cluster-admin through a RoleBinding; the seed Job; the namespace
  controller). The same expectations were run against the legacy policy on the
  1.19 CLI: identical, except the one deliberate difference below.
- `verify-tenant-images` — offline: which namespaces, registries and containers
  it covers.
- `verify-images` — offline: out-of-scope images, the adhar-system exclusion,
  autogen to Deployments/CronJobs, digest pinning, the unchanged-image skip.
  Signed / unsigned / wrong-key / stale / CRITICAL / waived verdicts were proven
  against a real OCI registry with cosign-signed images and attestations,
  legacy on the 1.19 CLI against CEL on the 1.20 CLI: identical.

What has no exact CEL equivalent, and what stands in for it:

- **`clusterRoles: [cluster-admin]`** (scan-governance). The last match
  condition asks RBAC what Kyverno's legacy engine asked: a ClusterRoleBinding
  to cluster-admin naming the requester, or a RoleBinding to it in the request's
  namespace. A failed lookup is a policy error, and `failurePolicy: Ignore`
  makes that "not enforced" — the same fail-open the policy already declared.
- **`allowExistingViolations`** (scan-governance) is deliberately NOT carried
  over. The legacy engine let an UPDATE through when the OLD object also
  violated, and for an unconditional `deny: {}` the old object always does — so
  the legacy guard never refused an UPDATE of an existing scan ConfigMap, nor a
  decided review flipped (approved ↔ rejected). The CEL policy refuses both,
  which is what this README and the Console's design (waiver writes go through
  as the signed-in user, refusals are reported) always said it did.
- **verifyImages' unchanged-image skip** — a match condition skips an UPDATE
  that changes no image (the legacy rule skipped an unchanged image it had
  already verified), so labelling or restarting a workload never depends on
  Harbor being reachable. Any changed image re-verifies them all.
- **Attestation conditions** read the in-toto statement's `.predicate` (the
  legacy JMESPath read the predicate at the top level); `time_since` is
  `time.now() - timestamp(...)`; `time_now_utc()` is
  `string(timestamp(int(time.now())))` (RFC 3339, UTC, whole seconds).
- **Kyverno 1.20.0 cannot verify a tlog-less ATTESTATION** (upstream
  `pkg/image/verifiers/ivpol/cosign/verifier.go`: the attestation path ignores
  `ctlog.insecureIgnoreTlog`, which the signature path honours). The platform
  attests with `--tlog-upload=false`, so on 1.20.0 `verify-scan-attestation`
  reports every in-scope image as carrying no attestation. It is Audit-only and
  never blocks; with that one check fixed it matches the legacy verdicts
  exactly (proven on a patched CLI).
