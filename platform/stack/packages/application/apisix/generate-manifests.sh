#!/bin/bash
# Renders the Apache APISIX chart (with its bundled APISIX Ingress Controller)
# into manifests/install.yaml. Edit values.yaml or this script, never the output.
#
# Post-render (post-render.py), each one a decision rather than a tweak:
#   * the controller's apisix.apache.org CRDs are kept (--include-crds), the
#     Gateway API CRDs are REFUSED: they belong to the bootstrap, on the version
#     Cilium is built against, and a second copy would downgrade or upgrade
#     them under the platform's edge;
#   * no Secret and no admission webhook may come out of the chart: the admin
#     keys are minted by ESO (manifests/admin-credentials.yaml), and a webhook
#     would commit a render-time private key into Git;
#   * enableServiceLinks: false on every pod (ADR-0011: one namespace with
#     hundreds of Services; CONFLICTS.md §2);
#   * every image pinned to a tag, never `latest`;
#   * sync waves: CRDs -5, the gateway and controller 2, the GatewayProxy 3
#     (it needs the CRD and the admin Service).
set -euo pipefail

cd "$(dirname "$0")"

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="3.1.0"   # appVersion 3.21.0; bundles apisix-ingress-controller 1.5.0 (controller 2.2.0)

TMP="$(mktemp)"
trap 'rm -f "${TMP}"' EXIT

helm repo add apisix https://charts.apiseven.com --force-update >/dev/null
helm repo update apisix >/dev/null
helm template --kube-version 1.38.0 --namespace adhar-system apisix apisix/apisix \
  -f values.yaml --version "${CHART_VERSION}" --include-crds >"${TMP}"

{
  echo "# APISIX INSTALL RESOURCES"
  echo "# This file is auto-generated with 'platform/stack/packages/application/apisix/generate-manifests.sh'"
  echo "# chart apisix/apisix ${CHART_VERSION}"
  python3 ./post-render.py "${TMP}"
} >"${INSTALL_YAML}"

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node (TestNoProbeShipsAOneSecondTimeout).
# Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
