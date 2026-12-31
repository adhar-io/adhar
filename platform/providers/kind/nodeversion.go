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
	logger.Infof("Kind publishes no %s:%s node image yet; building it once from the Kubernetes %s release (a few minutes, kept for every later run)",
		nodeImageRepo, v, v)
	if berr := buildNodeImage(ctx, v); berr != nil {
		return "", buildNodeImageError(v, berr)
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
)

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
