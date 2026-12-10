#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="6.2.0"

echo "# MIMIR INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/observability/mimir/generate-manifests.sh'" >>${INSTALL_YAML}


helm repo add grafana https://grafana.github.io/helm-charts --force-update
helm repo update
helm template --kube-version 1.32.0 --namespace adhar-system mimir grafana/mimir-distributed -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}

# Post-render: one Mimir tenant per organisation (design 0030 D3). The chart's
# gateway nginx config is a template string with no hook for either change, so
# both are applied to the rendered ConfigMap here, where a regeneration cannot
# drop them, and the script stops if the chart's text moved under them.
#   1. `location = /api/v1/push` goes to mimir-tenant-router (tenant-router.yaml),
#      which splits a push by the adhar_organisation label and sets
#      X-Scope-OrgID per organisation. Every writer keeps its URL.
#   2. A request with no X-Scope-OrgID is the platform organisation's (`adhar`),
#      not `anonymous`: `anonymous` is the LEGACY tenant holding every
#      organisation's history from before the split, and a header-less reader
#      must not get it by default.
python3 - "${INSTALL_YAML}" <<'PYEOF'
import hashlib, re, sys, yaml
path = sys.argv[1]
text = open(path).read()

def gateway_nginx(t):
    for d in yaml.safe_load_all(t):
        if d and d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "mimir-gateway-nginx":
            return d["data"]["nginx.conf"]
    sys.exit("post-render: no ConfigMap mimir-gateway-nginx in the render")

def gateway_checksum(t):
    for d in yaml.safe_load_all(t):
        if d and d.get("kind") == "Deployment" and d["metadata"]["name"] == "mimir-gateway":
            return d["spec"]["template"]["metadata"]["annotations"]["checksum/config"]
    sys.exit("post-render: no Deployment mimir-gateway with checksum/config in the render")

old_checksum = gateway_checksum(text)

push = re.compile(
    r"(location = /api/v1/push \{\n\s*)set \$distributor mimir-distributor-headless\.adhar-system\.svc\.cluster\.local\.;\n(\s*)proxy_pass\s+http://\$distributor:8080\$request_uri;")
text, n = push.subn(
    r"\1set $router mimir-tenant-router.adhar-system.svc.cluster.local.;\n\2proxy_pass      http://$router:8080/push;", text)
if n != 1:
    sys.exit(f"post-render: expected one gateway `location = /api/v1/push` to the distributor, found {n}")

default = re.compile(r'(map \$http_x_scope_orgid \$ensured_x_scope_orgid \{\n\s*default \$http_x_scope_orgid;\n\s*"" )"anonymous";')
text, n = default.subn(r'\1"adhar";', text)
if n != 1:
    sys.exit(f"post-render: expected one header-less default tenant `anonymous` in the gateway, found {n}")

# The chart hashes its nginx template BEFORE this edit, so the gateway pod would
# keep serving the old config until something else restarted it. Stamp the hash
# of the config as rendered here.
new_checksum = hashlib.sha256(gateway_nginx(text).encode()).hexdigest()
if text.count(old_checksum) != 1:
    sys.exit(f"post-render: the gateway checksum {old_checksum} is not unique in the render")
text = text.replace(old_checksum, new_checksum)

open(path, "w").write(text)
print("post-render: gateway push -> mimir-tenant-router; header-less tenant anonymous -> adhar; "
      f"gateway checksum {new_checksum[:12]}")
PYEOF

# The observability-tenants reconciler and rules loader (design 0030 §4):
# manifests/observability-tenants.yaml embeds tenants/reconcile.py.
bash tenants/render.sh

# Every probe names its timeout: the kubelet default is ONE second, which
# kills healthy pods on a loaded node, and the chart sets none on some of
# them (TestNoProbeShipsAOneSecondTimeout). Keep last; idempotent.
python3 ../../../../../hack/probe-timeouts.py --seconds 5 "${INSTALL_YAML}"
