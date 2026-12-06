package adharplatform

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// scan-gate's results must fit a termination message.
//
// A Tekton result travels in its step's termination message, and a message
// carries EVERY result file present when the step ends: scan-gate's `gate`
// step re-sends the `findings` its first step wrote, beside summary, decision
// and state. The kubelet cuts a pod's termination messages to 12 KiB shared
// by all its containers — 3 KiB each in scan-gate's pod (two init containers,
// two steps). node-func's 27 findings (GCP, 2026-12-06) filled the old
// 3000-byte RAW cap: encoded (every quote escaped) they were longer, the
// findings step's message was cut mid-string at 3072 bytes, the gate step's
// passed 4096 ("Termination message is above max allowed size 4096, caused by
// large task result") and the run published no results at all.
//
// These tests run the shipped jq programs and the gate step's own shell, with
// a fake kubectl, against the real node-func findings and worst cases.

const (
	// What Tekton adds to a step's message beside the results (StartedAt,
	// the per-result key/type wrapping is counted by fit_results itself).
	tektonMessageOverhead = 256
	kubeletPodMessageMax  = 12 * 1024
	tektonMessageMax      = 4096
)

func scanLibDir(t *testing.T) string {
	t.Helper()
	lib := findDoc(t, docsOf(t, supplyChain+"74-scan-governance.yaml"), "ConfigMap", "adhar-scan-lib")
	dir := t.TempDir()
	for k, v := range sgDig(lib, "data").(map[string]any) {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v.(string)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// encoded is the bytes a result value takes inside a termination message: a
// JSON string, so quotes and backslashes cost two bytes.
func encoded(v string) int {
	b, _ := json.Marshal(v)
	return len(b)
}

func scanGateNumbers(t *testing.T) (findingsBudget, total int) {
	t.Helper()
	task := supplyChainTask(t, "74-scan-governance.yaml", "scan-gate")
	m := regexp.MustCompile(`--argjson budget (\d+) -f /lib/adhar-scan/fit-findings\.jq`).FindStringSubmatch(task.step(t, "findings").Script)
	if m == nil {
		t.Fatal("scan-gate's findings step no longer passes the findings through fit-findings.jq with a budget")
	}
	findingsBudget, _ = strconv.Atoi(m[1])
	m = regexp.MustCompile(`(?m)^SCAN_RESULTS_BUDGET=(\d+)$`).FindStringSubmatch(task.step(t, "gate").Script)
	if m == nil {
		t.Fatal("scan-gate's gate step no longer declares SCAN_RESULTS_BUDGET")
	}
	total, _ = strconv.Atoi(m[1])
	return findingsBudget, total
}

// The budgets fit the message the kubelet keeps for this pod.
func TestScanGateBudgetsFitThePodsTerminationMessages(t *testing.T) {
	findingsBudget, total := scanGateNumbers(t)
	steps := len(supplyChainTask(t, "74-scan-governance.yaml", "scan-gate").Spec.Steps)
	perContainer := min(tektonMessageMax, kubeletPodMessageMax/(steps+2)) // + prepare, place-scripts
	if total+tektonMessageOverhead > perContainer {
		t.Errorf("SCAN_RESULTS_BUDGET=%d (+%d Tekton) exceeds the %d bytes the kubelet keeps per container in a "+
			"%d-container pod: the message is cut mid-JSON and the run loses every result", total,
			tektonMessageOverhead, perContainer, steps+2)
	}
	if findingsBudget <= 0 || findingsBudget > total/2 {
		t.Errorf("the findings result may take %d of %d bytes; it must leave room for the summary, decision "+
			"and state the gate step sends beside it", findingsBudget, total)
	}
}

// fit-findings.jq keeps the most severe findings that fit, as encoded.
func TestScanGateFindingsResultIsAPrefixWithinItsBudget(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	lib := scanLibDir(t)
	budget, _ := scanGateNumbers(t)
	real, err := os.ReadFile("testdata/scan-gate/node-func-findings.json")
	if err != nil {
		t.Fatal(err)
	}
	var huge []map[string]string
	for i := range 400 {
		huge = append(huge, map[string]string{"id": fmt.Sprintf("CVE-2026-%06d", i), "kind": "vuln",
			"pkg": strings.Repeat("p", 60), "version": "1.0.0", "fixed": strings.Repeat("9.9.9, ", 12),
			"severity": "HIGH", "target": strings.Repeat("layers/x/", 20), "origin": "image"})
	}
	hugeJSON, _ := json.Marshal(huge)
	small := `[{"id":"CVE-1","kind":"vuln","severity":"HIGH","target":"t","origin":"image"}]`
	for name, in := range map[string]string{"node-func (27 real findings)": string(real), "400 long findings": string(hugeJSON), "one": small, "none": "[]"} {
		f := filepath.Join(t.TempDir(), "in.json")
		if err := os.WriteFile(f, []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("jq", "-c", "--argjson", "budget", strconv.Itoa(budget), "-f", filepath.Join(lib, "fit-findings.jq"), f).Output()
		if err != nil {
			t.Fatalf("%s: fit-findings.jq failed: %v", name, err)
		}
		res := strings.TrimSpace(string(out))
		if n := encoded(res); n > budget {
			t.Errorf("%s: the findings result is %d bytes encoded, over its budget of %d", name, n, budget)
		}
		var all, kept []any
		_ = json.Unmarshal([]byte(in), &all)
		if err := json.Unmarshal([]byte(res), &kept); err != nil {
			t.Fatalf("%s: the result is not a JSON array (%v): %s", name, err, res)
		}
		for i := range kept {
			a, _ := json.Marshal(all[i])
			k, _ := json.Marshal(kept[i])
			if string(a) != string(k) {
				t.Errorf("%s: result[%d] is not findings[%d]; the result must be the most severe prefix", name, i, i)
			}
		}
		if len(all) > 0 && len(kept) == 0 && name != "400 long findings" {
			t.Errorf("%s: nothing kept although the first finding fits", name)
		}
		if name == "one" && len(kept) != 1 {
			t.Errorf("a single short finding was dropped")
		}
	}
}

// The gate step itself: whatever the findings step left and whatever a
// reviewer typed, the results it ends with fit the budget together.
func TestScanGateResultsFitATerminationMessage(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	bash := modernBash(t)
	lib := scanLibDir(t)
	findingsBudget, total := scanGateNumbers(t)
	real, _ := os.ReadFile("testdata/scan-gate/node-func-findings.json")
	fitted, err := exec.Command("jq", "-c", "--argjson", "budget", strconv.Itoa(findingsBudget),
		"-f", filepath.Join(lib, "fit-findings.jq"), "testdata/scan-gate/node-func-findings.json").Output()
	if err != nil {
		t.Fatal(err)
	}
	long := func(n int) string { return strings.Repeat(`"x\`, n/3) }

	for _, c := range []struct {
		name, findings, manual, verdict string
		findingsAfter                   string // keep | drop | any
	}{
		// What the findings step now leaves: kept as it is.
		{"fitted findings, blocked", strings.TrimSpace(string(fitted)), "false", "fail", "keep"},
		// What the old 3000-byte raw cap left (the 2026-12-06 failure): too big
		// beside the summary, so the findings result gives way.
		{"the old raw 3000-byte findings, blocked", oldRawCap(t, real), "false", "fail", "drop"},
		// A reviewer's essay and name, full of quotes, on an approved run:
		// whatever gives way, the total holds.
		{"fitted findings, approved with a long comment", strings.TrimSpace(string(fitted)), "true", "fail", "any"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			results := filepath.Join(dir, "results")
			ws := filepath.Join(dir, "ws")
			bin := filepath.Join(dir, "bin")
			writeFiles(t, dir, map[string]string{
				"results/findings": c.findings,
				"ws/.git/adhar-scan/policy.json": `{"project":"` + strings.Repeat("p", 63) + `","namespace":"` + strings.Repeat("n", 63) +
					`","app":"` + strings.Repeat("a", 63) + `","mode":"enforce","failOnSeverity":"CRITICAL,HIGH,MEDIUM,LOW,UNKNOWN","waivers":999}`,
				"ws/.git/adhar-scan/image.summary.json":  worstSummary(),
				"ws/.git/adhar-scan/source.summary.json": worstSummary(),
				// annotate/label succeed; the approval is answered at once.
				"bin/kubectl": "#!/usr/bin/env bash\ncase \"$*\" in\n" +
					"  *scan-approval-by*) printf '%s' '" + strings.Repeat("reviewer.", 30) + "' ;;\n" +
					"  *scan-approval-comment*) printf '%s' '" + strings.ReplaceAll(long(6000), "'", "") + "' ;;\n" +
					"  *jsonpath*) printf approved ;;\n" +
					"esac\nexit 0\n",
			})
			if err := os.Chmod(filepath.Join(bin, "kubectl"), 0o755); err != nil {
				t.Fatal(err)
			}
			script := supplyChainTask(t, "74-scan-governance.yaml", "scan-gate").step(t, "gate").Script
			script = tektonResultRef.ReplaceAllString(script, results+"/$1")
			script = strings.ReplaceAll(script, "$(workspaces.source.path)", ws)
			script = strings.ReplaceAll(script, "/lib/adhar-scan", lib)
			cmd := exec.Command(bash, "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+filepath.Dir(bash)+":"+os.Getenv("PATH"),
				"PARAM_PIPELINERUN=app-ci-x", "PARAM_MODE=enforce", "PARAM_MANUAL_APPROVAL="+c.manual,
				"PARAM_APPROVAL_TIMEOUT_MINUTES=1", "PARAM_IMAGE_VERDICT="+c.verdict, "PARAM_SOURCE_VERDICT=pass")
			out, _ := cmd.CombinedOutput()

			sum := 0
			entries, _ := os.ReadDir(results)
			got := map[string]string{}
			for _, e := range entries {
				b, _ := os.ReadFile(filepath.Join(results, e.Name()))
				got[e.Name()] = string(b)
				sum += encoded(string(b)) + len(e.Name()) + 24
			}
			for _, r := range []string{"decision", "state", "summary", "findings"} {
				if _, ok := got[r]; !ok {
					t.Fatalf("the gate step wrote no %s result:\n%s", r, out)
				}
			}
			if sum > total {
				t.Errorf("the gate step ends with %d bytes of results encoded, over SCAN_RESULTS_BUDGET=%d; "+
					"its termination message is cut and the run loses every result\n%s", sum, total, out)
			}
			if c.findingsAfter == "keep" && got["findings"] != c.findings {
				t.Errorf("findings that fit were dropped: %q", got["findings"])
			}
			if c.findingsAfter == "drop" && got["findings"] != "[]" {
				t.Errorf("over budget, the findings result must give way (it is the only list); it holds %d bytes", len(got["findings"]))
			}
			var s map[string]any
			if err := json.Unmarshal([]byte(got["summary"]), &s); err != nil {
				t.Fatalf("summary result is not JSON: %v\n%s", err, got["summary"])
			}
			if c.manual == "true" {
				if sgDig(s, "gate", "decision") != "approved" {
					t.Errorf("approved run: summary gate %v", sgDig(s, "gate"))
				}
				if cm, _ := sgDig(s, "gate", "comment").(string); len(cm) > 120 {
					t.Errorf("the reviewer's comment reaches the result at %d characters; the annotation keeps it, the result may not", len(cm))
				}
			}
		})
	}
}

// oldRawCap reproduces the removed loop: the longest 3/4-step prefix whose RAW
// JSON was at most 3000 bytes.
func oldRawCap(t *testing.T, real []byte) string {
	t.Helper()
	var all []json.RawMessage
	if err := json.Unmarshal(real, &all); err != nil {
		t.Fatal(err)
	}
	n := len(all)
	for {
		b, _ := json.Marshal(all[:n])
		if len(b) <= 3000 || n == 0 {
			return string(b)
		}
		n = n * 3 / 4
	}
}

func worstSummary() string {
	sev := `{"critical":99999,"high":99999,"medium":99999,"low":99999,"unknown":99999}`
	return `{"vulnerabilities":` + sev + `,"misconfigurations":99999,"secrets":99999,"licenses":{"total":99999,"denied":99999,"warned":99999},` +
		`"waived":99999,"failing":{"vulnerabilities":99999,"misconfigurations":99999,"secrets":99999,"licenses":99999}}`
}
