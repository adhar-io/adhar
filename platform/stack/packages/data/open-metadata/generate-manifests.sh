#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="2.0.1"

echo "# OPEN-METADATA INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/data/open-metadata/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add open-metadata https://helm.open-metadata.org --force-update
helm repo update open-metadata
helm template --include-crds --namespace adhar-system openmetadata open-metadata/openmetadata -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
