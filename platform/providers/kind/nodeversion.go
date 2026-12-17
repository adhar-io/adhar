package kind

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"adhar-io/adhar/globals"

	kinddefaults "sigs.k8s.io/kind/pkg/apis/config/defaults"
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

// EnsureNodeImage is NodeVersion plus a check that `kindest/node:<version>`
// can actually be pulled, run BEFORE a Kind cluster is created.
//
// Kind publishes node images some time after a Kubernetes release: on
// 2026-12-17 Kubernetes v1.38.0 was out (and the platform default) while the
// newest kindest/node was v1.37.0. Without this check `adhar up` started the
// registry caches and the certificate trust and then failed inside
// `kind create cluster` on an image pull. It now fails first, naming the
// newest image that IS published.
//
// The image counts as available when the container runtime already holds it
// (pulled earlier, or built with `kind build node-image`) or Docker Hub lists
// the tag. A digest-pinned reference is taken as written. When Docker Hub
// cannot be asked (offline, rate-limited) the version is let through, exactly
// as before: the check refuses only what it KNOWS is missing.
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
	newest := newestPublishedNodeVersion(ctx)
	return "", fmt.Errorf("Kind cannot run Kubernetes %[1]s yet: the %[2]s:%[1]s node image is not published "+
		"(Kind publishes node images some time after a Kubernetes release). "+
		"Pass --kube-version %[3]s to run the newest published node image, or pin kubeVersion: %[3]s for the environment",
		v, nodeImageRepo, newest)
}

const nodeImageRepo = "kindest/node"

// NewestPublishedNodeVersion is the newest released kindest/node tag: what
// `adhar up` creates a Kind cluster on when the platform's DEFAULT Kubernetes
// version has no node image yet (cmd/up localKindVersion).
func NewestPublishedNodeVersion(ctx context.Context) string { return newestPublishedNodeVersion(ctx) }

// newestPublishedNodeVersion is the newest released kindest/node tag Docker
// Hub lists, or — when it cannot be asked — the node image of the vendored
// Kind release, which is published by construction.
func newestPublishedNodeVersion(ctx context.Context) string {
	if v, err := nodeImages.Newest(ctx); err == nil && v != "" {
		return v
	}
	return vendoredKindNodeVersion()
}

// vendoredKindNodeVersion is the tag of sigs.k8s.io/kind's default node image.
func vendoredKindNodeVersion() string {
	ref := strings.TrimPrefix(kinddefaults.Image, nodeImageRepo+":")
	tag, _, _ := strings.Cut(ref, "@")
	return tag
}

// nodeImageCatalog answers what kindest/node tags are published.
type nodeImageCatalog interface {
	Published(ctx context.Context, tag string) (bool, error)
	Newest(ctx context.Context) (string, error)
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

func (d dockerHubNodeImages) Newest(ctx context.Context) (string, error) {
	u := d.base + "/v2/repositories/" + nodeImageRepo + "/tags?page_size=100&ordering=last_updated"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("docker hub answered %s listing %s tags", resp.Status, nodeImageRepo)
	}
	var page struct {
		Results []struct {
			Name string `json:"name"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return "", err
	}
	best, bestV := "", [3]int{}
	for _, r := range page.Results {
		if strings.Contains(r.Name, "-") { // a pre-release is never the suggestion
			continue
		}
		if v, ok := parseNodeVersion(r.Name); ok && (best == "" || compareNodeVersions(v, bestV) > 0) {
			best, bestV = r.Name, v
		}
	}
	if best == "" {
		return "", fmt.Errorf("docker hub lists no released %s tag", nodeImageRepo)
	}
	return best, nil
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
