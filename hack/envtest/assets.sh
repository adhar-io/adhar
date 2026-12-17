#!/usr/bin/env bash
# Prints the KUBEBUILDER_ASSETS directory for envtest.
#
#   hack/envtest/assets.sh <setup-envtest> <bin-dir> <wanted minor, e.g. 1.38>
#
# The wanted minor is the one k8s.io/api targets (Makefile ENVTEST_K8S_VERSION).
# envtest assets (kube-apiserver + etcd) are published days to weeks AFTER a
# Kubernetes release, so the day the client libraries move to a new minor
# `setup-envtest use <minor>` has nothing to fetch and `make test` would fail
# for a reason that has nothing to do with the code. This uses the wanted minor
# when setup-envtest can provide it, otherwise the newest of the three minors
# below it that it can, and says on stderr which one it used — so the suite
# stays green now and moves to the new minor by itself once it is published.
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

for m in $(seq "$minor" -1 $((minor > 3 ? minor - 3 : 0))); do
  v="$major.$m"
  if path=$("$envtest" use "$v" --bin-dir "$bindir" -p path 2>/dev/null) && [ -n "$path" ]; then
    if [ "$v" = "$want" ]; then
      echo "envtest: Kubernetes $v assets" >&2
    else
      echo "envtest: no Kubernetes $want assets published yet; using $v (the newest available)" >&2
    fi
    echo "$path"
    exit 0
  fi
done
echo "envtest: setup-envtest has no assets for Kubernetes $want or the three minors below it" >&2
exit 1
