package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func gkeMirrorDaemonSet(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "application", "harbor", "manifests", "31-gke-registry-mirror.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ds := map[string]any{}
	if err := yaml.Unmarshal(b, &ds); err != nil {
		t.Fatal(err)
	}
	return ds
}

// GKE's containerd never reads certs.d, so a GKE node gets Harbor through a
// conf.d mirror instead — and ONLY a GKE node: it is a privileged host-PID pod
// that restarts containerd.
func TestTheGKERegistryMirrorRunsOnlyOnGKENodes(t *testing.T) {
	ds := gkeMirrorDaemonSet(t)
	terms := dig(ds, "spec", "template", "spec", "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	s := yamlString(t, terms)
	if !strings.Contains(s, "cloud.google.com/gke-nodepool") || !strings.Contains(s, "Exists") {
		t.Errorf("the mirror DaemonSet is not confined to GKE nodes: %s", s)
	}
	env := yamlString(t, dig(ds, "spec", "template", "spec", "containers"))
	if !strings.Contains(env, "https://harbor.adhar.localtest.me:8443") {
		t.Error("PUBLIC_ENDPOINT must be the default host with :8443, which seeding rewrites to harbor.<domain>[:port]")
	}
}

func yamlString(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The script, run against node configurations as GKE, kubeadm and Kind ship
// them: it adds the mirror and restarts containerd once on GKE, never twice,
// and leaves a node that reads certs.d alone.
func TestTheGKERegistryMirrorScriptRestartsContainerdOnlyWhenItChangesSomething(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	containers := dig(gkeMirrorDaemonSet(t), "spec", "template", "spec", "containers").([]any)
	script := dig(containers[0].(map[string]any), "args").([]any)[0].(string)

	run := func(t *testing.T, config string) (dropin string, restarts int, log string) {
		t.Helper()
		dir := t.TempDir()
		host := filepath.Join(dir, "host", "etc", "containerd")
		if err := os.MkdirAll(host, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(host, "config.toml"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(dir, "bin")
		_ = os.MkdirAll(bin, 0o755)
		restartLog := filepath.Join(dir, "restarts")
		_ = os.WriteFile(filepath.Join(bin, "nsenter"), []byte("#!/bin/sh\necho \"$@\" >> "+restartLog+"\n"), 0o755)
		body := strings.ReplaceAll(script, "/host/etc/containerd", host)
		body = strings.Replace(body, "sleep 300", "break", 1)
		var out []byte
		for i := 0; i < 2; i++ { // the second pass must change nothing
			cmd := exec.Command("sh", "-c", body)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"),
				"REGISTRY_HOST=harbor-core.adhar-system.svc.cluster.local", "PUBLIC_ENDPOINT=https://harbor.example.org")
			o, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, o)
			}
			out = append(out, o...)
		}
		d, _ := os.ReadFile(filepath.Join(host, "conf.d", "adhar-harbor.toml"))
		r, _ := os.ReadFile(restartLog)
		return string(d), strings.Count(string(r), "systemctl restart containerd"), string(out)
	}

	gke := "imports = ['/etc/containerd/conf.d/*.toml']\nversion = 2\n[plugins.'io.containerd.grpc.v1.cri'.registry.mirrors.'docker.io']\n  endpoint = ['https://mirror.gcr.io']\n"
	dropin, restarts, log := run(t, gke)
	if !strings.Contains(dropin, `registry.mirrors."harbor-core.adhar-system.svc.cluster.local"]`) ||
		!strings.Contains(dropin, `endpoint = ["https://harbor.example.org"]`) || !strings.HasPrefix(dropin, "version = 2") {
		t.Errorf("GKE drop-in:\n%s", dropin)
	}
	if restarts != 1 {
		t.Errorf("GKE: containerd restarted %d times over two passes, want exactly once\n%s", restarts, log)
	}

	kubeadm := "version = 2\nimports = ['/etc/containerd/conf.d/*.toml']\n[plugins.'io.containerd.grpc.v1.cri'.registry]\n  config_path = '/etc/containerd/certs.d'\n"
	if dropin, restarts, _ := run(t, kubeadm); dropin != "" || restarts != 0 {
		t.Errorf("a node that reads certs.d got a drop-in (%q) or a restart (%d)", dropin, restarts)
	}
	if dropin, restarts, _ := run(t, "version = 2\n"); dropin != "" || restarts != 0 {
		t.Errorf("a node with no conf.d import got a drop-in (%q) or a restart (%d)", dropin, restarts)
	}
}
