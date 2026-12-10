# DurableWorker (`durableworker-local`)

A team's code-first Temporal worker or client
([design 0029 §6.5](../../../../../docs/design/0029-temporal-durable-workflows.md)).
Committed beside the app (`deploy/base/durableworker.yaml`) and promoted with it.

```yaml
apiVersion: platform.adhar.io/v1alpha1
kind: DurableWorker
metadata: {name: orders-worker, namespace: shop-dev}
spec:
  parameters:
    application: orders            # adhar.io/application of the pods
    mode: worker                   # or client (start/signal/query only; same credential)
    taskQueue: orders              # default: application
    workflowTypes:
      - {name: OrderSaga, signals: [{name: cancel}], updates: [{name: approveRefund}]}
```

No namespace parameter: it acts on its own namespace, which must carry
`adhar.io/temporal-namespace` (set only by the Project composition). The name
`interpreter` (and any `interp*`) is reserved; names are DNS labels ≤ 50.

| Composed (beside the XR) | |
|---|---|
| Password + ExternalSecret `temporal-w-<name>` | the client secret, minted once here — never through `tenant-<org>` (INV-T6) |
| ConfigMap `<name>-temporal` | `envFrom` it: `ADHAR_TEMPORAL_{ADDRESS,NAMESPACE,TASK_QUEUE,TLS,TLS_SERVER_NAME,CA_FILE,OIDC_ISSUER,OIDC_TOKEN_URL,OIDC_CLIENT_ID,OIDC_CLIENT_SECRET_FILE,OIDC_SERVICE_ACCOUNT,OIDC_CLIENT_ASSERTION_FILE,OIDC_CLIENT_ASSERTION_AUDIENCE,MODE}`. Mount ConfigMap `adhar-temporal-ca` at `/etc/adhar/temporal-ca` and Secret `temporal-w-<name>` at `/etc/adhar/temporal-client` |
| ServiceAccount `temporal-w-<name>` | the worker's workload identity (T6-15), `automountServiceAccountToken: false`. Run the pods as it and mount a projected token (below) |
| Role/RoleBinding `temporal-w-<name>-keycloak-read` | the keycloak reconciler may `get` exactly that Secret |
| PodMonitor / PrometheusRule `<name>-temporal` | port `metrics`; `namespace` → `temporal_namespace` (F-13); worker down, task failures |
| CiliumNetworkPolicy `<name>-temporal` | ALLOW-only (`enableDefaultDeny.egress: false`): adds the frontend and Keycloak, never default-denies the app |
| Object → ConfigMap `temporal-req-<h>-w-<hash8(name)>` (adhar-system) | the request: the keycloak reconciler creates client `temporal-w-<ns>-<name>` (secret) and, for `serviceAccount: temporal-w-<name>`, client `temporal-w-<ns>.<name>` (federated-jwt, bound to `system:serviceaccount:<ns>:temporal-w-<name>`), both with `["<ns>:write"]` only — never `<ns>.adhar` (D-36) — and only where `<ns>` has a namespace request |

**Workload identity (T6-15).** A worker that runs as ServiceAccount
`temporal-w-<name>` and mounts a projected token at
`/var/run/secrets/adhar/keycloak/token` authenticates to Keycloak with that
token (jwt-bearer `client_assertion`, no client id, no secret) — the kit's
supplier tries it first and falls back to the secret client while the
ServiceAccount client is not registered yet:

```yaml
spec:
  serviceAccountName: temporal-w-orders-worker
  volumes:
    - name: keycloak-token
      projected:
        sources:
          - serviceAccountToken:
              audience: <ADHAR_TEMPORAL_OIDC_CLIENT_ASSERTION_AUDIENCE>   # the realm issuer
              expirationSeconds: 600
              path: token
  # container: volumeMounts: [{name: keycloak-token, mountPath: /var/run/secrets/adhar/keycloak, readOnly: true}]
```

The audience is the realm's PUBLIC issuer (Keycloak checks the assertion's
`aud` against its own issuer), read from ConfigMap `adhar-system/keycloak-realm`
(keycloak package `internal-tls.yaml`). The composition cannot mount the volume
itself: it does not own the app's Deployment. The secret client stays until an
XRD field retires it.

`status.catalog` is the declared catalogue (D-32) the console and canvas read.
Guards: `temporal_controlplane_test.go` (`TestDurableWorkerNeverGrantsTheCanvasNamespace`,
`TestTemporalWorkerCredentialsAreNamespaceLocal`), `temporal_identity_hardening_test.go`
(`TestDurableWorkerHasItsOwnWorkloadIdentity`).
