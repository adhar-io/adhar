package adharplatform

// GameDay (docs/design/0026 §8.3–§8.4, docs/GAMEDAYS.md): the composition that
// validates a plan server-side and renders it into a workflow made ONLY of the
// vetted step library. The in-process renders below use the composition's own
// template with function-go-templating's helpers; TestGameDayRendersWithCrossplane
// runs the real function containers over the same inputs.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"adhar-io/adhar/platform/gameday"
	"adhar-io/adhar/platform/utils/files"
)

const (
	gdComposition = "compositions/gameday/argo.yaml"
	gdStepsFile   = "manifests/catalog/adhar-gameday-steps.yaml.tmpl"
)

// gdWorld is what the cluster holds when the plan renders.
type gdWorld struct {
	home       map[string]string            // the XR namespace's labels (nil: not readable)
	namespaces map[string]map[string]string // every namespace, by name
	settings   map[string]string            // adhar-chaos-settings data (nil: missing)
	catalogue  bool
}

func gdDefaultWorld(t *testing.T) gdWorld {
	t.Helper()
	ns := func(env string, org string) map[string]string {
		return map[string]string{"adhar.io/organisation": org, "adhar.io/team": "payments", "adhar.io/project": "shop",
			"adhar.io/environment": env, "adhar.io/tier": map[bool]string{true: "prod", false: "nonprod"}[env == "prod"], "adhar.io/plane": "workload"}
	}
	return gdWorld{
		home: map[string]string{"adhar.io/organisation": "acme", "adhar.io/team": "payments", "adhar.io/project": "shop", "adhar.io/plane": "workload"},
		namespaces: map[string]map[string]string{
			"shop-dev": ns("dev", "acme"), "shop-test": ns("test", "acme"), "shop-prod": ns("prod", "acme"),
			// Another organisation's project of the same name: never a target.
			"globex-shop-test": ns("test", "globex"),
			// Another project of this organisation.
			"cart-test": {"adhar.io/organisation": "acme", "adhar.io/project": "cart", "adhar.io/environment": "test"},
		},
		settings:  gdSettings(t),
		catalogue: true,
	}
}

func gdSettings(t *testing.T) map[string]string {
	t.Helper()
	cm := stackObject(t, litmusDir+"chaos-settings.yaml", "ConfigMap", "adhar-chaos-settings")
	out := map[string]string{}
	for k, v := range dig(cm, "data").(map[string]any) {
		out[k] = argoStr(v)
	}
	return out
}

func gdCatalogueConfigMap(t *testing.T) map[string]any {
	t.Helper()
	return stackObject(t, litmusDir+"gameday-catalogue.yaml", "ConfigMap", "adhar-gameday-catalogue")
}

// gdExample is examples/gameday.yaml as the API server would hand it over.
func gdExample(t *testing.T) map[string]any {
	t.Helper()
	docs := readYAMLDocs(t, filepath.Join(examplesDir(t), "gameday.yaml"))
	if len(docs) != 1 {
		t.Fatalf("examples/gameday.yaml holds %d documents", len(docs))
	}
	xr := docs[0]
	md := xr["metadata"].(map[string]any)
	md["uid"], md["generation"] = "0b1f0000-0000-4000-8000-000000000001", 3
	return xr
}

// gdRequiredResources is what the ExtraResources requirements resolve to in w,
// honouring matchName / matchLabels the way Crossplane does.
func gdRequiredResources(t *testing.T, w gdWorld, project string) map[string]any {
	t.Helper()
	item := func(r map[string]any) map[string]any { return map[string]any{"resource": r} }
	nsObj := func(name string, labels map[string]string) map[string]any {
		l := map[string]any{}
		for k, v := range labels {
			l[k] = v
		}
		return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name, "labels": l}}
	}
	out := map[string]any{}
	home := []any{}
	if w.home != nil {
		home = append(home, item(nsObj("shop", w.home)))
	}
	out["homeNamespace"] = map[string]any{"items": home}
	cat := []any{}
	if w.catalogue {
		cat = append(cat, item(gdCatalogueConfigMap(t)))
	}
	out["catalogue"] = map[string]any{"items": cat}
	set := []any{}
	if w.settings != nil {
		d := map[string]any{}
		for k, v := range w.settings {
			d[k] = v
		}
		set = append(set, item(map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "adhar-chaos-settings", "namespace": "adhar-system"}, "data": d}))
	}
	out["settings"] = map[string]any{"items": set}
	if project != "" {
		var names []string
		for n, l := range w.namespaces {
			if l["adhar.io/project"] == project {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		pns := []any{}
		for _, n := range names {
			pns = append(pns, item(nsObj(n, w.namespaces[n])))
		}
		out["projectNamespaces"] = map[string]any{"items": pns}
	}
	return out
}

// gdRender renders xr in w, running the passes Crossplane runs until the
// requirements are stable, and returns the final documents.
func gdRender(t *testing.T, xr map[string]any, w gdWorld) []map[string]any {
	t.Helper()
	project := ""
	var docs []map[string]any
	for pass := 0; pass < 4; pass++ {
		req := map[string]any{
			"observed":       map[string]any{"composite": map[string]any{"resource": xr}},
			"extraResources": gdRequiredResources(t, w, project),
		}
		docs = renderGoTemplate(t, req, gdComposition)
		er := docOfKind(docs, "ExtraResources")
		if er == nil {
			t.Fatal("the composition asks for no ExtraResources")
		}
		next, _ := dig(er, "requirements", "projectNamespaces", "matchLabels", "adhar.io/project").(string)
		if next == project {
			return docs
		}
		project = next
	}
	t.Fatal("the composition's requirements never settle")
	return nil
}

func gdKinds(docs []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, d := range docs {
		if k, _ := d["kind"].(string); k != "" {
			out[k] = d
		}
	}
	return out
}

func gdValidation(docs []map[string]any) (blocks []string, all []string) {
	xr := gdKinds(docs)["GameDay"]
	list, _ := dig(xr, "status", "validation").([]any)
	for _, raw := range list {
		m := raw.(map[string]any)
		s := argoStr(m["level"]) + ": " + argoStr(m["message"])
		all = append(all, s)
		if m["level"] == "block" {
			blocks = append(blocks, argoStr(m["message"]))
		}
	}
	return blocks, all
}

func gdParams(t *testing.T, xr map[string]any) map[string]any {
	t.Helper()
	return dig(xr, "spec", "parameters").(map[string]any)
}

func gdClone(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func gdTasks(t *testing.T, wt map[string]any) []map[string]any {
	t.Helper()
	for _, raw := range dig(wt, "spec", "templates").([]any) {
		m := raw.(map[string]any)
		if m["name"] == "gameday" {
			var out []map[string]any
			for _, task := range dig(m, "dag", "tasks").([]any) {
				out = append(out, task.(map[string]any))
			}
			return out
		}
	}
	t.Fatal("the WorkflowTemplate has no `gameday` DAG")
	return nil
}

// The example renders: a WorkflowTemplate in the plan's namespace, aimed at the
// project's own test environment, with a mutex per environment, the onExit
// handler and an immutable plan snapshot.
func TestGameDayCompositionRendersTheExample(t *testing.T) {
	docs := gdRender(t, gdExample(t), gdDefaultWorld(t))
	if blocks, all := gdValidation(docs); len(blocks) > 0 {
		t.Fatalf("the example is blocked: %v (all: %v)", blocks, all)
	}
	k := gdKinds(docs)
	wt := k["WorkflowTemplate"]
	if wt == nil {
		t.Fatal("the example renders no WorkflowTemplate")
	}
	if k["CronWorkflow"] != nil {
		t.Error("an attended plan rendered a CronWorkflow")
	}
	if dig(wt, "metadata", "name") != "gameday-checkout-dependency-failures" || dig(wt, "metadata", "namespace") != "shop" {
		t.Errorf("WorkflowTemplate is %v/%v", dig(wt, "metadata", "namespace"), dig(wt, "metadata", "name"))
	}
	for key, want := range map[string]string{"adhar.io/organisation": "acme", "adhar.io/team": "payments", "adhar.io/project": "shop",
		"adhar.io/environment": "test", "adhar.io/plane": "workload", "adhar.io/gameday-plan": "checkout-dependency-failures"} {
		if got := argoStr(dig(wt, "metadata", "labels", key)); got != want {
			t.Errorf("label %s = %q, want %q", key, got, want)
		}
	}
	spec := wt["spec"].(map[string]any)
	if spec["serviceAccountName"] != "adhar-gameday" || spec["onExit"] != "finalize" || spec["entrypoint"] != "gameday" {
		t.Errorf("identity/entrypoint/onExit = %v/%v/%v", spec["serviceAccountName"], spec["entrypoint"], spec["onExit"])
	}
	mutex := dig(spec, "synchronization", "mutexes").([]any)[0].(map[string]any)
	if mutex["name"] != "chaos-shop-test" || mutex["namespace"] != "adhar-system" {
		t.Errorf("mutex = %v, want chaos-shop-test in adhar-system (one game day per environment)", mutex)
	}
	ttl := dig(spec, "ttlStrategy").(map[string]any)
	for _, f := range []string{"secondsAfterCompletion", "secondsAfterSuccess", "secondsAfterFailure"} {
		if ttl[f] == nil {
			t.Errorf("ttlStrategy lacks %s (D-23: all three)", f)
		}
	}
	if ads, _ := spec["activeDeadlineSeconds"].(float64); ads <= 600 {
		t.Errorf("activeDeadlineSeconds = %v", spec["activeDeadlineSeconds"])
	}
	// The plan argument has one allowed value: the snapshot.
	var snap map[string]any
	for _, raw := range dig(spec, "arguments", "parameters").([]any) {
		p := raw.(map[string]any)
		if p["name"] != "plan" {
			continue
		}
		enum, _ := p["enum"].([]any)
		if len(enum) != 1 || enum[0] != p["value"] {
			t.Errorf("the plan argument can be overridden at submit time (enum %v)", enum)
		}
		if err := json.Unmarshal([]byte(argoStr(p["value"])), &snap); err != nil {
			t.Fatalf("the plan snapshot is not JSON: %v", err)
		}
	}
	if snap["environmentNamespace"] != "shop-test" || snap["project"] != "shop" || snap["generation"] != float64(3) {
		t.Errorf("snapshot = env ns %v, project %v, generation %v", snap["environmentNamespace"], snap["project"], snap["generation"])
	}
	// Stage 2 has a declared checkpoint; stage 1 stops the run on a failed hypothesis.
	names := map[string]map[string]any{}
	for _, task := range gdTasks(t, wt) {
		names[argoStr(task["name"])] = task
	}
	for _, want := range []string{"guard", "preflight", "s1-f0", "s1-load0", "s1-recover", "cp2", "s2-f0", "s2-load0", "s2-recover"} {
		if names[want] == nil {
			t.Errorf("the DAG has no task %s", want)
		}
	}
	if got := argoStr(names["preflight"]["depends"]); got != "guard.Daemoned" {
		t.Errorf("preflight depends on %q; no injection may start before the guard watches it", got)
	}
	if got := argoStr(names["s2-f0"]["when"]); got != "'{{tasks.cp2.outputs.parameters.decision}}' == 'proceed'" {
		t.Errorf("s2-f0 when = %q", got)
	}
	if got := argoStr(names["s1-recover"]["depends"]); got != "s1-f0.Succeeded && s1-load0.Succeeded" {
		t.Errorf("s1-recover depends = %q", got)
	}
	xr := k["GameDay"]
	if dig(xr, "status", "namespace") != "shop-test" || dig(xr, "status", "template") != "gameday-checkout-dependency-failures" {
		t.Errorf("status = %v", dig(xr, "status"))
	}
	targets := dig(xr, "status", "targets").([]any)
	if len(targets) != 2 || dig(targets[0].(map[string]any), "selector") != "adhar.io/application=checkout" {
		t.Errorf("status.targets = %v", targets)
	}
}

// A plan can only aim at its OWN project's environments: the target namespace
// is resolved from the namespaces labelled with the project (and organisation),
// never given, so another organisation's `shop-test` or another project's
// namespace is unreachable by construction.
func TestGameDayRefusesForeignTargets(t *testing.T) {
	// The namespace is not a project's home: nothing renders.
	w := gdDefaultWorld(t)
	w.home = map[string]string{"adhar.io/organisation": "acme"}
	docs := gdRender(t, gdExample(t), w)
	if gdKinds(docs)["WorkflowTemplate"] != nil {
		t.Error("a plan in a namespace that is no project's home rendered a WorkflowTemplate")
	}
	// An environment namespace is not a home either.
	w = gdDefaultWorld(t)
	w.home = w.namespaces["shop-test"]
	if gdKinds(gdRender(t, gdExample(t), w))["WorkflowTemplate"] != nil {
		t.Error("a plan declared in an environment namespace rendered a WorkflowTemplate")
	}
	// The project has no test environment; another organisation's project `shop` does.
	w = gdDefaultWorld(t)
	delete(w.namespaces, "shop-test")
	docs = gdRender(t, gdExample(t), w)
	if gdKinds(docs)["WorkflowTemplate"] != nil {
		t.Errorf("rendered against %v", dig(gdKinds(docs)["GameDay"], "status", "namespace"))
	}
	if blocks, _ := gdValidation(docs); len(blocks) == 0 || !strings.Contains(strings.Join(blocks, ";"), "has no test environment") {
		t.Errorf("blocks = %v", blocks)
	}
	// Every rendered target sits in the resolved namespace, and the snapshot
	// names no other.
	docs = gdRender(t, gdExample(t), gdDefaultWorld(t))
	for _, raw := range dig(gdKinds(docs)["GameDay"], "status", "targets").([]any) {
		if ns := dig(raw.(map[string]any), "namespace"); ns != "shop-test" {
			t.Errorf("a target in %v", ns)
		}
	}
}

// Production (D-14): never rendered unless the platform allows production game
// days AND a platform approver signed off THIS generation of the plan, and only
// attended, with abort conditions and a checkpoint before every later stage.
func TestGameDayNeverRendersProductionWithoutApproval(t *testing.T) {
	prodPlan := func(approvedGen any) map[string]any {
		xr := gdClone(t, gdExample(t))
		gdParams(t, xr)["environment"] = "prod"
		if approvedGen != nil {
			xr["status"] = map[string]any{"productionApproved": map[string]any{"by": "carol", "at": "2026-12-10T10:00:00Z", "generation": approvedGen}}
		}
		return xr
	}
	allowed := gdDefaultWorld(t)
	allowed.settings["allowProductionGameDays"] = "true"
	cases := []struct {
		name   string
		xr     map[string]any
		w      gdWorld
		render bool
	}{
		{"production disabled, approved", prodPlan(3), gdDefaultWorld(t), false},
		{"production allowed, not approved", prodPlan(nil), allowed, false},
		{"production allowed, an older generation approved", prodPlan(2), allowed, false},
		{"production allowed, this generation approved", prodPlan(3), allowed, true},
	}
	for _, c := range cases {
		kinds := gdKinds(gdRender(t, c.xr, c.w))
		wt := kinds["WorkflowTemplate"]
		if (wt != nil) != c.render {
			t.Errorf("%s: rendered = %v, want %v", c.name, wt != nil, c.render)
		}
		// The approval is the console's/CLI's to write and to revoke; the
		// pipeline's status write must carry exactly what it observed.
		want := dig(c.xr, "status", "productionApproved")
		got := dig(kinds["GameDay"], "status", "productionApproved")
		if want != nil && fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: the composition's status dropped or changed productionApproved: %v, want %v", c.name, got, want)
		}
		if want == nil && got != nil {
			t.Errorf("%s: the composition invented a productionApproved: %v", c.name, got)
		}
	}
	// Approved and allowed, but unattended: still blocked.
	xr := prodPlan(3)
	gdParams(t, xr)["mode"] = "unattended"
	if gdKinds(gdRender(t, xr, allowed))["WorkflowTemplate"] != nil {
		t.Error("an unattended production plan rendered")
	}
	// Approved and allowed, but a later stage without a checkpoint: blocked.
	xr = prodPlan(3)
	stages := gdParams(t, xr)["stages"].([]any)
	delete(stages[1].(map[string]any), "checkpoint")
	if gdKinds(gdRender(t, xr, allowed))["WorkflowTemplate"] != nil {
		t.Error("a production plan with an unguarded stage rendered")
	}
}

// The other blocking rules of §8.4: unknown scenario, a node fault, a knob the
// fault does not have, a fault longer than 10 minutes, a plan longer than
// maxRunMinutes, cron on an attended plan, checkpoints nobody would answer.
func TestGameDayBlocksUnsafePlans(t *testing.T) {
	mutate := map[string]func(p map[string]any){
		"unknown scenario": func(p map[string]any) { gdFault(p, 0)["scenario"] = "rm-rf" },
		"node fault":       func(p map[string]any) { gdFault(p, 0)["scenario"] = "node-drain" },
		"undeclared knob":  func(p map[string]any) { gdFault(p, 0)["params"] = map[string]any{"LIB_IMAGE": "evil"} },
		"long fault":       func(p map[string]any) { gdFault(p, 0)["duration"] = "11m" },
		"cron, attended":   func(p map[string]any) { p["schedule"] = map[string]any{"cron": []any{"0 3 * * *"}} },
		"unattended checkpoint": func(p map[string]any) {
			p["mode"] = "unattended"
		},
		"database without a database": func(p map[string]any) { gdFault(p, 0)["scenario"] = "db-primary-failover" },
		"batch without a batch job":   func(p map[string]any) { gdFault(p, 0)["scenario"] = "batch-worker-kill" },
	}
	for name, m := range mutate {
		xr := gdClone(t, gdExample(t))
		m(gdParams(t, xr))
		docs := gdRender(t, xr, gdDefaultWorld(t))
		if gdKinds(docs)["WorkflowTemplate"] != nil {
			t.Errorf("%s: rendered a WorkflowTemplate", name)
		}
		if blocks, _ := gdValidation(docs); len(blocks) == 0 {
			t.Errorf("%s: no blocking validation", name)
		}
		cond := gdCondition(t, docs, "PlanValid")
		if cond["status"] != "False" {
			t.Errorf("%s: PlanValid = %v", name, cond["status"])
		}
	}
	w := gdDefaultWorld(t)
	w.settings["maxRunMinutes"] = "5"
	if gdKinds(gdRender(t, gdExample(t), w))["WorkflowTemplate"] != nil {
		t.Error("a plan longer than maxRunMinutes rendered")
	}
	w = gdDefaultWorld(t)
	w.catalogue = false
	if gdKinds(gdRender(t, gdExample(t), w))["WorkflowTemplate"] != nil {
		t.Error("a plan rendered with no catalogue to check it against")
	}
}

func gdFault(p map[string]any, stage int) map[string]any {
	return p["stages"].([]any)[stage].(map[string]any)["faults"].([]any)[0].(map[string]any)
}

func gdCondition(t *testing.T, docs []map[string]any, typ string) map[string]any {
	t.Helper()
	for _, raw := range dig(docOfKind(docs, "ClaimConditions"), "conditions").([]any) {
		if c := raw.(map[string]any); c["type"] == typ {
			return c
		}
	}
	t.Fatalf("no %s condition", typ)
	return nil
}

// An unattended, scheduled, non-production plan becomes a CronWorkflow that
// stops itself after three failures; its checkpoints-free stages turn "ask"
// into "stop".
func TestGameDayUnattendedProgramsBecomeCronWorkflows(t *testing.T) {
	xr := gdClone(t, gdExample(t))
	p := gdParams(t, xr)
	p["mode"], p["program"] = "unattended", "monthly-resilience"
	p["schedule"] = map[string]any{"cron": []any{"0 10 1-7 * 1"}, "timezone": "UTC"}
	stages := p["stages"].([]any)
	delete(stages[1].(map[string]any), "checkpoint")
	stages[0].(map[string]any)["onHypothesisFailure"] = "ask"
	docs := gdRender(t, xr, gdDefaultWorld(t))
	if blocks, _ := gdValidation(docs); len(blocks) > 0 {
		t.Fatalf("blocked: %v", blocks)
	}
	k := gdKinds(docs)
	cw := k["CronWorkflow"]
	if cw == nil {
		t.Fatal("no CronWorkflow")
	}
	spec := cw["spec"].(map[string]any)
	if spec["concurrencyPolicy"] != "Forbid" || spec["startingDeadlineSeconds"] != float64(600) ||
		dig(spec, "stopStrategy", "expression") != "cronworkflow.failed >= 3" ||
		dig(spec, "workflowSpec", "workflowTemplateRef", "name") != "gameday-checkout-dependency-failures" {
		t.Errorf("CronWorkflow spec = %v", spec)
	}
	for _, task := range gdTasks(t, k["WorkflowTemplate"]) {
		if strings.HasPrefix(argoStr(task["name"]), "cp") {
			t.Errorf("an unattended plan has checkpoint task %v", task["name"])
		}
		if task["name"] == "s2-f0" && argoStr(task["when"]) != "'{{tasks.s1-recover.outputs.parameters.verdict}}' == 'Pass'" {
			t.Errorf("unattended `ask` must read as stop; s2-f0 when = %q", task["when"])
		}
	}
	if dig(k["WorkflowTemplate"], "spec", "workflowMetadata", "labels", "adhar.io/gameday-program") != "monthly-resilience" {
		t.Error("runs of a program do not carry adhar.io/gameday-program")
	}
}

// gdLibrary renders the step library and returns its templates by name.
func gdLibrary(t *testing.T) map[string]map[string]any {
	t.Helper()
	data := argoStageData()
	data.platformImage = batchStepsImage
	out, err := files.ApplyTemplate([]byte(readStackFile(t, argoPkg+"/"+gdStepsFile)), data)
	if err != nil {
		t.Fatalf("rendering %s: %v", gdStepsFile, err)
	}
	docs := parseDocs(t, gdStepsFile, string(out))
	cwt := argoFind(docs, "ClusterWorkflowTemplate", "adhar-gameday-steps")
	if cwt == nil || len(docs) != 1 {
		t.Fatalf("%s must be the one ClusterWorkflowTemplate adhar-gameday-steps", gdStepsFile)
	}
	lib := map[string]map[string]any{}
	for _, raw := range dig(cwt, "spec", "templates").([]any) {
		m := raw.(map[string]any)
		lib[argoStr(m["name"])] = m
	}
	return lib
}

// INV: a rendered plan calls ONLY the vetted step library — no inline
// container, script or resource template a plan author could shape — and every
// argument it passes is one the step declares.
func TestGameDayTemplatesUseOnlyTheStepLibrary(t *testing.T) {
	lib := gdLibrary(t)
	plans := []map[string]any{gdExample(t)}
	for _, tpl := range gdPlanTemplates(t) {
		plans = append(plans, gdPlanFromTemplate(t, tpl))
	}
	for _, xr := range plans {
		wt := gdKinds(gdRender(t, xr, gdDefaultWorld(t)))["WorkflowTemplate"]
		if wt == nil {
			t.Errorf("%v did not render", dig(xr, "metadata", "name"))
			continue
		}
		for _, raw := range dig(wt, "spec", "templates").([]any) {
			tpl := raw.(map[string]any)
			for key := range tpl {
				switch key {
				case "name", "dag", "steps":
				default:
					t.Errorf("%v: template %v has %q; a plan's own templates may only sequence library steps", dig(xr, "metadata", "name"), tpl["name"], key)
				}
			}
		}
		var refs []map[string]any
		for _, task := range gdTasks(t, wt) {
			refs = append(refs, task)
		}
		for _, raw := range dig(wt, "spec", "templates").([]any) {
			if steps, ok := raw.(map[string]any)["steps"].([]any); ok {
				for _, group := range steps {
					for _, s := range group.([]any) {
						refs = append(refs, s.(map[string]any))
					}
				}
			}
		}
		for _, task := range refs {
			ref, _ := task["templateRef"].(map[string]any)
			if ref == nil || ref["name"] != "adhar-gameday-steps" || ref["clusterScope"] != true {
				t.Errorf("task %v calls %v; only adhar-gameday-steps (cluster-scoped) is allowed", task["name"], task["templateRef"])
				continue
			}
			step := lib[argoStr(ref["template"])]
			if step == nil {
				t.Errorf("task %v calls adhar-gameday-steps/%v, which the library does not define", task["name"], ref["template"])
				continue
			}
			declared := map[string]bool{}
			for _, p := range asList(dig(step, "inputs", "parameters")) {
				declared[argoStr(p.(map[string]any)["name"])] = true
			}
			for _, p := range asList(dig(task, "arguments", "parameters")) {
				if n := argoStr(p.(map[string]any)["name"]); !declared[n] {
					t.Errorf("task %v passes %q, which %v does not declare", task["name"], n, ref["template"])
				}
			}
		}
	}
	// The library's own steps run the platform image, non-root, read-only, and
	// fault/recover/checkpoint publish the verdict and decision the DAG routes on.
	for name, step := range lib {
		if c, ok := step["container"].(map[string]any); ok {
			if c["image"] != batchStepsImage {
				t.Errorf("adhar-gameday-steps/%s runs %v, not the platform image", name, c["image"])
			}
			if dig(c, "securityContext", "runAsNonRoot") != true || dig(c, "securityContext", "readOnlyRootFilesystem") != true {
				t.Errorf("adhar-gameday-steps/%s is not non-root and read-only", name)
			}
		}
	}
	outputs := func(step string) map[string]any {
		out := map[string]any{}
		for _, p := range asList(dig(lib[step], "outputs", "parameters")) {
			m := p.(map[string]any)
			out[argoStr(m["name"])] = m
		}
		return out
	}
	for step, want := range map[string]string{"fault": "verdict", "recover": "verdict", "checkpoint": "decision"} {
		if outputs(step)[want] == nil {
			t.Errorf("adhar-gameday-steps/%s publishes no %s", step, want)
		}
	}
	if d := dig(outputs("checkpoint")["decision"].(map[string]any), "valueFrom", "default"); d != "abort" {
		t.Errorf("an unanswered checkpoint decides %v; it must abort", d)
	}
	if lib["guard"]["daemon"] != true || dig(lib["guard"], "container", "readinessProbe") == nil {
		t.Error("guard must be a daemon with a readiness probe (preflight waits for guard.Daemoned)")
	}
}

func gdPlanTemplates(t *testing.T) []map[string]any {
	t.Helper()
	var doc struct {
		Templates []map[string]any `json:"templates"`
	}
	if err := json.Unmarshal([]byte(argoStr(dig(gdCatalogueConfigMap(t), "data", "planTemplates.json"))), &doc); err != nil {
		t.Fatalf("planTemplates.json: %v", err)
	}
	if len(doc.Templates) == 0 {
		t.Fatal("no plan templates")
	}
	return doc.Templates
}

func gdPlanFromTemplate(t *testing.T, tpl map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(tpl["parameters"])
	s := strings.NewReplacer("$APP", "checkout", "$DATABASE", "orders-db", "$BATCHJOB", "importer").Replace(string(b))
	var p map[string]any
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	p["environment"] = "test"
	p["participants"] = []any{map[string]any{"role": "owner", "user": "alice"}}
	return map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1", "kind": "GameDay",
		"metadata": map[string]any{"name": argoStr(tpl["id"]), "namespace": "shop", "uid": "u", "generation": 1},
		"spec":     map[string]any{"parameters": p},
	}
}

// G3: every plan template in the catalogue, filled in, is a plan the
// composition renders — a template that blocks is a template nobody can use —
// and every field it sets is one the XRD declares.
func TestGameDayPlanTemplatesRenderValidPlans(t *testing.T) {
	schema := schemaForKind(t)["GameDay"]
	for _, tpl := range gdPlanTemplates(t) {
		xr := gdPlanFromTemplate(t, tpl)
		for _, problem := range checkAgainstSchema(xr["spec"].(map[string]interface{}), schema, "spec") {
			t.Errorf("template %v: %s", tpl["id"], problem)
		}
		docs := gdRender(t, xr, gdDefaultWorld(t))
		if blocks, _ := gdValidation(docs); len(blocks) > 0 {
			t.Errorf("template %v is blocked: %v", tpl["id"], blocks)
		}
	}
}

// The catalogue names only faults the platform installs AND the admission
// policy admits; a scenario on a fault outside either would render a plan whose
// first engine is refused or never runs.
func TestGameDayCatalogueNamesOnlyInstalledFaults(t *testing.T) {
	installed := map[string]bool{}
	for _, f := range installedChaosExperiments(t) {
		installed[f] = true
	}
	policy := stackObject(t, litmusDir+"policies.yaml", "ValidatingPolicy", "adhar-chaosengine-guardrails")
	admitted := map[string]bool{}
	for _, f := range celStrings(celVariable(policy, "installed")) {
		admitted[f] = true
	}
	var cat struct {
		Scenarios []struct {
			ID, Fault, Target, Blast string
			NodeLevel                bool `json:"nodeLevel"`
		} `json:"scenarios"`
		Faults []struct {
			ID   string
			Node bool
		} `json:"faults"`
	}
	if err := json.Unmarshal([]byte(argoStr(dig(gdCatalogueConfigMap(t), "data", "catalogue.json"))), &cat); err != nil {
		t.Fatalf("catalogue.json: %v", err)
	}
	nodeFault := map[string]bool{}
	for _, f := range cat.Faults {
		if !installed[f.ID] || !admitted[f.ID] {
			t.Errorf("catalogue fault %s: installed %v, admitted %v", f.ID, installed[f.ID], admitted[f.ID])
		}
		nodeFault[f.ID] = f.Node
	}
	seen := map[string]bool{}
	for _, s := range cat.Scenarios {
		if seen[s.ID] {
			t.Errorf("scenario %s appears twice", s.ID)
		}
		seen[s.ID] = true
		if !installed[s.Fault] || !admitted[s.Fault] {
			t.Errorf("scenario %s runs %s: installed %v, admitted %v", s.ID, s.Fault, installed[s.Fault], admitted[s.Fault])
		}
		if s.NodeLevel != nodeFault[s.Fault] {
			t.Errorf("scenario %s: nodeLevel %v but fault %s node %v", s.ID, s.NodeLevel, s.Fault, nodeFault[s.Fault])
		}
		switch s.Target {
		case "app", "database", "batchjob":
		default:
			t.Errorf("scenario %s: target %q", s.ID, s.Target)
		}
		switch s.Blast {
		case "low", "medium", "high":
		default:
			t.Errorf("scenario %s: blast %q", s.ID, s.Blast)
		}
	}
	for _, g3 := range []string{"db-primary-failover", "batch-worker-kill"} {
		if !seen[g3] {
			t.Errorf("the G3 scenario %s is missing", g3)
		}
	}
}

// The catalog kustomization must list the rendered library, or Argo CD never
// applies it and every rendered plan calls a template that does not exist.
func TestGameDayStepLibraryIsDeployed(t *testing.T) {
	kust := withoutComments(readStackFile(t, argoPkg+"/manifests/catalog/kustomization.yaml"))
	if !regexp.MustCompile(`(?m)^\s*-\s*adhar-gameday-steps\.yaml\s*$`).MatchString(kust) {
		t.Error("manifests/catalog/kustomization.yaml does not list adhar-gameday-steps.yaml (FOR LEAD: p1 owns the file)")
	}
}

// The real function containers (Docker), over the same inputs as the
// in-process render of the example.
func TestGameDayRendersWithCrossplane(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping `crossplane render`, which starts the function containers")
	}
	bin, err := exec.LookPath("crossplane")
	if err != nil {
		t.Skip("the crossplane CLI is not installed; the in-process renders still ran")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("Docker is not available; `crossplane render` runs each function in a container")
	}
	dir := t.TempDir()
	write := func(name string, docs ...map[string]any) string {
		var b bytes.Buffer
		for _, d := range docs {
			y, err := yaml.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			b.WriteString("---\n")
			b.Write(y)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	xr := gdExample(t)
	w := gdDefaultWorld(t)
	var required []map[string]any
	for _, group := range gdRequiredResources(t, w, "shop") {
		for _, it := range group.(map[string]any)["items"].([]any) {
			required = append(required, it.(map[string]any)["resource"].(map[string]any))
		}
	}
	// Namespaces of other projects too: matchLabels must leave them out.
	required = append(required, map[string]any{"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "cart-test", "labels": map[string]any{"adhar.io/project": "cart", "adhar.io/environment": "test"}}})
	args := []string{"render", write("xr.yaml", xr), filepath.Join(controlPlaneDir(t), gdComposition),
		filepath.Join(bjFixtureDir, "functions.yaml"), "--required-resources=" + write("required.yaml", required...)}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := runRender(cmd); err != nil {
		t.Fatalf("crossplane render: %v\n%s", err, stderr.String())
	}
	var docs []map[string]any
	for _, d := range strings.Split(stdout.String(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err == nil && len(m) > 0 {
			docs = append(docs, m)
		}
	}
	got := gdKinds(docs)
	if got["WorkflowTemplate"] == nil {
		t.Fatalf("crossplane render composed no WorkflowTemplate:\n%s", stdout.String())
	}
	if dig(got["GameDay"], "status", "namespace") != "shop-test" {
		t.Errorf("status.namespace = %v", dig(got["GameDay"], "status", "namespace"))
	}
	inProcess := gdKinds(gdRender(t, gdExample(t), gdDefaultWorld(t)))["WorkflowTemplate"]
	a, _ := json.Marshal(dig(inProcess, "spec"))
	b, _ := json.Marshal(dig(got["WorkflowTemplate"], "spec"))
	if !bytes.Equal(a, b) {
		t.Errorf("the function and the in-process render disagree on the WorkflowTemplate spec:\nin-process %s\nfunction   %s", a, b)
	}
}

// The snapshot the composition embeds is exactly what the step code decodes:
// every field known (a field the composition adds and Snapshot lacks would be
// silently ignored by every step), and identical to the shared fixture the CLI
// and the console's parity tests read (platform/gameday/testdata).
func TestGameDaySnapshotMatchesTheStepCode(t *testing.T) {
	wt := gdKinds(gdRender(t, gdExample(t), gdDefaultWorld(t)))["WorkflowTemplate"]
	var raw string
	for _, p := range dig(wt, "spec", "arguments", "parameters").([]any) {
		if m := p.(map[string]any); m["name"] == "plan" {
			raw = argoStr(m["value"])
		}
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var snap gameday.Snapshot
	if err := dec.Decode(&snap); err != nil {
		t.Fatalf("the step code cannot decode the composition's snapshot strictly: %v", err)
	}
	if _, err := gameday.ParseSnapshot(raw); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(stackRoot(t), "..", "gameday", "testdata", "snapshot-example.json")
	var pretty bytes.Buffer
	_ = json.Indent(&pretty, []byte(raw), "", "  ")
	pretty.WriteString("\n")
	if os.Getenv("ADHAR_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(fixture, pretty.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("%v (regenerate with ADHAR_UPDATE_GOLDEN=1)", err)
	}
	if !bytes.Equal(want, pretty.Bytes()) {
		t.Errorf("platform/gameday/testdata/snapshot-example.json is stale; regenerate with ADHAR_UPDATE_GOLDEN=1 go test -run TestGameDaySnapshotMatchesTheStepCode")
	}
}
