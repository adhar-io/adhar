package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"

	"sigs.k8s.io/yaml"
)

// The shared Gateway admits routes from every namespace, so what stops a team
// from attaching an HTTPRoute for keycloak.<domain> (and taking the sign-in
// POSTs away from Keycloak by a longer path match) is ONE policy:
// security/adhar-kyverno-policies/manifests/tenant-route-hostnames.yaml. Its
// behaviour is proven by the Kyverno fixtures under policy-tests/
// (`make policy-test`); these tests pin the things the fixtures cannot see —
// that it names the CLUSTER's domain once seeded, that it knows the same
// environments as the rest of the platform, and that it stays enforcing.

const (
	tenantRoutePolicyFile = "security/adhar-kyverno-policies/manifests/tenant-route-hostnames.yaml"
	tenantRouteEnvHostDir = "security/adhar-kyverno-policies/policy-tests/tenant-route-hostnames-env-host"
	tenantRouteEnvHost    = "test.adhar.io"
)

func tenantRoutePolicy(t *testing.T, raw string) map[string]any {
	t.Helper()
	for _, doc := range strings.Split(raw, "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("parsing %s: %v", tenantRoutePolicyFile, err)
		}
		if m["kind"] == "ValidatingPolicy" {
			return m
		}
	}
	t.Fatalf("%s holds no ValidatingPolicy", tenantRoutePolicyFile)
	return nil
}

func tenantRouteVariable(t *testing.T, policy map[string]any, name string) string {
	t.Helper()
	for _, v := range toSlice(dig(policy, "spec", "variables")) {
		vm, _ := v.(map[string]any)
		if vm["name"] == name {
			s, _ := vm["expression"].(string)
			return strings.TrimSpace(s)
		}
	}
	t.Fatalf("policy has no variable %q", name)
	return ""
}

// stageTenantRoutePolicy renders the shipped policy exactly as it is seeded into
// Gitea for a platform on host.
func stageTenantRoutePolicy(t *testing.T, host string) string {
	t.Helper()
	shipped := read(t, filepath.Join(stackPackagesDir(t), filepath.FromSlash(tenantRoutePolicyFile)))
	src := t.TempDir()
	mustWrite(t, filepath.Join(src, "policy.yaml"), shipped)
	spec := v1alpha1.BuildCustomizationSpec{Protocol: "https", Host: host, Port: "443"}
	spec.Normalize()
	out, cleanup, err := stageStack(src, spec, spec.TXTOwnerID())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	return read(t, filepath.Join(out, "policy.yaml"))
}

// The domain is written as the local default host so that seeding rewrites it to
// the cluster's real one, like every other hostname in the stack. A literal
// cloud domain would protect nothing anywhere else; a domain that is NOT the
// default host would survive the rewrite and protect nothing on a cloud cluster.
// The env-host fixture runs exactly what a cluster on test.adhar.io is seeded
// with, so it is regenerated here and compared byte for byte.
func TestTenantRoutePolicyFollowsThePlatformHost(t *testing.T) {
	shipped := read(t, filepath.Join(stackPackagesDir(t), filepath.FromSlash(tenantRoutePolicyFile)))
	if got, want := tenantRouteVariable(t, tenantRoutePolicy(t, shipped), "domain"), "'"+globals.DefaultHostName+"'"; got != want {
		t.Fatalf("variables.domain = %s, want %s (the local host the seed rewrites)", got, want)
	}

	staged := stageTenantRoutePolicy(t, tenantRouteEnvHost)
	if got, want := tenantRouteVariable(t, tenantRoutePolicy(t, staged), "domain"), "'"+tenantRouteEnvHost+"'"; got != want {
		t.Fatalf("seeded for host %s, variables.domain = %s, want %s", tenantRouteEnvHost, got, want)
	}
	if strings.Contains(staged, globals.DefaultHostName) {
		t.Errorf("seeded for host %s, the policy still names %s somewhere", tenantRouteEnvHost, globals.DefaultHostName)
	}

	copyPath := filepath.Join(stackPackagesDir(t), filepath.FromSlash(tenantRouteEnvHostDir), "policy-under-test.yaml")
	const header = "# GENERATED: manifests/tenant-route-hostnames.yaml as stageStack seeds it for the\n" +
		"# host test.adhar.io (TestTenantRoutePolicyFollowsThePlatformHost regenerates the\n" +
		"# comparison and fails when this copy drifts; ADHAR_UPDATE_POLICY_COPY=1 rewrites it).\n"
	if os.Getenv("ADHAR_UPDATE_POLICY_COPY") == "1" {
		mustWrite(t, copyPath, header+staged)
	}
	if fixture := read(t, copyPath); fixture != header+staged {
		t.Errorf("%s is not the shipped policy as seeded for %s; regenerate it with "+
			"ADHAR_UPDATE_POLICY_COPY=1 go test ./platform/controllers/adharplatform/ -run TestTenantRoutePolicyFollowsThePlatformHost",
			copyPath, tenantRouteEnvHost)
	}
}

// The policy admits <app>.<env>.<domain> for the platform's environments when a
// namespace names none of its own. Those names come from one definition, which
// the Gateway's per-environment listeners, Kargo and the CLI also read.
func TestTenantRoutePolicyKnowsThePlatformEnvironments(t *testing.T) {
	shipped := read(t, filepath.Join(stackPackagesDir(t), filepath.FromSlash(tenantRoutePolicyFile)))
	got := tenantRouteVariable(t, tenantRoutePolicy(t, shipped), "platformEnvironments")
	quoted := make([]string, 0, len(globals.PlatformEnvironments()))
	for _, e := range globals.PlatformEnvironments() {
		quoted = append(quoted, "'"+e+"'")
	}
	if want := "[" + strings.Join(quoted, ", ") + "]"; got != want {
		t.Errorf("variables.platformEnvironments = %s, want %s (globals.PlatformEnvironments)", got, want)
	}
}

// Enforcing (fail-open per DEC-4, which kyverno_failure_policy_test.go pins),
// background-scanned so a route admitted during an outage is still reported,
// every route kind that carries hostnames, and the
// platform namespace — and only it — out of scope.
func TestTenantRoutePolicyStaysEnforcing(t *testing.T) {
	p := tenantRoutePolicy(t, read(t, filepath.Join(stackPackagesDir(t), filepath.FromSlash(tenantRoutePolicyFile))))
	if bg := dig(p, "spec", "evaluation", "background", "enabled"); bg != true {
		t.Errorf("evaluation.background.enabled = %v, want true: the policy fails open (DEC-4), so the background scan is what reports a route admitted while Kyverno was down", bg)
	}
	if acts := toStrings(dig(p, "spec", "validationActions")); len(acts) != 1 || acts[0] != "Deny" {
		t.Errorf("validationActions = %v, want [Deny]", acts)
	}
	kinds := map[string]bool{}
	for _, r := range toSlice(dig(p, "spec", "matchConstraints", "resourceRules")) {
		rm, _ := r.(map[string]any)
		ops := strings.Join(toStrings(rm["operations"]), ",")
		for _, res := range toStrings(rm["resources"]) {
			if strings.Contains(ops, "CREATE") && strings.Contains(ops, "UPDATE") {
				kinds[res] = true
			}
		}
	}
	for _, k := range []string{"httproutes", "grpcroutes", "tlsroutes"} {
		if !kinds[k] {
			t.Errorf("the policy does not check %s on CREATE and UPDATE", k)
		}
	}
	conds := toSlice(dig(p, "spec", "matchConditions"))
	if len(conds) != 1 {
		t.Fatalf("matchConditions = %v, want exactly the platform-namespace exclusion", conds)
	}
	expr, _ := conds[0].(map[string]any)["expression"].(string)
	if want := "object.metadata.?namespace.orValue('') != '" + globals.AdharSystemNamespace + "'"; strings.TrimSpace(expr) != want {
		t.Errorf("matchCondition = %q, want %q", strings.TrimSpace(expr), want)
	}
}

// A preview route is admitted only as <repo>-pr-<n>.<domain> in namespace
// preview-<repo>-<n>, the two names the preview ApplicationSet derives from the
// same pull request. If either spelling changes there, every preview is refused.
func TestTenantRoutePolicyMatchesThePreviewNames(t *testing.T) {
	appset := read(t, filepath.Join(stackPackagesDir(t), "application", "adhar-preview-environments", "manifests", "20-preview-appset.yaml"))
	for _, want := range []string{
		`namespace: "preview-{{ .repository }}-{{ .number }}"`,
		`- "{{ .repository }}-pr-{{ .number }}.` + globals.DefaultHostName + `"`,
		"adhar.io/plane: preview",
	} {
		if !strings.Contains(appset, want) {
			t.Errorf("the preview ApplicationSet no longer says %s; adhar-tenant-route-hostnames derives the preview hostname from it", want)
		}
	}
}
