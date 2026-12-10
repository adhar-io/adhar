# litmus

LitmusChaos, the platform's fault engine. Game days (docs/GAMEDAYS.md,
design 0026 §8) run on the platform's Argo Workflows and create Litmus
`ChaosEngine`s through a vetted step library; Litmus injects and reverts the
faults. Litmus never brings its own Argo: enrolling a ChaosCenter "chaos
infrastructure" is refused by policy (argo-workflows #1, CONFLICTS.md), so
ChaosCenter is a catalogue browser only (D-17).

## Pins

| Component | Version | Released | Source |
|---|---|---|---|
| ChaosCenter (frontend, graphql server, auth server) | 3.33.0 | — (on the 3.30.0 `litmus` chart; see values.yaml) | Docker Hub `litmuschaos/litmusportal-*` |
| Execution plane: chaos-operator, chaos-runner, chaos-exporter, go-runner | **3.33.0** | 2026-10-27 (Docker Hub push date, checked 2026-12-10; multi-arch amd64 + arm64) | rendered from litmus-core 3.31.1 / kubernetes-chaos 3.31.0 with `EXECUTION_PLANE_VERSION` |
| ansible-runner (disk-loss only) | 3.31.0 | 2026-07-20 | no 3.33.0 tag exists (404, 2026-12-10) |
| ChaosHub branch | `v3.33.x` | exists since after 2026-10-20 | differs from `v3.31.x` in fault definitions only by image tags (GitHub compare, 2026-12-10) |
| Game-day step image (console MVP) | `docker.io/litmuschaos/k8s:3.33.0` | 2026-10-27 | — |

Regenerate with `./generate-manifests.sh` (needs `helm`); the output must be
diffed before it is committed (memory: regenerating reverts hand-edits).

## Game-day files

| File | What |
|---|---|
| `manifests/gameday-rbac.yaml` | `adhar-chaos-gameday` (the platform's game-day account) and Role `adhar-gameday-engines` in adhar-system. No ClusterRoleBinding to `k8s-chaos-admin` (G0-1). |
| `manifests/chaos-settings.yaml` | ConfigMap `adhar-chaos-settings`: the safety lever and caps. Runtime state, ignored by Argo CD's self-heal. |
| `manifests/policies.yaml` | Kyverno `adhar-chaosengine-guardrails` (#8) and `adhar-gameday-templates-crossplane-only` (#9). |
| `manifests/gameday-catalogue.yaml` | ConfigMap `adhar-gameday-catalogue`: the scenario catalogue (source of truth since G1). |
| `policy-tests/` | `make policy-test` fixtures. |
