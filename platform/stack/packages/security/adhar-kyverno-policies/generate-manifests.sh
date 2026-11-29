#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="3.10.0"

echo "# KYVERNO-POLICIES INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/security/adhar-kyverno-policies/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add kyverno https://kyverno.github.io/kyverno/ --force-update
helm repo update kyverno
# Chart 3.10.0 (Kyverno 1.20) renders the Pod Security Standards as CEL
# ValidatingPolicies (policies.kyverno.io) and nothing else: Kyverno 1.20 deleted
# the legacy kyverno.io engine, and the chart dropped its ClusterPolicy templates
# and the `policyType` switch with it. The PolicyExceptions in
# manifests/exceptions-*.yaml are policies.kyverno.io exceptions that name these
# policies by `policyRefs`; a policy renamed upstream needs its exceptions renamed.
helm template --namespace adhar-system kyverno-policies kyverno/kyverno-policies -f values.yaml --version ${CHART_VERSION} --set crds.enabled=true >>${INSTALL_YAML}
