#!/bin/bash
set -e

# Hyperspike valkey-operator — a CRD-based operator (kind: Valkey) that manages
# Valkey cache/cluster instances. Distributed as a single release install bundle
# (the project's helm-charts repo currently ships an expired TLS cert), so we pin
# a release and vendor its install.yaml. Bump VERSION and re-run to update.
VERSION="v0.5.0"
INSTALL_YAML="manifests/install.yaml"

echo "# VALKEY OPERATOR INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/data/valkey/generate-manifests.sh'" >>${INSTALL_YAML}
echo "# Source: hyperspike/valkey-operator ${VERSION} release install bundle" >>${INSTALL_YAML}
# The upstream bundle installs into its own `valkey-operator-system` namespace,
# which it also creates. Every package installs into adhar-system (ADR-0011),
# so the Namespace object is dropped and every reference is rewritten; the
# operator finds its ConfigMap through its service account's namespace, so
# nothing inside the binary names the upstream one. These edits used to be made
# by hand on install.yaml, and a plain regeneration would have reverted them.
#
# valkeyImage — the Valkey SERVER every Valkey CR without `spec.image` runs,
# which is every cache the Cache composition makes. v0.5.0 moved the default
# to Valkey 9 (ghcr.io/hyperspike/valkey:9.2.1); the caches on a running
# platform are Valkey 8.1, and an RDB written by 9 cannot be read by 8, so the
# operator bump would also have been an irreversible server MAJOR upgrade of
# every cache. That is a planned migration, not an operator bump: pinned to the
# 8.1 build the previous operator shipped.
#
# The manager's memory limit is 256Mi (upstream 128Mi): it was raised for the
# platform before this edit moved into the generator.
VALKEY_IMAGE="ghcr.io/hyperspike/valkey:8.1.4"
curl -fsSL "https://github.com/hyperspike/valkey-operator/releases/download/${VERSION}/install.yaml" |
  awk 'BEGIN{RS="\n---\n"; ORS=""} !/\nkind: Namespace\n/ && !/^kind: Namespace\n/ {if (n++) printf "---\n"; print $0 "\n"}' |
  sed -e 's/namespace: valkey-operator-system$/namespace: adhar-system/' \
      -e "s#^  valkeyImage: .*#  valkeyImage: ${VALKEY_IMAGE}#" \
      -e 's/^            memory: 128Mi$/            memory: 256Mi/' >>${INSTALL_YAML}
for want in "namespace: adhar-system" "valkeyImage: ${VALKEY_IMAGE}" "memory: 256Mi"; do
  grep -q "${want}" ${INSTALL_YAML} || { echo "platform patch did not apply: ${want}" >&2; exit 1; }
done
if grep -q 'valkey-operator-system\|^kind: Namespace' ${INSTALL_YAML}; then
  echo "the upstream namespace survived the rewrite" >&2; exit 1
fi

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
