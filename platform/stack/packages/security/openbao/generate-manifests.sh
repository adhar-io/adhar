#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
# Chart 0.29.6 ships OpenBao v2.6.3 (appVersion); values.yaml pins the server
# and agent image to the newest 2.6 patch (server.image.tag). The chart requires
# kubeVersion >= 1.30, which helm template cannot infer offline, hence
# --kube-version below.
#
# STAY ON THE 2.6 LINE until the storage is migrated: OpenBao 2.7.0 REMOVED the
# `file` storage backend this server runs on (values.yaml `storage "file"`), so
# a 2.7 server refuses to start on an existing data directory. Moving to 2.7
# (chart 0.30.x) is an offline `bao operator migrate` from file to raft or
# pebbledb first -- and `file` as a migrate SOURCE is itself removed in 2.8.
CHART_VERSION="0.29.6"

echo "# OPENBAO INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/security/openbao/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add openbao https://openbao.github.io/openbao-helm --force-update
helm repo update openbao
helm template --include-crds --kube-version 1.32.0 --namespace adhar-system openbao openbao/openbao -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}
