package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// localPV is a Bound local-path volume pinned to node by hostname.
func localPV(name, node, claim string, phase corev1.PersistentVolumePhase) corev1.PersistentVolume {
	return corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "adhar-system", Name: claim},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{node},
				}}}},
			}},
		},
		Status: corev1.PersistentVolumeStatus{Phase: phase},
	}
}

func pvJSON(t *testing.T, pvs ...corev1.PersistentVolume) string {
	t.Helper()
	b, err := json.Marshal(corev1.PersistentVolumeList{Items: pvs})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A CLI scale-down retired adhar-workers-3 while it held the local-path
// volumes of 24 pods, which then sat Pending until the host was joined back
// (BYO cluster, 2026-12-15). RetireWorker must refuse such a node BEFORE it
// drains it, and refuse in a way callers can tell apart from a failed drain.
func TestTheCLINeverRetiresANodeHoldingNodeLocalData(t *testing.T) {
	cases := []struct {
		name     string
		pvReply  string
		pvErr    error
		refused  bool
		mentions string
	}{
		{name: "holds a Bound local volume", pvReply: pvJSON(t,
			localPV("pv-a", "adhar-workers-3", "data-harbor-database-0", corev1.VolumeBound),
			localPV("pv-b", "adhar-workers-0", "data-other", corev1.VolumeBound)),
			refused: true, mentions: "adhar-system/data-harbor-database-0"},
		{name: "only other nodes hold local volumes", pvReply: pvJSON(t,
			localPV("pv-b", "adhar-workers-0", "data-other", corev1.VolumeBound))},
		{name: "a Released volume is not data anyone will come back for", pvReply: pvJSON(t,
			localPV("pv-a", "adhar-workers-3", "gone", corev1.VolumeReleased))},
		{name: "no volumes at all", pvReply: pvJSON(t)},
		{name: "volumes cannot be listed", pvErr: errors.New("connection refused"), refused: true, mentions: "could not list"},
		{name: "volumes cannot be parsed", pvReply: "error: the server doesn't have a resource type", refused: true, mentions: "could not read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var f fakeNodes
			f.reply = func(_, cmd string) (string, error) {
				if strings.Contains(cmd, "get pv -o json") {
					return tc.pvReply, tc.pvErr
				}
				return "", nil
			}
			f.install(t)

			err := RetireWorker(nil, "root", "10.0.0.1", "adhar-workers-3")
			drained := f.index("10.0.0.1", "drain adhar-workers-3") >= 0
			if tc.refused {
				if !IsRetireRefused(err) {
					t.Fatalf("expected a refusal, got %v", err)
				}
				if !strings.Contains(err.Error(), tc.mentions) {
					t.Errorf("refusal %q does not mention %q", err, tc.mentions)
				}
				if drained {
					t.Error("the node was drained even though it was refused")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !drained {
				t.Error("a node with no node-local data was not drained")
			}
		})
	}
}

// A refusal must survive wrapping, and an ordinary failure must not read as one.
func TestARetireRefusalIsRecognisedThroughWrapping(t *testing.T) {
	refused := &RetireRefusedError{Node: "n", Reason: "r"}
	if !IsRetireRefused(fmt.Errorf("scale: %w", refused)) {
		t.Error("a wrapped refusal was not recognised")
	}
	if IsRetireRefused(errors.New("drain timed out")) {
		t.Error("an ordinary error was taken for a refusal")
	}
}

// Every scale-down that calls RetireWorker must STOP on a refusal. Most of
// them log a failed drain and delete the machine anyway — correct for a drain
// timeout, and exactly the data loss the refusal exists to prevent.
func TestEveryScaleDownStopsWhenRetireWorkerRefuses(t *testing.T) {
	call := regexp.MustCompile(`provider\.RetireWorker\(`)
	found := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, loc := range call.FindAllIndex(src, -1) {
			found++
			// The handling must follow the call within its error branch.
			end := loc[1] + 400
			if end > len(src) {
				end = len(src)
			}
			branch := string(src[loc[1]:end])
			if brace := strings.Index(branch, "err != nil {"); brace >= 0 {
				branch = branch[brace:]
				if next := strings.Index(branch, "\n"); next >= 0 {
					lines := strings.SplitN(branch[next+1:], "\n", 3)
					first := strings.TrimSpace(lines[0])
					if first == "return err" || strings.HasPrefix(first, "if provider.IsRetireRefused(err)") {
						continue
					}
				}
			}
			line := 1 + strings.Count(string(src[:loc[0]]), "\n")
			t.Errorf("%s:%d calls provider.RetireWorker without returning a refusal (if provider.IsRetireRefused(err) { return err })", path, line)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found < 7 {
		t.Fatalf("found only %d provider.RetireWorker call sites; the scan is no longer looking where they are", found)
	}
}
