#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
# 9.2.2 = Falco 0.45.2 (libs 0.26.1, driver 11.0.1+driver). Never below 9.2.1:
# Falco <= 0.44 cannot load its modern eBPF probe on a kernel carrying
# 77515ab12e49 (signal tracepoint siginfo exposed as a scalar; GCP's
# 7.0.0-1018-gcp, Linux 6.18.53+) — see the driver note in values.yaml.
CHART_VERSION="9.2.2"

echo "# FALCO INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/security/falco/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add falcosecurity https://falcosecurity.github.io/charts --force-update
helm repo update falcosecurity
helm template --include-crds --namespace adhar-system falco falcosecurity/falco -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
