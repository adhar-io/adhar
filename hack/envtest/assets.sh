#!/usr/bin/env bash
# Prints the KUBEBUILDER_ASSETS directory for envtest.
#
#   hack/envtest/assets.sh <setup-envtest> <bin-dir> <wanted minor, e.g. 1.38>
#
# The wanted minor is the one k8s.io/api targets (Makefile ENVTEST_K8S_VERSION),
# and the suite runs on exactly that minor: the platform runs one Kubernetes
# minor everywhere. Until 2026-12-31 this fell back to the newest of the three
# minors below it while the wanted one was unpublished, so `make test` ran on
# v1.37 assets for two weeks after the platform moved to v1.38. A missing
# minor now fails with the reason instead.
set -euo pipefail

envtest=${1:?setup-envtest binary}
bindir=${2:?bin dir}
want=${3:?wanted Kubernetes minor, e.g. 1.38}

major=${want%%.*}
minor=${want#*.}
minor=${minor%%.*}
case "$major$minor" in
  *[!0-9]* | "") echo "envtest: '$want' is not a Kubernetes MAJOR.MINOR" >&2; exit 2 ;;
esac

if path=$("$envtest" use "$want" --bin-dir "$bindir" -p path 2>/dev/null) && [ -n "$path" ]; then
  echo "envtest: Kubernetes $want assets" >&2
  echo "$path"
  exit 0
fi
echo "envtest: setup-envtest has no assets for Kubernetes $want (k8s.io/api's minor); they are published some days after a Kubernetes release" >&2
exit 1
