#!/bin/bash
set -euo pipefail

# Langfuse — LLM tracing, prompt management and evaluation for the platform's
# own AI traffic (model monitoring, 2026-12-05).
#
# Renders the pinned langfuse/langfuse chart with values.yaml (the ONLY place a
# chart knob changes) into manifests/install.yaml, then post-renders and
# ASSERTS. Everything else under manifests/ is hand-written: the platform's
# stores (database.yaml, cache.yaml, storage.yaml, clickhouse.yaml), the
# credentials (secrets.yaml), Keycloak (keycloak-client.yaml, sso.yaml,
# oidc-reload.yaml) and the route (httproute.yaml.tmpl).
#
# Post-render:
#   * the chart's `langfuse-app` Secret is dropped — it renders EMPTY when salt,
#     encryption key and NextAuth secret come from secretKeyRef, and an empty
#     Secret of that name would only confuse whoever reads the cluster;
#   * enableServiceLinks: false on every pod (ADR-0011: one namespace with
#     hundreds of Services; CONFLICTS.md);
#   * sync wave 0 for the workloads (the stores are at -6..-3);
#   * every env value a string (the chart renders some numbers bare, which the
#     API server rejects for the whole Deployment — caught by a server-side
#     dry-run on Kind);
#   * a startupProbe on langfuse-web (the chart has no knob for one). The web
#     container's entrypoint runs `prisma migrate deploy` (504 Postgres
#     migrations on a fresh database) and the ClickHouse migrations BEFORE it
#     listens, and the chart's liveness probe (30 s + 6 × 10 s) killed it
#     mid-migration on the first GCP bring-up (2026-12-05). A kill inside
#     `CREATE INDEX CONCURRENTLY` leaves Prisma's row started-but-unfinished,
#     and every later start then refuses with P3009 until someone resolves it
#     by hand. The startup budget (WEB_STARTUP_BUDGET_SECONDS) holds liveness
#     off until the server answers; the worker runs no migrations.
#
# Assertions (each one a reason this package exists in the shape it does):
#   * no bundled store: no StatefulSet, no ClickHouseCluster/KeeperCluster, no
#     Secret at all, and no Postgres / Valkey / SeaweedFS / MinIO image;
#   * the pinned app images and nothing floating;
#   * sign-up and password login: AUTH_DISABLE_USERNAME_PASSWORD=true and
#     AUTH_DISABLE_SIGNUP=false on web (the latter because it also refuses the
#     account a first Keycloak sign-in creates);
#   * every probe states timeoutSeconds >= 2;
#   * langfuse-web's startup budget is at least WEB_STARTUP_BUDGET_SECONDS.
#
# Requires helm, curl and python3 with PyYAML. Run from anywhere.

CHART_VERSION="2.3.2"
APP_VERSION="4.88.0"
CHART_URL="https://github.com/langfuse/langfuse-k8s/releases/download/langfuse-${CHART_VERSION}/langfuse-${CHART_VERSION}.tgz"
# sha256 of langfuse-2.3.2.tgz as published in https://langfuse.github.io/langfuse-k8s/index.yaml
CHART_SHA256="fca996f05a349cbe5d38ab7d0f4cfff447217bc77510a396a5d15d2c2c5ead76"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "${HERE}"
INSTALL_YAML="manifests/install.yaml"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

curl -fsSL -o "${WORK}/chart.tgz" "${CHART_URL}"
echo "${CHART_SHA256}  ${WORK}/chart.tgz" | shasum -a 256 -c - >/dev/null
tar -xzf "${WORK}/chart.tgz" -C "${WORK}"

# --api-versions is not needed: clickhouse.deploy=false and crdCheck=false.
helm template langfuse "${WORK}/langfuse" --namespace adhar-system -f values.yaml > "${WORK}/rendered.yaml"

python3 - "${WORK}/rendered.yaml" "${INSTALL_YAML}" "${CHART_VERSION}" "${APP_VERSION}" <<'PYEOF'
import sys, yaml

src, dst, chart_version, app_version = sys.argv[1:5]
docs = [d for d in yaml.safe_load_all(open(src)) if d]

# 30 minutes, the model servers' llama.cpp budget: the migrations measured at
# ~30 per 90 s on a loaded GCP worker (115 of 504 in four killed starts).
# TestLangfuseWebSurvivesItsMigrations holds the same floor.
WEB_STARTUP_BUDGET_SECONDS = 1800

def fail(msg):
    sys.exit(f"generate-manifests.sh: REFUSING to write {dst}: {msg}")

out = []
for d in docs:
    kind, name = d["kind"], d["metadata"]["name"]
    if kind == "Secret":
        if name == "langfuse-app" and not d.get("data") and not d.get("stringData"):
            continue  # empty: every credential comes from secretKeyRef
        fail(f"the chart rendered Secret/{name} with data — a chart-generated credential "
             "would be re-rolled on every regeneration")
    if kind in ("StatefulSet", "ClickHouseCluster", "KeeperCluster", "PersistentVolumeClaim"):
        fail(f"the chart rendered {kind}/{name}: a bundled store (postgresql/redis/s3/clickhouse.deploy must stay false)")
    if kind not in ("Deployment", "Service", "ServiceAccount"):
        fail(f"unexpected {kind}/{name} — review it and extend this list on purpose")
    if kind == "Deployment":
        spec = d["spec"]["template"]["spec"]
        spec["enableServiceLinks"] = False
        d["metadata"].setdefault("annotations", {})["argocd.argoproj.io/sync-wave"] = "0"
        for c in spec.get("containers", []) + spec.get("initContainers", []):
            image = c["image"]
            if any(s in image for s in ("postgres", "valkey", "redis", "seaweedfs", "minio", "clickhouse")):
                fail(f"{name} runs a bundled store image {image}")
            if not image.endswith(":" + app_version):
                fail(f"{name} image {image} is not pinned to {app_version}")
            for probe in ("livenessProbe", "readinessProbe", "startupProbe"):
                p = c.get(probe)
                if p and int(p.get("timeoutSeconds", 1)) < 2:
                    fail(f"{name} {probe} timeoutSeconds < 2 (TestNoProbeShipsAOneSecondTimeout)")
            # An env value must be a string; the chart renders some numbers bare
            # (LANGFUSE_S3_MEDIA_UPLOAD_MAX_CONTENT_LENGTH: 1000000000), which the
            # API server rejects for the whole Deployment ("expected string").
            for e in c.get("env", []):
                if "value" in e and not isinstance(e["value"], str):
                    e["value"] = str(e["value"])
            if name == "langfuse-web" and c.get("name") == "langfuse-web":
                if c.get("startupProbe"):
                    fail("the chart now renders a web startupProbe — move the budget below into values.yaml")
                c["startupProbe"] = {
                    "httpGet": {"path": "/api/public/health", "port": "http"},
                    "periodSeconds": 10,
                    "timeoutSeconds": 5,
                    "failureThreshold": WEB_STARTUP_BUDGET_SECONDS // 10,
                }
            env = {e["name"]: e.get("value") for e in c.get("env", [])}
            names = [e["name"] for e in c.get("env", [])]
            dupes = sorted({n for n in names if names.count(n) > 1})
            if dupes:
                fail(f"{name} declares env {dupes} twice — server-side apply rejects the Deployment")
            if name == "langfuse-web":
                if env.get("AUTH_DISABLE_USERNAME_PASSWORD") != "true":
                    fail("web must run with AUTH_DISABLE_USERNAME_PASSWORD=true (Keycloak only)")
                if env.get("AUTH_DISABLE_SIGNUP") != "false":
                    fail("web must run with AUTH_DISABLE_SIGNUP=false: true also refuses first Keycloak sign-ins")
    out.append(d)

web = [c for d in out if d["kind"] == "Deployment" and d["metadata"]["name"] == "langfuse-web"
       for c in d["spec"]["template"]["spec"]["containers"] if c.get("name") == "langfuse-web"]
if len(web) != 1:
    fail("expected exactly one langfuse-web container")
sp = web[0].get("startupProbe") or {}
if int(sp.get("periodSeconds", 0)) * int(sp.get("failureThreshold", 0)) < WEB_STARTUP_BUDGET_SECONDS:
    fail(f"langfuse-web startup budget < {WEB_STARTUP_BUDGET_SECONDS}s: liveness would kill the Prisma migrations")

# PyYAML reads and writes YAML 1.1, Kubernetes parses YAML 1.2: `1e+09` is a
# string to the first and a float to the second, so a string that YAML 1.2
# would read as a number, boolean or null is written quoted.
import re
YAML12_NON_STRING = re.compile(r"^(?:[-+]?(?:\d[\d_]*)?\.?\d+(?:[eE][-+]?\d+)?|0x[0-9a-fA-F]+|0o[0-7]+|"
                               r"[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN)|true|True|TRUE|false|False|FALSE|"
                               r"null|Null|NULL|~|yes|no|on|off)$")
class Dumper(yaml.SafeDumper):
    pass
def _str(dumper, value):
    style = '"' if YAML12_NON_STRING.match(value) else None
    return dumper.represent_scalar("tag:yaml.org,2002:str", value, style=style)
Dumper.add_representer(str, _str)

with open(dst, "w") as f:
    f.write("# LANGFUSE INSTALL RESOURCES\n")
    f.write("# This file is auto-generated with "
            "'platform/stack/packages/observability/langfuse/generate-manifests.sh'\n")
    f.write(f"# chart langfuse/langfuse {chart_version}, app {app_version}. Do not edit: change values.yaml.\n")
    for d in out:
        f.write("---\n")
        yaml.dump(d, f, Dumper=Dumper, sort_keys=False, default_flow_style=False)
print(f"wrote {dst}: " + ", ".join(f"{d['kind']}/{d['metadata']['name']}" for d in out))
PYEOF
