package adharplatform

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The Cluster XR is namespaced, and Crossplane v2 refuses a namespaced XR
// composing a cluster-scoped resource (2.5 also stopped honouring a function
// that sets metadata.namespace to get around it). provider-civo v0.1 has only
// cluster-scoped kinds, and the Civo composition composed its CivoKubernetes
// directly — so a Civo Cluster could never be built. It now composes ONLY
// provider-kubernetes Objects (plus the go-templating ExtraResources request),
// with the CivoKubernetes and a per-cluster ProviderConfig inside them.
//
// These tests render the composition in-process (the function's template
// language) and, where Docker is available, through `crossplane render` with
// the fixtures in testdata/civo-cluster.

const civoFixtureDir = "testdata/civo-cluster"

func civoFixtureXR(t *testing.T) map[string]any {
	t.Helper()
	docs := readYAMLDocs(t, filepath.Join(civoFixtureDir, "xr.yaml"))
	if len(docs) != 1 {
		t.Fatalf("want one XR in %s/xr.yaml, got %d", civoFixtureDir, len(docs))
	}
	return docs[0]
}

func civoKubeconfigSecret(t *testing.T) map[string]any {
	t.Helper()
	docs := readYAMLDocs(t, filepath.Join(civoFixtureDir, "required-resources.yaml"))
	if len(docs) != 1 {
		t.Fatalf("want one Secret in %s/required-resources.yaml, got %d", civoFixtureDir, len(docs))
	}
	return docs[0]
}

func civoRequest(xr map[string]any, kubeconfig map[string]any) map[string]any {
	req := map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": xr}, "resources": map[string]any{}}}
	if kubeconfig != nil {
		req["extraResources"] = map[string]any{"kubeconfig": map[string]any{"items": []any{map[string]any{"resource": kubeconfig}}}}
	}
	return req
}

func renderCivo(t *testing.T, req map[string]any) []map[string]any {
	t.Helper()
	return renderCompositionSteps(t, req, "compositions", "cluster", "civo-k3s.yaml")
}

// composedOnlyAsObjects fails for every document a step emits that is neither
// a provider-kubernetes Object nor the function's ExtraResources request: on a
// namespaced XR, anything else this composition could emit is a cluster-scoped
// Civo kind that Crossplane refuses to compose.
func composedOnlyAsObjects(t *testing.T, docs []map[string]any) {
	t.Helper()
	for _, d := range docs {
		api, kind := d["apiVersion"], d["kind"]
		switch {
		case api == "kubernetes.m.crossplane.io/v1alpha1" && kind == "Object":
		case api == "meta.gotemplating.fn.crossplane.io/v1alpha1" && kind == "ExtraResources":
		default:
			t.Errorf("the Civo Cluster composition composes %v %v directly; a namespaced XR may compose only namespaced kinds — wrap it in a kubernetes.m.crossplane.io Object", api, kind)
		}
	}
}

// objectsByResourceName indexes the composed Objects by
// composition-resource-name.
func objectsByResourceName(docs []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, d := range docs {
		if d["kind"] != "Object" {
			continue
		}
		ann, _ := dig(d, "metadata", "annotations").(map[string]any)
		if n, _ := ann["gotemplating.fn.crossplane.io/composition-resource-name"].(string); n != "" {
			out[n] = d
		}
	}
	return out
}

func TestTheCivoClusterCompositionComposesNoClusterScopedKindDirectly(t *testing.T) {
	xr := civoFixtureXR(t)
	docs := renderCivo(t, civoRequest(xr, civoKubeconfigSecret(t)))
	composedOnlyAsObjects(t, docs)

	objs := objectsByResourceName(docs)
	cluster := objs["civo-cluster"]
	if cluster == nil {
		t.Fatalf("no civo-cluster Object composed; composed %v", keysOfObjects(objs))
	}
	inner, _ := dig(cluster, "spec", "forProvider", "manifest").(map[string]any)
	if inner["apiVersion"] != "cluster.civo.crossplane.io/v1alpha1" || inner["kind"] != "CivoKubernetes" {
		t.Fatalf("civo-cluster wraps %v %v, want cluster.civo.crossplane.io/v1alpha1 CivoKubernetes", inner["apiVersion"], inner["kind"])
	}
	if name, _ := dig(inner, "metadata", "name").(string); name == "" {
		t.Error("the wrapped CivoKubernetes has no name; a cluster-scoped object inside an Object must be named")
	}
	// Ready only when the provider reports the cluster Ready, never on create.
	if p := dig(cluster, "spec", "readiness", "policy"); p != "DeriveFromObject" {
		t.Errorf("civo-cluster readiness policy = %v, want DeriveFromObject", p)
	}
	for name, o := range objs {
		if dig(o, "spec", "providerConfigRef", "kind") != "ClusterProviderConfig" || dig(o, "spec", "providerConfigRef", "name") != "kubernetes-provider" {
			t.Errorf("Object %s does not reference ClusterProviderConfig kubernetes-provider: %v", name, dig(o, "spec", "providerConfigRef"))
		}
	}

	// The XR's kubeconfig Secret keeps its name and namespace: the provider
	// writes it itself (a cluster-scoped MR may write anywhere), and the
	// DataPlane controller reads <dp>-kubeconfig in adhar-system.
	if ref := dig(inner, "spec", "writeConnectionSecretToRef").(map[string]any); ref["name"] != "payments-lon-kubeconfig" || ref["namespace"] != "adhar-system" {
		t.Errorf("CivoKubernetes writeConnectionSecretToRef = %v, want payments-lon-kubeconfig in adhar-system", ref)
	}
	if cd := dig(inner, "spec", "forProvider", "connectionDetails").(map[string]any); cd["connectionSecretNamePrefix"] != "payments" || cd["connectionSecretNamespace"] != "adhar-system" {
		t.Errorf("connectionDetails = %v, want the prefix and namespace the XR set", cd)
	}

	// Every parameter the template reads still reaches the provider.
	fp := dig(inner, "spec", "forProvider").(map[string]any)
	if fp["name"] != "payments-lon" || fp["version"] != "1.30.5-k3s1" || fp["cni"] != "cilium" {
		t.Errorf("name/version/cni = %v/%v/%v", fp["name"], fp["version"], fp["cni"])
	}
	if apps, _ := fp["applications"].([]any); len(apps) != 1 || apps[0] != "metrics-server" {
		t.Errorf("applications = %v, want [metrics-server]", fp["applications"])
	}
	pools, _ := fp["pools"].([]any)
	if len(pools) != 2 {
		t.Fatalf("pools = %v, want two", fp["pools"])
	}
	p0, p1 := pools[0].(map[string]any), pools[1].(map[string]any)
	if p0["size"] != "g4s.kube.medium" || p0["region"] != "LON1" || dig(p0, "labels", "pool") != "workers" || len(p0["taints"].([]any)) != 1 {
		t.Errorf("first pool lost a field: %v", p0)
	}
	if p1["region"] != "FRA1" || p1["public_ip_node_pool"] != true {
		t.Errorf("second pool lost its regionOverride or publicIPNodePool: %v", p1)
	}
	if dig(inner, "spec", "deletionPolicy") != "Delete" {
		t.Errorf("deletionPolicy = %v, want Delete", dig(inner, "spec", "deletionPolicy"))
	}

	// The Argo CD registration still comes from the kubeconfig, now read back
	// from the Secret rather than from the MR's connection details.
	reg := objs["argocd-cluster-registration"]
	if reg == nil {
		t.Fatal("no argocd-cluster-registration composed from the published kubeconfig")
	}
	if s := dig(reg, "spec", "forProvider", "manifest", "stringData", "server"); s != "https://74.220.1.2:6443" {
		t.Errorf("registration server = %v, want the kubeconfig's", s)
	}
}

// provider-civo takes the region from the ProviderConfig, so a shared one pins
// every Civo cluster to its region (the shipped `civo` says NYC1). Each Cluster
// composes its own, carrying the XR's region.
func TestEachCivoClusterGetsAProviderConfigInItsOwnRegion(t *testing.T) {
	xr := civoFixtureXR(t)
	objs := objectsByResourceName(renderCivo(t, civoRequest(xr, nil)))
	pcObj := objs["civo-providerconfig"]
	if pcObj == nil {
		t.Fatalf("no civo-providerconfig Object composed; composed %v", keysOfObjects(objs))
	}
	pc := dig(pcObj, "spec", "forProvider", "manifest").(map[string]any)
	if pc["apiVersion"] != "civo.crossplane.io/v1alpha1" || pc["kind"] != "ProviderConfig" {
		t.Fatalf("civo-providerconfig wraps %v %v", pc["apiVersion"], pc["kind"])
	}
	if r := dig(pc, "spec", "region"); r != "LON1" {
		t.Errorf("composed ProviderConfig region = %v, want the XR's LON1", r)
	}
	if dig(pc, "spec", "credentials", "secretRef", "name") != "civo-credentials" || dig(pc, "spec", "credentials", "secretRef", "namespace") != "adhar-system" {
		t.Errorf("composed ProviderConfig does not use the platform credential: %v", dig(pc, "spec", "credentials"))
	}
	// The cluster's own deletion needs the ProviderConfig to reach Civo, so the
	// Object must never delete it.
	for _, p := range dig(pcObj, "spec", "managementPolicies").([]any) {
		if p == "Delete" || p == "*" {
			t.Errorf("civo-providerconfig may delete the ProviderConfig (%v); the CivoKubernetes deletion would lose it", p)
		}
	}
	inner := dig(objs["civo-cluster"], "spec", "forProvider", "manifest").(map[string]any)
	if got, want := dig(inner, "spec", "providerConfigRef", "name"), dig(pc, "metadata", "name"); got != want || got == "civo" {
		t.Errorf("CivoKubernetes uses ProviderConfig %v, want its own %v", got, want)
	}

	// providerSettings.civo.region wins, and the pools follow it.
	xr = civoFixtureXR(t)
	dig(xr, "spec", "parameters", "providerSettings", "civo").(map[string]any)["region"] = "MUM1"
	objs = objectsByResourceName(renderCivo(t, civoRequest(xr, nil)))
	if r := dig(objs["civo-providerconfig"], "spec", "forProvider", "manifest", "spec", "region"); r != "MUM1" {
		t.Errorf("providerSettings.civo.region MUM1 gave a ProviderConfig in %v", r)
	}
	if r := dig(objs["civo-cluster"], "spec", "forProvider", "manifest", "spec", "forProvider", "pools").([]any)[0].(map[string]any)["region"]; r != "MUM1" {
		t.Errorf("first pool region = %v, want MUM1", r)
	}

	// An XR naming a ProviderConfig uses it and composes none.
	xr = civoFixtureXR(t)
	xr["spec"].(map[string]any)["providerConfigRef"] = map[string]any{"name": "civo"}
	objs = objectsByResourceName(renderCivo(t, civoRequest(xr, nil)))
	if _, ok := objs["civo-providerconfig"]; ok {
		t.Error("an XR naming spec.providerConfigRef still composed a ProviderConfig of its own")
	}
	if got := dig(objs["civo-cluster"], "spec", "forProvider", "manifest", "spec", "providerConfigRef", "name"); got != "civo" {
		t.Errorf("CivoKubernetes uses %v, want the named civo", got)
	}

	// Two XRs with the same name in different namespaces could once share one
	// cluster-scoped CivoKubernetes or ProviderConfig. Since 2026-12-16 the
	// composition serves adhar-system only (platform_only_compositions_test.go),
	// so a second namespace is refused rather than named apart.
	other := civoFixtureXR(t)
	other["metadata"].(map[string]any)["namespace"] = "team-other"
	if _, err := tryRenderGoTemplate(t, civoRequest(other, nil), "compositions", "cluster", "civo-k3s.yaml"); err == nil ||
		!strings.Contains(err.Error(), "must be created in namespace adhar-system") {
		t.Errorf("a Civo Cluster in team-other was not refused for its namespace: %v", err)
	}
}

// With no writeConnectionSecretToRef the kubeconfig lands where it always did:
// <xr>-kubeconfig in adhar-system.
func TestTheCivoKubeconfigDefaultsToTheXRsName(t *testing.T) {
	xr := civoFixtureXR(t)
	delete(xr["spec"].(map[string]any), "writeConnectionSecretToRef")
	docs := renderCivo(t, civoRequest(xr, nil))
	composedOnlyAsObjects(t, docs)
	ref := dig(objectsByResourceName(docs)["civo-cluster"], "spec", "forProvider", "manifest", "spec", "writeConnectionSecretToRef").(map[string]any)
	if ref["name"] != "payments-lon-kubeconfig" || ref["namespace"] != "adhar-system" {
		t.Errorf("default kubeconfig Secret = %v, want payments-lon-kubeconfig in adhar-system", ref)
	}
	// Until the Secret exists nothing is registered, and the step asks for it.
	var asked bool
	for _, d := range docs {
		if d["kind"] == "ExtraResources" {
			r, _ := dig(d, "requirements", "kubeconfig").(map[string]any)
			asked = r["kind"] == "Secret" && r["matchName"] == "payments-lon-kubeconfig" && r["namespace"] == "adhar-system"
		}
	}
	if !asked {
		t.Error("the register-argocd step does not request the kubeconfig Secret it registers from")
	}
	if _, ok := objectsByResourceName(docs)["argocd-cluster-registration"]; ok {
		t.Error("registered a cluster with Argo CD before its kubeconfig exists")
	}
}

// The same checks through the real function containers.
func TestTheCivoClusterRendersWithCrossplane(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping `crossplane render`, which starts the function containers")
	}
	bin, err := exec.LookPath("crossplane")
	if err != nil {
		t.Skip("the crossplane CLI is not installed; the in-process render still ran")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("Docker is not available; `crossplane render` runs each function in a container")
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, "render", filepath.Join(civoFixtureDir, "xr.yaml"),
		filepath.Join(controlPlaneDir(t), "compositions", "cluster", "civo-k3s.yaml"),
		filepath.Join("testdata", "function", "functions.yaml"),
		"--required-resources="+filepath.Join(civoFixtureDir, "required-resources.yaml"))
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := runRender(cmd); err != nil {
		t.Fatalf("crossplane render: %v\n%s", err, stderr.String())
	}
	var composed []map[string]any
	for _, d := range strings.Split(stdout.String(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err == nil && len(m) > 0 && m["kind"] != "Cluster" {
			composed = append(composed, m)
		}
	}
	composedOnlyAsObjects(t, composed)
	got := map[string]bool{}
	for _, d := range composed {
		ann, _ := dig(d, "metadata", "annotations").(map[string]any)
		if n, _ := ann["crossplane.io/composition-resource-name"].(string); n != "" {
			got[n] = true
		}
	}
	for _, want := range []string{"civo-cluster", "civo-providerconfig", "argocd-cluster-registration"} {
		if !got[want] {
			t.Errorf("crossplane render composed no %s (composed %v)", want, got)
		}
	}
}

func keysOfObjects(m map[string]map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
