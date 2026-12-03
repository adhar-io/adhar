# Moving a running cluster to an authenticated adhar-kafka (2026-12-02)

`manifests/kafka-cluster.yaml` now authenticates every client (SCRAM-SHA-512)
and authorises it by ACL. A **fresh** `adhar up` takes it as-is. A cluster that
already runs adhar-kafka must NOT take it in one push: the final file restricts
the old unauthenticated listener (`plain`, 9092) to PostHog's pods, and every
other client still on 9092 would lose the broker the moment Strimzi re-renders
its NetworkPolicy. The event bus is advisory and may drop events during the
switch; nothing else may break.

## Who talks to the cluster

| Client | Before | After | Reaches the cluster through |
| --- | --- | --- | --- |
| Event bridge `adhar-events` | 9092, anonymous | 9094, KafkaUser `adhar-events-bridge` | stack push (this package) |
| kafka-ui | a Service that never existed | 9094, KafkaUser `adhar-kafka-ui` (describe only) | stack push (data/kafka-ui) |
| Dapr `pubsub` in every environment | 9092, `authType: none` | 9094, the organisation's `org-<org>` | **controller release** (compositions/env) — and a sidecar restart |
| Tenant `Topic` connection Secrets | 9092, PLAINTEXT | 9094, `org-<org>` via ExternalSecret `<topic>-kafka` | controller release (compositions/topic) — and an app restart |
| PostHog (Django + ClickHouse Kafka engine) | 9092, anonymous | **unchanged**: 9092, restricted to its pods | nothing to do |

The Organisation composition (controller release) creates `org-<org>` and mints
its password into `tenant-<org>-delivery` (setup Job revision 6, which re-runs
once per organisation and keeps every existing credential).

## Order

1. **Stack push, stage 1.** Push the stack with `kafka-cluster.yaml` exactly as
   in the repository EXCEPT the `networkPolicyPeers:` block of the `plain`
   listener removed (keep everything else: the `scram` and authenticated `tls`
   listeners, `authorization`, `superUsers: [ANONYMOUS]`). 9092 then stays open
   to every pod and, as ANONYMOUS is a super user, exactly as permissive as
   before. Strimzi rolls the broker once (a single-broker cluster is unavailable
   for that minute). `users.yaml` creates the platform users; the bridge and
   kafka-ui move to 9094.
   Check: `kubectl -n adhar-system get kafka adhar-kafka` Ready, `kubectl -n
   adhar-system get kafkauser` all Ready, `adhar events tail` shows new events.
   ⚠ Before pushing, `git status -- platform/stack/` — a push carries the whole
   tree.
2. **Controller release** carrying the compositions. Every Organisation re-runs
   its setup Job (new `kafkaPassword`/`daprStatePassword` keys) and composes
   `org-<org>`; environments' `pubsub` Components move to 9094; Topic
   connection Secrets gain the SASL settings.
   Check: `kubectl -n adhar-system get kafkauser -l adhar.io/organisation` all
   Ready; `kubectl get organisation -A -o jsonpath='{..status.kafkaUser}'`.
3. **Restart what reads Kafka.** Dapr sidecars keep the Component they started
   with: `kubectl -n <env> rollout restart deploy` for every Dapr app (pods with
   `dapr.io/sidecar-injected=true`); apps that mount a Topic's connection Secret
   restart to read the new settings.
   Check nothing but PostHog is still on 9092 — the broker's per-listener
   connection count:
   `kafka_server_socket_server_metrics_connection_count{listener="PLAIN-9092"}`
   in Prometheus, or `kubectl -n adhar-system exec adhar-kafka-adhar-kafka-dual-role-0
   -- ss -tn sport = :9092` and match the peers against PostHog's pod IPs.
4. **Stack push, stage 2.** Push `kafka-cluster.yaml` as in the repository
   (the `networkPolicyPeers` restored). Strimzi updates its NetworkPolicy; no
   broker roll.

Rolling back is stage 1 again (remove the peers): 9092 opens to everyone.

## Hazards

- **Kafka 4 auto-creates topics.** With authorisation on, auto-creation needs
  `Create` on the topic: an organisation's identity has it on `<org>.` and its
  environments' prefixes only, so a Dapr app publishing in a NEW environment
  gets `TopicAuthorizationException` until the Organisation re-renders (about a
  minute: it reads the organisation's namespaces on every render). Dapr's
  `pubsub` is fatal at sidecar start, so the pod restarts and recovers.
- **Topics created before this keep their names.** An existing Dapr topic is
  `<namespace><topic>` and stays reachable (the namespace prefix is in the ACL).
  A Topic XR could not have worked before (it composed `kafka.strimzi.io/v1beta2`,
  which Strimzi 1.x does not serve, into its own namespace, which the topic
  operator does not watch); its first real topic is now `<org>.<name>`.
- **The prefix-collision denies are computed, not static.** An environment
  namespace is a topic prefix without a separator, so `shop-dev` also matches
  `shop-devices-prod`. Every organisation's KafkaUser denies every OTHER
  organisation's workload namespace that starts with one of its environments.
  A namespace created later is denied at the next render of each Organisation
  (about a minute). One shape loses access to its OWN topics: acme holds `shop`
  and `shop-dev-x`, globex holds `shop-dev` in between — acme's deny on
  `shop-dev` (needed, it starts with acme's `shop`) also covers acme's
  `shop-dev-x`, and a deny wins. Such nested names across organisations are
  refused nowhere yet; rename the environment if it happens.
- **The User Operator owns the SCRAM credentials.** Deleting a KafkaUser
  removes its credentials and ACLs on the broker; the Organisation's
  `tenant-<org>-delivery` still holds the password and a recreated KafkaUser
  takes the same one.

## PostHog — the last exception

`plain` (9092) is unauthenticated, reachable by PostHog's pods only, and its
principal ANONYMOUS is a super user. PostHog stays there because the chart's
ClickHouse operator (Altinity 0.19, pinned by `posthog/posthog` 30.46.0) writes
Kafka named collections from literal settings and cannot take a password from a
Secret, and the Kafka-engine tables consume every PostHog topic through them.
To close it (owner: application/posthog):

1. A KafkaUser `adhar-posthog` in `manifests/users.yaml` with Read/Write/
   Describe/Create on PostHog's topics (they are unprefixed; give it
   `KAFKA_PREFIX`-style prefixing or enumerate them from
   `posthog/kafka_client/topics.py` of the pinned image) and Read on its groups.
2. Django (events, web, worker, migrate, the bootstrap Job): `KAFKA_HOSTS` →
   `…:9094`, plus `KAFKA_SECURITY_PROTOCOL=SASL_PLAINTEXT`,
   `KAFKA_SASL_MECHANISM=SCRAM-SHA-512`, `KAFKA_SASL_USER=adhar-posthog`,
   `KAFKA_SASL_PASSWORD` from Secret `adhar-posthog` — as a post-render step in
   `generate-manifests.sh`, never a hand-edit of `install.yaml`.
3. ClickHouse: each named collection needs `kafka_security_protocol`,
   `kafka_sasl_mechanism`, `kafka_sasl_username` and `kafka_sasl_password`; the
   password has to come from the environment (`from_env`), which needs an
   operator newer than 0.19 (settings `valueFrom.secretKeyRef`).
4. Then delete the `plain` listener and `superUsers: [ANONYMOUS]`;
   `TestTheSharedKafkaAuthenticatesEveryClient` already fails if ANONYMOUS
   outlives the last unauthenticated listener.
