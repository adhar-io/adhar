package adharplatform

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Three tenant-facing compositions — Bucket, Topic, Repository — run their work
// with platform ADMIN credentials (RustFS root, provider-kubernetes in
// adhar-system, Gitea/Harbor/Nexus admin), so what a tenant writes into them must
// never become code, and whose they are must never be the tenant's say
// (2026-12-16):
//
//   - a Bucket's name was spliced raw into a `sh -c` script holding RustFS's ROOT
//     credential, and its XRD had no pattern: `bucketName: acme.x"; rc rb ...` ran;
//   - in a namespace with no adhar.io/organisation label the three took the
//     organisation from their PARAMETER (Repository even defaulted it to the
//     platform's `adhar`), and the console's fallback labels adhar.io/org /
//     adhar.io/tenant were never read;
//   - a Topic's KafkaTopic is `<name>-<namespace>` in adhar-system, which is not
//     unique (`orders-v2` in `shop-prod` = `orders` in `v2-shop-prod`), so one
//     tenant's Object adopted — and on delete destroyed — another's topic.

// hxReq is a composite of kind in namespace ns, with no observed resources.
func hxReq(kind, name, ns string, params map[string]any) map[string]any {
	return map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": kind,
			"metadata": map[string]any{"name": name, "namespace": ns, "uid": "00000000-0000-0000-0000-0000000000aa"},
			"spec":     map[string]any{"parameters": params},
		}}, "resources": map[string]any{}},
		"desired": map[string]any{"resources": map[string]any{}},
	}
}

func hxComposition(kind string) []string {
	switch kind {
	case "Bucket":
		return []string{"compositions", "bucket", "local-rustfs.yaml"}
	case "Topic":
		return []string{"compositions", "topic", "local-strimzi.yaml"}
	}
	return []string{"compositions", "repository", "local.yaml"}
}

// hxJobContainer is the single container of the provisioning Job an Object wraps.
func hxJobContainer(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, d := range docs {
		if d["kind"] != "Object" {
			continue
		}
		if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m["kind"] == "Job" {
			cs := toSlice(dig(m, "spec", "template", "spec", "containers"))
			if len(cs) != 1 {
				t.Fatalf("the provisioning Job has %d containers", len(cs))
			}
			return cs[0].(map[string]any)
		}
	}
	t.Fatal("no provisioning Job composed")
	return nil
}

func hxScript(c map[string]any) string {
	var b strings.Builder
	for _, a := range toSlice(c["args"]) {
		b.WriteString(a.(string))
	}
	return b.String()
}

/* ───────────────────────── 1. the bucket name is data ───────────────────────── */

var hxValidBuckets = []string{"acme.data1", "argo-artifacts", "acme.shop-dev.workflows", "abc", "a1.b2.c3", strings.Repeat("a", 63)}

var hxInvalidBuckets = []string{
	`acme.x"; rc rb --force local/adhar-backups; echo "`,
	"acme.$(id)",
	"acme.`id`",
	"acme.x\nrc admin user list local",
	"acme.x' y",
	"acme.Data",
	"acme..data",
	"acme.-data",
	"acme.data-",
	"acme_data",
	"ab",
	strings.Repeat("a", 64),
	"192.168.1.1",
	".acme",
}

// The name reaches the script as $BUCKET, quoted, and nowhere spliced; a name
// outside S3's alphabet is refused before anything is composed — on the FIRST
// call too, since an explicit name's alphabet does not depend on the namespace.
func TestTheBucketNameNeverBecomesShell(t *testing.T) {
	for _, name := range hxValidBuckets {
		ns, org := "shop-dev", "acme"
		bucket := name
		if !strings.HasPrefix(name, "acme.") {
			ns, org = "adhar-system", ""
		}
		labels := map[string]any{}
		if org != "" {
			labels["adhar.io/organisation"] = org
		}
		docs, err := tryRenderGoTemplate(t, withExtras(hxReq("Bucket", "data1", ns, map[string]any{"bucketName": bucket}),
			map[string][]map[string]any{"tenantNamespace": {nsObj(ns, labels)}}), hxComposition("Bucket")...)
		if err != nil {
			t.Errorf("valid bucket %q in %s refused: %v", bucket, ns, err)
			continue
		}
		c := hxJobContainer(t, docs)
		if got := envOf(c)["BUCKET"]; got != bucket {
			t.Errorf("bucket %q: BUCKET = %q; the name must reach the script as an environment variable", bucket, got)
		}
		script := hxScript(c)
		if strings.Contains(script, bucket) {
			t.Errorf("bucket %q is spliced into the script run with RustFS's root credential:\n%s", bucket, script)
		}
		for _, use := range []string{`rc bucket create --ignore-existing "local/$BUCKET"`, `rc bucket anonymous set private "local/$BUCKET"`} {
			if !strings.Contains(script, use) {
				t.Errorf("bucket %q: the script does not say %s", bucket, use)
			}
		}
		if regexp.MustCompile(`local/\$BUCKET[^"]`).MatchString(script) {
			t.Errorf("bucket %q: $BUCKET is used unquoted:\n%s", bucket, script)
		}
	}
	for _, bad := range hxInvalidBuckets {
		_, err := tryRenderGoTemplate(t, withExtras(hxReq("Bucket", "data1", "shop-dev", map[string]any{"bucketName": bad}), tenantNS("acme")), hxComposition("Bucket")...)
		requireRefusal(t, "bucket "+bad, err, "not a valid S3 bucket name")
		_, err = tryRenderGoTemplate(t, hxReq("Bucket", "data1", "shop-dev", map[string]any{"bucketName": bad}), hxComposition("Bucket")...)
		requireRefusal(t, "bucket "+bad+" on the first call", err, "not a valid S3 bucket name")
	}
	// A DERIVED name is judged too: an organisation parameter in adhar-system
	// becomes part of the name.
	_, err := tryRenderGoTemplate(t, withExtras(hxReq("Bucket", "data1", "adhar-system", map[string]any{}),
		map[string][]map[string]any{"tenantNamespace": {nsObj("adhar-system", nil)}}), hxComposition("Bucket")...)
	if err != nil {
		t.Errorf("the platform bucket named after its XR is refused: %v", err)
	}
}

// The XRD refuses the same names at admission, so a bad name is never stored.
func TestTheBucketXRDHoldsTheNameToS3sAlphabet(t *testing.T) {
	var xrd map[string]any
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, "xrd", "bucket.xrd.yaml")), &xrd); err != nil {
		t.Fatal(err)
	}
	var field map[string]any
	for _, v := range toSlice(dig(xrd, "spec", "versions")) {
		field, _ = dig(v.(map[string]any), "schema", "openAPIV3Schema", "properties", "spec", "properties", "parameters", "properties", "bucketName").(map[string]any)
	}
	if field == nil {
		t.Fatal("the Bucket XRD has no bucketName")
	}
	pattern, _ := field["pattern"].(string)
	if pattern == "" {
		t.Fatal("bucketName has no pattern: any string reaches the bucket Job")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("bucketName pattern does not compile (the apiserver uses RE2 too): %v", err)
	}
	minL, _ := field["minLength"].(float64)
	maxL, _ := field["maxLength"].(float64)
	admits := func(s string) bool {
		return re.MatchString(s) && len(s) >= int(minL) && (maxL == 0 || len(s) <= int(maxL))
	}
	if minL != 3 || maxL != 63 {
		t.Errorf("bucketName length is %v..%v; S3 allows 3..63", minL, maxL)
	}
	for _, ok := range hxValidBuckets {
		if !admits(ok) {
			t.Errorf("the XRD refuses the valid bucket name %q", ok)
		}
	}
	for _, bad := range hxInvalidBuckets {
		if bad == "192.168.1.1" {
			continue // the composition refuses IP-shaped names; RE2 has no lookahead for it
		}
		if admits(bad) {
			t.Errorf("the XRD admits bucket name %q", bad)
		}
	}
}

/* ──────────────── 2. the organisation is the namespace's, always ──────────────── */

func TestTenantResourcesRefuseANamespaceWithoutAnOrganisation(t *testing.T) {
	cases := []struct {
		kind   string
		params map[string]any
	}{
		{"Bucket", map[string]any{"organisation": "acme", "bucketName": "acme.data1"}},
		{"Bucket", map[string]any{}},
		{"Topic", map[string]any{"organisation": "acme"}},
		{"Topic", map[string]any{}},
		{"Repository", map[string]any{"organisation": "acme"}},
		{"Repository", map[string]any{}},
	}
	for _, c := range cases {
		// The namespace is known and names no organisation: the parameter (or its
		// default, the platform's `adhar`) is not trusted.
		req := withExtras(hxReq(c.kind, "data1", "shop-dev", c.params),
			map[string][]map[string]any{"tenantNamespace": {nsObj("shop-dev", map[string]any{"adhar.io/plane": "workload"})}})
		_, err := tryRenderGoTemplate(t, req, hxComposition(c.kind)...)
		requireRefusal(t, c.kind+" in an unlabelled namespace with "+mustJSON(c.params), err, "carries no organisation", "never the parameter's")

		// Before the namespace is known nothing is refused (the function's first call).
		if _, err := tryRenderGoTemplate(t, hxReq(c.kind, "data1", "shop-dev", c.params), hxComposition(c.kind)...); err != nil {
			t.Errorf("%s: refused on the first call, before the namespace is known: %v", c.kind, err)
		}
	}
}

// The console's fallback labels name the organisation as surely as the platform's.
func TestTenantResourcesReadTheConsolesFallbackOrganisationLabels(t *testing.T) {
	for _, label := range []string{"adhar.io/organisation", "adhar.io/org", "adhar.io/tenant"} {
		extras := map[string][]map[string]any{"tenantNamespace": {nsObj("shop-dev", map[string]any{label: "acme"})}}

		// The parameter says globex; the namespace says acme, and wins.
		docs, err := tryRenderGoTemplate(t, withExtras(hxReq("Bucket", "data1", "shop-dev", map[string]any{"organisation": "globex"}), extras), hxComposition("Bucket")...)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if got := envOf(hxJobContainer(t, docs))["BUCKET"]; got != "acme.data1" {
			t.Errorf("%s=acme: the bucket is %q, want acme.data1", label, got)
		}
		if raw := mustJSON(docs); strings.Contains(raw, "tenant-globex") || !strings.Contains(raw, `"tenant-acme"`) {
			t.Errorf("%s=acme: the Bucket does not use acme's store", label)
		}

		docs, err = tryRenderGoTemplate(t, withExtras(hxReq("Topic", "orders", "shop-dev", map[string]any{"organisation": "globex"}), extras), hxComposition("Topic")...)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if w := toString(dig(composedManifest(docs, "KafkaTopic", "orders-shop-dev"), "spec", "topicName")); w != "acme.orders" {
			t.Errorf("%s=acme: the Topic is %q on the wire, want acme.orders", label, w)
		}

		docs, err = tryRenderGoTemplate(t, withExtras(hxReq("Repository", "data1", "shop-dev", map[string]any{}), extras), hxComposition("Repository")...)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if got := envOf(hxJobContainer(t, docs))["ORG"]; got != "acme" {
			t.Errorf("%s=acme: the Repository is created in Gitea organisation %q, want acme", label, got)
		}
		_, err = tryRenderGoTemplate(t, withExtras(hxReq("Repository", "data1", "shop-dev", map[string]any{"organisation": "globex"}), extras), hxComposition("Repository")...)
		requireRefusal(t, label+"=acme: a Repository naming globex", err, `"globex"`)
	}
}

// adhar-system is the platform's own: there the parameter still names the organisation.
func TestPlatformResourcesStillNameTheirOrganisationByParameter(t *testing.T) {
	extras := map[string][]map[string]any{"tenantNamespace": {nsObj("adhar-system", nil)}}
	docs, err := tryRenderGoTemplate(t, withExtras(hxReq("Bucket", "argo-artifacts", "adhar-system", map[string]any{"organisation": "adhar"}), extras), hxComposition("Bucket")...)
	if err != nil {
		t.Fatalf("the platform Bucket is refused: %v", err)
	}
	if got := envOf(hxJobContainer(t, docs))["BUCKET"]; got != "argo-artifacts" {
		t.Errorf("the platform bucket is %q, want argo-artifacts", got)
	}
	if _, err := tryRenderGoTemplate(t, withExtras(hxReq("Topic", "audit", "adhar-system", map[string]any{"topicName": "adhar.audit"}), extras), hxComposition("Topic")...); err != nil {
		t.Errorf("the platform Topic is refused: %v", err)
	}
	docs, err = tryRenderGoTemplate(t, withExtras(hxReq("Repository", "tools", "adhar-system", map[string]any{"organisation": "platform-tools"}), extras), hxComposition("Repository")...)
	if err != nil {
		t.Fatalf("the platform Repository is refused: %v", err)
	}
	if got := envOf(hxJobContainer(t, docs))["ORG"]; got != "platform-tools" {
		t.Errorf("the platform Repository's organisation is %q, want the parameter's platform-tools", got)
	}
}

/* ─────────────── 3. a Topic never adopts another Topic's KafkaTopic ─────────────── */

func hxKafkaTopic(name string, labels map[string]any) map[string]any {
	return map[string]any{"apiVersion": "kafka.strimzi.io/v1", "kind": "KafkaTopic",
		"metadata": map[string]any{"name": name, "namespace": "adhar-system", "labels": labels}}
}

func TestATopicNeverAdoptsAnotherTopicsKafkaTopic(t *testing.T) {
	// Topic `orders` in `v2-shop-prod`: its KafkaTopic is orders-v2-shop-prod, the
	// same object Topic `orders-v2` in `shop-prod` composes.
	render := func(existing ...map[string]any) ([]map[string]any, error) {
		return tryRenderGoTemplate(t, withExtras(hxReq("Topic", "orders", "v2-shop-prod", map[string]any{}), map[string][]map[string]any{
			"tenantNamespace": {nsObj("v2-shop-prod", orgLabel("acme"))},
			"existingTopic":   existing,
		}), hxComposition("Topic")...)
	}
	const obj = "orders-v2-shop-prod"
	for _, c := range []struct {
		what   string
		labels map[string]any
	}{
		{"another Topic's (labelled with its namespace)", map[string]any{"platform.adhar.io/topic": "orders-v2", "platform.adhar.io/topic-namespace": "shop-prod", "adhar.io/organisation": "acme"}},
		{"another Topic's (composed before the namespace label)", map[string]any{"platform.adhar.io/topic": "orders-v2", "adhar.io/organisation": "acme"}},
		{"another organisation's, same XR name", map[string]any{"platform.adhar.io/topic": "orders", "adhar.io/organisation": "globex"}},
		{"same name, another namespace's label", map[string]any{"platform.adhar.io/topic": "orders", "platform.adhar.io/topic-namespace": "shop-prod", "adhar.io/organisation": "acme"}},
		{"the platform's own (no Topic labels)", map[string]any{"strimzi.io/cluster": "adhar-kafka"}},
		{"unlabelled", nil},
	} {
		_, err := render(hxKafkaTopic(obj, c.labels))
		requireRefusal(t, "a Topic over a KafkaTopic that is "+c.what, err, "already exists and is not this Topic's")
	}
	for _, c := range []struct {
		what     string
		existing []map[string]any
	}{
		{"absent", nil},
		{"its own", []map[string]any{hxKafkaTopic(obj, map[string]any{"platform.adhar.io/topic": "orders", "platform.adhar.io/topic-namespace": "v2-shop-prod", "adhar.io/organisation": "acme"})}},
		{"its own, composed before the namespace label", []map[string]any{hxKafkaTopic(obj, map[string]any{"platform.adhar.io/topic": "orders", "adhar.io/organisation": "acme"})}},
	} {
		docs, err := render(c.existing...)
		if err != nil {
			t.Errorf("a Topic whose KafkaTopic is %s is refused: %v", c.what, err)
			continue
		}
		kt := composedManifest(docs, "KafkaTopic", obj)
		if kt == nil {
			t.Fatalf("the KafkaTopic is no longer named %s; renaming it deletes every existing topic", obj)
		}
		if l := dig(kt, "metadata", "labels", "platform.adhar.io/topic-namespace"); l != "v2-shop-prod" {
			t.Errorf("the KafkaTopic carries topic-namespace %v; the ownership check needs this Topic's namespace", l)
		}
		if l := dig(kt, "metadata", "labels", "platform.adhar.io/topic"); l != "orders" {
			t.Errorf("the KafkaTopic carries topic %v, want orders", l)
		}
	}

	// The lookup itself: the exact object, in the cluster's namespace.
	docs, _ := render()
	var asked bool
	for _, d := range docs {
		if d["kind"] == "ExtraResources" {
			r, _ := dig(d, "requirements", "existingTopic").(map[string]any)
			asked = r["kind"] == "KafkaTopic" && r["apiVersion"] == "kafka.strimzi.io/v1" && r["matchName"] == obj && r["namespace"] == "adhar-system"
		}
	}
	if !asked {
		t.Error("the Topic does not read KafkaTopic adhar-system/" + obj + " before applying over it")
	}
	// Before the lookup has answered (first call) nothing is refused.
	if _, err := tryRenderGoTemplate(t, hxReq("Topic", "orders", "v2-shop-prod", map[string]any{}), hxComposition("Topic")...); err != nil {
		t.Errorf("the first call, before the lookup, refused: %v", err)
	}
}

// Topic config keys become YAML keys of the composed Object: a newline in one
// could add fields to the Object itself (provider-kubernetes `references` reads
// any object in the cluster).
func TestATopicsConfigKeysCannotWriteTheObject(t *testing.T) {
	render := func(cfg map[string]any) ([]map[string]any, error) {
		return tryRenderGoTemplate(t, withExtras(hxReq("Topic", "orders", "shop-dev", map[string]any{"config": cfg}), tenantNS("acme")), hxComposition("Topic")...)
	}
	docs, err := render(map[string]any{"max.message.bytes": "2097152"})
	if err != nil {
		t.Fatal(err)
	}
	if v := dig(composedManifest(docs, "KafkaTopic", "orders-shop-dev"), "spec", "config", "max.message.bytes"); v != "2097152" {
		t.Errorf("config max.message.bytes = %v", v)
	}
	for _, bad := range []string{"a\n              references", "a: b", "x\"y", "Retention.MS"} {
		_, err := render(map[string]any{bad: "1"})
		requireRefusal(t, "config key "+bad, err, "is not a Kafka topic setting")
	}
}

/* ──────────── the Repository's names stay inside their systems' alphabets ──────────── */

func TestRepositoryNamesCannotWalkOutOfTheirOrganisation(t *testing.T) {
	render := func(params map[string]any) ([]map[string]any, error) {
		return tryRenderGoTemplate(t, withExtras(hxReq("Repository", "data1", "shop-dev", params), tenantNS("acme")), hxComposition("Repository")...)
	}
	for _, c := range []struct {
		params map[string]any
		want   string
	}{
		{map[string]any{"name": "../../admin/users/x"}, "not a valid Gitea repository name"},
		{map[string]any{"name": "x?private=false"}, "not a valid Gitea repository name"},
		{map[string]any{"name": ".."}, "not a valid Gitea repository name"},
		{map[string]any{"team": "a/;w /tmp/x;s/"}, "not a valid Gitea team name"},
		{map[string]any{"team": "web&limit=1"}, "not a valid Gitea team name"},
		{map[string]any{"container": map[string]any{"enabled": true, "project": "acme-x&page=2"}}, "Harbor"},
		{map[string]any{"container": map[string]any{"enabled": true, "project": "acme-X"}}, "not a valid Harbor project name"},
		{map[string]any{"packages": map[string]any{"enabled": true, "formats": []any{"npm; id"}}}, "is not one of npm"},
	} {
		_, err := render(c.params)
		requireRefusal(t, "Repository "+mustJSON(c.params), err, c.want)
	}
	docs, err := render(map[string]any{"name": "payments_api.v2", "team": "web.team", "container": map[string]any{"enabled": true, "project": "acme-images", "image": `img"x`},
		"packages": map[string]any{"enabled": true, "formats": []any{"npm", "maven2"}}})
	if err != nil {
		t.Fatalf("valid names refused: %v", err)
	}
	for _, d := range docs {
		if d["kind"] == "Secret" {
			if got := dig(d, "stringData", "imageRepository"); got != `harbor-core.adhar-system.svc.cluster.local/acme-images/img"x` {
				t.Errorf("imageRepository = %v; the image name must be quoted, not spliced into YAML", got)
			}
		}
	}
}
