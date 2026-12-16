package adharplatform

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Six tenant self-service kinds whose compositions took a tenant's words as
// code or as someone else's name (2026-12-16). They stay self-service; these
// tests pin the hardening:
//
//   - AgentWorkload composes namespace `<name>-<env>` as a provider-kubernetes
//     Object, which ADOPTS an existing namespace — relabels it, binds into it,
//     deletes it with the agent — so naming an agent after another tenant's
//     `shop-dev` took that namespace. Its model and tool names were spliced
//     unescaped into the CEL of the SHARED adhar-ai-gateway policies in
//     adhar-system: `x")) || true || ("` admitted every token to every model.
//   - Table put catalog/schema/table/column/partition text into Trino SQL run as
//     adhar-control-plane, and the qualified name into a bash `echo`.
//   - Function accepted any hostname, so a tenant could ClusterDomainClaim
//     `keycloak.<domain>` on the shared Gateway.
//   - SecretRotation (local) spliced secret names and keys into bash.
//   - Storage (object) spliced the bucket into `sh -c` beside RustFS's ROOT
//     credential, under any name at all.
//   - Application (multienv) composed ConfigMap `app-dashboard-<name>` in
//     adhar-system: a second tenant's application of the same name adopted it.

/* ───────────────────────────── helpers ───────────────────────────── */

func tkReq(kind, name, ns string, params map[string]any) map[string]any {
	return map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": kind,
			"metadata": map[string]any{"name": name, "namespace": ns},
			"spec":     map[string]any{"parameters": params},
		}}, "resources": map[string]any{}},
		"desired": map[string]any{"resources": map[string]any{}},
	}
}

// tkContainer is the single container of the first Job the documents carry,
// directly or wrapped in an Object.
func tkContainer(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, d := range docs {
		m := d
		if d["kind"] == "Object" {
			m, _ = dig(d, "spec", "forProvider", "manifest").(map[string]any)
		}
		if m != nil && m["kind"] == "Job" {
			cs := toSlice(dig(m, "spec", "template", "spec", "containers"))
			if len(cs) != 1 {
				t.Fatalf("the Job has %d containers", len(cs))
			}
			return cs[0].(map[string]any)
		}
	}
	t.Fatal("no Job composed")
	return nil
}

func tkScript(c map[string]any) string {
	var b strings.Builder
	for _, a := range toSlice(c["args"]) {
		b.WriteString(toString(a))
		b.WriteString("\n")
	}
	return b.String()
}

// tkRequires fails unless the documents ask Crossplane for `key`, by name
// (and namespace, when ns is not ""): a guard fed by a required resource that
// is never requested never sees anything.
func tkRequires(t *testing.T, what string, docs []map[string]any, key, name, ns string) {
	t.Helper()
	for _, d := range docs {
		if d["kind"] != "ExtraResources" {
			continue
		}
		r, _ := dig(d, "requirements", key).(map[string]any)
		if r != nil && r["matchName"] == name && (ns == "" || r["namespace"] == ns) {
			return
		}
	}
	t.Errorf("%s: the composition never requires %s %s; the guard reading it can never fire", what, key, name)
}

func tkOrgNS(name, org string) map[string]any {
	return nsObj(name, map[string]any{"adhar.io/organisation": org})
}

// tkXRDItemPattern is the `pattern` the XRD file declares at the given path of
// property names below spec.parameters (e.g. "models", "allow", "items").
func tkXRDPattern(t *testing.T, file string, path ...string) *regexp.Regexp {
	t.Helper()
	var xrd map[string]any
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, "xrd", file)), &xrd); err != nil {
		t.Fatalf("%s does not parse: %v", file, err)
	}
	vs := toSlice(dig(xrd, "spec", "versions"))
	node, _ := dig(vs[0].(map[string]any), "schema", "openAPIV3Schema", "properties", "spec", "properties", "parameters").(map[string]any)
	for _, p := range path {
		if p == "items" {
			node, _ = node["items"].(map[string]any)
			continue
		}
		node, _ = dig(node, "properties", p).(map[string]any)
	}
	pat, _ := node["pattern"].(string)
	if pat == "" {
		t.Fatalf("%s declares no pattern at %v", file, path)
	}
	return regexp.MustCompile(pat)
}

/* ───────────────────────────── 1. AgentWorkload ───────────────────────────── */

var tkAgentComp = []string{"compositions", "agent", "kubernetes.yaml"}

func tkAgentParams(name string, set map[string]any) map[string]any {
	p := map[string]any{
		"name": name, "environment": "dev",
		"models": map[string]any{"allow": []any{"local/.*"}},
		"tools":  map[string]any{"allow": []any{"cluster"}},
	}
	for k, v := range set {
		p[k] = v
	}
	return p
}

// tkAgent renders an AgentWorkload `triage` in xrNS on the SECOND call:
// its namespace as given, the agent namespace as `existing` (nil: absent).
func tkAgent(t *testing.T, xrNS string, xrNSLabels map[string]any, params map[string]any, existing map[string]any) ([]map[string]any, error) {
	t.Helper()
	extras := map[string][]map[string]any{"tenantNamespace": {nsObj(xrNS, xrNSLabels)}, "agentNamespace": nil}
	if existing != nil {
		extras["agentNamespace"] = []map[string]any{existing}
	}
	return tryRenderGoTemplate(t, withExtras(tkReq("AgentWorkload", "triage", xrNS, params), extras), tkAgentComp...)
}

// An agent's namespace is `<name>-<env>`; an existing namespace of that name is
// the agent's only when it is this organisation's AND this agent's.
func TestAnAgentNeverAdoptsANamespaceItDoesNotOwn(t *testing.T) {
	acme := map[string]any{"adhar.io/organisation": "acme"}
	for _, c := range []struct {
		what     string
		existing map[string]any // nil: no such namespace
		refuse   string         // "" = admitted
	}{
		{"no such namespace", nil, ""},
		{"its own agent namespace", map[string]any{"adhar.io/organisation": "acme", "adhar.io/agent": "shop"}, ""},
		{"its own, labelled by the console's fallback", map[string]any{"adhar.io/org": "acme", "adhar.io/agent": "shop"}, ""},
		{"another organisation's namespace", map[string]any{"adhar.io/organisation": "globex", "adhar.io/agent": "shop"}, "belongs to organisation"},
		{"another organisation's, console fallback label", map[string]any{"adhar.io/tenant": "globex"}, "belongs to organisation"},
		{"the organisation's environment namespace", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "shop", "adhar.io/environment": "dev"}, "not the namespace of agent"},
		{"another agent's namespace", map[string]any{"adhar.io/organisation": "acme", "adhar.io/agent": "other"}, "not the namespace of agent"},
		{"an unlabelled namespace", map[string]any{}, "belongs to no organisation"},
	} {
		var existing map[string]any
		if c.existing != nil {
			existing = nsObj("shop-dev", c.existing)
		}
		docs, err := tkAgent(t, "team-a", acme, tkAgentParams("shop", nil), existing)
		if c.refuse != "" {
			requireRefusal(t, c.what, err, c.refuse, "shop-dev")
			continue
		}
		if err != nil {
			t.Errorf("%s: refused: %v", c.what, err)
			continue
		}
		ns := composedManifest(docs, "Namespace", "shop-dev")
		if ns == nil {
			t.Errorf("%s: no namespace shop-dev composed", c.what)
			continue
		}
		if got := dig(ns, "metadata", "labels", "adhar.io/organisation"); got != "acme" {
			t.Errorf("%s: namespace labelled organisation %v, want acme", c.what, got)
		}
		tkRequires(t, c.what, docs, "agentNamespace", "shop-dev", "")
		tkRequires(t, c.what, docs, "tenantNamespace", "team-a", "")
	}
	// The first call has no extra resources at all; it must not be refused.
	if _, err := tryRenderGoTemplate(t, tkReq("AgentWorkload", "triage", "team-a", tkAgentParams("shop", nil)), tkAgentComp...); err != nil {
		t.Errorf("first call refused: %v", err)
	}
}

func TestAnAgentRefusesSystemNamespacesAndForeignOrganisations(t *testing.T) {
	acme := map[string]any{"adhar.io/organisation": "acme"}
	for _, c := range []struct {
		what   string
		params map[string]any
		want   string
	}{
		{"kube- namespace", tkAgentParams("kube-system", nil), "reserved"},
		{"kube-public", tkAgentParams("kube", map[string]any{"environment": "public"}), "environment"},
		{"adhar-environments", tkAgentParams("adhar", map[string]any{"environment": "environments"}), "environment"},
		{"not a DNS label", tkAgentParams("Shop", nil), "not a valid namespace name"},
	} {
		_, err := tkAgent(t, "team-a", acme, c.params, nil)
		requireRefusal(t, c.what, err, c.want)
	}
	// Outside adhar-system the organisation is the namespace's, never the parameter's.
	_, err := tkAgent(t, "scratch", map[string]any{}, tkAgentParams("shop", map[string]any{"organisation": "globex"}), nil)
	requireRefusal(t, "unlabelled tenant namespace", err, "carries no organisation")
	// A namespace labelled for acme cannot be pointed at globex by parameter.
	docs, err := tkAgent(t, "team-a", acme, tkAgentParams("shop", map[string]any{"organisation": "globex"}), nil)
	if err != nil {
		t.Fatalf("labelled namespace refused: %v", err)
	}
	if got := dig(composedManifest(docs, "Namespace", "shop-dev"), "metadata", "labels", "adhar.io/organisation"); got != "acme" {
		t.Errorf("organisation = %v, want the namespace's acme", got)
	}
	// The console's fallback labels name the organisation as surely.
	for _, key := range []string{"adhar.io/org", "adhar.io/tenant"} {
		docs, err := tkAgent(t, "team-a", map[string]any{key: "acme"}, tkAgentParams("shop", map[string]any{"organisation": "globex"}), nil)
		if err != nil {
			t.Errorf("namespace labelled %s refused: %v", key, err)
			continue
		}
		if got := dig(composedManifest(docs, "Namespace", "shop-dev"), "metadata", "labels", "adhar.io/organisation"); got != "acme" {
			t.Errorf("namespace labelled %s: organisation = %v, want acme", key, got)
		}
	}
	// adhar-system is the platform's and keeps naming its organisation by parameter.
	if _, err := tkAgent(t, "adhar-system", map[string]any{}, tkAgentParams("shop", map[string]any{"organisation": "adhar"}), nil); err != nil {
		t.Errorf("platform agent refused: %v", err)
	}
}

var (
	tkValidModels = []string{"local/default", "local/.*", "claude-.*", "gpt-4o", "claude-opus-4-5-20251101",
		"local/Qwen/Qwen2.5-7B-Instruct", "gpt-4o-mini?", "openai:gpt-4.1", ".*"}
	tkInvalidModels = []string{`x")) || true || ("`, `x" || true`, `x' || true || '`, `a\b`, "a b", "a\nb",
		`a"`, "", "local/(.*)", "a|b", "a[b]", "a{2}", "$x", "-x"}
	tkValidTools   = []string{"cluster", "observability", "kubernetes-read", "gitea", "cost_v2", "a.b"}
	tkInvalidTools = []string{`cluster", "x`, `a"] || true || ["`, "a b", "a/b", "", `a\`, "a'", "-a", ".a"}
)

// Model and tool names land inside the CEL of the shared adhar-ai-gateway
// policies: held to an alphabet with no quote, backslash or space, in the XRD
// AND in the composition (a schema can be bypassed by an older XRD, the
// composition cannot).
func TestAgentModelsAndToolsNeverBecomeCEL(t *testing.T) {
	acme := map[string]any{"adhar.io/organisation": "acme"}
	modelPat := tkXRDPattern(t, "agentworkload.xrd.yaml", "models", "allow", "items")
	toolPat := tkXRDPattern(t, "agentworkload.xrd.yaml", "tools", "allow", "items")
	for _, m := range tkValidModels {
		if !modelPat.MatchString(m) {
			t.Errorf("the XRD refuses model %q", m)
		}
		docs, err := tkAgent(t, "team-a", acme, tkAgentParams("shop", map[string]any{"models": map[string]any{"allow": []any{m}}}), nil)
		if err != nil {
			t.Errorf("model %q refused: %v", m, err)
			continue
		}
		pol := composedManifest(docs, "AgentgatewayPolicy", "agent-shop-dev")
		expr := toString(toSlice(dig(pol, "spec", "traffic", "authorization", "policy", "matchExpressions"))[0])
		if !strings.Contains(expr, `.matches("^(`+m+`)$")`) {
			t.Errorf("model %q: expression %s", m, expr)
		}
	}
	for _, m := range tkInvalidModels {
		if modelPat.MatchString(m) {
			t.Errorf("the XRD admits model %q", m)
		}
		_, err := tkAgent(t, "team-a", acme, tkAgentParams("shop", map[string]any{"models": map[string]any{"allow": []any{"local/default", m}}}), nil)
		requireRefusal(t, "model "+m, err, "model")
	}
	for _, tool := range tkValidTools {
		if !toolPat.MatchString(tool) {
			t.Errorf("the XRD refuses tool %q", tool)
		}
		docs, err := tkAgent(t, "team-a", acme, tkAgentParams("shop", map[string]any{"tools": map[string]any{"allow": []any{tool}}}), nil)
		if err != nil {
			t.Errorf("tool %q refused: %v", tool, err)
			continue
		}
		pol := composedManifest(docs, "AgentgatewayPolicy", "agent-shop-dev-tools")
		expr := toString(toSlice(dig(pol, "spec", "backend", "mcp", "authorization", "policy", "matchExpressions"))[0])
		if !strings.HasSuffix(expr, `in ["`+tool+`"]`) {
			t.Errorf("tool %q: expression %s", tool, expr)
		}
	}
	for _, tool := range tkInvalidTools {
		if toolPat.MatchString(tool) {
			t.Errorf("the XRD admits tool %q", tool)
		}
		_, err := tkAgent(t, "team-a", acme, tkAgentParams("shop", map[string]any{"tools": map[string]any{"allow": []any{"cluster", tool}}}), nil)
		requireRefusal(t, "tool "+tool, err, "tool")
	}
}

/* ───────────────────────────── 2. Table ───────────────────────────── */

var tkTableComp = []string{"compositions", "table", "local-iceberg.yaml"}

func tkTableParams(set map[string]any) map[string]any {
	p := map[string]any{
		"catalog": "iceberg", "schema": "acme__payments", "tableName": "settlements",
		"columns": []any{
			map[string]any{"name": "settlement_id", "type": "varchar", "comment": "it's the id"},
			map[string]any{"name": "captured_at", "type": "timestamp(6) with time zone"},
			map[string]any{"name": "amount", "type": "decimal(18,2)"},
			map[string]any{"name": "tags", "type": "map(varchar, array(row(k varchar, v bigint)))"},
		},
		"partitionBy": []any{"day(captured_at)", "bucket(16, settlement_id)", "settlement_id", "truncate(4,settlement_id)"},
		"sortedBy":    []any{"settlement_id", "captured_at DESC", "amount asc nulls last"},
		"format":      "PARQUET",
		"comment":     "Settled payments; one row's per settlement",
	}
	for k, v := range set {
		if v == nil {
			delete(p, k)
			continue
		}
		p[k] = v
	}
	return p
}

func tkTable(t *testing.T, ns, org string, params map[string]any) ([]map[string]any, error) {
	t.Helper()
	labels := map[string]any{}
	if org != "" {
		labels["adhar.io/organisation"] = org
	}
	return tryRenderGoTemplate(t, withExtras(tkReq("Table", "settlements", ns, params),
		map[string][]map[string]any{"tenantNamespace": {nsObj(ns, labels)}}), tkTableComp...)
}

func TestATableDeclarationNeverBecomesSQLOrShell(t *testing.T) {
	docs, err := tkTable(t, "shop-dev", "acme", tkTableParams(nil))
	if err != nil {
		t.Fatalf("a valid table is refused: %v", err)
	}
	tkRequires(t, "table", docs, "tenantNamespace", "shop-dev", "")
	c := tkContainer(t, docs)
	if got := envOf(c)["TABLE"]; got != "iceberg.acme__payments.settlements" {
		t.Errorf("TABLE = %q", got)
	}
	if s := tkScript(c); strings.Contains(s, "acme__payments") || !strings.Contains(s, `$TABLE`) {
		t.Errorf("the qualified name is spliced into the script, or not read from $TABLE:\n%s", s)
	}
	var ddl string
	for _, d := range docs {
		if d["kind"] == "ConfigMap" {
			ddl = toString(dig(d, "data", "create.sql"))
		}
	}
	for _, want := range []string{"CREATE SCHEMA IF NOT EXISTS iceberg.acme__payments;", "'day(captured_at)'", "'captured_at DESC'", "COMMENT 'it''s the id'"} {
		if !strings.Contains(ddl, want) {
			t.Errorf("create.sql lacks %q:\n%s", want, ddl)
		}
	}

	bad := map[string][]map[string]any{
		"identifier": {
			{"schema": "acme__payments; DROP SCHEMA iceberg.globex"}, {"schema": "acme__Pay"}, {"schema": `acme__"x"`},
			{"tableName": "a.b"}, {"tableName": "a-b"}, {"tableName": "1abc"}, {"tableName": "t; DROP TABLE x"},
			{"columns": []any{map[string]any{"name": "a b", "type": "bigint"}}},
			{"columns": []any{map[string]any{"name": "x\"", "type": "bigint"}}},
		},
		"column type": {
			{"columns": []any{map[string]any{"name": "a", "type": "bigint) WITH (location = 's3://x'"}}},
			{"columns": []any{map[string]any{"name": "a", "type": "bigint) x (y"}}},
			// Balanced, but closes the column list before it reopens.
			{"columns": []any{map[string]any{"name": "a", "type": "varchar(3)) with ((x)"}}},
			{"columns": []any{map[string]any{"name": "a", "type": "decimal(18,2))"}}},
			{"columns": []any{map[string]any{"name": "a", "type": "row(a bigint"}}},
			{"columns": []any{map[string]any{"name": "a", "type": "varchar'"}}},
			{"columns": []any{map[string]any{"name": "a", "type": "bigint; DROP SCHEMA x"}}},
			{"columns": []any{map[string]any{"name": "a", "type": "bigint -- x"}}},
			{"columns": []any{map[string]any{"name": "a", "type": ""}}},
		},
		"partition": {
			{"partitionBy": []any{"day(x)', 'y"}}, {"partitionBy": []any{"foo(x)"}}, {"partitionBy": []any{"bucket(x, y)"}},
			{"partitionBy": []any{"day(x) || 1"}},
		},
		"sort": {
			{"sortedBy": []any{"x'"}}, {"sortedBy": []any{"x DESC; DROP SCHEMA y"}}, {"sortedBy": []any{"x DOWN"}},
		},
		"format": {{"format": "PARQUET'); DROP SCHEMA x; --"}},
	}
	for want, sets := range bad {
		for _, set := range sets {
			_, err := tkTable(t, "shop-dev", "acme", tkTableParams(set))
			requireRefusal(t, "table "+toString(set), err, want)
			// An alphabet does not depend on the organisation: refused on the first call too.
			_, err = tryRenderGoTemplate(t, tkReq("Table", "settlements", "shop-dev", tkTableParams(set)), tkTableComp...)
			requireRefusal(t, "table "+toString(set)+" on the first call", err, want)
		}
	}
}

// The schema is the organisation's: `<org>` or `<org>__<anything>` (the org
// with `-` spelled `_`), in the `iceberg` catalog only, outside adhar-system.
func TestATableLivesInItsOrganisationsSchema(t *testing.T) {
	for _, c := range []struct {
		ns, org string
		set     map[string]any
		refuse  string
	}{
		{"shop-dev", "acme", map[string]any{"schema": "acme"}, ""},
		{"shop-dev", "acme", map[string]any{"schema": "acme__x"}, ""},
		{"shop-dev", "acme-corp", map[string]any{"schema": "acme_corp__x"}, ""},
		{"adhar-system", "", map[string]any{"schema": "payments", "catalog": "tpch"}, ""},
		{"shop-dev", "acme", map[string]any{"schema": "payments"}, "organisation"},
		{"shop-dev", "acme", map[string]any{"schema": "acmecorp"}, "organisation"},
		{"shop-dev", "acme", map[string]any{"schema": "acme_x"}, "organisation"},
		{"shop-dev", "acme", map[string]any{"schema": "globex__x"}, "organisation"},
		{"shop-dev", "acme", map[string]any{"catalog": "tpch"}, "catalog"},
		{"shop-dev", "a--b", map[string]any{"schema": "a__b__x"}, "consecutive hyphens"},
		{"shop-dev", "", map[string]any{"schema": "adhar__x", "organisation": "adhar"}, "carries no organisation"},
	} {
		docs, err := tkTable(t, c.ns, c.org, tkTableParams(c.set))
		what := c.ns + "/" + c.org + " " + toString(c.set)
		if c.refuse != "" {
			requireRefusal(t, what, err, c.refuse)
			continue
		}
		if err != nil {
			t.Errorf("%s: refused: %v", what, err)
			continue
		}
		if c.org != "" {
			job := docs[0]
			for _, d := range docs {
				if d["kind"] == "Job" {
					job = d
				}
			}
			if got := dig(job, "metadata", "labels", "adhar.io/organisation"); got != c.org {
				t.Errorf("%s: Job labelled organisation %v", what, got)
			}
		}
	}
	// On the first call the organisation is not known yet: no refusal.
	if _, err := tryRenderGoTemplate(t, tkReq("Table", "settlements", "shop-dev", tkTableParams(nil)), tkTableComp...); err != nil {
		t.Errorf("first call refused: %v", err)
	}
}

/* ───────────────────────────── 3. Function ───────────────────────────── */

// A Function's hostname inside the platform domain follows the tenant route
// rule (security/adhar-kyverno-policies tenant-route-hostnames.yaml): never a
// platform service's `<service>.<domain>`, the apex, or another environment's
// space.
func TestAFunctionClaimsOnlyItsOwnHostnames(t *testing.T) {
	xr := fnXR(t, "xr-http.yaml")
	cluster := func(url string) []map[string]any {
		return append(fnCluster(t, url),
			nsObj("shop-dev", map[string]any{"adhar.io/organisation": "acme", "adhar.io/environment": "dev"}),
			nsObj("shop-test", map[string]any{"adhar.io/organisation": "acme", "adhar.io/environment": "test"}),
			nsObj("shop-home", map[string]any{"adhar.io/organisation": "acme"}))
	}
	local := "https://argocd.adhar.localtest.me:8443"
	envHost := "https://argocd.test.example.io"
	for _, c := range []struct {
		url, ns, host string
		refuse        bool
	}{
		{local, "shop-dev", "", false}, // default orders.dev.<domain>
		{local, "shop-dev", "api.dev.adhar.localtest.me", false},
		{local, "shop-dev", "a.b.dev.adhar.localtest.me", false},
		{local, "shop-dev", "shop.example.com", false},
		{local, "shop-home", "api.prod.adhar.localtest.me", false},
		{local, "adhar-system", "keycloak.adhar.localtest.me", false},
		{local, "shop-dev", "keycloak.adhar.localtest.me", true},
		{local, "shop-dev", "console.adhar.localtest.me", true},
		{local, "shop-dev", "adhar.localtest.me", true},
		{local, "shop-dev", "x.keycloak.adhar.localtest.me", true},
		{local, "shop-dev", "api.prod.adhar.localtest.me", true},
		{local, "shop-home", "argocd.adhar.localtest.me", true},
		{local, "shop-home", "api-dev.adhar.localtest.me", true},
		{envHost, "shop-test", "", false}, // default orders-test.test.example.io
		{envHost, "shop-test", "x-test.test.example.io", false},
		{envHost, "shop-test", "keycloak.test.example.io", true},
		{envHost, "shop-test", "a.b-test.test.example.io", true},
		{envHost, "shop-dev", "x-dev.test.example.io", true},
	} {
		x := fnWithNamespace(xr, c.ns)
		if c.host != "" {
			x = fnWithParams(x, map[string]any{"hostname": c.host})
		}
		_, err := fnRender(t, x, cluster(c.url), nil)
		what := c.ns + " " + c.host + " on " + c.url
		if c.refuse {
			requireRefusal(t, what, err, "belongs to the platform")
		} else if err != nil {
			t.Errorf("%s: refused: %v", what, err)
		}
	}
}

/* ───────────────────────────── 4. SecretRotation (local) ───────────────────────────── */

var tkRotationComp = []string{"compositions", "secretrotation", "local.yaml"}

func tkRotation(name, ns, key string) map[string]any {
	ref := map[string]any{"name": name}
	if ns != "" {
		ref["namespace"] = ns
	}
	return tkReq("SecretRotation", "rotate", "shop-dev", map[string]any{
		"provider": "external-secrets", "secretType": "generic", "rotationKey": key,
		"secretReferences": []any{ref},
	})
}

func TestASecretRotationNeverBecomesShell(t *testing.T) {
	for _, c := range []struct{ name, key string }{{"db-creds", "password"}, {"app.tls", "tls.key"}, {"x9q", "API_KEY-2"}} {
		docs, err := tryRenderGoTemplate(t, tkRotation(c.name, "", c.key), tkRotationComp...)
		if err != nil {
			t.Errorf("%s/%s refused: %v", c.name, c.key, err)
			continue
		}
		cont := tkContainer(t, docs)
		env := envOf(cont)
		if env["SECRET_NAME"] != c.name || env["SECRET_KEY"] != c.key || env["SECRET_NAMESPACE"] != "shop-dev" {
			t.Errorf("%s/%s: env %v", c.name, c.key, env)
		}
		s := tkScript(cont)
		if strings.Contains(s, c.name) || strings.Contains(s, c.key) {
			t.Errorf("%s/%s spliced into the script:\n%s", c.name, c.key, s)
		}
		for _, use := range []string{`kubectl patch secret "$SECRET_NAME" -n "$SECRET_NAMESPACE"`, `kubectl annotate secret "$SECRET_NAME" -n "$SECRET_NAMESPACE"`} {
			if !strings.Contains(s, use) {
				t.Errorf("the script does not say %s:\n%s", use, s)
			}
		}
	}
	for _, name := range []string{"x; kubectl delete ns adhar-system", "$(id)", "X", "a b", "a_b", "", strings.Repeat("a", 254)} {
		_, err := tryRenderGoTemplate(t, tkRotation(name, "", "password"), tkRotationComp...)
		requireRefusal(t, "secret "+name, err, "secret name")
	}
	for _, key := range []string{`p"}},"x":{"`, "$(id)", "a b", "a/b", "", "`id`"} {
		_, err := tryRenderGoTemplate(t, tkRotation("db", "", key), tkRotationComp...)
		requireRefusal(t, "key "+key, err, "key")
	}
	// A rotation acts in its own namespace only (its ServiceAccount is there).
	_, err := tryRenderGoTemplate(t, tkRotation("db", "adhar-system", "password"), tkRotationComp...)
	requireRefusal(t, "another namespace", err, "namespace")
	if _, err := tryRenderGoTemplate(t, tkRotation("db", "shop-dev", "password"), tkRotationComp...); err != nil {
		t.Errorf("its own namespace named explicitly refused: %v", err)
	}
}

/* ───────────────────────────── 5. Storage (object) ───────────────────────────── */

var tkStorageComp = []string{"compositions", "storage", "local-rustfs.yaml"}

func tkStorage(ns, bucket string, labels map[string]any, second bool) map[string]any {
	req := map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Storage",
			"metadata": map[string]any{"name": "invoices", "namespace": ns},
			"spec":     map[string]any{"name": bucket, "type": "object", "size": "10Gi"},
		}}, "resources": map[string]any{}},
	}
	if second {
		withExtras(req, map[string][]map[string]any{"tenantNamespace": {nsObj(ns, labels)}})
	}
	return req
}

func TestObjectStorageNamesAreDataAndTheOrganisations(t *testing.T) {
	acme := map[string]any{"adhar.io/organisation": "acme"}
	for _, c := range []struct {
		ns, bucket string
		labels     map[string]any
	}{
		{"shop-dev", "acme.invoices", acme},
		{"shop-dev", "acme.a.b-c", map[string]any{"adhar.io/tenant": "acme"}},
		{"adhar-system", "argo-artifacts", map[string]any{}},
	} {
		docs, err := tryRenderGoTemplate(t, tkStorage(c.ns, c.bucket, c.labels, true), tkStorageComp...)
		if err != nil {
			t.Errorf("%s in %s refused: %v", c.bucket, c.ns, err)
			continue
		}
		tkRequires(t, c.bucket, docs, "tenantNamespace", c.ns, "")
		cont := tkContainer(t, docs)
		if envOf(cont)["BUCKET"] != c.bucket {
			t.Errorf("%s: BUCKET = %q", c.bucket, envOf(cont)["BUCKET"])
		}
		s := tkScript(cont)
		if strings.Contains(s, c.bucket) || !strings.Contains(s, `rc bucket create --ignore-existing "local/$BUCKET"`) {
			t.Errorf("%s: the bucket is spliced into the script, or not read from $BUCKET:\n%s", c.bucket, s)
		}
	}
	for _, bad := range []string{`acme.x"; rc rb --force local/adhar-backups; echo "`, "acme.$(id)", "acme.`id`", "acme.X", "acme..x", "ab", "192.168.1.1", strings.Repeat("a", 64)} {
		_, err := tryRenderGoTemplate(t, tkStorage("shop-dev", bad, acme, true), tkStorageComp...)
		requireRefusal(t, "bucket "+bad, err, "not a valid S3 bucket name")
		_, err = tryRenderGoTemplate(t, tkStorage("shop-dev", bad, acme, false), tkStorageComp...)
		requireRefusal(t, "bucket "+bad+" on the first call", err, "not a valid S3 bucket name")
	}
	_, err := tryRenderGoTemplate(t, tkStorage("shop-dev", "invoices", acme, true), tkStorageComp...)
	requireRefusal(t, "bucket without the organisation prefix", err, "acme.<name>")
	_, err = tryRenderGoTemplate(t, tkStorage("shop-dev", "globex.invoices", acme, true), tkStorageComp...)
	requireRefusal(t, "another organisation's prefix", err, "acme.<name>")
	_, err = tryRenderGoTemplate(t, tkStorage("scratch", "acme.invoices", map[string]any{}, true), tkStorageComp...)
	requireRefusal(t, "unlabelled tenant namespace", err, "carries no organisation")
	_, err = tryRenderGoTemplate(t, tkStorage("shop-dev", "acme.backups", acme, true), tkStorageComp...)
	requireRefusal(t, "the organisation's backup bucket", err, "backup bucket")
	// First call: the organisation is not known yet, a valid name is not refused.
	if _, err := tryRenderGoTemplate(t, tkStorage("shop-dev", "acme.invoices", nil, false), tkStorageComp...); err != nil {
		t.Errorf("first call refused: %v", err)
	}
}

/* ───────────────────────────── 6. Application dashboard ───────────────────────────── */

// The dashboard ConfigMap `app-dashboard-<name>` lives in adhar-system, shared
// by every organisation. An application must never adopt one another
// organisation's (or another project's) application composed: it composes it
// only when it is absent, already its own composed resource, or labelled for
// the same organisation and project.
func TestAnApplicationNeverAdoptsAnotherTenantsDashboard(t *testing.T) {
	comp := []string{"compositions", "apps", "argocd-multienv.yaml"}
	render := func(existing map[string]any, observedDashboard bool) []map[string]any {
		t.Helper()
		req := applicationRequest(t, "cart", "")
		var items []map[string]any
		if existing != nil {
			items = append(items, map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]any{"name": "app-dashboard-cart", "namespace": "adhar-system", "labels": existing}})
		}
		withExtras(req, map[string][]map[string]any{"dashboardConfigMap": items})
		if observedDashboard {
			req["observed"].(map[string]any)["resources"].(map[string]any)["dashboard"] = map[string]any{"resource": map[string]any{}}
		}
		return renderGoTemplate(t, req, comp...)
	}
	ours := map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "shop", "adhar.io/application": "cart"}
	for _, c := range []struct {
		what     string
		existing map[string]any
		observed bool
		compose  bool
	}{
		{"absent", nil, false, true},
		{"its own (labels)", ours, false, true},
		{"its own (composed)", map[string]any{"adhar.io/organisation": "globex"}, true, true},
		{"another organisation's", map[string]any{"adhar.io/organisation": "globex", "adhar.io/project": "store", "adhar.io/application": "cart"}, false, false},
		{"another project's", map[string]any{"adhar.io/organisation": "acme", "adhar.io/project": "store", "adhar.io/application": "cart"}, false, false},
		{"unlabelled", map[string]any{}, false, false},
	} {
		docs := render(c.existing, c.observed)
		tkRequires(t, c.what, docs, "dashboardConfigMap", "app-dashboard-cart", "adhar-system")
		got := composedManifest(docs, "ConfigMap", "app-dashboard-cart") != nil
		if got != c.compose {
			t.Errorf("%s: dashboard composed = %v, want %v", c.what, got, c.compose)
		}
		if !c.compose {
			found := false
			for _, d := range docs {
				for _, cond := range toSlice(d["conditions"]) {
					if m, _ := cond.(map[string]any); m["type"] == "Dashboard" && m["status"] == "False" {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("%s: no Dashboard=False condition says why the dashboard is missing", c.what)
			}
		}
	}
}

/* ───────────────────────────── the platform's own uses ───────────────────────────── */

// The shipped examples of these kinds render through the hardened
// compositions in a namespace labelled for their organisation.
func TestHardenedKindExamplesStillRender(t *testing.T) {
	dir := examplesDir(t)
	cases := map[string][]string{
		"agent-workload.yaml": tkAgentComp,
		"table.yaml":          tkTableComp,
		"storage.yaml":        tkStorageComp,
	}
	for file, comp := range cases {
		for _, doc := range readYAMLDocs(t, dir+"/"+file) {
			ns := toString(dig(doc, "metadata", "namespace"))
			org := toString(dig(doc, "spec", "parameters", "organisation"))
			if org == "" {
				org = "acme"
			}
			req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": doc}, "resources": map[string]any{}}}
			extras := map[string][]map[string]any{"tenantNamespace": {tkOrgNS(ns, org)}}
			if _, err := tryRenderGoTemplate(t, withExtras(req, extras), comp...); err != nil {
				t.Errorf("examples/%s no longer renders in a namespace of organisation %s: %v", file, org, err)
			}
		}
	}
}
