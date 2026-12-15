package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// openBaoScript returns one script from the openbao-bootstrap ConfigMap.
func openBaoScript(t *testing.T, name string) string {
	t.Helper()
	for _, doc := range strings.Split(readStackFile(t, "security/openbao/manifests/bootstrap.yaml"), "\n---") {
		var cm struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		}
		if yaml.Unmarshal([]byte(doc), &cm) != nil || cm.Kind != "ConfigMap" || cm.Metadata.Name != "openbao-bootstrap" {
			continue
		}
		if s, ok := cm.Data[name]; ok {
			return s
		}
	}
	t.Fatalf("the openbao-bootstrap ConfigMap carries no %s", name)
	return ""
}

// A restarted OpenBao comes back sealed, and the Job that unsealed it is a Sync
// hook a converged app never runs again: on a BYO cluster (2026-12-15)
// openbao-0 moved node and ClusterSecretStore/vault stayed InvalidProviderConfig
// for as long as anyone watched. The reconcile CronJob, which already mounts the
// stored key, unseals it. Runs the real script against a fake `bao`.
func TestARestartedOpenBaoIsUnsealedByTheReconcileCronJob(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	script := openBaoScript(t, "oidc-reconcile.sh")
	const key = "c2VjcmV0LXVuc2VhbC1rZXk="
	initJSON := "{\n  \"unseal_keys_b64\": [\n    \"" + key + "\"\n  ],\n  \"unseal_threshold\": 1,\n  \"root_token\": \"s.root\"\n}\n"

	for _, c := range []struct {
		name               string
		status             string // what `bao status -format=json` prints
		keys               string // init.json, "" for none
		wantUnseal, failed bool
		unsealExit         string // the fake `bao operator unseal`'s exit code
	}{
		{name: "sealed after a restart", status: `{"initialized": true, "sealed": true}`, keys: initJSON, wantUnseal: true},
		{name: "already unsealed", status: `{"initialized": true, "sealed": false}`, keys: initJSON},
		{name: "not initialised: the bootstrap Job's work", status: `{"initialized": false, "sealed": true}`, keys: initJSON},
		{name: "unreachable", status: ``, keys: initJSON},
		{name: "no stored keys yet", status: `{"initialized": true, "sealed": true}`},
		{name: "a refused unseal fails the Job, so it is seen", status: `{"initialized": true, "sealed": true}`, keys: initJSON, wantUnseal: true, failed: true, unsealExit: "2"},
		{name: "sealed with no parsable key", status: `{"initialized": true, "sealed": true}`, keys: `{"root_token": "s.root"}`, failed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			calls := filepath.Join(dir, "calls")
			fake := "#!/bin/sh\necho \"$*\" >> " + calls + "\n" +
				"case \"$1\" in\n" +
				"  status) [ -n \"$STATUS\" ] && echo \"$STATUS\"; exit 2;;\n" +
				"  operator) exit ${UNSEAL_EXIT:-0};;\n" +
				"esac\nexit 0\n"
			if err := os.WriteFile(filepath.Join(bin, "bao"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			keys := filepath.Join(dir, "init.json")
			if c.keys != "" {
				if err := os.WriteFile(keys, []byte(c.keys), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "STATUS=" + c.status, "OPENBAO_KEYS_FILE=" + keys, "UNSEAL_EXIT=" + c.unsealExit}
			out, err := cmd.CombinedOutput()
			if c.failed != (err != nil) {
				t.Fatalf("exit error %v, want failure=%v\n%s", err, c.failed, out)
			}
			log, _ := os.ReadFile(calls)
			unsealed := strings.Contains(string(log), "operator unseal "+key)
			if unsealed != c.wantUnseal {
				t.Errorf("unsealed=%v, want %v\nbao calls:\n%s\nscript output:\n%s", unsealed, c.wantUnseal, log, out)
			}
			if strings.Contains(string(log), "operator init") {
				t.Error("the reconcile CronJob initialised OpenBao; only the bootstrap Job may")
			}
		})
	}
}
