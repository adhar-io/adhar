# apisix — the platform's API gateway

Apache APISIX 3.21 (chart `apisix/apisix` 3.1.0) with its bundled APISIX Ingress
Controller 2.2. It is **on in production** and wired but off in the local profile.

```
client ──TLS──▶ adhar-gateway (Cilium)            platform edge, every hostname
                   │  api.<host>                   manifests/httproute.yaml.tmpl
                   ▼
               apisix-gateway:80 ─▶ APISIX ─▶ team / platform services
                                     │  routes, upstreams, plugins in etcd
                                     ▼
                               apisix-etcd:2379    manifests/etcd.yaml

the ONE writer of routes: apisix-ingress-controller (Admin API, admin key)
  it applies ApisixRoute / ApisixPluginConfig / HTTPRoute (class `apisix`) from:
  • Git                        a team's manifests
  • adhar-kit-apisix           a service publishing itself at startup (kubernetes mode)
  • the console's API Specs    publish / unpublish a spec as an ApisixRoute
```

The controller is the single source of truth: since controller 2.0 a full sync
(every minute) overwrites anything written to the Admin API directly (upstream
`docs/en/latest/upgrade-guide.md`). So every writer, including the kit and the
console, writes Kubernetes objects. None of them needs the Admin API key.

## Decisions

| Decision | Why |
|---|---|
| **etcd (traditional) mode, not standalone** | Standalone replaces the whole config on every write, so the ingress controller, adhar-kit and the console would overwrite each other's routes. With etcd each writer owns its own objects. |
| **Own etcd StatefulSet** (`quay.io/coreos/etcd:v3.6.18`, one member) | The chart's subchart is Bitnami's, now pointing at the unmaintained, unpinned `bitnamilegacy/etcd:latest`. One member: APISIX serves from memory while etcd is away; only route *changes* wait. |
| **Beside the Cilium Gateway, not instead of it** | adhar-gateway stays the edge (TLS, every hostname). APISIX is a ClusterIP backend for `api.<host>`, so the two never compete for an address. |
| **Gateway API: controller yes, CRDs no** | The ingress controller has its own controllerName (`apisix.apache.org/apisix-ingress-controller`) and IngressClass `apisix`, so it never claims Cilium's Gateways. The Gateway API CRDs belong to the bootstrap (Cilium's version). `post-render.py` refuses to write them. |
| **No admission webhook** | The chart would generate a certificate at render time, committing its private key and replacing it on every regeneration. The controller reports invalid objects in their status instead. |
| **Admin keys from ESO** (`apisix-admin-credentials`, minted once) | `helm template` cannot keep the chart's generated keys. `post-render.py` refuses any chart-rendered Secret. |
| **Admin API fenced by network** | `apisix-admin:9180` admits adhar-system pods only (`network-policy.yaml`). The Admin API has no per-route authorisation, so the key never leaves adhar-system. |
| **Publishing is RBAC on ApisixRoute** | `adhar-apisix-route-publisher` (aggregated into `admin`/`edit`) lets a team member publish their namespace's APIs. A service publishing itself needs the same role bound to its ServiceAccount in its own namespace (`route-publisher-rbac.yaml`). |
| **Admin UI through SSO and a key-injecting proxy** | `apisix.<host>` → oauth2-proxy (`platform-admin`, `platform-engineer`) → nginx that adds `X-API-KEY` server-side → `/ui/`. Nobody pastes the gateway's key into a browser. |
| **OIDC client secret by `$env://`** | Routes reference `$env://APISIX_OIDC_CLIENT_SECRET`, so the secret is never written into etcd. |

## Authenticating an API with Keycloak

Keycloak client `apisix-api` (`manifests/keycloak-api-client.yaml`) and the plugin
config `keycloak-jwt` (`manifests/plugin-config.yaml`) are preconfigured. A team
publishes an API in Git like this:

```yaml
apiVersion: apisix.apache.org/v2
kind: ApisixRoute
metadata:
  name: orders
  namespace: shop-dev
spec:
  ingressClassName: apisix
  http:
    - name: orders
      match:
        hosts: [api.<host>]
        paths: [/shop-dev/orders/*]   # every path under /<namespace>/
      backends:
        - serviceName: orders
          servicePort: 8080
      plugin_config_name: keycloak-jwt
      plugin_config_namespace: adhar-system
      plugins:
        - name: proxy-rewrite
          enable: true
          config:
            regex_uri: ["^/shop-dev/orders/(.*)", "/$1"]
            headers:
              set:
                X-Forwarded-Prefix: /shop-dev/orders
```

It is served at `https://api.<host>/shop-dev/orders/…`.

A call without a valid Keycloak bearer token for realm `adhar` gets 401 from
APISIX. A valid call reaches the service with `Authorization`, `X-Access-Token`
and `X-Userinfo`. The service still validates the token itself
(`adhar-kit-security`'s resource server), because APISIX is not the only path
into the cluster.

A service built on adhar-kit can publish its own route instead. Add
`adhar-kit-apisix` and set `adhar.apisix.enabled=true`: it server-side applies
this same kind of ApisixRoute in its own namespace at startup, at
`/<namespace>/<application>/*` by default. Bind it the role:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: orders-apisix-publisher, namespace: shop-dev}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: adhar-apisix-route-publisher}
subjects: [{kind: ServiceAccount, name: orders, namespace: shop-dev}]
```

## Observability

| Signal | Where | Source of truth |
|---|---|---|
| Gateway metrics | ServiceMonitor `apisix` → `apisix-prometheus-metrics:9091/apisix/prometheus/metrics` | prometheus plugin, enabled globally by the GatewayProxy (`prefer_name: true`, so `route`/`service` carry names) |
| Controller metrics | ServiceMonitor `apisix-ingress-controller` → `:8080` | controller-runtime + `apisix_ingress_adc_*` |
| Dashboards | Networking → **APISIX API Gateway** (overview) and **APISIX API Routes** (drill-down by route, service, consumer, host) | generated by `dashboards.py` |
| Alerts | `alerts.yaml`: gateway/controller/etcd unavailable (kube-state-metrics), etcd unreachable, metrics down, route sync failing, 5xx ratio > 5%, p99 > 2 s, upstream unhealthy | Prometheus → Alertmanager → Console Notification Center |
| Traces | opentelemetry plugin, global, parent-based with a 10% root sample rate, OTLP/HTTP to `alloy:4318` → Tempo | collector in GatewayProxy `pluginMetadata`: APISIX 3.21 reads it from plugin METADATA, and a `plugin_attr` setting is ignored |
| Access logs | JSON on stdout → Alloy → Loki, with `trace_id`/`span_id` (opentelemetry nginx vars) and `request_id` (X-Request-Id, returned to the caller) | `values.yaml` `apisix.nginx.logs` |

Every metric name was checked against `apisix/plugins/prometheus/exporter.lua`
(3.21.0) and the controller's `pkg/metrics/metrics.go` (2.2.0). Guards:
`TestAPISIXDashboardsReadOnlyExportedSeries`, `TestAPISIXAlerts`,
`TestAPISIXIsScrapedAndTraced`.

## In the console

Design → API & Schemas → a spec → **Gateway** shows how that spec is exposed:

- the ApisixRoutes labelled `adhar.io/api-spec: <spec id>` (or, for routes
  written by hand or by `adhar-kit-apisix`, any rule whose path covers the
  spec's base path), with the controller's `Accepted` status, the gateway URL,
  the match, the backend Service (and its ApisixUpstream), the plugins (global,
  plugin config, inline) and the authentication (`adhar-system/keycloak-jwt`,
  inline openid-connect, other, or open);
- per-route traffic from `apisix_http_status` / `apisix_http_latency_bucket`
  on the route label `<namespace>_<ApisixRoute>_<rule>`;
- gateway health (data plane and controller replicas, `apisix_etcd_reachable`,
  controller sync failures);
- **Publish** / **Unpublish**: an ApisixRoute written or deleted through
  `/api/k8s` with the signed-in user's own Kubernetes access;
- the Spring Cloud Gateway services in the catalog (the
  `springboot-gateway-service` template), their routes read from
  `src/main/resources/application.yaml`, the ones serving the spec, and their
  `spring_cloud_gateway_requests_seconds` traffic.

## Operating

| | |
|---|---|
| Admin key | `adhar get secrets -p apisix` (`apisix-admin-credentials`, keys `admin` / `viewer`) |
| Admin UI | `https://apisix.<host>/` |
| Admin API | `kubectl -n adhar-system port-forward svc/apisix-admin 9180`, header `X-API-KEY` |
| Regenerate | `./generate-manifests.sh` (edit `values.yaml` or `post-render.py`, never `manifests/install.yaml`) |

Guards: `platform/controllers/adharplatform/apisix_package_test.go`.

## Not yet verified on a live cluster

Everything here is rendered and unit-guarded. Nothing has run on a cluster yet.

* That the openid-connect plugin resolves `$env://` in `client_id`, `client_secret`
  and `discovery`. APISIX's secret resolution covers plugin configuration in 3.x,
  but this was not checked against the running version. If it does not, use the
  plugin config's `secretRef: apisix-oidc` instead.
* The ApisixRoute → APISIX path end to end, including the cross-namespace
  `plugin_config_namespace: adhar-system`.
* That APISIX can reach a tenant namespace's pods. The controller programs pod
  endpoints, so an environment's ingress CiliumNetworkPolicy must admit
  `adhar-system` APISIX pods, not only the Gateway's `ingress` identity.
* That the admin UI works with the key injected server-side. It may still show
  its own "admin key" prompt once.
* Metric names are from source, not from a live scrape.

## What a team may publish

One APISIX serves every team, and anyone who can edit a namespace can write the
objects that program it. Kyverno ValidatingPolicy `adhar-tenant-api-routes`
(`manifests/tenant-api-routes.yaml`, Deny, fail-open, background reports) holds
every namespace but adhar-system to this:

| Rule | Because |
|---|---|
| Every ApisixRoute path is `/<namespace>` or under `/<namespace>/` (no `//`, `.` or `..` segments); an Ingress of class `apisix` likewise, with no `defaultBackend` and no `k8s.apisix.apache.org/use-regex` | otherwise a team takes another team's API, by path or by `priority`. APISIX paths are not regular expressions, so a route can match nothing outside its prefix; the controller's regex Ingress paths could |
| No `stream` routes, no `filter_func` | stream routes take the gateway's ports; `filter_func` is Lua run inside the gateway, a pod in adhar-system |
| Plugins (on routes, plugin configs and consumers) from an allow-list: authentication, request/response shaping, `limit-*` on the local policy only, `prometheus`, `opentelemetry` | `serverless-*`, `ext-plugin-*` and `body-transformer` run code in the gateway; `traffic-split`, `proxy-mirror`, `forward-auth`, the loggers and `limit-*` on redis send requests to an address of the route's choosing. A plugin a future APISIX adds is refused until it is reviewed |
| No `externalNodes` or `discovery` on an ApisixUpstream, no ExternalName Service as a backend | the gateway would proxy from adhar-system to any address: its own etcd (no client auth, and a write there is a route with code in it), or a platform service behind its SSO proxy |

The allow-list is the `allowedPlugins` variable of the policy. Fixtures:
`policy-tests/tenant-api-routes` (`make policy-test`).

Still open: an `openid-connect` / `authz-keycloak` `discovery` URL is the route's
choice and is fetched by the gateway (a GET parsed as OIDC metadata, not returned
to the caller). Platform routes use `adhar-system/keycloak-jwt` instead.
