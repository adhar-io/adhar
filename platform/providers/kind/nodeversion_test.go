package kind

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/types"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/clientcmd"
	kindcluster "sigs.k8s.io/kind/pkg/cluster"
)

// fakeCatalog serves a fixed set of published tags.
type fakeCatalog struct {
	tags  map[string]bool
	err   error
	asked []string
}

func (f *fakeCatalog) Published(_ context.Context, tag string) (bool, error) {
	f.asked = append(f.asked, tag)
	if f.err != nil {
		return false, f.err
	}
	return f.tags[tag], nil
}

// stubNodeImages swaps the catalog, the local-image probe and the builder for
// the test. built records every version the builder was asked for; buildErr is
// what it returns.
func stubNodeImages(t *testing.T, c *fakeCatalog, local bool) {
	t.Helper()
	stubNodeImageBuild(t, c, local, nil)
}

func stubNodeImageBuild(t *testing.T, c *fakeCatalog, local bool, buildErr error) *[]string {
	t.Helper()
	prevC, prevL, prevB := nodeImages, localNodeImage, buildNodeImage
	prevD, prevLoad, prevE := dockerHasImage, loadNodeImage, kindEngine
	nodeImages = c
	localNodeImage = func(context.Context, string) bool { return local }
	dockerHasImage = func(context.Context, string) bool { return local }
	kindEngine = func() string { return "docker" }
	loadNodeImage = func(_ context.Context, engine, ref string) error {
		t.Errorf("loaded %s into %s on a Docker engine", ref, engine)
		return nil
	}
	var built []string
	buildNodeImage = func(_ context.Context, v string) error {
		built = append(built, v)
		return buildErr
	}
	t.Cleanup(func() {
		nodeImages, localNodeImage, buildNodeImage = prevC, prevL, prevB
		dockerHasImage, loadNodeImage, kindEngine = prevD, prevLoad, prevE
	})
	return &built
}

// On Podman (or nerdctl) Kind looks in ITS store, while Kind's builder commits
// into Docker's: the image must be built (or found) in Docker and then loaded
// into the engine Kind runs on. Without that the E2E Podman job failed on
// v0.1.108: the build succeeded and Kind then tried to pull an unpublished tag.
func TestEnsureNodeImageHandsTheImageToTheEngineKindRunsOn(t *testing.T) {
	c := &fakeCatalog{tags: map[string]bool{}}
	for _, tc := range []struct {
		name         string
		engine       string
		inDocker     bool
		wantBuilt    int
		wantLoadedTo string
	}{
		{"podman, nothing anywhere: build, then load", "podman", false, 1, "podman"},
		{"podman, already built in docker: load only", "podman", true, 0, "podman"},
		{"nerdctl: load into nerdctl", "nerdctl", false, 1, "nerdctl"},
		{"docker: build, no load", "docker", false, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			built := stubNodeImageBuild(t, c, false, nil)
			dockerHasImage = func(context.Context, string) bool { return tc.inDocker }
			kindEngine = func() string { return tc.engine }
			var loadedTo, loadedRef string
			loadNodeImage = func(_ context.Context, engine, ref string) error {
				loadedTo, loadedRef = engine, ref
				return nil
			}
			v, err := EnsureNodeImage(t.Context(), "v1.38.0")
			if err != nil || v != "v1.38.0" {
				t.Fatalf("EnsureNodeImage = %q, %v", v, err)
			}
			if len(*built) != tc.wantBuilt {
				t.Errorf("built %v, want %d build(s)", *built, tc.wantBuilt)
			}
			if loadedTo != tc.wantLoadedTo {
				t.Errorf("loaded into %q, want %q", loadedTo, tc.wantLoadedTo)
			}
			if tc.wantLoadedTo != "" && loadedRef != "kindest/node:v1.38.0" {
				t.Errorf("loaded %q", loadedRef)
			}
		})
	}
	t.Run("a failed load is a refusal that says how to load it", func(t *testing.T) {
		stubNodeImageBuild(t, c, false, nil)
		kindEngine = func() string { return "podman" }
		loadNodeImage = func(context.Context, string, string) error { return errors.New("no space") }
		_, err := EnsureNodeImage(t.Context(), "v1.38.0")
		if err == nil || !strings.Contains(err.Error(), "docker save kindest/node:v1.38.0 | podman load") {
			t.Fatalf("err = %v", err)
		}
	})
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

// The platform runs Kubernetes v1.38 everywhere, and Kind had no v1.38 node
// image (2026-12-31). An unpublished image is BUILT from the Kubernetes
// release, for that exact version, and never swapped for another.
func TestEnsureNodeImageBuildsAnUnpublishedImage(t *testing.T) {
	built := stubNodeImageBuild(t, &fakeCatalog{tags: map[string]bool{"v1.37.0": true}}, false, nil)
	v, err := EnsureNodeImage(t.Context(), "1.38.0")
	if err != nil || v != "v1.38.0" {
		t.Fatalf("got %q, %v; want v1.38.0, built", v, err)
	}
	if len(*built) != 1 || (*built)[0] != "v1.38.0" {
		t.Errorf("built %v; want exactly v1.38.0", *built)
	}
}

// A build that fails is a refusal that says why and how to build by hand,
// and suggests no other Kubernetes version.
func TestEnsureNodeImageRefusesWhenTheBuildFails(t *testing.T) {
	stubNodeImageBuild(t, &fakeCatalog{tags: map[string]bool{"v1.37.0": true}}, false, errors.New("dl.k8s.io unreachable"))
	_, err := EnsureNodeImage(t.Context(), "v1.38.0")
	if err == nil {
		t.Fatal("a failed build was accepted")
	}
	for _, want := range []string{"kindest/node:v1.38.0", "dl.k8s.io unreachable", "kind build node-image --type release v1.38.0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "v1.37") {
		t.Errorf("refusal %q suggests another Kubernetes version", err)
	}
}

func TestEnsureNodeImageAcceptsWhatCanRun(t *testing.T) {
	t.Run("published", func(t *testing.T) {
		built := stubNodeImageBuild(t, &fakeCatalog{tags: map[string]bool{"v1.38.0": true}}, false, nil)
		if v, err := EnsureNodeImage(t.Context(), "1.38.0"); err != nil || v != "v1.38.0" {
			t.Fatalf("got %q, %v", v, err)
		}
		if len(*built) != 0 {
			t.Errorf("built %v although Kind publishes it", *built)
		}
	})
	t.Run("already in the local runtime", func(t *testing.T) {
		c := &fakeCatalog{tags: map[string]bool{}}
		built := stubNodeImageBuild(t, c, true, nil)
		if v, err := EnsureNodeImage(t.Context(), "v1.38.0"); err != nil || v != "v1.38.0" {
			t.Fatalf("got %q, %v", v, err)
		}
		if len(c.asked) != 0 || len(*built) != 0 {
			t.Errorf("asked Docker Hub %v / built %v for an image the runtime holds (built once already)", c.asked, *built)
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
		built := stubNodeImageBuild(t, &fakeCatalog{err: errors.New("offline")}, false, nil)
		if v, err := EnsureNodeImage(t.Context(), "v1.38.0"); err != nil || v != "v1.38.0" {
			t.Fatalf("an unanswerable check refused the version: %q, %v", v, err)
		}
		if len(*built) != 0 {
			t.Errorf("built %v on an unanswered question; only a KNOWN-missing image is built", *built)
		}
	})
}

// Every way into creating a Kind cluster runs the check: Provider.CreateCluster
// (`adhar up -f` with a kind environment, `adhar cluster create`) is exercised
// directly; Cluster.Reconcile (the local `adhar up`) cannot be without a
// container runtime and a real create, so the order of its calls is read from
// the source: the check must come before the first thing creation does.
func TestKindEntryPointsSettleTheNodeImageFirst(t *testing.T) {
	stubNodeImageBuild(t, &fakeCatalog{tags: map[string]bool{}}, false, errors.New("no docker"))
	p := &Provider{}
	if _, err := p.CreateCluster(t.Context(), &types.ClusterSpec{Provider: "kind", Version: "v1.38.0"}); err == nil || !strings.Contains(err.Error(), "building it from the Kubernetes v1.38.0 release failed") {
		t.Errorf("Provider.CreateCluster went ahead without a node image it could run: %v", err)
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
}

// The real build, through the vendored Kind library: opt-in, because it
// downloads the Kubernetes release (~500 MB) and needs Docker.
//
//	ADHAR_KIND_BUILD_TEST=v1.38.0 go test ./platform/providers/kind/ -run TestBuildNodeImageLive -v -timeout 30m
func TestBuildNodeImageLive(t *testing.T) {
	v := os.Getenv("ADHAR_KIND_BUILD_TEST")
	if v == "" {
		t.Skip("set ADHAR_KIND_BUILD_TEST=<version> to build a real node image")
	}
	if err := buildNodeImage(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	if !runtimeHasImage(t.Context(), nodeImageRepo+":"+v) {
		t.Fatalf("the build reported success and Docker holds no %s:%s", nodeImageRepo, v)
	}
}

// Boots a real cluster on the node image through the vendored Kind library
// (what Provider.CreateCluster and the local `adhar up` use) and reads the API
// server's version back, then deletes it. Opt-in; needs Docker and the image
// (TestBuildNodeImageLive builds it).
//
//	ADHAR_KIND_BOOT_TEST=v1.38.0 go test ./platform/providers/kind/ -run TestNodeImageBootsLive -v -timeout 20m
func TestNodeImageBootsLive(t *testing.T) {
	v := os.Getenv("ADHAR_KIND_BOOT_TEST")
	if v == "" {
		t.Skip("set ADHAR_KIND_BOOT_TEST=<version> to boot a throwaway Kind cluster")
	}
	kp, err := kindLibraryProvider()
	if err != nil {
		t.Fatal(err)
	}
	name := "adhar-boot-probe"
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	t.Cleanup(func() { _ = kp.Delete(name, kubeconfig) })
	if err := kp.Create(name,
		kindcluster.CreateWithNodeImage(nodeImageRepo+":"+v),
		kindcluster.CreateWithKubeconfigPath(kubeconfig),
		kindcluster.CreateWithWaitForReady(3*time.Minute)); err != nil {
		t.Fatalf("creating a Kind cluster on %s:%s: %v", nodeImageRepo, v, err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	info, err := dc.ServerVersion()
	if err != nil {
		t.Fatal(err)
	}
	if info.GitVersion != v {
		t.Errorf("the API server is %s; want %s", info.GitVersion, v)
	}
	t.Logf("Kind cluster on %s:%s serves Kubernetes %s", nodeImageRepo, v, info.GitVersion)
}
