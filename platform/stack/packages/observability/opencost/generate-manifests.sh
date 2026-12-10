#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="2.5.30"

echo "# OPENCOST INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/observability/opencost/generate-manifests.sh'" >>${INSTALL_YAML}


helm repo add opencost https://opencost.github.io/opencost-helm-chart --force-update
helm repo update
helm template --namespace adhar-system opencost opencost/opencost -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
