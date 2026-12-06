package adharplatform

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// "AI provider error 400: default is not a valid model ID" (GCP, 2026-12-06):
// the console and the AI runtime read Secret adhar-ai-llm through optional env
// refs, started two minutes before ESO wrote it, and ran with no model for as
// long as nobody restarted them. The runtime had three more of the same: its
// Gitea bot token (rotated by bot-provision every ~30 min), its Qdrant key
// (read from a Secret nothing creates) and every other optional ref. These
// guards pin the reloader that closes the class, its blast radius, and the two
// wiring defects it exposed.

const (
	secretReloadManifest = "ai/adhar-ai/manifests/secret-reload.yaml"
	aiRuntimeManifest    = "ai/adhar-ai/manifests/agent-runtime.yaml"
	botProvisionManifest = "ai/adhar-ai/manifests/bot-provision.yaml"
	aiStoresManifest     = "ai/adhar-ai/manifests/stores.yaml"
	aiReindexManifest    = "ai/adhar-ai/manifests/knowledge-reindex.yaml"
	aiLLMSecret          = "adhar-ai-llm"
)

// Secrets a watched Deployment reads at start that ANOTHER mechanism keeps
// fresh, with the file that does it. Anything else optional must be watched.
var startSecretsCoveredElsewhere = map[string]map[string]string{
	"adhar-ai-runtime": {"keycloak-clients": "ai/adhar-ai/manifests/oidc-reload.yaml"},
}

type secretRef struct {
	optional bool
	keys     []string // "*" = envFrom (every key)
}

// workloadPodSpec returns the pod spec of a Deployment, StatefulSet, Job or CronJob.
func workloadPodSpec(obj map[string]any) map[string]any {
	if obj["kind"] == "CronJob" {
		return nestedMap(obj, "spec", "jobTemplate", "spec", "template", "spec")
	}
	return nestedMap(obj, "spec", "template", "spec")
}

func podContainers(spec map[string]any) []map[string]any {
	var out []map[string]any
	for _, field := range []string{"initContainers", "containers"} {
		list, _ := spec[field].([]any)
		for _, c := range list {
			if m, ok := c.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// podSecretRefs: every Secret the pod reads into its ENVIRONMENT (resolved once,
// at container start), by name.
func podSecretRefs(spec map[string]any) map[string]*secretRef {
	refs := map[string]*secretRef{}
	add := func(name string, optional bool, key string) {
		if name == "" {
			return
		}
		r := refs[name]
		if r == nil {
			r = &secretRef{optional: optional}
			refs[name] = r
		}
		r.optional = r.optional || optional
		r.keys = append(r.keys, key)
	}
	for _, c := range podContainers(spec) {
		env, _ := c["env"].([]any)
		for _, e := range env {
			em, _ := e.(map[string]any)
			ref := nestedMap(em, "valueFrom", "secretKeyRef")
			if ref == nil {
				continue
			}
			name, _ := ref["name"].(string)
			key, _ := ref["key"].(string)
			opt, _ := ref["optional"].(bool)
			add(name, opt, key)
		}
		envFrom, _ := c["envFrom"].([]any)
		for _, e := range envFrom {
			em, _ := e.(map[string]any)
			ref := nestedMap(em, "secretRef")
			if ref == nil {
				continue
			}
			name, _ := ref["name"].(string)
			opt, _ := ref["optional"].(bool)
			add(name, opt, "*")
		}
	}
	return refs
}

func secretReloadCronJob(t *testing.T) map[string]any {
	t.Helper()
	return stackObject(t, secretReloadManifest, "CronJob", "adhar-ai-secret-reload")
}

func secretReloadContainer(t *testing.T) map[string]any {
	t.Helper()
	cs := podContainers(workloadPodSpec(secretReloadCronJob(t)))
	if len(cs) != 1 {
		t.Fatalf("%s: want one container, got %d", secretReloadManifest, len(cs))
	}
	return cs[0]
}

// secretReloadWatch parses WATCH: "<deployment>=<secret>,<secret> …".
func secretReloadWatch(t *testing.T) map[string][]string {
	t.Helper()
	env, _ := secretReloadContainer(t)["env"].([]any)
	for _, e := range env {
		em, _ := e.(map[string]any)
		if em["name"] != "WATCH" {
			continue
		}
		v, _ := em["value"].(string)
		return parseSecretReloadWatch(v)
	}
	t.Fatalf("%s: the reloader has no WATCH env", secretReloadManifest)
	return nil
}

func parseSecretReloadWatch(v string) map[string][]string {
	out := map[string][]string{}
	for _, entry := range strings.Fields(v) {
		dep, secrets, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		for _, s := range strings.Split(secrets, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out[dep] = append(out[dep], s)
			}
		}
	}
	return out
}

func secretReloadScript(t *testing.T) string {
	t.Helper()
	args, _ := secretReloadContainer(t)["args"].([]any)
	if len(args) != 1 {
		t.Fatalf("%s: want the script as the one arg", secretReloadManifest)
	}
	s, _ := args[0].(string)
	return s
}

// stackDeployments: every Deployment the stack ships, by name. Two packages may
// ship a Deployment of the same name (a disabled alternative), so each name maps
// to every one of them. Templated files that do not parse as YAML are skipped.
func stackDeployments(t *testing.T) map[string][]map[string]any {
	t.Helper()
	root := filepath.Join(stackRoot(t), "packages")
	out := map[string][]map[string]any{}
	walkStackFiles(t, root, func(path, body string) {
		for _, doc := range strings.Split(body, "\n---") {
			var m map[string]any
			if yaml.Unmarshal([]byte(doc), &m) != nil || m == nil || m["kind"] != "Deployment" {
				continue
			}
			md, _ := m["metadata"].(map[string]any)
			name, _ := md["name"].(string)
			if name != "" {
				out[name] = append(out[name], m)
			}
		}
	})
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TestEveryStartTimeSecretOfAnAIConsumerIsWatched: every Deployment that reads
// adhar-ai-llm into its environment is restarted by the reloader when it
// changes; the AI runtime's OTHER optional Secrets are too, unless a named hook
// already keeps them fresh; and WATCH names nothing a Deployment does not read.
func TestEveryStartTimeSecretOfAnAIConsumerIsWatched(t *testing.T) {
	watch := secretReloadWatch(t)
	deps := stackDeployments(t)

	consumers := 0
	for name, all := range deps {
		reads := false
		for _, dep := range all {
			_, r := podSecretRefs(workloadPodSpec(dep))[aiLLMSecret]
			reads = reads || r
		}
		if !reads {
			continue
		}
		consumers++
		if !contains(watch[name], aiLLMSecret) {
			t.Errorf("Deployment/%s reads %s into its env at start but the reloader (%s WATCH) does not watch it for that Deployment: it keeps the values it started with — the console's bare `default` model of 2026-12-06", name, aiLLMSecret, secretReloadManifest)
		}
	}
	if consumers < 2 {
		t.Fatalf("found %d Deployments reading %s (want the runtime and the console at least): the stack walk no longer sees them, so this guard covers nothing", consumers, aiLLMSecret)
	}

	runtime := stackObject(t, aiRuntimeManifest, "Deployment", "adhar-ai-runtime")
	for secret, ref := range podSecretRefs(workloadPodSpec(runtime)) {
		if !ref.optional || contains(watch["adhar-ai-runtime"], secret) {
			continue
		}
		if file, ok := startSecretsCoveredElsewhere["adhar-ai-runtime"][secret]; ok {
			if !strings.Contains(readStackFile(t, file), secret) {
				t.Errorf("%s is said to keep %s fresh for the runtime, but no longer mentions it", file, secret)
			}
			continue
		}
		t.Errorf("Deployment/adhar-ai-runtime reads Secret %s (optional, so the pod starts without it) into its env, and nothing restarts it when that Secret appears or changes — add it to WATCH in %s", secret, secretReloadManifest)
	}

	for dep, secrets := range watch {
		if len(deps[dep]) == 0 {
			t.Errorf("WATCH names Deployment/%s, which the stack does not ship", dep)
			continue
		}
		refs := map[string]*secretRef{}
		for _, d := range deps[dep] {
			for k, v := range podSecretRefs(workloadPodSpec(d)) {
				refs[k] = v
			}
		}
		for _, s := range secrets {
			if refs[s] == nil {
				t.Errorf("WATCH has %s=%s, but Deployment/%s does not read that Secret into its env: a stale entry is a Secret the reloader may read for no reason", dep, s, dep)
			}
		}
	}
}

// TestTheSecretReloaderMayTouchOnlyWhatItWatches: the Role is exactly WATCH —
// get on the watched Secrets, get+patch on the watched Deployments, list pods.
func TestTheSecretReloaderMayTouchOnlyWhatItWatches(t *testing.T) {
	watch := secretReloadWatch(t)
	var wantDeps, wantSecrets []string
	seen := map[string]bool{}
	for dep, secrets := range watch {
		wantDeps = append(wantDeps, dep)
		for _, s := range secrets {
			if !seen[s] {
				seen[s] = true
				wantSecrets = append(wantSecrets, s)
			}
		}
	}
	sort.Strings(wantDeps)
	sort.Strings(wantSecrets)

	role := stackObject(t, secretReloadManifest, "Role", "adhar-ai-secret-reload")
	rules, _ := role["rules"].([]any)
	got := map[string]bool{}
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		resources := strings.Join(anyStrings(rm["resources"]), ",")
		verbs := anyStrings(rm["verbs"])
		names := anyStrings(rm["resourceNames"])
		sort.Strings(verbs)
		sort.Strings(names)
		got[resources] = true
		switch resources {
		case "secrets":
			if strings.Join(verbs, ",") != "get" || strings.Join(names, ",") != strings.Join(wantSecrets, ",") {
				t.Errorf("secrets rule: verbs %v on %v; want get on exactly the watched Secrets %v", verbs, names, wantSecrets)
			}
		case "deployments":
			if strings.Join(verbs, ",") != "get,patch" || strings.Join(names, ",") != strings.Join(wantDeps, ",") {
				t.Errorf("deployments rule: verbs %v on %v; want get,patch on exactly the watched Deployments %v", verbs, names, wantDeps)
			}
		case "pods":
			if strings.Join(verbs, ",") != "list" || len(names) != 0 {
				t.Errorf("pods rule: verbs %v on %v; want list only", verbs, names)
			}
		default:
			t.Errorf("unexpected rule on %q: the reloader reads Secrets and Deployments, lists pods and patches Deployments, nothing else", resources)
		}
	}
	for _, want := range []string{"secrets", "deployments", "pods"} {
		if !got[want] {
			t.Errorf("the Role has no %s rule", want)
		}
	}

	cj := secretReloadCronJob(t)
	if p, _ := nestedMap(cj, "spec")["concurrencyPolicy"].(string); p != "Forbid" {
		t.Errorf("concurrencyPolicy %q: two runs racing would each see the old hash and restart twice — want Forbid", p)
	}
	if sa, _ := workloadPodSpec(cj)["serviceAccountName"].(string); sa != "adhar-ai-secret-reload" {
		t.Errorf("the CronJob runs as %q, not the reloader's own ServiceAccount", sa)
	}
}

func anyStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

var (
	guardedRead      = regexp.MustCompile(`if ! (\w+)=\$\(kubectl [^)]*?\bget (deployment|secret|pods)\b`)
	reloadPatchLine  = regexp.MustCompile(`kubectl -n "\$NS" patch deployment[^\n]*`)
	recordAnnotation = regexp.MustCompile(`\\"\$ANN\\":\\"\$HASH\\"`)
)

// secretReloadScriptProblems lists the ways the reloader's script could restart
// on something other than a change it actually observed.
func secretReloadScriptProblems(script string) []string {
	var out []string
	code := withoutComments(strings.ReplaceAll(script, "\\\n", " "))
	reads := map[string]bool{}
	for _, m := range guardedRead.FindAllStringSubmatch(code, -1) {
		reads[m[2]] = true
	}
	for _, what := range []string{"deployment", "secret", "pods"} {
		if !reads[what] {
			out = append(out, "does not read the "+what+" as `if ! X=$(kubectl … get "+what+" …); then <skip>`: a failed read would be taken for an answer")
		}
	}
	if regexp.MustCompile(`\brollout\s+restart\b`).MatchString(code) {
		out = append(out, "restarts with `rollout restart`: restart and record must be ONE patch, or a run that dies between them restarts again next time")
	}
	patches := reloadPatchLine.FindAllString(code, -1)
	restarts := 0
	for _, p := range patches {
		if !recordAnnotation.MatchString(p) {
			out = append(out, "a Deployment patch does not record the hash it acted on: `"+strings.TrimSpace(p)+"`")
		}
		if strings.Contains(p, "restartedAt") {
			restarts++
		}
	}
	if restarts != 1 {
		out = append(out, "want exactly one restart patch (restartedAt + the recorded hash together)")
	}
	if !strings.Contains(code, "managedFields") {
		out = append(out, "does not compare the pods' start with the Secrets' newest WRITE (managedFields): a change another hook already rolled out would restart again")
	}
	if !strings.Contains(code, "--ignore-not-found") {
		out = append(out, "does not tell an absent Secret from a failed read (`--ignore-not-found`): a Secret that has not arrived yet would skip the Deployment forever or read as a failure")
	}
	return out
}

// TestTheSecretReloaderNeverActsOnAFailedRead: every read the decision rests on
// is checked, restart and record are one write, and the start/write comparison
// is there.
func TestTheSecretReloaderNeverActsOnAFailedRead(t *testing.T) {
	script := secretReloadScript(t)
	for _, p := range secretReloadScriptProblems(script) {
		t.Errorf("%s: %s", secretReloadManifest, p)
	}
	for _, p := range podListProblems(script) {
		t.Errorf("%s: %s", secretReloadManifest, p)
	}
	for _, p := range timestampComparisonProblems(script) {
		t.Errorf("%s: %s", secretReloadManifest, p)
	}
}

// TestTheSecretReloaderGuardsCatchWhatTheyClaim feeds the script guard the
// shapes it exists to refuse.
func TestTheSecretReloaderGuardsCatchWhatTheyClaim(t *testing.T) {
	good := secretReloadScript(t)
	if len(secretReloadScriptProblems(good)) != 0 {
		t.Fatalf("the shipped script fails its own guard")
	}
	for name, bad := range map[string]string{
		"unchecked Deployment read": strings.Replace(good, `if ! DJ=$(kubectl -n "$NS" get deployment "$DEPLOY" -o json); then`, `DJ=$(kubectl -n "$NS" get deployment "$DEPLOY" -o json); if false; then`, 1),
		"rollout restart":           good + "\nkubectl -n \"$NS\" rollout restart deployment \"$DEPLOY\"\n",
		"no start/write comparison": strings.ReplaceAll(good, "managedFields", "fields"),
	} {
		if bad == good {
			t.Fatalf("%s: the mutation did not apply; update this test to the script's current text", name)
		}
		if len(secretReloadScriptProblems(bad)) == 0 {
			t.Errorf("%s: the guard accepted it", name)
		}
	}
}

// TestTheRuntimeReadsTheVectorKeyTheCompositionWrites: the Vector composition
// publishes `<vector>-api-key`. The runtime named `adhar-ai-knowledge-credentials`,
// which nothing creates, so its Qdrant key was always empty and retrieval was
// lexical-only on every cluster (401 on every Qdrant call).
func TestTheRuntimeReadsTheVectorKeyTheCompositionWrites(t *testing.T) {
	var vector string
	for _, d := range stackDocs(t, aiStoresManifest) {
		if d["kind"] == "Vector" {
			md, _ := d["metadata"].(map[string]any)
			vector, _ = md["name"].(string)
		}
	}
	if vector == "" {
		t.Fatalf("%s declares no Vector", aiStoresManifest)
	}
	want := vector + "-api-key"
	for _, obj := range []map[string]any{
		stackObject(t, aiRuntimeManifest, "Deployment", "adhar-ai-runtime"),
		stackObject(t, aiReindexManifest, "CronJob", "adhar-ai-knowledge-reindex"),
	} {
		md, _ := obj["metadata"].(map[string]any)
		found := false
		for _, c := range podContainers(workloadPodSpec(obj)) {
			env, _ := c["env"].([]any)
			for _, e := range env {
				em, _ := e.(map[string]any)
				if em["name"] != "ADHAR_AI_VECTOR_API_KEY" {
					continue
				}
				found = true
				ref := nestedMap(em, "valueFrom", "secretKeyRef")
				if ref["name"] != want || ref["key"] != "api-key" {
					t.Errorf("%s/%s reads the Qdrant key from %v/%v; the Vector %q publishes it as %s/api-key", obj["kind"], md["name"], ref["name"], ref["key"], vector, want)
				}
			}
		}
		if !found {
			t.Errorf("%s/%s no longer sets ADHAR_AI_VECTOR_API_KEY", obj["kind"], md["name"])
		}
	}
}

// TestTheBotTokenIsNotRotatedWhileItWorks: bot-provision is re-created by
// selfHeal every ~30 minutes (ttlSecondsAfterFinished), and rotating on each
// run left the runtime holding a deleted Gitea token. It keeps the projected
// token while Gitea still signs it in as the bot, and may read only that.
func TestTheBotTokenIsNotRotatedWhileItWorks(t *testing.T) {
	job := stackObject(t, botProvisionManifest, "Job", "adhar-ai-bot-provision")
	cs := podContainers(workloadPodSpec(job))
	if len(cs) != 1 {
		t.Fatalf("want one container")
	}
	args, _ := cs[0]["args"].([]any)
	script, _ := args[0].(string)
	code := withoutComments(script)
	keep := strings.Index(code, "/api/v1/user\"")
	rotate := strings.Index(code, "-X DELETE")
	if keep < 0 || rotate < 0 || keep > rotate {
		t.Fatalf("the script must ask Gitea whether the projected token still works (GET /api/v1/user) BEFORE it deletes the token (keep=%d delete=%d)", keep, rotate)
	}
	between := code[keep:rotate]
	if !strings.Contains(between, `"${WHO}" = "${BOT_USER}"`) || !strings.Contains(between, "exit 0") {
		t.Error("a token that still signs in as the bot must end the run before rotation (compare the login with BOT_USER, then exit 0)")
	}
	if !strings.Contains(code[:keep], "get secret adhar-ai-bot") {
		t.Error("the token checked must be the one the runtime reads: Secret adhar-ai-bot")
	}

	role := stackObject(t, botProvisionManifest, "Role", "adhar-ai-bot-provision")
	rules, _ := role["rules"].([]any)
	granted := false
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		if contains(anyStrings(rm["resources"]), "secrets") && contains(anyStrings(rm["resourceNames"]), "adhar-ai-bot") && contains(anyStrings(rm["verbs"]), "get") {
			granted = true
		}
	}
	if !granted {
		t.Error("the Role cannot get Secret adhar-ai-bot: the check reads empty and every run rotates again")
	}
}

// TestTheSecretReloaderSelectsOnlyEachDeploymentsOwnPods: the reloader decides
// on the pods each watched Deployment's own .spec.selector returns (read live),
// so that selector must select that Deployment's pods and no other workload's —
// otherwise a newer pod of another workload could hide a stale one.
func TestTheSecretReloaderSelectsOnlyEachDeploymentsOwnPods(t *testing.T) {
	script := secretReloadScript(t)
	if !strings.Contains(script, ".spec.selector.matchLabels") || !strings.Contains(script, `-l "$SELECTOR"`) {
		t.Fatalf("%s no longer lists pods by the Deployment's own selector; point this guard at how it chooses pods now", secretReloadManifest)
	}
	templates := stackPodTemplates(t)
	for dep := range secretReloadWatch(t) {
		var obj map[string]any
		switch dep {
		case "adhar-ai-runtime":
			obj = stackObject(t, aiRuntimeManifest, "Deployment", dep)
		case "adhar-console":
			obj = stackObject(t, consoleManifest, "Deployment", dep)
		default:
			t.Errorf("WATCH has Deployment/%s: add where it is declared to this guard", dep)
			continue
		}
		sel := map[string]string{}
		for k, v := range nestedMap(obj, "spec", "selector", "matchLabels") {
			sel[k], _ = v.(string)
		}
		if len(sel) == 0 {
			t.Errorf("Deployment/%s has no matchLabels selector", dep)
			continue
		}
		var matched []string
		for _, tpl := range templates {
			if selects(sel, tpl.labels) && tpl.id != "Deployment/"+dep {
				matched = append(matched, tpl.id+" ("+tpl.file+")")
			}
		}
		if len(matched) > 0 {
			t.Errorf("Deployment/%s's selector %v also selects %v: the reloader would decide on another workload's pods", dep, sel, matched)
		}
	}
}
