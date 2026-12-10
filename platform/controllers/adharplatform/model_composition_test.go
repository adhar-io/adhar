package adharplatform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/models"
)

// The Model composition (compositions/model/serving.yaml) turns a model's
// declaration into its weights cache, its engine on the models pool, its
// Service, monitors and — in adhar-system — its routes on the AI gateway. These
// tests render it the way function-go-templating does, in-process, and through
// `crossplane render` when Docker is available, against testdata/model.

const (
	mdComposition = "compositions/model/serving.yaml"
	mdXRD         = "xrd/model.xrd.yaml"
	mdFixtureDir  = "testdata/model"
	mdManifest    = "ai/adhar-models/manifests/models.yaml"
)

/* ───────────────────────────── rendering ───────────────────────────── */

func mdTemplate(t *testing.T) *template.Template {
	t.Helper()
	var comp map[string]any
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, mdComposition)), &comp); err != nil {
		t.Fatalf("%s does not parse: %v", mdComposition, err)
	}
	src := ""
	for _, s := range toSlice(dig(comp, "spec", "pipeline")) {
		step, _ := s.(map[string]any)
		if dig(step, "functionRef", "name") == "function-go-templating" {
			src, _ = dig(step, "input", "inline", "template").(string)
		}
	}
	if src == "" {
		t.Fatalf("%s has no function-go-templating step", mdComposition)
	}
	funcs := template.FuncMap{
		"getExtraResources": func(r map[string]any, name string) []any {
			for _, k := range []string{"requiredResources", "extraResources"} {
				if m, ok := r[k].(map[string]any); ok {
					if rs, ok := m[name].(map[string]any); ok {
						items, _ := rs["items"].([]any)
						return items
					}
				}
			}
			return nil
		},
	}
	tpl, err := template.New("model").Funcs(sprig.TxtFuncMap()).Funcs(funcs).Parse(src)
	if err != nil {
		t.Fatalf("the template does not parse: %v", err)
	}
	return tpl
}

func mdExecute(t *testing.T, req map[string]any) ([]map[string]any, error) {
	t.Helper()
	raw, _ := json.Marshal(req)
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	var out bytes.Buffer
	if err := mdTemplate(t).Execute(&out, in); err != nil {
		return nil, err
	}
	var docs []map[string]any
	for _, d := range strings.Split(out.String(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("a rendered document is not YAML: %v\n%s", err, d)
		}
		if len(m) > 0 {
			docs = append(docs, m)
		}
	}
	return docs, nil
}

// mdSelects reports whether a cluster object satisfies one ExtraResources
// requirement (matchName or matchLabels, optionally namespaced).
func mdSelects(sel, obj map[string]any) bool {
	if obj["apiVersion"] != sel["apiVersion"] || obj["kind"] != sel["kind"] {
		return false
	}
	// As function-go-templating v0.12.1 asks: `namespace:` reaches Crossplane
	// for a matchName selector only; a matchLabels list is cluster-wide.
	if n, ok := sel["matchName"]; ok {
		if ns, ok := sel["namespace"]; ok && dig(obj, "metadata", "namespace") != ns {
			return false
		}
		return dig(obj, "metadata", "name") == n
	}
	labels, _ := dig(obj, "metadata", "labels").(map[string]any)
	for k, v := range sel["matchLabels"].(map[string]any) {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// mdRender runs the step twice, as Crossplane does: once to learn what it
// requires, then with it. The first pass must never fail.
func mdRender(t *testing.T, xr map[string]any, cluster []map[string]any, observed map[string]any) []map[string]any {
	t.Helper()
	obs := map[string]any{"composite": map[string]any{"resource": xr}}
	if observed != nil { // Crossplane omits an empty map; it never sends null
		obs["resources"] = observed
	}
	req := map[string]any{"observed": obs}
	docs, err := mdExecute(t, req)
	if err != nil {
		t.Fatalf("first pass of %v: %v", dig(xr, "metadata", "name"), err)
	}
	required := map[string]any{}
	for _, d := range docs {
		if d["kind"] != "ExtraResources" {
			continue
		}
		for key, raw := range d["requirements"].(map[string]any) {
			var items []any
			for _, obj := range cluster {
				if mdSelects(raw.(map[string]any), obj) {
					items = append(items, map[string]any{"resource": obj})
				}
			}
			required[key] = map[string]any{"items": items}
		}
	}
	req["requiredResources"] = required
	docs, err = mdExecute(t, req)
	if err != nil {
		t.Fatalf("second pass of %v: %v", dig(xr, "metadata", "name"), err)
	}
	return docs
}

func mdXRs(t *testing.T, specs []models.Spec, def string) map[string]map[string]any {
	t.Helper()
	out, err := models.RenderXRs(specs, def)
	if err != nil {
		t.Fatal(err)
	}
	xrs := map[string]map[string]any{}
	for _, d := range strings.Split(string(out), "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err == nil && m["kind"] == "Model" {
			xrs[dig(m, "metadata", "name").(string)] = m
		}
	}
	return xrs
}

func mdXR(t *testing.T, name string) map[string]any {
	t.Helper()
	all := append(models.Builtin(), models.Presets()...)
	xrs := mdXRs(t, all, models.DefaultModel)
	xr := xrs[name]
	if xr == nil {
		t.Fatalf("no model %s", name)
	}
	return xr
}

func mdNode(name string, gpu, ready bool) map[string]any {
	labels := map[string]any{"adhar.io/node-pool": "models"}
	if gpu {
		labels["nvidia.com/gpu.present"] = "true"
	}
	return map[string]any{"apiVersion": "v1", "kind": "Node",
		"metadata": map[string]any{"name": name, "labels": labels},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": map[bool]string{true: "True", false: "False"}[ready]}}}}
}

func mdNamespace(name string, labels map[string]any) map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name, "labels": labels}}
}

func mdByResource(docs []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, d := range docs {
		if n, _ := dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/composition-resource-name").(string); n != "" {
			out[n] = d
		}
	}
	return out
}

func mdStatus(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, d := range docs {
		if d["kind"] == "Model" {
			return d["status"].(map[string]any)
		}
	}
	t.Fatal("the composition writes no status")
	return nil
}

func mdContainer(t *testing.T, docs []map[string]any, name string) map[string]any {
	t.Helper()
	dep := mdByResource(docs)["server"]
	if dep == nil {
		t.Fatal("no Deployment")
	}
	key := "containers"
	if name == "download" {
		key = "initContainers"
	}
	for _, c := range toSlice(dig(dep, "spec", "template", "spec", key)) {
		if m := c.(map[string]any); m["name"] == name {
			return m
		}
	}
	t.Fatalf("no container %s", name)
	return nil
}

func mdArgs(c map[string]any) string { return strings.Join(toStrings(c["args"]), " ") }

var mdCPU = []map[string]any{mdNamespace("adhar-system", nil), mdNode("cpu-1", false, true)}
var mdGPU = []map[string]any{mdNamespace("adhar-system", nil), mdNode("cpu-1", false, true), mdNode("gpu-1", true, true)}

/* ───────────────────────── the package manifest ───────────────────────── */

// An unconfigured stack and a config.yaml with the default catalog must deploy
// the same thing: staging writes RenderXRs(Resolve(catalog)) over this file.
// Regenerate: go run ./platform/models/cmd/render-models > <file>.
func TestAdharModelsManifestIsTheBuiltinCatalog(t *testing.T) {
	want, err := models.RenderXRs(models.Builtin(), models.DefaultModel)
	if err != nil {
		t.Fatal(err)
	}
	if got := readStackFile(t, mdManifest); got != string(want) {
		t.Errorf("%s is not RenderXRs(Builtin(), %q); regenerate it with `go run ./platform/models/cmd/render-models`", mdManifest, models.DefaultModel)
	}
}

// platform/models.Spec IS the XRD's spec.parameters: a catalog entry in
// config.yaml becomes a Model XR field by field. A field on one side only is
// dropped (config → XR) or rejected by the apiserver (XR → strict XRD).
func TestSpecFieldsMatchTheXRD(t *testing.T) {
	var xrd map[string]any
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, mdXRD)), &xrd); err != nil {
		t.Fatal(err)
	}
	params, _ := dig(toSlice(dig(xrd, "spec", "versions"))[0].(map[string]any), "schema", "openAPIV3Schema", "properties", "spec", "properties", "parameters").(map[string]any)
	if params == nil {
		t.Fatal("the XRD has no spec.parameters")
	}
	var fromSchema func(prefix string, s map[string]any, out map[string]bool)
	fromSchema = func(prefix string, s map[string]any, out map[string]bool) {
		props, _ := s["properties"].(map[string]any)
		for k, v := range props {
			out[prefix+k] = true
			if m, ok := v.(map[string]any); ok && m["type"] == "object" {
				fromSchema(prefix+k+".", m, out)
			}
		}
	}
	var fromGo func(prefix string, typ reflect.Type, out map[string]bool)
	fromGo = func(prefix string, typ reflect.Type, out map[string]bool) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := strings.Split(f.Tag.Get("yaml"), ",")[0]
			if name == "" || name == "-" || (prefix == "" && name == "name") {
				continue
			}
			out[prefix+name] = true
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				fromGo(prefix+name+".", ft, out)
			}
		}
	}
	schema, spec := map[string]bool{}, map[string]bool{}
	fromSchema("", params, schema)
	fromGo("", reflect.TypeOf(models.Spec{}), spec)
	var onlySchema, onlySpec []string
	for k := range schema {
		if !spec[k] {
			onlySchema = append(onlySchema, k)
		}
	}
	for k := range spec {
		if !schema[k] {
			onlySpec = append(onlySpec, k)
		}
	}
	sort.Strings(onlySchema)
	sort.Strings(onlySpec)
	if len(onlySchema) > 0 {
		t.Errorf("the XRD declares %v, which platform/models.Spec lacks", onlySchema)
	}
	if len(onlySpec) > 0 {
		t.Errorf("platform/models.Spec declares %v, which the XRD lacks (the apiserver would reject it)", onlySpec)
	}
	if dig(params, "properties", "trustRemoteCode", "default") != false {
		t.Error("the XRD must default trustRemoteCode to false: it executes code from the model repository")
	}
}

// The XRD enforces the engineArgs denylist on a Model applied directly, the Go
// resolver on config; both must name the same flags.
func TestModelXRDEngineArgsRulesMatchTheDenylist(t *testing.T) {
	src := readConfigurationFile(t, mdXRD)
	const prefix = "a.split('=')[0] in ["
	i := strings.Index(src, prefix)
	if i < 0 {
		t.Fatal("the XRD has no engineArgs denylist rule")
	}
	rest := src[i+len(prefix):]
	list := rest[:strings.Index(rest, "]")]
	got := map[string]bool{}
	for _, m := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(list, -1) {
		got[m[1]] = true
	}
	want := map[string]bool{}
	for _, f := range models.DeniedEngineFlags() {
		want[f] = true
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("XRD denylist %v != platform/models %v", keysSorted(got), keysSorted(want))
	}
	if strings.Count(src, "self.all(a, !a.matches(") != 2 || strings.Count(src, "a.split('=')[0] in [") != 2 {
		t.Error("both engineArgs.vllm and engineArgs.llamacpp must carry the denylist and the metacharacter rule")
	}
}

func keysSorted(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestModelCompositionPinsTheCatalogImages(t *testing.T) {
	src := readConfigurationFile(t, mdComposition)
	for _, img := range []string{models.LlamaCppImage, models.LlamaCppCUDAImage, models.VLLMImage} {
		if !strings.Contains(src, `"`+img+`"`) {
			t.Errorf("the composition does not default to %s", img)
		}
		if !strings.Contains(img, "@sha256:") {
			t.Errorf("%s is not pinned by digest", img)
		}
	}
}

/* ─────────────────────────────── engine ─────────────────────────────── */

// engine: auto follows the models pool — vLLM on a Ready GPU node, llama.cpp
// otherwise — and keeps a vLLM model on vLLM while its GPU node merely blinks.
func TestModelEngineFollowsTheModelsPool(t *testing.T) {
	withStatus := func(xr map[string]any, engine string) map[string]any {
		raw, _ := json.Marshal(xr)
		var c map[string]any
		_ = json.Unmarshal(raw, &c)
		c["status"] = map[string]any{"engine": engine}
		return c
	}
	qwen := mdXR(t, "qwen4")
	notReadyGPU := []map[string]any{mdNamespace("adhar-system", nil), mdNode("gpu-1", true, false)}
	for name, c := range map[string]struct {
		xr      map[string]any
		cluster []map[string]any
		want    string
	}{
		"cpu pool":                     {qwen, mdCPU, "llamacpp"},
		"gpu pool":                     {qwen, mdGPU, "vllm"},
		"gpu node NotReady, new model": {qwen, notReadyGPU, "llamacpp"},
		"gpu node NotReady, was vllm":  {withStatus(qwen, "vllm"), notReadyGPU, "vllm"},
		"gpu node gone, was vllm":      {withStatus(qwen, "vllm"), mdCPU, "llamacpp"},
		"gpu node added, was llamacpp": {withStatus(qwen, "llamacpp"), mdGPU, "vllm"},
		"fast is pinned to llamacpp":   {mdXR(t, "fast"), mdGPU, "llamacpp"},
		"embedding pinned to llamacpp": {mdXR(t, "embedding"), mdGPU, "llamacpp"},
		"kimi is vllm-only":            {mdXR(t, "kimi"), mdCPU, "vllm"},
	} {
		docs := mdRender(t, c.xr, c.cluster, nil)
		if got := mdStatus(t, docs)["engine"]; got != c.want {
			t.Errorf("%s: engine %v, want %s", name, got, c.want)
		}
		if got := dig(mdByResource(docs)["server"], "metadata", "labels", "adhar.io/model-engine"); got != c.want {
			t.Errorf("%s: Deployment says engine %v", name, got)
		}
	}
	// The first call carries no required resources: it must keep the engine
	// the XR reports rather than judge an empty cluster.
	docs, err := mdExecute(t, map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": withStatus(qwen, "vllm")}}})
	if err != nil || mdStatus(t, docs)["engine"] != "vllm" {
		t.Errorf("first pass changed the engine: %v %v", err, err)
	}
}

/* ─────────────────────────────── routing ─────────────────────────────── */

// Each served name reaches its model whatever the creation order: the composed
// rule carries a METHOD match, which Gateway API (and agentgateway v1.5.0's
// RouteSet::compare_route) ranks above header count, while the static local/*
// rule has none. Mutation-tested: dropping `method: POST` from the composition
// fails here — and on Kind, a model route created after the static one then
// lost every request to llm-d (scratchpad routing/proof-2.txt).
func TestModelRoutesOutrankTheStaticLocalRule(t *testing.T) {
	docs := mdRender(t, mdXR(t, "qwen4"), mdCPU, nil)
	route := mdByResource(docs)["route"]
	if route == nil {
		t.Fatal("a platform Model composes no route")
	}
	got := map[string]bool{}
	for _, r := range toSlice(dig(route, "spec", "rules")) {
		for _, m := range toSlice(r.(map[string]any)["matches"]) {
			mm := m.(map[string]any)
			hs := toSlice(mm["headers"])
			if mm["method"] != "POST" || dig(mm, "path", "type") != "PathPrefix" || dig(mm, "path", "value") != "/v1" || len(hs) != 1 {
				t.Errorf("match %v is not POST /v1 with exactly one header", mm)
				continue
			}
			h := hs[0].(map[string]any)
			if h["type"] != "Exact" || h["name"] != "x-model" {
				t.Errorf("header match %v", h)
			}
			got[h["value"].(string)] = true
		}
		if dig(toSlice(r.(map[string]any)["backendRefs"])[0].(map[string]any), "name") != "model-qwen4" {
			t.Error("the route does not send to the model's backend")
		}
	}
	if !got["local/qwen4"] || !got["local/default"] || len(got) != 2 {
		t.Errorf("route answers %v", got)
	}
	if dig(mdByResource(docs)["backend"], "spec", "ai", "provider", "host") != "model-qwen4.adhar-system.svc.cluster.local" {
		t.Error("the backend does not address the model's Service")
	}
	if dig(mdByResource(docs)["backend"], "spec", "policies", "ai", "routes", "/v1/embeddings") != "Embeddings" {
		t.Error("without ai.routes an AI backend parses /v1/embeddings as a chat completion (400)")
	}

	// The static rule it must outrank: one header, no method.
	var static map[string]any
	for _, d := range readYAMLDocsString(t, readStackFile(t, "ai/agentgateway/manifests/llm-routes.yaml")) {
		if d["kind"] == "HTTPRoute" {
			static = d
		}
	}
	for _, r := range toSlice(dig(static, "spec", "rules")) {
		for _, m := range toSlice(r.(map[string]any)["matches"]) {
			mm := m.(map[string]any)
			if mm["method"] != nil || len(toSlice(mm["headers"])) > 1 {
				t.Errorf("static rule %v carries a method or 2+ headers: a composed model rule would no longer always win", mm)
			}
			if dig(mm, "path", "type") == "Exact" || len(fmt.Sprint(dig(mm, "path", "value"))) > len("/v1") {
				t.Errorf("static rule %v has a more specific path than the composed rules", mm)
			}
		}
	}
}

func readYAMLDocsString(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, d := range strings.Split(s, "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err == nil && len(m) > 0 {
			out = append(out, m)
		}
	}
	return out
}

// Only the Model answering local/default publishes Service model-default (the
// fallback's target), and only in adhar-system.
func TestOnlyTheDefaultModelPublishesModelDefault(t *testing.T) {
	for name, want := range map[string]bool{"qwen4": true, "fast": false, "embedding": false} {
		docs := mdRender(t, mdXR(t, name), mdCPU, nil)
		svc := mdByResource(docs)["default-service"]
		if (svc != nil) != want {
			t.Errorf("%s publishes model-default: %v", name, svc != nil)
		}
		if svc != nil && dig(svc, "metadata", "labels", "app.kubernetes.io/component") == "model-server" {
			t.Error("model-default must not carry the label the ServiceMonitor selects (double scrape)")
		}
	}
}

// The unknown-model fallback stays in the cluster when the platform serves
// models and the external provider is off. Mutation-tested (flipping the
// condition sends unknown names to OpenRouter with no key configured).
func TestLLMFallbackFollowsTheAISettings(t *testing.T) {
	stack, err := filepath.Abs("../../stack")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		spec    v1alpha1.BuildCustomizationSpec
		backend string
	}{
		{"models on, external off", v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true, AIExternalDisabled: true}, "llm-local-default"},
		{"models on, external on", v1alpha1.BuildCustomizationSpec{AIConfigured: true, AIModelsEnabled: true}, "llm-openai"},
		{"models off, external on", v1alpha1.BuildCustomizationSpec{AIConfigured: true}, "llm-openai"},
		{"created before globalSettings.ai", v1alpha1.BuildCustomizationSpec{}, "llm-openai"},
	} {
		spec := c.spec
		spec.Protocol, spec.Host, spec.Port = "https", "adhar.localtest.me", "8443"
		spec.Normalize()
		out, cleanup, err := stageStack(stack, spec, spec.TXTOwnerID())
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(out, "packages/ai/agentgateway/manifests/llm-fallback.yaml"))
		cleanup()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range readYAMLDocsString(t, string(b)) {
			if d["kind"] == "HTTPRoute" {
				for _, r := range toSlice(dig(d, "spec", "rules")) {
					for _, ref := range toSlice(r.(map[string]any)["backendRefs"]) {
						got = append(got, fmt.Sprint(ref.(map[string]any)["name"]))
					}
				}
			}
		}
		if len(got) != 1 || got[0] != c.backend {
			t.Errorf("%s: fallback goes to %v, want %s", c.name, got, c.backend)
		}
	}
}

/* ──────────────────────────── the server ──────────────────────────── */

func TestModelServerIsSizedPlacedAndProbed(t *testing.T) {
	// qwen4 on CPU: the split GGUF, every shard downloaded.
	docs := mdRender(t, mdXR(t, "qwen4"), mdCPU, nil)
	dl := mdContainer(t, docs, "download")
	var files string
	for _, e := range toSlice(dl["env"]) {
		if m := e.(map[string]any); m["name"] == "FILES" {
			files = fmt.Sprint(m["value"])
		}
		if m := e.(map[string]any); m["name"] == "HF_TOKEN" && dig(m, "valueFrom", "secretKeyRef", "optional") != true {
			t.Error("the HF token must be optional: only gated repositories need it")
		}
	}
	if strings.Count(files, "Qwen4-35B-A3B-Q4_K_M-0000") != 3 || !strings.Contains(files, "-00003-of-00003.gguf") {
		t.Errorf("a split GGUF downloads every shard; FILES=%q", files)
	}
	srv := mdContainer(t, docs, "server")
	for _, want := range []string{"--host 0.0.0.0", "--port 8000", "--alias local/qwen4,local/default", "--ctx-size 65536", "--metrics", "--no-slots", "-00001-of-00003.gguf"} {
		if !strings.Contains(mdArgs(srv), want) {
			t.Errorf("llama.cpp args %q lack %q", mdArgs(srv), want)
		}
	}
	dep := mdByResource(docs)["server"]
	pod := dig(dep, "spec", "template", "spec").(map[string]any)
	if pod["enableServiceLinks"] != false {
		t.Error("enableServiceLinks must be false (ADR-0011: one namespace, hundreds of Services)")
	}
	if dig(dep, "spec", "strategy", "type") != "Recreate" {
		t.Error("a second copy of a 33 GB model does not fit the node during a rolling update")
	}
	tol := fmt.Sprint(pod["tolerations"])
	if !strings.Contains(tol, "adhar.io/models") || !strings.Contains(tol, "NoSchedule") {
		t.Errorf("no toleration for the models pool taint: %s", tol)
	}
	if !strings.Contains(fmt.Sprint(dig(pod, "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution")), "adhar.io/node-pool") {
		t.Error("placement models-pool must REQUIRE the models pool")
	}
	for _, p := range []string{"startupProbe", "readinessProbe", "livenessProbe"} {
		probe, _ := srv[p].(map[string]any)
		if probe == nil || dig(probe, "httpGet", "path") != "/health" {
			t.Errorf("%s missing or not /health", p)
			continue
		}
		if to, _ := probe["timeoutSeconds"].(float64); to < 5 {
			t.Errorf("%s timeoutSeconds %v: a loaded node answers /health slower than that", p, probe["timeoutSeconds"])
		}
	}
	if b := dig(srv, "startupProbe", "failureThreshold").(float64) * dig(srv, "startupProbe", "periodSeconds").(float64); b < 1800 {
		t.Errorf("llama.cpp startup budget %vs is under 30 min", b)
	}

	// kimi on a GPU node: tensor parallel 8, its parsers, remote code trusted.
	docs = mdRender(t, mdXR(t, "kimi"), mdGPU, nil)
	srv = mdContainer(t, docs, "server")
	for _, want := range []string{"--tensor-parallel-size 8", "--trust-remote-code", "--enable-auto-tool-choice --tool-call-parser kimi_k2", "--reasoning-parser kimi_k2", "--served-model-name local/kimi", "--port 8000"} {
		if !strings.Contains(mdArgs(srv), want) {
			t.Errorf("vLLM args %q lack %q", mdArgs(srv), want)
		}
	}
	if dig(srv, "resources", "limits", "nvidia.com/gpu") != float64(8) {
		t.Errorf("kimi GPUs %v", dig(srv, "resources", "limits"))
	}
	if b := dig(srv, "startupProbe", "failureThreshold").(float64) * dig(srv, "startupProbe", "periodSeconds").(float64); b < 3600 {
		t.Errorf("vLLM startup budget %vs is under 60 min", b)
	}
	// No model that does not need it trusts remote code.
	if docs := mdRender(t, mdXR(t, "gpt-oss"), mdGPU, nil); strings.Contains(mdArgs(mdContainer(t, docs, "server")), "--trust-remote-code") {
		t.Error("gpt-oss renders --trust-remote-code")
	}

	// Embedding on each engine.
	docs = mdRender(t, mdXR(t, "embedding"), mdCPU, nil)
	if !strings.Contains(mdArgs(mdContainer(t, docs, "server")), "--embeddings") {
		t.Error("an embedding model on llama.cpp must run with --embeddings")
	}
	emb := models.Builtin()[2]
	emb.Engine = models.EngineVLLM
	docs = mdRender(t, mdXRs(t, []models.Spec{models.Builtin()[0], emb}, "qwen4")["embedding"], mdGPU, nil)
	if !strings.Contains(mdArgs(mdContainer(t, docs, "server")), "--runner pooling") {
		t.Error("an embedding model on vLLM must run with --runner pooling")
	}
}

// The Model is Ready only when its server is: every statusless kind is declared
// ready, and the Deployment only once its replicas are Ready.
func TestModelIsReadyOnlyWhenServing(t *testing.T) {
	xr := mdXR(t, "fast")
	for _, c := range []struct {
		observed map[string]any
		ready    string
		phase    string
	}{
		{nil, "False", "Starting"},
		{map[string]any{"server": map[string]any{"resource": map[string]any{"status": map[string]any{"readyReplicas": 0}}}}, "False", "Starting"},
		{map[string]any{"server": map[string]any{"resource": map[string]any{"status": map[string]any{"readyReplicas": 1}}}}, "True", "Serving"},
	} {
		docs := mdRender(t, xr, mdCPU, c.observed)
		for name, d := range mdByResource(docs) {
			got := dig(d, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready")
			want := "True"
			if name == "server" {
				want = c.ready
			}
			if got != want {
				t.Errorf("observed %v: %s ready=%v, want %s", c.observed, name, got, want)
			}
		}
		if p := mdStatus(t, docs)["phase"]; p != c.phase {
			t.Errorf("phase %v, want %s", p, c.phase)
		}
	}
}

// A team's Model serves on its own Service: it registers nothing on the
// platform gateway (whose routes are adhar-system's), carries plane workload
// and the namespace's organisation.
func TestTenantModelIsServiceOnly(t *testing.T) {
	xr := mdXR(t, "qwen4")
	xr["metadata"].(map[string]any)["namespace"] = "shop-dev"
	cluster := []map[string]any{mdNamespace("shop-dev", map[string]any{"adhar.io/organisation": "acme"}), mdNode("cpu-1", false, true)}
	docs := mdRender(t, xr, cluster, nil)
	res := mdByResource(docs)
	for _, n := range []string{"route", "backend", "default-service"} {
		if res[n] != nil {
			t.Errorf("a tenant Model composed %s", n)
		}
	}
	if mdStatus(t, docs)["gateway"] != "service-only" {
		t.Error("status.gateway")
	}
	for n, d := range res {
		if dig(d, "metadata", "labels", "adhar.io/plane") != "workload" || dig(d, "metadata", "labels", "adhar.io/organisation") != "acme" || dig(d, "metadata", "labels", "adhar.io/model") != "qwen4" {
			t.Errorf("%s labels %v", n, dig(d, "metadata", "labels"))
		}
	}
	if res["server"] == nil || dig(mdByResource(mdRender(t, mdXR(t, "qwen4"), mdCPU, nil))["server"], "metadata", "labels", "adhar.io/plane") != "control" {
		t.Error("a platform Model is plane control")
	}
}

// Alerts that read a metric the engine does not export never fire and read
// exactly like a healthy model. llama.cpp's names were read from the pinned
// server-v1.1.1's /metrics (scratchpad e2e/proof-llamacpp.txt); vLLM's from
// vllm/v1/metrics/loggers.py at v0.34.0.
func TestModelAlertsUseMetricsTheEnginesExport(t *testing.T) {
	exported := map[string]bool{
		"llamacpp:requests_deferred": true, "llamacpp:requests_processing": true, "llamacpp:predicted_tokens_seconds": true,
		"llamacpp:prompt_tokens_seconds": true, "llamacpp:tokens_predicted_total": true, "llamacpp:prompt_tokens_total": true,
		"vllm:num_requests_waiting": true, "vllm:num_requests_running": true,
		"vllm:time_to_first_token_seconds_bucket": true, "vllm:e2e_request_latency_seconds_bucket": true,
		"kube_deployment_spec_replicas": true, "kube_deployment_status_replicas_available": true, "kube_pod_init_container_status_running": true,
	}
	metricRe := regexp.MustCompile(`\b((?:llamacpp|vllm):[a-z_]+|kube_[a-z_]+)\{`)
	for _, c := range []struct {
		model   string
		cluster []map[string]any
	}{{"qwen4", mdCPU}, {"qwen4", mdGPU}} {
		rule := mdByResource(mdRender(t, mdXR(t, c.model), c.cluster, nil))["alerts"]
		n := 0
		for _, g := range toSlice(dig(rule, "spec", "groups")) {
			for _, r := range toSlice(g.(map[string]any)["rules"]) {
				expr := fmt.Sprint(r.(map[string]any)["expr"])
				for _, m := range metricRe.FindAllStringSubmatch(expr, -1) {
					n++
					if !exported[m[1]] {
						t.Errorf("alert %v reads %s, which the engine does not export", r.(map[string]any)["alert"], m[1])
					}
				}
			}
		}
		if n < 5 {
			t.Errorf("only %d metric references parsed", n)
		}
	}
}

/* ──────────────────────── Argo CD health ──────────────────────── */

func TestArgoCDAssessesModelHealth(t *testing.T) {
	root, _ := filepath.Abs("../../..")
	lua, _ := exec.LookPath("lua")
	for _, f := range []string{"hack/argocd/values.yaml", "hack/argocd/values-ha.yaml"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		key := "resource.customizations.health.platform.adhar.io_Model: |"
		i := strings.Index(string(b), key)
		if i < 0 {
			t.Errorf("%s declares no Argo CD health check for Model", f)
			continue
		}
		body := luaBlock(string(b)[i+len(key):])
		if lua == "" {
			continue
		}
		for _, c := range []struct{ conds, want string }{
			{`{ {type="Ready", status="True"}, {type="Synced", status="True"} }`, "Healthy"},
			{`{ {type="Ready", status="False", reason="Creating"} }`, "Progressing"},
			{`{ {type="Synced", status="False", reason="ReconcileError", message="refused"} }`, "Degraded"},
		} {
			prog := "local obj = {status = {conditions = " + c.conds + "}}\nlocal function hc()\n" + body + "\nend\nprint(hc().status)\n"
			out, err := exec.Command(lua, "-e", prog).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != c.want {
				t.Errorf("%s Model with %s: got %q (%v), want %s", f, c.conds, out, err, c.want)
			}
		}
	}
	for _, f := range []string{"platform/controllers/adharplatform/resources/argocd/install.yaml", "platform/controllers/adharplatform/resources/argocd/install-ha.yaml"} {
		b, _ := os.ReadFile(filepath.Join(root, f))
		if !bytes.Contains(b, []byte("platform.adhar.io_Model:")) {
			t.Logf("PENDING: %s has no Model health check until hack/argocd is regenerated", f)
		}
	}
}

/* ─────────────────── the real function containers ─────────────────── */

func TestModelRenderFixturesTrackTheInstalledFunctions(t *testing.T) {
	installed := map[string]string{}
	for _, d := range readYAMLDocs(t, filepath.Join(controlPlaneDir(t), "functions/functions.yaml")) {
		installed[dig(d, "metadata", "name").(string)], _ = dig(d, "spec", "package").(string)
	}
	for _, d := range readYAMLDocs(t, filepath.Join(mdFixtureDir, "functions.yaml")) {
		name := dig(d, "metadata", "name").(string)
		if pkg, _ := dig(d, "spec", "package").(string); pkg != installed[name] {
			t.Errorf("testdata runs %s as %q, the platform as %q", name, pkg, installed[name])
		}
	}
}

// The same paths through `crossplane render` (the function containers
// Crossplane runs): auto→llama.cpp, auto→vLLM on a GPU node, an embedding
// model, and a multi-GPU vLLM preset.
func TestModelCompositionRendersWithCrossplane(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping `crossplane render`, which starts the function containers")
	}
	bin, err := exec.LookPath("crossplane")
	if err != nil {
		t.Skip("the crossplane CLI is not installed; the in-process renders still ran")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("Docker is not available")
	}
	dir := t.TempDir()
	all := mdXRs(t, append(models.Builtin(), models.Presets()...), models.DefaultModel)
	for _, c := range []struct{ model, cluster, engine, arg string }{
		{"qwen4", "cluster-cpu.yaml", "llamacpp", "--alias local/qwen4,local/default"},
		{"qwen4", "cluster-gpu.yaml", "vllm", "--served-model-name local/qwen4 local/default"},
		{"embedding", "cluster-cpu.yaml", "llamacpp", "--embeddings"},
		{"kimi", "cluster-gpu.yaml", "vllm", "--tensor-parallel-size 8"},
	} {
		raw, _ := yaml.Marshal(all[c.model])
		xrFile := filepath.Join(dir, c.model+".yaml")
		if err := os.WriteFile(xrFile, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(bin, "render", xrFile, filepath.Join(controlPlaneDir(t), mdComposition), filepath.Join(mdFixtureDir, "functions.yaml"),
			"--required-resources="+filepath.Join(mdFixtureDir, c.cluster))
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := runRender(cmd); err != nil {
			t.Fatalf("crossplane render %s on %s: %v\n%s", c.model, c.cluster, err, stderr.String())
		}
		docs := readYAMLDocsString(t, stdout.String())
		var status map[string]any
		var args string
		for _, d := range docs {
			if d["kind"] == "Model" {
				status, _ = d["status"].(map[string]any)
			}
			if d["kind"] == "Deployment" {
				for _, ct := range toSlice(dig(d, "spec", "template", "spec", "containers")) {
					args = mdArgs(ct.(map[string]any))
				}
			}
		}
		if status["engine"] != c.engine || !strings.Contains(args, c.arg) {
			t.Errorf("%s on %s: engine %v, args %q (want %s, %q)", c.model, c.cluster, status["engine"], args, c.engine, c.arg)
		}
	}
}

// The prompt guards and budgets (ai/agentgateway/manifests/guardrails.yaml)
// attach to every route that carries model traffic by LABEL, because a Model's
// route is created at runtime and its name is not known to that file. A model
// route without the label skips every guard — proven on Kind: a secret in a
// prompt reached the model unmasked (scratchpad routing/proof-guardrails.txt).
func TestEveryLLMRouteCarriesTheGuardrails(t *testing.T) {
	const label = "adhar.io/llm-route"
	for _, d := range readYAMLDocsString(t, readStackFile(t, "ai/agentgateway/manifests/guardrails.yaml")) {
		if d["kind"] != "AgentgatewayPolicy" {
			continue
		}
		sel := toSlice(dig(d, "spec", "targetSelectors"))
		if len(sel) != 1 || dig(sel[0].(map[string]any), "matchLabels", label) != "true" || dig(sel[0].(map[string]any), "kind") != "HTTPRoute" {
			t.Errorf("%v does not select HTTPRoutes labelled %s=true", dig(d, "metadata", "name"), label)
		}
	}
	labelled := func(where string, d map[string]any) {
		if dig(d, "metadata", "labels", label) != "true" {
			t.Errorf("%s HTTPRoute %v is not labelled %s=true: its traffic skips the guards", where, dig(d, "metadata", "name"), label)
		}
	}
	for _, f := range []string{"ai/agentgateway/manifests/llm-routes.yaml", "ai/agentgateway/manifests/llm-fallback.yaml.tmpl"} {
		src := regexp.MustCompile(`(?m)^\{\{.*\}\}\n`).ReplaceAllString(readStackFile(t, f), "")
		for _, d := range readYAMLDocsString(t, src) {
			if d["kind"] == "HTTPRoute" {
				labelled(f, d)
			}
		}
	}
	labelled("the composed", mdByResource(mdRender(t, mdXR(t, "qwen4"), mdCPU, nil))["route"])
}

// status.node lists the nodes of THIS model's pods. The pod requirement is a
// label selector, which function-go-templating v0.12.1 sends without its
// namespace, so a pod in another namespace carrying the same adhar.io/model
// label must not count.
func TestModelNodeComesFromItsOwnNamespace(t *testing.T) {
	xr := mdXR(t, "fast")
	ns, _ := dig(xr, "metadata", "namespace").(string)
	name, _ := dig(xr, "metadata", "name").(string)
	pod := func(namespace, node string) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": "p-" + node, "namespace": namespace, "labels": map[string]any{"adhar.io/model": name, "app.kubernetes.io/component": "model-server"}},
			"spec":     map[string]any{"nodeName": node}}
	}
	cluster := append(append([]map[string]any{}, mdCPU...), pod(ns, "models-0"), pod("someone-else", "workers-9"))
	if got := mdStatus(t, mdRender(t, xr, cluster, nil))["node"]; got != "models-0" {
		t.Errorf("status.node %v; want models-0 only", got)
	}
}
