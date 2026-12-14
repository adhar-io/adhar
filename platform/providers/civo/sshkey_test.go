package civo

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/civo/civogo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
)

// A registered key of the right NAME but another key body is a leftover from
// an earlier cluster: reusing it builds instances nobody can SSH into.
func TestTheRegisteredSSHKeyIsReusedOnlyWhenItIsTheLocalKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const cluster = "adhar-keys"
	_, localPub, err := provider.EnsureClusterSSHKey(cluster)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	stale, _ := ssh.NewPublicKey(otherPub)
	staleLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(stale)))

	for _, tc := range []struct {
		name       string
		registered string
		wantCalls  []string
	}{
		{"same key", strings.TrimSpace(localPub), nil},
		{"stale key", staleLine, []string{"DELETE /v2/sshkeys/k-1", "POST /v2/sshkeys"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/v2/sshkeys" {
					_, _ = w.Write([]byte(`[{"id":"k-1","name":"adhar-` + cluster + `","public_key":"` + tc.registered + `"}]`))
					return
				}
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"result":"success","id":"k-2"}`))
			}))
			defer srv.Close()
			client, err := civogo.NewClientForTestingWithServer(srv)
			if err != nil {
				t.Fatal(err)
			}
			p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "compute"}}
			id, _, err := p.ensureComputeSSHKey(cluster)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(calls, ",") != strings.Join(tc.wantCalls, ",") {
				t.Errorf("calls %v, want %v", calls, tc.wantCalls)
			}
			if tc.wantCalls == nil && id != "k-1" {
				t.Errorf("the matching registered key was not reused (id %s)", id)
			}
		})
	}
}

func TestCivoSSHKeyMatchesByFingerprintWhenTheBodyIsAbsent(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	k, _ := ssh.NewPublicKey(pub)
	if !civoSSHKeyMatches(civogo.SSHKey{Fingerprint: ssh.FingerprintLegacyMD5(k)}, k) {
		t.Error("an MD5 fingerprint of the local key must match")
	}
	if !civoSSHKeyMatches(civogo.SSHKey{Fingerprint: ssh.FingerprintSHA256(k)}, k) {
		t.Error("a SHA256 fingerprint of the local key must match")
	}
	if civoSSHKeyMatches(civogo.SSHKey{}, k) {
		t.Error("a key with neither body nor fingerprint cannot be shown to match")
	}
}
