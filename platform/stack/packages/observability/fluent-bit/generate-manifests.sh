#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="0.59.0"

echo "# FLUENT-BIT INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/observability/fluent-bit/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add fluent https://fluent.github.io/helm-charts --force-update
helm repo update fluent
# --api-versions monitoring.coreos.com/v1 so the ServiceMonitor (capability-gated
# in the chart) renders into the static manifest that ArgoCD applies; the CRD is
# provided by the kube-prometheus package at deploy time.
helm template --namespace adhar-system fluent-bit fluent/fluent-bit -f values.yaml --version ${CHART_VERSION} --include-crds --api-versions monitoring.coreos.com/v1 >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
# The ServiceMonitor is an instance of kube-prometheus' CRD: on a fresh cluster
# it must not be applied before that CRD exists, so it goes in wave 10 with every
# other package's monitoring CRs. The chart offers no annotations for it, and
# this used to be a hand-edit of install.yaml that a regeneration silently
# dropped — so it lives here now, and the render fails if it cannot be applied.
python3 - "${INSTALL_YAML}" <<'PYEOF'
import sys
path = sys.argv[1]
text = open(path).read()
old = "kind: ServiceMonitor\nmetadata:\n  name: fluent-bit\n"
new = ("kind: ServiceMonitor\nmetadata:\n  annotations:\n"
       "    argocd.argoproj.io/sync-wave: \"10\"\n  name: fluent-bit\n")
if text.count(old) != 1:
    sys.exit(f"post-render: expected one ServiceMonitor fluent-bit without annotations, found {text.count(old)}")
open(path, "w").write(text.replace(old, new))
print("post-render: ServiceMonitor fluent-bit at sync-wave 10")
PYEOF

python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
