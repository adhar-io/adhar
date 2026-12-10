#!/bin/bash
set -euo pipefail

# Update Cilium manifest using Helm.
#
# install.yaml is GENERATED: never edit it by hand. Everything this platform
# needs that the chart does not render by default lives in values.yaml or in the
# flags below, because a hand edit is silently reverted by the next regeneration
# (which is how install.yaml came to carry three of them — see the notes below
# and TestCiliumManifestIsWhatTheGeneratorProduces).
HACK_DIR="$(cd "$(dirname "$0")" && pwd)"
# Anchored to the script location so output lands in the same place regardless
# of the directory the script is invoked from.
INSTALL_YAML="$HACK_DIR/../../platform/controllers/adharplatform/resources/cilium/install.yaml"
# Keep in step with generate-clustermesh.sh (TestCiliumVersionIsPinnedConsistently).
CILIUM_VERSION="1.20.5"
CILIUM_NAMESPACE="adhar-system"
# The chart branches on .Capabilities.KubeVersion (AppArmor as a securityContext
# field from 1.30, `hostUsers` from 1.33), and without this flag the answer is
# whatever Kubernetes the local helm binary was built against: the same script
# rendered the pre-1.30 AppArmor ANNOTATIONS under Helm 3 and the field under
# Helm 4. Pinned to the version the platform provisions
# (globals.DefaultKubernetesVersion); the result applies to Kubernetes >= 1.30.
KUBE_VERSION="1.37.0"

# The rendering also depends on the Helm MAJOR version, through how a null is
# coalesced: the chart tests `debug.verbose`, `nodePort.addresses` and
# `k8s.apiServerURLs` with `hasKey`, and its own values.yaml sets them to `~`.
# Helm 4 drops a null chart default (key absent, nothing rendered) and keeps a
# null from a -f file; Helm 3 does the exact opposite. values.yaml is written
# for Helm 4 (those three keys are left unset), so Helm 3 renders
# `debug-verbose: ""`, `nodeport-addresses: ""` and an empty
# `--k8s-api-server-urls=` agent flag from the same inputs, passes every check
# below and writes them. The Makefile pins Helm 4 (`make helm`,
# then `export PATH=$PWD/bin:$PATH`); a `helm` picked up from the system PATH is
# very often still 3.x. Keep in step with generate-clustermesh.sh
# (TestCiliumGeneratorsRefuseAHelmTheyWereNotWrittenFor).
HELM_FOUND="$(helm version --template '{{.Version}}' 2>/dev/null || true)"
case "$HELM_FOUND" in
    v4.*) ;;
    *)
        echo "refusing to render Cilium with helm '${HELM_FOUND:-not found}': this generator is written for Helm 4" >&2
        echo "(run 'make helm' and put \$PWD/bin first on PATH; Helm 3 renders empty settings from the same values)" >&2
        exit 1
        ;;
esac

# Use Helm to generate the Cilium manifest including CRDs
helm repo add cilium https://helm.cilium.io/ >/dev/null 2>&1 || true
helm repo update cilium >/dev/null

# The CA must SURVIVE a regeneration. Helm mints a fresh self-signed `cilium-ca`
# on every render, and that CA is what a Cluster Mesh is defined by: every Adhar
# cluster ships this one, clustermesh.yaml is pinned to it
# (generate-clustermesh.sh), and the per-cluster Hubble and clustermesh
# certificates are issued from it (hubble_certs.go, clustermesh_certs.go). A new
# CA in a release would leave an upgraded cluster unable to authenticate a peer
# that has not been upgraded yet. It used to be restored by hand after each
# regeneration; now the existing one is fed back in.
CA_ARGS=()
if [ -f "$INSTALL_YAML" ] && grep -q "name: cilium-ca" "$INSTALL_YAML"; then
    CA_CRT="$(python3 "$HACK_DIR/read-cilium-ca.py" "$INSTALL_YAML" crt)"
    CA_KEY="$(python3 "$HACK_DIR/read-cilium-ca.py" "$INSTALL_YAML" key)"
    [ -n "$CA_CRT" ] && [ -n "$CA_KEY" ] || { echo "could not read cilium-ca from $INSTALL_YAML" >&2; exit 1; }
    CA_ARGS=(--set "tls.ca.cert=$CA_CRT" --set "tls.ca.key=$CA_KEY")
else
    echo "WARNING: no existing cilium-ca in $INSTALL_YAML - Helm will mint a NEW CA." >&2
    echo "         Regenerate clustermesh.yaml too, and expect existing meshes to need re-joining." >&2
fi

TMP="$(mktemp)"
trap 'rm -f "$TMP"' EXIT
helm template cilium cilium/cilium --namespace "$CILIUM_NAMESPACE" --version "$CILIUM_VERSION" \
    --kube-version "$KUBE_VERSION" --include-crds -f "$HACK_DIR/values.yaml" \
    ${CA_ARGS[@]+"${CA_ARGS[@]}"} > "$TMP"

# Refuse a rendering that would undo what values.yaml exists to prevent, rather
# than writing it and relying on a test run to notice.
if grep -q '^kind: Namespace$' "$TMP"; then
    echo "refusing to write install.yaml: the chart rendered a Namespace (secretsNamespace.create must stay false in values.yaml)" >&2
    exit 1
fi
if [ ${#CA_ARGS[@]} -gt 0 ] && ! grep -q "ca.crt: $CA_CRT\$" "$TMP"; then
    echo "refusing to write install.yaml: the rendered cilium-ca is not the existing one" >&2
    exit 1
fi

cp "$TMP" "$INSTALL_YAML"

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoBootstrapProbeShipsAOneSecondTimeout). Idempotent.
python3 "$HACK_DIR/../probe-timeouts.py" --seconds 5 "$INSTALL_YAML"
echo "Cilium manifest updated to version $CILIUM_VERSION (rendered for Kubernetes $KUBE_VERSION)."
echo "Now run generate-clustermesh.sh: clustermesh.yaml is rendered from the same chart version."
