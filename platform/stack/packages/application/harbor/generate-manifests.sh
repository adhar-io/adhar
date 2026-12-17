#!/bin/bash
# Renders manifests/install.yaml from the upstream Harbor chart and re-applies,
# as guarded post-processing, everything this platform needs that the chart does
# not carry. The script is safe to re-run: the same inputs give the same bytes.
# Never hand-edit install.yaml — a hand-edit is lost by the next run, silently.
set -euo pipefail
cd "$(dirname "$0")"

INSTALL_YAML="manifests/install.yaml"
CHART_REPO="https://helm.goharbor.io"
CHART_VERSION="1.20.0"
# The Harbor release every image is pinned to — chart 1.20.0's own appVersion.
# The ten image tags are still set explicitly below, so a chart that lags its
# release can be rendered at that release by changing this one line; keep it
# in step with CHART_VERSION otherwise.
#
# v2.16.0 (2026-11-10) is the first release whose images are real multi-arch
# indexes (linux/amd64 + linux/arm64, upstream PR #22311). Until then Harbor
# shipped amd64 only, and on an arm64 node — every local Kind cluster on Apple
# Silicon — it ran only because containerd pulls a SINGLE manifest without
# checking its platform and the node emulates amd64. v2.15.5 was skipped for
# that reason: every image was an index of linux/amd64 plus a build
# attestation, which IS checked, has no linux/arm64 entry, and leaves every
# Harbor pod in ErrImagePull on `no match for platform in manifest`. Step 4
# below refuses to render such a release, so check the manifest type of every
# tag, not just that it exists, before a bump.
#
# harbor-db stays on PostgreSQL 18 (it carries PG 15 only for pg_upgrade), so
# v2.15.4 -> v2.16.0 changes no on-disk major. Going back is NOT a re-render:
# core applies the new release's schema migrations on first start, and an
# older core then refuses to start on a schema version it has no file for
# (v2.15.3 added 0181, three columns widened to bigint). Roll back by restoring
# harbor-database, or stay.
HARBOR_VERSION="v2.16.0"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# --- 1. A STABLE harbor-token-ca -------------------------------------------------
# The chart mints a new token-signing key pair on every render (genCA in
# templates/core/core-secret.yaml). Shipping a new one invalidates every token
# Harbor has issued and makes core and the registry disagree until both roll, so
# the pair already in the committed install.yaml is carried forward through the
# chart's own core.tokenKey / core.tokenCert values — which also keeps the
# checksum/secret annotations stable, so a re-render does not roll core.
python3 - "${INSTALL_YAML}" "${WORK}" <<'PY'
import base64, re, sys
path, work = sys.argv[1], sys.argv[2]
try:
    text = open(path).read()
except FileNotFoundError:
    sys.exit("%s is missing: the token CA is carried forward from it. Restore it from git." % path)
found = {}
for doc in text.split('\n---\n'):
    if not (re.search(r'^kind:\s*Secret\s*$', doc, re.M) and re.search(r'^  name:\s*harbor-core\s*$', doc, re.M)):
        continue
    for key in ('tls.key', 'tls.crt'):
        m = re.search(r'^  %s:\s*"([A-Za-z0-9+/=]+)"\s*$' % re.escape(key), doc, re.M)
        if m:
            found[key] = base64.b64decode(m.group(1))
if set(found) != {'tls.key', 'tls.crt'} or b'PRIVATE KEY' not in found['tls.key'] or b'CERTIFICATE' not in found['tls.crt']:
    sys.exit("no harbor-token-ca (Secret/harbor-core tls.key + tls.crt) in %s: refusing to render, because the chart "
             "would mint a new one and invalidate every issued token. Restore the file from git." % path)
open(work + '/token.key', 'wb').write(found['tls.key'])
open(work + '/token.crt', 'wb').write(found['tls.crt'])
PY
chmod 600 "${WORK}/token.key"

# --- 2. Render -------------------------------------------------------------------
IMAGE_TAG_PATHS=(
  nginx.image.tag portal.image.tag core.image.tag jobservice.image.tag
  registry.registry.image.tag registry.controller.image.tag trivy.image.tag
  database.internal.image.tag redis.internal.image.tag exporter.image.tag
)
TAG_ARGS=()
for p in "${IMAGE_TAG_PATHS[@]}"; do TAG_ARGS+=(--set-string "${p}=${HARBOR_VERSION}"); done

{
  echo "# HARBOR INSTALL RESOURCES"
  echo "# This file is auto-generated with 'platform/stack/packages/application/harbor/generate-manifests.sh'"
  helm template --namespace adhar-system harbor harbor --repo "${CHART_REPO}" --version "${CHART_VERSION}" \
    -f values.yaml "${TAG_ARGS[@]}" \
    --set-file "core.tokenKey=${WORK}/token.key" --set-file "core.tokenCert=${WORK}/token.crt"
} >"${WORK}/install.yaml"

# --- 3. Post-processing: what the chart exposes no value for ----------------------
# Every step asserts that it changed what it meant to; a chart that moves a field
# fails the render here instead of shipping without the fix.
#
# (a) Pin the harbor-core Service ClusterIP to a stable, known address.
#     With internalTLS on, the kind node's containerd pulls kpack-built images
#     whose tag host is harbor-core.adhar-system.svc.cluster.local — a name the
#     node's resolver cannot resolve. The durable node config (kind provider)
#     instead dials this fixed ClusterIP over HTTPS (the core cert carries it as
#     an IP SAN), so it must be known ahead of time.
#
# (b) No probe keeps the chart's `timeoutSeconds: 1` (raised to 5 s). The chart
#     hard-codes it for every component but the database. Harbor's health checks
#     measure over a second on a loaded node, and kubelet then kills healthy
#     pods (TestNoProbeShipsAOneSecondTimeout).
#
# (c) harbor-core liveness + readiness: timeout 10 s, failureThreshold 6 — 60 s
#     of tolerance, not the chart's 20. Core is the registry's front door: every
#     buildpack build and image scan goes through it, and two missed probes
#     empty the Service endpoints AND restart it. On 2026-10-13 a worker's
#     kubelet stopped posting status and core flapped for half an hour; builds
#     died at ANALYZING with `connection refused` and scans with `unable to find
#     the specified image`, neither naming Harbor. The startupProbe keeps its
#     360 failures (TestPipelineCriticalRegistriesTolerateAHiccup).
#
# (d) harbor-database liveness: failureThreshold 6. values.yaml sets its timeout
#     (10 s) and CPU request — the chart exposes those — but not the threshold;
#     at 3 a loaded node restarts a healthy Postgres and Harbor answers every
#     registry login 401 while it is down (TestHarborDatabaseSurvivesALoadedNode).
#
# (e) Every Harbor image carries HARBOR_VERSION — a chart that grows an image
#     the tag list above does not name would otherwise ship a mixed release.
#     The chart stamps its own appVersion as `app.kubernetes.io/version`; that
#     label is rewritten to the release actually running (it is in no selector),
#     which is also exactly what the chart for HARBOR_VERSION renders.
HARBOR_CORE_CLUSTERIP="10.96.222.222"
python3 - "${WORK}/install.yaml" "${HARBOR_CORE_CLUSTERIP}" "${HARBOR_VERSION}" <<'PY'
import re, sys
path, cip, version = sys.argv[1], sys.argv[2], sys.argv[3]

def is_obj(doc, kind, name):
    return (re.search(r'^kind:\s*%s\s*$' % kind, doc, re.M) is not None
            and re.search(r'^  name:\s*"?%s"?\s*$' % re.escape(name), doc, re.M) is not None)

def set_probe_field(doc, what, probe, field, value):
    """Set `field` inside the single `probe:` block of this document."""
    lines, out, indent, hits = doc.split('\n'), [], None, 0
    for line in lines:
        stripped = line.lstrip()
        cur = len(line) - len(stripped)
        if indent is not None and stripped and cur <= indent:
            indent = None
        if indent is None and stripped == probe + ':':
            indent = cur
        elif indent is not None and stripped.startswith(field + ':'):
            line = ' ' * cur + '%s: %s' % (field, value)
            hits += 1
        out.append(line)
    if hits != 1:
        sys.exit("post-processing: expected exactly one %s.%s in %s, found %d — the chart moved it" % (probe, field, what, hits))
    return '\n'.join(out)

docs = open(path).read().split('\n---\n')
done = {'clusterIP': 0, 'core': 0, 'database': 0}
for i, d in enumerate(docs):
    if is_obj(d, 'Service', 'harbor-core'):
        d, n = re.subn(r'(^spec:\s*\n)', r'\1  clusterIP: %s\n' % cip, d, count=1, flags=re.M)
        done['clusterIP'] += n
    if is_obj(d, 'Deployment', 'harbor-core'):
        for probe in ('livenessProbe', 'readinessProbe'):
            d = set_probe_field(d, 'Deployment/harbor-core', probe, 'timeoutSeconds', 10)
            d = set_probe_field(d, 'Deployment/harbor-core', probe, 'failureThreshold', 6)
        done['core'] += 1
    if is_obj(d, 'StatefulSet', 'harbor-database'):
        d = set_probe_field(d, 'StatefulSet/harbor-database', 'livenessProbe', 'failureThreshold', 6)
        done['database'] += 1
    docs[i] = d
for step, n in done.items():
    if n != 1:
        sys.exit("post-processing: step %r applied %d times, expected 1 — the chart renamed its target" % (step, n))

text = '\n---\n'.join(docs)
text, raised = re.subn(r'^(\s+timeoutSeconds:) 1\s*$', r'\1 5', text, flags=re.M)
if raised == 0:
    # Not an error by itself (upstream may fix its default), but say so.
    print("note: the chart rendered no 1 s probe timeout; step (b) is now a no-op")

images = re.findall(r'^\s+image:\s*"?([^"\s]+)"?\s*$', text, re.M)
stray = sorted({i for i in images if not i.endswith(':' + version)})
if not images or stray:
    sys.exit("post-processing: every Harbor image must be %s, got %s — add the chart's new image tag path to "
             "IMAGE_TAG_PATHS" % (version, stray or 'no images at all'))

text = re.sub(r'^(\s+app\.kubernetes\.io/version:) "[^"]*"\s*$', r'\1 "%s"' % version.lstrip('v'), text, flags=re.M)
for d in text.split('\n---\n'):
    for block in re.findall(r'^( *)(?:matchLabels|selector):\n((?:\1 +.*\n)+)', d, re.M):
        if 'app.kubernetes.io/version' in block[1]:
            sys.exit("post-processing: app.kubernetes.io/version is now part of a selector; selectors are immutable, "
                     "so a version bump would fail every sync — do not ship this render")

open(path, 'w').write(text)
print("pinned harbor-core clusterIP -> %s; raised %d one-second probe timeouts; core + database probe budgets set; "
      "%d images at %s" % (cip, raised, len(images), version))
PY

# --- 4. Every image must be pullable by an arm64 node -------------------------------
# See HARBOR_VERSION above. A tag that resolves to a single manifest is pulled
# on any node (containerd checks the platform only for the children of an
# index); a tag that resolves to an index must carry linux/arm64 itself. This
# asks the registry, because nothing in the rendered YAML shows the difference.
python3 - "${WORK}/install.yaml" <<'PY'
import json, re, subprocess, sys
ACCEPT = ("Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, "
          "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")

def curl(*args):
    # curl, not urllib: a python.org build on macOS ships without a CA bundle.
    return subprocess.run(("curl", "-fsS", "--max-time", "30") + args, check=True, capture_output=True, text=True).stdout

images = sorted(set(re.findall(r'^\s+image:\s*"?([^"\s]+)"?\s*$', open(sys.argv[1]).read(), re.M)))
single, multi = 0, 0
for image in images:
    m = re.fullmatch(r'docker\.io/([a-z0-9._/-]+):([A-Za-z0-9._-]+)', image)
    if not m:
        sys.exit("platform check: %s is not a docker.io/<repo>:<tag> reference; teach step 4 its registry" % image)
    repo, tag = m.groups()
    url = "https://registry-1.docker.io/v2/%s/manifests/%s" % (repo, tag)
    try:
        auth = "Authorization: Bearer " + json.loads(curl(
            "https://auth.docker.io/token?service=registry.docker.io&scope=repository:%s:pull" % repo))["token"]
        kind = curl("-I", "-o", "/dev/null", "-w", "%{content_type}", "-H", auth, "-H", ACCEPT, url)
        if "image.manifest" in kind or "distribution.manifest.v2" in kind:
            single += 1
            continue
        if "index" not in kind and "manifest.list" not in kind:
            raise ValueError("unexpected manifest type %r" % kind)
        entries = json.loads(curl("-H", auth, "-H", ACCEPT, url))["manifests"]
    except (subprocess.CalledProcessError, OSError, KeyError, ValueError) as e:
        sys.exit("platform check: could not ask the registry about %s (%s). Not rendering: an image an arm64 node "
                 "cannot pull is invisible in the YAML. Retry when Docker Hub answers."
                 % (image, (getattr(e, "stderr", "") or str(e)).strip()))
    platforms = sorted({"%s/%s" % (d.get("platform", {}).get("os"), d.get("platform", {}).get("architecture"))
                        for d in entries} - {"unknown/unknown"})
    if "linux/arm64" not in platforms:
        sys.exit("platform check: %s is an image index with %s and no linux/arm64. An arm64 node (every local Kind "
                 "cluster on Apple Silicon) cannot pull it: containerd reports `no match for platform in manifest`, "
                 "where it pulls a single amd64 manifest and runs it under emulation. Stay on the release whose "
                 "tags are single manifests, or pin the linux/amd64 manifests by digest." % (image, platforms or "no platform"))
    multi += 1
print("platform check: %d single-manifest images, %d multi-arch indexes with linux/arm64" % (single, multi))
PY

mv "${WORK}/install.yaml" "${INSTALL_YAML}"
