#!/usr/bin/env bash
#
# verify-observability-tenancy.sh — prove design 0030 / ADR-0031 (one
# observability tenant per organisation) AT THE READER on a live cluster.
#
# Design 0030 §9 and §10 proved the isolation in throw-away Kind clusters. This
# script asks the same questions of a real cluster, read-only, against a second
# organisation that already exists there:
#
#   Mimir   M1  X-Scope-OrgID: <org>      returns only <org>'s namespaces
#           M2  X-Scope-OrgID: adhar      returns platform namespaces only
#           M3  no header                 the gateway files it under adhar (no
#                                         organisation's data); the query-frontend
#                                         itself refuses it (401)
#           M4  X-Scope-OrgID: adhar|<org> (staff federation) sees both, each
#                                         under its own __tenant_id__
#   Ruler   R1  <org>'s rule groups are its own loaders', every rule labelled
#               adhar_ruler_tenant=<org>
#           R2  no rule in tenant adhar claims adhar_ruler_tenant=<org>
#   Loki    L1–L4 as M1–M4 (no header: 401 no org id)
#   Tempo   T1–T4 as M1–M4, by the span resource attribute adhar.organisation
#               (no header: 401)
#   Tenants TL1 the staff datasources' federated header names <org>
#           TL2 the Grafana org mapping maps org-<org> / org-<org>-admin
#   Grafana G1  a Grafana org named <org> exists (and one named adhar)
#           G2  it holds exactly the mimir/loki/tempo datasources, each sending
#               X-Scope-OrgID, provisioned with the value <org>
#           G3  queried THROUGH those datasources, Mimir/Loki/Tempo return
#               nothing that is not <org>'s
#   Config  C1 Loki auth_enabled (ConfigMap and the running process)
#           C2 Tempo multitenancy_enabled (ConfigMap and the running process)
#           C3 Mimir querier federation on, ruler federation off
#           C4 Prometheus enforcedNamespaceLabel: namespace
#           C5 the push proxies admit only the platform team and its writers
#           C6 the CiliumNetworkPolicies of the network boundary exist
#           C7 Grafana: role_attribute_strict, org_attribute_path, org mapping env
#
# Each check prints PASS, FAIL or SKIP with one line of evidence. The script
# exits 1 if any check FAILs, 2 on a usage or environment error, 0 otherwise.
#
# HOW IT REACHES THE BACKENDS. `kubectl get --raw` through the API server's
# service proxy cannot set request headers (kubectl has no flag for it, and the
# API server strips Authorization after authenticating the caller), so it can
# never send X-Scope-OrgID or Grafana's admin credential. The script therefore
# runs every HTTP request with `kubectl exec` inside the EXISTING
# `observability-tenants` pod (container `tenants`, stdlib Python), which:
#   - is in adhar-system, so the design's CiliumNetworkPolicies admit it exactly
#     as they admit Grafana and the console (D11);
#   - already holds Grafana's admin credential in its environment: the script
#     never reads a Secret, and no credential or token leaves the pod or is
#     printed;
#   - creates nothing: no pod, no image pull, no object is written.
# Everything else is `kubectl get`. Nothing on the cluster is changed.
#
# PRECONDITIONS. The organisation must already exist: at least one namespace
# labelled adhar.io/org=<org> or adhar.io/organisation=<org> (FAIL otherwise).
# The data checks need that organisation to have produced telemetry recently;
# each SKIPs with the reason when it has not:
#   Mimir  a Running pod in one of <org>'s namespaces annotated
#          prometheus.io/scrape: "true" (Alloy scrapes it), or one sending OTLP
#          metrics to Alloy (OTEL_EXPORTER_OTLP_ENDPOINT=http://alloy.adhar-system…)
#   Loki   any pod in one of <org>'s namespaces that wrote to stdout within the
#          window (Alloy tails every container)
#   Tempo  a pod in one of <org>'s namespaces sending OTLP traces to Alloy within
#          the window
#   Ruler  the shipped adhar-system PrometheusRules labelled
#          adhar.io/rules-target=mimir, adhar.io/rules-tenants=every (the mimir
#          package's batch-app-alerts), which every organisation's tenant gets a
#          copy of
# A namespace that gained or lost its organisation label inside the window can
# legitimately appear under both tenants; run again after one window.
#
# Usage:
#   hack/verify-observability-tenancy.sh --org <slug> [--context <ctx>]
#                                        [--window 15m] [--cluster <name>]
#
#   --org      the second organisation (not adhar) to prove isolation against
#   --context  kube context (default: the CURRENT context; it is printed first)
#   --window   look-back for logs and traces, <n>s|m|h (default 15m)
#   --cluster  the `cluster` label Alloy stamps (default: HUB_CLUSTER_NAME from
#              ConfigMap observability-hub, else no cluster matcher)
#
# Requires: kubectl, jq. Bash 3.2 compatible (macOS /bin/bash).
#
# The names, ports, header and ConfigMap keys below are pinned to the manifests
# by TestTheObservabilityTenancyVerifierMatchesTheStack
# (platform/controllers/adharplatform/observability_tenancy_verifier_test.go),
# which also runs this script against a fake kubectl, so a rename breaks CI
# rather than the live run.
set -euo pipefail

# >>> assumptions (pinned by TestTheObservabilityTenancyVerifierMatchesTheStack)
NS="adhar-system"
PLATFORM_TENANT="adhar"
TENANT_HEADER="X-Scope-OrgID"
FEDERATION_SEPARATOR="|"
ORG_LABELS="adhar.io/org adhar.io/organisation"
NAMESPACE_LABEL="namespace"
OTLP_NAMESPACE_LABEL="k8s_namespace_name"
CLUSTER_LABEL="cluster"
SPAN_ORG_ATTRIBUTE="adhar.organisation"
RULER_TENANT_LABEL="adhar_ruler_tenant"
RULES_TARGET_LABEL="adhar.io/rules-target"
RULES_TENANTS_LABEL="adhar.io/rules-tenants"
RULER_PREFIXES="console organisation every"
LOADER_DEFAULT_CLUSTER="management"
PROBE_DEPLOYMENT="observability-tenants"
PROBE_CONTAINER="tenants"
MIMIR_SERVICE="mimir-gateway"
MIMIR_URL="http://mimir-gateway.adhar-system.svc.cluster.local/prometheus"
MIMIR_FRONTEND_URL="http://mimir-query-frontend.adhar-system.svc.cluster.local:8080/prometheus"
LOKI_SERVICE="loki"
LOKI_URL="http://loki.adhar-system.svc.cluster.local:3100"
TEMPO_SERVICE="tempo"
TEMPO_URL="http://tempo.adhar-system.svc.cluster.local:3200"
GRAFANA_SERVICE="prometheus-grafana"
GRAFANA_URL="http://prometheus-grafana.adhar-system.svc.cluster.local"
GRAFANA_INI_CONFIGMAP="prometheus-grafana"
GRAFANA_INI_KEY="grafana.ini"
GRAFANA_DEPLOYMENT="prometheus-grafana"
DATASOURCE_UIDS="mimir loki tempo"
DATASOURCES_CONFIGMAP="grafana-datasources-tenants"
DATASOURCES_KEY="tenants-datasources.yaml"
ORG_MAPPING_CONFIGMAP="grafana-org-mapping"
ORG_MAPPING_KEY="GF_AUTH_GENERIC_OAUTH_ORG_MAPPING"
HUB_CONFIGMAP="observability-hub"
HUB_CLUSTER_KEY="HUB_CLUSTER_NAME"
LOKI_CONFIGMAP="loki"
LOKI_CONFIG_KEY="config.yaml"
TEMPO_CONFIGMAP="tempo"
TEMPO_CONFIG_KEY="tempo.yaml"
MIMIR_CONFIGMAP="mimir-config"
MIMIR_CONFIG_KEY="mimir.yaml"
PROMETHEUS_CR="prometheus-kube-prometheus-prometheus"
PUSH_PROXIES="mimir-oauth2-proxy loki-oauth2-proxy tempo-oauth2-proxy"
PUSH_ALLOWED_GROUPS="platform-admin platform-engineer platform-telemetry-writer"
TENANCY_POLICIES="tenancy-mimir=mimir-gateway tenancy-mimir-tenant-router=mimir-tenant-router tenancy-observability-tenants=tempo-tenant-router tenancy-loki=loki tenancy-tempo=tempo tenancy-prometheus=prometheus-kube-prometheus-prometheus tenancy-alertmanager=prometheus-kube-prometheus-alertmanager"
# <<< assumptions

ORG=""
CONTEXT=""
WINDOW="15m"
CLUSTER=""
CLUSTER_SET=0

usage() { sed -n '2,/^set -euo/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//'; }
die() { printf 'error: %s\n' "$*" >&2; exit 2; }

while [ $# -gt 0 ]; do
	case $1 in
		--org) ORG=${2:-}; shift 2 ;;
		--org=*) ORG=${1#*=}; shift ;;
		--context) CONTEXT=${2:-}; shift 2 ;;
		--context=*) CONTEXT=${1#*=}; shift ;;
		--window) WINDOW=${2:-}; shift 2 ;;
		--window=*) WINDOW=${1#*=}; shift ;;
		--cluster) CLUSTER=${2:-}; CLUSTER_SET=1; shift 2 ;;
		--cluster=*) CLUSTER=${1#*=}; CLUSTER_SET=1; shift ;;
		-h|--help) usage; exit 0 ;;
		*) die "unknown argument: $1 (see --help)" ;;
	esac
done

[ -n "$ORG" ] || die "--org <slug> is required: a second organisation, not $PLATFORM_TENANT"
printf '%s' "$ORG" | grep -Eq '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$' || die "--org $ORG is not an organisation slug (a DNS label)"
[ "$ORG" != "$PLATFORM_TENANT" ] || die "--org must be an organisation other than $PLATFORM_TENANT: isolation is proven between two"
command -v kubectl >/dev/null 2>&1 || die "kubectl not found"
command -v jq >/dev/null 2>&1 || die "jq not found"
case $WINDOW in
	*[!0-9smh]*|'') die "--window $WINDOW: want <n>s, <n>m or <n>h" ;;
	*s) WINDOW_S=${WINDOW%s} ;;
	*m) WINDOW_S=$(( ${WINDOW%m} * 60 )) ;;
	*h) WINDOW_S=$(( ${WINDOW%h} * 3600 )) ;;
	*) die "--window $WINDOW: want <n>s, <n>m or <n>h" ;;
esac
ORG_LABEL_CONSOLE=${ORG_LABELS%% *}
ORG_LABEL_CONTROL_PLANE=${ORG_LABELS#* }
NOW=$(date +%s)
START=$((NOW - WINDOW_S))
FED="${PLATFORM_TENANT}${FEDERATION_SEPARATOR}${ORG}"

TMP=$(mktemp -d "${TMPDIR:-/tmp}/verify-obs-tenancy.XXXXXX")
trap 'rm -rf "$TMP"' EXIT

k() {
	if [ -n "$CONTEXT" ]; then kubectl --context "$CONTEXT" "$@"; else kubectl "$@"; fi
}

N_PASS=0
N_FAIL=0
N_SKIP=0
record() {
	local status=$1 id=$2
	shift 2
	printf '%-4s  %-4s %s\n' "$status" "$id" "$*"
	case $status in
		PASS) N_PASS=$((N_PASS + 1)) ;;
		FAIL) N_FAIL=$((N_FAIL + 1)) ;;
		SKIP) N_SKIP=$((N_SKIP + 1)) ;;
	esac
}
pass() { record PASS "$@"; }
fail() { record FAIL "$@"; }
skip() { record SKIP "$@"; }

# ── reading the cluster ─────────────────────────────────────────────────────

# get_obj <kind> <name>: the object's JSON in $NS, or nothing (exit 1).
get_obj() { k -n "$NS" get "$1" "$2" -o json 2>/dev/null; }
exists() { get_obj "$1" "$2" >/dev/null; }
cm_value() { get_obj configmap "$1" | jq -r --arg k "$2" '.data[$k] // empty'; }

# yaml_get <path.with.dots>: a scalar from block YAML on stdin (two-space maps,
# as the rendered configs are); enough for the handful of keys checked here.
yaml_get() {
	awk -v path="$1" '
		BEGIN { n = split(path, keys, "."); depth = 0 }
		/^[[:space:]]*(#|$)/ { next }
		{
			match($0, /^ */); ind = RLENGTH; line = substr($0, ind + 1)
			if (line !~ /^[A-Za-z0-9_.-]+:/) next
			key = line; sub(/:.*/, "", key)
			val = line; sub(/^[^:]*:[ ]*/, "", val); sub(/[ ]+#.*$/, "", val)
			while (depth > 0 && stackind[depth] >= ind) depth--
			depth++; stackind[depth] = ind; stack[depth] = key
			if (depth == n) {
				ok = 1
				for (i = 1; i <= n; i++) if (stack[i] != keys[i]) ok = 0
				if (ok) { print val; exit }
			}
		}'
}

# The HTTP client that runs INSIDE the probe pod: GET <url> with the given
# "Name: value" headers; `@grafana-admin` adds Grafana's admin credential from
# the pod's own environment. Prints the status code, a newline, the body.
read -r -d '' PY <<'EOF' || true
import base64, os, sys, urllib.error, urllib.request
req = urllib.request.Request(sys.argv[1])
for h in sys.argv[2:]:
    if h == "@grafana-admin":
        user = os.environ.get("GRAFANA_ADMIN_USER", "")
        password = os.environ.get("GRAFANA_ADMIN_PASSWORD", "")
        if not (user and password):
            sys.stdout.write("000\nthe probe container holds no Grafana admin credential\n")
            sys.exit(0)
        req.add_header("Authorization", "Basic " + base64.b64encode((user + ":" + password).encode()).decode())
    else:
        name, _, value = h.partition(":")
        req.add_header(name.strip(), value.strip())
try:
    with urllib.request.urlopen(req, timeout=60) as resp:
        code, body = resp.status, resp.read()
except urllib.error.HTTPError as e:
    code, body = e.code, e.read()
except Exception as e:
    code, body = 0, str(e).encode()
sys.stdout.write("%03d\n" % code)
sys.stdout.write(body.decode("utf-8", "replace"))
EOF

HTTP_CODE=000
HTTP_BODY=""
EXEC_FAILED=0
# http <url> [header…]: sets HTTP_CODE and HTTP_BODY (000 when the request
# could not be made at all).
http() {
	local out
	EXEC_FAILED=0
	if ! out=$(k -n "$NS" exec "deploy/$PROBE_DEPLOYMENT" -c "$PROBE_CONTAINER" -- python3 -c "$PY" "$@" 2>"$TMP/exec.err"); then
		EXEC_FAILED=1
		HTTP_CODE=000
		HTTP_BODY="kubectl exec failed: $(tail -n 1 "$TMP/exec.err")"
		return 0
	fi
	HTTP_CODE=${out%%$'\n'*}
	case $out in
		*$'\n'*) HTTP_BODY=${out#*$'\n'} ;;
		*) HTTP_BODY="" ;;
	esac
}
# http_as <tenant or -> <url> [header…]
http_as() {
	local tenant=$1
	shift
	if [ "$tenant" = "-" ]; then http "$@"; else http "$@" "$TENANT_HEADER: $tenant"; fi
}
uri() { jq -rn --arg s "$1" '$s|@uri'; }
snippet() { printf '%s' "$HTTP_BODY" | tr '\n' ' ' | jq -Rrs '.[0:160]'; }
# list <json array>: the first five, comma-separated.
list() { jq -r 'if length == 0 then "none" elif length > 5 then (.[:5] | join(",")) + ",… (" + (length | tostring) + ")" else join(",") end' <<<"$1"; }

# ── who owns which namespace (design 0030 D1/D2) ────────────────────────────

NS_JSON=$(k get namespaces -o json) || die "cannot list namespaces on this context"
OWNERS=$(jq -c --arg a "$ORG_LABEL_CONSOLE" --arg b "$ORG_LABEL_CONTROL_PLANE" --arg p "$PLATFORM_TENANT" '
	[.items[] | {key: .metadata.name, value: ((.metadata.labels // {}) as $l
		| if ($l[$a] // "") != "" then $l[$a] elif ($l[$b] // "") != "" then $l[$b] else $p end)}]
	| from_entries' <<<"$NS_JSON")
ORG_NS=$(jq -c --arg o "$ORG" '[to_entries[] | select(.value == $o) | .key] | sort' <<<"$OWNERS")

# classify <owner> <json array of namespaces>: {own, foreign, unknown}.
classify() {
	jq -c --arg want "$1" --argjson owners "$OWNERS" '
		map(select(. != null and . != "")) | unique
		| {own: map(select($owners[.] == $want)),
		   foreign: map(select($owners[.] != null and $owners[.] != $want)),
		   unknown: map(select($owners[.] == null))}' <<<"$2"
}

CURRENT_CONTEXT=$(k config current-context 2>/dev/null || echo "?")
SERVER=$(k config view --minify -o jsonpath='{.clusters[0].cluster.server}' 2>/dev/null || echo "?")
if [ "$CLUSTER_SET" -eq 0 ]; then
	CLUSTER=$(cm_value "$HUB_CONFIGMAP" "$HUB_CLUSTER_KEY" 2>/dev/null || true)
fi
LOADER_CLUSTER=${CLUSTER:-$LOADER_DEFAULT_CLUSTER}

printf 'Observability tenancy (design 0030, ADR-0031): organisation %s vs %s\n' "$ORG" "$PLATFORM_TENANT"
printf '  context %s  server %s\n' "${CONTEXT:-$CURRENT_CONTEXT}" "$SERVER"
printf '  window %s  cluster label %s\n\n' "$WINDOW" "${CLUSTER:-<none>}"

if [ "$(jq length <<<"$ORG_NS")" -eq 0 ]; then
	fail P0 "no namespace is labelled $ORG_LABEL_CONSOLE=$ORG or $ORG_LABEL_CONTROL_PLANE=$ORG: create the organisation first"
	printf '\n%d passed, %d failed, %d skipped\n' "$N_PASS" "$N_FAIL" "$N_SKIP"
	exit 1
fi
pass P0 "$ORG owns namespaces $(list "$ORG_NS")"

HAVE_MIMIR=0; exists service "$MIMIR_SERVICE" && HAVE_MIMIR=1
HAVE_LOKI=0; exists service "$LOKI_SERVICE" && HAVE_LOKI=1
HAVE_TEMPO=0; exists service "$TEMPO_SERVICE" && HAVE_TEMPO=1
HAVE_GRAFANA=0; exists service "$GRAFANA_SERVICE" && HAVE_GRAFANA=1

PROBE_OK=0
if ! exists deployment "$PROBE_DEPLOYMENT"; then
	fail P1 "no Deployment $PROBE_DEPLOYMENT in $NS: the mimir package (the reconciler and rules loader) is not installed"
else
	http "${MIMIR_URL%/prometheus}/"
	if [ "$EXEC_FAILED" -eq 1 ]; then
		fail P1 "cannot run a request from $PROBE_DEPLOYMENT/$PROBE_CONTAINER: $(snippet)"
	else
		PROBE_OK=1
		pass P1 "requests run from $NS/$PROBE_DEPLOYMENT/$PROBE_CONTAINER, an adhar-system endpoint as Grafana and the console are ($MIMIR_SERVICE answered $HTTP_CODE)"
	fi
fi
no_probe() { skip "$1" "no in-cluster reader (P1)"; }

# ── Mimir (D3, D7) ──────────────────────────────────────────────────────────

SEL=""
[ -n "$CLUSTER" ] && SEL="{$CLUSTER_LABEL=\"$CLUSTER\"}"
# Every scrape target's namespace (up) and every OTLP resource's (target_info).
mimir_expr() {
	local by=$1
	printf 'group by (%s%s) (up%s) or label_replace(group by (%s%s) (target_info%s), "%s", "$1", "%s", "(.+)")' \
		"$by" "$NAMESPACE_LABEL" "$SEL" "$by" "$OTLP_NAMESPACE_LABEL" "$SEL" "$NAMESPACE_LABEL" "$OTLP_NAMESPACE_LABEL"
}
Q_NS=$(uri "$(mimir_expr "")")
Q_FED=$(uri "$(mimir_expr "__tenant_id__, ")")
mimir_namespaces() { jq -c --arg l "$NAMESPACE_LABEL" '[.data.result[]?.metric[$l] // empty] | unique' <<<"$HTTP_BODY"; }

ORG_HAS_METRICS=0
if [ "$HAVE_MIMIR" -eq 0 ]; then
	for id in M1 M2 M3 M4 R1 R2; do skip "$id" "Mimir is not installed (no Service $MIMIR_SERVICE)"; done
elif [ "$PROBE_OK" -eq 0 ]; then
	for id in M1 M2 M3 M4 R1 R2; do no_probe "$id"; done
else
	# M1
	http_as "$ORG" "$MIMIR_URL/api/v1/query?query=$Q_NS"
	if [ "$HTTP_CODE" != 200 ]; then
		fail M1 "Mimir as $ORG answered $HTTP_CODE: $(snippet)"
	else
		c=$(classify "$ORG" "$(mimir_namespaces)")
		if [ "$(jq '.foreign | length' <<<"$c")" -gt 0 ]; then
			fail M1 "tenant $ORG holds series of other organisations' namespaces: $(list "$(jq -c .foreign <<<"$c")")"
		elif [ "$(jq '.own | length' <<<"$c")" -gt 0 ]; then
			ORG_HAS_METRICS=1
			pass M1 "tenant $ORG holds only its own namespaces: $(list "$(jq -c .own <<<"$c")")$(jq -r 'if (.unknown|length) > 0 then " (+ deleted: " + (.unknown|join(",")) + ")" else "" end' <<<"$c")"
		else
			annotated=$(k get pods -A -o json 2>/dev/null | jq -c --argjson ns "$ORG_NS" '[.items[]
				| select(.metadata.namespace as $n | $ns | index($n))
				| select(.status.phase == "Running" and (.metadata.annotations["prometheus.io/scrape"] // "") == "true")
				| .metadata.namespace + "/" + .metadata.name]' || echo '[]')
			if [ "$(jq length <<<"$annotated")" -gt 0 ]; then
				fail M1 "tenant $ORG has no up/target_info series although $(list "$annotated") is annotated prometheus.io/scrape=true"
			else
				skip M1 "tenant $ORG has no series and holds nothing foreign; needs a Running pod in $(list "$ORG_NS") annotated prometheus.io/scrape=\"true\" or sending OTLP metrics"
			fi
		fi
	fi

	# M2
	http_as "$PLATFORM_TENANT" "$MIMIR_URL/api/v1/query?query=$Q_NS"
	if [ "$HTTP_CODE" != 200 ]; then
		fail M2 "Mimir as $PLATFORM_TENANT answered $HTTP_CODE: $(snippet)"
	else
		c=$(classify "$PLATFORM_TENANT" "$(mimir_namespaces)")
		if [ "$(jq '.foreign | length' <<<"$c")" -gt 0 ]; then
			fail M2 "tenant $PLATFORM_TENANT holds series of organisations' namespaces: $(list "$(jq -c .foreign <<<"$c")")"
		elif [ "$(jq '.own | length' <<<"$c")" -eq 0 ]; then
			fail M2 "tenant $PLATFORM_TENANT has no up/target_info series at all: is Alloy shipping to Mimir?"
		else
			pass M2 "tenant $PLATFORM_TENANT holds only platform namespaces: $(list "$(jq -c .own <<<"$c")")"
		fi
	fi

	# M3
	http "$MIMIR_URL/api/v1/query?query=$Q_NS"
	gw_code=$HTTP_CODE
	gw_foreign='[]'
	[ "$gw_code" = 200 ] && gw_foreign=$(classify "$PLATFORM_TENANT" "$(mimir_namespaces)" | jq -c .foreign)
	http "$MIMIR_FRONTEND_URL/api/v1/query?query=$Q_NS"
	fe_code=$HTTP_CODE
	if [ "$gw_code" != 200 ]; then
		fail M3 "a header-less read through $MIMIR_SERVICE answered $gw_code (want 200 as $PLATFORM_TENANT)"
	elif [ "$(jq length <<<"$gw_foreign")" -gt 0 ]; then
		fail M3 "a header-less read through $MIMIR_SERVICE sees organisations' namespaces: $(list "$gw_foreign")"
	elif [ "$fe_code" != 401 ]; then
		fail M3 "the query-frontend answered a header-less read with $fe_code, want 401"
	else
		pass M3 "header-less: $MIMIR_SERVICE serves it as $PLATFORM_TENANT (no organisation's namespace); the query-frontend refuses it (401)"
	fi

	# M4
	http_as "$FED" "$MIMIR_URL/api/v1/query?query=$Q_FED"
	if [ "$HTTP_CODE" != 200 ]; then
		fail M4 "Mimir as $FED answered $HTTP_CODE: $(snippet)"
	else
		pairs=$(jq -c --arg l "$NAMESPACE_LABEL" '[.data.result[]?.metric | {t: (.__tenant_id__ // ""), ns: (.[$l] // "")}]' <<<"$HTTP_BODY")
		org_part=$(jq -c --arg t "$ORG" '[.[] | select(.t == $t) | .ns]' <<<"$pairs")
		adhar_part=$(jq -c --arg t "$PLATFORM_TENANT" '[.[] | select(.t == $t) | .ns]' <<<"$pairs")
		bad_org=$(classify "$ORG" "$org_part" | jq -c .foreign)
		bad_adhar=$(classify "$PLATFORM_TENANT" "$adhar_part" | jq -c .foreign)
		if [ "$(jq length <<<"$bad_org")" -gt 0 ] || [ "$(jq length <<<"$bad_adhar")" -gt 0 ]; then
			fail M4 "federated read misattributes: under $ORG $(list "$bad_org"); under $PLATFORM_TENANT $(list "$bad_adhar")"
		elif [ "$(jq length <<<"$adhar_part")" -eq 0 ]; then
			fail M4 "federated read as $FED returned nothing under __tenant_id__=$PLATFORM_TENANT"
		elif [ "$ORG_HAS_METRICS" -eq 1 ] && [ "$(jq length <<<"$org_part")" -eq 0 ]; then
			fail M4 "federated read as $FED returned nothing under __tenant_id__=$ORG, which M1 found"
		elif [ "$ORG_HAS_METRICS" -eq 0 ]; then
			skip M4 "federation returns $PLATFORM_TENANT's series under its __tenant_id__; $ORG has no metrics to show (M1)"
		else
			pass M4 "staff header $FED reads both: $(jq length <<<"$adhar_part") series groups as $PLATFORM_TENANT, $(jq length <<<"$org_part") as $ORG, each labelled __tenant_id__"
		fi
	fi

	# R1 / R2 — the per-organisation rules loader (D9)
	every_rules=$(k -n "$NS" get prometheusrules -l "$RULES_TARGET_LABEL=mimir,$RULES_TENANTS_LABEL=every" -o name 2>/dev/null | wc -l | tr -d ' ' || true)
	every_rules=${every_rules:-0}
	prefixes=$(printf '%s' "$RULER_PREFIXES" | tr ' ' '|')
	http_as "$ORG" "$MIMIR_URL/api/v1/rules"
	if [ "$HTTP_CODE" != 200 ]; then
		fail R1 "the ruler as $ORG answered $HTTP_CODE: $(snippet)"
	else
		r=$(jq -c --arg o "$ORG" --arg l "$RULER_TENANT_LABEL" --arg re "^adhar-${LOADER_CLUSTER}-(${prefixes})/" '
			[.data.groups[]?] as $g
			| {groups: ($g | length),
			   foreign_files: ([$g[] | .file | select(test($re) | not)] | unique),
			   unlabelled: ([$g[] | .rules[]? | select((.labels[$l] // "") != $o) | .name] | unique)}' <<<"$HTTP_BODY")
		if [ "$(jq '.foreign_files | length' <<<"$r")" -gt 0 ]; then
			fail R1 "tenant $ORG holds rule groups no $ORG loader wrote: $(list "$(jq -c .foreign_files <<<"$r")")"
		elif [ "$(jq '.unlabelled | length' <<<"$r")" -gt 0 ]; then
			fail R1 "rules in tenant $ORG without $RULER_TENANT_LABEL=$ORG: $(list "$(jq -c .unlabelled <<<"$r")")"
		elif [ "$(jq .groups <<<"$r")" -eq 0 ]; then
			if [ "$every_rules" -gt 0 ]; then
				fail R1 "tenant $ORG has no rule groups, but $every_rules adhar-system PrometheusRule(s) are labelled $RULES_TENANTS_LABEL=every: its every_<org> loader loaded nothing"
			else
				skip R1 "tenant $ORG has no rule groups, and no adhar-system PrometheusRule is labelled $RULES_TENANTS_LABEL=every"
			fi
		else
			pass R1 "tenant $ORG: $(jq .groups <<<"$r") rule group(s), all from adhar-${LOADER_CLUSTER}-{${RULER_PREFIXES// /,}}, every rule $RULER_TENANT_LABEL=$ORG"
		fi
	fi
	http_as "$PLATFORM_TENANT" "$MIMIR_URL/api/v1/rules"
	if [ "$HTTP_CODE" != 200 ]; then
		fail R2 "the ruler as $PLATFORM_TENANT answered $HTTP_CODE: $(snippet)"
	else
		claimed=$(jq -c --arg o "$ORG" --arg l "$RULER_TENANT_LABEL" '[.data.groups[]? | .rules[]? | select((.labels[$l] // "") == $o) | .name] | unique' <<<"$HTTP_BODY")
		if [ "$(jq length <<<"$claimed")" -gt 0 ]; then
			fail R2 "rules in tenant $PLATFORM_TENANT carry $RULER_TENANT_LABEL=$ORG: $(list "$claimed")"
		else
			pass R2 "no rule in tenant $PLATFORM_TENANT ($(jq '[.data.groups[]?] | length' <<<"$HTTP_BODY") groups) claims $RULER_TENANT_LABEL=$ORG"
		fi
	fi
fi

# ── Loki (D5, §6) ───────────────────────────────────────────────────────────

LOKI_Q="start=${START}000000000&end=${NOW}000000000"
[ -n "$CLUSTER" ] && LOKI_Q="$LOKI_Q&query=$(uri "{$CLUSTER_LABEL=\"$CLUSTER\"}")"
LOKI_NS_URL="$LOKI_URL/loki/api/v1/label/$NAMESPACE_LABEL/values?$LOKI_Q"
loki_namespaces() { jq -c '[.data[]?] | unique' <<<"$HTTP_BODY"; }

ORG_HAS_LOGS=0
if [ "$HAVE_LOKI" -eq 0 ]; then
	for id in L1 L2 L3 L4; do skip "$id" "Loki is not installed (no Service $LOKI_SERVICE)"; done
elif [ "$PROBE_OK" -eq 0 ]; then
	for id in L1 L2 L3 L4; do no_probe "$id"; done
else
	http_as "$ORG" "$LOKI_NS_URL"
	if [ "$HTTP_CODE" != 200 ]; then
		fail L1 "Loki as $ORG answered $HTTP_CODE: $(snippet)"
	else
		c=$(classify "$ORG" "$(loki_namespaces)")
		if [ "$(jq '.foreign | length' <<<"$c")" -gt 0 ]; then
			fail L1 "tenant $ORG holds streams of other organisations' namespaces: $(list "$(jq -c .foreign <<<"$c")")"
		elif [ "$(jq '.own | length' <<<"$c")" -gt 0 ]; then
			ORG_HAS_LOGS=1
			pass L1 "tenant $ORG holds only its own namespaces' streams: $(list "$(jq -c .own <<<"$c")")"
		else
			skip L1 "tenant $ORG has no streams in the last $WINDOW and holds nothing foreign; needs any pod in $(list "$ORG_NS") writing to stdout"
		fi
	fi

	http_as "$PLATFORM_TENANT" "$LOKI_NS_URL"
	if [ "$HTTP_CODE" != 200 ]; then
		fail L2 "Loki as $PLATFORM_TENANT answered $HTTP_CODE: $(snippet)"
	else
		c=$(classify "$PLATFORM_TENANT" "$(loki_namespaces)")
		if [ "$(jq '.foreign | length' <<<"$c")" -gt 0 ]; then
			fail L2 "tenant $PLATFORM_TENANT holds streams of organisations' namespaces: $(list "$(jq -c .foreign <<<"$c")")"
		elif [ "$(jq '.own | length' <<<"$c")" -eq 0 ]; then
			fail L2 "tenant $PLATFORM_TENANT has no streams in the last $WINDOW: is Alloy shipping logs?"
		else
			pass L2 "tenant $PLATFORM_TENANT holds only platform namespaces' streams: $(list "$(jq -c .own <<<"$c")")"
		fi
	fi

	http "$LOKI_NS_URL"
	if [ "$HTTP_CODE" = 401 ]; then
		pass L3 "a header-less read is refused: 401 $(snippet)"
	else
		fail L3 "a header-less read answered $HTTP_CODE, want 401 (auth_enabled): $(snippet)"
	fi

	# Federation through the documented multi-tenant path, a LogQL query; each
	# series carries the tenant it came from as __tenant_id__.
	sel="$NAMESPACE_LABEL=~\".+\""
	[ -n "$CLUSTER" ] && sel="$sel, $CLUSTER_LABEL=\"$CLUSTER\""
	http_as "$FED" "$LOKI_URL/loki/api/v1/query?query=$(uri "sum by (__tenant_id__, $NAMESPACE_LABEL) (count_over_time({$sel}[${WINDOW_S}s]))")&time=${NOW}000000000"
	if [ "$HTTP_CODE" != 200 ]; then
		fail L4 "Loki as $FED answered $HTTP_CODE: $(snippet)"
	else
		pairs=$(jq -c --arg l "$NAMESPACE_LABEL" '[.data.result[]?.metric | {t: (.__tenant_id__ // ""), ns: (.[$l] // "")}]' <<<"$HTTP_BODY")
		org_part=$(jq -c --arg t "$ORG" '[.[] | select(.t == $t) | .ns]' <<<"$pairs")
		adhar_part=$(jq -c --arg t "$PLATFORM_TENANT" '[.[] | select(.t == $t) | .ns]' <<<"$pairs")
		bad_org=$(classify "$ORG" "$org_part" | jq -c .foreign)
		bad_adhar=$(classify "$PLATFORM_TENANT" "$adhar_part" | jq -c .foreign)
		if [ "$(jq '[.[] | select(.t == "")] | length' <<<"$pairs")" -gt 0 ]; then
			fail L4 "federated read as $FED returned series without __tenant_id__"
		elif [ "$(jq length <<<"$bad_org")" -gt 0 ] || [ "$(jq length <<<"$bad_adhar")" -gt 0 ]; then
			fail L4 "federated read misattributes: under $ORG $(list "$bad_org"); under $PLATFORM_TENANT $(list "$bad_adhar")"
		elif [ "$(jq length <<<"$adhar_part")" -eq 0 ]; then
			fail L4 "federated read as $FED returned nothing under __tenant_id__=$PLATFORM_TENANT"
		elif [ "$ORG_HAS_LOGS" -eq 1 ] && [ "$(jq length <<<"$org_part")" -eq 0 ]; then
			fail L4 "federated read as $FED returned nothing under __tenant_id__=$ORG, which L1 found"
		elif [ "$ORG_HAS_LOGS" -eq 0 ]; then
			skip L4 "federation returns $PLATFORM_TENANT's streams under its __tenant_id__; $ORG has no streams to show (L1)"
		else
			pass L4 "staff header $FED reads both: $(jq length <<<"$adhar_part") namespace(s) as $PLATFORM_TENANT, $(jq length <<<"$org_part") as $ORG, each labelled __tenant_id__"
		fi
	fi
fi

# ── Tempo (§10) ─────────────────────────────────────────────────────────────

tempo_search() { # <tenant or -> <traceql>
	http_as "$1" "$TEMPO_URL/api/search?q=$(uri "$2")&start=$START&end=$NOW&limit=500&spss=1"
}
traces() { jq '(.traces // []) | length' <<<"$HTTP_BODY"; }
Q_OWN="{ resource.$SPAN_ORG_ATTRIBUTE = \"$ORG\" }"
Q_NOT_OWN="{ resource.$SPAN_ORG_ATTRIBUTE != \"$ORG\" }"

ORG_HAS_TRACES=0
if [ "$HAVE_TEMPO" -eq 0 ]; then
	for id in T1 T2 T3 T4; do skip "$id" "Tempo is not installed (no Service $TEMPO_SERVICE)"; done
elif [ "$PROBE_OK" -eq 0 ]; then
	for id in T1 T2 T3 T4; do no_probe "$id"; done
else
	tempo_search "$ORG" "{ }"; all_code=$HTTP_CODE; n_all=$( [ "$all_code" = 200 ] && traces || echo 0)
	tempo_search "$ORG" "$Q_OWN"; own_code=$HTTP_CODE; n_own=$( [ "$own_code" = 200 ] && traces || echo 0)
	tempo_search "$ORG" "$Q_NOT_OWN"; not_code=$HTTP_CODE; n_not=$( [ "$not_code" = 200 ] && traces || echo 0)
	if [ "$all_code" != 200 ] || [ "$own_code" != 200 ] || [ "$not_code" != 200 ]; then
		fail T1 "Tempo search as $ORG answered $all_code/$own_code/$not_code: $(snippet)"
	elif [ "$n_not" -gt 0 ]; then
		fail T1 "tenant $ORG holds $n_not trace(s) whose spans name another organisation ($Q_NOT_OWN)"
	elif [ "$n_all" -lt 500 ] && [ "$n_all" -gt "$n_own" ]; then
		fail T1 "tenant $ORG holds $((n_all - n_own)) trace(s) without $SPAN_ORG_ATTRIBUTE=$ORG (unattributed spans must land in $PLATFORM_TENANT)"
	elif [ "$n_own" -gt 0 ]; then
		ORG_HAS_TRACES=1
		pass T1 "tenant $ORG: $n_own trace(s) in the last $WINDOW, every one $SPAN_ORG_ATTRIBUTE=$ORG"
	else
		skip T1 "tenant $ORG has no traces in the last $WINDOW; needs a pod in $(list "$ORG_NS") sending OTLP traces to Alloy"
	fi

	tempo_search "$PLATFORM_TENANT" "$Q_OWN"
	if [ "$HTTP_CODE" != 200 ]; then
		fail T2 "Tempo search as $PLATFORM_TENANT answered $HTTP_CODE: $(snippet)"
	elif [ "$(traces)" -gt 0 ]; then
		fail T2 "tenant $PLATFORM_TENANT holds $(traces) trace(s) of $ORG ($Q_OWN)"
	else
		tempo_search "$PLATFORM_TENANT" "{ }"
		pass T2 "tenant $PLATFORM_TENANT holds no $ORG span ($( [ "$HTTP_CODE" = 200 ] && traces || echo "?") platform trace(s) in the window)"
	fi

	http "$TEMPO_URL/api/search?q=$(uri "{ }")&start=$START&end=$NOW&limit=1"
	if [ "$HTTP_CODE" = 401 ]; then
		pass T3 "a header-less search is refused: 401 $(snippet)"
	else
		fail T3 "a header-less search answered $HTTP_CODE, want 401 (multitenancy_enabled): $(snippet)"
	fi

	tempo_search "$FED" "$Q_OWN"
	if [ "$HTTP_CODE" != 200 ]; then
		fail T4 "Tempo search as $FED answered $HTTP_CODE: $(snippet)"
	elif [ "$ORG_HAS_TRACES" -eq 0 ]; then
		skip T4 "$ORG has no traces to federate (T1)"
	elif [ "$(traces)" -eq 0 ]; then
		fail T4 "federated search as $FED found none of $ORG's traces, which T1 found"
	else
		pass T4 "staff header $FED finds $(traces) $ORG trace(s), which $PLATFORM_TENANT alone does not (T2)"
	fi
fi

# ── the organisation list the reconciler publishes (§4) ─────────────────────

DS_JSON=$(cm_value "$DATASOURCES_CONFIGMAP" "$DATASOURCES_KEY" 2>/dev/null || true)
if [ -z "$DS_JSON" ] || ! jq -e . >/dev/null 2>&1 <<<"$DS_JSON"; then
	DS_JSON='{}'
	fail TL1 "ConfigMap $DATASOURCES_CONFIGMAP has no $DATASOURCES_KEY: the observability-tenants reconciler has not written it"
else
	staff=$(jq -c --arg o "$ORG" --arg sep "$FEDERATION_SEPARATOR" '
		[.datasources[] | select((.orgId // 1) == 1)
		 | {uid, names: ((.secureJsonData.httpHeaderValue1 // "") | split($sep) | index($o) != null)}]' <<<"$DS_JSON")
	missing=$(jq -c '[.[] | select(.names | not) | .uid]' <<<"$staff")
	if [ "$(jq length <<<"$staff")" -eq 0 ]; then
		fail TL1 "$DATASOURCES_CONFIGMAP holds no staff datasource"
	elif [ "$(jq length <<<"$missing")" -gt 0 ]; then
		fail TL1 "the staff datasource(s) $(list "$missing") in $DATASOURCES_CONFIGMAP do not federate $ORG"
	else
		pass TL1 "$DATASOURCES_CONFIGMAP: staff datasources $(list "$(jq -c '[.[].uid]' <<<"$staff")") federate $ORG"
	fi
fi
MAPPING=$(cm_value "$ORG_MAPPING_CONFIGMAP" "$ORG_MAPPING_KEY" 2>/dev/null || true)
if [ "$HAVE_GRAFANA" -eq 0 ]; then
	skip TL2 "Grafana is not installed (no Service $GRAFANA_SERVICE)"
elif printf ' %s ' "$MAPPING" | grep -q " org-$ORG:$ORG:Viewer " && printf ' %s ' "$MAPPING" | grep -q " org-$ORG-admin:$ORG:Editor "; then
	pass TL2 "$ORG_MAPPING_CONFIGMAP maps org-$ORG→Viewer and org-$ORG-admin→Editor in Grafana org $ORG"
else
	fail TL2 "$ORG_MAPPING_CONFIGMAP does not map org-$ORG:$ORG:Viewer and org-$ORG-admin:$ORG:Editor"
fi

# ── Grafana (D12, §10) ──────────────────────────────────────────────────────

grafana() { http "$GRAFANA_URL$1" "@grafana-admin" ${2:+"X-Grafana-Org-Id: $2"}; }
if [ "$HAVE_GRAFANA" -eq 0 ]; then
	for id in G1 G2 G3; do skip "$id" "Grafana is not installed (no Service $GRAFANA_SERVICE)"; done
elif [ "$PROBE_OK" -eq 0 ]; then
	for id in G1 G2 G3; do no_probe "$id"; done
else
	grafana "/api/orgs/name/$ORG"
	ORG_ID=""
	[ "$HTTP_CODE" = 200 ] && ORG_ID=$(jq -r '.id // empty' <<<"$HTTP_BODY")
	org_code=$HTTP_CODE
	grafana "/api/orgs/name/$PLATFORM_TENANT"
	adhar_code=$HTTP_CODE
	if [ -z "$ORG_ID" ]; then
		fail G1 "no Grafana org named $ORG (answered $org_code: $(snippet))"
	elif [ "$ORG_ID" -le 1 ]; then
		fail G1 "Grafana org $ORG is the main org (id $ORG_ID), whose datasources read every tenant"
	elif [ "$adhar_code" != 200 ]; then
		fail G1 "Grafana org $ORG is id $ORG_ID, but there is no org named $PLATFORM_TENANT (answered $adhar_code)"
	else
		pass G1 "Grafana org $ORG is id $ORG_ID (the main org stays staff-only); org $PLATFORM_TENANT exists too"
	fi

	if [ -z "$ORG_ID" ] || [ "$ORG_ID" -le 1 ]; then
		skip G2 "no Grafana org for $ORG (G1)"
		skip G3 "no Grafana org for $ORG (G1)"
	else
		want=""
		[ "$HAVE_MIMIR" -eq 1 ] && want="$want mimir"
		[ "$HAVE_LOKI" -eq 1 ] && want="$want loki"
		[ "$HAVE_TEMPO" -eq 1 ] && want="$want tempo"
		want_json=$(printf '%s\n' $want | jq -Rsc 'split("\n") | map(select(. != "")) | sort')
		grafana "/api/datasources" "$ORG_ID"
		if [ "$HTTP_CODE" != 200 ]; then
			fail G2 "listing org $ORG's datasources answered $HTTP_CODE: $(snippet)"
		else
			have_json=$(jq -c '[.[].uid] | sort' <<<"$HTTP_BODY")
			problems=""
			extra=$(jq -c --argjson w "$want_json" '. - $w' <<<"$have_json")
			absent=$(jq -c --argjson h "$have_json" '. - $h' <<<"$want_json")
			[ "$(jq length <<<"$extra")" -gt 0 ] && problems="$problems; extra datasource(s) $(list "$extra") (an org reads only its tenant)"
			[ "$(jq length <<<"$absent")" -gt 0 ] && problems="$problems; missing $(list "$absent")"
			for uid in $want; do
				grafana "/api/datasources/uid/$uid" "$ORG_ID"
				if [ "$HTTP_CODE" != 200 ]; then
					problems="$problems; $uid answered $HTTP_CODE"
					continue
				fi
				hn=$(jq -r '.jsonData.httpHeaderName1 // ""' <<<"$HTTP_BODY")
				hs=$(jq -r '.secureJsonFields.httpHeaderValue1 // false' <<<"$HTTP_BODY")
				[ "$hn" = "$TENANT_HEADER" ] && [ "$hs" = true ] || problems="$problems; $uid sends header '$hn' (value set: $hs)"
				prov=$(jq -r --arg u "$uid" --argjson id "$ORG_ID" '[.datasources[]? | select(.uid == $u and (.orgId // 1) == $id) | .secureJsonData.httpHeaderValue1] | first // ""' <<<"$DS_JSON")
				[ "$prov" = "$ORG" ] || problems="$problems; $uid is provisioned with tenant '$prov'"
			done
			if [ -n "$problems" ]; then
				fail G2 "org $ORG (id $ORG_ID):${problems#;}"
			else
				pass G2 "org $ORG holds exactly $(list "$have_json"), each sending $TENANT_HEADER, provisioned as $ORG"
			fi
		fi

		# G3 — through the org's own datasources: nothing that is not the org's.
		g3=""
		g3_fail=""
		if [ "$HAVE_MIMIR" -eq 1 ]; then
			grafana "/api/datasources/proxy/uid/mimir/api/v1/query?query=$Q_NS" "$ORG_ID"
			if [ "$HTTP_CODE" = 200 ]; then
				c=$(classify "$ORG" "$(mimir_namespaces)")
				if [ "$(jq '.foreign | length' <<<"$c")" -gt 0 ]; then g3_fail="$g3_fail; mimir shows $(list "$(jq -c .foreign <<<"$c")")"; else g3="$g3 mimir:$(jq '.own|length' <<<"$c")ns"; fi
			else g3="$g3 mimir:$HTTP_CODE"; fi
		fi
		if [ "$HAVE_LOKI" -eq 1 ]; then
			grafana "/api/datasources/proxy/uid/loki/loki/api/v1/label/$NAMESPACE_LABEL/values?$LOKI_Q" "$ORG_ID"
			if [ "$HTTP_CODE" = 200 ]; then
				c=$(classify "$ORG" "$(loki_namespaces)")
				if [ "$(jq '.foreign | length' <<<"$c")" -gt 0 ]; then g3_fail="$g3_fail; loki shows $(list "$(jq -c .foreign <<<"$c")")"; else g3="$g3 loki:$(jq '.own|length' <<<"$c")ns"; fi
			else g3="$g3 loki:$HTTP_CODE"; fi
		fi
		if [ "$HAVE_TEMPO" -eq 1 ]; then
			grafana "/api/datasources/proxy/uid/tempo/api/search?q=$(uri "$Q_NOT_OWN")&start=$START&end=$NOW&limit=500&spss=1" "$ORG_ID"
			if [ "$HTTP_CODE" = 200 ]; then
				if [ "$(traces)" -gt 0 ]; then g3_fail="$g3_fail; tempo shows $(traces) trace(s) not $ORG's"; else g3="$g3 tempo:0-foreign"; fi
			else g3="$g3 tempo:$HTTP_CODE"; fi
		fi
		if [ -n "$g3_fail" ]; then
			fail G3 "reading through org $ORG's datasources:${g3_fail#;}"
		elif printf '%s' "$g3" | grep -Eq ':[0-9]{3}( |$)'; then
			skip G3 "Grafana's datasource proxy did not answer every read ($g3); G2 still proves the provisioning"
		else
			pass G3 "reading through org $ORG's datasources shows only $ORG's data:$g3"
		fi
	fi
fi

# ── configuration of the running platform ──────────────────────────────────

if [ "$HAVE_LOKI" -eq 0 ]; then
	skip C1 "Loki is not installed"
else
	cfg=$(cm_value "$LOKI_CONFIGMAP" "$LOKI_CONFIG_KEY" 2>/dev/null | yaml_get auth_enabled || true)
	mtq=$(cm_value "$LOKI_CONFIGMAP" "$LOKI_CONFIG_KEY" 2>/dev/null | yaml_get querier.multi_tenant_queries_enabled || true)
	live="?"
	if [ "$PROBE_OK" -eq 1 ]; then
		http "$LOKI_URL/config"
		[ "$HTTP_CODE" = 200 ] && live=$(printf '%s\n' "$HTTP_BODY" | yaml_get auth_enabled)
	fi
	if [ "$cfg" = true ] && [ "$mtq" = true ] && [ "$live" != false ]; then
		pass C1 "Loki auth_enabled: true (ConfigMap $LOKI_CONFIGMAP; running process: ${live:-?}), multi_tenant_queries_enabled: true"
	else
		fail C1 "Loki auth_enabled ConfigMap=${cfg:-unset} running=${live:-?}, multi_tenant_queries_enabled=${mtq:-unset}"
	fi
fi

if [ "$HAVE_TEMPO" -eq 0 ]; then
	skip C2 "Tempo is not installed"
else
	cfg=$(cm_value "$TEMPO_CONFIGMAP" "$TEMPO_CONFIG_KEY" 2>/dev/null | yaml_get multitenancy_enabled || true)
	live="?"
	if [ "$PROBE_OK" -eq 1 ]; then
		http "$TEMPO_URL/status/config"
		[ "$HTTP_CODE" = 200 ] && live=$(printf '%s\n' "$HTTP_BODY" | yaml_get multitenancy_enabled)
	fi
	if [ "$cfg" = true ] && [ "$live" != false ]; then
		pass C2 "Tempo multitenancy_enabled: true (ConfigMap $TEMPO_CONFIGMAP; running process: ${live:-?})"
	else
		fail C2 "Tempo multitenancy_enabled ConfigMap=${cfg:-unset} running=${live:-?}"
	fi
fi

if [ "$HAVE_MIMIR" -eq 0 ]; then
	skip C3 "Mimir is not installed"
else
	mcfg=$(cm_value "$MIMIR_CONFIGMAP" "$MIMIR_CONFIG_KEY" 2>/dev/null || true)
	qf=$(printf '%s\n' "$mcfg" | yaml_get tenant_federation.enabled || true)
	rf=$(printf '%s\n' "$mcfg" | yaml_get ruler.tenant_federation.enabled || true)
	if [ "$qf" = true ] && [ "$rf" = false ]; then
		pass C3 "Mimir tenant_federation.enabled: true, ruler.tenant_federation.enabled: false (ConfigMap $MIMIR_CONFIGMAP)"
	else
		fail C3 "Mimir tenant_federation.enabled=${qf:-unset} (want true), ruler.tenant_federation.enabled=${rf:-unset} (want false)"
	fi
fi

prom=$(get_obj prometheus "$PROMETHEUS_CR" || true)
if [ -z "$prom" ]; then
	skip C4 "no Prometheus $PROMETHEUS_CR in $NS"
else
	enforced=$(jq -r '.spec.enforcedNamespaceLabel // ""' <<<"$prom")
	outside=$(jq -c --arg ns "$NS" '[.spec.excludedFromEnforcement[]? | select(.namespace != $ns) | .namespace] | unique' <<<"$prom")
	if [ "$enforced" = "$NAMESPACE_LABEL" ] && [ "$(jq length <<<"$outside")" -eq 0 ]; then
		pass C4 "Prometheus enforcedNamespaceLabel: $NAMESPACE_LABEL, exempting only $NS"
	else
		fail C4 "Prometheus enforcedNamespaceLabel='$enforced', exemptions outside $NS: $(list "$outside")"
	fi
fi

want_groups=$(printf '%s\n' $PUSH_ALLOWED_GROUPS | LC_ALL=C sort | tr '\n' ' ')
c5_ok=""
c5_bad=""
for proxy in $PUSH_PROXIES; do
	d=$(get_obj deployment "$proxy" || true)
	if [ -z "$d" ]; then
		continue
	fi
	got=$(jq -r '[.spec.template.spec.containers[0].args[]? | select(startswith("--allowed-group=")) | sub("^--allowed-group="; "")] | sort | .[]' <<<"$d" | tr '\n' ' ')
	if [ "$got" = "$want_groups" ]; then c5_ok="$c5_ok $proxy"; else c5_bad="$c5_bad; $proxy admits [${got% }]"; fi
done
if [ -n "$c5_bad" ]; then
	fail C5 "push proxies must admit only [${want_groups% }]:${c5_bad#;}"
elif [ -z "$c5_ok" ]; then
	skip C5 "no push proxy ($PUSH_PROXIES) is installed"
else
	pass C5 "push proxies admit only [${want_groups% }]:$c5_ok"
fi

cnps=$(k -n "$NS" get ciliumnetworkpolicies.cilium.io -o json 2>/dev/null | jq -c '[.items[].metadata.name]' || true)
if [ -z "$cnps" ]; then
	fail C6 "cannot list CiliumNetworkPolicies in $NS: without them any pod can pick its own $TENANT_HEADER (D11)"
else
	c6_have=""
	c6_missing=""
	for pair in $TENANCY_POLICIES; do
		policy=${pair%%=*}
		svc=${pair#*=}
		exists service "$svc" || continue
		if jq -e --arg p "$policy" 'index($p) != null' >/dev/null <<<"$cnps"; then c6_have="$c6_have $policy"; else c6_missing="$c6_missing $policy"; fi
	done
	if [ -n "$c6_missing" ]; then
		fail C6 "missing CiliumNetworkPolicies:$c6_missing (present:${c6_have:- none})"
	elif [ -z "$c6_have" ]; then
		skip C6 "none of the guarded backends is installed"
	else
		pass C6 "the backends' ingress boundary exists:$c6_have"
	fi
fi

if [ "$HAVE_GRAFANA" -eq 0 ]; then
	skip C7 "Grafana is not installed"
else
	ini=$(cm_value "$GRAFANA_INI_CONFIGMAP" "$GRAFANA_INI_KEY" 2>/dev/null || true)
	strict=$(printf '%s\n' "$ini" | sed -n 's/^role_attribute_strict[[:space:]]*=[[:space:]]*//p' | head -n 1)
	orgpath=$(printf '%s\n' "$ini" | sed -n 's/^org_attribute_path[[:space:]]*=[[:space:]]*//p' | head -n 1)
	envfrom=$(get_obj deployment "$GRAFANA_DEPLOYMENT" | jq -r --arg cm "$ORG_MAPPING_CONFIGMAP" '[.spec.template.spec.containers[] | .envFrom[]? | select(.configMapRef.name == $cm)] | length' || echo 0)
	if [ "$strict" = true ] && [ "$orgpath" = groups ] && [ "${envfrom:-0}" -gt 0 ]; then
		pass C7 "Grafana role_attribute_strict = true, org_attribute_path = groups, mapping read from ConfigMap $ORG_MAPPING_CONFIGMAP"
	else
		fail C7 "Grafana role_attribute_strict='$strict' org_attribute_path='$orgpath' envFrom $ORG_MAPPING_CONFIGMAP: ${envfrom:-0}"
	fi
fi

printf '\n%d passed, %d failed, %d skipped\n' "$N_PASS" "$N_FAIL" "$N_SKIP"
[ "$N_FAIL" -eq 0 ] || exit 1
