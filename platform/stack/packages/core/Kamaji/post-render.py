#!/usr/bin/env python3
"""Edits the kamaji chart cannot express, re-applied after every `helm template`
by generate-manifests.sh. Text-level and idempotent.

The chart's self-signed Issuer goes to wave -1, ahead of kamaji-serving-cert
which names it. On a fresh cluster this package can sync before cert-manager's
webhook answers; with the Issuer and the Certificate in one wave the failed
Issuer apply left the sync waiting on a Certificate that could never be issued,
and the retry never ran (TestEveryIssuerSyncsBeforeTheCertificatesThatNameIt).
"""
import re
import sys

ISSUER_WAVE = '  annotations:\n    argocd.argoproj.io/sync-wave: "-1"\n'


def main(path):
    s = open(path).read()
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
    open(path, "w").write(s)


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else "manifests/install.yaml")
