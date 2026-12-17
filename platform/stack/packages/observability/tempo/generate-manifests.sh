#!/bin/bash
set -e

INSTALL_YAML="manifests/install.yaml"
CHART_VERSION="1.24.4"

echo "# TEMPO INSTALL RESOURCES" >${INSTALL_YAML}
echo "# This file is auto-generated with 'platform/stack/packages/observability/tempo/generate-manifests.sh'" >>${INSTALL_YAML}


helm repo add grafana https://grafana.github.io/helm-charts --force-update
helm repo update
helm template --namespace adhar-system tempo grafana/tempo -f values.yaml --version ${CHART_VERSION} >>${INSTALL_YAML}

# The chart's default receivers list `opencensus:` with an empty body. Helm 3.13
# dropped that null key while coalescing values; newer Helm keeps it, and Tempo
# 2.10.5+ refuses to start on a receiver it no longer has ("'receivers' unknown
# type: opencensus"). Nothing on the platform sends OpenCensus, and a null value
# in values.yaml cannot remove a key whose default is already null, so it is
# removed here.
python3 - "${INSTALL_YAML}" <<'PYEOF'
import re, sys
path = sys.argv[1]
text = open(path).read()
text, n = re.subn(r"\n( +)opencensus: null\n", "\n", text)
if n > 1:
    sys.exit(f"post-render: expected at most one `opencensus: null` receiver, found {n}")
open(path, "w").write(text)
print(f"post-render: removed {n} opencensus receiver(s)")
PYEOF
