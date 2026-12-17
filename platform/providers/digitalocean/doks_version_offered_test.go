package digitalocean

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/digitalocean/godo"

	"adhar-io/adhar/platform/types"
)

// DOKS used to build its NEWEST version when asked for one it does not offer,
// so a cluster asked for 1.38 quietly came up on 1.37. A minor it does not
// offer is now refused, naming the newest it does; an offered minor at another
// patch takes that minor's newest slug.
func TestDOKSVersionResolution(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v2/kubernetes/options" {
			_, _ = io.WriteString(w, `{"options":{"versions":[{"slug":"1.37.2-do.1","kubernetes_version":"1.37.2"},{"slug":"1.36.6-do.0","kubernetes_version":"1.36.6"}]}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := godo.NewFromToken("test")
	client.BaseURL, _ = url.Parse(srv.URL + "/")
	p := &Provider{client: client, config: &Config{Region: "blr1"}, clusters: map[string]*types.Cluster{}}

	for _, tc := range []struct {
		requested, want string
		wantErr         bool
	}{
		{"", "1.37.2-do.1", false},
		{"1.37.2", "1.37.2-do.1", false},
		{"v1.37.0", "1.37.2-do.1", false}, // offered minor, other patch
		{"v1.36.0", "1.36.6-do.0", false},
		{"v1.38.0", "", true},
	} {
		got, err := p.resolveDOKSVersion(t.Context(), tc.requested)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%q: got %q, %v; want %q (err=%v)", tc.requested, got, err, tc.want, tc.wantErr)
		}
		if err != nil && (!strings.Contains(err.Error(), "DOKS does not offer Kubernetes 1.38") || !strings.Contains(err.Error(), "1.37")) {
			t.Errorf("refusal %q does not name the newest offered version", err)
		}
	}
}
