package digitalocean

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/digitalocean/godo"

	"adhar-io/adhar/platform/types"
)

// fakeVPCAPI serves the account's VPCs, the members of each, and records every
// create and delete.
type fakeVPCAPI struct {
	mu      sync.Mutex
	vpcs    string            // JSON array for GET /v2/vpcs
	members map[string]string // vpc id → JSON array of members
	calls   []string
}

func (f *fakeVPCAPI) serve(t *testing.T) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/vpcs":
			_, _ = io.WriteString(w, `{"vpcs":`+f.vpcs+`,"links":{},"meta":{"total":1}}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/members"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/vpcs/"), "/members")
			m := f.members[id]
			if m == "" {
				m = "[]"
			}
			_, _ = io.WriteString(w, `{"members":`+m+`,"links":{},"meta":{"total":0}}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v2/vpcs/"):
			f.calls = append(f.calls, "DELETE "+strings.TrimPrefix(r.URL.Path, "/v2/vpcs/"))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/vpcs":
			var req godo.VPCCreateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.calls = append(f.calls, "CREATE "+req.Name+" "+req.RegionSlug)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"vpc":{"id":"new-vpc","name":"`+req.Name+`","region":"`+req.RegionSlug+`"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client := godo.NewFromToken("test")
	client.BaseURL, _ = url.Parse(srv.URL + "/")
	return &Provider{client: client, config: &Config{Region: "sgp1", VPCCIDR: "10.3.0.0/16"}, clusters: map[string]*types.Cluster{}}
}

// The 2026-12-17 run: blr1 left an empty adhar-adhar-vpc behind, and the re-run
// in sgp1 was refused because VPC names are unique per account.
func TestAnEmptySameNamedVPCInAnotherRegionIsReplaced(t *testing.T) {
	f := &fakeVPCAPI{vpcs: `[{"id":"old-vpc","name":"adhar-adhar-vpc","region":"blr1"},{"id":"other","name":"someone-else","region":"blr1"}]`}
	p := f.serve(t)
	id, err := p.ensureComputeVPC(t.Context(), "adhar")
	if err != nil || id != "new-vpc" {
		t.Fatalf("got %q, %v", id, err)
	}
	if got := strings.Join(f.calls, "; "); got != "DELETE old-vpc; CREATE adhar-adhar-vpc sgp1" {
		t.Errorf("calls = %s", got)
	}
}

func TestASameNamedVPCInUseElsewhereIsNeverTouched(t *testing.T) {
	f := &fakeVPCAPI{
		vpcs:    `[{"id":"old-vpc","name":"adhar-adhar-vpc","region":"blr1"}]`,
		members: map[string]string{"old-vpc": `[{"urn":"do:droplet:1","name":"adhar-cp-0"}]`},
	}
	p := f.serve(t)
	_, err := p.ensureComputeVPC(t.Context(), "adhar")
	if err == nil || !strings.Contains(err.Error(), "already exists in blr1 and is in use (adhar-cp-0)") ||
		!strings.Contains(err.Error(), "another name") {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("a VPC a cluster still uses must not be deleted, nor a duplicate attempted: %v", f.calls)
	}
}

func TestASameRegionVPCIsReused(t *testing.T) {
	f := &fakeVPCAPI{vpcs: `[{"id":"here","name":"adhar-adhar-vpc","region":"sgp1"}]`}
	p := f.serve(t)
	if id, err := p.ensureComputeVPC(t.Context(), "adhar"); err != nil || id != "here" || len(f.calls) != 0 {
		t.Errorf("got %q, %v, calls %v", id, err, f.calls)
	}
}

func TestStaleVPCVerdictNamesAtMostFiveMembers(t *testing.T) {
	var ms []*godo.VPCMember
	for _, n := range []string{"g", "f", "e", "d", "c", "b", "a"} {
		ms = append(ms, &godo.VPCMember{Name: n})
	}
	ms = append(ms, &godo.VPCMember{URN: "do:loadbalancer:x"})
	v := staleVPCVerdict(&godo.VPC{Name: "adhar-adhar-vpc", RegionSlug: "blr1"}, "sgp1", ms)
	if !strings.Contains(v, "(a, b, c, d, do:loadbalancer:x, +3 more)") || !strings.Contains(v, "built in sgp1") {
		t.Errorf("%s", v)
	}
	if staleVPCVerdict(&godo.VPC{}, "sgp1", nil) != "" {
		t.Error("no members = may be replaced")
	}
}
