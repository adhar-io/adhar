package civo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/civo/civogo"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func stubControlPlaneVersion(t *testing.T, v string, err error) *[]string {
	t.Helper()
	var asked []string
	old := controlPlaneVersion
	controlPlaneVersion = func(_ ssh.Signer, _ string, ip string) (string, error) {
		asked = append(asked, ip)
		return v, err
	}
	t.Cleanup(func() { controlPlaneVersion = old })
	return &asked
}

// A compute cluster's version is what its control plane runs, asked of the
// master — never blank because Civo's instances do not carry it, and never the
// version it was created at once it has been upgraded.
func TestAComputeClusterReportsTheVersionItsControlPlaneRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := provider.EnsureClusterSSHKey("adhar"); err != nil {
		t.Fatal(err)
	}
	asked := stubControlPlaneVersion(t, "v1.37.4", nil)
	instances := []civogo.Instance{
		{Hostname: "adhar-workers-0", PublicIP: "203.0.113.2", Tags: []string{computeClusterTag("adhar")}},
		{Hostname: "adhar-cp-0", PublicIP: "203.0.113.1", Tags: []string{computeClusterTag("adhar"), computeMasterTag}},
	}
	if got := computeClusterVersion("adhar", instances); got != "v1.37.4" {
		t.Errorf("version = %q, want the control plane's v1.37.4", got)
	}
	if len(*asked) != 1 || (*asked)[0] != "203.0.113.1" {
		t.Errorf("asked %v, want only the master 203.0.113.1", *asked)
	}
}

// GetCluster carries that version: it is what `adhar cluster status` and
// `adhar cluster list` show.
func TestGetClusterShowsTheComputeControlPlaneVersion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := provider.EnsureClusterSSHKey("adhar"); err != nil {
		t.Fatal(err)
	}
	stubControlPlaneVersion(t, "v1.37.4", nil)
	tag := computeClusterTag("adhar")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v2/instances" {
			_, _ = w.Write([]byte(`{"page":1,"per_page":100,"pages":1,"items":[{"id":"i-1","hostname":"adhar-cp-0","status":"ACTIVE","public_ip":"203.0.113.1","tags":["` + tag + `","` + computeMasterTag + `"]}]}`))
			return
		}
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	client, err := civogo.NewClientForTestingWithServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{client: client, config: &Config{Region: "mum1", ClusterMode: "compute"}, clusters: map[string]*types.Cluster{}}
	c, err := p.GetCluster(context.Background(), tag)
	if err != nil {
		t.Fatal(err)
	}
	if c.Version != "v1.37.4" {
		t.Errorf("GetCluster version = %q, want v1.37.4", c.Version)
	}
}

// Unknown stays unknown: no key on this machine, or a master that does not
// answer, gives an empty version rather than a guess.
func TestAComputeClusterVersionIsBlankRatherThanGuessed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	master := []civogo.Instance{{Hostname: "adhar-cp-0", PublicIP: "203.0.113.1", Tags: []string{computeMasterTag}}}

	asked := stubControlPlaneVersion(t, "v1.37.4", nil)
	if got := computeClusterVersion("adhar", master); got != "" || len(*asked) != 0 {
		t.Errorf("with no SSH key: version %q after asking %v; want blank without asking", got, *asked)
	}

	if _, _, err := provider.EnsureClusterSSHKey("adhar"); err != nil {
		t.Fatal(err)
	}
	stubControlPlaneVersion(t, "", errors.New("connection refused"))
	if got := computeClusterVersion("adhar", master); got != "" {
		t.Errorf("master unreachable: version %q, want blank", got)
	}
}

// The provider keeps no files of its own. It once wrote a world-readable
// cluster cache to /tmp that nothing ever read, and a second copy of every
// managed kubeconfig to ~/.kube that `adhar down` never removed; the CLI
// stores the one kubeconfig under ~/.adhar/clusters/<name>/.
func TestTheCivoProviderWritesNoFilesOfItsOwn(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	writes := regexp.MustCompile(`os\.(WriteFile|Create|OpenFile)\(|"/tmp/|"\.kube"\s*[,)]`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if writes.MatchString(line) {
				t.Errorf("%s:%d writes a file of its own: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}
