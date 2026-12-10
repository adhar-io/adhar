package gameday

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The console ↔ platform parity fixtures (design 0026 §15.2, G3): one file per
// case, {"name", "input": <NewChaosEngine>, "engine": <ChaosEngine>}, in the
// console's key order. The console vendors this directory as
// modules/platform/src/gamedays/data/testdata/gameday-engines/ and asserts
// JSON.stringify(engineManifest(input)) === JSON.stringify(engine).
// Regenerate with ADHAR_UPDATE_GOLDEN=1.
var adHocCases = []NewChaosEngine{
	{Name: "pod-delete-one-with-probe", Fault: "pod-delete", TargetNamespace: "shop-test", Label: "app=checkout", Mode: "one",
		SteadyState: &SteadyStateProbe{URL: "http://checkout.shop-test.svc:8080/healthz", StatusCode: 200, IntervalSeconds: 2}},
	{Name: "latency-percent-overrides", Fault: "pod-network-latency", TargetNamespace: "shop-test", Label: "app=cart", Mode: "percent", Percent: " 30 ",
		Env: OrderedEnv{{"NETWORK_LATENCY", "300"}, {"DESTINATION_HOSTS", "payments.shop-test.svc"}, {"TOTAL_CHAOS_DURATION", "90"}}},
	{Name: "cpu-all-statefulset", Fault: "pod-cpu-hog", TargetNamespace: "data-dev", Label: "app=ledger", AppKind: "statefulset", Mode: "all"},
	{Name: "percent-defaults-to-50", Fault: "pod-memory-hog", TargetNamespace: "shop-dev", Mode: "percent"},
	{Name: "container-kill-empty-default-knob", Fault: "container-kill", TargetNamespace: "shop-test", Label: "app=checkout", AppKind: "rollout", Mode: "one",
		Env: OrderedEnv{{"TARGET_CONTAINER", "app"}}},
	{Name: "container-kill-skips-empty-knob", Fault: "container-kill", TargetNamespace: "shop-test", Label: "app=checkout", Mode: "one"},
	{Name: "node-drain-named-node", Fault: "node-drain", TargetNamespace: "shop-test", Mode: "one", Node: "worker-2",
		SteadyState: &SteadyStateProbe{URL: "https://checkout.adhar.localtest.me:8443/?a=1&b=<2>", StatusCode: 204, IntervalSeconds: 5}},
}

type adHocFixture struct {
	Name   string          `json:"name"`
	Input  NewChaosEngine  `json:"input"`
	Engine json.RawMessage `json:"engine"`
}

func fixtureBytes(t *testing.T, f adHocFixture) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(f); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestAdHocEnginesMatchTheParityFixtures(t *testing.T) {
	cat := loadCatalogue(t)
	dir := filepath.Join("testdata", "gameday-engines")
	update := os.Getenv("ADHAR_UPDATE_GOLDEN") == "1"
	if update {
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]bool{}
	for _, in := range adHocCases {
		engine, err := AdHocEngine(cat, in)
		if err != nil {
			t.Fatalf("%s: %v", in.Name, err)
		}
		path := filepath.Join(dir, in.Name+".json")
		want[in.Name+".json"] = true
		got := fixtureBytes(t, adHocFixture{Name: in.Name, Input: in, Engine: engine})
		if update {
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		disk, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (regenerate with ADHAR_UPDATE_GOLDEN=1)", err)
		}
		if !bytes.Equal(disk, got) {
			t.Errorf("%s: the fixture differs from AdHocEngine (regenerate with ADHAR_UPDATE_GOLDEN=1 and copy to the console)\n--- disk\n%s\n--- built\n%s", path, disk, got)
		}
		// The fixture's input must decode back to the same request (the
		// console reads it as NewChaosEngine).
		var back adHocFixture
		if err := json.Unmarshal(disk, &back); err != nil {
			t.Fatal(err)
		}
		again, _ := AdHocEngine(cat, back.Input)
		var compact bytes.Buffer
		_ = json.Compact(&compact, back.Engine)
		if !bytes.Equal(again, compact.Bytes()) {
			t.Errorf("%s: the fixture's input does not rebuild its engine", in.Name)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !want[e.Name()] {
			t.Errorf("stale fixture %s", e.Name())
		}
	}
}

// The rules the fixtures pin, stated directly.
func TestAdHocEngineFollowsTheConsoleRules(t *testing.T) {
	cat := loadCatalogue(t)
	build := func(in NewChaosEngine) map[string]any {
		b, err := AdHocEngine(cat, in)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m
	}
	envOf := func(m map[string]any) []string {
		var out []string
		for _, v := range dig(m, "spec", "experiments").([]any)[0].(map[string]any)["spec"].(map[string]any)["components"].(map[string]any)["env"].([]any) {
			out = append(out, v.(map[string]any)["name"].(string)+"="+v.(map[string]any)["value"].(string))
		}
		return out
	}
	m := build(adHocCases[1])
	if got := strings.Join(envOf(m), ","); got != "TOTAL_CHAOS_DURATION=90,NETWORK_LATENCY=300,JITTER=0,DESTINATION_HOSTS=payments.shop-test.svc,PODS_AFFECTED_PERC=30" {
		t.Errorf("env order/values: %s", got)
	}
	m = build(adHocCases[6])
	if dig(m, "spec", "appinfo") != nil {
		t.Error("a node fault carries no appinfo")
	}
	if got := strings.Join(envOf(m), ","); !strings.HasSuffix(got, "TARGET_NODES=worker-2") || strings.Contains(got, "PODS_AFFECTED_PERC") {
		t.Errorf("node fault env: %s", got)
	}
	m = build(adHocCases[3])
	if got := strings.Join(envOf(m), ","); !strings.Contains(got, "PODS_AFFECTED_PERC=50") {
		t.Errorf("percent with no value must default to 50: %s", got)
	}
	if dig(m, "spec", "appinfo", "appkind") != "deployment" || dig(m, "spec", "appinfo", "applabel") != nil {
		t.Errorf("appinfo defaults: %v", dig(m, "spec", "appinfo"))
	}
	if _, err := AdHocEngine(cat, NewChaosEngine{Fault: "rm-rf", Mode: "one"}); err == nil {
		t.Error("an unknown fault must be refused")
	}
	b, _ := AdHocEngine(cat, adHocCases[0])
	keys := []string{`"apiVersion"`, `"kind"`, `"metadata"`, `"spec"`, `"engineState"`, `"annotationCheck"`, `"chaosServiceAccount"`, `"jobCleanUpPolicy"`, `"appinfo"`, `"experiments"`}
	pos := []int{}
	for _, k := range keys {
		pos = append(pos, bytes.Index(b, []byte(k)))
	}
	if !sort.IntsAreSorted(pos) {
		t.Errorf("key order differs from the console's: %s", b)
	}
}
