#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="0.26.1"

echo "# REDIS INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/data/redis/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add ot-container-kit https://ot-container-kit.github.io/helm-charts --force-update
helm repo update ot-container-kit
helm template --namespace adhar-system redis ot-container-kit/redis-operator -f values.yaml --version ${CHART_VERSION} --include-crds >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
