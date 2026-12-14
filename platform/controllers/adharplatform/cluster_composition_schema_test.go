package adharplatform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"
)

// A composed resource the provider's CRD rejects under strict decoding is not
// reported anywhere a team looks: the XR is created, accepted, and composes
// nothing. The GKE composition shipped four such fields against
// provider-gcp-container v2 (initialClusterVersion, releaseChannel and
// nodeConfig as one-item lists, writeConnectionSecretToRef.namespace) and a
// clusterRef by the XR's name that could never resolve, so a composite
// DataPlane on GCP never got a cluster (2026-12-09). These tests render the
// composition the way function-go-templating does and validate every composed
// managed resource against the provider's own schema
// (testdata/provider-schemas, trimmed from the live CRDs).

type providerSchema struct {
	Group, Kind, Version string
	Spec                 map[string]any
}

func loadProviderSchemas(t *testing.T) map[string]providerSchema {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join("testdata", "provider-schemas", "*.json"))
	if len(files) == 0 {
		t.Fatal("no provider schemas under testdata/provider-schemas")
	}
	out := map[string]providerSchema{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var s providerSchema
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out[s.Group+"/"+s.Version+"/"+s.Kind] = s
	}
	return out
}

// schemaErrors lists every path in v the OpenAPI schema s does not admit:
// unknown fields and object/array/scalar mismatches (what strict decoding and
// structural validation refuse).
func schemaErrors(path string, v any, s map[string]any) []string {
	if s == nil || v == nil {
		return nil
	}
	if s["x-kubernetes-preserve-unknown-fields"] == true {
		return nil
	}
	typ, _ := s["type"].(string)
	switch val := v.(type) {
	case map[string]any:
		if typ != "" && typ != "object" {
			return []string{fmt.Sprintf("%s: an object where the schema wants %s", path, typ)}
		}
		props, _ := s["properties"].(map[string]any)
		addl, hasAddl := s["additionalProperties"].(map[string]any)
		var errs []string
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if ps, ok := props[k].(map[string]any); ok {
				errs = append(errs, schemaErrors(path+"."+k, val[k], ps)...)
			} else if hasAddl {
				errs = append(errs, schemaErrors(path+"."+k, val[k], addl)...)
			} else if props != nil {
				errs = append(errs, fmt.Sprintf("%s.%s: unknown field", path, k))
			}
		}
		return errs
	case []any:
		if typ != "array" {
			return []string{fmt.Sprintf("%s: a list where the schema wants %s", path, typ)}
		}
		items, _ := s["items"].(map[string]any)
		var errs []string
		for i, it := range val {
			errs = append(errs, schemaErrors(fmt.Sprintf("%s[%d]", path, i), it, items)...)
		}
		return errs
	default:
		if typ == "object" || typ == "array" {
			return []string{fmt.Sprintf("%s: a scalar where the schema wants %s", path, typ)}
		}
	}
	return nil
}

// renderCompositionSteps runs every function-go-templating step of a
// composition, as the function does, and returns all documents.
func renderCompositionSteps(t *testing.T, req map[string]any, parts ...string) []map[string]any {
	t.Helper()
	var comp struct {
		Spec struct {
			Pipeline []struct {
				Step        string `json:"step"`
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
		t.Fatal(err)
	}
	raw, _ := json.Marshal(req)
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	var docs []map[string]any
	for _, s := range comp.Spec.Pipeline {
		if s.FunctionRef.Name != "function-go-templating" {
			continue
		}
		funcs := sprig.TxtFuncMap()
		// function-go-templating's own additions that the compositions use.
		funcs["fromYaml"] = func(s string) map[string]any {
			out := map[string]any{}
			_ = yaml.Unmarshal([]byte(s), &out)
			return out
		}
		funcs["toYaml"] = func(v any) string {
			b, _ := yaml.Marshal(v)
			return strings.TrimSuffix(string(b), "\n")
		}
		funcs["getExtraResources"] = func(r map[string]any, name string) []any {
			for _, key := range []string{"requiredResources", "extraResources"} {
				if m, ok := r[key].(map[string]any); ok {
					if rs, ok := m[name].(map[string]any); ok {
						items, _ := rs["items"].([]any)
						return items
					}
				}
			}
			return nil
		}
		tpl, err := template.New(s.Step).Funcs(funcs).Parse(s.Input.Inline.Template)
		if err != nil {
			t.Fatalf("%s step %s does not parse: %v", strings.Join(parts, "/"), s.Step, err)
		}
		var out bytes.Buffer
		if err := tpl.Execute(&out, in); err != nil {
			t.Fatalf("%s step %s does not render: %v", strings.Join(parts, "/"), s.Step, err)
		}
		for _, d := range strings.Split(out.String(), "\n---") {
			var m map[string]any
			if err := yaml.Unmarshal([]byte(d), &m); err != nil {
				t.Fatalf("%s step %s: a document is not YAML: %v\n%s", strings.Join(parts, "/"), s.Step, err, d)
			}
			if len(m) > 0 {
				docs = append(docs, m)
			}
		}
	}
	return docs
}

func gkeClusterRequest(params string, observedCluster bool) map[string]any {
	xr := map[string]any{}
	_ = yaml.Unmarshal([]byte(`
apiVersion: platform.adhar.io/v1alpha1
kind: Cluster
metadata: {name: gke-jkt, namespace: adhar-system}
spec:
  writeConnectionSecretToRef: {name: gke-jkt-kubeconfig, namespace: adhar-system}
  parameters:
`+params), &xr)
	observed := map[string]any{}
	if observedCluster {
		observed["gke-cluster"] = map[string]any{"resource": map[string]any{"status": map[string]any{"atProvider": map[string]any{
			"endpoint": "34.1.2.3", "masterAuth": map[string]any{"clusterCaCertificate": "Q0E="},
		}}}}
	}
	return map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": xr}, "resources": observed}}
}

func TestTheGKECompositionComposesWhatTheProviderAccepts(t *testing.T) {
	schemas := loadProviderSchemas(t)
	// Exactly what the DataPlane controller builds (clusterFor), and one XR
	// using every optional parameter the composition renders.
	for name, params := range map[string]string{
		"a composite DataPlane's XR": `
    provider: GCP_GKE
    region: asia-southeast2-a
    version: "1.36"
    controlPlane: {endpointAccess: Public}
    nodePools: [{name: default, instanceType: e2-standard-4, count: 1}]
    displayName: gke-jkt`,
		"every optional parameter": `
    provider: GCP_GKE
    region: asia-southeast2
    version: "1.36"
    deletionPolicy: Orphan
    tags: {team: payments}
    addons: {enableClusterAutoscaler: true}
    networkConfig: {clusterIPv4CIDR: 10.8.0.0/14, serviceCidrBlock: 10.12.0.0/20, subnetIds: [sub-a]}
    providerSettings: {gcp: {projectId: acme, network: vpc-a, loggingService: none, monitoringService: none, releaseChannel: stable}}
    nodePools:
      - name: gpu
        instanceType: n2-standard-8
        count: 2
        minCount: 1
        maxCount: 4
        availabilityZones: [asia-southeast2-a, asia-southeast2-b]
        kubernetesVersion: "1.36"
        storageSize: 120Gi
        labels: {pool: gpu}
        taints: [{key: gpu, value: "true", effect: NoSchedule}]
        spot: true`,
	} {
		docs := renderCompositionSteps(t, gkeClusterRequest(params, true), "compositions", "cluster", "gcp-gke.yaml")
		checked := map[string]bool{}
		for _, d := range docs {
			gv, _ := d["apiVersion"].(string)
			kind, _ := d["kind"].(string)
			s, ok := schemas[strings.Replace(gv, "/", "/", 1)+"/"+kind]
			if !ok {
				continue
			}
			checked[kind] = true
			for _, e := range schemaErrors("spec", d["spec"], s.Spec) {
				t.Errorf("%s: composed %s %s", name, kind, e)
			}
		}
		for _, k := range []string{"Cluster", "NodePool"} {
			if !checked[k] {
				t.Errorf("%s: the composition composed no %s to validate", name, k)
			}
		}
	}
}

func TestTheGKENodePoolSelectsItsOwnCluster(t *testing.T) {
	docs := renderCompositionSteps(t, gkeClusterRequest(`
    provider: GCP_GKE
    region: asia-southeast2-a
    version: "1.36"
    nodePools: [{name: default, instanceType: e2-standard-4, count: 1}]`, false), "compositions", "cluster", "gcp-gke.yaml")
	for _, d := range docs {
		if d["kind"] != "NodePool" {
			continue
		}
		if dig(d, "spec", "forProvider", "clusterSelector", "matchControllerRef") != true || dig(d, "spec", "forProvider", "clusterRef") != nil {
			t.Errorf("the NodePool must select the Cluster this XR controls (composed Clusters are named <xr>-<suffix>, so a clusterRef by the XR's name never resolves); got %v", dig(d, "spec", "forProvider"))
		}
		return
	}
	t.Fatal("no NodePool composed")
}

func TestTheGKEClusterCanBeDeletedAndIsCreatable(t *testing.T) {
	docs := renderCompositionSteps(t, gkeClusterRequest(`
    provider: GCP_GKE
    region: asia-southeast2-a
    version: "1.36"
    nodePools: [{name: default, instanceType: e2-standard-4, count: 1}]`, false), "compositions", "cluster", "gcp-gke.yaml")
	for _, d := range docs {
		if d["kind"] == "Cluster" && strings.HasPrefix(fmt.Sprint(d["apiVersion"]), "container.gcp") {
			fp, _ := dig(d, "spec", "forProvider").(map[string]any)
			if fp["deletionProtection"] != false {
				t.Errorf("deletionProtection = %v; the provider defaults it to true, so deleting the DataPlane leaves a billing GKE cluster", fp["deletionProtection"])
			}
			if n, _ := fp["initialNodeCount"].(float64); n < 1 {
				t.Errorf("initialNodeCount = %v; GKE refuses a cluster whose default pool starts empty, even one removed afterwards", fp["initialNodeCount"])
			}
			if fp["minMasterVersion"] != "1.36" {
				t.Errorf("minMasterVersion = %v; the XR's version must reach the cluster", fp["minMasterVersion"])
			}
			return
		}
	}
	t.Fatal("no GKE Cluster composed")
}

// Every namespaced (.m) managed resource writes its connection Secret into its
// own namespace; a namespace in the ref is an unknown field there.
func TestNoNamespacedManagedResourceNamesAConnectionSecretNamespace(t *testing.T) {
	root := filepath.Join(controlPlaneDir(t), "compositions")
	apiVersion := regexp.MustCompile(`(?m)^\s*apiVersion:\s*(\S+)`)
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return err
		}
		b, _ := os.ReadFile(p)
		for _, doc := range strings.Split(string(b), "\n            ---") {
			m := apiVersion.FindStringSubmatch(doc)
			if m == nil || !strings.Contains(m[1], ".m.") {
				continue
			}
			if connectionSecretRefNamesANamespace(doc) {
				rel, _ := filepath.Rel(root, p)
				t.Errorf("%s: a %s managed resource sets writeConnectionSecretToRef.namespace; a namespaced MR takes a name only, and the XR composes nothing", rel, m[1])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// insideObjectManifest reports whether a line at the given indent sits inside
// an Object's `manifest:` — the embedded object, not the managed resource. A
// cluster-scoped legacy MR wrapped in an Object (provider-civo's
// CivoKubernetes) may and must name the namespace its Secret goes to.
func insideObjectManifest(before []string, at int) bool {
	for i := len(before) - 1; i >= 0; i-- {
		l := before[i]
		ind := len(l) - len(strings.TrimLeft(l, " "))
		if strings.TrimSpace(l) == "" || ind >= at {
			continue
		}
		if strings.TrimSpace(l) == "manifest:" {
			return true
		}
		at = ind
	}
	return false
}

// connectionSecretRefNamesANamespace reports whether a writeConnectionSecretToRef
// block in doc carries a namespace key.
func connectionSecretRefNamesANamespace(doc string) bool {
	lines := strings.Split(doc, "\n")
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	for i, l := range lines {
		if strings.TrimSpace(l) != "writeConnectionSecretToRef:" || insideObjectManifest(lines[:i], indent(l)) {
			continue
		}
		for _, next := range lines[i+1:] {
			if strings.TrimSpace(next) == "" {
				continue
			}
			if indent(next) <= indent(l) {
				break
			}
			if strings.HasPrefix(strings.TrimSpace(next), "namespace:") {
				return true
			}
		}
	}
	return false
}

// Once GKE reports its endpoint and CA (masterAuth is an object in v2), the
// composition registers the cluster with Argo CD.
func TestAnObservedGKEClusterIsRegisteredWithArgoCD(t *testing.T) {
	docs := renderCompositionSteps(t, gkeClusterRequest(`
    provider: GCP_GKE
    region: asia-southeast2-a
    version: "1.36"
    nodePools: [{name: default, instanceType: e2-standard-4, count: 1}]`, true), "compositions", "cluster", "gcp-gke.yaml")
	for _, d := range docs {
		m, _ := dig(d, "spec", "forProvider", "manifest").(map[string]any)
		if d["kind"] != "Object" || m == nil || m["kind"] != "Secret" {
			continue
		}
		sd, _ := m["stringData"].(map[string]any)
		if sd["server"] != "https://34.1.2.3" || !strings.Contains(fmt.Sprint(sd["config"]), `"caData": "Q0E="`) {
			t.Errorf("the Argo CD cluster Secret does not carry the observed endpoint and CA: %v", sd)
		}
		return
	}
	t.Fatal("an observed GKE cluster (endpoint + masterAuth.clusterCaCertificate) composed no Argo CD cluster Secret")
}
