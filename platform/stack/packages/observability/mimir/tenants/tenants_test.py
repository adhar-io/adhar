"""Tests for reconcile.py (design 0030 §4). Run: python3 -m unittest -v (here).

Go runs these too: platform/controllers/adharplatform/observability_tenancy_test.go
(TestObservabilityTenantsReconcilerPassesItsTests).
"""
import json
import os
import re
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import reconcile  # noqa: E402


def ns(name, **labels):
    return {"metadata": {"name": name, "labels": labels}}


def components(module):
    """{label: body} of every mimir.rules.kubernetes in a rendered module."""
    out = {}
    for m in re.finditer(r'mimir\.rules\.kubernetes "([^"]+)" \{(.*?)\n\t\}', module, re.S):
        out[m.group(1)] = m.group(2)
    return out


class Organisations(unittest.TestCase):
    def test_the_console_label_wins_like_orgOfLabels(self):
        self.assertEqual(reconcile.org_of({"adhar.io/org": "a", "adhar.io/organisation": "b"}), "a")
        self.assertEqual(reconcile.org_of({"adhar.io/organisation": "b"}), "b")
        self.assertIsNone(reconcile.org_of({"adhar.io/team": "x"}))
        self.assertIsNone(reconcile.org_of(None))

    def test_a_label_that_is_not_a_slug_never_reaches_the_module(self):
        evil = 'acme",\n}\nmimir.rules.kubernetes "x" {\n tenant_id = "globex'
        orgs, rejected = reconcile.organisations([
            ns("a-dev", **{"adhar.io/organisation": "acme"}),
            ns("a-test", **{"adhar.io/organisation": "acme"}),
            ns("evil", **{"adhar.io/organisation": evil}),
            ns("pipe", **{"adhar.io/org": "acme|globex"}),
            ns("kube-system"),
        ])
        self.assertEqual(orgs, ["acme"])
        self.assertEqual(sorted(rejected), sorted([evil, "acme|globex"]))
        with self.assertRaises(ValueError):
            reconcile.render_module(["acme", evil])


class Module(unittest.TestCase):
    def setUp(self):
        self.module = reconcile.render_module(["acme", "globex-corp", "adhar"])
        self.comps = components(self.module)

    def test_each_organisation_is_loaded_into_its_own_tenant_and_nothing_else(self):
        for org in ("acme", "globex-corp"):
            ident = org.replace("-", "_")
            for kind in ("console", "organisation", "every"):
                body = self.comps[f"{kind}_{ident}"]
                self.assertIn(f'tenant_id              = "{org}"', body)
                # Its alerts are filed under it whatever the rule wrote.
                self.assertIn(f'"adhar_ruler_tenant" = "{org}"', body)
                self.assertIn(f'"organisation"       = "{org}"', body)
                self.assertIn('name       = "cluster"', body)
            self.assertIn(f'"adhar.io/org" = "{org}"', self.comps[f"console_{ident}"])
            self.assertIn(f'"adhar.io/organisation" = "{org}"', self.comps[f"organisation_{ident}"])
            self.assertIn('key      = "adhar.io/org"\n\t\t\t\toperator = "DoesNotExist"',
                          self.comps[f"organisation_{ident}"])

    def test_only_the_platform_rules_marked_every_are_copied_into_each_tenant(self):
        body = self.comps["every_acme"]
        self.assertIn(f'"kubernetes.io/metadata.name" = "{reconcile.NAMESPACE}"', body)
        self.assertIn('"adhar.io/rules-tenants" = "every"', body)
        # The platform's own copy is the loader's static platform_unowned.
        self.assertNotIn("every_adhar", self.comps)

    def test_no_loader_prefix_is_a_prefix_of_another(self):
        # mimir.rules.kubernetes deletes every Mimir namespace matching
        # ^<prefix>.+<uuid>$ that it does not declare (alloy v1.21.3
        # isManagedMimirNamespace): an overlapping prefix deletes a sibling's rules.
        prefixes = set(re.findall(r'string\.format\("adhar-%s-([a-z]+)"', self.module)) | {"unowned"}
        self.assertEqual(prefixes, {"console", "organisation", "every", "unowned"})
        for a in prefixes:
            for b in prefixes:
                if a != b:
                    self.assertFalse(b.startswith(a), f"{a} is a prefix of {b}")

    def test_no_organisation_yields_a_module_the_loader_can_still_import(self):
        empty = reconcile.render_module([])
        self.assertIn('declare "organisations"', empty)
        self.assertEqual(components(empty), {})


class Traces(unittest.TestCase):
    def setUp(self):
        self.module = reconcile.render_module(["acme", "globex-corp", "adhar"])

    def test_each_organisation_gets_a_filter_and_an_exporter_under_its_own_tenant(self):
        for org in ("acme", "globex-corp"):
            ident = org.replace("-", "_")
            f = re.search(rf'otelcol\.processor\.filter "traces_{ident}" \{{(.*?)\n\t\}}', self.module, re.S).group(1)
            # Everything that is not this organisation's is dropped.
            self.assertIn(f'span = ["resource.attributes[\\"adhar.organisation\\"] != \\"{org}\\""]', f)
            self.assertIn(f"traces = [otelcol.exporter.otlphttp.traces_{ident}.input]", f)
            e = re.search(rf'otelcol\.exporter\.otlphttp "traces_{ident}" \{{(.*?)\n\t\}}', self.module, re.S).group(1)
            self.assertIn(f'headers  = {{ "X-Scope-OrgID" = "{org}" }}', e)
            self.assertIn("endpoint = argument.tempo.value", e)

    def test_the_platform_pipeline_is_the_loaders_not_the_modules(self):
        self.assertNotIn("traces_adhar", self.module)
        self.assertIn("value = [otelcol.processor.filter.traces_acme.input, "
                      "otelcol.processor.filter.traces_globex_corp.input]", self.module)
        self.assertIn('export "traces" {\n\t\tvalue = []\n\t}', reconcile.render_module([]))


class Datasources(unittest.TestCase):
    def test_staff_read_every_tenant_and_the_legacy_one(self):
        self.assertEqual(reconcile.tenant_header("anonymous", ["acme", "adhar", "globex"]),
                         "adhar|anonymous|acme|globex")
        ds = json.loads(reconcile.render_datasources(["acme"], mimir=True, loki=True, tempo=True))["datasources"]
        by_uid = {d["uid"]: d for d in ds}
        self.assertEqual(set(by_uid), {"mimir", "loki", "tempo"})
        self.assertEqual(by_uid["tempo"]["secureJsonData"]["httpHeaderValue1"], "adhar|single-tenant|acme")
        self.assertEqual(by_uid["tempo"]["jsonData"]["serviceMap"], {"datasourceUid": "mimir"})
        self.assertEqual(by_uid["mimir"]["jsonData"]["httpHeaderName1"], "X-Scope-OrgID")
        self.assertEqual(by_uid["mimir"]["secureJsonData"]["httpHeaderValue1"], "adhar|anonymous|acme")
        self.assertEqual(by_uid["loki"]["secureJsonData"]["httpHeaderValue1"], "adhar|fake|acme")

    def test_a_backend_that_is_not_installed_gets_no_datasource(self):
        ds = json.loads(reconcile.render_datasources([], mimir=False, loki=True))["datasources"]
        self.assertEqual([d["uid"] for d in ds], ["loki"])


class GrafanaOrgs(unittest.TestCase):
    def test_members_view_and_admins_edit_their_own_org_and_staff_keep_the_main_org(self):
        mapping = reconcile.org_mapping({"acme": 2, "globex": 3}).split(" ")
        self.assertEqual(mapping[:5], list(reconcile.STAFF_ORG_MAPPING))
        self.assertIn("org-acme:acme:Viewer", mapping)
        self.assertIn("org-acme-admin:acme:Editor", mapping)
        # Never Admin: a Grafana org Admin can edit a datasource's tenant header.
        self.assertFalse([m for m in mapping[5:] if m.endswith(":Admin")])
        with self.assertRaises(ValueError):
            reconcile.org_mapping({"a:b": 4})

    def test_each_org_reads_only_its_own_tenant(self):
        ds = json.loads(reconcile.render_datasources(
            ["acme", "globex"], mimir=True, loki=True, tempo=True, grafana_orgs={"acme": 2, "globex": 3}))["datasources"]
        by_org = {}
        for d in ds:
            by_org.setdefault(d.get("orgId"), {})[d["uid"]] = d["secureJsonData"]["httpHeaderValue1"]
        self.assertEqual(by_org[2], {"mimir": "acme", "loki": "acme", "tempo": "acme"})
        self.assertEqual(by_org[3], {"mimir": "globex", "loki": "globex", "tempo": "globex"})
        self.assertEqual(by_org[None]["mimir"], "adhar|anonymous|acme|globex")
        # Org 1 is the staff org; an organisation can never be given it.
        with self.assertRaises(ValueError):
            reconcile.render_datasources(["acme"], True, True, True, {"acme": 1})

    def test_missing_orgs_are_created_and_failures_left_unmapped(self):
        calls = []

        def call(method, path, body=None):
            calls.append((method, path, body))
            if method == "GET":
                return [{"name": "Main Org.", "id": 1}, {"name": "acme", "id": 2}]
            if body["name"] == "broken":
                raise RuntimeError("boom")
            return {"orgId": 7}

        got = reconcile.ensure_grafana_orgs(["acme", "globex", "broken"], call)
        self.assertEqual(got, {"acme": 2, "globex": 7, "adhar": 7})
        self.assertEqual([b["name"] for m, _, b in calls if m == "POST"], ["adhar", "broken", "globex"])



class GrafanaCredential(unittest.TestCase):
    """The credential is read from env once; a process that started before the
    Secret existed must exit rather than run for ever without it."""

    def setUp(self):
        self._saved = (reconcile.GRAFANA_USER, reconcile.GRAFANA_PASSWORD)

    def tearDown(self):
        reconcile.GRAFANA_USER, reconcile.GRAFANA_PASSWORD = self._saved

    def test_an_installed_grafana_without_a_credential_is_reported(self):
        reconcile.GRAFANA_USER, reconcile.GRAFANA_PASSWORD = "", ""
        self.assertTrue(reconcile._grafana_credential_missing(lambda name: True))

    def test_no_grafana_or_a_held_credential_is_not(self):
        reconcile.GRAFANA_USER, reconcile.GRAFANA_PASSWORD = "", ""
        self.assertFalse(reconcile._grafana_credential_missing(lambda name: False))
        reconcile.GRAFANA_USER, reconcile.GRAFANA_PASSWORD = "admin", "secret"
        self.assertFalse(reconcile._grafana_credential_missing(lambda name: True))

    def test_the_loop_exits_instead_of_running_on_without_it(self):
        reconcile.GRAFANA_USER, reconcile.GRAFANA_PASSWORD = "", ""
        saved = reconcile.reconcile, reconcile._service_exists, reconcile.time.sleep
        reconcile.reconcile = lambda: None
        reconcile._service_exists = lambda name: True
        reconcile.time.sleep = lambda s: (_ for _ in ()).throw(AssertionError("looped on without a credential"))
        try:
            self.assertEqual(reconcile.main([]), 1)
        finally:
            reconcile.reconcile, reconcile._service_exists, reconcile.time.sleep = saved


if __name__ == "__main__":
    unittest.main()
