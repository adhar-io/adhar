#!/bin/bash
set -euo pipefail

# Regenerate with the Makefile-pinned Helm (`make helm`, then PATH=<repo>/bin:$PATH).
cd "$(dirname "$0")"

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="1.12.7"
CHART="oci://ghcr.io/akuity/kargo-charts/kargo"

# Pull first, render from the tarball. `helm template oci://…` under Helm 4
# prints "Pulled: …" and "Digest: …" on STDOUT, so they landed in install.yaml as
# a YAML document with no kind, which Argo CD refuses for the whole package.
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
helm pull "$CHART" --version "$CHART_VERSION" -d "$WORK" >/dev/null

echo "# KARGO INSTALL RESOURCES" >"${INSTALL_YAML}"
echo "# This file is auto-generated with 'platform/stack/packages/application/kargo/generate-manifests.sh'" >>"${INSTALL_YAML}"

helm template --namespace adhar-system kargo "$WORK/kargo-${CHART_VERSION}.tgz" -f values.yaml --set crds.enabled=true >>"${INSTALL_YAML}"

if grep -qE '^(Pulled|Digest): ' "${INSTALL_YAML}"; then
  echo "generate-manifests: helm wrote pull progress into ${INSTALL_YAML}" >&2
  exit 1
fi

# Labels the chart cannot set on its own namespaces, and the Issuer's wave. Keep last.
python3 post-render.py "${INSTALL_YAML}"

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
