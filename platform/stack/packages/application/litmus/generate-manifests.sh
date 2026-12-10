#!/bin/bash
set -e

# LitmusChaos — the platform's chaos-engineering engine, rendered from THREE
# upstream charts because Litmus 3.x splits into a control plane, an execution
# plane and a fault catalogue:
#
#   litmus            ChaosCenter: frontend + graphql server + auth server. The
#                     UI, the experiment history, the probes. -> install.yaml
#   litmus-core       chaos-operator + the ChaosEngine/ChaosExperiment/
#                     ChaosResult CRDs. Nothing runs without this: the operator
#                     is what turns a ChaosEngine into a running fault.
#                     -> core.yaml
#   kubernetes-chaos  the 29 Kubernetes ChaosExperiment definitions (pod-delete,
#                     pod-cpu-hog, node-drain, …). These are the faults a user
#                     picks from; without them ChaosCenter is an empty console.
#                     -> experiments.yaml
#
# Upstream's own install path is "apply ChaosCenter, then enrol a chaos
# infrastructure from the UI, which hands you a manifest with a token". That is
# a manual step at the end of an `adhar up`, so the execution plane is installed
# declaratively here instead and the platform ships ready to run a game day.
#
# MongoDB is NOT rendered from these charts — manifests/platform-mongodb.yaml
# provisions it through the platform's MongoDB operator. See values.yaml.

CHART_VERSION="3.30.0"
CORE_VERSION="3.31.1"
EXPERIMENTS_VERSION="3.31.0"
# The execution plane's IMAGES run 3.33.0 although its charts stop at 3.31
# (game days G0-3, 2026-12-10). Upstream published chaos-operator, chaos-runner,
# chaos-exporter and go-runner 3.33.0 on Docker Hub on 2026-10-27 (multi-arch
# OCI indexes, amd64 + arm64), and the chaos-charts hub branch v3.33.x differs
# from v3.31.x in the fault definitions ONLY by those image tags (GitHub compare
# v3.31.x...v3.33.x, checked 2026-12-10), so the 3.31.0 kubernetes-chaos
# definitions are correct for 3.33.0 binaries. ansible-runner has NO 3.33.0 tag
# (404 on 2026-12-10): disk-loss, its one fault, a node fault only platform
# staff may run, stays on ansible-runner 3.31.0.
EXECUTION_PLANE_VERSION="3.33.0"

helm repo add litmuschaos https://litmuschaos.github.io/litmus-helm/ --force-update
helm repo update litmuschaos

render() {
  local out="$1" chart="$2" version="$3" wave="$4"; shift 4
  echo "# LITMUSCHAOS ${chart} RESOURCES" >"${out}"
  echo "# This file is auto-generated with 'platform/stack/packages/application/litmus/generate-manifests.sh'" >>"${out}"
  # --include-crds is mandatory for litmus-core: it ships the chaos CRDs in the
  # chart's crds/ directory, which `helm template` omits by default, and the
  # ChaosExperiments in experiments.yaml are instances of them.
  helm template --namespace adhar-system litmus "litmuschaos/${chart}" \
    --version "${version}" --include-crds "$@" >>"${out}"

  python3 - "${out}" "${wave}" <<'PYEOF'
import os, sys, yaml
path, wave = sys.argv[1], sys.argv[2]
docs = [d for d in yaml.safe_load_all(open(path)) if d]
# The fault catalogue chart (kubernetes-chaos) re-ships litmus-core's
# chaosexperiments CRD under --include-crds. Two copies in one Application is
# Argo CD's RepeatedResourceWarning, and two waves owning one CRD; core.yaml
# (wave 0) is its single owner, so the catalogue render drops CRDs.
if os.environ.get("DROP_CRDS") == "1":
    docs = [d for d in docs if d.get("kind") != "CustomResourceDefinition"]
workloads = 0
for d in docs:
    # Ordering is explicit rather than left to Argo CD's kind heuristics: the
    # CRDs and the operator must be established before the 29 ChaosExperiment
    # instances, and the ChaosCenter must not start before its database.
    d.setdefault("metadata", {}).setdefault("annotations", {}).setdefault(
        "argocd.argoproj.io/sync-wave", wave)
    if d.get("kind") not in ("Deployment", "StatefulSet", "DaemonSet"):
        continue
    # One namespace for every package (ADR-0011) means Kubernetes injects a
    # <NAME>_PORT env var per Service, and the graphql server reads its
    # configuration from the environment; cosign's Service/webhook becomes
    # WEBHOOK_PORT=tcp://10.x.x.x:443, the shape that has crashed other packages
    # here (CONFLICTS.md). Litmus discovers nothing through service links.
    spec = d.get("spec", {}).get("template", {}).get("spec")
    if spec is not None and "enableServiceLinks" not in spec:
        spec["enableServiceLinks"] = False
        workloads += 1
    # The chaos-operator runs a CLUSTER-WIDE Pod informer (it watches every pod
    # to track runner and experiment pods), so its working set scales with the
    # cluster, not with the chaos load. The litmus-core chart ships a 128Mi
    # limit: on this platform's production catalogue (400+ pods) the operator
    # was OOMKilled during its first real reconcile — every run reported an
    # unevaluated probe and a deleted engine's finalizer never cleared.
    if d.get("kind") == "Deployment" and d["metadata"].get("name") == "litmus":
        for c in spec.get("containers", []):
            if c.get("name") == "chaos-operator":
                c["resources"] = {"requests": {"cpu": "50m", "memory": "192Mi"},
                                  "limits": {"cpu": "500m", "memory": "768Mi"}}
with open(path, "w") as f:
    f.write("\n---\n".join(yaml.safe_dump(d, sort_keys=False) for d in docs))
print(f"{path}: wave {wave}, enableServiceLinks=false on {workloads} workload(s)")
PYEOF
}

# Wave 0: CRDs + the chaos operator. Everything else is an instance of these.
render manifests/core.yaml         litmus-core      "${CORE_VERSION}"        0 \
  --set "operator.image.tag=${EXECUTION_PLANE_VERSION}" \
  --set "runner.image.tag=${EXECUTION_PLANE_VERSION}" \
  --set "exporter.image.tag=${EXECUTION_PLANE_VERSION}"
# Wave 2: the fault catalogue, after the CRDs are established.
DROP_CRDS=1 render manifests/experiments.yaml  kubernetes-chaos "${EXPERIMENTS_VERSION}" 2 \
  --set "image.litmusGO.tag=${EXECUTION_PLANE_VERSION}" \
  --set "image.litmusLIBImage.tag=${EXECUTION_PLANE_VERSION}"
# Wave 3: ChaosCenter, after manifests/platform-mongodb.yaml (waves 0-1).
render manifests/install.yaml      litmus           "${CHART_VERSION}"       3 -f values.yaml

# Edits the chart cannot express (the auth server reads litmus-oidc). Keep last.
python3 post-render.py manifests/install.yaml
