#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="1.13.34"

echo "# DAGSTER INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/data/dagster/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add dagster https://dagster-io.github.io/helm --force-update
helm repo update dagster
# The chart's values.schema.json $refs a REMOTE Kubernetes schema
# (raw.githubusercontent.com/yannh/kubernetes-json-schema), which Helm 3.16+
# refuses to resolve ("external schema $ref resolution is not supported") —
# and the failed render leaves a truncated install.yaml behind. Skip the
# schema check where the flag exists; older Helm validates as before.
SCHEMA_FLAG=""
if helm template --help 2>/dev/null | grep -q -- '--skip-schema-validation'; then
  SCHEMA_FLAG="--skip-schema-validation"
fi
helm template --include-crds --namespace adhar-system dagster dagster/dagster -f values.yaml --version ${CHART_VERSION} ${SCHEMA_FLAG} >>${INSTALL_YAML}
