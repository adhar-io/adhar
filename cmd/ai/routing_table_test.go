package ai

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The table `adhar ai models --routes` prints is a hand-written copy of what the
// gateway routes; this holds the copy to the manifests: every backend an LLM
// route sends to appears in the table, and the table names no backend that no
// route uses. A route added without a row (or a row left behind) fails here.
func TestRoutingTableNamesEveryGatewayBackend(t *testing.T) {
	root := filepath.Join("..", "..")
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	routes := read("platform/stack/packages/ai/agentgateway/manifests/llm-routes.yaml") +
		read("platform/stack/packages/ai/agentgateway/manifests/llm-fallback.yaml.tmpl")
	composed := read("platform/controlplane/configuration/compositions/model/serving.yaml")

	// backendRefs entries in the static routes: `- name: <x>` directly under
	// backendRefs (the group/kind lines follow).
	refRe := regexp.MustCompile(`(?m)^\s*- name: (llm-[a-z0-9-]+)\s*$`)
	want := map[string]bool{}
	for _, m := range refRe.FindAllStringSubmatch(routes, -1) {
		want[m[1]] = true
	}
	if len(want) < 4 {
		t.Fatalf("parsed only %v from the static routes; the regexp no longer matches their shape", want)
	}
	// The composed per-model route targets AgentgatewayBackend model-<name>.
	if !strings.Contains(composed, "kind: AgentgatewayBackend\n                      name: {{ $svc }}") {
		t.Fatal("the Model composition no longer routes to its AgentgatewayBackend model-<name>; update the table")
	}
	want["model-<name>"] = true

	have := map[string]bool{}
	for _, r := range routingTable {
		for _, b := range strings.Split(r.Backend, "|") {
			have[strings.TrimSpace(b)] = true
		}
	}
	var missing, extra []string
	for b := range want {
		if !have[b] {
			missing = append(missing, b)
		}
	}
	for b := range have {
		if !want[b] {
			extra = append(extra, b)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("the gateway routes to %v, which routingTable does not show", missing)
	}
	if len(extra) > 0 {
		t.Errorf("routingTable shows %v, which no gateway route uses", extra)
	}
}
