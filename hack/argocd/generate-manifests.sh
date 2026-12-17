#!/bin/bash

# Update ArgoCD manifest using Helm
HACK_DIR="$(cd "$(dirname "$0")" && pwd)" # Ensure HACK_DIR is an absolute path
# Anchored to the script location so output lands in the same place regardless
# of the directory the script is invoked from (a relative path here once
# spawned a stray hack/argocd/platform/... copy of the manifests).
MANIFEST_DIR="$HACK_DIR/../../platform/controllers/adharplatform/resources/argocd"
INSTALL_YAML="$MANIFEST_DIR/install.yaml"
INSTALL_HA_YAML="$MANIFEST_DIR/install-ha.yaml"
ARGOCD_VERSION="10.20.12" # argo-cd chart 10.20.12 (appVersion v3.6.6, global.image.tag pinned ahead in both values files) packages Argo CD app v3.6.7 (TestArgoCDVersionIsPinnedConsistently)
ARGOCD_NAMESPACE="adhar-system"

mkdir -p "$MANIFEST_DIR" # Ensure directory exists

# Use Helm to generate the ArgoCD manifest including CRDs
helm repo add argo https://argoproj.github.io/argo-helm
helm repo update argo
helm template argo-cd argo/argo-cd --namespace $ARGOCD_NAMESPACE --version "$ARGOCD_VERSION" -f "$HACK_DIR/values.yaml" --include-crds > "$INSTALL_YAML"
helm template argo-cd argo/argo-cd --namespace $ARGOCD_NAMESPACE --version "$ARGOCD_VERSION" -f "$HACK_DIR/values-ha.yaml" --include-crds > "$INSTALL_HA_YAML"
# Every probe carries an explicit timeout (design 0029 T6-14, TestNoBootstrapProbeShipsAOneSecondTimeout):
# the redis-ha subchart's haproxy probes expose no timeout value, so the step runs
# on the renders rather than through values.
python3 "$HACK_DIR/../probe-timeouts.py" --seconds 3 "$INSTALL_YAML" "$INSTALL_HA_YAML"

if [ -f "$INSTALL_YAML" ]; then
    echo "ArgoCD manifest with CRDs generated successfully."
else
    echo "Failed to generate ArgoCD manifest with CRDs."
    exit 1
fi

echo "ArgoCD manifest updated to version $ARGOCD_VERSION in namespace $ARGOCD_NAMESPACE."