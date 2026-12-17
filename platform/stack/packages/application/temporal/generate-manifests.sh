#!/bin/bash
set -euo pipefail

# Temporal — the platform's durable workflow engine
# (docs/design/0029-temporal-durable-workflows.md §5.1).
#
# Renders the pinned temporalio/temporal chart with values.yaml (the ONLY place a
# chart knob changes) and post-renders what the chart cannot express. Output:
#
#   manifests/base/install.yaml          GENERATED ONLY: the server (frontend,
#                                        internal-frontend, history, matching,
#                                        worker), the web UI, their Services and
#                                        ConfigMaps — release `temporal`,
#                                        namespace adhar-system.
#   manifests/base/kustomization.yaml
#   manifests/platform/schema-job.yaml   the chart's schema Job, moved out of the
#                                        install and turned into an Argo CD Sync
#                                        hook in wave -2: the chart makes it a Helm
#                                        pre-install hook, which Argo CD runs as
#                                        PreSync — BEFORE the wave -5 Database it
#                                        migrates exists.
#
# Post-render (each one a decision written down in the design, §5.1 step 2):
#   * drop the `helm test` Pod and anything admin-tools (D-13; values disable it,
#     the generator refuses a render that still carries one);
#   * an explicit timeoutSeconds on EVERY probe — readiness 5 s, liveness 10 s —
#     including the web liveness probe the chart hard-codes with no value knob
#     (a missing timeoutSeconds is the kubelet's 1 s);
#   * enableServiceLinks: false on every pod (ADR-0011: one namespace, ~hundreds
#     of Services, each a <NAME>_PORT env var — CONFLICTS.md);
#   * automountServiceAccountToken: false (no Temporal process calls the API
#     server) and a restricted container securityContext;
#   * sync waves: Deployments 0 (after the schema hook at -2, after the Database
#     at -5), the web UI 5;
#   * the schema Job without ttlSecondsAfterFinished (a Job that deletes itself
#     reads OutOfSync).
#
# Then it ASSERTS the rendered server config (§5.1 step 4, V-24): shards,
# authorisation, the bounded permissions regex, the single trusted JWKS (HTTPS,
# with Keycloak's CA added to — never replacing — every server's roots), both TLS
# blocks with serverName, SQL TLS with the CNPG CA and host verification,
# archival, and every dynamic-config key. A key the chart silently ignored fails
# the run, because here a silently ignored key is a security defect.
#
# Version rules (INV-T14, F-20): never below MIN_VERSION (CVE-2026-87858), and
# never more than one minor above the version in the previous install.yaml
# header. TestTemporalIsPinnedToAPatchedRelease holds this script, the package
# contract and the headers to one version.
#
# Requires helm, curl and python3 with PyYAML. Run from anywhere.

CHART_REPO="https://go.temporal.io/helm-charts"
CHART_VERSION="1.9.0"
# The repo index points the tarball at the GitHub release asset.
CHART_URL="https://github.com/temporalio/helm-charts/releases/download/temporal-${CHART_VERSION}/temporal-${CHART_VERSION}.tgz"
# sha256 of temporal-1.9.0.tgz as published in the repo index (2026-12-08).
CHART_SHA256="040c3128f023ec1c9c81aa18cceed00a6ca039a74c0b7112a451b041905d0f0d"
# 1.32.3 is a SECURITY release (system-role check on ES search-attribute
# operations, CVE fixes, Alpine refresh), so D-38's security exemption adopts it
# inside its 14-day wait.
APP_VERSION="1.32.3"
# CVE-2026-87858 (internal admin API reachable from namespace write) is fixed in
# 1.30.7, 1.31.3 and 1.32.0. Never below.
MIN_VERSION="1.32.0"
# D-38: the newest UI at least 14 days old (2.59.0, 2026-12-03 — the chart
# 1.9.0 default too). 2.60.x/2.61.0 are not security releases; 2.61.0
# (2026-12-16) becomes eligible on 2026-12-30.
UI_VERSION="2.59.0"
# 2.58.1 disables grpc-gateway's X-HTTP-Method-Override (CVE-2026-37236).
UI_MIN_VERSION="2.58.1"
# numHistoryShards is IMMUTABLE after the first install; measured in T0 V-6.
SHARDS="128"
RELEASE="temporal"
NAMESPACE="adhar-system"

HERE="$(cd "$(dirname "$0")" && pwd)"
BASE="${HERE}/manifests/base"
PLATFORM="${HERE}/manifests/platform"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
mkdir -p "${BASE}" "${PLATFORM}"

curl -fsSL "${CHART_URL}" -o "${WORK}/chart.tgz"
got="$(python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "${WORK}/chart.tgz")"
if [ "${got}" != "${CHART_SHA256}" ]; then
  echo "temporal-${CHART_VERSION}.tgz sha256 ${got} != pinned ${CHART_SHA256}" >&2
  exit 1
fi

helm template "${RELEASE}" "${WORK}/chart.tgz" \
  --namespace "${NAMESPACE}" \
  --values "${HERE}/values.yaml" \
  > "${WORK}/rendered.yaml"

python3 - "${WORK}/rendered.yaml" "${HERE}/values.yaml" "${BASE}" "${PLATFORM}" \
  "${CHART_VERSION}" "${CHART_SHA256}" "${APP_VERSION}" "${MIN_VERSION}" \
  "${UI_VERSION}" "${UI_MIN_VERSION}" "${SHARDS}" <<'PYEOF'
import os
import re
import sys

import yaml

(rendered, values_path, base, platform, chart_version, chart_sha, version, floor,
 ui_version, ui_floor, shards) = sys.argv[1:12]
SCRIPT = "platform/stack/packages/application/temporal/generate-manifests.sh"
NS = "adhar-system"


def semver(v):
    return tuple(int(p) for p in v.lstrip("v").split("."))


def die(msg):
    sys.exit(f"generate-manifests.sh: {msg}")


if semver(version) < semver(floor):
    die(f"refusing {version}: below the patched floor {floor} (CVE-2026-87858)")
if semver(ui_version) < semver(ui_floor):
    die(f"refusing UI {ui_version}: below {ui_floor} (CVE-2026-37236)")

# F-20: one minor at a time. The previous version is the one in the header of the
# install.yaml about to be replaced; patches may be skipped.
prev_path = os.path.join(base, "install.yaml")
if os.path.exists(prev_path):
    m = re.search(r"^# Temporal server (\d+\.\d+\.\d+)", open(prev_path).read(), re.M)
    if m:
        pmaj, pmin, _ = semver(m.group(1))
        nmaj, nmin, _ = semver(version)
        if nmaj != pmaj or nmin - pmin > 1:
            die(f"refusing {m.group(1)} -> {version}: Temporal is upgraded one minor at a time (F-20)")
        if (nmaj, nmin) < (pmaj, pmin):
            die(f"refusing {m.group(1)} -> {version}: a minor downgrade runs old binaries on a newer schema")

docs = [d for d in yaml.safe_load_all(open(rendered)) if d]
values = yaml.safe_load(open(values_path))

kept, dropped, schema_jobs = [], [], []
for d in docs:
    kind = d.get("kind")
    meta = d.setdefault("metadata", {})
    name = meta.get("name", "")
    ann = meta.get("annotations") or {}
    comp = (meta.get("labels") or {}).get("app.kubernetes.io/component", "")
    if ann.get("helm.sh/hook") == "test" or name.endswith("-test-cluster-health"):
        dropped.append(f"{kind}/{name} (helm test)")
        continue
    if "admintools" in name or comp == "admintools":
        dropped.append(f"{kind}/{name} (admin-tools, D-13)")
        continue
    if meta.get("namespace") not in (None, NS):
        die(f"{kind}/{name} renders into {meta.get('namespace')}, not {NS}")
    if kind == "Job":
        schema_jobs.append(d)
        continue
    kept.append(d)

if len(schema_jobs) != 1:
    die(f"expected exactly one schema Job, the chart rendered {[j['metadata']['name'] for j in schema_jobs]}")
if any(d["kind"] == "Deployment" and "admintools" in d["metadata"]["name"] for d in kept):
    die("an admin-tools Deployment survived the render")

WANT_DEPLOYMENTS = {f"temporal-{s}" for s in ("frontend", "internal-frontend", "history", "matching", "worker", "web")}
have = {d["metadata"]["name"] for d in kept if d["kind"] == "Deployment"}
if have != WANT_DEPLOYMENTS:
    die(f"Deployments {sorted(have)} != {sorted(WANT_DEPLOYMENTS)}")


def harden_pod(pod, where):
    pod["enableServiceLinks"] = False
    pod["automountServiceAccountToken"] = False
    for group in ("initContainers", "containers"):
        for c in pod.get(group) or []:
            sc = c.setdefault("securityContext", {})
            sc.setdefault("allowPrivilegeEscalation", False)
            sc.setdefault("capabilities", {"drop": ["ALL"]})
            for probe, timeout in (("readinessProbe", 5), ("livenessProbe", 10), ("startupProbe", 10)):
                if probe in c:
                    c[probe].setdefault("timeoutSeconds", timeout)
                    if c[probe]["timeoutSeconds"] <= 1:
                        die(f"{where} {c['name']} {probe} timeoutSeconds {c[probe]['timeoutSeconds']} (no 1 s probes)")
            res = c.get("resources") or {}
            if not (res.get("requests", {}).get("cpu") and res.get("requests", {}).get("memory")
                    and res.get("limits", {}).get("memory")):
                die(f"{where} container {c['name']} has no cpu/memory request and memory limit (values.yaml §5.3)")


images = set()
for d in kept:
    if d["kind"] != "Deployment":
        continue
    name = d["metadata"]["name"]
    ann = d["metadata"].get("annotations") or {}
    d["metadata"]["annotations"] = ann
    ann["argocd.argoproj.io/sync-wave"] = "5" if name == "temporal-web" else "0"
    pod = d["spec"]["template"]["spec"]
    harden_pod(pod, f"Deployment/{name}")
    for c in pod["containers"]:
        images.add(c["image"])
        if name == "temporal-web":
            if c["image"] != f"temporalio/ui:{ui_version}":
                die(f"web runs {c['image']}, not temporalio/ui:{ui_version}")
        elif c["image"] != f"temporalio/server:{version}":
            die(f"{name} runs {c['image']}, not temporalio/server:{version}")
        if "livenessProbe" not in c or "readinessProbe" not in c:
            die(f"Deployment/{name} container {c['name']} lacks a liveness or readiness probe")

job = schema_jobs[0]
job["metadata"]["name"] = "temporal-schema"
job["metadata"]["annotations"] = {
    "argocd.argoproj.io/hook": "Sync",
    "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation",
    "argocd.argoproj.io/sync-wave": "-2",
}
job["spec"].pop("ttlSecondsAfterFinished", None)
if job["spec"].get("activeDeadlineSeconds") is None:
    job["spec"].pop("activeDeadlineSeconds", None)
job["spec"]["template"]["metadata"].pop("name", None)
jpod = job["spec"]["template"]["spec"]
harden_pod(jpod, "Job/temporal-schema")
for c in jpod.get("initContainers", []) + jpod["containers"]:
    images.add(c["image"])
    if c["image"] != f"temporalio/admin-tools:{version}":
        die(f"schema Job runs {c['image']}, not temporalio/admin-tools:{version}")

# ── §5.1 step 4 (V-24): the RENDERED server config, not the values ──────────
TEMPLATE = re.compile(r"\{\{.*?\}\}")


def configmap(name):
    for d in kept:
        if d["kind"] == "ConfigMap" and d["metadata"]["name"] == name:
            return d
    die(f"ConfigMap {name} not rendered")


cfg = yaml.safe_load(TEMPLATE.sub("TEMPLATED", configmap("temporal-config")["data"]["config_template.yaml"]))
dyn = yaml.safe_load(configmap("temporal-dynamic-config")["data"]["dynamic_config.yaml"]) or {}

JWKS = ["https://keycloak.adhar-system.svc.cluster.local:8443/realms/adhar/protocol/openid-connect/certs"]
# T6-8 (R-12): the JWKS is fetched over HTTPS, verified against Keycloak's
# in-cluster CA ADDED to the image's roots (SSL_CERT_DIR), never replacing them.
KEYCLOAK_CA_DIR = "/etc/adhar/keycloak-ca"
REGEX = r"^(?P<namespace>temporal-system|[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.adhar)?):(?P<role>read|write|admin)$"
problems = []


def expect(path, got, want):
    if got != want:
        problems.append(f"{path}: rendered {got!r}, want {want!r}")


def dig(obj, *keys):
    for k in keys:
        if not isinstance(obj, dict) or k not in obj:
            return None
        obj = obj[k]
    return obj


expect("log.level", dig(cfg, "log", "level"), "info")
expect("persistence.numHistoryShards", dig(cfg, "persistence", "numHistoryShards"), int(shards))
authz = dig(cfg, "global", "authorization") or {}
expect("global.authorization.authorizer", authz.get("authorizer"), "default")
expect("global.authorization.claimMapper", authz.get("claimMapper"), "default")
expect("global.authorization.audience", authz.get("audience"), "temporal")
expect("global.authorization.permissionsClaimName", authz.get("permissionsClaimName"), "permissions")
expect("global.authorization.permissionsRegex", authz.get("permissionsRegex"), REGEX)
expect("global.authorization.jwtKeyProvider.keySourceURIs", dig(authz, "jwtKeyProvider", "keySourceURIs"), JWKS)
for section, mtls in (("internode", True), ("frontend", False)):
    tls = dig(cfg, "global", "tls", section) or {}
    if not dig(tls, "client", "serverName"):
        problems.append(f"global.tls.{section}.client.serverName is not rendered")
    if not dig(tls, "server", "certFile"):
        problems.append(f"global.tls.{section}.server.certFile is not rendered")
    expect(f"global.tls.{section}.server.requireClientAuth", dig(tls, "server", "requireClientAuth"), mtls)
expect("global.tls.refreshInterval", dig(cfg, "global", "tls", "refreshInterval"), "1m")
for store in ("default", "visibility"):
    sql = dig(cfg, "persistence", "datastores", store, "sql") or {}
    expect(f"persistence.datastores.{store}.sql.pluginName", sql.get("pluginName"), "postgres12_pgx")
    expect(f"persistence.datastores.{store}.sql.tls.enabled", dig(sql, "tls", "enabled"), True)
    expect(f"persistence.datastores.{store}.sql.tls.caFile", dig(sql, "tls", "caFile"), "/etc/temporal/db-ca/ca.crt")
    expect(f"persistence.datastores.{store}.sql.tls.enableHostVerification", dig(sql, "tls", "enableHostVerification"), True)
    expect(f"persistence.datastores.{store}.sql.tls.serverName", dig(sql, "tls", "serverName"),
           "temporal-db-rw.adhar-system.svc.cluster.local")
    for leaked in ("existingSecret", "createDatabase", "manageSchema"):
        if leaked in sql:
            problems.append(f"persistence.datastores.{store}.sql.{leaked} leaked into the server config")
if "internal-frontend" not in (cfg.get("services") or {}):
    problems.append("services.internal-frontend is not rendered (F-5)")
for kind in ("history", "visibility"):
    arch = dig(cfg, "archival", kind) or {}
    expect(f"archival.{kind}.state", arch.get("state"), "enabled")
    expect(f"archival.{kind}.enableRead", arch.get("enableRead"), True)
    expect(f"archival.{kind}.provider.s3store.endpoint", dig(arch, "provider", "s3store", "endpoint"),
           "http://rustfs.adhar-system.svc.cluster.local:9000")
    expect(f"namespaceDefaults.archival.{kind}.URI", dig(cfg, "namespaceDefaults", "archival", kind, "URI"),
           "s3://temporal-archive")
    expect(f"namespaceDefaults.archival.{kind}.state", dig(cfg, "namespaceDefaults", "archival", kind, "state"), "disabled")
WANT_DYNAMIC = {
    "callback.allowedAddresses": [],
    "system.enableCrossNamespaceCommands": False,
    "frontend.exposeAuthorizerErrors": False,
    "frontend.enablePrincipalPropagation": True,
    "limit.blobSize.error": 2097152,
    "limit.historyCount.error": 51200,
    "system.visibilityAllowList": True,
}
for key, want in WANT_DYNAMIC.items():
    entries = dyn.get(key)
    if not entries or len(entries) != 1 or "constraints" in entries[0]:
        problems.append(f"dynamic config {key}: want one unconstrained entry, rendered {entries!r}")
        continue
    expect(f"dynamic config {key}", entries[0].get("value"), want)
for c in jpod["initContainers"]:
    env = {e["name"]: e.get("value") for e in c.get("env", [])}
    expect(f"schema {c['name']} SQL_TLS", env.get("SQL_TLS"), "true")
    expect(f"schema {c['name']} SQL_TLS_CA_FILE", env.get("SQL_TLS_CA_FILE"), "/etc/temporal/db-ca/ca.crt")
    expect(f"schema {c['name']} SQL_TLS_DISABLE_HOST_VERIFICATION", env.get("SQL_TLS_DISABLE_HOST_VERIFICATION"), "false")
    expect(f"schema {c['name']} SQL_TLS_SERVER_NAME", env.get("SQL_TLS_SERVER_NAME"),
           "temporal-db-rw.adhar-system.svc.cluster.local")
for d in kept:
    if d["kind"] != "Deployment" or d["metadata"]["name"] == "temporal-web":
        continue
    pod = d["spec"]["template"]["spec"]
    name = d["metadata"]["name"]
    vols = {v["name"]: v for v in pod.get("volumes") or []}
    ca = vols.get("keycloak-ca", {}).get("secret") or {}
    if ca.get("secretName") != "keycloak-internal-ca" or ca.get("optional"):
        problems.append(f"Deployment/{name}: volume keycloak-ca is not the required Secret keycloak-internal-ca")
    for c in pod["containers"]:
        mounts = {m["mountPath"]: m["name"] for m in c.get("volumeMounts") or []}
        if mounts.get(KEYCLOAK_CA_DIR) != "keycloak-ca":
            problems.append(f"Deployment/{name} {c['name']}: Keycloak's CA is not mounted at {KEYCLOAK_CA_DIR}")
        env = {e["name"]: e.get("value") for e in c.get("env") or []}
        if "SSL_CERT_FILE" in env:
            problems.append(f"Deployment/{name} {c['name']}: SSL_CERT_FILE replaces the image's roots; add to SSL_CERT_DIR")
        if KEYCLOAK_CA_DIR not in (env.get("SSL_CERT_DIR") or "").split(":") or "/etc/ssl/certs" not in (env.get("SSL_CERT_DIR") or "").split(":"):
            problems.append(f"Deployment/{name} {c['name']}: SSL_CERT_DIR {env.get('SSL_CERT_DIR')!r} must list /etc/ssl/certs and {KEYCLOAK_CA_DIR}")
if problems:
    die("the rendered server config does not say what values.yaml asks for:\n  " + "\n  ".join(problems))


class _Dumper(yaml.SafeDumper):
    pass


def _str(dumper, value):
    # Multi-line strings (the server config, scripts) as literal blocks, so the
    # committed output reads like the config it is and diffs line by line.
    style = "|" if "\n" in value else None
    return dumper.represent_scalar("tag:yaml.org,2002:str", value, style=style)


_Dumper.add_representer(str, _str)


def dump(objs):
    return "---\n".join(yaml.dump(o, Dumper=_Dumper, sort_keys=False, width=4096) for o in objs)


def header(title):
    return "\n".join([
        f"# GENERATED by {SCRIPT} — do not edit; change values.yaml or the generator.",
        f"# Temporal server {version} — {title}",
        f"# chart: temporalio/temporal {chart_version} (https://go.temporal.io/helm-charts)",
        f"# chart-sha256: {chart_sha}",
        f"# images: {', '.join(sorted(images))}",
        f"# numHistoryShards: {shards}",
    ]) + "\n"


with open(os.path.join(base, "install.yaml"), "w") as f:
    f.write(header("the release `temporal` in adhar-system, schema Job moved to manifests/platform"))
    f.write("# removed: " + (", ".join(dropped) or "nothing") + "\n")
    f.write(dump(kept))
with open(os.path.join(platform, "schema-job.yaml"), "w") as f:
    f.write(header("schema setup/update for both stores, an Argo CD Sync hook in wave -2"))
    f.write(dump([job]))
with open(os.path.join(base, "kustomization.yaml"), "w") as f:
    f.write(header("kustomization"))
    f.write(yaml.safe_dump({
        "apiVersion": "kustomize.config.k8s.io/v1beta1",
        "kind": "Kustomization",
        "resources": ["install.yaml"],
    }, sort_keys=False))

print(f"temporal {version} (chart {chart_version}, UI {ui_version}, {shards} shards): "
      f"{len(kept)} objects in install.yaml, schema Job moved, removed {len(dropped)}; config assertions passed")
PYEOF
