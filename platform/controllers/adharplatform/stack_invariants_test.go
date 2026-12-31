package adharplatform

// Regression guards for platform-wide invariants that a single package can
// silently break and that only show up on a live cluster. Each one is a bug
// found on the 2026-09-15 DigitalOcean bring-up; the checks read the stack
// tree exactly as it is seeded into Gitea, so they run in `make test` without
// a cluster.

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func stackPackageManifests(t *testing.T) []string {
	t.Helper()
	root := filepath.Join(stackRoot(t), "packages")
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yaml.tmpl") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	if len(files) < 100 {
		t.Fatalf("expected the whole package tree, found %d manifests under %s", len(files), root)
	}
	return files
}

func stackRoot(t *testing.T) string {
	t.Helper()
	// platform/controllers/adharplatform → platform/stack
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", "..", "stack"))
}

// yamlDocs splits a manifest into documents, tolerating template files: a
// document that does not parse (Go template syntax) is skipped, since the
// invariants below are about plain Kubernetes objects.
func yamlDocs(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var docs []map[string]any
	for _, chunk := range strings.Split(string(raw), "\n---") {
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(chunk), &doc); err != nil || doc == nil {
			continue
		}
		docs = append(docs, doc)
	}
	return docs
}

func metaAnnotations(doc map[string]any) map[string]any {
	meta, _ := doc["metadata"].(map[string]any)
	ann, _ := meta["annotations"].(map[string]any)
	return ann
}

func metaLabels(doc map[string]any) map[string]any {
	meta, _ := doc["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	return labels
}

// Every package installs into adhar-system (ADR-0011), so a Namespace object
// vendored from an upstream release that carries pod-security
// `enforce: restricted` is the PLATFORM namespace carrying it — every sync of
// that package then stamps the label on until another Application removes it,
// and in between plain pods (a Tekton clone step, a `kubectl run`) are refused
// with `violates PodSecurity "restricted:latest"`. Tekton shipped exactly that
// and it took a day to trace; kpack and Kubeflow generators already drop theirs.
//
// adhar-ci-sandbox is the one exception: a namespace the platform writes itself,
// never vendored or moved, where the platform's own test suites create pods (every
// other organisation's sandbox is composed: tenant_ci_sandbox_test.go).
// It enforces `baseline`, which refuses a privileged or hostPath pod.
func TestNoPackageShipsAPodSecurityEnforcingNamespace(t *testing.T) {
	for _, f := range stackPackageManifests(t) {
		for _, doc := range yamlDocs(t, f) {
			if doc["kind"] != "Namespace" {
				continue
			}
			for k := range metaLabels(doc) {
				if k == "pod-security.kubernetes.io/enforce" && metaName(doc) == "adhar-ci-sandbox" && metaLabels(doc)[k] == "baseline" {
					continue
				}
				if strings.HasPrefix(k, "pod-security.kubernetes.io/") {
					t.Errorf("%s: Namespace %v carries %s — drop the Namespace document in the package generator (packages/CONFLICTS.md)", rel(t, f), metaName(doc), k)
				}
			}
		}
	}
}

// A Job's selector is server-generated and immutable, so an Argo CD
// `Replace=true` sync of a Job that already exists is a plain PUT that the API
// server rejects with "spec.selector: Required value" on EVERY re-sync — the
// whole Application wedges. `Force=true` (delete + recreate) is what makes
// Replace work for Jobs. rustfs-buckets, adhar-ai-bot-provision and posthog's
// clickhouse-prepare all had this.
func TestJobsSyncedWithReplaceAlsoForce(t *testing.T) {
	for _, f := range stackPackageManifests(t) {
		for _, doc := range yamlDocs(t, f) {
			if doc["kind"] != "Job" {
				continue
			}
			opts, _ := metaAnnotations(doc)["argocd.argoproj.io/sync-options"].(string)
			if strings.Contains(opts, "Replace=true") && !strings.Contains(opts, "Force=true") {
				t.Errorf("%s: Job %v has sync-options %q — Replace on a Job needs Force=true as well", rel(t, f), metaName(doc), opts)
			}
		}
	}
}

// The Kyverno chart excludes its own release namespace from both the resource
// filters and the webhook namespaceSelector; on this platform that namespace
// is adhar-system, i.e. every package. With the default in place no mutate
// rule aimed at platform pods (the kpack build-pod CA injection) ever fires.
func TestKyvernoAdmitsThePlatformNamespace(t *testing.T) {
	values := filepath.Join(stackRoot(t), "packages", "security", "kyverno", "values.yaml")
	raw, err := os.ReadFile(values)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Config struct {
			ExcludeKyvernoNamespace *bool `yaml:"excludeKyvernoNamespace"`
		} `yaml:"config"`
	}
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Config.ExcludeKyvernoNamespace == nil || *v.Config.ExcludeKyvernoNamespace {
		t.Fatalf("%s must set config.excludeKyvernoNamespace: false — otherwise Kyverno never sees adhar-system", values)
	}
	rendered, err := os.ReadFile(filepath.Join(stackRoot(t), "packages", "security", "kyverno", "manifests", "install.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rendered), "adhar-system,*") {
		t.Fatalf("the rendered kyverno install.yaml still lists adhar-system in resourceFilters — regenerate it")
	}
}

func metaName(doc map[string]any) any {
	meta, _ := doc["metadata"].(map[string]any)
	return meta["name"]
}

func rel(t *testing.T, path string) string {
	t.Helper()
	if r, err := filepath.Rel(stackRoot(t), path); err == nil {
		return r
	}
	return path
}

// Gitea's webhook allow list decides whether the cluster-internal Tekton
// EventListeners every platform CI hook points at can be called at all — with
// a list that refuses them nothing scaffolded is ever built. And
// `passwordMode: keepUpdated` resets the rotated admin password on every pod
// restart, locking out everything that reads Secret/gitea-credential. Both are
// bootstrap values, so guard them here.
//
// From Gitea 29 an [egress] rule engine decides it (#41079): MODE lax admits
// public targets, and a non-public one only through an allow rule. The rule
// must name CIDRS `private` (every ClusterIP) and `**.svc.cluster.local` —
// `*.` matches ONE label in the new syntax, and every Service name sits two
// below it. The legacy keys ([security] EGRESS_MODE / ALLOWED_HOST_LIST,
// [webhook] and [migrations] lists) must render PRESENT AND EMPTY: the chart
// never deletes a key from app.ini, so an upgraded cluster still holds the
// 28.x values, and Gitea 29 refuses to start when a non-empty legacy egress
// key sits beside [egress]. An empty one is skipped.
func TestGiteaBootstrapValuesKeepCIAndRotationWorking(t *testing.T) {
	for _, name := range []string{"values.yaml", "values-ha.yaml"} {
		path := filepath.Join(stackRoot(t), "..", "..", "hack", "gitea", name)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "passwordMode: keepUpdated") {
			t.Errorf("%s: gitea.admin.passwordMode keepUpdated undoes the platform's password rotation on restart", name)
		}
	}
	tmpl := regexp.MustCompile(`\{\{[^}]*\}\}`)
	for _, name := range []string{"install.yaml", "install-ha.yaml"} {
		raw, err := os.ReadFile(filepath.Join("resources", "gitea", name))
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]string
		for _, doc := range strings.Split(tmpl.ReplaceAllString(string(raw), "X"), "\n---\n") {
			var obj struct {
				Kind       string                `yaml:"kind"`
				Metadata   struct{ Name string } `yaml:"metadata"`
				StringData map[string]string     `yaml:"stringData"`
			}
			if yaml.Unmarshal([]byte(doc), &obj) == nil && obj.Kind == "Secret" && obj.Metadata.Name == "gitea-inline-config" {
				cfg = obj.StringData
			}
		}
		if cfg == nil {
			t.Fatalf("resources/gitea/%s: no Secret gitea-inline-config — regenerate it", name)
		}
		lines := func(section string) []string { return strings.Split(cfg[section], "\n") }
		if !slices.Contains(lines("egress"), "MODE=lax") {
			t.Errorf("resources/gitea/%s: [egress] is %q; it must state MODE=lax (strict refuses every webhook target not "+
				"listed, and with no [egress] Gitea falls back to the deprecated keys)", name, cfg["egress"])
		}
		rule := lines("egress.allow.cluster")
		if !slices.Contains(rule, "CIDRS=private") || !slices.Contains(rule, "DOMAINS=**.svc.cluster.local") {
			t.Errorf("resources/gitea/%s: [egress.allow.cluster] is %q; it must allow the adhar-controlplane webhook targets "+
				"(el-app-ci / el-adhar-ci) with CIDRS=private and DOMAINS=**.svc.cluster.local", name, cfg["egress.allow.cluster"])
		}
		for _, want := range []struct{ section, line string }{
			{"security", "EGRESS_MODE="}, {"security", "ALLOWED_HOST_LIST="}, {"webhook", "ALLOWED_HOST_LIST="},
		} {
			if !slices.Contains(lines(want.section), want.line) {
				t.Errorf("resources/gitea/%s: [%s] must carry %q (blanked): an upgraded app.ini keeps the 28.x value, and "+
					"Gitea 29 will not start with a non-empty legacy egress key beside [egress]", name, want.section, want.line)
			}
		}
		legacy := map[string][]string{"security": {"EGRESS_MODE", "ALLOWED_HOST_LIST"}, "webhook": {"ALLOWED_HOST_LIST"},
			"migrations": {"EGRESS_MODE", "ALLOWED_HOST_LIST", "BLOCKED_HOST_LIST", "ALLOWED_DOMAINS", "BLOCKED_DOMAINS", "ALLOW_LOCALNETWORKS"}}
		for section, keys := range legacy {
			for _, line := range lines(section) {
				k, v, _ := strings.Cut(line, "=")
				if slices.Contains(keys, strings.TrimSpace(k)) && strings.TrimSpace(v) != "" {
					t.Errorf("resources/gitea/%s: [%s] %s=%s is a legacy egress key with a value; beside [egress] Gitea 29 "+
						"refuses to start", name, section, k, v)
				}
			}
		}

	}
}

// Every enabled ApplicationSet element must point at a directory that exists,
// and — because Kyverno is off in the local curated core — no enabled local
// element may ship kyverno.io resources unless the kyverno engine itself is
// enabled there. A violation means an Application that can never sync.
func TestEnabledElementsExistAndKyvernoResourcesFollowTheEngine(t *testing.T) {
	root := stackRoot(t)
	for _, appset := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		raw, err := os.ReadFile(filepath.Join(root, appset))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Spec struct {
				Generators []struct {
					List struct {
						Elements []map[string]string `yaml:"elements"`
					} `yaml:"list"`
				} `yaml:"generators"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", appset, err)
		}
		kyvernoOn := false
		var enabled []map[string]string
		for _, g := range doc.Spec.Generators {
			for _, e := range g.List.Elements {
				if e["enabled"] != "true" {
					continue
				}
				enabled = append(enabled, e)
				if e["name"] == "kyverno" {
					kyvernoOn = true
				}
			}
		}
		for _, e := range enabled {
			dir := filepath.Join(root, "packages", e["manifestPath"])
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				t.Errorf("%s: element %s points at missing directory %s", appset, e["name"], e["manifestPath"])
				continue
			}
			if kyvernoOn {
				continue
			}
			entries, _ := os.ReadDir(dir)
			for _, f := range entries {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".yaml") {
					continue
				}
				b, _ := os.ReadFile(filepath.Join(dir, f.Name()))
				if strings.Contains(string(b), "kyverno.io/v") {
					t.Errorf("%s: element %s ships kyverno.io resources (%s) while the kyverno engine is disabled — it can never sync", appset, e["name"], f.Name())
				}
			}
		}
	}
}

// No package may ship a probe with a one-second timeout.
//
// Measured on a loaded local cluster: harbor-database's liveness and readiness
// probes (timeoutSeconds: 1, the upstream chart default) failed 377 times in
// 22 hours — "command timed out: /docker-healthcheck.sh timed out after 1s" —
// on a database that was up and logging "ready to accept connections". Kubelet
// killed it 29 times; harbor-core then FATALs after its own 60 s database wait,
// which took jobservice, registry, nginx and exporter down with it (55-66
// restarts each). A probe timeout must leave room for a contended node.
//
// A probe that names NO timeout is a one-second probe too — that is the
// kubelet's default — so since T6-14 a missing timeoutSeconds fails across the
// whole stack (probe_timeouts_test.go; generators end with
// hack/probe-timeouts.py).
func TestNoProbeShipsAOneSecondTimeout(t *testing.T) {
	checkProbeTimeouts(t, stackRoot(t), "platform/stack/",
		"set timeoutSeconds in the manifest, or — if the file is rendered — in the generator (values, or hack/probe-timeouts.py as its last step)")
	root := filepath.Join(stackRoot(t), "packages")
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
			return err
		}
		lines, rerr := oneSecondProbeLines(path)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, path)
		for _, n := range lines {
			t.Errorf("%s:%d ships a probe with timeoutSeconds: 1 — it will kill healthy pods on a loaded node", rel, n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The bootstrap manifests the controller embeds are held to the same rule:
// they run on the same contended nodes, and Gitea is the one component whose
// restart takes the whole GitOps phase down with it. Gitea's chart defaults
// both of its probes to one second; it is raised in hack/gitea/values*.yaml.
//
// Argo CD's chart defaults most of its probes to one second too; they are
// raised in hack/argocd/values*.yaml (2026-11-28). Nothing is exempt from
// the explicit one-second rule; a MISSING timeout (also one second) is allowed
// only where probeTimeoutAllowList says so.
func TestNoBootstrapProbeShipsAOneSecondTimeout(t *testing.T) {
	checkProbeTimeouts(t, "resources", "resources/",
		"raise it in the generator (values, or hack/probe-timeouts.py as its last step), not the rendered file")
	root := "resources"
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".tmpl")) {
			return err
		}
		lines, rerr := oneSecondProbeLines(path)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, n := range lines {
			t.Errorf("resources/%s:%d ships a probe with timeoutSeconds: 1 — raise it in the generator's values, not the rendered file", rel, n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// oneSecondProbeLines returns the 1-based lines of path that set
// timeoutSeconds: 1 within a probe block.
func oneSecondProbeLines(path string) ([]int, error) {
	probe := regexp.MustCompile(`\b(liveness|readiness|startup)Probe:`)
	tight := regexp.MustCompile(`^\s*timeoutSeconds: 1$`)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []int
	last := -99
	for i, l := range strings.Split(string(b), "\n") {
		if probe.MatchString(l) {
			last = i
		}
		if tight.MatchString(l) && i-last <= 14 {
			out = append(out, i+1)
		}
	}
	return out, nil
}

// A package must not own an ExternalSecret whose source Secret is created by a
// DIFFERENT, independently-enabled package: on a profile where that package is
// off, the ExternalSecret can never resolve, the owning app fails its sync on
// "could not get secret data from provider", and ArgoCD retries forever (the
// console hit attempt #39 on the local profile before coder-credentials moved
// into the coder package, 2026-09-19).
func TestPackagesDoNotOwnExternalSecretsSourcedFromOtherPackages(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")
	// source Secret name -> package directory that creates it
	crossPackage := map[string]string{
		"coder-admin-credentials": "application/coder",
		"plane-api-credentials":   "application/plane",
	}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		body := string(b)
		if !strings.Contains(body, "kind: ExternalSecret") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		owner := filepath.ToSlash(filepath.Dir(filepath.Dir(rel))) // <category>/<package>
		for source, producer := range crossPackage {
			if strings.Contains(body, "key: "+source) && owner != producer {
				t.Errorf("%s: package %s owns an ExternalSecret reading %q, which only %s creates — move it into %s",
					rel, owner, source, producer, producer)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Single sign-on across the platform requires every oauth2-proxy to keep its
// OWN session cookie. Sharing one cookie name on the parent domain with a shared
// secret was tried and broke sign-in outright: each proxy decrypted and reused
// the others' sessions, so Argo CD was handed a token minted for the tekton
// client and rejected it ('expected audience "argocd" got ["tekton"]'), and the
// app opened last overwrote every other session. Seamlessness comes from
// Keycloak's session: a proxy with no cookie of its own bounces through Keycloak,
// which returns a code immediately, so no app shows a login screen (2026-09-19).
func TestEveryOAuth2ProxyKeepsItsOwnSessionCookie(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")
	proxies := 0
	names := map[string]string{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		body := string(b)
		if !strings.Contains(body, "--cookie-secure=true") {
			return nil
		}
		proxies++
		rel, _ := filepath.Rel(root, path)

		if strings.Contains(body, "--cookie-domain=") {
			t.Errorf("%s: sets --cookie-domain, which puts its session on the parent domain where sibling proxies read it", rel)
		}
		m := regexp.MustCompile(`--cookie-name=(\S+)`).FindStringSubmatch(body)
		if m == nil {
			t.Errorf("%s: sets no --cookie-name, so it uses the default every other proxy also uses", rel)
			return nil
		}
		if prev, dup := names[m[1]]; dup {
			t.Errorf("%s: cookie name %s is already used by %s — the two proxies will overwrite each other", rel, m[1], prev)
		}
		names[m[1]] = rel

		// Without this the proxy renders its own "sign in with" button, which is
		// a login screen even when no password is typed.
		if !strings.Contains(body, "--skip-provider-button=true") {
			t.Errorf("%s: does not set --skip-provider-button, so the user still has to click through a login page", rel)
		}
		if !strings.Contains(body, "--whitelist-domain=.") {
			t.Errorf("%s: has no --whitelist-domain, so redirects to sibling apps are refused", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if proxies < 20 {
		t.Errorf("expected the SSO-fronted apps to be found, got %d", proxies)
	}
}

// A PersistentVolumeClaim must never sit in an EARLIER sync wave than the
// workload that mounts it. The platform's default StorageClass on GCP binds
// WaitForFirstConsumer, so such a PVC cannot become Bound until a pod mounts it —
// and Argo CD will not apply the next wave until the current one is healthy. The
// result is a permanent deadlock reporting "waiting for healthy state of
// /PersistentVolumeClaim/<name>", which never resolves and never times out.
// It is invisible on clusters whose StorageClass binds Immediately, which is why
// llm-d shipped this way and only failed on GCP (2026-09-19).
func TestNoPVCWaitsInAnEarlierWaveThanItsConsumer(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")
	const waveKey = "argocd.argoproj.io/sync-wave"

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if !strings.Contains(string(raw), "PersistentVolumeClaim") || !strings.Contains(string(raw), waveKey) {
			return nil
		}

		claimWave := map[string]int{}
		consumerWaves := map[string][]int{}
		decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
		for {
			var doc map[string]interface{}
			if derr := decoder.Decode(&doc); derr != nil {
				break
			}
			if len(doc) == 0 {
				continue
			}
			wave, ok := syncWave(doc, waveKey)
			if !ok {
				continue
			}
			meta, _ := doc["metadata"].(map[string]interface{})
			name, _ := meta["name"].(string)
			if doc["kind"] == "PersistentVolumeClaim" && name != "" {
				claimWave[name] = wave
			}
			for _, claim := range mountedClaims(doc) {
				consumerWaves[claim] = append(consumerWaves[claim], wave)
			}
		}

		rel, _ := filepath.Rel(root, path)
		for claim, pvcWave := range claimWave {
			for _, cw := range consumerWaves[claim] {
				if pvcWave < cw {
					t.Errorf("%s: PVC %q is in wave %d but its consumer is in wave %d — with WaitForFirstConsumer binding this deadlocks the sync forever; put the PVC in the same wave as the workload that mounts it",
						rel, claim, pvcWave, cw)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// syncWave reads an object's Argo CD sync wave, which YAML may present as a
// string or a number.
func syncWave(doc map[string]interface{}, key string) (int, bool) {
	meta, _ := doc["metadata"].(map[string]interface{})
	ann, _ := meta["annotations"].(map[string]interface{})
	raw, ok := ann[key]
	if !ok {
		return 0, false
	}
	switch v := raw.(type) {
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	case int:
		return v, true
	case float64:
		return int(v), true
	}
	return 0, false
}

// mountedClaims lists the PVC names a workload's pod template mounts.
func mountedClaims(doc map[string]interface{}) []string {
	spec, _ := doc["spec"].(map[string]interface{})
	if spec == nil {
		return nil
	}
	tmpl, _ := spec["template"].(map[string]interface{})
	podSpec, _ := tmpl["spec"].(map[string]interface{})
	if podSpec == nil {
		return nil
	}
	volumes, _ := podSpec["volumes"].([]interface{})
	var out []string
	for _, v := range volumes {
		vol, _ := v.(map[string]interface{})
		pvc, _ := vol["persistentVolumeClaim"].(map[string]interface{})
		if name, ok := pvc["claimName"].(string); ok && name != "" {
			out = append(out, name)
		}
	}
	return out
}

// A controller, webhook, operator or manager container must not ship a memory limit
// under 256Mi.
//
// This is the namespace-consolidation tax (ADR-0011). Upstream charts size these
// containers for their OWN namespace, holding a handful of objects; on this platform
// every package installs into adhar-system, which on a production profile holds ~370
// pods, ~260 Secrets and ~350 ConfigMaps. Anything running informers caches and
// indexes that whole namespace, so its memory scales with the PLATFORM rather than
// with the component.
//
// kpack's webhook shipped the upstream 200Mi and was OOMKilled 17 times in a row on
// a live cluster — exit 137, CrashLoopBackOff, so kpack admission was down and every
// Image and Build went unvalidated while the app still reported Progressing. The
// failure names memory, not the namespace, so nothing connects it to the cause.
//
// A limit is a ceiling, not a reservation: raising it costs nothing on a healthy
// cluster and removes the cliff. Requests are deliberately not constrained here.
func TestInformerHoldingContainersHaveMemoryHeadroom(t *testing.T) {
	const floorMi = 256
	root := filepath.Join(stackRoot(t), "packages")

	nameRe := regexp.MustCompile(`^\s*-?\s*name:\s*"?([A-Za-z0-9._-]+)"?\s*$`)
	memRe := regexp.MustCompile(`^\s*memory:\s*"?(\d+)(Mi|Gi|M|G)"?\s*$`)
	limitsRe := regexp.MustCompile(`^\s*limits:\s*$`)
	requestsRe := regexp.MustCompile(`^\s*requests:\s*$`)
	// The roles that run informers. A sidecar, exporter or init container that
	// legitimately fits in 64Mi is not caught by this.
	roleRe := regexp.MustCompile(`(?i)webhook|controller|operator|manager`)

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		var container string
		inLimits := false
		for i, line := range strings.Split(string(b), "\n") {
			if m := nameRe.FindStringSubmatch(line); m != nil {
				container, inLimits = m[1], false
				continue
			}
			switch {
			case limitsRe.MatchString(line):
				inLimits = true
				continue
			case requestsRe.MatchString(line):
				inLimits = false
				continue
			}
			m := memRe.FindStringSubmatch(line)
			if m == nil || !inLimits || container == "" || !roleRe.MatchString(container) {
				continue
			}
			mi, cerr := strconv.Atoi(m[1])
			if cerr != nil {
				continue
			}
			if m[2] == "Gi" || m[2] == "G" {
				mi *= 1024
			}
			if mi < floorMi {
				rel, _ := filepath.Rel(root, path)
				t.Errorf("%s:%d container %q ships a %dMi memory limit; informer-holding containers need at least %dMi in the shared adhar-system namespace",
					rel, i+1, container, mi, floorMi)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A stateful application must not be left on an embedded or in-container database.
//
// Coder shipped with no database configured, so `coder server` silently fell back to
// its built-in PostgreSQL inside the container filesystem, with no volume mounted.
// Every user, template and workspace then lived until the next pod replacement — on
// a live cluster the first-user Job succeeded and a new ReplicaSet wiped it 19
// seconds later, which surfaced as a 502 from the console's Coder proxy and a seed
// Job looping on a 404. Nothing in that chain points at storage.
//
// The platform's rule is that applications use the shared CNPG operator. This test
// holds the packages known to need a database to that rule, by name: a generic
// "does this package have a database" heuristic would be guesswork, while an
// explicit list is a decision someone made on purpose and can revisit.
func TestStatefulPackagesUseThePlatformDatabase(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")

	// package directory -> the env var that must carry a real connection string
	needsDatabase := map[string]string{
		"application/coder": "CODER_PG_CONNECTION_URL",
	}

	for pkg, envVar := range needsDatabase {
		dir := filepath.Join(root, pkg, "manifests")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Errorf("%s: %v", pkg, err)
			continue
		}
		var body strings.Builder
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
				continue
			}
			b, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
			if rerr != nil {
				t.Errorf("%s/%s: %v", pkg, e.Name(), rerr)
				continue
			}
			body.Write(b)
		}
		manifests := body.String()

		// Either shape counts: a CNPG Cluster declared here, or a `Database`
		// the control plane composes into one (2026-10-11). What must not
		// happen is NEITHER — the chart then falls back to an embedded
		// database that any pod replacement destroys.
		ownCluster := strings.Contains(manifests, "kind: Cluster") &&
			strings.Contains(manifests, "postgresql.cnpg.io")
		asksControlPlane := strings.Contains(manifests, "kind: Database") &&
			strings.Contains(manifests, "platform.adhar.io/")
		if !ownCluster && !asksControlPlane {
			t.Errorf("%s neither declares a CNPG Cluster nor asks the control plane for a Database — "+
				"it would fall back to an embedded database that any pod replacement destroys", pkg)
		}
		if !strings.Contains(manifests, envVar) {
			t.Errorf("%s never sets %s, so the workload cannot reach the database the package provisions", pkg, envVar)
		}
		// A CNPG Cluster declared HERE must carry ServerSideApply=true or its sync
		// force-fails and takes the workload with it (the annotation is
		// load-bearing, not cosmetic). A composed one carries it from the
		// composition, which `TestComposedClustersAreAppliedServerSide` pins.
		if ownCluster && !strings.Contains(manifests, "ServerSideApply=true") {
			t.Errorf("%s ships a CNPG Cluster without ServerSideApply=true; the sync force-fails", pkg)
		}
	}
}

// No two packages ENABLED in the same profile may ship an object with the same
// kind+name.
//
// Every package installs into the one shared adhar-system namespace (ADR-0011), so a
// duplicate name is two Argo CD Applications owning one object. What that looks like
// in practice, measured on a live cluster:
//
//   - DaemonSet/node-agent (duplicate owners): whichever synced second failed
//     forever on `spec.selector: field is immutable`, so velero sat Degraded at retry
//     attempt #9 and its node-agent never ran.
//   - ConfigMap/adhar-dashboard-opensearch and -external-dns (the component package +
//     kube-prometheus): SharedResourceWarning on both, and each sync reverted the
//     other's copy.
//
// None of those messages names the real cause, which is why this is a test and not a
// note in CONFLICTS.md — that file recorded the node-agent collision as
// "pre-existing" for weeks while velero silently failed.
//
// Disabled packages are excluded on purpose: some optional packages duplicate
// resources shipped by enabled replacements. Those duplicates matter only if
// someone enables them, and the enablement is where the decision belongs
// (platform/stack/packages/CONFLICTS.md lists them).
func TestEnabledPackagesDoNotShipDuplicateObjectNames(t *testing.T) {
	for _, appset := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		elements := loadAppSetElements(t, appset)

		// package directory (category/name) -> true, for the enabled ones only
		enabled := map[string]bool{}
		for _, e := range elements {
			if e.Enabled != "true" {
				continue
			}
			parts := strings.Split(filepath.ToSlash(e.ManifestPath), "/")
			if len(parts) < 2 {
				continue
			}
			enabled[parts[0]+"/"+parts[1]] = true
		}

		type objKey struct{ kind, name string }
		owners := map[objKey]map[string]bool{}

		root := filepath.Join(stackRoot(t), "packages")
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
				return err
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return nil
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) < 2 {
				return nil
			}
			pkg := parts[0] + "/" + parts[1]
			if !enabled[pkg] {
				return nil
			}
			// A policy fixture is CLI input, never synced (the ApplicationSet does
			// not recurse out of manifests/); it names real workloads on purpose,
			// because the exceptions it proves match them by name.
			if strings.Contains(path, string(filepath.Separator)+"policy-tests"+string(filepath.Separator)) {
				return nil
			}
			b, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			for _, doc := range strings.Split(string(b), "\n---") {
				var obj struct {
					Kind     string `json:"kind"`
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
				}
				if uerr := yaml.Unmarshal([]byte(doc), &obj); uerr != nil {
					continue // a template or a non-manifest document
				}
				if obj.Kind == "" || obj.Metadata.Name == "" {
					continue
				}
				k := objKey{obj.Kind, obj.Metadata.Name}
				if owners[k] == nil {
					owners[k] = map[string]bool{}
				}
				owners[k][pkg] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		for k, pkgs := range owners {
			if len(pkgs) < 2 {
				continue
			}
			names := make([]string, 0, len(pkgs))
			for p := range pkgs {
				names = append(names, p)
			}
			sort.Strings(names)
			t.Errorf("%s: %s/%s is shipped by %s — in one namespace that is two Applications owning one object; rename it in all but the owning package",
				appset, k.kind, k.name, strings.Join(names, " and "))
		}
	}
}

// A workload that boots with an EMPTY Keycloak client secret must ship an
// oidc-reload Job.
//
// keycloak-clients is written by Keycloak's realm Job at wave 20, minutes after the
// consuming workload is already running. Environment variables are injected once at
// pod creation and never updated, so a pod that started earlier holds an empty secret
// for its whole life.
//
// `optional: true` is the tell, and it is what separates the two cases:
//
//   - WITHOUT it, the pod cannot start until the key exists, so it crash-loops and
//     picks the value up on a later restart. Every oauth2-proxy works this way.
//   - WITH it, the pod starts happily and silently misconfigured. Nothing ever
//     restarts it.
//
// adhar-ai's runtime is the second kind, and the result was `AI provider error 401:
// authentication failure: no bearer token found` on every completion: agentgateway
// runs strict JWT, the runtime mints its own token with that secret, and the secret
// was empty. The key was present in keycloak-clients and the pod's env was not;
// nothing in the error points at either.
func TestWorkloadsThatBootWithoutTheirKeycloakSecretShipAReloadJob(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		if strings.Contains(filepath.Base(path), "oidc-reload") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, doc := range strings.Split(string(b), "\n---") {
			var w struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					Template struct {
						Spec struct {
							Containers []struct {
								Env []struct {
									Name      string `json:"name"`
									ValueFrom struct {
										SecretKeyRef struct {
											Name     string `json:"name"`
											Key      string `json:"key"`
											Optional *bool  `json:"optional"`
										} `json:"secretKeyRef"`
									} `json:"valueFrom"`
								} `json:"env"`
							} `json:"containers"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			}
			if uerr := yaml.Unmarshal([]byte(doc), &w); uerr != nil {
				continue
			}
			if w.Kind != "Deployment" && w.Kind != "StatefulSet" {
				continue
			}
			// An oauth2-proxy reads the secret WITHOUT optional, so it crash-loops
			// until the key exists and needs no help.
			if strings.Contains(w.Metadata.Name, "oauth2-proxy") {
				continue
			}
			for _, c := range w.Spec.Template.Spec.Containers {
				for _, e := range c.Env {
					ref := e.ValueFrom.SecretKeyRef
					if ref.Name != "keycloak-clients" || ref.Optional == nil || !*ref.Optional {
						continue
					}
					rel, _ := filepath.Rel(root, path)
					parts := strings.Split(filepath.ToSlash(rel), "/")
					if len(parts) < 2 {
						continue
					}
					entries, derr := os.ReadDir(filepath.Join(root, parts[0], parts[1], "manifests"))
					if derr != nil {
						continue
					}
					hasReload := false
					for _, f := range entries {
						if strings.Contains(f.Name(), "oidc-reload") {
							hasReload = true
						}
					}
					if !hasReload {
						t.Errorf("%s/%s: %s reads %s from keycloak-clients with optional: true, so it boots with an empty value and nothing ever restarts it — add an oidc-reload Job (see ai/adhar-ai/manifests/oidc-reload.yaml)",
							parts[0], parts[1], w.Metadata.Name, e.Name)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestNoHTTPRouteRoutesToALaterWaveThanItself keeps a route from being published
// before the Service it points at exists.
//
// Gateway API reports a route's health from its parent's conditions, and a
// backendRef that does not resolve yet is a FAILURE, not a "not ready":
//
//	Parent adhar-gateway: Service "strapi-oauth2-proxy" not found
//
// Argo CD fails the wave on that, and every platform Application carries
// `retry: limit -1`, so the Application retries forever and never reaches the
// workload in a later wave. A fresh Strapi package shipped its HTTPRoute at
// wave 3 while its oauth2-proxy Service was at wave 5 and produced exactly that
// loop (2026-09-25) — three sync attempts a second, no pod, and a message that
// blamed health rather than ordering.
//
// Scope is the package: a route and its backend are declared together, and only
// waves inside one Application are comparable.
func TestNoHTTPRouteRoutesToALaterWaveThanItself(t *testing.T) {
	root := filepath.Join(stackRoot(t), "packages")
	const waveKey = "argocd.argoproj.io/sync-wave"

	type pkg struct {
		serviceWave map[string]int
		routeWave   map[string]int
		routeRefs   map[string][]string
	}
	pkgs := map[string]*pkg{}

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		// category/package/... — group by the package directory.
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) < 2 {
			return nil
		}
		key := filepath.Join(parts[0], parts[1])
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if !strings.Contains(string(raw), waveKey) {
			return nil
		}
		p := pkgs[key]
		if p == nil {
			p = &pkg{serviceWave: map[string]int{}, routeWave: map[string]int{}, routeRefs: map[string][]string{}}
			pkgs[key] = p
		}
		decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
		for {
			var doc map[string]interface{}
			if derr := decoder.Decode(&doc); derr != nil {
				break
			}
			if len(doc) == 0 {
				continue
			}
			meta, _ := doc["metadata"].(map[string]interface{})
			name, _ := meta["name"].(string)
			if name == "" {
				continue
			}
			wave, hasWave := syncWave(doc, waveKey)
			switch doc["kind"] {
			case "Service":
				if hasWave {
					p.serviceWave[name] = wave
				}
			case "HTTPRoute":
				if !hasWave {
					continue
				}
				p.routeWave[name] = wave
				p.routeRefs[name] = httpRouteBackends(doc)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for key, p := range pkgs {
		for route, rw := range p.routeWave {
			for _, ref := range p.routeRefs[route] {
				sw, ok := p.serviceWave[ref]
				if !ok {
					continue // the backend lives elsewhere; not ours to order
				}
				if rw < sw {
					t.Errorf("%s: HTTPRoute %q is in wave %d but its backend Service %q is in wave %d — the route's parent reports \"Service not found\", which FAILS the wave and (with retry limit -1) loops the Application forever; publish the route at or after its backend",
						key, route, rw, ref, sw)
				}
			}
		}
	}
}

// httpRouteBackends lists the Service names an HTTPRoute forwards to. A
// backendRef with an explicit non-core group (an AgentgatewayBackend, say) is
// not a Service and is skipped.
func httpRouteBackends(doc map[string]interface{}) []string {
	spec, _ := doc["spec"].(map[string]interface{})
	rules, _ := spec["rules"].([]interface{})
	var out []string
	for _, r := range rules {
		rule, _ := r.(map[string]interface{})
		refs, _ := rule["backendRefs"].([]interface{})
		for _, b := range refs {
			ref, _ := b.(map[string]interface{})
			if g, ok := ref["group"].(string); ok && g != "" && g != "core" {
				continue
			}
			if k, ok := ref["kind"].(string); ok && k != "" && k != "Service" {
				continue
			}
			if name, ok := ref["name"].(string); ok && name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

// Keycloak is the head of the identity path every SSO consumer waits on, so on
// a full cluster it must be able to preempt a workload — at priority 0 it sat
// Pending ("No preemption victims found") while 14 oauth2-proxies failed on the
// Secret only it can produce (2026-10-05). The class sits below the node-bound
// database class so a volume-pinned database still wins its one legal node.
func TestIdentityPathOutranksWorkloads(t *testing.T) {
	dir := filepath.Join(stackPackagesDir(t), "security/keycloak/manifests")
	pc, err := os.ReadFile(filepath.Join(dir, "priorityclass.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var class struct {
		Metadata struct{ Name string }
		Value    int
	}
	if err := yaml.Unmarshal(pc, &class); err != nil {
		t.Fatal(err)
	}
	if class.Metadata.Name != "adhar-critical-path" || class.Value <= 0 || class.Value >= 900000 {
		t.Errorf("adhar-critical-path must exist with 0 < value < 900000 (adhar-node-bound); got %q=%d", class.Metadata.Name, class.Value)
	}
	for _, f := range []string{"install.yaml.tmpl", "keycloak-config.yaml"} {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "priorityClassName: adhar-critical-path") {
			t.Errorf("%s: the Keycloak workload / config Jobs must carry priorityClassName adhar-critical-path", f)
		}
	}
}

// Plane's object storage is the PLATFORM's, and the three pieces of that have to
// stay in agreement.
//
// The chart bundles MinIO, and its pinned image
// (`quay.io/minio/minio:RELEASE.2024-12-18T13-15-44Z`) can no longer be pulled
// anonymously: on a live AWS cluster `plane-minio-wl-0` sat in ImagePullBackOff
// and the plane Application was Degraded for the life of the cluster
// (2026-10-08). It is also the platform rule — an application uses the shared
// object store rather than bringing its own.
//
// Turning the bundle off is only a third of it. The chart then renders its
// doc-store Secret WITHOUT credentials (values.yaml leaves `aws_access_key`
// empty on purpose, so the object store's root credential stays out of git), so
// generate-manifests.sh adds a second `envFrom` for the ESO-managed
// `plane-s3-credentials`. A regeneration is exactly where that step gets lost,
// and the symptom is not a pod that fails to start — it is an upload that fails
// at runtime.
func TestPlaneUsesThePlatformObjectStore(t *testing.T) {
	manifest := filepath.Join(stackRoot(t), "packages", "application", "plane", "manifests", "install.yaml")
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("reading the plane manifest: %v", err)
	}
	text := string(raw)

	// 1. No bundled MinIO, by workload or by image.
	if strings.Contains(text, "plane-minio") {
		t.Error("the plane package still renders its bundled MinIO (plane-minio); its image cannot be pulled " +
			"anonymously and the Application stays Degraded. Set minio.local_setup: false in values.yaml")
	}
	if strings.Contains(text, "minio/minio") {
		t.Error("the plane package still references a minio/minio image")
	}

	// 2. The endpoint is the platform store. USE_MINIO is "1" on purpose since
	//    2026-10-24: it does not bring MinIO back, it makes Plane presign for
	//    the BROWSER's host, and the HTTPRoute sends /plane to RustFS
	//    (TestPlaneSignsUploadsForTheBrowser). With "0" the browser was handed
	//    URLs on the in-cluster Service name and every upload failed.
	if !strings.Contains(text, "rustfs.adhar-system.svc.cluster.local:9000") {
		t.Error("plane's doc store does not point at the platform object store (RustFS)")
	}

	// 3. Every workload that reads the doc-store Secret also reads the
	//    credentials Secret. Counted, not merely present: the chart's own
	//    indentation is inconsistent and a stricter patch once skipped one
	//    workload while reporting success.
	mounts := regexp.MustCompile(`(?m)^[ ]+name:[ ]+plane-doc-store-secrets\n[ ]+optional:`).FindAllString(text, -1)
	creds := regexp.MustCompile(`(?m)^[ ]+name:[ ]+plane-s3-credentials\n[ ]+optional:`).FindAllString(text, -1)
	if len(mounts) == 0 {
		t.Fatal("no workload mounts plane-doc-store-secrets; the chart's secret wiring has changed and this guard " +
			"no longer describes it")
	}
	if len(creds) != len(mounts) {
		t.Errorf("%d workload(s) mount plane-doc-store-secrets but only %d also mount plane-s3-credentials: "+
			"those pods start fine and cannot write to the object store",
			len(mounts), len(creds))
	}

	// 4. The credentials come from the platform's root Secret, not from git.
	store := filepath.Join(stackRoot(t), "packages", "application", "plane", "manifests", "platform-storage.yaml")
	es, err := os.ReadFile(store)
	if err != nil {
		t.Fatalf("reading plane's platform-storage.yaml: %v", err)
	}
	for _, want := range []string{"kind: ExternalSecret", "plane-s3-credentials", "root-creds", "AWS_ACCESS_KEY_ID"} {
		if !strings.Contains(string(es), want) {
			t.Errorf("plane's platform-storage.yaml does not mention %q", want)
		}
	}

	// 5. And the bucket it writes to is one the platform actually creates.
	buckets, err := os.ReadFile(filepath.Join(stackRoot(t), "packages", "data", "rustfs", "manifests", "buckets.yaml"))
	if err != nil {
		t.Fatalf("reading the rustfs bucket list: %v", err)
	}
	if !regexp.MustCompile(`value: "[^"]*\bplane\b`).Match(buckets) {
		t.Error("the rustfs package does not provision a `plane` bucket, so every upload fails with NoSuchBucket")
	}
}

// A manifest field the CRD does not declare is a PERMANENT failure, not a slow
// one: Argo CD's server-side apply refuses the typed patch, and the retry limit
// on these Applications is -1.
//
// `User.spec.passwordSecretKeyRef.generate: true` was the live case
// (2026-10-08). `generate` is a field of the MariaDB kind's own password
// references, not of a User's — the users.k8s.mariadb.com CRD declares only
// `key` and `name` — so every sync failed with `field not declared in schema`,
// 1326 times in 14 hours. The User was never created, its Grant then failed with
// `Can't find any matching row in the user table`, and the package stayed
// Degraded with no sign that one extra key was the cause.
//
// The check is narrow on purpose: it compares the fields a manifest sets against
// the CRD schema the SAME package ships, which is the one pairing that can be
// verified without a cluster.
func TestMariaDBUserPasswordRefMatchesTheShippedCRD(t *testing.T) {
	pkg := filepath.Join(stackRoot(t), "packages", "data", "mariadb-operator", "manifests")

	// What the CRD declares.
	install, err := os.ReadFile(filepath.Join(pkg, "install.yaml"))
	if err != nil {
		t.Fatalf("reading the mariadb-operator install manifest: %v", err)
	}
	declared := map[string]bool{}
	for _, doc := range strings.Split(string(install), "\n---\n") {
		if !strings.Contains(doc, "name: users.k8s.mariadb.com") {
			continue
		}
		var crd struct {
			Spec struct {
				Versions []struct {
					Schema struct {
						OpenAPIV3Schema struct {
							Properties struct {
								Spec struct {
									Properties struct {
										PasswordSecretKeyRef struct {
											Properties map[string]interface{} `yaml:"properties"`
										} `yaml:"passwordSecretKeyRef"`
									} `yaml:"properties"`
								} `yaml:"spec"`
							} `yaml:"properties"`
						} `yaml:"openAPIV3Schema"`
					} `yaml:"schema"`
				} `yaml:"versions"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &crd); err != nil {
			t.Fatalf("parsing the users CRD: %v", err)
		}
		for _, v := range crd.Spec.Versions {
			for k := range v.Schema.OpenAPIV3Schema.Properties.Spec.Properties.PasswordSecretKeyRef.Properties {
				declared[k] = true
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("could not read User.spec.passwordSecretKeyRef from the shipped CRD; this guard no longer " +
			"describes the package")
	}

	// What the User manifest sets.
	cluster, err := os.ReadFile(filepath.Join(pkg, "cluster.yaml"))
	if err != nil {
		t.Fatalf("reading the mariadb cluster manifest: %v", err)
	}
	for _, doc := range strings.Split(string(cluster), "\n---\n") {
		var obj struct {
			Kind string `yaml:"kind"`
			Spec struct {
				PasswordSecretKeyRef map[string]interface{} `yaml:"passwordSecretKeyRef"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil || obj.Kind != "User" {
			continue
		}
		for field := range obj.Spec.PasswordSecretKeyRef {
			if !declared[field] {
				t.Errorf("the User sets passwordSecretKeyRef.%s, which the shipped CRD does not declare "+
					"(it has %v): Argo CD's server-side apply fails with `field not declared in schema` and "+
					"retries forever", field, sortedKeys(declared))
			}
		}
	}

	// And the Secret it references has to be produced by something.
	gen, err := os.ReadFile(filepath.Join(pkg, "secret-gen.yaml"))
	if err != nil {
		t.Fatalf("reading the mariadb secret generator: %v", err)
	}
	for _, want := range []string{"kind: Password", "mariadb-adhar-password", "generatorRef"} {
		if !strings.Contains(string(gen), want) {
			t.Errorf("secret-gen.yaml does not mention %q; without a generated password the User has no "+
				"credential and the Grant fails", want)
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
