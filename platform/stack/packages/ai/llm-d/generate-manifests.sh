#!/bin/bash
# Renders the llm-d router (standalone, agentgateway proxy) into manifests/install.yaml.
set -e
CHART_VERSION="v1.1.0"
# A fresh directory per run: untarring over a previous version's extraction in
# a shared /tmp keeps that version's templates beside the new ones (the 1.x
# chart moved its templates into templates/router/), and helm renders both.
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
helm pull oci://ghcr.io/llm-d/charts/llm-d-router-standalone --version ${CHART_VERSION} -d "${WORK}" >/dev/null
tar xzf "${WORK}/llm-d-router-standalone-${CHART_VERSION}.tgz" -C "${WORK}"
{ sed -n '1,10p' manifests/install.yaml | grep '^#'; helm template llm-d "${WORK}/llm-d-router-standalone" -n adhar-system -f values.yaml; } > manifests/install.yaml.new
mv manifests/install.yaml.new manifests/install.yaml
# The chart's EPP readiness probe times out after ONE second; on a loaded node
# that kills a healthy router (platform invariant: TestNoProbeShipsAOneSecondTimeout).
sed -i '' 's/^\([[:space:]]*\)timeoutSeconds: 1$/\1timeoutSeconds: 5/' manifests/install.yaml
echo "rendered llm-d router ${CHART_VERSION}"

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 manifests/install.yaml
