#!/bin/bash
set -e

# =============================================================================
# REDUNDANCY NOTICE
# =============================================================================
# This GitOps Crossplane package is REDUNDANT with the Crossplane core that the
# Adhar BOOTSTRAP installs imperatively (see
# platform/controllers/adharplatform/resources/crossplane/, currently v2.5.0).
# Installing both would conflict on cluster-scoped resources (CRDs, RBAC, the
# crossplane-system Deployment, etc.).
#
# It is pinned to the SAME version as the bootstrap (v2.5.0) and kept ONLY for
# GitOps parity / declarative reference. Prefer the bootstrap-managed install.
# Do NOT enable both simultaneously for the same cluster.
# =============================================================================

INSTALL_YAML="manifests/install.yaml"
# Keep in lockstep with the bootstrap Crossplane version (CROSSPLANE_VERSION in
# hack/crossplane/generate-manifests.sh). Where the production ApplicationSet
# enables this package, Argo CD's selfHeal makes THIS rendering the Deployment
# that runs, so a stale pin here silently downgrades the core the bootstrap
# installed (it sat at v2.4.2 under a v2.5.0 bootstrap until 2026-12-17).
# TestCrossplanePackageRunsTheBootstrapVersion holds the two together.
CHART_VERSION="2.5.0"

echo "# CROSSPLANE INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/infrastructure/crossplane/generate-manifests.sh'" >>${INSTALL_YAML}
echo "# REDUNDANT with the bootstrap Crossplane install; kept only for GitOps parity (see header of generate-manifests.sh)." >>${INSTALL_YAML}

helm repo add crossplane https://charts.crossplane.io/stable --force-update
helm repo update crossplane
helm template --namespace adhar-system crossplane crossplane/crossplane -f values.yaml --version ${CHART_VERSION} --include-crds >>${INSTALL_YAML}

# enableServiceLinks: false on both Deployments, as hack/crossplane/generate-manifests.sh
# does for the bootstrap rendering: every component shares adhar-system, and a
# Service named "webhook" (cosign's policy-controller) becomes WEBHOOK_PORT=tcp://...,
# which crossplane parses as its own --webhook-port flag and fails to start.
python3 - "${INSTALL_YAML}" <<'PYEOF'
import sys
path = sys.argv[1]
src = open(path).read()
for sa in ("crossplane", "rbac-manager"):
    anchor = f"      serviceAccountName: {sa}\n"
    if anchor not in src:
        raise SystemExit(f"{path}: no pod spec with serviceAccountName: {sa}; the chart's "
                         "deployment template changed and enableServiceLinks would be lost")
    if "enableServiceLinks" in src.split(anchor)[0][-400:]:
        continue
    src = src.replace(anchor, "      enableServiceLinks: false\n" + anchor, 1)
open(path, "w").write(src)
PYEOF

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 3 "${INSTALL_YAML}"
