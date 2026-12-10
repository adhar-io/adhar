#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="2.37.0"

echo "# CODER INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/application/coder/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add coder-v2 https://helm.coder.com/v2 --force-update
helm repo update
helm template --namespace adhar-system coder coder-v2/coder -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
