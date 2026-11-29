#!/usr/bin/env python3
"""Edits the kargo chart cannot express, re-applied after every `helm template`
by generate-manifests.sh. Text-level and idempotent.

Kargo's own namespaces (kargo-shared-resources, kargo-system-resources) carry
no `adhar.io/plane`, so namespace-governance reported each as a placement
violation (2026-10-24). They hold Kargo's controller state: the control plane.

kargo-cluster-secrets was a third until chart 1.12.0, which removed it (and the
controller that copied its Secrets into kargo-system-resources). A chart that
renders any OTHER Namespace fails here, so a new one cannot ship unlabelled.
"""
import re
import sys

NAMES = ("kargo-shared-resources", "kargo-system-resources")


def main(path):
    s = open(path).read()
    rendered = set(re.findall(r'kind: Namespace\nmetadata:\n  name: "?([^"\n]+)"?\n', s))
    if rendered != set(NAMES):
        sys.exit(f"post-render: {path} renders Namespaces {sorted(rendered)}, expected {sorted(NAMES)}; the chart changed")
    for name in NAMES:
        m = re.search(r'kind: Namespace\nmetadata:\n  name: "?%s"?\n  labels:\n' % re.escape(name), s)
        if not m:
            sys.exit(f"post-render: Namespace {name} not found in {path}; the chart changed")
        block_end = s.find("\n---", m.end())
        if "adhar.io/plane:" in s[m.end():block_end]:
            continue
        s = s[: m.end()] + "    adhar.io/plane: control\n" + s[m.end():]
    open(path, "w").write(s)


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else "manifests/install.yaml")
