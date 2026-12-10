#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="2.5.2"

echo "# SPARK-OPERATOR INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/data/spark-operator/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add spark-operator https://kubeflow.github.io/spark-operator --force-update
helm repo update
helm template --include-crds --namespace adhar-system spark-operator spark-operator/spark-operator -f values.yaml --version ${CHART_VERSION} --set crds.enabled=true  >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
