#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="3.10.0"

echo "# KYVERNO INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/security/kyverno/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add kyverno https://kyverno.github.io/kyverno/ --force-update
helm repo update kyverno
helm template --include-crds --namespace adhar-system kyverno kyverno/kyverno -f values.yaml --version ${CHART_VERSION} --set crds.enabled=true >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
