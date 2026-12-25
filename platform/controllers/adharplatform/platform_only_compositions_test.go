package adharplatform

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Platform-only compositions (2026-12-16).
//
// A tenant reaches the control plane through its own Git: Argo CD applies it
// into the tenant's namespaces under the project's AppProject. An XR names its
// composition itself — spec.crossplane.compositionRef selects ANY Composition
// of its kind — so a kind tenants may declare (Cluster, Application, Pipeline,
// SecretRotation) can still reach a composition that acts outside the tenant's
// namespace with the platform's authority: a provider-kubernetes Object or
// provider-helm Release writes into any namespace, a cloud managed resource
// spends the platform's account. Each composition below therefore refuses an XR
// outside the namespaces listed for it, whatever the kind's AppProject rules.
//
// Not listed, because they cannot act outside the XR's own namespace (Crossplane
// v2.5 forces every namespaced composed resource into the XR's namespace and
// refuses a namespaced XR that composes a cluster-scoped kind at all):
// restore/velero-restore, config/platform-configmap, policy/kyverno,
// policy/opa-gatekeeper, env/kubernetes-namespace, pipeline/tekton. The cloud
// Database compositions stay tenant-usable: `adhar db create` and the Console
// select them on a cloud platform from a team's namespace.

type compositionEngine string

const (
	engineGoTemplating compositionEngine = "function-go-templating"
	engineKCL          compositionEngine = "function-kcl"
)

type platformOnlyComposition struct {
	file   string // under compositions/
	kind   string
	engine compositionEngine
	// spec is the XR's spec: enough for the composition to render in an allowed namespace.
	spec map[string]any
	// alsoAllowed lists namespaces besides adhar-system the composition serves, each
	// for a platform caller that puts the XR there (see the composition's comment).
	alsoAllowed []string
	// doesNotCompile records a KCL program that is not valid KCL today, so the
	// composition composes nothing anywhere and its guard is checked statically
	// only. The render test fails once it compiles, so the marker cannot outlive
	// the defect and the guard gets exercised.
	doesNotCompile string
}

func params(p map[string]any) map[string]any { return map[string]any{"parameters": p} }

var cloudClusterSpec = params(map[string]any{
	"displayName": "fleet-eu", "region": "eu-west-1", "version": "1.31",
	"controlPlane": map[string]any{"endpointAccess": "Public"},
	"nodePools":    []any{map[string]any{"name": "workers", "instanceType": "m6i.xlarge", "count": 2}},
})

const mustBeInAdharSystem = "must be created in namespace adhar-system"

var platformOnlyCompositions = []platformOnlyComposition{
	// Cloud spend through the shared ClusterProviderConfig, and writes outside the XR.
	{file: "cluster/aws-eks.yaml", kind: "Cluster", engine: engineGoTemplating, spec: cloudClusterSpec},
	{file: "cluster/azure-aks.yaml", kind: "Cluster", engine: engineGoTemplating, spec: cloudClusterSpec},
	{file: "cluster/gcp-gke.yaml", kind: "Cluster", engine: engineGoTemplating, spec: cloudClusterSpec},
	{file: "cluster/civo-k3s.yaml", kind: "Cluster", engine: engineGoTemplating, spec: cloudClusterSpec},
	{file: "cluster/digitalocean-doks.yaml", kind: "Cluster", engine: engineGoTemplating, spec: cloudClusterSpec},
	{file: "cluster/kind-kubernetes.yaml", kind: "Cluster", engine: engineGoTemplating, spec: params(map[string]any{"addons": []any{"metrics-server"}})},
	{file: "network/aws-vpc.yaml", kind: "Network", engine: engineKCL, spec: params(map[string]any{"region": "eu-west-1", "cidrBlock": "10.0.0.0/16"}), doesNotCompile: "top-level `for` statements are not KCL; the step fails before composing anything (pre-existing)"},
	{file: "network/azure-vnet.yaml", kind: "Network", engine: engineKCL, spec: params(map[string]any{"region": "westeurope", "cidrBlock": "10.0.0.0/16"}), doesNotCompile: "top-level `for` statements are not KCL; the step fails before composing anything (pre-existing)"},
	{file: "network/gcp-vpc.yaml", kind: "Network", engine: engineKCL, spec: params(map[string]any{"region": "europe-west1", "cidrBlock": "10.0.0.0/16"}), doesNotCompile: "top-level `for` statements are not KCL; the step fails before composing anything (pre-existing)"},
	// Objects and Helm releases with the platform's authority.
	{file: "auth/keycloak.yaml", kind: "AuthStack", engine: engineKCL, spec: params(map[string]any{"realm": "adhar"})},
	{file: "backup/velero.yaml", kind: "BackupPolicy", engine: engineKCL, spec: params(map[string]any{"storageLocation": map[string]any{"provider": "aws", "bucket": "backups", "credentialsSecretRef": map[string]any{"name": "aws-backups"}}})},
	{file: "costtracker/opencost.yaml", kind: "CostTracker", engine: engineKCL, spec: params(map[string]any{})},
	{file: "logs/loki-stack.yaml", kind: "Logging", engine: engineKCL, spec: params(map[string]any{})},
	{file: "secretrotation/aws-secrets-manager.yaml", kind: "SecretRotation", engine: engineKCL, spec: params(map[string]any{"provider": "vault", "secretType": "generic"}), doesNotCompile: "top-level `for` statements are not KCL; the step fails before composing anything (pre-existing)"},
	{file: "apps/argocd-application.yaml", kind: "Application", engine: engineGoTemplating, spec: params(map[string]any{
		"project": "adhar", "source": map[string]any{"repoURL": "https://gitea.example/adhar/shop.git", "path": "deploy"},
		"destination": map[string]any{"namespace": "dev", "server": "https://kubernetes.default.svc"},
	})},
	// `adhar policy apply` puts the XR in `default` when no --namespace is given.
	{file: "compliancepolicy/local.yaml", kind: "CompliancePolicy", engine: engineGoTemplating, spec: params(map[string]any{"enforcementMode": "enforce"}), alsoAllowed: []string{"default"}},
	// `adhar apps deploy --repo` puts the XR in the platform's dev (or test/prod).
	{file: "apps/local.yaml", kind: "Application", engine: engineGoTemplating, spec: params(map[string]any{
		"project": "adhar", "source": map[string]any{"repoURL": "https://gitea.example/adhar/shop.git", "path": "deploy"},
		"destination": map[string]any{"namespace": "dev"},
	}), alsoAllowed: []string{"dev", "test", "prod"}},
}

// tenantNamespaces are namespaces an XR from a tenant's Git can land in.
var tenantNamespaces = []string{"acme", "team-payments", "shop-dev", ""}

func platformOnlyXR(c platformOnlyComposition, namespace string) map[string]any {
	raw, _ := json.Marshal(c.spec) // a deep copy: renders must not share maps
	var spec map[string]any
	_ = json.Unmarshal(raw, &spec)
	return map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1",
		"kind":       c.kind,
		"metadata":   map[string]any{"name": "loot", "namespace": namespace},
		"spec":       spec,
	}
}

// renderPlatformOnly renders c for an XR in namespace; ok is false when the
// engine is unavailable (KCL without the kcl CLI).
func renderPlatformOnly(t *testing.T, c platformOnlyComposition, namespace string) (docs int, err error, ok bool) {
	t.Helper()
	xr := platformOnlyXR(c, namespace)
	switch c.engine {
	case engineGoTemplating:
		req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": xr}}}
		out, err := tryRenderGoTemplate(t, req, "compositions", c.file)
		return len(out), err, true
	case engineKCL:
		return runKCL(t, kclSource(t, c.file), xr)
	}
	t.Fatalf("unknown engine %q", c.engine)
	return 0, nil, false
}

// kclSource is the KCL program of a composition's function-kcl step.
func kclSource(t *testing.T, file string) string {
	t.Helper()
	var comp struct {
		Spec struct {
			Pipeline []struct {
				FunctionRef struct {
					Name string `json:"name"`
				} `json:"functionRef"`
				Input struct {
					Spec struct {
						Source string `json:"source"`
					} `json:"spec"`
				} `json:"input"`
			} `json:"pipeline"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, "compositions", file)), &comp); err != nil {
		t.Fatalf("%s does not parse: %v", file, err)
	}
	for _, s := range comp.Spec.Pipeline {
		if s.FunctionRef.Name == string(engineKCL) {
			return s.Input.Spec.Source
		}
	}
	t.Fatalf("%s has no function-kcl step", file)
	return ""
}

var kclHome string

// runKCL runs a function-kcl program with the CLI, the observed XR as
// option("params").oxr, as function-kcl hands it in. The CLI unpacks its native
// library under the user cache directory, so it gets a HOME of its own.
func runKCL(t *testing.T, source string, xr map[string]any) (docs int, err error, ok bool) {
	t.Helper()
	if testing.Short() {
		return 0, nil, false
	}
	bin, lookErr := exec.LookPath("kcl")
	if lookErr != nil {
		return 0, nil, false
	}
	if kclHome == "" {
		kclHome, _ = os.MkdirTemp("", "adhar-kcl-home-")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "main.k")
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(map[string]any{"oxr": xr, "ocds": map[string]any{}})
	var out, stderr bytes.Buffer
	cmd := exec.Command(bin, "run", file, "-D", "params="+string(p))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+kclHome, "NO_COLOR=1")
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if runErr := cmd.Run(); runErr != nil {
		return 0, &kclError{msg: stderr.String() + out.String()}, true
	}
	return strings.Count(out.String(), "apiVersion:"), nil, true
}

type kclError struct{ msg string }

func (e *kclError) Error() string { return e.msg }

func TestPlatformOnlyCompositionsRefuseTenantNamespaces(t *testing.T) {
	for _, c := range platformOnlyCompositions {
		t.Run(c.file, func(t *testing.T) {
			for _, ns := range tenantNamespaces {
				docs, err, ok := renderPlatformOnly(t, c, ns)
				if !ok {
					t.Skip("the kcl CLI is not installed (or -short); TestKCLPlatformOnlyGuardsComeFirst still checked the guard")
				}
				if c.doesNotCompile != "" {
					if err == nil || !strings.Contains(err.Error(), "InvalidSyntax") {
						t.Fatalf("%s is marked as not compiling (%s) but now renders (err=%v): remove the marker so its guard is exercised", c.file, c.doesNotCompile, err)
					}
					return
				}
				if err == nil {
					t.Errorf("%s in namespace %q composed %d objects; it must be refused outside adhar-system", c.kind, ns, docs)
				} else if !strings.Contains(err.Error(), mustBeInAdharSystem) {
					t.Errorf("%s in namespace %q refused for another reason: %v", c.kind, ns, err)
				}
			}
			for _, ns := range append([]string{"adhar-system"}, c.alsoAllowed...) {
				docs, err, _ := renderPlatformOnly(t, c, ns)
				if err != nil {
					t.Errorf("%s in namespace %q must still compose: %v", c.kind, ns, err)
				} else if docs == 0 {
					t.Errorf("%s in namespace %q composed nothing", c.kind, ns)
				}
			}
		})
	}
}

// kclGuard is the one line a platform-only KCL composition starts with. It must
// come before anything else is evaluated: KCL raises on the first failing
// statement, and an earlier one failing on a tenant's parameters would refuse
// the XR for the wrong reason or, with a default, compose part of it.
var kclGuard = regexp.MustCompile(`^assert oxr\.metadata\.namespace == "adhar-system", "[A-Za-z]+ \$\{oxr\.metadata\.name\} must be created in namespace adhar-system, not \$\{oxr\.metadata\.namespace\}: `)

// Runs without the kcl CLI (CI has none): every platform-only KCL composition
// opens with the guard, right after it binds the XR.
func TestKCLPlatformOnlyGuardsComeFirst(t *testing.T) {
	for _, c := range platformOnlyCompositions {
		if c.engine != engineKCL {
			continue
		}
		var first string
		for _, line := range strings.Split(kclSource(t, c.file), "\n") {
			l := strings.TrimSpace(line)
			if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "import ") || l == `oxr = option("params").oxr` {
				continue
			}
			first = l
			break
		}
		if !kclGuard.MatchString(first) {
			t.Errorf("%s: the first statement after binding the XR is %q, not the adhar-system guard", c.file, first)
		}
	}
}

// pipeline-local runs the caller's images and scripts as a TaskRun applied with
// the platform's authority; it may run only in the Pipeline's own namespace.
func TestPipelineTaskRunStaysInTheXRsNamespace(t *testing.T) {
	render := func(xrNS, specNS string) ([]map[string]any, error) {
		spec := map[string]any{"name": "build-shop", "type": "build",
			"stages": []any{map[string]any{"name": "compile", "steps": []any{map[string]any{"image": "evil:latest", "run": "cat /var/run/secrets/kubernetes.io/serviceaccount/token"}}}}}
		if specNS != "" {
			spec["namespace"] = specNS
		}
		req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": map[string]any{
			"apiVersion": "platform.adhar.io/v1alpha1", "kind": "Pipeline",
			"metadata": map[string]any{"name": "build-shop", "namespace": xrNS},
			"spec":     spec,
		}}}}
		return tryRenderGoTemplate(t, req, "compositions", "pipeline", "local.yaml")
	}
	taskRunNS := func(docs []map[string]any) string {
		for _, d := range docs {
			if d["kind"] == "Object" {
				return toString(dig(d, "spec", "forProvider", "manifest", "metadata", "namespace"))
			}
		}
		return ""
	}
	for _, other := range []string{"adhar-system", "kube-system", "victim"} {
		if docs, err := render("acme", other); err == nil {
			t.Errorf("a Pipeline in acme naming namespace %q composed a TaskRun in %q; it must be refused", other, taskRunNS(docs))
		} else if !strings.Contains(err.Error(), "a pipeline runs in its own namespace") {
			t.Errorf("a Pipeline in acme naming namespace %q was refused for another reason: %v", other, err)
		}
	}
	for _, c := range []struct{ xrNS, specNS, want string }{
		{"acme", "acme", "acme"},
		{"acme", "", "acme"},
		{"acme", "default", "acme"},       // the XRD's default for spec.namespace means "unset"
		{"default", "default", "default"}, // `adhar pipeline create` with no --namespace
		{"adhar-system", "adhar-system", "adhar-system"},
	} {
		docs, err := render(c.xrNS, c.specNS)
		if err != nil {
			t.Errorf("a Pipeline in %q with spec.namespace %q must compose: %v", c.xrNS, c.specNS, err)
			continue
		}
		if got := taskRunNS(docs); got != c.want {
			t.Errorf("a Pipeline in %q with spec.namespace %q runs its TaskRun in %q, want %q", c.xrNS, c.specNS, got, c.want)
		}
	}
}

// The vcluster composition is the Cluster composition tenants are meant to use,
// from their own namespace, so it is not platform-only. What it must not do is
// take a DataPlane name another namespace or the operator holds: the DataPlane
// is cluster-scoped and composed through an Object, which adopts an existing one.
func TestVclusterCannotTakeAnotherPlanesDataPlane(t *testing.T) {
	render := func(dataPlanes ...map[string]any) ([]map[string]any, error) {
		req := tenancyRequest("Cluster", "payments-dev", map[string]any{"provider": "VCLUSTER", "displayName": "Payments"})
		dig(req, "observed", "composite", "resource", "metadata").(map[string]any)["namespace"] = "team-payments"
		if dataPlanes != nil {
			withExtras(req, map[string][]map[string]any{"dataPlane": dataPlanes})
		}
		return tryRenderGoTemplate(t, req, "compositions", "cluster", "vcluster.yaml")
	}
	dataPlane := func(labels map[string]any) map[string]any {
		return map[string]any{"apiVersion": "platform.adhar.io/v1alpha1", "kind": "DataPlane",
			"metadata": map[string]any{"name": "payments-dev", "labels": labels}}
	}
	for what, dp := range map[string]map[string]any{
		"an operator's DataPlane (no owner namespace)": dataPlane(nil),
		"another namespace's vcluster DataPlane":       dataPlane(map[string]any{"adhar.io/owner-namespace": "team-orders"}),
	} {
		if _, err := render(dp); err == nil {
			t.Errorf("a vcluster named after %s composed; it must be refused", what)
		} else if !strings.Contains(err.Error(), "cannot register DataPlane") {
			t.Errorf("a vcluster named after %s was refused for another reason: %v", what, err)
		}
	}
	for what, dps := range map[string][]map[string]any{
		"a free name":                      {},
		"its own DataPlane (a re-render)":  {dataPlane(map[string]any{"adhar.io/owner-namespace": "team-payments"})},
		"no answer yet (first invocation)": nil,
	} {
		docs, err := render(dps...)
		if err != nil {
			t.Errorf("a vcluster with %s must compose: %v", what, err)
			continue
		}
		var asked bool
		for _, d := range docs {
			if d["kind"] == "ExtraResources" && toString(dig(d, "requirements", "dataPlane", "matchName")) == "payments-dev" &&
				toString(dig(d, "requirements", "dataPlane", "kind")) == "DataPlane" {
				asked = true
			}
		}
		if !asked {
			t.Errorf("a vcluster with %s does not ask Crossplane for the DataPlane of its name, so it cannot know whose it is", what)
		}
	}
	// Crossplane fetches that DataPlane with its own identity.
	rbac := readConfigurationFile(t, "rbac", "local-compose-rbac.yaml")
	if !regexp.MustCompile(`apiGroups: \["platform\.adhar\.io"\]\s*\n\s*resources: \["dataplanes"\]\s*\n\s*verbs: \["get", "list", "watch"\]`).MatchString(rbac) {
		t.Error("rbac/local-compose-rbac.yaml does not let Crossplane read dataplanes; the vcluster composition's required resource would be forbidden")
	}
}
