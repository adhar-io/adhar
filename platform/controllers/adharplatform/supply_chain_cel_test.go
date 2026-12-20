package adharplatform

// Supply-chain admission policies after the Kyverno 1.20 CEL migration
// (security/adhar-supply-chain-policies, application/adhar-supply-chain).
//
// Kyverno 1.20 removed the kyverno.io engine: a ClusterPolicy left behind
// enforces nothing and says nothing. These guards hold the CEL shapes to the
// properties the legacy rules had, where `make policy-test` cannot reach them —
// the signing key lives in a Secret, and the signature policy is a template the
// kyverno CLI cannot load.

import (
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/utils/files"
)

const supplyChainPolicies = "security/adhar-supply-chain-policies/"

// The fixtures of verify-image-signatures are renders of the two templates (the
// CLI cannot load a .tmpl). A fixture that drifted from its template would prove
// a policy the platform does not ship.
func TestSignaturePolicyFixturesAreTheRenderedTemplates(t *testing.T) {
	data := stackTemplateData{BuildCustomizationSpec: v1alpha1.BuildCustomizationSpec{
		Host: "adhar.localtest.me", Port: "8443", PortSuffix: ":8443",
	}}
	for stage, fixture := range map[string]string{
		"audit":   "verify-image-signatures.rendered.yaml",
		"enforce": "verify-image-signatures-enforce.rendered.yaml",
	} {
		tmpl := supplyChainPolicies + "manifests/" + stage + "/verify-image-signatures.yaml.tmpl"
		want, err := files.ApplyTemplate([]byte(readStackFile(t, tmpl)), data)
		if err != nil {
			t.Fatalf("rendering %s: %v", tmpl, err)
		}
		got := readStackFile(t, supplyChainPolicies+"policy-tests/verify-image-signatures/"+fixture)
		// The fixture opens with a four-line GENERATED banner; everything after
		// it must be the render, byte for byte.
		lines := strings.SplitN(got, "\n", 5)
		if len(lines) < 5 || !strings.HasPrefix(lines[0], "# GENERATED") {
			t.Fatalf("%s must open with its four-line GENERATED banner", fixture)
		}
		if lines[4] != string(want) {
			t.Errorf("policy-tests/verify-image-signatures/%s is not %s rendered for adhar.localtest.me; re-copy the render below the banner", fixture, tmpl)
		}
	}
}

// The platform signs with the key in Secret adhar-system/cosign-key and uploads
// nothing to a transparency log (the cosign-sign Task). The legacy attestor
// named that Secret; the CEL attestor reads it with resource.Get. Pointing it
// anywhere else, or asking Rekor for an entry that was never written, fails
// every platform-built image.
func TestSignaturePolicyVerifiesWithThePlatformSigningKey(t *testing.T) {
	for _, stage := range []string{"audit", "enforce"} {
		rel := supplyChainPolicies + "manifests/" + stage + "/verify-image-signatures.yaml.tmpl"
		pol := renderedSignaturePolicy(t, stage)
		var key, keyless map[string]any
		for _, a := range sgList(sgDig(pol, "spec", "attestors")) {
			switch sgDig(a, "name") {
			case "platformKey":
				key, _ = sgDig(a, "cosign").(map[string]any)
			case "releaseIdentity":
				keyless, _ = sgDig(a, "cosign").(map[string]any)
			}
		}
		if key == nil || keyless == nil {
			t.Fatalf("%s: attestors platformKey and releaseIdentity must both exist", rel)
		}
		expr, _ := sgDig(key, "key", "expression").(string)
		if want := `string(base64.decode(resource.Get("v1", "secrets", "adhar-system", "cosign-key").data["cosign.pub"]))`; expr != want {
			t.Errorf("%s: platformKey reads %q; it must read the public half of Secret adhar-system/cosign-key (%s)", rel, expr, want)
		}
		if sgDig(key, "ctlog", "insecureIgnoreTlog") != true {
			t.Errorf("%s: the platform key signs with --tlog-upload=false; platformKey must set ctlog.insecureIgnoreTlog", rel)
		}
		ids := sgList(sgDig(keyless, "keyless", "identities"))
		if len(ids) != 1 || sgDig(ids[0], "issuer") != "https://token.actions.githubusercontent.com" ||
			sgDig(ids[0], "subjectRegExp") != `^https://github\.com/adhar-io/adhar/\.github/workflows/release\.yaml@refs/tags/.*$` {
			t.Errorf("%s: releaseIdentity must accept exactly the adhar release workflow's GitHub identity, got %v", rel, ids)
		}
		// Either attestor satisfies an image (the legacy count: 1), the key first.
		vals := sgList(sgDig(pol, "spec", "validations"))
		if len(vals) != 1 {
			t.Fatalf("%s: one validation expected, got %d", rel, len(vals))
		}
		e := strings.Join(strings.Fields(sgDig(vals[0], "expression").(string)), " ")
		if !strings.Contains(e, "verifyImageSignatures(image, [attestors.platformKey]) > 0 || verifyImageSignatures(image, [attestors.releaseIdentity]) > 0") ||
			!strings.HasPrefix(e, "images.all(category, images[category].all(image,") {
			t.Errorf("%s: every matched image of every category must be verified by platformKey OR releaseIdentity; got %q", rel, e)
		}
	}
	// And the pipeline still signs with that key.
	if !strings.Contains(readStackFile(t, "application/adhar-supply-chain/manifests/60-build-pipelines.yaml"), "k8s://adhar-system/cosign-key") {
		t.Error("the cosign-sign Task no longer signs with k8s://adhar-system/cosign-key; the signature policy verifies with that key")
	}
}

// The two stages are one policy staged twice: Audit findings must predict
// Enforce behaviour, so the pair may differ only in the action and in digest
// pinning (which the legacy engine refused on a non-enforcing rule).
func TestSignaturePolicyStagesDifferOnlyInActionAndDigest(t *testing.T) {
	audit, enforce := renderedSignaturePolicy(t, "audit"), renderedSignaturePolicy(t, "enforce")
	if got := sgDig(audit, "spec", "validationActions"); !reflect.DeepEqual(got, []any{"Audit"}) {
		t.Errorf("verify-image-signatures must Audit, got %v", got)
	}
	if got := sgDig(enforce, "spec", "validationActions"); !reflect.DeepEqual(got, []any{"Deny"}) {
		t.Errorf("verify-image-signatures-enforce must Deny, got %v", got)
	}
	if got := sgDig(audit, "spec", "validationConfigurations"); !reflect.DeepEqual(got, map[string]any{"required": true, "mutateDigest": false, "verifyDigest": false}) {
		t.Errorf("the Audit stage must require verification and leave digests alone, got %v", got)
	}
	if got := sgDig(enforce, "spec", "validationConfigurations"); !reflect.DeepEqual(got, map[string]any{"required": true, "mutateDigest": true, "verifyDigest": true}) {
		t.Errorf("the Enforce stage must require verification and pin digests, got %v", got)
	}
	strip := func(p map[string]any) map[string]any {
		spec := map[string]any{}
		for k, v := range p["spec"].(map[string]any) {
			if k != "validationActions" && k != "validationConfigurations" {
				spec[k] = v
			}
		}
		return spec
	}
	if !reflect.DeepEqual(strip(audit), strip(enforce)) {
		t.Error("verify-image-signatures and its -enforce twin differ beyond validationActions and validationConfigurations")
	}
	if sgDig(audit, "spec", "evaluation", "background", "enabled") != false || sgDig(audit, "spec", "failurePolicy") != "Ignore" ||
		sgDig(audit, "spec", "webhookConfiguration", "timeoutSeconds") != float64(15) {
		t.Error("verify-image-signatures must keep background off, failurePolicy Ignore and the 15s webhook timeout")
	}
}

// Every Pod policy of the supply-chain pack skips the same platform namespaces
// (by name AND by the control-plane label) and keeps the one-pods-rule shape
// Kyverno's CEL autogen needs to reach Deployments, Jobs and CronJobs.
func TestSupplyChainPodPoliciesSkipThePlatformAndReachControllers(t *testing.T) {
	want := []any{"adhar-system", "kube-system", "kube-public", "kube-node-lease", "local-path-storage",
		"crossplane-system", "kpack-system", "cert-manager", "cosign-system"}
	policies := map[string]map[string]any{
		"verify-image-signatures":         renderedSignaturePolicy(t, "audit"),
		"verify-image-signatures-enforce": renderedSignaturePolicy(t, "enforce"),
	}
	for _, f := range []string{"audit/disallow-latest-tag.yaml", "enforce/disallow-latest-tag.yaml",
		"audit/restrict-image-registries.yaml", "enforce/restrict-image-registries.yaml"} {
		d := docsOf(t, supplyChainPolicies+"manifests/"+f)
		if len(d) != 1 {
			t.Fatalf("%s: one policy per file", f)
		}
		policies[f] = d[0]
	}
	for name, p := range policies {
		if p["apiVersion"] != "policies.kyverno.io/v1" {
			t.Errorf("%s is %v; Kyverno 1.20 enforces nothing through kyverno.io", name, p["apiVersion"])
		}
		rules := sgList(sgDig(p, "spec", "matchConstraints", "resourceRules"))
		wantResources := []any{"pods"}
		if p["kind"] == "ImageValidatingPolicy" {
			wantResources = podAndEphemeral
		}
		if len(rules) != 1 || !reflect.DeepEqual(sgDig(rules[0], "resources"), wantResources) ||
			!reflect.DeepEqual(sgDig(rules[0], "apiGroups"), []any{""}) ||
			sgDig(p, "spec", "matchConstraints", "objectSelector") != nil ||
			sgDig(p, "spec", "matchConstraints", "excludeResourceRules") != nil {
			t.Errorf("%s: must match exactly core/v1 pods with no objectSelector or excludeResourceRules, or Kyverno generates no controller twins", name)
		}
		if a := sgDig(p, "spec", "autogen"); a != nil {
			t.Errorf("%s: carries spec.autogen %v; the legacy Pod rule autogenerated every controller", name, a)
		}
		var byName, byPlane bool
		for _, e := range sgList(sgDig(p, "spec", "matchConstraints", "namespaceSelector", "matchExpressions")) {
			switch {
			case sgDig(e, "key") == "kubernetes.io/metadata.name" && sgDig(e, "operator") == "NotIn":
				byName = reflect.DeepEqual(sgDig(e, "values"), want)
			case sgDig(e, "key") == "adhar.io/plane" && sgDig(e, "operator") == "NotIn":
				byPlane = reflect.DeepEqual(sgDig(e, "values"), []any{"control"})
			}
		}
		if !byName || !byPlane {
			t.Errorf("%s: must skip %v by name and every adhar.io/plane=control namespace", name, want)
		}
	}
}

// The pods rule plus the ephemeral-container subresource: `kubectl debug` adds a
// container through pods/ephemeralcontainers, not through an UPDATE of the Pod.
var podAndEphemeral = []any{"pods", "pods/ephemeralcontainers"}

// A legacy Pod rule also saw `kubectl debug`: Kyverno registered
// pods/ephemeralcontainers beside every pods rule and matched it against a Pod
// kind (pkg/controllers/webhook/utils_webhook.go, CheckKind with
// allowEphemeralContainers). A CEL policy is registered with exactly the
// resources it lists, so an image policy without the subresource lets an
// unsigned Harbor image into a running team Pod as an ephemeral container.
func TestImagePoliciesSeeContainersAddedByKubectlDebug(t *testing.T) {
	policies := map[string]map[string]any{
		"verify-image-signatures":         renderedSignaturePolicy(t, "audit"),
		"verify-image-signatures-enforce": renderedSignaturePolicy(t, "enforce"),
	}
	for _, f := range []string{"40-verify-images.yaml", "42-verify-tenant-images.yaml", "45-verify-scan-attestation.yaml"} {
		d := docsOf(t, "application/adhar-supply-chain/kyverno/"+f)
		if len(d) != 1 || d[0]["kind"] != "ImageValidatingPolicy" {
			t.Fatalf("%s: one ImageValidatingPolicy expected", f)
		}
		policies[f] = d[0]
	}
	for name, p := range policies {
		rules := sgList(sgDig(p, "spec", "matchConstraints", "resourceRules"))
		if len(rules) != 1 || !reflect.DeepEqual(sgDig(rules[0], "resources"), podAndEphemeral) {
			t.Errorf("%s: must match %v in its one resource rule (the legacy Pod rule saw ephemeral containers added by kubectl debug)", name, podAndEphemeral)
		}
		// The unchanged-image skip must still let the subresource through: an
		// ephemeral container is only ever added that way.
		mc := sgList(sgDig(p, "spec", "matchConditions"))
		if len(mc) != 1 || !strings.Contains(sgDig(mc[0], "expression").(string), "object.spec.?ephemeralContainers") {
			t.Errorf("%s: images-changed-or-created must compare ephemeralContainers images too", name)
		}
	}
}

func renderedSignaturePolicy(t *testing.T, stage string) map[string]any {
	t.Helper()
	rel := supplyChainPolicies + "manifests/" + stage + "/verify-image-signatures.yaml.tmpl"
	raw, err := files.ApplyTemplate([]byte(readStackFile(t, rel)), stackTemplateData{
		BuildCustomizationSpec: v1alpha1.BuildCustomizationSpec{Host: "adhar.localtest.me"}})
	if err != nil {
		t.Fatalf("rendering %s: %v", rel, err)
	}
	docs := parseDocs(t, rel, string(raw))
	if len(docs) != 1 || docs[0]["kind"] != "ImageValidatingPolicy" {
		t.Fatalf("%s must render exactly one ImageValidatingPolicy", rel)
	}
	return docs[0]
}

func sgList(v any) []any {
	l, _ := v.([]any)
	return l
}

// A tenant organisation's images are held to the platform's signature as the
// platform's own are (2026-12-19; proven on a real cluster against a private TLS
// registry). Each field below is one the enforcement falls apart without.
func TestATenantsImagesMustCarryThePlatformsSignature(t *testing.T) {
	const rel = "application/adhar-supply-chain/kyverno/42-verify-tenant-images.yaml"
	out, cleanup, err := stageStack(filepath.Join("..", "..", "stack"), v1alpha1.BuildCustomizationSpec{Host: "hub.example.com", Port: "443", Protocol: "https"}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	policy := yamlDocs(t, filepath.Join(out, "packages", filepath.FromSlash(rel)))[0]
	platform := docsOf(t, "application/adhar-supply-chain/kyverno/40-verify-images.yaml")[0]
	for _, same := range [][]any{{"spec", "validationActions"}, {"spec", "validationConfigurations"}, {"spec", "attestors"}, {"spec", "failurePolicy"}, {"spec", "matchConditions"}} {
		if a, b := sgDig(policy, same...), sgDig(platform, same...); a == nil || !reflect.DeepEqual(a, b) {
			t.Errorf("%v is %v for a tenant's images and %v for the platform's", same, a, b)
		}
	}
	// Every pod, and the container `kubectl debug` adds, of every organisation but the
	// platform's. The verdict itself is the policy fixture's and the cluster run's.
	if got, want := mustJSON(sgDig(policy, "spec", "matchConstraints", "namespaceSelector")),
		`{"matchExpressions":[{"key":"adhar.io/organisation","operator":"Exists"},{"key":"adhar.io/organisation","operator":"NotIn","values":["adhar"]}]}`; got != want {
		t.Errorf("it selects the namespaces %s, want %s", got, want)
	}
	if got := mustJSON(sgDig(policy, "spec", "matchConstraints", "resourceRules")); got != `[{"apiGroups":[""],"apiVersions":["v1"],"operations":["CREATE","UPDATE"],"resources":["pods","pods/ephemeralcontainers"]}]` {
		t.Errorf("it matches %s", got)
	}
	if got := strings.Join(strings.Fields(toString(sgDig(policy, "spec", "validations", 0, "expression"))), " "); len(sgList(sgDig(policy, "spec", "validations"))) != 1 ||
		got != "images.all(category, images[category].all(image, verifyImageSignatures(image, [attestors.platformKey]) > 0))" {
		t.Errorf("it passes an image when %s", got)
	}
	// A tag pinned to its digest inside a Deployment is drift Argo CD reverts.
	if got, ok := sgDig(policy, "spec", "autogen", "podControllers", "controllers").([]any); !ok || len(got) != 0 {
		t.Errorf("the policy rewrites the images of pod controllers, which Argo CD owns: autogen %v", got)
	}
	// Both names of the platform's Harbor, on this cluster's own host, and no other.
	var globs []string
	for _, r := range sgList(sgDig(policy, "spec", "matchImageReferences")) {
		globs = append(globs, toString(sgDig(r, "glob")))
	}
	covered := func(image string) bool {
		for _, g := range globs {
			if regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(g), `\*`, ".*") + "$").MatchString(image) {
				return true
			}
		}
		return false
	}
	for image, want := range map[string]bool{
		"harbor-core.adhar-system.svc.cluster.local/acme/shop:1":     true,
		"harbor-core.adhar-system.svc.cluster.local:443/acme/shop:1": true,
		"harbor.hub.example.com/acme/shop:1":                         true,
		"harbor.hub.example.com:443/acme/shop:1":                     true,
		"harbor.acme.com/shop:1":                                     false,
		"docker.io/library/nginx:1":                                  false,
	} {
		if covered(image) != want {
			t.Errorf("%s: covered = %v, want %v (globs %v)", image, !want, want, globs)
		}
	}
}
