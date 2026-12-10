package adharplatform

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"

	"adhar-io/adhar/platform/events"
)

// The shared Kafka's tenancy and the per-organisation Dapr state (2026-12-02).
//
// Until then adhar-kafka had two unauthenticated listeners and no authoriser:
// any pod in any namespace could read and write any topic — another
// organisation's, and the platform's event bus. And every environment's Dapr
// state, for every organisation, lived in one passwordless Valkey keyed apart
// only by tier database and the namespace prefix Dapr puts on SOME keys (actor
// and workflow state and configuration keys carry none). These pin the fix:
// every Kafka client is a KafkaUser with ACLs of its own job, an organisation's
// identity reaches `<org>.` and its environments' Dapr topics only, and each
// organisation has its own Dapr state store with its own password, which its
// environments receive through the organisation's own store.

// k2Render renders a composition's go-templating step like renderGoTemplate,
// returning the template's `fail` as an error rather than failing the test.
func k2Render(t *testing.T, req map[string]any, parts ...string) ([]map[string]any, error) {
	t.Helper()
	var comp struct {
		Spec struct {
			Pipeline []struct {
				FunctionRef struct {
					Name string `json:"name"`
				} `json:"functionRef"`
				Input struct {
					Inline struct {
						Template string `json:"template"`
					} `json:"inline"`
				} `json:"input"`
			} `json:"pipeline"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, parts...)), &comp); err != nil {
		t.Fatalf("%s does not parse: %v", strings.Join(parts, "/"), err)
	}
	src := ""
	for _, s := range comp.Spec.Pipeline {
		if s.FunctionRef.Name == "function-go-templating" {
			src = s.Input.Inline.Template
		}
	}
	funcs := template.FuncMap{
		"getExtraResources": func(r map[string]any, name string) []any {
			for _, key := range []string{"requiredResources", "extraResources"} {
				if m, ok := r[key].(map[string]any); ok {
					if rs, ok := m[name].(map[string]any); ok {
						items, _ := rs["items"].([]any)
						return items
					}
				}
			}
			return nil
		},
	}
	tpl, err := template.New("manifests").Funcs(sprig.TxtFuncMap()).Funcs(funcs).Parse(src)
	if err != nil {
		t.Fatalf("template does not parse: %v", err)
	}
	raw, _ := json.Marshal(req)
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	var out bytes.Buffer
	if err := tpl.Execute(&out, in); err != nil {
		return nil, err
	}
	var docs []map[string]any
	for _, d := range strings.Split(out.String(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("a rendered document is not YAML: %v\n%s", err, d)
		}
		if len(m) > 0 {
			docs = append(docs, m)
		}
	}
	return docs, nil
}

// k2Items wraps objects as a required resource's items.
func k2Items(objs ...map[string]any) map[string]any {
	var items []any
	for _, o := range objs {
		items = append(items, map[string]any{"resource": o})
	}
	return map[string]any{"items": items}
}

func k2Namespace(name string, labels map[string]any) map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name, "labels": labels}}
}

var (
	k2KafkaBootstrap = map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "adhar-kafka-kafka-bootstrap", "namespace": "adhar-system"}}
	k2DaprCRD        = map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": map[string]any{"name": "components.dapr.io"}}
	// A cluster with three organisations' namespaces: acme's environments, one of
	// globex's that acme's `shop-dev` is a PREFIX of (Dapr's topics in it are
	// `shop-devices-prod<topic>`, which acme's prefix `shop-dev` would match), the
	// platform's `dev`, and acme's home namespace.
	k2Workload = []map[string]any{
		k2Namespace("acme", map[string]any{"adhar.io/organisation": "acme", "adhar.io/plane": "workload"}),
		k2Namespace("shop-dev", map[string]any{"adhar.io/organisation": "acme", "adhar.io/plane": "workload", "adhar.io/environment": "dev"}),
		k2Namespace("shop-prod", map[string]any{"adhar.io/organisation": "acme", "adhar.io/plane": "workload", "adhar.io/environment": "prod"}),
		k2Namespace("shop-devices-prod", map[string]any{"adhar.io/organisation": "globex", "adhar.io/plane": "workload", "adhar.io/environment": "prod"}),
		k2Namespace("globex", map[string]any{"adhar.io/organisation": "globex", "adhar.io/plane": "workload"}),
		k2Namespace("dev", map[string]any{"adhar.io/organisation": "adhar", "adhar.io/plane": "workload", "adhar.io/environment": "dev"}),
	}
)

// k2Organisation renders organisation `name` on a cluster running Kafka and Dapr.
func k2Organisation(t *testing.T, name string, kafka, dapr bool) []map[string]any {
	t.Helper()
	req := tenancyRequest("Organisation", name, map[string]any{"name": name})
	required := map[string]any{"workloadNamespaces": k2Items(k2Workload...)}
	if kafka {
		required["kafkaBootstrap"] = k2Items(k2KafkaBootstrap)
	}
	if dapr {
		required["daprComponentsCRD"] = k2Items(k2DaprCRD)
	}
	req["requiredResources"] = required
	docs, err := k2Render(t, req, "compositions", "organisation", "local.yaml")
	if err != nil {
		t.Fatalf("organisation %s does not render: %v", name, err)
	}
	return docs
}

type k2ACL struct {
	Type, Resource, Name, Pattern string
	Ops                           []string
}

func k2ACLs(t *testing.T, user map[string]any) []k2ACL {
	t.Helper()
	var out []k2ACL
	for _, a := range toSlice(dig(user, "spec", "authorization", "acls")) {
		m := a.(map[string]any)
		acl := k2ACL{Type: toString(m["type"]), Resource: toString(dig(m, "resource", "type")), Name: toString(dig(m, "resource", "name")),
			Pattern: toString(dig(m, "resource", "patternType")), Ops: toStrings(m["operations"])}
		if acl.Type == "" {
			acl.Type = "allow"
		}
		if acl.Pattern == "" {
			acl.Pattern = "literal"
		}
		out = append(out, acl)
	}
	return out
}

func kafkaManifestDocs(t *testing.T, file string) []map[string]any {
	t.Helper()
	return readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "data/kafka-operator/manifests", file))
}

// The broker authenticates and authorises. Every listener but one demands
// SCRAM-SHA-512; the one that does not (PostHog's, which cannot move yet) is
// reachable by PostHog's pods in adhar-system only, and the ANONYMOUS super user
// exists only while that listener does.
func TestTheSharedKafkaAuthenticatesEveryClient(t *testing.T) {
	var kafka map[string]any
	for _, d := range kafkaManifestDocs(t, "kafka-cluster.yaml") {
		if d["kind"] == "Kafka" && dig(d, "metadata", "name") == "adhar-kafka" {
			kafka = d
		}
	}
	if kafka == nil {
		t.Fatal("no Kafka adhar-kafka")
	}
	if dig(kafka, "spec", "kafka", "authorization", "type") != "simple" {
		t.Fatalf("adhar-kafka authorization is %v; without an authoriser every authenticated client may read every topic", dig(kafka, "spec", "kafka", "authorization"))
	}
	open, scram := 0, false
	for _, l := range toSlice(dig(kafka, "spec", "kafka", "listeners")) {
		m := l.(map[string]any)
		if dig(m, "authentication", "type") == "scram-sha-512" {
			if m["port"] == float64(9094) && m["tls"] == false {
				scram = true
			}
			continue
		}
		open++
		peers := toSlice(m["networkPolicyPeers"])
		if len(peers) == 0 {
			t.Errorf("listener %v (%v) authenticates nobody and admits every pod in the cluster", m["name"], m["port"])
		}
		for _, p := range peers {
			pm := p.(map[string]any)
			if pm["namespaceSelector"] != nil || pm["ipBlock"] != nil {
				t.Errorf("listener %v admits %v: an unauthenticated listener may admit pods of adhar-system only (a podSelector alone)", m["name"], pm)
			}
			labels, _ := dig(pm, "podSelector", "matchLabels").(map[string]any)
			if labels["app"] != "posthog" && labels["clickhouse.altinity.com/chi"] != "posthog" {
				t.Errorf("listener %v admits pods %v; the unauthenticated listener exists for PostHog alone", m["name"], labels)
			}
		}
	}
	if !scram {
		t.Error("adhar-kafka has no SCRAM-SHA-512 listener on 9094, the one every client and every composition dials")
	}
	supers := toStrings(dig(kafka, "spec", "kafka", "authorization", "superUsers"))
	for _, s := range supers {
		if s != "ANONYMOUS" {
			t.Errorf("super user %q: the platform's clients are KafkaUsers with ACLs (manifests/users.yaml), never super users", s)
		}
		if s == "ANONYMOUS" && open == 0 {
			t.Error("ANONYMOUS is still a super user with no unauthenticated listener left; remove it")
		}
	}
}

var k2Bootstrap = regexp.MustCompile(`(adhar-kafka|%s)-kafka-bootstrap\.adhar-system\.svc(\.cluster\.local)?:(\d+)`)

// Every Kafka client the stack and the compositions configure authenticates:
// any manifest that dials the shared cluster's bootstrap on a port must say how
// it authenticates, and only PostHog may dial the unauthenticated 9092 (which
// only its pods can reach). kafka-ui shipped pointing at a Service that never
// existed; the same scan catches a client nobody migrated.
func TestEveryKafkaClientInTheStackAuthenticates(t *testing.T) {
	// Argo Events spells the mechanism in capitals (`mechanism: SCRAM-SHA-512`).
	saslMarkers := []string{"scram-sha-512", "SCRAM-SHA-512", "SASL_PLAINTEXT", "SASL_SSL", "authType\n", "saslMechanism"}
	seen := 0
	for _, root := range []string{stackPackagesDir(t), filepath.Join(controlPlaneDir(t), "compositions")} {
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !(strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".tmpl")) {
				return nil
			}
			raw, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(filepath.Dir(root), p)
			for _, doc := range strings.Split(string(raw), "\n---") {
				var code []string
				for _, line := range strings.Split(doc, "\n") {
					if !strings.HasPrefix(strings.TrimSpace(line), "#") {
						code = append(code, line)
					}
				}
				body := strings.Join(code, "\n")
				for _, m := range k2Bootstrap.FindAllStringSubmatch(body, -1) {
					seen++
					port := m[3]
					inPostHog := strings.Contains(filepath.ToSlash(rel), "application/posthog/")
					switch {
					case port == "9092" && !inPostHog:
						t.Errorf("%s dials %s, the unauthenticated listener only PostHog's pods can reach; use :9094 with a KafkaUser", rel, m[0])
					case port == "9092":
						// PostHog: admitted by the listener's networkPolicyPeers.
					default:
						ok := false
						for _, mk := range saslMarkers {
							if strings.Contains(body, strings.TrimSuffix(mk, "\n")) {
								ok = true
							}
						}
						if !ok {
							t.Errorf("%s dials %s and configures no SASL (SCRAM-SHA-512): the broker refuses an unauthenticated client there", rel, m[0])
						}
					}
				}
			}
			return nil
		})
	}
	if seen < 4 {
		t.Fatalf("found only %d Kafka bootstrap references; the scan is not reading the stack", seen)
	}
	// kafka-ui in particular: the shared cluster, SCRAM, its own user.
	var ui map[string]any
	for _, d := range readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "data/kafka-ui/manifests/install.yaml")) {
		if d["kind"] == "Deployment" {
			ui = d
		}
	}
	env := envOf(firstContainer(t, ui))
	if !strings.HasPrefix(env["KAFKA_CLUSTERS_0_BOOTSTRAPSERVERS"], "adhar-kafka-kafka-bootstrap.") || env["KAFKA_CLUSTERS_0_PROPERTIES_SASL_MECHANISM"] != "SCRAM-SHA-512" ||
		env["KAFKA_CLUSTERS_0_PROPERTIES_SASL_JAAS_CONFIG"] != "secret:adhar-kafka-ui/sasl.jaas.config" || env["DYNAMIC_CONFIG_ENABLED"] != "false" {
		t.Errorf("kafka-ui must reach adhar-kafka as KafkaUser adhar-kafka-ui over SCRAM, with dynamic config off: %v", env)
	}
	// The bridge.
	for _, d := range kafkaManifestDocs(t, "events-bus.yaml") {
		if d["kind"] == "KafkaBridge" {
			if dig(d, "spec", "authentication", "type") != "scram-sha-512" || dig(d, "spec", "authentication", "username") != "adhar-events-bridge" ||
				dig(d, "spec", "authentication", "passwordSecret", "secretName") != "adhar-events-bridge" {
				t.Errorf("the event bridge authenticates as %v; it must be KafkaUser adhar-events-bridge over SCRAM", dig(d, "spec", "authentication"))
			}
		}
	}
}

// The platform's own users hold their own job and nothing else. The bridge
// names the event topics LITERALLY (taxonomy.go), never the prefix `adhar.`,
// which is also the platform organisation's tenant prefix; kafka-ui describes
// and never reads (its sign-on admits every user of the realm).
func TestThePlatformKafkaUsersHoldOnlyTheirOwnGrants(t *testing.T) {
	users := map[string]map[string]any{}
	for _, d := range kafkaManifestDocs(t, "users.yaml") {
		if d["kind"] == "KafkaUser" {
			users[toString(dig(d, "metadata", "name"))] = d
			if dig(d, "metadata", "labels", "strimzi.io/cluster") != "adhar-kafka" || dig(d, "metadata", "namespace") != "adhar-system" {
				t.Errorf("KafkaUser %v is not on adhar-kafka in adhar-system; the User Operator ignores it", dig(d, "metadata", "name"))
			}
		}
	}
	bridge := users["adhar-events-bridge"]
	if bridge == nil || users["adhar-kafka-ui"] == nil {
		t.Fatalf("users.yaml declares %v; want adhar-events-bridge and adhar-kafka-ui", users)
	}
	var topics, groups []string
	for _, a := range k2ACLs(t, bridge) {
		if a.Type != "allow" {
			continue
		}
		switch a.Resource {
		case "topic":
			if a.Pattern != "literal" {
				t.Errorf("the bridge holds topic %s %q; only the event topics, literally", a.Pattern, a.Name)
			}
			topics = append(topics, a.Name)
		case "group":
			// Exactly the readers' prefixes: a bare `adhar-` also covers every
			// Argo Events Sensor's group (`adhar-system-<sensor>`).
			if (a.Name != "adhar-cli-" && a.Name != "adhar-console-") || a.Pattern != "prefix" {
				t.Errorf("the bridge holds group %s %q; its readers' groups are adhar-cli-* and adhar-console-*", a.Pattern, a.Name)
			}
			groups = append(groups, a.Name)
		default:
			t.Errorf("the bridge holds %s %q", a.Resource, a.Name)
		}
		for _, op := range a.Ops {
			if op == "All" || op == "Alter" || op == "AlterConfigs" || op == "Delete" {
				t.Errorf("the bridge may %s %s %q", op, a.Resource, a.Name)
			}
		}
	}
	sort.Strings(groups)
	if got := strings.Join(groups, ","); got != "adhar-cli-,adhar-console-" {
		t.Errorf("the bridge's readers hold groups [%s]; want both adhar-cli- (the CLI) and adhar-console- (the Console), or one of them cannot read", got)
	}
	sort.Strings(topics)
	want := append([]string(nil), events.Topics...)
	sort.Strings(want)
	if strings.Join(topics, ",") != strings.Join(want, ",") {
		t.Errorf("the bridge may use topics %v; the taxonomy publishes to %v", topics, want)
	}
	for _, a := range k2ACLs(t, users["adhar-kafka-ui"]) {
		for _, op := range a.Ops {
			if op != "Describe" && op != "DescribeConfigs" {
				t.Errorf("kafka-ui may %s %s %q; it may only describe (every realm user can sign in to it)", op, a.Resource, a.Name)
			}
		}
	}
}

// An organisation's identity reaches its own `<org>.` topics and groups, its
// environments' Dapr topics, and nothing else: a longer namespace of ANOTHER
// organisation that one of its environments is a prefix of is denied, and so
// is every event-bus topic.
func TestEachOrganisationsKafkaIdentityReachesOnlyItsOwnTopics(t *testing.T) {
	docs := k2Organisation(t, "acme", true, false)
	user := composedManifest(docs, "KafkaUser", "org-acme")
	if user == nil {
		t.Fatal("the Organisation composes no KafkaUser org-acme on a cluster running adhar-kafka")
	}
	if dig(user, "metadata", "namespace") != "adhar-system" || dig(user, "metadata", "labels", "strimzi.io/cluster") != "adhar-kafka" {
		t.Errorf("KafkaUser org-acme is in %v for cluster %v; the User Operator watches adhar-system for adhar-kafka", dig(user, "metadata", "namespace"), dig(user, "metadata", "labels", "strimzi.io/cluster"))
	}
	if dig(user, "spec", "authentication", "type") != "scram-sha-512" ||
		dig(user, "spec", "authentication", "password", "valueFrom", "secretKeyRef", "name") != "tenant-acme-delivery" ||
		dig(user, "spec", "authentication", "password", "valueFrom", "secretKeyRef", "key") != "kafkaPassword" {
		t.Errorf("org-acme's password must be kafkaPassword of the organisation's own tenant-acme-delivery: %v", dig(user, "spec", "authentication"))
	}
	allowedPrefixes := map[string]map[string]bool{
		"topic":           {"acme.": true, "shop-dev": true, "shop-prod": true},
		"group":           {"acme.": true, "shop-dev.": true, "shop-prod.": true},
		"transactionalId": {"acme.": true},
	}
	got := map[string]bool{}
	denied := map[string]bool{}
	for _, a := range k2ACLs(t, user) {
		if a.Type == "deny" {
			denied[a.Pattern+":"+a.Name] = true
			continue
		}
		if a.Pattern != "prefix" || !allowedPrefixes[a.Resource][a.Name] {
			t.Errorf("org-acme is allowed %s %s %q; only acme. and its own environments' namespaces", a.Resource, a.Pattern, a.Name)
		}
		got[a.Resource+":"+a.Name] = true
		for _, op := range a.Ops {
			if op == "All" || op == "Alter" || op == "AlterConfigs" || op == "Delete" || op == "ClusterAction" {
				t.Errorf("org-acme may %s %s %q", op, a.Resource, a.Name)
			}
		}
	}
	for res, names := range allowedPrefixes {
		for n := range names {
			if !got[res+":"+n] {
				t.Errorf("org-acme lacks %s prefix %q; its Topics or its environments' Dapr pub/sub cannot work", res, n)
			}
		}
	}
	if !denied["prefix:shop-devices-prod"] {
		t.Error("globex's shop-devices-prod starts with acme's shop-dev, and org-acme is not denied it: acme reads globex's Dapr topics")
	}
	if denied["prefix:globex"] || denied["prefix:dev"] {
		t.Errorf("org-acme is denied %v; only foreign namespaces one of acme's environments is a prefix of", denied)
	}
	for _, topic := range events.Topics {
		if !denied["literal:"+topic] {
			t.Errorf("org-acme is not denied event topic %s", topic)
		}
	}

	// The platform organisation's prefix `adhar.` covers the event topics: the
	// literal denies are what keep its teams off the bus.
	adhar := composedManifest(k2Organisation(t, "adhar", true, false), "KafkaUser", "org-adhar")
	denies := map[string]bool{}
	for _, a := range k2ACLs(t, adhar) {
		if a.Type == "deny" && a.Resource == "topic" {
			for _, op := range a.Ops {
				if op == "All" {
					denies[a.Name] = true
				}
			}
		}
	}
	for _, topic := range events.Topics {
		if !denies[topic] {
			t.Errorf("org-adhar (prefix adhar.) is not denied event topic %s", topic)
		}
	}
	if st := docOfKind(docs, "Organisation"); dig(st, "status", "kafkaUser") != "org-acme" {
		t.Errorf("status.kafkaUser = %v", dig(st, "status", "kafkaUser"))
	}
	// No Kafka, no KafkaUser: an Object for a kind the cluster lacks never gets Ready.
	if composedManifest(k2Organisation(t, "acme", false, false), "KafkaUser", "org-acme") != nil {
		t.Error("the Organisation composes a KafkaUser on a cluster without adhar-kafka")
	}
}

// The setup Job mints both passwords once and keeps them: rotating either
// under running clients locks them out.
func TestTheOrganisationMintsItsKafkaAndDaprStatePasswordsOnce(t *testing.T) {
	_, job := organisationSetupJob(t, renderOrganisation(t, nil))
	script := strings.Join(toStrings(firstContainer(t, job)["args"]), "\n")
	for _, key := range []string{"kafkaPassword", "daprStatePassword"} {
		if !strings.Contains(script, "--from-literal="+key+"=") {
			t.Errorf("the setup Job does not write %s into the organisation's credential Secret", key)
		}
		if !strings.Contains(script, "(old "+key+")") {
			t.Errorf("the setup Job does not reuse an existing %s; a re-run would rotate it under running clients", key)
		}
	}
	if !strings.Contains(script, `--from-literal=kafkaUsername="$KAFKA_USER"`) || envOf(firstContainer(t, job))["KAFKA_USER"] != "org-acme" {
		t.Error("the setup Job does not publish the organisation's Kafka username org-acme")
	}
}

// A tenant Topic is `<org>.<name>`, with the organisation read from the
// namespace; another organisation's (or any foreign dotted) name, an event-bus
// name and another cluster are refused; the workload gets the organisation's
// own credential through the organisation's own store.
func TestTenantTopicsAreNamedForTheirOrganisation(t *testing.T) {
	render := func(ns, org string, params map[string]any) ([]map[string]any, error) {
		req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Topic",
			"metadata": map[string]any{"name": "orders", "namespace": ns},
			"spec":     map[string]any{"parameters": params},
		}}}}
		if org != "" {
			req["extraResources"] = map[string]any{"tenantNamespace": k2Items(k2Namespace(ns, map[string]any{"adhar.io/organisation": org}))}
		}
		return k2Render(t, req, "compositions", "topic", "local-strimzi.yaml")
	}
	wire := func(docs []map[string]any) string {
		return toString(dig(composedManifest(docs, "KafkaTopic", "orders-shop-dev"), "spec", "topicName"))
	}
	// The parameter says globex; the namespace says acme, and wins.
	docs, err := render("shop-dev", "acme", map[string]any{"organisation": "globex"})
	if err != nil {
		t.Fatal(err)
	}
	if w := wire(docs); w != "acme.orders" {
		t.Errorf("a Topic orders in acme's namespace is %q on the wire; want acme.orders", w)
	}
	kt := composedManifest(docs, "KafkaTopic", "orders-shop-dev")
	if dig(kt, "metadata", "namespace") != "adhar-system" || dig(kt, "apiVersion") != "kafka.strimzi.io/v1" {
		t.Errorf("the KafkaTopic is %v in %v; the topic operator watches adhar-system and Strimzi 1.x serves kafka.strimzi.io/v1 only", dig(kt, "apiVersion"), dig(kt, "metadata", "namespace"))
	}
	if docs, _ := render("shop-dev", "acme", map[string]any{"topicName": "acme.payments.captured"}); wire(docs) != "acme.payments.captured" {
		t.Errorf("a name already in acme's prefix is %q; it must be kept", wire(docs))
	}
	for _, bad := range []map[string]any{
		{"topicName": "globex.orders"},
		{"topicName": "payments.captured"},
		{"cluster": "other-kafka"},
	} {
		if _, err := render("shop-dev", "acme", bad); err == nil {
			t.Errorf("a tenant Topic %v is accepted; it reaches outside the organisation's prefix or cluster", bad)
		}
	}
	if _, err := render("dev", "adhar", map[string]any{"topicName": "platform"}); err == nil {
		t.Error("a Topic in the platform organisation named `platform` becomes the event topic adhar.platform and is accepted")
	}
	// Before the namespace is known (the function's first call) nothing is refused.
	if _, err := render("shop-dev", "", map[string]any{"topicName": "acme.orders"}); err != nil {
		t.Errorf("the first call, without the namespace, refused: %v", err)
	}

	docs, err = render("shop-dev", "acme", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var conn, es map[string]any
	for _, d := range docs {
		switch {
		case d["kind"] == "Secret" && dig(d, "metadata", "name") == "orders-topic":
			conn = d
		case d["kind"] == "ExternalSecret":
			es = d
		}
	}
	if conn == nil || es == nil {
		t.Fatalf("the Topic composes connection Secret %v and ExternalSecret %v", conn != nil, es != nil)
	}
	sd, _ := conn["stringData"].(map[string]any)
	if sd["securityProtocol"] != "SASL_PLAINTEXT" || sd["saslMechanism"] != "SCRAM-SHA-512" || sd["username"] != "org-acme" ||
		!strings.HasSuffix(toString(sd["bootstrapServers"]), ":9094") || sd["passwordSecret"] != dig(es, "spec", "target", "name") || sd["groupPrefix"] != "acme." {
		t.Errorf("the connection Secret must describe the organisation's SCRAM identity on 9094: %v", sd)
	}
	if dig(es, "metadata", "namespace") != "shop-dev" || dig(es, "spec", "secretStoreRef", "name") != "tenant-acme" {
		t.Errorf("the Topic's credential comes through %v into %v; want the organisation's store tenant-acme into shop-dev", dig(es, "spec", "secretStoreRef", "name"), dig(es, "metadata", "namespace"))
	}
	for _, d := range toSlice(dig(es, "spec", "data")) {
		if r := d.(map[string]any)["remoteRef"].(map[string]any); r["key"] != "tenant-acme-delivery" || r["property"] != "kafkaPassword" {
			t.Errorf("the Topic's credential reads %v; only kafkaPassword of tenant-acme-delivery", r)
		}
	}
	if !strings.Contains(toString(dig(es, "spec", "target", "template", "data", "sasl.jaas.config")), `username="org-acme" password="{{ .password }}"`) {
		t.Errorf("sasl.jaas.config = %v", dig(es, "spec", "target", "template", "data", "sasl.jaas.config"))
	}

	// The platform's own topics are named as asked and carry no organisation credential.
	pdocs, err := render("adhar-system", "", map[string]any{"topicName": "adhar.audit"})
	if err != nil {
		t.Fatal(err)
	}
	if w := toString(dig(composedManifest(pdocs, "KafkaTopic", "orders-adhar-system"), "spec", "topicName")); w != "adhar.audit" {
		t.Errorf("a platform Topic is %q on the wire; want it as asked", w)
	}
	for _, d := range pdocs {
		if d["kind"] == "ExternalSecret" {
			t.Error("a platform Topic composes an ExternalSecret; its clients bring their own KafkaUser")
		}
	}
}

// Each organisation has its own Dapr state store: its own server, password and
// network admission, and every environment of the organisation points every
// Redis component at it with that password. No environment component may
// reach the shared dapr-state, which now admits adhar-system only.
func TestEachOrganisationHasItsOwnDaprStateStore(t *testing.T) {
	docs := k2Organisation(t, "acme", false, true)
	sts := composedManifest(docs, "StatefulSet", "dapr-state-acme")
	if sts == nil {
		t.Fatal("the Organisation composes no StatefulSet dapr-state-acme on a cluster running Dapr")
	}
	if dig(sts, "metadata", "namespace") != "adhar-system" {
		t.Errorf("dapr-state-acme runs in %v; it belongs to the platform plane", dig(sts, "metadata", "namespace"))
	}
	for _, c := range toSlice(dig(sts, "spec", "template", "spec", "containers")) {
		env := envOf(c.(map[string]any))
		var pass string
		for _, v := range env {
			if strings.HasPrefix(v, "secret:") {
				pass = v
			}
		}
		if pass != "secret:tenant-acme-delivery/daprStatePassword" {
			t.Errorf("container %v takes its password from %q; want the organisation's daprStatePassword", c.(map[string]any)["name"], pass)
		}
	}
	vk := firstContainer(t, sts)
	if !strings.Contains(strings.Join(toStrings(vk["command"]), " "), `--requirepass "$VALKEY_PASSWORD"`) {
		t.Errorf("dapr-state-acme starts without requirepass: %v", vk["command"])
	}
	np := composedManifest(docs, "NetworkPolicy", "dapr-state-acme")
	raw, _ := json.Marshal(dig(np, "spec", "ingress"))
	if np == nil || !strings.Contains(string(raw), `"adhar.io/organisation":"acme"`) || strings.Contains(string(raw), "matchExpressions") || strings.Contains(string(raw), `"adhar.io/plane"`) {
		t.Errorf("dapr-state-acme admits %s; only the organisation's own namespaces (and adhar-system's Prometheus) may reach it", raw)
	}
	if st := docOfKind(docs, "Organisation"); dig(st, "status", "daprStateStore") != "dapr-state-acme.adhar-system.svc.cluster.local:6379" {
		t.Errorf("status.daprStateStore = %v", dig(st, "status", "daprStateStore"))
	}
	if composedManifest(k2Organisation(t, "acme", false, false), "StatefulSet", "dapr-state-acme") != nil {
		t.Error("the Organisation composes a Dapr state store on a cluster without Dapr")
	}

	// The environment side, for the same organisation, and for one whose name is
	// long enough to be truncated: both compositions must agree on the name.
	for _, org := range []string{"acme", strings.Repeat("a", 30) + "-" + strings.Repeat("b", 30)} {
		var svc string
		for _, m := range manifestsOfKind(k2Organisation(t, org, false, true), "Service") {
			svc = toString(dig(m, "metadata", "name"))
		}
		xr := daprEnvXR("prod", nil)
		xr["spec"].(map[string]any)["parameters"].(map[string]any)["organisation"] = org
		objs := daprEnvManifests(daprEnvRender(t, xr, daprCluster(true, false)))
		for _, res := range []string{"dapr-statestore", "dapr-lockstore", "dapr-configstore", "dapr-pubsub"} {
			md, _ := daprComponentMetadata(t, objs[res])
			if md["redisHost"] != svc+".adhar-system.svc.cluster.local:6379" {
				t.Errorf("org %s: %s points at %q; the organisation's store is Service %s", org, res, md["redisHost"], svc)
			}
			if daprSecretRef(objs[res], "redisPassword") != daprCredentials+"/statePassword" {
				t.Errorf("org %s: %s reaches the store without the organisation's password", org, res)
			}
		}
		es := objs["dapr-credentials"]
		if dig(es, "spec", "secretStoreRef", "name") != "tenant-"+org {
			t.Errorf("org %s: the environment's Dapr credentials come through %v", org, dig(es, "spec", "secretStoreRef", "name"))
		}
	}
}

// The shared dapr-state holds adhar-system's own components only and admits
// adhar-system only.
func TestTheSharedDaprStateAdmitsOnlyThePlatform(t *testing.T) {
	np := daprFind(t, daprDocs(t, "manifests/state-store.yaml"), "NetworkPolicy", "dapr-state")
	for _, r := range toSlice(dig(np, "spec", "ingress")) {
		for _, f := range toSlice(r.(map[string]any)["from"]) {
			if dig(f.(map[string]any), "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "adhar-system" {
				raw, _ := json.Marshal(f)
				t.Errorf("the shared dapr-state admits %s; it holds no tenant's data any more and must admit adhar-system only", raw)
			}
		}
	}
	// No composition points a tenant at it.
	for _, f := range []string{"env/local.yaml", "organisation/local.yaml"} {
		if strings.Contains(readConfigurationFile(t, "compositions", f), "dapr-state.adhar-system") {
			t.Errorf("compositions/%s points at the shared dapr-state", f)
		}
	}
}

// The event bridge has no authentication of its own, so who can reach it is
// who can publish as the platform and read every organisation's events.
func TestTheEventBridgeAdmitsOnlyThePlatform(t *testing.T) {
	var cnp map[string]any
	for _, d := range kafkaManifestDocs(t, "events-bus.yaml") {
		if d["kind"] == "CiliumNetworkPolicy" {
			cnp = d
		}
	}
	if cnp == nil {
		t.Fatal("events-bus.yaml declares no CiliumNetworkPolicy for the bridge")
	}
	if dig(cnp, "spec", "endpointSelector", "matchLabels", "strimzi.io/kind") != "KafkaBridge" ||
		dig(cnp, "spec", "endpointSelector", "matchLabels", "strimzi.io/cluster") != "adhar-events" {
		t.Errorf("the policy selects %v, not the adhar-events bridge pods", dig(cnp, "spec", "endpointSelector"))
	}
	okEntities := map[string]bool{"kube-apiserver": true, "host": true, "remote-node": true}
	for _, r := range toSlice(dig(cnp, "spec", "ingress")) {
		rule := r.(map[string]any)
		for _, e := range toStrings(rule["fromEntities"]) {
			if !okEntities[e] {
				t.Errorf("the bridge admits entity %q", e)
			}
		}
		for _, ep := range toSlice(rule["fromEndpoints"]) {
			if raw, _ := json.Marshal(ep); string(raw) != `{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"adhar-system"}}` {
				t.Errorf("the bridge admits endpoints %s; adhar-system only", raw)
			}
		}
		if rule["fromCIDR"] != nil || rule["fromCIDRSet"] != nil {
			t.Error("the bridge admits CIDRs")
		}
	}
}

// What reaches a tenant namespace from the Kafka and Dapr compositions reads
// only the organisation's own Secret, never a platform credential — the Kafka
// users' own Secrets included.
func TestKafkaAndDaprTenantPathsReadNoPlatformCredential(t *testing.T) {
	platform := append(append([]string(nil), platformAdminSecrets...), "adhar-events-bridge", "adhar-kafka-ui", "org-acme",
		"adhar-kafka-cluster-ca-cert", "adhar-kafka-clients-ca-cert")
	topic, err := k2Render(t, map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Topic",
			"metadata": map[string]any{"name": "orders", "namespace": "shop-dev"}, "spec": map[string]any{"parameters": map[string]any{}},
		}}},
		"extraResources": map[string]any{"tenantNamespace": k2Items(k2Namespace("shop-dev", map[string]any{"adhar.io/organisation": "acme"}))},
	}, "compositions", "topic", "local-strimzi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	xr := daprEnvXR("dev", nil)
	xr["spec"].(map[string]any)["parameters"].(map[string]any)["organisation"] = "acme"
	env := daprEnvRender(t, xr, daprCluster(true, true))
	for what, docs := range map[string][]map[string]any{"topic": topic, "environment": env} {
		n := 0
		for _, d := range docs {
			obj := d
			if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil {
				obj = m
			}
			if dig(obj, "metadata", "namespace") == "adhar-system" || obj["kind"] == "Namespace" {
				continue
			}
			n++
			raw, _ := json.Marshal(obj)
			for _, s := range platform {
				if strings.Contains(string(raw), `"name":"`+s+`"`) || strings.Contains(string(raw), `"key":"`+s+`"`) {
					t.Errorf("%s: %v %v in a tenant namespace references platform credential %s", what, obj["kind"], dig(obj, "metadata", "name"), s)
				}
			}
			for _, ref := range regexp.MustCompile(`"remoteRef":\{"key":"([^"]+)"`).FindAllStringSubmatch(string(raw), -1) {
				if ref[1] != "tenant-acme-delivery" {
					t.Errorf("%s: %v reads %s; only the organisation's tenant-acme-delivery", what, dig(obj, "metadata", "name"), ref[1])
				}
			}
		}
		if n == 0 {
			t.Fatalf("%s composed nothing into the tenant namespace; the scan would pass vacuously", what)
		}
	}
}
