#!/bin/bash
#
# Renders the Gitea chart into the manifests the adhar-platform controller
# embeds. The values files are the ONLY source of truth: never edit the
# rendered output by hand — the next regeneration reverts it, silently. This
# script therefore refuses to replace the committed manifests unless the
# rendering still carries what the bootstrap depends on (see `require` below).
set -euo pipefail

HACK_DIR="$(cd "$(dirname "$0")" && pwd)" # Ensure HACK_DIR is an absolute path
# Anchored to the script location so output lands in the same place regardless
# of the directory the script is invoked from.
OUT_DIR="$HACK_DIR/../../platform/controllers/adharplatform/resources/gitea"
INSTALL_YAML="$OUT_DIR/install.yaml"
INSTALL_HA_YAML="$OUT_DIR/install-ha.yaml"
GITEA_VERSION=${1:-"12.7.0"} # gitea chart 12.7.0 runs Gitea app v29.0.0 (image.tag in both values files; the chart's own appVersion is 1.27.0)

echo "Using Gitea as the Git provider."
helm repo add gitea-charts https://dl.gitea.com/charts/
helm repo update gitea-charts

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

helm template gitea gitea-charts/gitea --namespace adhar-system --version "$GITEA_VERSION" -f "$HACK_DIR/values.yaml" > "$TMP_DIR/install.yaml"
helm template gitea gitea-charts/gitea --namespace adhar-system --version "$GITEA_VERSION" -f "$HACK_DIR/values-ha.yaml" > "$TMP_DIR/install-ha.yaml"

# require <file> <fixed string> <why>: the rendering must contain the string.
require() {
    if ! grep -qF -- "$2" "$1"; then
        echo "ERROR: $(basename "$1") is missing '$2' — $3" >&2
        exit 1
    fi
}
# require_line <file> <line> <why>: some line, leading indentation aside, must be
# EXACTLY <line>. A substring match is not enough for the host keys:
# 'DOMAIN={{ .Host }}' is a substring of 'SSH_DOMAIN={{ .Host }}', so a literal
# DOMAIN would pass a grep -F while every clone URL named the wrong host.
require_line() {
    if ! awk -v want="$2" '{ sub(/^[ \t]+/, "") } $0 == want { found = 1 } END { exit !found }' "$1"; then
        echo "ERROR: $(basename "$1") has no line '$2' — $3" >&2
        exit 1
    fi
}
# forbid <file> <fixed string> <why>: the rendering must NOT contain the string.
forbid() {
    if grep -qF -- "$2" "$1"; then
        echo "ERROR: $(basename "$1") contains '$2' — $3" >&2
        exit 1
    fi
}

for f in "$TMP_DIR/install.yaml" "$TMP_DIR/install-ha.yaml"; do
    # The controller renders these manifests per cluster (gitea.go →
    # renderEmbedded). A literal host here ships a cloud Gitea that names
    # adhar.localtest.me in every clone URL, OAuth callback and webhook.
    require_line "$f" 'DOMAIN={{ .Host }}' "the host must stay a template token (values: gitea.config.server.DOMAIN)"
    require_line "$f" 'SSH_DOMAIN={{ .Host }}' "the host must stay a template token (values: gitea.config.server.SSH_DOMAIN)"
    require_line "$f" 'ROOT_URL=https://gitea.{{ .Host }}{{ .PortSuffix }}/' "the public URL must stay templated (values: gitea.config.server.ROOT_URL)"
    forbid "$f" 'localtest.me' "a literal local host leaked into a manifest every provider installs"
    # `adhar up` pushes the whole GitOps stack in one receive; at the chart's
    # 200m default that is CFS-throttled from seconds to a minute.
    require "$f" 'cpu: "2"' "Gitea needs its 2-CPU limit (values: resources.limits.cpu)"
    # Velero file backup is opt-in per volume; Gitea's repositories are the one
    # piece of platform state nothing else records.
    require "$f" 'backup.velero.io/backup-volumes: data' "the data volume must opt in to backup (values: gitea.podAnnotations)"
    # CI starts from org webhooks to the in-cluster Tekton EventListeners. From
    # Gitea 29 the [egress] rule engine decides it (#41079): lax mode plus an
    # allow rule for every ClusterIP and every Service name. The legacy keys
    # must render EMPTY: an upgraded app.ini still carries them, and a non-empty
    # one beside [egress] stops Gitea from starting.
    require "$f" 'egress: MODE=lax' "webhooks need lax egress (values: gitea.config.egress.MODE)"
    require_line "$f" 'CIDRS=private' "webhooks must reach every ClusterIP (values: gitea.config.egress.allow.cluster.CIDRS)"
    require_line "$f" 'DOMAINS=**.svc.cluster.local' "webhooks must reach Service names at any depth (values: gitea.config.egress.allow.cluster.DOMAINS)"
    require_line "$f" 'ALLOWED_HOST_LIST=' "blank the legacy host list so an upgraded app.ini cannot keep Gitea 29 from starting"
    require_line "$f" 'EGRESS_MODE=' "blank the legacy egress mode so an upgraded app.ini cannot keep Gitea 29 from starting"
    forbid "$f" 'ALLOWED_HOST_LIST=private' "Gitea 29 refuses to start with a legacy list beside [egress]"
    forbid "$f" 'ALLOWED_HOST_LIST=external' "the external preset is gone"
done

# One Gitea in both renderings. The app is pinned through image.tag, which is
# set in TWO values files: resetting or bumping it in one of them renders a
# local platform and an HA platform that run different releases, and each
# manifest is valid on its own.
GITEA_IMAGES="$(grep -ohE 'image: "docker\.gitea\.com/gitea:[^"]+"' "$TMP_DIR/install.yaml" "$TMP_DIR/install-ha.yaml" | sort -u || true)"
if [ "$(printf '%s\n' "$GITEA_IMAGES" | grep -c . || true)" -ne 1 ]; then
    echo "ERROR: the renderings do not agree on ONE Gitea image — image.tag differs between values.yaml and values-ha.yaml:" >&2
    printf '%s\n' "$GITEA_IMAGES" >&2
    exit 1
fi

mv "$TMP_DIR/install.yaml" "$INSTALL_YAML"
mv "$TMP_DIR/install-ha.yaml" "$INSTALL_HA_YAML"

echo "Manifest updated for Gitea to chart version $GITEA_VERSION."
