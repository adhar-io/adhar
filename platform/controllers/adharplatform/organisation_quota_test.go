package adharplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"adhar-io/adhar/platform/webhooks"
)

// An organisation's ceiling is worked out at admission from the object, and the
// capacity is granted later by its composition. The two must say the same.
func TestEveryTenantQuotaIsCountedInTheOrganisations(t *testing.T) {
	root := filepath.Join("..", "..", "controlplane", "configuration", "compositions")
	var granting []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !regexp.MustCompile(`"?requests\.cpu"?\s*[:=]`).Match(body) {
			return nil
		}
		kind := regexp.MustCompile(`(?s)compositeTypeRef:.*?kind: (\w+)`).FindSubmatch(body)
		if kind == nil {
			t.Fatalf("%s names no composite kind", path)
		}
		// The organisation's own home namespace and CI sandbox are not projects.
		if k := string(kind[1]); k != "Organisation" && !slices.Contains(granting, k) {
			granting = append(granting, k)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(granting)
	counted := slices.Sorted(slices.Values(webhooks.GrantingKinds))
	if !slices.Equal(granting, counted) {
		t.Errorf("compositions grant a CPU quota for %v; the organisation's ceiling counts %v", granting, counted)
	}

	for name, c := range map[string]struct {
		kind  string
		parts []string
		in    map[string]any
	}{
		"project": {"Project", []string{"compositions", "project", "local.yaml"}, map[string]any{
			"name": "shop", "organisation": tenancyTestOrg, "team": tenancyTestTeam, "cpuQuota": "3", "memoryQuota": "5Gi", "podQuota": int64(7)}},
		"project with its own environments": {"Project", []string{"compositions", "project", "local.yaml"}, map[string]any{
			"name": "shop", "organisation": tenancyTestOrg, "team": tenancyTestTeam, "cpuQuota": "3", "memoryQuota": "5Gi", "podQuota": int64(7),
			"environments": []any{map[string]any{"name": "dev", "cpuQuota": "1"}, map[string]any{"name": "prod", "podQuota": int64(11), "memoryQuota": ""}}}},
		"project named after its organisation": {"Project", []string{"compositions", "project", "local.yaml"}, map[string]any{
			"name": tenancyTestOrg, "organisation": tenancyTestOrg, "team": tenancyTestTeam, "cpuQuota": "3", "memoryQuota": "5Gi", "podQuota": int64(7)}},
		"environment": {"Environment", []string{"compositions", "env", "local.yaml"}, map[string]any{
			"name": "shop-dev", "project": "shop", "organisation": tenancyTestOrg, "tier": "dev", "cpuQuota": "3", "memoryQuota": "5Gi", "podQuota": int64(7)}},
		"agent": {"AgentWorkload", []string{"compositions", "agent", "kubernetes.yaml"}, map[string]any{
			"name": "bot", "organisation": tenancyTestOrg, "resources": map[string]any{"cpu": "3", "memory": "5Gi", "pods": int64(7)}}},
		"agent that states nothing": {"AgentWorkload", []string{"compositions", "agent", "kubernetes.yaml"}, map[string]any{
			"name": "bot", "organisation": tenancyTestOrg}},
	} {
		docs := renderGoTemplate(t, tenancyRequest(c.kind, toString(c.in["name"]), c.in), c.parts...)
		var cpu, memory, pods resource.Quantity
		add := func(into *resource.Quantity, raw any) {
			q, err := resource.ParseQuantity(fmt.Sprint(raw))
			if err != nil {
				t.Fatalf("%s: quota %v: %v", name, raw, err)
			}
			into.Add(q)
		}
		for _, d := range docs {
			if m := asMap(dig(d, "spec", "forProvider", "manifest")); toString(m["kind"]) == "ResourceQuota" {
				hard := asMap(dig(m, "spec", "hard"))
				if hard["limits.cpu"] != hard["requests.cpu"] || hard["limits.memory"] != hard["requests.memory"] {
					t.Errorf("%s: requests and limits differ, so one number no longer describes the quota: %v", name, hard)
				}
				add(&cpu, hard["requests.cpu"])
				add(&memory, hard["requests.memory"])
				add(&pods, hard["pods"])
			}
			if toString(d["kind"]) == "Environment" && c.kind != "Environment" {
				p := asMap(dig(d, "spec", "parameters"))
				add(&cpu, p["cpuQuota"])
				add(&memory, p["memoryQuota"])
				add(&pods, p["podQuota"])
			}
		}
		got, err := webhooks.QuotaGrantedBy(&unstructured.Unstructured{Object: asMap(dig(tenancyRequest(c.kind, toString(c.in["name"]), c.in), "observed", "composite", "resource"))})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cpu.IsZero() || got.CPU.Cmp(cpu) != 0 || got.Memory.Cmp(memory) != 0 || got.Pods != pods.Value() {
			t.Errorf("%s: the composition grants cpu %s, memory %s, pods %s; the ceiling counts %s, %s, %d",
				name, cpu.String(), memory.String(), pods.String(), got.CPU.String(), got.Memory.String(), got.Pods)
		}
	}
}

// Every counted kind is sent to a handler the controller serves.
func TestTheQuotaWebhooksCoverEveryCountedKind(t *testing.T) {
	plural := map[string]string{"Project": "projects", "Environment": "environments", "AgentWorkload": "agentworkloads"}
	sent := map[string]string{}
	for _, d := range yamlDocs(t, filepath.Join("..", "..", "stack", "packages", "security", "adhar-tenant-quotas", "manifests", "webhook.yaml")) {
		if toString(d["kind"]) != "ValidatingWebhookConfiguration" {
			continue
		}
		for _, raw := range toSlice(d["webhooks"]) {
			w := asMap(raw)
			if toString(w["failurePolicy"]) != "Ignore" {
				t.Errorf("webhook %v blocks every project while the controller is down", w["name"])
			}
			for _, rule := range toSlice(w["rules"]) {
				ops := toSlice(asMap(rule)["operations"])
				if !slices.Contains(ops, any("CREATE")) || !slices.Contains(ops, any("UPDATE")) {
					t.Errorf("webhook %v does not see every write: %v", w["name"], ops)
				}
				for _, r := range toSlice(asMap(rule)["resources"]) {
					sent[toString(r)] = toString(dig(w, "clientConfig", "service", "path"))
				}
			}
		}
	}
	for _, kind := range webhooks.GrantingKinds {
		want := webhooks.PathValidateOrganisationQuota
		if kind == "Project" {
			want = webhooks.PathValidateProject
		}
		if got := sent[plural[kind]]; got != want {
			t.Errorf("%s is sent to %q, want %q", kind, got, want)
		}
	}
}
