package kind

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"
)

// NodeVersion normalises the Kubernetes version a Kind cluster boots into the
// tag of the `kindest/node` image Kind will run:
//
//   - "" → globals.DefaultKubernetesVersion;
//   - "1.38.0" → "v1.38.0": the image tags carry the "v", while the kubeadm
//     and managed paths accept a version without one;
//   - a digest-pinned tag ("v1.37.0@sha256:…") is kept as written.
//
// Anything that is not vMAJOR.MINOR.PATCH[-pre] is refused: no such tag exists.
func NodeVersion(requested string) (string, error) {
	v := strings.TrimSpace(requested)
	if v == "" {
		v = globals.DefaultKubernetesVersion
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	tag, _, _ := strings.Cut(v, "@")
	if _, ok := parseNodeVersion(tag); !ok {
		return "", fmt.Errorf("Kind runs the kindest/node image tagged with a Kubernetes version like %s, and %q is not one",
			globals.DefaultKubernetesVersion, requested)
	}
	return v, nil
}

// EnsureNodeImage is NodeVersion plus a guarantee that `kindest/node:<version>`
// can run, settled BEFORE a Kind cluster is created.
//
// The image counts as available when the container runtime already holds it
// (pulled earlier, or built here or with `kind build node-image`) or Docker
// Hub lists the tag. A digest-pinned reference is taken as written. When
// Docker Hub cannot be asked (offline, rate-limited) the version is let
// through: the check acts only on what it KNOWS is missing.
//
// A tag Docker Hub does not list is BUILT locally from the Kubernetes release
// (buildNodeImage), never swapped for another version: the platform runs the
// Kubernetes it was asked for — v1.38 by default — on Kind as on every cloud.
// Kind publishes node images weeks after a Kubernetes release, and until
// 2026-12-31 this refused the default and `adhar up` quietly created the
// cluster on the newest published image, v1.37.0, instead.
func EnsureNodeImage(ctx context.Context, requested string) (string, error) {
	v, err := NodeVersion(requested)
	if err != nil {
		return "", err
	}
	if strings.Contains(v, "@") {
		return v, nil
	}
	if localNodeImage(ctx, nodeImageRepo+":"+v) {
		return v, nil
	}
	published, err := nodeImages.Published(ctx, v)
	if err != nil || published {
		return v, nil
	}
	ref := nodeImageRepo + ":" + v
	// Kind's builder runs `docker` and commits the image into DOCKER's store,
	// whatever engine the cluster runs on. On Podman or nerdctl Kind then looks
	// in its own store, finds nothing, and asks Docker Hub for a tag that does not
	// exist — the E2E Podman job's failure on v0.1.108 (2026-12-31). So: build in
	// Docker unless Docker already has it, then hand the image to the engine Kind
	// actually uses.
	if !dockerHasImage(ctx, ref) {
		logger.Infof("Kind publishes no %s node image yet; building it once from the Kubernetes %s release (a few minutes, kept for every later run)",
			ref, v)
		if berr := buildNodeImage(ctx, v); berr != nil {
			return "", buildNodeImageError(v, berr)
		}
	}
	if engine := kindEngine(); engine != "docker" {
		if lerr := loadNodeImage(ctx, engine, ref); lerr != nil {
			return "", fmt.Errorf("built %s in Docker, but could not load it into %s, which Kind runs on: %w. "+
				"Load it by hand with `docker save %s | %s load`", ref, engine, lerr, ref, engine)
		}
	}
	return v, nil
}

const nodeImageRepo = "kindest/node"

// nodeImageCatalog answers what kindest/node tags are published.
type nodeImageCatalog interface {
	Published(ctx context.Context, tag string) (bool, error)
}

// nodeImages and localNodeImage are variables so tests never reach Docker Hub
// or a container runtime.
var (
	nodeImages     nodeImageCatalog = dockerHubNodeImages{base: "https://hub.docker.com", client: &http.Client{Timeout: 10 * time.Second}}
	localNodeImage                  = runtimeHasImage
	dockerHasImage                  = func(ctx context.Context, ref string) bool { return engineHasImage(ctx, "docker", ref) }
	loadNodeImage                   = loadFromDocker
	kindEngine                      = detectKindEngine
)

// detectKindEngine names the container engine Kind will run the cluster on: the
// one KIND_EXPERIMENTAL_PROVIDER names (as utils.DetectKindNodeProvider reads
// it), otherwise the first of docker, podman, nerdctl on PATH, which is the
// order Kind's own detection prefers.
func detectKindEngine() string {
	if p := strings.TrimSpace(os.Getenv("KIND_EXPERIMENTAL_PROVIDER")); p != "" {
		return p
	}
	for _, rt := range []string{"docker", "podman", "nerdctl"} {
		if _, err := exec.LookPath(rt); err == nil {
			return rt
		}
	}
	return "docker"
}

func engineHasImage(ctx context.Context, engine, ref string) bool {
	bin, err := exec.LookPath(engine)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, bin, "image", "inspect", ref).Run() == nil
}

// loadFromDocker streams `docker save <ref>` into `<engine> load`.
func loadFromDocker(ctx context.Context, engine, ref string) error {
	bin, err := exec.LookPath(engine)
	if err != nil {
		return err
	}
	save := exec.CommandContext(ctx, "docker", "save", ref)
	load := exec.CommandContext(ctx, bin, "load")
	pipe, err := save.StdoutPipe()
	if err != nil {
		return err
	}
	load.Stdin = pipe
	var loadOut strings.Builder
	load.Stdout, load.Stderr = &loadOut, &loadOut
	if err := save.Start(); err != nil {
		return fmt.Errorf("docker save: %w", err)
	}
	lerr := load.Run()
	serr := save.Wait()
	if serr != nil {
		return fmt.Errorf("docker save: %w", serr)
	}
	if lerr != nil {
		return fmt.Errorf("%s load: %w: %s", engine, lerr, strings.TrimSpace(loadOut.String()))
	}
	return nil
}

// dockerHubNodeImages reads kindest/node's tags from the Docker Hub API.
type dockerHubNodeImages struct {
	base   string
	client *http.Client
}

func (d dockerHubNodeImages) Published(ctx context.Context, tag string) (bool, error) {
	u := d.base + "/v2/repositories/" + nodeImageRepo + "/tags/" + url.PathEscape(tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("docker hub answered %s for %s:%s", resp.Status, nodeImageRepo, tag)
	}
}

// runtimeHasImage reports whether the local container runtime (the one Kind
// uses: KIND_EXPERIMENTAL_PROVIDER, else docker, podman, nerdctl) already
// holds the image.
func runtimeHasImage(ctx context.Context, ref string) bool {
	runtimes := []string{"docker", "podman", "nerdctl"}
	if p := strings.TrimSpace(os.Getenv("KIND_EXPERIMENTAL_PROVIDER")); p != "" {
		runtimes = []string{p}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, rt := range runtimes {
		bin, err := exec.LookPath(rt)
		if err != nil {
			continue
		}
		if exec.CommandContext(ctx, bin, "image", "inspect", ref).Run() == nil {
			return true
		}
	}
	return false
}

// parseNodeVersion parses "vMAJOR.MINOR.PATCH[-pre]" into its three numbers.
func parseNodeVersion(tag string) ([3]int, bool) {
	var out [3]int
	if !strings.HasPrefix(tag, "v") {
		return out, false
	}
	core, _, _ := strings.Cut(strings.TrimPrefix(tag, "v"), "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func compareNodeVersions(a, b [3]int) int {
	for i := range a {
		switch {
		case a[i] > b[i]:
			return 1
		case a[i] < b[i]:
			return -1
		}
	}
	return 0
}
