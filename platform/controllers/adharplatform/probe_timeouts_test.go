package adharplatform

// "Missing means one second" (T6-14, design 0029). The kubelet's default probe
// timeout is ONE second, so a probe that names no timeoutSeconds is exactly the
// probe TestNoProbeShipsAOneSecondTimeout was written to forbid — it only
// looked for the explicit `timeoutSeconds: 1`, and 381 probes across the stack
// said nothing at all. Generated manifests get their timeouts from
// hack/probe-timeouts.py, the last step of every generator that renders a
// chart which sets none; hand-written manifests carry them inline.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// probeTimeoutAllowList names the files that may still carry probes with no
// timeout, keyed by the path the guard reports, with the EXACT number allowed.
// A file is listed only when this repository's rules keep its owner from fixing
// it here; the count is exact so that fixing the file fails the test until the
// entry is removed, and a new unbounded probe in the same file fails it too.
var probeTimeoutAllowList = map[string]struct {
	count  int
	reason string
}{
	// Argo CD's HA render: the redis-ha subchart's haproxy liveness/readiness
	// probes expose no timeout value. Argo CD's generator and its rendered
	// manifests are owned by the lead (hack/argocd, resources/argocd); the fix
	// is hack/probe-timeouts.py as the generator's last step (T6-14 FOR LEAD).
	"resources/argocd/install-ha.yaml": {2, "redis-ha haproxy probes; Argo CD generator is lead-owned"},
}

type probeFinding struct {
	line int
	what string
}

var (
	probeKeyLine  = regexp.MustCompile(`^(\s*)(-\s+)?(liveness|readiness|startup)Probe:\s*(.*)$`)
	probeAnchor   = regexp.MustCompile(`^&\S+\s*(#.*)?$`)
	flowTimeout   = regexp.MustCompile(`\btimeoutSeconds:\s*(\d+)`)
	probeSchemaKs = map[string]bool{"properties": true, "type": true, "description": true, "x-kubernetes-preserve-unknown-fields": true}
)

// unboundedProbes returns every liveness/readiness/startup probe in text that
// names no timeoutSeconds, or one below two seconds. It reads the YAML as text
// (by indentation) because the files it guards include templates and
// multi-document renders a parser would refuse. Not probes, and skipped: an
// OpenAPI schema describing the field (a CRD), `null`/`{}`, a YAML alias, a
// Go-template or CEL expression in the value position.
func unboundedProbes(text string) []probeFinding {
	lines := strings.Split(text, "\n")
	var out []probeFinding
	for i, l := range lines {
		m := probeKeyLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		indent := len(m[1]) + len(m[2])
		rest := strings.TrimSpace(m[4])
		switch {
		case rest == "" || strings.HasPrefix(rest, "#") || probeAnchor.MatchString(rest):
			// A block follows.
		case strings.HasPrefix(rest, "{") && !strings.HasPrefix(rest, "{{"):
			if rest == "{}" {
				continue
			}
			if t := flowTimeout.FindStringSubmatch(rest); t == nil {
				out = append(out, probeFinding{i + 1, "no timeoutSeconds"})
			} else if n, _ := strconv.Atoi(t[1]); n < 2 {
				out = append(out, probeFinding{i + 1, "timeoutSeconds: " + t[1]})
			}
			continue
		default:
			continue // null, *alias, {{ template }}, a CEL expression
		}
		child := -1
		var keys []string
		timeout := ""
		for j := i + 1; j < len(lines); j++ {
			s := lines[j]
			trimmed := strings.TrimSpace(s)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			ind := len(s) - len(strings.TrimLeft(s, " "))
			if ind <= indent {
				break
			}
			if child < 0 {
				child = ind
			}
			if ind != child {
				continue
			}
			k, v, _ := strings.Cut(trimmed, ":")
			keys = append(keys, k)
			if k == "timeoutSeconds" {
				timeout = strings.TrimSpace(v)
			}
		}
		if len(keys) == 0 || (len(keys) == 1 && (keys[0] == "null" || keys[0] == "{}")) {
			continue
		}
		schema := false
		for _, k := range keys {
			if probeSchemaKs[k] {
				schema = true
			}
		}
		if schema {
			continue
		}
		if timeout == "" {
			out = append(out, probeFinding{i + 1, "no timeoutSeconds"})
		} else if n, err := strconv.Atoi(timeout); err == nil && n < 2 {
			out = append(out, probeFinding{i + 1, "timeoutSeconds: " + timeout})
		}
	}
	return out
}

// checkProbeTimeouts walks root and reports every unbounded probe, with paths
// shown as prefix + the path under root. Kyverno policy-test fixtures are not
// deployed and some exist precisely to hold a probe with no timeout (the local
// probe budget's mutation test), so policy-tests/ directories are not read.
func checkProbeTimeouts(t *testing.T, root, prefix, remedy string) {
	t.Helper()
	seen := map[string]int{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == "policy-tests" {
				return filepath.SkipDir
			}
			return nil
		}
		if !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".tmpl")) {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, path)
		rel = prefix + filepath.ToSlash(rel)
		found := unboundedProbes(string(b))
		if allowed, ok := probeTimeoutAllowList[rel]; ok {
			seen[rel] = len(found)
			if len(found) != allowed.count {
				t.Errorf("%s: %d probe(s) without a timeout of 2 s or more; the allow-list expects exactly %d (%s) — fix the file or the entry, and remove the entry once the file is clean",
					rel, len(found), allowed.count, allowed.reason)
			}
			return nil
		}
		for _, f := range found {
			t.Errorf("%s:%d ships a probe with %s — the kubelet's default is 1 s, which kills healthy pods on a loaded node; %s", rel, f.line, f.what, remedy)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for rel := range probeTimeoutAllowList {
		if strings.HasPrefix(rel, prefix) {
			if _, ok := seen[rel]; !ok {
				t.Errorf("probe allow-list names %s, which no longer exists — remove the entry", rel)
			}
		}
	}
}

// The scanner itself, on every shape it must tell apart. A scanner that sees
// nothing passes every stack file, so this is what keeps the guard honest.
func TestProbeTimeoutScannerSeesEveryShape(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want []string
	}{
		{"block without timeout", "c:\n  livenessProbe:\n    httpGet:\n      path: /\n    periodSeconds: 10\n", []string{"2:no timeoutSeconds"}},
		{"block with timeout", "c:\n  readinessProbe:\n    httpGet:\n      path: /\n    timeoutSeconds: 3\n", nil},
		{"block with one second", "c:\n  startupProbe:\n    exec:\n      command: [x]\n    timeoutSeconds: 1\n", []string{"2:timeoutSeconds: 1"}},
		{"zero is the kubelet default too", "c:\n  startupProbe:\n    tcpSocket: {port: 1}\n    timeoutSeconds: 0\n", []string{"2:timeoutSeconds: 0"}},
		{"nested timeout is not the probe's", "c:\n  livenessProbe:\n    exec:\n      timeoutSeconds: 9\n      command: [x]\n", []string{"2:no timeoutSeconds"}},
		{"list item key", "- livenessProbe:\n    httpGet: {path: /}\n- readinessProbe:\n    httpGet: {path: /}\n    timeoutSeconds: 5\n", []string{"1:no timeoutSeconds"}},
		{"flow without timeout", "c:\n  readinessProbe: {httpGet: {path: /, port: 80}, periodSeconds: 10}\n", []string{"2:no timeoutSeconds"}},
		{"flow with timeout", "c:\n  readinessProbe: {httpGet: {path: /, port: 80}, timeoutSeconds: 5}\n", nil},
		{"flow with one second", "c:\n  readinessProbe: {exec: {command: [x]}, timeoutSeconds: 1}\n", []string{"2:timeoutSeconds: 1"}},
		{"anchor block without timeout", "a:\n  readinessProbe: &rp\n    tcpSocket:\n      port: rpc\nb:\n  readinessProbe: *rp\n", []string{"2:no timeoutSeconds"}},
		{"anchor block with timeout", "a:\n  readinessProbe: &rp\n    tcpSocket:\n      port: rpc\n    timeoutSeconds: 5\n", nil},
		{"CRD schema", "livenessProbe:\n  description: Probe\n  properties:\n    exec:\n      type: object\n  type: object\n", nil},
		{"null and empty", "a:\n  livenessProbe:\n    null\n  readinessProbe: {}\n  startupProbe: null\n", nil},
		{"template and CEL", "a:\n  livenessProbe: {{ toYaml .Values.p }}\n  readinessProbe: Object.spec.containers.readinessProbe{timeoutSeconds: 10}\n", nil},
		{"comments and blanks inside the block", "c:\n  livenessProbe:\n    # why\n    httpGet: {path: /}\n\n    timeoutSeconds: 4\n  image: x\n", nil},
		{"block ends at a sibling", "c:\n  livenessProbe:\n    httpGet: {path: /}\n  timeoutSeconds: 5\n", []string{"2:no timeoutSeconds"}},
	}
	for _, c := range cases {
		var got []string
		for _, f := range unboundedProbes(c.yaml) {
			got = append(got, fmt.Sprintf("%d:%s", f.line, f.what))
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
