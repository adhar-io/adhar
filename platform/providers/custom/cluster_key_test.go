package custom

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"

	"golang.org/x/crypto/ssh"
)

func writeOperatorKey(t *testing.T, dir string) (string, ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "operator")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "operator_key")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, _ := ssh.NewSignerFromKey(priv)
	return path, signer.PublicKey()
}

func samePublicKey(a, b ssh.PublicKey) bool { return bytes.Equal(a.Marshal(), b.Marshal()) }

// The node autoscaler runs inside the cluster, where the operator's sshKeyPath
// names nothing. Before 2026-12-15 every scaling decision on a bring-your-own
// cluster failed reading it; the cluster's own key is what it must use there.
func TestTheAutoscalerReachesTheHostsWithTheClusterKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, clusterPub, err := provider.EnsureClusterSSHKey("adhar")
	if err != nil {
		t.Fatal(err)
	}

	inCluster := configFromMap(map[string]interface{}{
		"clusterName": "adhar",
		"config": map[string]interface{}{
			"masterIPs":  []interface{}{"192.0.2.10"},
			"sshUser":    "ubuntu",
			"sshKeyPath": "/Users/someone/.ssh/id_ed25519", // the operator's machine
		},
	})
	if inCluster.ClusterName != "adhar" {
		t.Fatalf("clusterName not read from the provider map: %+v", inCluster)
	}
	p, err := NewProvider(inCluster)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := p.sshSigner()
	if err != nil {
		t.Fatalf("in-cluster signer: %v", err)
	}
	if got := string(ssh.MarshalAuthorizedKey(signer.PublicKey())); got != clusterPub {
		t.Errorf("signer is not the cluster key:\n got %s want %s", got, clusterPub)
	}
}

func TestTheOperatorsKeyWinsWhereItExists(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := provider.EnsureClusterSSHKey("adhar"); err != nil {
		t.Fatal(err)
	}
	path, operatorPub := writeOperatorKey(t, t.TempDir())
	p, err := NewProvider(&Config{MasterIPs: []string{"192.0.2.10"}, SSHUser: "ubuntu", SSHKeyPath: path, ClusterName: "adhar"})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := p.sshSigner()
	if err != nil {
		t.Fatal(err)
	}
	if !samePublicKey(signer.PublicKey(), operatorPub) {
		t.Error("the operator's key must be used when it is readable")
	}
}

// Without a cluster name, or without a cluster key on disk, the error is the
// operator's missing key — never a freshly generated key nobody authorised.
func TestNoClusterKeyIsInventedForAMissingOperatorKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for name, cfg := range map[string]*Config{
		"no cluster name":    {MasterIPs: []string{"192.0.2.10"}, SSHUser: "ubuntu", SSHKeyPath: "/nonexistent/key"},
		"no cluster key yet": {MasterIPs: []string{"192.0.2.10"}, SSHUser: "ubuntu", SSHKeyPath: "/nonexistent/key", ClusterName: "never-created"},
	} {
		p, err := NewProvider(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.sshSigner(); err == nil {
			t.Errorf("%s: expected the missing operator key to be reported", name)
		}
	}
	dir, _ := provider.ClusterStateDir("never-created")
	if _, err := os.Stat(filepath.Join(dir, "id_ed25519")); err == nil {
		t.Error("a cluster key was generated while looking for one")
	}
}

func TestAMalformedClusterKeyIsNeverWrittenIntoAShellCommand(t *testing.T) {
	p := &Provider{config: &Config{MasterIPs: []string{"192.0.2.10"}, SSHUser: "ubuntu"}}
	for _, key := range []string{"", "ssh-ed25519 AAAA' ; rm -rf / ; '", "ssh-ed25519 AAAA\nssh-rsa BBBB"} {
		err := p.authorizeClusterKey("192.0.2.10", key)
		if err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Errorf("authorizeClusterKey(%q) = %v; want it refused before any command is built", key, err)
		}
	}
}

// The scripts that open and close a host to the cluster, run for real: adding
// twice leaves one line, other keys are never touched, and revoking removes
// exactly the cluster's line — including when it is the only one.
func TestTheClusterKeyScriptsEditOnlyTheirOwnLine(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	run := func(script string) {
		t.Helper()
		if out, err := exec.Command(bash, "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s\n%s", err, out, script)
		}
	}
	home := t.TempDir()
	const cluster = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIClusterKey adhar cluster adhar"
	// An operator's own entry for the same key with options is THEIR line: only
	// the exact line the cluster added is ever removed.
	const theirs = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOperatorKey me@laptop\nfrom=\"10.0.0.0/8\" " + cluster
	file := filepath.Join(home, ".ssh", "authorized_keys")
	add, _ := authorizedKeysScript(true, home, "", cluster)
	revoke, _ := authorizedKeysScript(false, home, "", cluster)

	run(add) // no .ssh yet
	if err := os.WriteFile(file, []byte(theirs+"\n"+cluster+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(add)
	run(add)
	if got, _ := os.ReadFile(file); string(got) != theirs+"\n"+cluster+"\n" {
		t.Errorf("after adding twice:\n%s", got)
	}
	run(revoke)
	if got, _ := os.ReadFile(file); string(got) != theirs+"\n" {
		t.Errorf("after revoking:\n%q", got)
	}
	if err := os.WriteFile(file, []byte(cluster+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(revoke)
	if got, _ := os.ReadFile(file); len(got) != 0 {
		t.Errorf("revoking the only line left %q", got)
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Errorf("authorized_keys mode %v after revoking", fi.Mode().Perm())
	}
	run(revoke) // nothing to revoke: still succeeds
	if _, err := os.Stat(file + ".adhar"); err == nil {
		t.Error("the revoke left its temporary file behind")
	}
	bare := t.TempDir() // a host whose user has .ssh but no authorized_keys
	if err := os.MkdirAll(filepath.Join(bare, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	revokeBare, _ := authorizedKeysScript(false, bare, "", cluster)
	run(revokeBare)
	if entries, _ := os.ReadDir(filepath.Join(bare, ".ssh")); len(entries) != 0 {
		t.Errorf("revoking on a host with no authorized_keys wrote %v", entries)
	}
	if _, err := authorizedKeysScript(false, home, "", "ssh-ed25519 AAAA' ; rm -rf / ; '"); err == nil {
		t.Error("revoke accepted a key carrying a quote")
	}
}

// `adhar up` on a cluster that already exists never calls CreateCluster, so a
// cluster built before its key existed was never opened to the autoscaler
// (live, 2026-12-15). The re-run must authorise the key on every listed host,
// and a host that cannot be reached must not fail the run.
func TestARerunOpensEveryHostToTheClusterKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &Config{MasterIPs: []string{"192.0.2.10"}, WorkerIPs: []string{"192.0.2.11", "192.0.2.12"}, SSHUser: "ubuntu", SSHKeyPath: "/unused"}
	p, err := NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	opened := map[string]string{}
	p.runner = func(ip, command string, _ time.Duration) (string, error) {
		if ip == "192.0.2.12" {
			return "", fmt.Errorf("ssh dial %s: no route to host", ip)
		}
		opened[ip] = command
		return "", nil
	}
	if err := p.CompleteExistingCluster(context.Background(), &types.ClusterSpec{ObjectMeta: types.ObjectMeta{Name: "ignored"}}, &types.Cluster{Name: "adhar"}); err != nil {
		t.Fatalf("an unreachable worker failed the re-run: %v", err)
	}
	_, pub, err := provider.EnsureClusterSSHKey("adhar")
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(pub)
	for _, ip := range []string{"192.0.2.10", "192.0.2.11"} {
		if !strings.Contains(opened[ip], key) || !strings.Contains(opened[ip], "authorized_keys") {
			t.Errorf("%s was not opened to the cluster's key (named by the cluster, not the spec): %q", ip, opened[ip])
		}
	}
	if err := p.CompleteExistingCluster(context.Background(), nil, &types.Cluster{Name: "Not A Label"}); err == nil {
		t.Error("a cluster name that is not a DNS label was used to key the cluster")
	}
}
