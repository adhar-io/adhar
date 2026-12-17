package kind

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/types"
)

// fakeCatalog serves a fixed set of published tags.
type fakeCatalog struct {
	tags   map[string]bool
	newest string
	err    error
	asked  []string
}

func (f *fakeCatalog) Published(_ context.Context, tag string) (bool, error) {
	f.asked = append(f.asked, tag)
	if f.err != nil {
		return false, f.err
	}
	return f.tags[tag], nil
}

func (f *fakeCatalog) Newest(context.Context) (string, error) {
	if f.err != nil || f.newest == "" {
		return "", errors.New("cannot list")
	}
	return f.newest, nil
}

// stubNodeImages swaps the catalog and the local-image probe for the test.
func stubNodeImages(t *testing.T, c *fakeCatalog, local bool) {
	t.Helper()
	prevC, prevL := nodeImages, localNodeImage
	nodeImages = c
	localNodeImage = func(context.Context, string) bool { return local }
	t.Cleanup(func() { nodeImages, localNodeImage = prevC, prevL })
}

func TestNodeVersion(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		wantErr  bool
	}{
		{"", globals.DefaultKubernetesVersion, false},
		{"  ", globals.DefaultKubernetesVersion, false},
		{"v1.37.0", "v1.37.0", false},
		{"1.37.0", "v1.37.0", false}, // image tags carry the "v"
		{"v1.38.0-rc.1", "v1.38.0-rc.1", false},
		{"v1.37.0@sha256:abc", "v1.37.0@sha256:abc", false},
		{"1.37", "", true},
		{"latest", "", true},
	} {
		got, err := NodeVersion(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("NodeVersion(%q): err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("NodeVersion(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The default moved to a Kubernetes minor Kind had no node image for yet
// (v1.38.0 on 2026-12-17). Creating a cluster must fail FIRST, saying which
// version does work, not as a pull error inside `kind create cluster`.
func TestEnsureNodeImageRefusesAnUnpublishedImage(t *testing.T) {
	stubNodeImages(t, &fakeCatalog{tags: map[string]bool{"v1.37.0": true}, newest: "v1.37.0"}, false)
	_, err := EnsureNodeImage(t.Context(), "v1.38.0")
	if err == nil {
		t.Fatal("an unpublished kindest/node:v1.38.0 was accepted")
	}
	for _, want := range []string{"kindest/node:v1.38.0", "not published", "--kube-version v1.37.0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err, want)
		}
	}
}

// When Docker Hub cannot list the tags, the suggestion falls back to the
// vendored Kind release's own node image, which exists by construction.
func TestEnsureNodeImageSuggestsTheVendoredImageWhenHubCannotList(t *testing.T) {
	stubNodeImages(t, &fakeCatalog{tags: map[string]bool{}}, false)
	_, err := EnsureNodeImage(t.Context(), "v9.0.0")
	if err == nil || !strings.Contains(err.Error(), "--kube-version "+vendoredKindNodeVersion()) {
		t.Fatalf("refusal %v does not suggest the vendored node image %s", err, vendoredKindNodeVersion())
	}
	if !strings.HasPrefix(vendoredKindNodeVersion(), "v1.") {
		t.Errorf("vendored node image tag %q does not parse", vendoredKindNodeVersion())
	}
}

func TestEnsureNodeImageAcceptsWhatCanRun(t *testing.T) {
	t.Run("published", func(t *testing.T) {
		stubNodeImages(t, &fakeCatalog{tags: map[string]bool{"v1.38.0": true}}, false)
		if v, err := EnsureNodeImage(t.Context(), "1.38.0"); err != nil || v != "v1.38.0" {
			t.Fatalf("got %q, %v", v, err)
		}
	})
	t.Run("already in the local runtime", func(t *testing.T) {
		c := &fakeCatalog{tags: map[string]bool{}}
		stubNodeImages(t, c, true)
		if v, err := EnsureNodeImage(t.Context(), "v1.38.0"); err != nil || v != "v1.38.0" {
			t.Fatalf("got %q, %v", v, err)
		}
		if len(c.asked) != 0 {
			t.Errorf("asked Docker Hub %v for an image the runtime holds", c.asked)
		}
	})
	t.Run("digest pinned", func(t *testing.T) {
		c := &fakeCatalog{tags: map[string]bool{}}
		stubNodeImages(t, c, false)
		if _, err := EnsureNodeImage(t.Context(), "v1.38.0@sha256:abc"); err != nil || len(c.asked) != 0 {
			t.Fatalf("digest-pinned reference: err=%v asked=%v", err, c.asked)
		}
	})
	t.Run("hub unreachable", func(t *testing.T) {
		stubNodeImages(t, &fakeCatalog{err: errors.New("offline")}, false)
		if v, err := EnsureNodeImage(t.Context(), "v1.38.0"); err != nil || v != "v1.38.0" {
			t.Fatalf("an unanswerable check refused the version: %q, %v", v, err)
		}
	})
}

// Every way into creating a Kind cluster runs the check: Provider.CreateCluster
// (`adhar up -f` with a kind environment, `adhar cluster create`) is exercised
// directly; Cluster.Reconcile (the local `adhar up`) cannot be without a
// container runtime and a real create, so the order of its calls is read from
// the source: the check must come before the first thing creation does.
func TestKindEntryPointsRefuseAnUnpublishedNodeImage(t *testing.T) {
	stubNodeImages(t, &fakeCatalog{tags: map[string]bool{}, newest: "v1.37.0"}, false)
	p := &Provider{}
	if _, err := p.CreateCluster(t.Context(), &types.ClusterSpec{Provider: "kind", Version: "v1.38.0"}); err == nil || !strings.Contains(err.Error(), "not published") {
		t.Errorf("Provider.CreateCluster accepted an unpublished image: %v", err)
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "cluster.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Reconcile" || fn.Recv == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					calls = append(calls, fun.Name)
				case *ast.SelectorExpr:
					calls = append(calls, fun.Sel.Name)
				}
			}
			return true
		})
	}
	check, pki := -1, -1
	for i, c := range calls {
		if c == "EnsureNodeImage" && check < 0 {
			check = i
		}
		if c == "ensurePlatformPKI" && pki < 0 {
			pki = i
		}
	}
	if check < 0 || pki < 0 || check > pki {
		t.Errorf("Cluster.Reconcile must call EnsureNodeImage before ensurePlatformPKI (calls: %v)", calls)
	}
}

func TestDockerHubNodeImages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/repositories/kindest/node/tags/v1.37.0":
			_, _ = w.Write([]byte(`{"name":"v1.37.0"}`))
		case "/v2/repositories/kindest/node/tags/v1.38.0":
			http.NotFound(w, r)
		case "/v2/repositories/kindest/node/tags/v1.39.0":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/v2/repositories/kindest/node/tags":
			_, _ = w.Write([]byte(`{"results":[{"name":"v1.36.4"},{"name":"v1.38.0-rc.1"},{"name":"v1.37.0"},{"name":"v1.9.0"},{"name":"junk"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	hub := dockerHubNodeImages{base: srv.URL, client: srv.Client()}

	if ok, err := hub.Published(t.Context(), "v1.37.0"); !ok || err != nil {
		t.Errorf("v1.37.0: %v, %v; want published", ok, err)
	}
	if ok, err := hub.Published(t.Context(), "v1.38.0"); ok || err != nil {
		t.Errorf("v1.38.0: %v, %v; want not published", ok, err)
	}
	if _, err := hub.Published(t.Context(), "v1.39.0"); err == nil {
		t.Error("a 429 was read as an answer; it must be an error so the check lets the version through")
	}
	if v, err := hub.Newest(t.Context()); err != nil || v != "v1.37.0" {
		t.Errorf("Newest = %q, %v; want v1.37.0 (released, highest by number)", v, err)
	}
}
