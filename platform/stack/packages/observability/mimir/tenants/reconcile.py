#!/usr/bin/env python3
"""observability-tenants: the list of organisations, turned into what needs it.

Design 0030 §4. One Mimir tenant (and one Loki tenant) per organisation, named
by its slug; the platform organisation is `adhar`. Metrics and logs are routed
by LABEL (mimir-tenant-router, Alloy's loki.process "tenant") and need no list.
Two things do, and this keeps them current every INTERVAL seconds:

  1. The Mimir rules loader (the `rules-loader` container beside this one) gets
     one mimir.rules.kubernetes per organisation, each loading ONLY that
     organisation's PrometheusRules into ITS tenant, with
     external_labels {adhar_ruler_tenant, organisation} that override whatever
     the rule set; plus one per organisation loading the adhar-system rules
     labelled adhar.io/rules-tenants: every into its tenant. Written to
     MODULE_PATH, which the loader imports.
     The same module carries one trace pipeline per organisation for the
     tempo-tenant-router the loader also runs (design 0030 §10): a filter that
     keeps the organisation's spans (resource attribute adhar.organisation,
     which the DaemonSet's k8s_attributes set from the sender's namespace) and
     an exporter that pushes them to Tempo under its X-Scope-OrgID.
  2. Grafana's staff datasources `mimir`, `loki` and `tempo` read every tenant
     through a federated X-Scope-OrgID (`adhar|<legacy>|<orgs…>`). Written into
     ConfigMap DATASOURCES_CONFIGMAP (shipped empty by Argo CD; this owns its
     data).

  3. Grafana gets one ORG per organisation (design 0030 §10): created through
     Grafana's API, given its own `mimir`/`loki`/`tempo` datasources carrying
     ONLY its tenant, and reached through
     GF_AUTH_GENERIC_OAUTH_ORG_MAPPING (ConfigMap ORG_MAPPING_CONFIGMAP, which
     Grafana reads as env): `org-<org>` -> Viewer, `org-<org>-admin` -> Editor,
     staff -> the main org. Editor, not Admin: a Grafana org Admin can edit a
     datasource, and with it the X-Scope-OrgID it sends. Grafana parses the
     mapping at start-up, so a changed mapping restarts it (an annotation on its
     Deployment); an org is created BEFORE it is mapped, because Grafana drops
     the whole mapping when one mapped org does not exist (role_attribute_strict).

An organisation is a namespace label, never anything a workload writes:
`adhar.io/org` (the console's provisioner) and then `adhar.io/organisation`
(the control plane), in the console's own order (graph/model.ts orgOfLabels).
A value that is not a DNS-label slug is skipped and logged: it is about to be
written into Alloy syntax and an HTTP header.

Standard library only. `--once` writes the module once and exits (the init
container; an unreachable API writes the platform-only module, because Alloy
refuses to start on an import it cannot load).
"""
import base64
import hashlib
import json
import os
import re
import ssl
import sys
import time
import urllib.error
import urllib.request

SLUG = re.compile(r"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
ORG_LABELS = ("adhar.io/org", "adhar.io/organisation")
PLATFORM = os.environ.get("PLATFORM_TENANT", "adhar")
NAMESPACE = os.environ.get("POD_NAMESPACE", "adhar-system")
MODULE_PATH = os.environ.get("MODULE_PATH", "/shared/tenants.alloy")
DATASOURCES_CONFIGMAP = os.environ.get("DATASOURCES_CONFIGMAP", "grafana-datasources-tenants")
INTERVAL = int(os.environ.get("INTERVAL_SECONDS", "30"))
MIMIR_SERVICE = os.environ.get("MIMIR_SERVICE", "mimir-gateway")
LOKI_SERVICE = os.environ.get("LOKI_SERVICE", "loki")
TEMPO_SERVICE = os.environ.get("TEMPO_SERVICE", "tempo")
# The tenants that held every organisation's data before the split (design 0030
# D6): staff keep reading their history through federation.
MIMIR_LEGACY = os.environ.get("MIMIR_LEGACY_TENANT", "anonymous")
LOKI_LEGACY = os.environ.get("LOKI_LEGACY_TENANT", "fake")
TEMPO_LEGACY = os.environ.get("TEMPO_LEGACY_TENANT", "single-tenant")
GRAFANA_URL = os.environ.get("GRAFANA_URL", f"http://prometheus-grafana.{NAMESPACE}.svc.cluster.local")
GRAFANA_USER = os.environ.get("GRAFANA_ADMIN_USER", "")
GRAFANA_PASSWORD = os.environ.get("GRAFANA_ADMIN_PASSWORD", "")
GRAFANA_DEPLOYMENT = os.environ.get("GRAFANA_DEPLOYMENT", "prometheus-grafana")
ORG_MAPPING_CONFIGMAP = os.environ.get("ORG_MAPPING_CONFIGMAP", "grafana-org-mapping")
#: The platform team signs in to the main org (id 1), as before design 0030.
STAFF_ORG_MAPPING = (
    "platform-admin:1:Admin",
    "super-admin:1:Admin",
    "platform-engineer:1:Editor",
    "platform-developer:1:Editor",
    "platform-viewer:1:Viewer",
)

SA = "/var/run/secrets/kubernetes.io/serviceaccount"
API = "https://{}:{}".format(os.environ.get("KUBERNETES_SERVICE_HOST", "kubernetes.default.svc"),
                             os.environ.get("KUBERNETES_SERVICE_PORT", "443"))


def log(msg, **kv):
    print(json.dumps({"ts": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "msg": msg, **kv}), flush=True)


# ───────────────────────── pure functions (tests: tenants_test.py) ─────────────────────────

def org_of(labels):
    """The organisation a namespace belongs to, or None."""
    for key in ORG_LABELS:
        value = (labels or {}).get(key)
        if value:
            return value
    return None


def organisations(namespaces):
    """(sorted organisation slugs, rejected values) from a namespace list's items."""
    orgs, rejected = set(), set()
    for ns in namespaces:
        org = org_of((ns.get("metadata") or {}).get("labels"))
        if org is None:
            continue
        if SLUG.match(org):
            orgs.add(org)
        else:
            rejected.add(org)
    return sorted(orgs), sorted(rejected)


def _ident(org):
    return org.replace("-", "_")


def _loader(label, org, prefix, namespace_selector, rule_selector):
    return f'''
\tmimir.rules.kubernetes "{label}" {{
\t\taddress                = argument.address.value
\t\ttenant_id              = "{org}"
\t\tmimir_namespace_prefix = string.format("adhar-%s-{prefix}", argument.cluster.value)
\t\tsync_interval          = "1m"

\t\trule_namespace_selector {{
{namespace_selector}
\t\t}}
\t\trule_selector {{
{rule_selector}
\t\t}}

\t\t// Override what the rule set: the console files the alert under this
\t\t// organisation whatever namespace the rule named.
\t\texternal_labels = {{
\t\t\t"adhar_ruler_tenant" = "{org}",
\t\t\t"organisation"       = "{org}",
\t\t}}

\t\textra_query_matchers {{
\t\t\tmatcher {{
\t\t\t\tname       = "cluster"
\t\t\t\tmatch_type = "="
\t\t\t\tvalue      = argument.cluster.value
\t\t\t}}
\t\t}}
\t}}
'''


def _traces(org):
    ident = _ident(org)
    return f'''
\totelcol.processor.filter "traces_{ident}" {{
\t\terror_mode = "ignore"
\t\ttraces {{
\t\t\t// Drop every span that is not {org}'s: a missing attribute is not
\t\t\t// equal to "{org}", so unattributed spans are dropped here too.
\t\t\tspan = ["resource.attributes[\\"adhar.organisation\\"] != \\"{org}\\""]
\t\t}}
\t\toutput {{
\t\t\ttraces = [otelcol.exporter.otlphttp.traces_{ident}.input]
\t\t}}
\t}}

\totelcol.exporter.otlphttp "traces_{ident}" {{
\t\tclient {{
\t\t\tendpoint = argument.tempo.value
\t\t\theaders  = {{ "X-Scope-OrgID" = "{org}" }}
\t\t\ttls {{
\t\t\t\tinsecure = true
\t\t\t}}
\t\t}}
\t}}
'''


def render_module(orgs):
    """The Alloy module the loader imports: `declare "organisations"`."""
    for org in orgs:
        if not SLUG.match(org):
            raise ValueError(f"not an organisation slug: {org!r}")
    targeted = '\t\t\tmatch_labels = {\n\t\t\t\t"adhar.io/rules-target" = "mimir",\n\t\t\t}'
    every = ('\t\t\tmatch_labels = {\n\t\t\t\t"adhar.io/rules-target"  = "mimir",\n'
             '\t\t\t\t"adhar.io/rules-tenants" = "every",\n\t\t\t}')
    out = ['// Generated by observability-tenants (design 0030 §4). Do not edit.',
           'declare "organisations" {',
           '\targument "address" {}',
           '\targument "cluster" {}',
           '\targument "tempo" {}']
    traced = [o for o in orgs if o != PLATFORM]
    for org in orgs:
        ident = _ident(org)
        # adhar.io/org (the console's provisioner) wins over
        # adhar.io/organisation (org_of): a namespace carrying adhar.io/org is
        # selected only by its value. Prefixes console/organisation/every (and
        # the static unowned): none is a prefix of another, because a loader
        # deletes every group under its prefix that it does not declare.
        out.append(_loader(
            f"console_{ident}", org, "console",
            f'\t\t\tmatch_labels = {{\n\t\t\t\t"adhar.io/org" = "{org}",\n\t\t\t}}',
            targeted))
        out.append(_loader(
            f"organisation_{ident}", org, "organisation",
            f'\t\t\tmatch_labels = {{\n\t\t\t\t"adhar.io/organisation" = "{org}",\n\t\t\t}}\n'
            '\t\t\tmatch_expression {\n\t\t\t\tkey      = "adhar.io/org"\n\t\t\t\toperator = "DoesNotExist"\n\t\t\t}',
            targeted))
        if org != PLATFORM:
            # The platform's cluster-wide rules, evaluated against THIS
            # organisation's series. The platform's own copy is the
            # rules-loader's static `platform_unowned` (adhar-system).
            out.append(_loader(
                f"every_{ident}", org, "every",
                f'\t\t\tmatch_labels = {{\n\t\t\t\t"kubernetes.io/metadata.name" = "{NAMESPACE}",\n\t\t\t}}',
                every))
    # Traces: the platform's own pipeline (and unattributed spans) is the
    # loader's static platform_traces; one pipeline per other organisation here.
    for org in traced:
        out.append(_traces(org))
    inputs = ", ".join(f"otelcol.processor.filter.traces_{_ident(o)}.input" for o in traced)
    out.append(f'\texport "traces" {{\n\t\tvalue = [{inputs}]\n\t}}')
    out.append('}')
    return "\n".join(out) + "\n"


def tenant_header(legacy, orgs):
    """The federated X-Scope-OrgID that reads every tenant."""
    tenants = [PLATFORM, legacy] + [o for o in orgs if o not in (PLATFORM, legacy)]
    return "|".join(tenants)


def org_mapping(grafana_orgs):
    """GF_AUTH_GENERIC_OAUTH_ORG_MAPPING for the organisations Grafana has."""
    entries = list(STAFF_ORG_MAPPING)
    for org in sorted(grafana_orgs):
        if not SLUG.match(org):
            raise ValueError(f"not an organisation slug: {org!r}")
        entries += [f"org-{org}:{org}:Viewer", f"org-{org}-admin:{org}:Editor"]
    return " ".join(entries)


def _datasources(header_of, mimir, loki, tempo, org_id=None):
    """The `mimir`/`loki`/`tempo` datasources, each reading header_of(legacy)."""
    sources = []
    if mimir:
        sources.append({
            "name": "Mimir", "uid": "mimir", "type": "prometheus", "access": "proxy",
            "url": f"http://{MIMIR_SERVICE}.{NAMESPACE}.svc.cluster.local/prometheus",
            "jsonData": {
                "httpMethod": "POST", "prometheusType": "Mimir", "timeInterval": "30s",
                "exemplarTraceIdDestinations": [{"name": "trace_id", "datasourceUid": "tempo"}],
                "httpHeaderName1": "X-Scope-OrgID",
            },
            "secureJsonData": {"httpHeaderValue1": header_of(MIMIR_LEGACY)},
        })
    if loki:
        sources.append({
            "name": "Loki", "uid": "loki", "type": "loki", "access": "proxy",
            "url": f"http://{LOKI_SERVICE}.{NAMESPACE}.svc.cluster.local:3100",
            "jsonData": {
                "maxLines": 2000,
                "derivedFields": [{
                    "name": "TraceID", "matcherType": "regex",
                    "matcherRegex": '(?:trace_id|traceID|traceId)"?[:=]"?(\\w+)',
                    "url": "$${__value.raw}", "datasourceUid": "tempo",
                    "urlDisplayLabel": "View trace",
                }],
                "httpHeaderName1": "X-Scope-OrgID",
            },
            "secureJsonData": {"httpHeaderValue1": header_of(LOKI_LEGACY)},
        })
    if tempo:
        sources.append({
            "name": "Tempo", "uid": "tempo", "type": "tempo", "access": "proxy",
            "url": f"http://{TEMPO_SERVICE}.{NAMESPACE}.svc.cluster.local:3200",
            "jsonData": {
                # Trace span -> its logs in Loki, its RED metrics and service
                # graph in Mimir (span metrics are remote-written there).
                "tracesToLogsV2": {
                    "datasourceUid": "loki", "spanStartTimeShift": "-5m", "spanEndTimeShift": "5m",
                    "tags": [{"key": "service.name", "value": "service_name"},
                             {"key": "k8s.namespace.name", "value": "namespace"},
                             {"key": "k8s.pod.name", "value": "pod"}],
                    "filterByTraceID": True, "filterBySpanID": False,
                },
                "tracesToMetrics": {
                    "datasourceUid": "mimir", "spanStartTimeShift": "-5m", "spanEndTimeShift": "5m",
                    "tags": [{"key": "service.name", "value": "service"}],
                },
                "serviceMap": {"datasourceUid": "mimir"},
                "nodeGraph": {"enabled": True},
                "lokiSearch": {"datasourceUid": "loki"},
                "streamingEnabled": {"search": True},
                "httpHeaderName1": "X-Scope-OrgID",
            },
            "secureJsonData": {"httpHeaderValue1": header_of(TEMPO_LEGACY)},
        })
    if org_id is not None:
        for s in sources:
            s["orgId"] = org_id
    return sources


def render_datasources(orgs, mimir, loki, tempo=False, grafana_orgs=None):
    """Grafana provisioning: the staff datasources in the main org (every
    tenant, federated), and each organisation's own in its Grafana org (its
    tenant only — no legacy, no other organisation).

    The uids are the ones the in-repo dashboards pin to; everything but the
    tenant header is what kube-prometheus/manifests/extra-datasources.yaml held
    before design 0030 moved them here.
    """
    sources = _datasources(lambda legacy: tenant_header(legacy, orgs), mimir, loki, tempo)
    for org, org_id in sorted((grafana_orgs or {}).items()):
        if not SLUG.match(org) or not isinstance(org_id, int) or org_id <= 1:
            raise ValueError(f"not an organisation's Grafana org: {org!r} -> {org_id!r}")
        sources += _datasources(lambda _legacy, o=org: o, mimir, loki, tempo, org_id)
    return json.dumps({"apiVersion": 1, "datasources": sources}, indent=2, sort_keys=True) + "\n"


# ───────────────────────── I/O ─────────────────────────

def _request(method, path, body=None, content_type=None):
    with open(f"{SA}/token") as fh:
        token = fh.read().strip()
    ctx = ssl.create_default_context(cafile=f"{SA}/ca.crt")
    req = urllib.request.Request(API + path, method=method, data=body)
    req.add_header("Authorization", f"Bearer {token}")
    req.add_header("Accept", "application/json")
    if content_type:
        req.add_header("Content-Type", content_type)
    with urllib.request.urlopen(req, context=ctx, timeout=15) as resp:
        return json.load(resp)


def _service_exists(name):
    try:
        _request("GET", f"/api/v1/namespaces/{NAMESPACE}/services/{name}")
        return True
    except urllib.error.HTTPError as e:
        if e.code == 404:
            return False
        raise


def _grafana(method, path, body=None):
    req = urllib.request.Request(GRAFANA_URL + path, method=method,
                                 data=None if body is None else json.dumps(body).encode())
    cred = base64.b64encode(f"{GRAFANA_USER}:{GRAFANA_PASSWORD}".encode()).decode()
    req.add_header("Authorization", f"Basic {cred}")
    req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=15) as resp:
        return json.load(resp)


def ensure_grafana_orgs(orgs, call=None):
    """{org: Grafana org id} for every organisation, creating missing orgs.

    An org that cannot be created is left out (and so unmapped) rather than
    mapped to nothing.
    """
    call = call or _grafana
    existing = {o["name"]: o["id"] for o in call("GET", "/api/orgs?perpage=5000")}
    out = {}
    # The platform organisation gets an org of its own too: the main org is the
    # STAFF view (every tenant); a non-staff member of `adhar` reads `adhar`.
    for org in sorted(set(orgs) | {PLATFORM}):
        if org not in existing:
            try:
                existing[org] = call("POST", "/api/orgs", {"name": org})["orgId"]
                log("grafana org created", organisation=org)
            except Exception as e:  # noqa: BLE001
                log("grafana org could not be created", organisation=org, err=str(e))
                continue
        out[org] = existing[org]
    return out


def write_atomically(path, content):
    try:
        with open(path) as fh:
            if fh.read() == content:
                return False
    except FileNotFoundError:
        pass
    tmp = f"{path}.tmp"
    with open(tmp, "w") as fh:
        fh.write(content)
    os.replace(tmp, path)
    return True


_last_datasources = None
_last_mapping = None


def _grafana_configured():
    return bool(GRAFANA_USER and GRAFANA_PASSWORD) and _service_exists(GRAFANA_DEPLOYMENT)


def _grafana_credential_missing(service_exists=None):
    """Grafana is installed, but this process holds no credential for it.

    The credential arrives as env vars from an OPTIONAL secretKeyRef (optional so
    that a platform without Grafana still runs this reconciler), and the kubelet
    resolves env vars once, when the container starts. On a fresh cluster this
    pod can start before kube-prometheus has written `prometheus-grafana` — two
    seconds before it on DOKS (2026-12-10) — and the process then ran for hours
    creating no Grafana org and no org mapping, while every organisation's
    people landed in no org at all. Exiting lets the kubelet restart the
    container, which resolves the env vars again against the Secret that now
    exists.
    """
    exists = service_exists or _service_exists
    return not (GRAFANA_USER and GRAFANA_PASSWORD) and exists(GRAFANA_DEPLOYMENT)


def _restart_grafana(mapping):
    digest = hashlib.sha256(mapping.encode()).hexdigest()
    patch = {"spec": {"template": {"metadata": {"annotations": {"adhar.io/org-mapping-sha256": digest}}}}}
    _request("PATCH", f"/apis/apps/v1/namespaces/{NAMESPACE}/deployments/{GRAFANA_DEPLOYMENT}",
             json.dumps(patch).encode(), "application/merge-patch+json")


def reconcile():
    global _last_datasources, _last_mapping
    items = _request("GET", "/api/v1/namespaces?limit=5000").get("items", [])
    orgs, rejected = organisations(items)
    if rejected:
        log("skipped organisation labels that are not slugs", values=rejected)
    if write_atomically(MODULE_PATH, render_module(orgs)):
        log("rules loader module written", organisations=orgs)
    grafana_orgs = None
    if _grafana_configured():
        try:
            grafana_orgs = ensure_grafana_orgs(orgs)
        except Exception as e:  # noqa: BLE001 — keep the staff datasources current
            log("grafana unreachable; organisation orgs unchanged", err=str(e))
    datasources = render_datasources(orgs, _service_exists(MIMIR_SERVICE), _service_exists(LOKI_SERVICE),
                                     _service_exists(TEMPO_SERVICE), grafana_orgs)
    if datasources != _last_datasources:
        patch = {"apiVersion": "v1", "kind": "ConfigMap",
                 "metadata": {"name": DATASOURCES_CONFIGMAP, "namespace": NAMESPACE},
                 "data": {"tenants-datasources.yaml": datasources}}
        _request("PATCH",
                 f"/api/v1/namespaces/{NAMESPACE}/configmaps/{DATASOURCES_CONFIGMAP}"
                 "?fieldManager=observability-tenants&force=true",
                 json.dumps(patch).encode(), "application/apply-patch+yaml")
        _last_datasources = datasources
        log("grafana datasources written", organisations=orgs)
    if grafana_orgs is not None:
        mapping = org_mapping(grafana_orgs)
        if mapping != _last_mapping:
            current = _request("GET", f"/api/v1/namespaces/{NAMESPACE}/configmaps/{ORG_MAPPING_CONFIGMAP}")
            if (current.get("data") or {}).get("GF_AUTH_GENERIC_OAUTH_ORG_MAPPING") != mapping:
                patch = {"apiVersion": "v1", "kind": "ConfigMap",
                         "metadata": {"name": ORG_MAPPING_CONFIGMAP, "namespace": NAMESPACE},
                         "data": {"GF_AUTH_GENERIC_OAUTH_ORG_MAPPING": mapping}}
                _request("PATCH",
                         f"/api/v1/namespaces/{NAMESPACE}/configmaps/{ORG_MAPPING_CONFIGMAP}"
                         "?fieldManager=observability-tenants&force=true",
                         json.dumps(patch).encode(), "application/apply-patch+yaml")
                # Grafana reads the mapping once, at start-up.
                _restart_grafana(mapping)
                log("grafana org mapping written; grafana restarted", organisations=sorted(grafana_orgs))
            _last_mapping = mapping


def main(argv):
    if "--once" in argv:
        try:
            reconcile()
        except Exception as e:  # noqa: BLE001 — the loader must be able to start
            log("could not read the organisations; writing the platform-only module", err=str(e))
            if not os.path.exists(MODULE_PATH):
                write_atomically(MODULE_PATH, render_module([]))
        return 0
    while True:
        try:
            reconcile()
            if _grafana_credential_missing():
                log("grafana is installed but this process started without its credential; "
                    "exiting so the kubelet restarts it with the prometheus-grafana Secret")
                return 1
        except Exception as e:  # noqa: BLE001 — keep the last good state, retry
            log("reconcile failed", err=str(e))
        time.sleep(INTERVAL)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
