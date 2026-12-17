#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="4.5.0"

# The chart MINTS three secrets when it renders (the proxy auth token, the
# cookie secret and the CryptKeeper keys that encrypt every user's auth state):
# `helm template` has no cluster to `lookup` the previous ones in, so every
# regeneration used to replace them — logging everyone out and making the
# stored auth state undecryptable on a running hub. Carry the ones already in
# install.yaml into the new render; only a first render mints new ones.
PRESERVED_SECRETS="$(mktemp)"
trap 'rm -f "${PRESERVED_SECRETS}"' EXIT
if [ -f "${INSTALL_YAML}" ]; then
  python3 - "${INSTALL_YAML}" >"${PRESERVED_SECRETS}" <<'PY'
import base64, json, re, sys
text = open(sys.argv[1], encoding="utf-8").read()
def get(key):
    m = re.search(r'^  ' + re.escape(key) + r': "([A-Za-z0-9+/=]+)"$', text, re.M)
    return base64.b64decode(m.group(1)).decode() if m else ""
token = get("hub.config.ConfigurableHTTPProxy.auth_token")
cookie = get("hub.config.JupyterHub.cookie_secret")
keys = get("hub.config.CryptKeeper.keys")
config = {}
if token:
    config["ConfigurableHTTPProxy"] = {"auth_token": token}
if cookie:
    config["JupyterHub"] = {"cookie_secret": cookie}
if keys:
    config["CryptKeeper"] = {"keys": keys.split(";")}
print(json.dumps({"hub": {"config": config}}))
PY
else
  echo '{}' >"${PRESERVED_SECRETS}"
fi

echo "# JUPYTERHUB INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/data/jupyterhub/generate-manifests.sh'" >>${INSTALL_YAML}

helm repo add jupyterhub https://jupyterhub.github.io/helm-chart/ --force-update
helm repo update jupyterhub
helm template --include-crds --namespace adhar-system jupyterhub jupyterhub/jupyterhub -f values.yaml -f "${PRESERVED_SECRETS}" --version ${CHART_VERSION} >>${INSTALL_YAML}

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on the hub and
# proxy (TestNoProbeShipsAOneSecondTimeout). They were hand-edited to 5s once,
# which the next regeneration reverted. Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"