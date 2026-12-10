#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="3.14.0"

echo "# METRICS_SERVER INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/observability/metrics-server/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add metrics-server https://kubernetes-sigs.github.io/metrics-server --force-update
helm repo update metrics-server
helm template --namespace adhar-system metrics-server metrics-server/metrics-server -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}
# The chart names its RBAC `system:metrics-server…`. Kubernetes reserves the
# `system:` prefix for itself, and DOKS enforces that: its ValidatingAdmissionPolicy
# deny-system-rbac-deletion refuses to delete ANY Role/ClusterRole(Binding) so
# named, so Argo CD could never prune them and a composite DOKS DataPlane hung
# in deletion on this package's Application (2026-12-10,
# TestNoPackageShipsRBACUnderTheReservedSystemPrefix). Our own names, then;
# the roleRef to Kubernetes' real `system:auth-delegator` is left alone.
python3 - "${INSTALL_YAML}" <<'PYEOF'
import sys
path = sys.argv[1]
s = open(path).read()
n = s.count("name: system:metrics-server")
if n != 4:
    sys.exit(f"generate-manifests: expected 4 'name: system:metrics-server' references (two ClusterRoles, the binding and its roleRef), found {n}; the chart changed")
open(path, "w").write(s.replace("name: system:metrics-server", "name: adhar:metrics-server"))
PYEOF

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
