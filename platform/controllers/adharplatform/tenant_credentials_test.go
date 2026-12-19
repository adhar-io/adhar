package adharplatform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Tenants hold only their OWN delivery credentials (2026-11-29).
//
// Until then the Project composition materialised the platform's Gitea ADMIN
// and Harbor ADMIN passwords into every project namespace as kargo-git and
// kargo-image, through the `platform-delivery` store. A team has `admin` in its
// project namespace, so it can read every Secret there: on the DigitalOcean
// cluster an impersonated ws-team member could `get secret kargo-git`, whose
// username and password hashed identically to `gitea-credential`. Any team
// member was Gitea and Harbor administrator of the whole platform — every
// tenant's code, the platform's own GitOps repositories, every image.

// The platform's own credentials, which no tenant-facing path may hand out.
var platformAdminSecrets = []string{"gitea-credential", "gitea-ci-creds", "harbor-push", "harbor-core", "gitea-admin-secret", "root-creds", "rabbitmq"}

func renderOrganisation(t *testing.T, observed map[string]any) []map[string]any {
	t.Helper()
	req := tenancyRequest("Organisation", tenancyTestOrg, map[string]any{"name": tenancyTestOrg})
	if observed != nil {
		req["observed"].(map[string]any)["resources"] = observed
	}
	return renderGoTemplate(t, req, "compositions", "organisation", "local.yaml")
}

func renderShopProject(t *testing.T) []map[string]any {
	t.Helper()
	return renderGoTemplate(t, tenancyRequest("Project", "shop", map[string]any{
		"name": "shop", "organisation": tenancyTestOrg, "team": tenancyTestTeam,
	}), "compositions", "project", "local.yaml")
}

func TestKargoInAProjectUsesItsOrganisationsOwnCredentials(t *testing.T) {
	docs := renderShopProject(t)
	for _, name := range []string{"kargo-git", "kargo-image"} {
		es := composedManifest(docs, "ExternalSecret", name)
		if es == nil {
			t.Fatalf("the Project composes no ExternalSecret %s", name)
		}
		if store := dig(es, "spec", "secretStoreRef", "name"); store != "tenant-acme" {
			t.Errorf("%s reads through store %v; it must be the organisation's own store tenant-acme", name, store)
		}
		for _, d := range toSlice(dig(es, "spec", "data")) {
			key := toString(dig(d.(map[string]any), "remoteRef", "key"))
			if key != "tenant-acme-delivery" {
				t.Errorf("%s reads remote key %q; it may read only the organisation's delivery Secret", name, key)
			}
		}
	}
}

// No composition the tenancy hierarchy renders may point an ExternalSecret at a
// platform admin credential, through any store.
func TestNoTenantCompositionReadsAPlatformAdminCredential(t *testing.T) {
	renders := map[string][]map[string]any{
		"project":      renderShopProject(t),
		"organisation": renderOrganisation(t, nil),
		"environment": renderGoTemplate(t, tenancyRequest("Environment", "shop-dev", map[string]any{
			"name": "shop-dev", "tier": "dev", "environment": "dev", "organisation": tenancyTestOrg,
			"team": tenancyTestTeam, "project": "shop", "access": "admin",
		}), "compositions", "env", "local.yaml"),
	}
	for what, docs := range renders {
		for _, es := range manifestsOfKind(docs, "ExternalSecret") {
			raw, _ := json.Marshal(es)
			for _, s := range platformAdminSecrets {
				if strings.Contains(string(raw), `"key":"`+s+`"`) {
					t.Errorf("%s: ExternalSecret %v in %v reads platform credential %s", what, dig(es, "metadata", "name"), dig(es, "metadata", "namespace"), s)
				}
			}
		}
	}
}

func TestEachOrganisationHasAStoreThatServesOnlyItself(t *testing.T) {
	docs := renderOrganisation(t, nil)
	store := composedManifest(docs, "ClusterSecretStore", "tenant-acme")
	if store == nil {
		t.Fatal("the Organisation composes no ClusterSecretStore tenant-acme")
	}
	conds := toSlice(dig(store, "spec", "conditions"))
	if len(conds) != 1 {
		t.Fatalf("store conditions %v; want exactly one namespaceSelector", conds)
	}
	exprs := map[string][]string{}
	for _, e := range toSlice(dig(conds[0].(map[string]any), "namespaceSelector", "matchExpressions")) {
		m := e.(map[string]any)
		if m["operator"] != "In" {
			t.Errorf("selector %v: only In narrows a store; NotIn/Exists would widen it", m)
		}
		exprs[toString(m["key"])] = toStrings(m["values"])
	}
	if strings.Join(exprs["adhar.io/organisation"], ",") != "acme" {
		t.Errorf("the store serves organisations %v; it must serve only acme", exprs["adhar.io/organisation"])
	}
	// `preview`: a pull request's namespace of the same organisation pulls its image.
	if strings.Join(exprs["adhar.io/plane"], ",") != "workload,preview" {
		t.Errorf("the store serves planes %v; want workload and preview", exprs["adhar.io/plane"])
	}
	sa := toString(dig(store, "spec", "provider", "kubernetes", "auth", "serviceAccount", "name"))
	role := composedManifest(docs, "Role", sa)
	if role == nil {
		t.Fatalf("no Role %s for the store's identity", sa)
	}
	for _, r := range toSlice(role["rules"]) {
		m := r.(map[string]any)
		if strings.Join(toStrings(m["resources"]), ",") != "secrets" {
			continue
		}
		if names := strings.Join(toStrings(m["resourceNames"]), ","); names != "tenant-acme-delivery,tenant-acme-packages" {
			t.Errorf("the store's identity may read secrets %q; it must be exactly tenant-acme-delivery and tenant-acme-packages", names)
		}
		if v := strings.Join(toStrings(m["verbs"]), ","); v != "get" {
			t.Errorf("the store's identity has %q on secrets; want get only", v)
		}
	}
	if st := docOfKind(docs, "Organisation"); dig(st, "status", "deliveryStore") != "tenant-acme" {
		t.Errorf("status.deliveryStore = %v; the Project reads the store's name by convention, publish it", dig(st, "status", "deliveryStore"))
	}
}

func organisationSetupJob(t *testing.T, docs []map[string]any) (obj, job map[string]any) {
	t.Helper()
	for _, d := range docs {
		if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil && m["kind"] == "Job" {
			if obj != nil {
				t.Fatal("more than one setup Job")
			}
			obj, job = d, m
		}
	}
	if job == nil {
		t.Fatal("the Organisation composes no setup Job")
	}
	return obj, job
}

func TestTheOrganisationSetupJobIsScopedAndReadyOnlyOnSuccess(t *testing.T) {
	docs := renderOrganisation(t, nil)
	obj, job := organisationSetupJob(t, docs)
	if dig(job, "metadata", "namespace") != "adhar-system" {
		t.Errorf("the setup Job runs in %v; the admin credentials it uses exist only in adhar-system", dig(job, "metadata", "namespace"))
	}
	if _, ttl := job["spec"].(map[string]any)["ttlSecondsAfterFinished"]; ttl {
		t.Error("the setup Job is TTL-deleted; Crossplane would recreate it and re-run it every few minutes (the old raw Job did)")
	}
	if dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "False" {
		t.Error("the Organisation reads Ready before its setup Job ran")
	}
	res := toString(dig(obj, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name"))
	done := renderOrganisation(t, map[string]any{res: map[string]any{"resource": map[string]any{"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": map[string]any{"succeeded": 1}}}}}}})
	obj2, _ := organisationSetupJob(t, done)
	if dig(obj2, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "True" {
		t.Error("the setup Job succeeded and the Organisation is still not Ready")
	}
	if dig(docOfKind(done, "Organisation"), "status", "phase") != "Provisioned" || dig(docOfKind(docs, "Organisation"), "status", "phase") == "Provisioned" {
		t.Error("status.phase must read Provisioned only once the setup Job succeeded")
	}

	sa := toString(dig(job, "spec", "template", "spec", "serviceAccountName"))
	role := composedManifest(docs, "Role", sa)
	if sa == "" || role == nil {
		t.Fatalf("the setup Job runs as %q with no Role of its own", sa)
	}
	for _, r := range toSlice(role["rules"]) {
		m := r.(map[string]any)
		verbs := strings.Join(toStrings(m["verbs"]), ",")
		names := strings.Join(toStrings(m["resourceNames"]), ",")
		if verbs != "create" && names != "tenant-acme-delivery,app-ci-acme-registry" {
			t.Errorf("the setup Job may %s secrets %q; beyond create it may touch only the delivery credentials and the build robot's", verbs, names)
		}
		if strings.Contains(verbs, "list") || strings.Contains(verbs, "delete") {
			t.Errorf("the setup Job may %s secrets", verbs)
		}
	}
}

func TestTheOrganisationCredentialsReachOnlyTheOrganisation(t *testing.T) {
	_, job := organisationSetupJob(t, renderOrganisation(t, nil))
	c := firstContainer(t, job)
	script := strings.Join(toStrings(c["args"]), "\n")
	f := filepath.Join(t.TempDir(), "setup.sh")
	if err := os.WriteFile(f, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", f).CombinedOutput(); err != nil {
		t.Fatalf("the setup script is not valid sh: %v\n%s", err, out)
	}
	// The delivery team starts with NO repositories: each Repository adds its
	// own, so the platform's GitOps repositories in `adhar` are never reachable.
	if !strings.Contains(script, `"includes_all_repositories":false`) || strings.Contains(script, `"includes_all_repositories":true`) {
		t.Error("the delivery team must not include all repositories; the platform's packages/environments repositories live in the adhar organisation")
	}
	if !strings.Contains(script, `"scopes":["write:repository","read:user"]`) {
		t.Error("the bot's token must be scoped write:repository (+read:user to verify itself), never all or admin")
	}
	for _, bad := range []string{`"permission":"admin"`, `"permission":"owner"`, `write:admin`, `"scopes":["all"]`} {
		if strings.Contains(script, bad) {
			t.Errorf("the setup script grants %s", bad)
		}
	}
	// The delivery robot only pulls and lists, in its own project and the public
	// library. The build robot is the one that pushes, and CI alone holds it:
	// TestAnOrganisationsBuildRobotPushesToItsOwnProjectOnly runs that part.
	i, j := strings.Index(script, "# ── Harbor: the robot this organisation's builds push with"), strings.Index(script, "# ── RabbitMQ: the organisation's virtual host")
	if i < 0 || j < i {
		t.Fatal("cannot find the build robot's part of the setup script; update this guard")
	}
	script = script[:i] + script[j:]
	if !strings.Contains(script, `PULL='[{"resource":"repository","action":"pull"},{"resource":"repository","action":"list"},{"resource":"artifact","action":"read"},{"resource":"artifact","action":"list"},{"resource":"tag","action":"list"}]'`) {
		t.Error("the Harbor robot's permission set is not the pull/list-only set")
	}
	for _, bad := range []string{`"action":"push"`, `"action":"delete"`, `"action":"create"`, `"action":"update"`} {
		if strings.Contains(script, bad) {
			t.Errorf("the Harbor robot is granted %s", bad)
		}
	}
	if strings.Contains(script, "set -x") {
		t.Error("the setup script traces itself; it handles the admin passwords and the new token")
	}
	env := envOf(c)
	if env["SECRET"] != "tenant-acme-delivery" || env["ORG"] != "acme" || env["BOT"] != "delivery-acme" {
		t.Errorf("SECRET=%q ORG=%q BOT=%q", env["SECRET"], env["ORG"], env["BOT"])
	}
}

// Every ClusterSecretStore that serves tenant namespaces may reach only named,
// non-administrative Secrets.
func TestNoTenantFacingStoreServesAPlatformAdminCredential(t *testing.T) {
	raw := readStackFile(t, "security/external-secrets/manifests/platform-store.yaml")
	roles := map[string][]string{}
	type store struct{ name, sa string }
	var stores []store
	for _, doc := range strings.Split(raw, "\n---") {
		var m map[string]any
		if yaml.Unmarshal([]byte(doc), &m) != nil || m == nil {
			continue
		}
		switch m["kind"] {
		case "Role":
			for _, r := range toSlice(m["rules"]) {
				rm := r.(map[string]any)
				if strings.Join(toStrings(rm["resources"]), ",") == "secrets" {
					roles[toString(dig(m, "metadata", "name"))] = append(roles[toString(dig(m, "metadata", "name"))], toStrings(rm["resourceNames"])...)
				}
			}
		case "ClusterSecretStore":
			for _, c := range toSlice(dig(m, "spec", "conditions")) {
				if dig(c.(map[string]any), "namespaceSelector") != nil {
					stores = append(stores, store{toString(dig(m, "metadata", "name")), toString(dig(m, "spec", "provider", "kubernetes", "auth", "serviceAccount", "name"))})
				}
			}
		}
	}
	if !strings.Contains(raw, "kind: ClusterSecretStore") {
		t.Fatal("platform-store.yaml declares no store at all; the scan is not reading it")
	}
	// Since 2026-11-29 there are none: each organisation has its own store
	// (TestEachOrganisationHasAStoreThatServesOnlyItself). Any that returns is
	// held to the rule below.
	for _, s := range stores {
		names := roles[s.sa]
		if len(names) == 0 {
			t.Errorf("tenant-facing store %s's identity %s has no resourceNames-restricted secret rule", s.name, s.sa)
		}
		for _, n := range names {
			for _, admin := range platformAdminSecrets {
				if n == admin {
					t.Errorf("tenant-facing store %s serves %s, a platform admin credential, to every workload namespace", s.name, n)
				}
			}
		}
	}
}

// Tenant object storage uses the ORGANISATION's own RustFS identity (2026-11-29).
// Every composition that gives a tenant namespace an S3 credential — a Bucket, a
// database's backups, a graph/document/search backup — must render, for a tenant
// namespace, with no reference to RustFS's root credential and no shared platform
// store; a tenant's backups go to the organisation's own bucket `<org>.backups`
// (2026-12-10): under the old adhar-backups/<org>/ prefix no tenant database ever
// archived, because barman's HeadBucket needs a listing right RustFS grants only
// over the whole bucket (TestTenantBackupsGoToTheOrganisationsOwnBucket).
func TestTenantObjectStorageNeverUsesTheRootCredential(t *testing.T) {
	cases := []struct {
		file, kind, prefix string
		params             map[string]any
	}{
		{"bucket/local-rustfs.yaml", "Bucket", "", map[string]any{"organisation": "acme"}},
		{"database/local-cnpg.yaml", "Database", "s3://acme.backups/cnpg/", map[string]any{"organisation": "acme"}},
		{"graph/neo4j.yaml", "GraphDatabase", "s3://acme.backups/neo4j/", map[string]any{"organisation": "acme"}},
		{"nosql/mongodb-operator.yaml", "NoSqlDatabase", "s3://acme.backups/mongodb/", map[string]any{"organisation": "acme", "databases": []any{map[string]any{"name": "orders"}}}},
		{"search/opensearch-operator.yaml", "Search", "s3://acme.backups/opensearch/shop-dev/", map[string]any{"organisation": "acme"}},
	}
	for _, c := range cases {
		req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": c.kind,
			"metadata": map[string]any{"name": "data1", "namespace": "shop-dev"},
			"spec":     map[string]any{"parameters": c.params},
		}}}}
		parts := append([]string{"compositions"}, strings.Split(c.file, "/")...)
		docs := renderGoTemplate(t, req, parts...)
		// Only what lands IN the tenant namespace: a setup Job the composition runs
		// in adhar-system holds the root credential by design (no tenant reads it).
		var inTenant []map[string]any
		for _, d := range docs {
			obj := d
			if m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any); m != nil {
				obj = m
			}
			if dig(obj, "metadata", "namespace") == "shop-dev" {
				inTenant = append(inTenant, obj)
			}
		}
		if len(inTenant) == 0 {
			t.Fatalf("%s composed nothing into the tenant namespace; the scan would pass vacuously", c.file)
		}
		raw, _ := json.Marshal(inTenant)
		out := string(raw)
		all, _ := json.Marshal(docs)
		if strings.Contains(string(all), `"platform-object-storage"`) {
			t.Errorf("%s still names the removed platform-object-storage store", c.file)
		}
		for _, bad := range []string{`"root-creds"`, `"platform-object-storage"`, `"name":"platform"`} {
			if strings.Contains(out, bad) {
				t.Errorf("%s in a tenant namespace references %s; it must use the organisation's tenant-acme store and its own object-store identity", c.file, bad)
			}
		}
		if !strings.Contains(out, `"tenant-acme"`) || !strings.Contains(out, `"tenant-acme-delivery"`) {
			t.Errorf("%s in a tenant namespace does not read the organisation's store tenant-acme / Secret tenant-acme-delivery", c.file)
		}
		if c.prefix != "" && !strings.Contains(string(all), c.prefix) {
			t.Errorf("%s backs up outside %s, the organisation's own bucket", c.file, c.prefix)
		}
	}
	// A tenant Bucket is named <org>.<name>, and one named for another organisation is refused.
	docs := renderGoTemplate(t, map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Bucket",
		"metadata": map[string]any{"name": "invoices", "namespace": "shop-dev"},
		"spec":     map[string]any{"parameters": map[string]any{"organisation": "acme"}},
	}}}}, "compositions", "bucket", "local-rustfs.yaml")
	if st := docOfKind(docs, "Bucket"); dig(st, "status", "bucket") != "acme.invoices" {
		t.Errorf("a tenant Bucket is named %v; want acme.invoices (the dot keeps acme-corp's buckets out of acme's policy)", dig(st, "status", "bucket"))
	}
}

// The organisation's RustFS policy names only `<org>.*` and adhar-backups/<org>/.
// `<org>-*` would also match the buckets of an organisation called `<org>-corp`
// (organisation names may hold hyphens, never dots); a bare `*` is everything.
func TestTheOrganisationObjectStorePolicyReachesOnlyTheOrganisation(t *testing.T) {
	_, job := organisationSetupJob(t, renderOrganisation(t, nil))
	var policy string
	for _, c := range toSlice(dig(job, "spec", "template", "spec", "initContainers")) {
		if env := envOf(c.(map[string]any)); env["S3_POLICY"] != "" {
			policy = env["S3_POLICY"]
			if env["S3_USER"] != "org-acme" {
				t.Errorf("the object-store user is %q, want org-acme", env["S3_USER"])
			}
		}
	}
	if policy == "" {
		t.Fatal("the setup Job creates no object-store policy")
	}
	var doc struct {
		Statement []struct {
			Effect    string
			Action    []string
			Resource  []string
			Condition map[string]map[string][]string
		}
	}
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatalf("S3_POLICY is not JSON: %v", err)
	}
	allowed := map[string]bool{
		"arn:aws:s3:::acme.*": true, "arn:aws:s3:::acme.*/*": true,
		"arn:aws:s3:::adhar-backups": true, "arn:aws:s3:::adhar-backups/acme/*": true,
	}
	for _, st := range doc.Statement {
		if st.Effect != "Allow" {
			continue
		}
		for _, r := range st.Resource {
			if !allowed[r] {
				t.Errorf("the organisation's policy reaches %q; only acme.* and adhar-backups/acme/ are allowed", r)
			}
			if r == "arn:aws:s3:::adhar-backups" {
				prefixes := st.Condition["StringLike"]["s3:prefix"]
				for _, p := range prefixes {
					if !strings.HasPrefix(p, "acme") || (p != "acme" && !strings.HasPrefix(p, "acme/")) {
						t.Errorf("listing adhar-backups is allowed for prefix %q; only acme/", p)
					}
				}
				if len(prefixes) == 0 {
					t.Error("listing adhar-backups is allowed without a prefix condition: every organisation's backup keys would be listable")
				}
			}
		}
		for _, a := range st.Action {
			if a == "s3:*" || strings.HasPrefix(a, "admin:") || a == "s3:PutBucketPolicy" || a == "s3:DeleteBucket" {
				t.Errorf("the organisation's policy grants %s", a)
			}
		}
	}
}

// The organisation is the NAMESPACE's (label adhar.io/organisation, set by the
// platform), never a parameter: a resource in acme's namespace that says
// `organisation: globex` must still use acme's store and bucket prefix, or a team
// could aim at another organisation's credentials (refused by that store, so it
// silently gets none) — and a missing parameter must not fall back to `adhar`.
func TestTenantResourcesTakeTheOrganisationFromTheirNamespace(t *testing.T) {
	ns := map[string]any{"tenantNamespace": map[string]any{"items": []any{map[string]any{"resource": map[string]any{
		"metadata": map[string]any{"name": "shop-dev", "labels": map[string]any{"adhar.io/organisation": "acme"}},
	}}}}}
	for _, c := range []struct{ file, kind string }{
		{"bucket/local-rustfs.yaml", "Bucket"},
		{"database/local-cnpg.yaml", "Database"},
		{"graph/neo4j.yaml", "GraphDatabase"},
		{"search/opensearch-operator.yaml", "Search"},
	} {
		req := map[string]any{
			"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
				"apiVersion": "platform.adhar.io/v1alpha1", "kind": c.kind,
				"metadata": map[string]any{"name": "data1", "namespace": "shop-dev"},
				"spec":     map[string]any{"parameters": map[string]any{"organisation": "globex", "bucketName": "acme.data1"}},
			}}},
			"extraResources": ns,
		}
		docs := renderGoTemplate(t, req, append([]string{"compositions"}, strings.Split(c.file, "/")...)...)
		raw, _ := json.Marshal(docs)
		out := string(raw)
		if strings.Contains(out, "tenant-globex") || !strings.Contains(out, `"tenant-acme"`) {
			t.Errorf("%s: the organisation parameter (globex) overrode the namespace's (acme)", c.file)
		}
		var asked bool
		for _, d := range docs {
			if d["kind"] == "ExtraResources" && dig(d, "requirements", "tenantNamespace", "matchName") == "shop-dev" {
				asked = true
			}
		}
		if !asked {
			t.Errorf("%s does not ask for its namespace, so it can never read the organisation label", c.file)
		}
	}
}

// Tenant backups go to the organisation's OWN bucket (2026-12-10). On the
// T6-12 drill cluster every tenant CNPG cluster reported
// ContinuousArchivingFailing and had never archived a WAL segment: barman
// checks its bucket with HeadBucket, and RustFS authorises HeadBucket on
// adhar-backups only with an UNCONDITIONED s3:ListBucket — tried live with
// prefix-conditioned, deny-outside-prefix, GetBucketLocation-only and
// s3:HeadBucket grants (all 403) and StringLikeIfExists (passes, but lists every
// organisation's keys). The organisation's identity owns `<org>.*` outright, and
// barman archived there within a minute.
func TestTenantBackupsGoToTheOrganisationsOwnBucket(t *testing.T) {
	_, job := organisationSetupJob(t, renderOrganisation(t, nil))
	var created bool
	for _, c := range toSlice(dig(job, "spec", "template", "spec", "initContainers")) {
		cm := c.(map[string]any)
		if envOf(cm)["S3_BACKUP_BUCKET"] == "acme.backups" {
			args, _ := json.Marshal(cm["args"])
			created = strings.Contains(string(args), `rc mb --ignore-existing \"local/$S3_BACKUP_BUCKET\"`)
		}
	}
	if !created {
		t.Error("the organisation's setup Job does not create its backup bucket acme.backups; every tenant backup would fail on a missing bucket")
	}

	render := func(file, kind, ns string, params map[string]any) (string, error) {
		docs, err := renderGoTemplateErr(t, map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": kind,
			"metadata": map[string]any{"name": "data1", "namespace": ns},
			"spec":     map[string]any{"parameters": params},
		}}}}, append([]string{"compositions"}, strings.Split(file, "/")...)...)
		raw, _ := json.Marshal(docs)
		return string(raw), err
	}
	for _, c := range []struct{ file, kind, key string }{
		{"database/local-cnpg.yaml", "Database", "backupBucket"},
		{"graph/neo4j.yaml", "GraphDatabase", "backup.bucket"},
		{"nosql/mongodb-operator.yaml", "NoSqlDatabase", "backup.bucket"},
		{"search/opensearch-operator.yaml", "Search", "snapshots.bucket"},
	} {
		with := func(bucket string) map[string]any {
			p := map[string]any{"organisation": "acme", "databases": []any{map[string]any{"name": "orders"}}}
			if k, sub, nested := strings.Cut(c.key, "."); nested {
				p[k] = map[string]any{sub: bucket}
			} else {
				p[c.key] = bucket
			}
			return p
		}
		// The XRD defaults the bucket to adhar-backups: a tenant gets its own.
		out, err := render(c.file, c.kind, "shop-dev", with("adhar-backups"))
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		if strings.Contains(out, "adhar-backups") || !strings.Contains(out, "acme.backups") {
			t.Errorf("%s: a tenant's backups are not in acme.backups", c.file)
		}
		// Another bucket of the organisation is honoured; anyone else's is refused.
		if out, err := render(c.file, c.kind, "shop-dev", with("acme.archive")); err != nil || !strings.Contains(out, "acme.archive") {
			t.Errorf("%s: a tenant naming its organisation's bucket acme.archive is not honoured (%v)", c.file, err)
		}
		for _, foreign := range []string{"globex.backups", "acme-corp.backups", "scratch"} {
			if _, err := render(c.file, c.kind, "shop-dev", with(foreign)); err == nil {
				t.Errorf("%s: a tenant may back up into %s, which its identity cannot reach", c.file, foreign)
			}
		}
		// The platform keeps the shared bucket and the root credential.
		if out, err := render(c.file, c.kind, "adhar-system", with("adhar-backups")); err != nil || !strings.Contains(out, "adhar-backups") || strings.Contains(out, "adhar.backups") {
			t.Errorf("%s: a platform database moved off adhar-backups (%v)", c.file, err)
		}
	}

	// A tenant Bucket may not take the organisation's backup bucket's name.
	ns := map[string]any{"tenantNamespace": map[string]any{"items": []any{map[string]any{"resource": map[string]any{
		"metadata": map[string]any{"name": "shop-dev", "labels": map[string]any{"adhar.io/organisation": "acme"}},
	}}}}}
	for name, refused := range map[string]bool{"backups": true, "backups2": false, "invoices": false} {
		_, err := renderGoTemplateErr(t, map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Bucket",
			"metadata": map[string]any{"name": name, "namespace": "shop-dev"},
			"spec":     map[string]any{"parameters": map[string]any{}},
		}}}, "extraResources": ns}, "compositions", "bucket", "local-rustfs.yaml")
		if (err != nil) != refused {
			t.Errorf("a tenant Bucket %q: refused=%v, want %v (%v)", name, err != nil, refused, err)
		}
	}
}
