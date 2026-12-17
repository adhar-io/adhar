#!/bin/bash
set -e

# Tekton ships release manifests (no official Helm chart). Pinned versions.
#
# The three move TOGETHER: each Dashboard release names the Pipelines and
# Triggers lines it supports (v0.75.0: Pipelines v1.18.x LTS and v1.19.x,
# Triggers v0.38.x LTS), so Triggers stays on v0.38.x until a Dashboard release
# lists a newer line.
#
# v1.18.0/v0.37.3/v0.74.0 -> v1.19.0/v0.38.1/v0.75.0 (2026-12-17), read from
# the release notes and an object-by-object diff of this output:
#   * Triggers v0.38.0: the EventListener sink refuses a body over
#     `-el-max-body-size` (default 3 MiB, now in the controller's args) with
#     413. A Gitea push payload is far below it; nothing here overrides it.
#   * Triggers v0.38.0: tekton-triggers-aggregate-edit no longer grants
#     ClusterInterceptors/ClusterTriggerBindings. app-ci's EventListener reads
#     them through tekton-triggers-eventlistener-clusterroles, not edit.
#   * Triggers v0.38.0 adds the ScheduledTemplate CRD (schemaless, like every
#     triggers.tekton.dev CRD still is).
#   * Pipelines v1.19.0: pathless OTLP http/protobuf endpoints now target "/".
#     Metrics here stay on `metrics-protocol: prometheus` and tracing is off,
#     so nothing changes; no metric was renamed. feature-flags is unchanged.
#
# After any bump run the guards that read this output:
#   go test ./platform/controllers/adharplatform/ -run 'Tekton|AffinityRelocator|IgnoreDifferences'
# TestEveryShippedTektonObjectFitsItsCRDSchema is the one that matters most:
# since Pipelines v0.70.0 the CRDs carry structural schemas, the apiserver
# validates and prunes against them, and Argo CD's server-side apply REJECTS a
# manifest carrying a field the schema does not declare.
PIPELINE_VERSION="v1.19.0"
TRIGGERS_VERSION="v0.38.1"
DASHBOARD_VERSION="v0.75.0"

# Releases moved off storage.googleapis.com/tekton-releases (which stops at
# Pipelines v1.4 / Triggers v0.33) to infra.tekton.dev, which serves every
# release, old and new, byte for byte.
RELEASES="https://infra.tekton.dev/tekton-releases"

INSTALL_YAML="manifests/install.yaml"

echo "# TEKTON INSTALL RESOURCES (pipelines ${PIPELINE_VERSION}, triggers ${TRIGGERS_VERSION}, dashboard ${DASHBOARD_VERSION})" > ${INSTALL_YAML}
echo "# Auto-generated with 'platform/stack/packages/application/tekton/generate-manifests.sh'" >> ${INSTALL_YAML}

for url in \
  "${RELEASES}/pipeline/previous/${PIPELINE_VERSION}/release.yaml" \
  "${RELEASES}/triggers/previous/${TRIGGERS_VERSION}/release.yaml" \
  "${RELEASES}/triggers/previous/${TRIGGERS_VERSION}/interceptors.yaml" \
  "${RELEASES}/dashboard/previous/${DASHBOARD_VERSION}/release-full.yaml"; do
  echo "---" >> ${INSTALL_YAML}
  curl -sSfL "$url" >> ${INSTALL_YAML}
done

# All platform packages deploy into adhar-system.
sed -i.bak 's/tekton-pipelines-resolvers/adhar-system/g; s/tekton-pipelines/adhar-system/g' ${INSTALL_YAML}
rm -f ${INSTALL_YAML}.bak

# Tekton's webhook cert Secret is called "webhook-certs" upstream, which collides
# with sigstore policy-controller (the cosign package) now that every package
# shares adhar-system (ADR-0011). policy-controller hardcodes that Secret name in
# its binary; Tekton takes it from the WEBHOOK_SECRET_NAME env var, so Tekton is
# the side that renames. Rewrites the Secret, the Role resourceNames entry and the
# env value -- but never the already-distinct "triggers-webhook-certs".
python3 - ${INSTALL_YAML} <<'PYEOF'
import re, sys
p = sys.argv[1]
s = open(p).read()
s, n = re.subn(r'(?<![-\w])webhook-certs\b', 'tekton-webhook-certs', s)
open(p, 'w').write(s)
print(f"renamed Secret/webhook-certs -> Secret/tekton-webhook-certs ({n} reference(s))")
PYEOF

# Every package shares adhar-system (ADR-0011), so Kubernetes injects a
# <NAME>_PORT env var for every Service in the namespace. Tekton's own
# Service/webhook turns into WEBHOOK_PORT=tcp://10.x.x.x:443, and knative's
# PortFromEnv parses that as an integer:
#
#   panic: ... knative.dev/pkg/webhook.PortFromEnv
#   github.com/tektoncd/triggers/cmd/webhook/main.go:140
#
# The pipelines webhook survives because upstream pins WEBHOOK_PORT explicitly,
# which overrides the injected value. The TRIGGERS webhook does not, so it
# crash-looped on every cluster. Turning service links off removes the whole
# class rather than patching one variable at a time -- Tekton addresses its
# peers by DNS, never through link variables.
python3 - ${INSTALL_YAML} <<'PYEOF'
import sys, yaml

path = sys.argv[1]
docs = list(yaml.safe_load_all(open(path)))
patched = []
for d in docs:
    if not d or d.get("kind") not in ("Deployment", "StatefulSet"):
        continue
    spec = d["spec"]["template"]["spec"]
    if spec.get("enableServiceLinks") is False:
        continue
    spec["enableServiceLinks"] = False
    patched.append(d["metadata"]["name"])

with open(path, "w") as fh:
    yaml.safe_dump_all([d for d in docs if d], fh, default_flow_style=False, sort_keys=False)
print(f"enableServiceLinks=false on {len(patched)} workload(s): {', '.join(patched)}")
PYEOF

# Two settings this platform depends on, applied here because the release
# manifests do not carry them. Both were hand-edited into manifests/install.yaml
# until 2026-11-27, where the next regeneration would have reverted them without
# a word (and with them every Maven build and every TaskRun admission).
#
# 1. config-defaults `default-pod-template`: every TaskRun pod gets fsGroup 1000,
#    so the shared workspace volume is group-owned by -- and writable to -- the
#    uid the platform's Tasks run as. The Tasks set `runAsUser: 1000` (they
#    must: Pod Security `restricted` rejects a step container that can run as
#    root: `container "step-mvn" must set securityContext.runAsNonRoot`).
#    Dropping to uid 1000 without an fsGroup made the workspace unwritable and
#    every Maven build died with
#
#      java.nio.file.AccessDeniedException: /workspace/source/.m2
#
#    fsGroup is a POD-level setting, so it cannot live in a Task's stepTemplate;
#    setting it here applies to every TaskRun in the cluster, including ones
#    created later by triggers.
#
#    fsGroupChangePolicy is Always, NOT OnRootMismatch. OnRootMismatch makes the
#    kubelet check only the volume ROOT: once that is group 1000 it skips the
#    recursive pass, so anything a DIFFERENT uid wrote deeper in a reused
#    workspace keeps its old ownership. A pipeline whose clone once ran as root
#    stayed broken for every later run:
#
#      failed to create directory '/workspace/source/src/.../node_modules':
#      Permission denied (os error 13)
#
#    Always re-applies group ownership on every mount, so a reused PVC
#    self-heals. The cost is a recursive chgrp at mount time, negligible for
#    source workspaces.
#
# 2. feature-flags `set-security-context: "true"`: Tekton must stamp a
#    securityContext on the containers it injects. With it false, `prepare`,
#    `place-scripts` and `working-dir-initializer` get none, and any TaskRun pod
#    is rejected the moment Pod Security `restricted` applies to its namespace:
#
#      pods "release-adhar-ui-...-publish-pod" is forbidden: violates PodSecurity
#      "restricted:latest": allowPrivilegeEscalation != false (containers
#      "prepare", "place-scripts", "working-dir-initializer", "step-publish" ...)
#
#    (TaskRun reason=PodAdmissionFailed, a Degraded adhar-libraries.) Upstream
#    made "true" the default in Pipelines v1.16.0; it is still set here so the
#    platform does not depend on a default that has already moved once.
#
# The step stops if either ConfigMap is missing or the key it sets does not
# take, rather than writing a manifest without them.
python3 - ${INSTALL_YAML} <<'PYEOF'
import sys, yaml

path = sys.argv[1]
docs = [d for d in yaml.safe_load_all(open(path)) if d]

POD_TEMPLATE = """securityContext:
  fsGroup: 1000
  fsGroupChangePolicy: Always
"""
want = {
    "config-defaults": ("default-pod-template", POD_TEMPLATE),
    "feature-flags": ("set-security-context", "true"),
}
done = []
for d in docs:
    name = (d.get("metadata") or {}).get("name")
    if d.get("kind") != "ConfigMap" or name not in want:
        continue
    key, value = want[name]
    d.setdefault("data", {})[key] = value
    done.append(name)
if sorted(done) != sorted(want):
    sys.exit(f"platform Tekton settings: expected exactly one each of {sorted(want)}, patched {sorted(done)}")

with open(path, "w") as fh:
    yaml.safe_dump_all(docs, fh, default_flow_style=False, sort_keys=False)

for d in yaml.safe_load_all(open(path)):
    name = ((d or {}).get("metadata") or {}).get("name")
    if d and d.get("kind") == "ConfigMap" and name in want:
        key, value = want[name]
        if d["data"].get(key) != value:
            sys.exit(f"ConfigMap/{name} {key} did not take")
tpl = yaml.safe_load(POD_TEMPLATE)
if tpl != {"securityContext": {"fsGroup": 1000, "fsGroupChangePolicy": "Always"}}:
    sys.exit("default-pod-template no longer parses to the fsGroup settings")
print("platform settings: config-defaults default-pod-template (fsGroup 1000, Always), feature-flags set-security-context=true")
PYEOF

# tekton-triggers-core-interceptors: a preferred pod anti-affinity across nodes.
# Every EventListener trigger calls this one Service for its `cel` interceptor.
# On GCP (2026-12-04) its one pod sat on a worker that went NotReady, and
# el-app-ci logged `Post ".../cel": net/http: TLS handshake timeout`, then
# `connection refused`, for ~12 pushes over three minutes; Gitea delivers a push
# once, so each of those builds was silently lost. The app-ci catch-up in
# adhar-supply-chain (76-app-ci-catchup.yaml) is what recovers them.
#
# ONE replica stays, as for every package (TestNoPackageWorkloadShipsMoreThanOneReplica:
# HA is the cluster's choice, not a manifest default), and so no
# PodDisruptionBudget: on one replica it would block every drain. The
# anti-affinity costs nothing at one replica and spreads the pods the moment a
# cluster runs more. More than one is safe: every replica serves the
# certificate in Secret tekton-triggers-core-interceptors-certs (read per
# handshake through an informer), and a replica that loses the race to fill an
# empty Secret gets a conflict on its resourceVersion-guarded Update instead of
# writing a second CA (triggers v0.37.3 pkg/interceptors/server/server.go
# createCerts; byte-identical in v0.38.1). PREFERRED, not required: on single-node Kind a required rule
# would leave a second pod Pending. The step stops if the Deployment is not
# there to patch.
python3 - ${INSTALL_YAML} <<'PYEOF'
import sys, yaml

path = sys.argv[1]
docs = [d for d in yaml.safe_load_all(open(path)) if d]
NAME = "tekton-triggers-core-interceptors"
found = [d for d in docs if d.get("kind") == "Deployment" and d["metadata"].get("name") == NAME]
if len(found) != 1:
    sys.exit(f"interceptor spread: expected one Deployment/{NAME}, found {len(found)}")
dep = found[0]
selector = dep["spec"]["selector"]["matchLabels"]
dep["spec"]["template"]["spec"]["affinity"] = {"podAntiAffinity": {
    "preferredDuringSchedulingIgnoredDuringExecution": [{
        "weight": 100,
        "podAffinityTerm": {"topologyKey": "kubernetes.io/hostname",
                            "labelSelector": {"matchLabels": dict(selector)}}}]}}
with open(path, "w") as fh:
    yaml.safe_dump_all(docs, fh, default_flow_style=False, sort_keys=False)
print(f"interceptor spread: Deployment/{NAME} preferred anti-affinity across nodes")
PYEOF

# Upstream Tekton ships its own Namespace objects (tekton-pipelines,
# tekton-pipelines-resolvers) labelled pod-security.kubernetes.io/enforce:
# restricted. Rebased onto adhar-system (ADR-0011) they become the PLATFORM
# namespace carrying "restricted" — every sync of this package stamped the
# label onto adhar-system until another Application's namespace metadata
# removed it, and in between any plain pod (a Tekton clone step, a kubectl
# run) was refused with `violates PodSecurity "restricted:latest"`
# (2026-09-15 DO bring-up). Drop the Namespace documents entirely, as the
# kpack and Kubeflow generators do (see packages/CONFLICTS.md).
python3 - manifests/install.yaml <<'PYEOF'
import sys
path = sys.argv[1]
docs = open(path).read().split('\n---\n')
kept = [d for d in docs if 'kind: Namespace' not in d]
open(path, 'w').write('\n---\n'.join(kept))
print(f"dropped {len(docs) - len(kept)} Namespace document(s)")
PYEOF

# The resolvers ship their own config-logging and config-observability. Upstream
# they sit in tekton-pipelines-resolvers, apart from the pipelines' copies; the
# namespace rewrite above lands both pairs on the same adhar-system names, so the
# Application carried each object twice (Argo CD RepeatedResourceWarning) and
# whichever copy applied last won. The copies carry the same settings (only the
# commented `_example` text differs), so the resolvers' are dropped and the
# resolvers read the pipelines' — which is what the cluster ended up doing
# anyway. If a future release makes the settings differ, this stops instead:
# rename the resolvers' copies then and repoint their CONFIG_*_NAME env vars.
python3 - manifests/install.yaml <<'PYEOF'
import sys, yaml
path = sys.argv[1]
docs = open(path).read().split('\n---\n')
first, kept, dropped = {}, [], []
for d in docs:
    obj = yaml.safe_load(d)
    if not isinstance(obj, dict) or not obj.get('kind'):
        kept.append(d)
        continue
    meta = obj.get('metadata') or {}
    key = (obj.get('apiVersion'), obj['kind'], meta.get('namespace'), meta.get('name'))
    if key not in first:
        first[key] = obj
        kept.append(d)
        continue
    settings = lambda o: {k: v for k, v in (o.get('data') or {}).items() if k != '_example'}
    if obj['kind'] != 'ConfigMap' or settings(obj) != settings(first[key]):
        sys.exit(f"{obj['kind']}/{meta.get('name')} appears twice with different content; "
                 "rename one copy instead of dropping it")
    dropped.append(meta.get('name'))
open(path, 'w').write('\n---\n'.join(kept))
print(f"dropped {len(dropped)} duplicate document(s): {', '.join(dropped)}")
PYEOF

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
