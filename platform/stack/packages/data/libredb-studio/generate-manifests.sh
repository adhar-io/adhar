#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
# Chart 0.1.122 -> app 1.3.0 (ghcr.io/libredb/libredb-studio:1.3.0), the newest 1.x. The chart
# is published ONLY as an OCI artifact (oci://ghcr.io/libredb/charts/...);
# there is no https Helm repository to `helm repo add`.
CHART_VERSION="0.1.122"

echo "# LIBREDB STUDIO INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/data/libredb-studio/generate-manifests.sh'" >>${INSTALL_YAML}

helm template --namespace adhar-system libredb-studio \
  oci://ghcr.io/libredb/charts/libredb-studio \
  --version ${CHART_VERSION} -f values.yaml >>${INSTALL_YAML}

# NOTE: manifests/platform-postgres.yaml (CNPG Cluster + credentials),
# manifests/datasources.yaml (ExternalSecrets mirroring every platform
# database credential), manifests/keycloak-client.yaml (OIDC client + client
# secret) and manifests/httproute.yaml are static and intentionally NOT
# regenerated here.

# The chart's `helm.sh/hook: test` Pod runs only on `helm test`; Argo CD does
# not map a bare `test` hook, so it would be synced as an ordinary Pod that
# exits and is tracked forever. A test fixture is not desired state: drop it.
python3 - "${INSTALL_YAML}" <<'PY'
import re, sys
path = sys.argv[1]
text = open(path, encoding="utf-8").read()
docs = re.split(r"(?m)^---\n", text)
kept = [d for d in docs if not re.search(r"(?m)^\s+helm\.sh/hook: test\s*$", d)]
open(path, "w", encoding="utf-8").write("---\n".join(kept))
PY

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
