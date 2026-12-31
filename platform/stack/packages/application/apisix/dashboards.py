#!/usr/bin/env python3
"""Generates the APISIX Grafana dashboards (manifests/dashboard-*.yaml).

Run from anywhere: python3 platform/stack/packages/application/apisix/dashboards.py
Edit THIS file, never the generated ConfigMaps.

Every series is one the platform actually publishes, checked against the source:
  APISIX 3.21.0 apisix/plugins/prometheus/exporter.lua
    apisix_http_status{code,route,matched_uri,matched_host,service,consumer,node,…}  counter
    apisix_http_latency_{bucket,sum,count}{type=request|upstream|apisix,route,service,consumer,node,…}  ms
    apisix_bandwidth{type=ingress|egress,route,service,consumer,node,…}  counter, bytes
    apisix_nginx_http_current_connections{state}  gauge
    apisix_http_requests_total  gauge
    apisix_etcd_reachable, apisix_node_info{hostname,version}, apisix_upstream_status{name,ip,port}
    apisix_shared_dict_capacity_bytes / apisix_shared_dict_free_space_bytes{name}
  apisix-ingress-controller 2.2.0 pkg/metrics/metrics.go
    apisix_ingress_adc_sync_total{config_name,resource_type,status=success|failure}
    apisix_ingress_adc_sync_duration_seconds_bucket, apisix_ingress_adc_execution_errors_total{error_type}
    apisix_ingress_status_update_queue_length
  kube-state-metrics / cAdvisor: kube_deployment_status_replicas_available,
    kube_statefulset_status_replicas_ready, container_cpu_usage_seconds_total,
    container_memory_working_set_bytes
TestAPISIXDashboardsReadOnlyExportedSeries holds the dashboards to this list.
`route` and `service` carry the route/service NAME (prefer_name: true on the
global prometheus plugin, values.yaml).
"""
import json
import os

HERE = os.path.dirname(os.path.abspath(__file__))
DS = {"type": "prometheus", "uid": "$datasource"}


class Builder:
    def __init__(self):
        self.panels = []
        self.next_id = 0
        self.y = 0

    def _id(self):
        self.next_id += 1
        return self.next_id

    def row(self, title):
        self.panels.append({"id": self._id(), "type": "row", "title": title, "collapsed": False,
                            "gridPos": {"x": 0, "y": self.y, "w": 24, "h": 1}, "panels": []})
        self.y += 1

    def panels_row(self, specs, h=8):
        """specs: list of (title, [(expr, legend)], width, unit, kind)."""
        x = 0
        for title, exprs, w, unit, kind in specs:
            p = {"id": self._id(), "type": kind, "title": title, "datasource": DS,
                 "gridPos": {"x": x, "y": self.y, "w": w, "h": h},
                 "fieldConfig": {"defaults": {"unit": unit}, "overrides": []},
                 "targets": [{"datasource": DS, "refId": chr(65 + i), "expr": e, "legendFormat": l}
                             for i, (e, l) in enumerate(exprs)]}
            if kind == "stat":
                p["options"] = {"reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "value"}
            if kind == "table":
                for t in p["targets"]:
                    t["format"] = "table"
                    t["instant"] = True
            x += w
            self.panels.append(p)
        self.y += h


def datasource_var():
    return {"name": "datasource", "type": "datasource", "query": "prometheus",
            "current": {"text": "Prometheus", "value": "Prometheus"}, "hide": 0, "refresh": 1}


def label_var(name, label, metric="apisix_http_status", depends=""):
    q = f"label_values({metric}{depends}, {label})"
    return {"name": name, "label": label, "type": "query", "datasource": DS,
            "query": {"query": q, "refId": name}, "definition": q,
            "includeAll": True, "multi": True, "allValue": ".*",
            "current": {"text": "All", "value": "$__all"}, "refresh": 2, "sort": 1}


def dashboard(title, uid, tags, variables, panels, links):
    return {"title": title, "uid": uid, "tags": tags, "schemaVersion": 39, "version": 1,
            "editable": True, "refresh": "30s", "time": {"from": "now-1h", "to": "now"},
            "annotations": {"list": []}, "links": links,
            "templating": {"list": [datasource_var()] + variables}, "panels": panels}


SEL = 'route=~"$route", service=~"$service", consumer=~"$consumer"'
RATE = "[$__rate_interval]"


def q(quantile, by="le", typ="request", sel=SEL):
    return (f"histogram_quantile({quantile}, sum by ({by}) "
            f"(rate(apisix_http_latency_bucket{{type=\"{typ}\", {sel}}}{RATE})))")


def overview():
    b = Builder()
    b.row("Health")
    b.panels_row([
        ("Requests / s", [(f"sum(rate(apisix_http_status{{{SEL}}}{RATE}))", "")], 4, "reqps", "stat"),
        ("4xx ratio", [(f'sum(rate(apisix_http_status{{code=~"4..", {SEL}}}{RATE})) / clamp_min(sum(rate(apisix_http_status{{{SEL}}}{RATE})), 1e-9)', "")], 4, "percentunit", "stat"),
        ("5xx ratio", [(f'sum(rate(apisix_http_status{{code=~"5..", {SEL}}}{RATE})) / clamp_min(sum(rate(apisix_http_status{{{SEL}}}{RATE})), 1e-9)', "")], 4, "percentunit", "stat"),
        ("p95 latency", [(q(0.95), "")], 4, "ms", "stat"),
        ("etcd reachable (all pods)", [("min(apisix_etcd_reachable)", "")], 4, "bool", "stat"),
        ("Gateway pods ready", [('sum(kube_deployment_status_replicas_available{namespace="adhar-system", deployment="apisix"})', "")], 4, "short", "stat"),
    ], h=4)
    b.row("Traffic")
    b.panels_row([
        ("Requests by status code", [(f"sum by (code) (rate(apisix_http_status{{{SEL}}}{RATE}))", "{{code}}")], 12, "reqps", "timeseries"),
        ("Requests by route (top 10)", [(f"topk(10, sum by (route) (rate(apisix_http_status{{{SEL}}}{RATE})))", "{{route}}")], 12, "reqps", "timeseries"),
    ])
    b.panels_row([
        ("Requests by service (top 10)", [(f"topk(10, sum by (service) (rate(apisix_http_status{{{SEL}}}{RATE})))", "{{service}}")], 12, "reqps", "timeseries"),
        ("Requests by consumer (top 10)", [(f"topk(10, sum by (consumer) (rate(apisix_http_status{{{SEL}}}{RATE})))", "{{consumer}}")], 12, "reqps", "timeseries"),
    ])
    b.row("Latency")
    b.panels_row([
        ("Request latency p50 / p95 / p99", [(q(0.50), "p50"), (q(0.95), "p95"), (q(0.99), "p99")], 8, "ms", "timeseries"),
        ("p95: upstream vs APISIX", [(q(0.95, typ="upstream"), "upstream"), (q(0.95, typ="apisix"), "apisix")], 8, "ms", "timeseries"),
        ("p99 by route (top 10)", [(f"topk(10, {q(0.99, by='le, route')})", "{{route}}")], 8, "ms", "timeseries"),
    ])
    b.row("Bandwidth and connections")
    b.panels_row([
        ("Bandwidth", [(f"sum by (type) (rate(apisix_bandwidth{{{SEL}}}{RATE}))", "{{type}}")], 8, "Bps", "timeseries"),
        ("Connections", [("sum by (state) (apisix_nginx_http_current_connections)", "{{state}}")], 8, "short", "timeseries"),
        ("Upstream health (1 = healthy; health-checked upstreams only)", [("min by (name, ip, port) (apisix_upstream_status)", "{{name}} {{ip}}:{{port}}")], 8, "short", "timeseries"),
    ])
    b.row("Control plane")
    b.panels_row([
        ("Route syncs by result", [("sum by (status) (rate(apisix_ingress_adc_sync_total[$__rate_interval]))", "{{status}}")], 6, "ops", "timeseries"),
        ("Route sync p95", [("histogram_quantile(0.95, sum by (le) (rate(apisix_ingress_adc_sync_duration_seconds_bucket[$__rate_interval])))", "p95")], 6, "s", "timeseries"),
        ("Sync errors by type", [("sum by (error_type) (increase(apisix_ingress_adc_execution_errors_total[$__range]))", "{{error_type}}")], 6, "short", "timeseries"),
        ("etcd member ready", [('sum(kube_statefulset_status_replicas_ready{namespace="adhar-system", statefulset="apisix-etcd"})', "")], 6, "short", "stat"),
    ])
    b.row("Resources")
    b.panels_row([
        ("CPU", [('sum by (pod) (rate(container_cpu_usage_seconds_total{namespace="adhar-system", pod=~"apisix-.*", container!=""}[$__rate_interval]))', "{{pod}}")], 8, "cores", "timeseries"),
        ("Memory (working set)", [('sum by (pod) (container_memory_working_set_bytes{namespace="adhar-system", pod=~"apisix-.*", container!=""})', "{{pod}}")], 8, "bytes", "timeseries"),
        ("Shared dict free space", [("min by (name) (apisix_shared_dict_free_space_bytes / apisix_shared_dict_capacity_bytes)", "{{name}}")], 8, "percentunit", "timeseries"),
    ])
    variables = [label_var("route", "route"), label_var("service", "service"), label_var("consumer", "consumer")]
    links = [{"title": "APISIX API Routes", "type": "link", "url": "/d/apisix-routes", "keepTime": True, "includeVars": True}]
    return dashboard("APISIX API Gateway", "apisix-gateway", ["apisix", "networking"], variables, b.panels, links)


def routes():
    b = Builder()
    sel = 'route=~"$route", service=~"$service", consumer=~"$consumer", matched_host=~"$host"'
    lat_sel = 'route=~"$route", service=~"$service", consumer=~"$consumer"'
    b.row("Selected routes")
    b.panels_row([
        ("Requests / s", [(f"sum(rate(apisix_http_status{{{sel}}}{RATE}))", "")], 6, "reqps", "stat"),
        ("Success ratio (non-5xx)", [(f'1 - sum(rate(apisix_http_status{{code=~"5..", {sel}}}{RATE})) / clamp_min(sum(rate(apisix_http_status{{{sel}}}{RATE})), 1e-9)', "")], 6, "percentunit", "stat"),
        ("p99 latency", [(q(0.99, sel=lat_sel), "")], 6, "ms", "stat"),
        ("Auth refusals / s (401 + 403)", [(f'sum(rate(apisix_http_status{{code=~"401|403", {sel}}}{RATE}))', "")], 6, "reqps", "stat"),
    ], h=4)
    b.row("Per route")
    b.panels_row([
        ("Requests by route and code", [(f"sum by (route, code) (rate(apisix_http_status{{{sel}}}{RATE}))", "{{route}} {{code}}")], 12, "reqps", "timeseries"),
        ("5xx ratio by route", [(f'sum by (route) (rate(apisix_http_status{{code=~"5..", {sel}}}{RATE})) / clamp_min(sum by (route) (rate(apisix_http_status{{{sel}}}{RATE})), 1e-9)', "{{route}}")], 12, "percentunit", "timeseries"),
    ])
    b.panels_row([
        ("p50 / p95 / p99 by route", [(q(0.50, by="le, route", sel=lat_sel), "{{route}} p50"), (q(0.95, by="le, route", sel=lat_sel), "{{route}} p95"), (q(0.99, by="le, route", sel=lat_sel), "{{route}} p99")], 12, "ms", "timeseries"),
        ("p95 upstream vs APISIX by route", [(q(0.95, by="le, route", typ="upstream", sel=lat_sel), "{{route}} upstream"), (q(0.95, by="le, route", typ="apisix", sel=lat_sel), "{{route}} apisix")], 12, "ms", "timeseries"),
    ])
    b.row("Consumers and upstream nodes")
    b.panels_row([
        ("Requests by consumer", [(f"sum by (consumer) (rate(apisix_http_status{{{sel}}}{RATE}))", "{{consumer}}")], 8, "reqps", "timeseries"),
        ("Errors by consumer (4xx + 5xx)", [(f'sum by (consumer, code) (rate(apisix_http_status{{code=~"[45]..", {sel}}}{RATE}))', "{{consumer}} {{code}}")], 8, "reqps", "timeseries"),
        ("Requests by upstream node", [(f"sum by (node) (rate(apisix_http_status{{{sel}}}{RATE}))", "{{node}}")], 8, "reqps", "timeseries"),
    ])
    b.panels_row([
        ("Bandwidth by route", [(f"sum by (route, type) (rate(apisix_bandwidth{{{lat_sel}}}{RATE}))", "{{route}} {{type}}")], 12, "Bps", "timeseries"),
        ("Matched hosts and URIs (requests in range)", [(f"sort_desc(sum by (route, matched_host, matched_uri, code) (increase(apisix_http_status{{{sel}}}[$__range])))", "")], 12, "short", "table"),
    ])
    variables = [label_var("route", "route"), label_var("service", "service"),
                 label_var("consumer", "consumer"), label_var("host", "matched_host")]
    links = [{"title": "APISIX API Gateway", "type": "link", "url": "/d/apisix-gateway", "keepTime": True, "includeVars": True}]
    return dashboard("APISIX API Routes", "apisix-routes", ["apisix", "networking"], variables, b.panels, links)


HEADER = """# GENERATED by dashboards.py in this package; edit that, then run it.
# {about}
# Auto-loaded by the Grafana sidecar (grafana_dashboard label), filed under
# Networking with the edge's own dashboards; fed by the ServiceMonitors the
# chart renders (apisix-prometheus-metrics:9091, apisix-ingress-controller:8080).
apiVersion: v1
kind: ConfigMap
metadata:
  name: {name}
  namespace: adhar-system
  labels:
    grafana_dashboard: "1"
    app.kubernetes.io/part-of: adhar-observability
  annotations:
    grafana_folder: "Networking"
data:
  {key}: |
"""


def write(filename, name, key, about, dash):
    body = json.dumps(dash, indent=2)
    text = HEADER.format(about=about, name=name, key=key) + "\n".join("    " + line for line in body.splitlines()) + "\n"
    with open(os.path.join(HERE, "manifests", filename), "w") as f:
        f.write(text)


if __name__ == "__main__":
    write("dashboard-gateway.yaml", "adhar-dashboard-apisix-gateway", "apisix-gateway.json",
          "Overview: traffic, errors, latency per route/service/consumer, bandwidth, upstream health, control plane, resources.",
          overview())
    write("dashboard-routes.yaml", "adhar-dashboard-apisix-routes", "apisix-routes.json",
          "Drill-down by route, service, consumer and host.", routes())
