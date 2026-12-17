#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
# grafana-community/loki chart (Loki 3.x). The old loki-stack chart (Loki 2.6.1)
# is deprecated and lacks limits_config.volume_enabled, which Grafana's logs
# volume panel requires. The OSS chart left grafana/helm-charts on 2026-03-16
# (forked at 6.55.0); grafana/loki 7.x is the Grafana Enterprise Logs chart.
CHART_VERSION="22.2.0"

echo "# LOKI INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/observability/loki-stack/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add grafana-community https://grafana-community.github.io/helm-charts --force-update
helm repo update
helm template --namespace adhar-system loki grafana-community/loki -f values.yaml --version ${CHART_VERSION} --include-crds >>${INSTALL_YAML}
