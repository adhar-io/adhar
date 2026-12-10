#!/usr/bin/env python3
"""Edits the kargo chart cannot express, re-applied after every `helm template`
by generate-manifests.sh. Text-level and idempotent.

Kargo's own namespaces (kargo-shared-resources, kargo-system-resources) carry
no `adhar.io/plane`, so namespace-governance reported each as a placement
violation (2026-10-24). They hold Kargo's controller state: the control plane.

kargo-cluster-secrets was a third until chart 1.12.0, which removed it (and the
controller that copied its Secrets into kargo-system-resources). A chart that
renders any OTHER Namespace fails here, so a new one cannot ship unlabelled.

The chart's self-signed Issuer goes to wave -1, ahead of the two Certificates
that name it. On a fresh cluster this package can sync before cert-manager's
webhook answers; with the Issuer and Certificates in one wave the failed Issuer
apply left the sync waiting on a Certificate that could never be issued, and the
retry never ran (TestEveryIssuerSyncsBeforeTheCertificatesThatNameIt).
"""
import re
import sys

NAMES = ("kargo-shared-resources", "kargo-system-resources")
ISSUER_WAVE = '  annotations:\n    argocd.argoproj.io/sync-wave: "-1"\n'


def wave_issuers(path, s):
    starts = [m.end() for m in re.finditer(r'\nkind: Issuer\nmetadata:\n', s)]
    if not starts:
        sys.exit(f"post-render: no Issuer in {path}; the chart changed")
    for start in reversed(starts):
        block = s[start: s.find("\n---", start)]
        if 'argocd.argoproj.io/sync-wave: "-1"' in block:
            continue
        if "\n  annotations:" in "\n" + block:
            sys.exit(f"post-render: an Issuer in {path} already carries annotations; add the wave by hand")
        s = s[:start] + ISSUER_WAVE + s[start:]
    return s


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
    s = wave_issuers(path, s)
    open(path, "w").write(s)


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else "manifests/install.yaml")
