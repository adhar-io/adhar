package adharplatform

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The designer's level-C lint (design 0029 §7.7) answered 503 lint_unavailable
// on every cluster: the console reads TEMPORAL_LINT_URL and forwards
// `POST /lint`, and neither the env nor the endpoint it names existed. The
// endpoint is `adhar workflow interpreter lint-server` (cmd/workflow/
// lint_server.go) in Deployment adhar-interpreter-lint.
//
// The console reads the env in ANOTHER repository: adhar-console
// apps/console/app/server/workflows/handler.ts, `lint:`. Rename it there and this
// constant must follow.
const (
	consoleTemporalLintEnv = "TEMPORAL_LINT_URL"
	temporalLintTemplate   = "manifests/platform/interpreter-lint.yaml"
	temporalPkg            = "application/temporal"
	lintTestImage          = "ghcr.io/adhar-io/adhar:0.0.0-lint-test"
)

func stagedTemporalLintDocs(t *testing.T) []map[string]any {
	t.Helper()
	src := filepath.Join(stackPackagesDir(t), filepath.FromSlash(temporalPkg))
	t.Setenv(PlatformImageEnv, "")
	out, cleanup, err := stageStackWith(src, stackTemplateData{platformImage: lintTestImage})
	if err != nil {
		t.Fatalf("staging %s: %v", temporalPkg, err)
	}
	defer cleanup()
	b, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(temporalLintTemplate)))
	if err != nil {
		t.Fatalf("the staged temporal package has no %s: %v", temporalLintTemplate, err)
	}
	var docs []map[string]any
	for _, d := range strings.Split(string(b), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("%s: %v", temporalLintTemplate, err)
		}
		if m != nil {
			docs = append(docs, m)
		}
	}
	return docs
}

func lintDoc(docs []map[string]any, kind, name string) map[string]any {
	for _, d := range docs {
		if d["kind"] == kind && nestedMap(d, "metadata")["name"] == name {
			return d
		}
	}
	return nil
}

// TestTheInterpreterLintEndpointHoldsNothing: it runs the platform image's
// lint-server, holds no token, Secret or env, is listed by the overlay, its
// Service reaches it, the console points at that Service, and only the console
// may reach it while it may reach nothing.
func TestTheInterpreterLintEndpointHoldsNothing(t *testing.T) {
	docs := stagedTemporalLintDocs(t)
	dep := lintDoc(docs, "Deployment", "adhar-interpreter-lint")
	svc := lintDoc(docs, "Service", "adhar-interpreter-lint")
	cnp := lintDoc(docs, "CiliumNetworkPolicy", "adhar-interpreter-lint")
	if dep == nil || svc == nil || cnp == nil {
		t.Fatalf("%s must declare the Deployment, Service and CiliumNetworkPolicy adhar-interpreter-lint", temporalLintTemplate)
	}

	pod := nestedMap(dep, "spec", "template", "spec")
	if pod["automountServiceAccountToken"] != false {
		t.Error("the lint pod mounts a ServiceAccount token; it must hold no credential (§7.7)")
	}
	if len(sliceOfMaps(pod["volumes"])) > 0 {
		t.Error("the lint pod mounts volumes; it validates a document and needs none")
	}
	containers := sliceOfMaps(pod["containers"])
	if len(containers) != 1 {
		t.Fatalf("the lint pod runs %d containers, want 1", len(containers))
	}
	c := containers[0]
	if c["image"] != lintTestImage {
		t.Errorf("the lint container runs %v, not the platform image the seed renders (%s)", c["image"], lintTestImage)
	}
	if args := fmt.Sprint(c["args"]); !strings.Contains(args, "interpreter lint-server") {
		t.Errorf("the lint container runs %s, not `workflow interpreter lint-server`", args)
	}
	if c["env"] != nil || c["envFrom"] != nil {
		t.Error("the lint container carries env; nothing it does needs configuration, and a Secret ref is a credential it must not hold")
	}
	port := ""
	for _, p := range sliceOfMaps(c["ports"]) {
		if p["name"] == "http" {
			port = fmt.Sprint(p["containerPort"])
		}
	}
	if !strings.Contains(fmt.Sprint(c["args"]), "--addr=:"+port) || port == "" {
		t.Errorf("the container port %q is not the address lint-server listens on (%v)", port, c["args"])
	}

	podLabels := nestedMap(dep, "spec", "template", "metadata", "labels")
	for k, v := range nestedMap(svc, "spec", "selector") {
		if podLabels[k] != v {
			t.Errorf("Service selector %s=%v does not match the lint pods", k, v)
		}
	}
	svcPort := ""
	for _, p := range sliceOfMaps(nestedMap(svc, "spec")["ports"]) {
		if p["targetPort"] == "http" {
			svcPort = fmt.Sprint(p["port"])
		}
	}
	if svcPort == "" {
		t.Error("the Service does not target the container's http port")
	}

	// Only the console in, nothing out.
	for k, v := range nestedMap(cnp, "spec", "endpointSelector", "matchLabels") {
		if podLabels[k] != v {
			t.Errorf("the policy's endpointSelector %s=%v does not select the lint pods", k, v)
		}
	}
	if eg, ok := nestedMap(cnp, "spec")["egress"].([]any); !ok || len(eg) != 0 {
		t.Error("the lint pod must be allowed no egress (egress: [])")
	}
	if nestedMap(cnp, "spec", "enableDefaultDeny")["egress"] != true {
		t.Error("an empty egress list only denies when the policy enables default deny for egress")
	}
	for _, rule := range sliceOfMaps(nestedMap(cnp, "spec")["ingress"]) {
		for _, from := range sliceOfMaps(rule["fromEndpoints"]) {
			ml, _ := from["matchLabels"].(map[string]any)
			if ml["app"] != "console" || ml["k8s:io.kubernetes.pod.namespace"] != "adhar-system" {
				t.Errorf("the lint policy admits %v; only the console's pods may ask", from)
			}
		}
		if ents, ok := rule["fromEntities"].([]any); ok && fmt.Sprint(ents) != "[host]" {
			t.Errorf("the lint policy admits entities %v; only the host (probes)", ents)
		}
	}

	// The overlay deploys it.
	kust := readStackFile(t, temporalPkg+"/manifests/platform/kustomization.yaml")
	if !strings.Contains(kust, "\n  - interpreter-lint.yaml\n") {
		t.Error("manifests/platform/kustomization.yaml does not list interpreter-lint.yaml (the rendered name): nothing deploys the endpoint")
	}

	// The console names it.
	cdep := stackObject(t, consoleManifest, "Deployment", "adhar-console")
	cc := consoleContainer(t, nestedMap(cdep, "spec", "template", "spec"))
	raw := ""
	for _, e := range sliceOfMaps(cc["env"]) {
		if e["name"] == consoleTemporalLintEnv {
			raw, _ = e["value"].(string)
		}
	}
	if raw == "" {
		t.Fatalf("the console sets no %s: the designer's lint answers 503 lint_unavailable", consoleTemporalLintEnv)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("%s = %q: %v", consoleTemporalLintEnv, raw, err)
	}
	if want := "adhar-interpreter-lint.adhar-system.svc.cluster.local"; u.Hostname() != want {
		t.Errorf("%s names host %q, not the lint Service %s", consoleTemporalLintEnv, u.Hostname(), want)
	}
	if p := u.Port(); (p == "" && svcPort != "80") || (p != "" && p != svcPort) {
		t.Errorf("%s reaches port %q, the Service listens on %s", consoleTemporalLintEnv, p, svcPort)
	}
	if strings.TrimRight(u.Path, "/") != "" {
		t.Errorf("%s carries a path %q; the console appends /lint itself", consoleTemporalLintEnv, u.Path)
	}
}
