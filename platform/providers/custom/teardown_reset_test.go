package custom

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	provider "adhar-io/adhar/platform/providers"
)

// BYO hosts, 2026-12-15: `kubeadm reset` stopped the Cilium agent along with
// every other pod, after which each sandbox's CNI DEL hung until containerd
// killed it. Three of four workers spent their ten minutes on that, one after
// another, and `adhar down` still said "removed from hosts".

func TestAHostResetNeverWaitsOnTheCiliumAgent(t *testing.T) {
	cmd := hostResetCommand()
	at := func(step string) int {
		t.Helper()
		i := strings.Index(cmd, step)
		if i < 0 {
			t.Fatalf("the reset lacks %q:\n%s", step, cmd)
		}
		return i
	}
	stopKubelet := at("systemctl stop kubelet")
	stopAgent := at("crictl stop")
	at("--name '^cilium-agent$'")
	clear := at("rm -f /etc/cni/net.d/*")
	loopback := at("/etc/cni/net.d/00-adhar-reset.conflist")
	reset := at("kubeadm reset -f")
	removeConfig := strings.LastIndex(cmd, "rm -rf /etc/cni/net.d")
	marker := at("rm -f " + clusterNameMarker)

	if stopKubelet >= stopAgent {
		t.Error("the agent is stopped before the kubelet, which restarts it")
	}
	if stopAgent >= clear || clear >= loopback || loopback >= reset {
		t.Error("the reset runs before the host's network config is loopback only: every sandbox teardown would call cilium-cni")
	}
	if removeConfig < reset || marker < reset {
		t.Error("the network config or the cluster marker is removed before the reset")
	}
	if strings.Contains(cmd[:reset], "kubeadm reset") {
		t.Error("kubeadm reset runs more than once")
	}

	var conf struct {
		CNIVersion string `json:"cniVersion"`
		Name       string `json:"name"`
		Plugins    []struct {
			Type string `json:"type"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal([]byte(provider.ResetCNIConfig), &conf); err != nil {
		t.Fatalf("the reset's network config is not JSON: %v", err)
	}
	if conf.CNIVersion == "" || conf.Name == "" || len(conf.Plugins) != 1 || conf.Plugins[0].Type != "loopback" {
		t.Errorf("the reset's network config must be one loopback plugin, got %+v", conf)
	}
	if !strings.Contains(cmd, "'"+provider.ResetCNIConfig+"'") {
		t.Error("the network config is not written as one quoted word")
	}
}

func TestATeardownResetsWorkersTogetherAndNamesEveryHostItCouldNotReset(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workers := []string{"192.0.2.11", "192.0.2.12", "192.0.2.13"}
	cfg := &Config{MasterIPs: []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}, ControlPlaneEndpoint: "192.0.2.100", WorkerIPs: workers, SSHUser: "ubuntu", SSHKeyPath: "/unused"}
	p, err := NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu      sync.Mutex
		resets  []string
		started = make(chan struct{}, len(workers))
		release = make(chan struct{})
	)
	isWorker := map[string]bool{}
	for _, w := range workers {
		isWorker[w] = true
	}
	p.runner = func(ip, command string, _ time.Duration) (string, error) {
		if !strings.Contains(command, "kubeadm reset") {
			return "", nil // the key revocation
		}
		if isWorker[ip] {
			started <- struct{}{}
			<-release // every worker must be in its reset at once
		}
		mu.Lock()
		resets = append(resets, ip)
		mu.Unlock()
		if ip == "192.0.2.12" || ip == "192.0.2.2" {
			return "timed out", fmt.Errorf("ssh %s: command timed out after 10m0s", ip)
		}
		return "", nil
	}

	done := make(chan error, 1)
	go func() { done <- p.DeleteCluster(context.Background(), "custom-adhar") }()
	for range workers {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the workers are reset one after another: three hung resets cost thirty minutes")
		}
	}
	close(release)
	var got error
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteCluster did not return")
	}

	if got == nil {
		t.Fatal("two hosts were not reset and the teardown reported the cluster removed from its hosts")
	}
	named := map[string]bool{}
	for _, word := range strings.FieldsFunc(got.Error(), func(r rune) bool { return r == ' ' || r == ',' || r == ':' }) {
		named[word] = true
	}
	for _, ip := range []string{"192.0.2.12", "192.0.2.2"} {
		if !named[ip] {
			t.Errorf("the error does not name %s: %v", ip, got)
		}
	}
	for _, ip := range []string{"192.0.2.11", "192.0.2.13", "192.0.2.1", "192.0.2.3"} {
		if named[ip] {
			t.Errorf("the error names %s, which was reset: %v", ip, got)
		}
	}
	if len(resets) != 6 {
		t.Fatalf("a failed host stopped the teardown: reset %v", resets)
	}
	if masters := resets[3:]; strings.Join(masters, ",") != "192.0.2.3,192.0.2.2,192.0.2.1" {
		t.Errorf("control planes must leave after every worker, youngest first, the first last; got %v", masters)
	}

	// All reset: nothing to report.
	p.runner = func(string, string, time.Duration) (string, error) { return "", nil }
	if err := p.DeleteCluster(context.Background(), "custom-adhar"); err != nil {
		t.Errorf("a clean teardown failed: %v", err)
	}
}
