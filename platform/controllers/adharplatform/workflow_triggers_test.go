package adharplatform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"

	"adhar-io/adhar/platform/events"
)

// The platform-event relay (docs/design/0026 §7.3, W4-1): EventSource
// adhar-platform-bus reads the subscribable event topics onto the Argo Events
// bus, and Sensor adhar-workflow-relay hands each event to argo-server in the
// namespace the event concerns.

func triggersDocs(t *testing.T, file string) []map[string]any {
	t.Helper()
	return readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "application/argo-workflows/manifests/triggers", file))
}

func onlyKind(t *testing.T, docs []map[string]any, kind string) map[string]any {
	t.Helper()
	var found map[string]any
	for _, d := range docs {
		if d["kind"] == kind {
			if found != nil {
				t.Fatalf("more than one %s", kind)
			}
			found = d
		}
	}
	if found == nil {
		t.Fatalf("no %s", kind)
	}
	return found
}

// One trigger per dependency, each forwarding its own dependency's event the
// same way: a trigger that read another dependency's data, or one that lost the
// bearer or the event-id header, would fail for one domain only.
func TestTheRelayForwardsEveryTopicTheSameWay(t *testing.T) {
	es := onlyKind(t, triggersDocs(t, "eventsource.yaml"), "EventSource")
	sensor := onlyKind(t, triggersDocs(t, "sensor.yaml"), "Sensor")

	sources, _ := dig(es, "spec", "kafka").(map[string]any)
	deps := map[string]bool{}
	for _, d := range asList(dig(sensor, "spec", "dependencies")) {
		dep := d.(map[string]any)
		name := toString(dep["name"])
		if dep["eventSourceName"] != "adhar-platform-bus" || dep["eventName"] != name {
			t.Errorf("dependency %s reads %v/%v; want adhar-platform-bus/%s", name, dep["eventSourceName"], dep["eventName"], name)
		}
		if sources[name] == nil {
			t.Errorf("dependency %s has no EventSource source", name)
		}
		deps[name] = true
	}
	if len(deps) != len(sources) || len(deps) == 0 {
		t.Errorf("the Sensor depends on %v; the EventSource reads %d topics", deps, len(sources))
	}
	for name, s := range sources {
		src := s.(map[string]any)
		if src["topic"] != "adhar."+name || src["jsonBody"] != true ||
			dig(src, "consumerGroup", "groupName") != "_adhar-workflow-relay."+name || dig(src, "consumerGroup", "oldest") != false ||
			dig(src, "sasl", "mechanism") != "SCRAM-SHA-512" || dig(src, "sasl", "passwordSecret", "name") != "adhar-workflow-relay-kafka" ||
			!strings.HasSuffix(toString(src["url"]), ":9094") {
			t.Errorf("source %s: %v", name, src)
		}
	}

	var canonical string
	seen := map[string]bool{}
	for _, tr := range asList(dig(sensor, "spec", "triggers")) {
		trig := tr.(map[string]any)
		dep := toString(dig(trig, "template", "conditions"))
		if !deps[dep] || seen[dep] {
			t.Errorf("trigger %v is conditioned on %q; one trigger per dependency", dig(trig, "template", "name"), dep)
			continue
		}
		seen[dep] = true
		http, _ := dig(trig, "template", "http").(map[string]any)
		if http == nil {
			t.Fatalf("trigger for %s is not an HTTP trigger", dep)
		}
		if dig(http, "secureHeaders") == nil || toString(dig(asList(http["secureHeaders"])[0].(map[string]any), "valueFrom", "secretKeyRef", "name")) != "adhar-workflow-relay-bearer" {
			t.Errorf("trigger for %s does not authenticate as the relay: %v", dep, http["secureHeaders"])
		}
		b, _ := json.Marshal(trig)
		norm := strings.ReplaceAll(string(b), `"`+dep+`"`, `"DEP"`)
		norm = strings.ReplaceAll(norm, `"forward-`+dep+`"`, `"forward-DEP"`)
		if canonical == "" {
			canonical = norm
		} else if norm != canonical {
			t.Errorf("trigger for %s differs from the others:\n%s\nvs\n%s", dep, norm, canonical)
		}
	}
	if len(seen) != len(deps) {
		t.Errorf("triggers cover %v; dependencies %v", seen, deps)
	}
	for _, want := range []string{`"dest":"X-Adhar-Event-Id"`, `"dataKey":"body.id"`, `{"dest":"","src":{"dataKey":"body","dependencyName":"DEP"}}`, `"dest":"url"`, `"allow":[200]`} {
		if !strings.Contains(canonical, want) {
			t.Errorf("the relay trigger lacks %s:\n%s", want, canonical)
		}
	}
}

// The URL template is the tenant boundary: an event reaches the bindings of the
// project it names and nowhere else, and nothing in an event can steer the path
// outside a namespace's event endpoint.
func TestTheRelayRoutesEachEventToItsOwnProject(t *testing.T) {
	sensor := onlyKind(t, triggersDocs(t, "sensor.yaml"), "Sensor")
	trig := asList(dig(sensor, "spec", "triggers"))[0].(map[string]any)
	var tmpl string
	for _, p := range asList(dig(trig, "template", "http", "parameters")) {
		pm := p.(map[string]any)
		if pm["dest"] == "url" {
			tmpl = toString(dig(pm, "src", "dataTemplate"))
		}
	}
	if tmpl == "" {
		t.Fatal("the relay trigger sets no URL per event")
	}
	tpl, err := template.New("url").Funcs(sprig.TxtFuncMap()).Parse(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	const base = "http://argo-server.adhar-system.svc.cluster.local:2746/api/v1/events/"
	cases := []struct {
		name string
		data string
		ns   string
	}{
		{"a project's event", `{"body":{"type":"io.adhar.delivery.package.synced","adharproject":"shop"}}`, "shop"},
		{"no project", `{"body":{"type":"io.adhar.platform.component.ready"}}`, "adhar-system"},
		{"path traversal", `{"body":{"adharproject":"../kube-system"}}`, "adhar-system"},
		{"a second segment", `{"body":{"adharproject":"shop/x"}}`, "adhar-system"},
		{"capitals", `{"body":{"adharproject":"Shop"}}`, "adhar-system"},
		{"a query string", `{"body":{"adharproject":"shop?x=1"}}`, "adhar-system"},
		{"not a string", `{"body":{"adharproject":42}}`, "adhar-system"},
		{"a body that is not JSON", `{"body":"plain text"}`, "adhar-system"},
	}
	for _, c := range cases {
		var input any
		if err := json.Unmarshal([]byte(c.data), &input); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := tpl.Execute(&out, map[string]any{"Input": input}); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if want := base + c.ns + "/adhar-bus"; out.String() != want {
			t.Errorf("%s: the relay posts to %s; want %s", c.name, out.String(), want)
		}
	}
}

// The relay reads only what it relays, every relayed topic is a declared event
// topic, and its argo-server identity can do nothing but dispatch an event.
func TestTheRelayHoldsOnlyWhatItNeeds(t *testing.T) {
	es := onlyKind(t, triggersDocs(t, "eventsource.yaml"), "EventSource")
	var relayed []string
	for name := range dig(es, "spec", "kafka").(map[string]any) {
		relayed = append(relayed, "adhar."+name)
	}
	sort.Strings(relayed)
	declared := map[string]bool{}
	for _, tp := range events.Topics {
		declared[tp] = true
	}
	for _, tp := range relayed {
		if !declared[tp] {
			t.Errorf("the relay reads %s, which platform/events does not publish to", tp)
		}
	}
	var user map[string]any
	for _, d := range kafkaManifestDocs(t, "users.yaml") {
		if d["kind"] == "KafkaUser" && dig(d, "metadata", "name") == "adhar-workflow-relay" {
			user = d
		}
	}
	if user == nil {
		t.Fatal("users.yaml declares no KafkaUser adhar-workflow-relay")
	}
	var topics []string
	for _, a := range k2ACLs(t, user) {
		for _, op := range a.Ops {
			if op != "Read" && op != "Describe" {
				t.Errorf("the relay may %s %s %q; it only reads", op, a.Resource, a.Name)
			}
		}
		switch {
		case a.Resource == "topic" && a.Pattern == "literal":
			topics = append(topics, a.Name)
		case a.Resource == "group" && a.Pattern == "prefix" && a.Name == "_adhar-workflow-relay.":
		default:
			t.Errorf("the relay holds %s %s %q", a.Resource, a.Pattern, a.Name)
		}
	}
	sort.Strings(topics)
	if strings.Join(topics, ",") != strings.Join(relayed, ",") {
		t.Errorf("the relay may read %v; it relays %v", topics, relayed)
	}

	for _, d := range triggersDocs(t, "rbac.yaml") {
		if d["kind"] != "ClusterRole" {
			continue
		}
		got := map[string]bool{}
		for _, r := range asList(d["rules"]) {
			rm := r.(map[string]any)
			for _, g := range toStrings(rm["apiGroups"]) {
				for _, res := range toStrings(rm["resources"]) {
					for _, v := range toStrings(rm["verbs"]) {
						got[g+"/"+res+":"+v] = true
					}
				}
			}
		}
		want := map[string]bool{
			"argoproj.io/workfloweventbindings:list":   true,
			"argoproj.io/workflowtemplates:get":        true,
			"argoproj.io/clusterworkflowtemplates:get": true,
			"argoproj.io/workflows:create":             true,
		}
		for k := range got {
			if !want[k] {
				t.Errorf("ClusterRole %v grants %s; argo-server's event dispatch needs only %v", dig(d, "metadata", "name"), k, want)
			}
		}
		for k := range want {
			if !got[k] {
				t.Errorf("ClusterRole %v lacks %s, which argo-server's event dispatch uses as the caller", dig(d, "metadata", "name"), k)
			}
		}
	}
}

// Every Sensor on the platform bus holds its own Kafka grants and has its own
// topics declared: without the group or the transactionalId prefix it cannot
// commit, and without its topics it exits.
func TestEverySensorOnTheBusHoldsItsOwnKafkaGrants(t *testing.T) {
	var busUser map[string]any
	for _, d := range kafkaManifestDocs(t, "users.yaml") {
		if d["kind"] == "KafkaUser" && dig(d, "metadata", "name") == "adhar-argo-events" {
			busUser = d
		}
	}
	if busUser == nil {
		t.Fatal("users.yaml declares no KafkaUser adhar-argo-events (the bus identity)")
	}
	grants := map[string]bool{}
	for _, a := range k2ACLs(t, busUser) {
		grants[a.Resource+":"+a.Pattern+":"+a.Name] = true
		if a.Resource == "topic" && !strings.HasPrefix(a.Name, "_") {
			t.Errorf("the bus may use topic %q; bus topics start with `_`, which no tenant prefix can match", a.Name)
		}
	}
	var bus map[string]any
	for _, d := range readYAMLDocs(t, filepath.Join(stackPackagesDir(t), "application/argo-events/manifests/eventbus.yaml")) {
		if d["kind"] == "EventBus" {
			bus = d
		}
	}
	busTopic := toString(dig(bus, "spec", "kafka", "topic"))
	if busTopic != "_adhar-argo-events" || dig(bus, "spec", "kafka", "sasl", "mechanism") != "SCRAM-SHA-512" {
		t.Fatalf("EventBus default: %v", dig(bus, "spec", "kafka"))
	}
	if !grants["topic:literal:"+busTopic] || !grants["topic:prefix:"+busTopic+"-"] {
		t.Errorf("the bus identity cannot use %s and its Sensors' topics: %v", busTopic, grants)
	}

	declared := map[string]bool{}
	sensors := map[string]bool{}
	_ = filepath.WalkDir(stackPackagesDir(t), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return nil
		}
		for _, doc := range yamlDocs(t, p) {
			switch doc["kind"] {
			case "KafkaTopic":
				name := toString(dig(doc, "spec", "topicName"))
				if name == "" {
					name = toString(dig(doc, "metadata", "name"))
				}
				declared[name] = true
			case "Sensor":
				if dig(doc, "metadata", "namespace") == "adhar-system" {
					sensors[toString(dig(doc, "metadata", "name"))] = true
				}
			}
		}
		return nil
	})
	if !sensors["adhar-workflow-relay"] {
		t.Fatal("found no Sensor adhar-workflow-relay in the stack")
	}
	for s := range sensors {
		if !grants["group:literal:adhar-system-"+s] {
			t.Errorf("Sensor %s consumes as group adhar-system-%s, which the bus identity does not hold", s, s)
		}
		if !grants["transactionalId:prefix:"+s+"-sensor-"] {
			t.Errorf("Sensor %s commits as transactionalId %s-sensor-…, which the bus identity does not hold", s, s)
		}
		for _, suffix := range []string{"trigger", "action"} {
			if name := busTopic + "-" + s + "-" + suffix; !declared[name] {
				t.Errorf("Sensor %s needs topic %s, which no KafkaTopic declares", s, name)
			}
		}
	}
	if !declared[busTopic] {
		t.Errorf("no KafkaTopic declares the bus topic %s", busTopic)
	}
}

// The relay runs only where its bus does.
func TestTheRelayIsOnOnlyWhereItsBusIs(t *testing.T) {
	for _, appset := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		enabled := map[string]string{}
		var relay *appSetElement
		for _, e := range loadAppSetElements(t, appset) {
			e := e
			enabled[e.Name] = e.Enabled
			if e.Name == "argo-workflows-triggers" {
				relay = &e
			}
		}
		if relay == nil {
			t.Errorf("%s wires no argo-workflows-triggers element", appset)
			continue
		}
		if relay.ManifestPath != "application/argo-workflows/manifests/triggers" || relay.Namespace != "adhar-system" {
			t.Errorf("%s: argo-workflows-triggers is %+v", appset, *relay)
		}
		if relay.Enabled != "true" {
			continue
		}
		for _, need := range []string{"argo-events", "kafka-operator", "argo-workflows", "external-secrets"} {
			if enabled[need] != "true" {
				t.Errorf("%s enables argo-workflows-triggers without %s", appset, need)
			}
		}
	}
	for _, e := range loadAppSetElements(t, "adhar-appset-production.yaml") {
		if e.Name == "argo-workflows-triggers" && e.Enabled != "true" {
			t.Error("the relay is off in production, where design 0026 §7.3 runs it")
		}
	}
}

// On a Kafka EventBus a Kafka EventSource elects its active replica with the
// Lease `eventsource-<name>`. Running as `default` it was refused every two
// seconds, never became leader and relayed nothing (AWS, 2026-12-10).
func TestTheRelayEventSourceMayHoldItsLease(t *testing.T) {
	es := onlyKind(t, triggersDocs(t, "eventsource.yaml"), "EventSource")
	sa, _ := dig(es, "spec", "template", "serviceAccountName").(string)
	if sa == "" || sa == "default" {
		t.Fatalf("the EventSource runs as %q; it needs an identity that may hold its Lease", sa)
	}
	lease := "eventsource-" + dig(es, "metadata", "name").(string)
	rbac := triggersDocs(t, "rbac.yaml")
	can := map[string]bool{}
	for _, rb := range rbac {
		if rb["kind"] != "RoleBinding" || dig(rb, "metadata", "namespace") != "adhar-system" {
			continue
		}
		bound := false
		for _, s := range asList(rb["subjects"]) {
			sm, _ := s.(map[string]any)
			bound = bound || (sm["kind"] == "ServiceAccount" && sm["name"] == sa && sm["namespace"] == "adhar-system")
		}
		if !bound || dig(rb, "roleRef", "kind") != "Role" {
			continue
		}
		for _, r := range rbac {
			if r["kind"] != "Role" || dig(r, "metadata", "name") != dig(rb, "roleRef", "name") {
				continue
			}
			for _, rule := range asList(r["rules"]) {
				rm, _ := rule.(map[string]any)
				if fmt.Sprint(toStrings(asList(rm["apiGroups"]))) != "[coordination.k8s.io]" || fmt.Sprint(toStrings(asList(rm["resources"]))) != "[leases]" {
					continue
				}
				names := toStrings(asList(rm["resourceNames"]))
				for _, v := range toStrings(asList(rm["verbs"])) {
					if len(names) == 0 && v == "create" {
						can["create"] = true
					}
					for _, n := range names {
						if n == lease {
							can[v] = true
						}
					}
				}
			}
		}
	}
	for _, v := range []string{"create", "get", "update"} {
		if !can[v] {
			t.Errorf("%s may not %s Lease %s in adhar-system", sa, v, lease)
		}
	}
}
