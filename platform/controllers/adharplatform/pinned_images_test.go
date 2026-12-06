package adharplatform

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

// Every image the stack pins must exist in its registry.
//
// Airbyte chart 1.9.3 runs every image at its appVersion, 2.0.1, and upstream
// never published airbyte/connector-builder-server:2.0.1. On the DigitalOcean
// cluster (2026-11-28) that pod sat in ImagePullBackOff for a day, holding the
// airbyte app Degraded with its sync retrying 1,885 times. A tag is just a
// string to every offline check, so this asks the registries — opt-in, like
// TestPinnedUpstreamRefsStillResolve:
//
//	ADHAR_NET_TESTS=1 go test ./platform/controllers/adharplatform/ -run TestPinnedStackImagesExist
//
// It reads the RENDERED stack (the text Gitea receives) and the embedded
// bootstrap manifests, and checks each distinct reference with a manifest HEAD
// through the registry's anonymous token flow, which does not count against
// Docker Hub's pull limit.
func TestPinnedStackImagesExist(t *testing.T) {
	if os.Getenv("ADHAR_NET_TESTS") != "1" {
		t.Skip("network test; set ADHAR_NET_TESTS=1 to check that every pinned image exists")
	}
	stack, err := filepath.Abs("../../stack")
	if err != nil {
		t.Fatal(err)
	}
	spec := v1alpha1.BuildCustomizationSpec{Protocol: "https", Host: globals.DefaultHostName, Port: "8443"}
	spec.Normalize()
	out, cleanup, err := stageStack(stack, spec, spec.TXTOwnerID())
	if err != nil {
		t.Fatalf("staging stack: %v", err)
	}
	defer cleanup()

	refs := map[string][]string{}
	collect := func(root, label string) {
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() && (info.Name() == "policy-tests" || info.Name() == "tests") {
				return filepath.SkipDir // Kyverno fixtures name images that are meant not to exist
			}
			if info.IsDir() && filepath.ToSlash(p) == filepath.ToSlash(filepath.Join(root, "application", "adhar-templates")) {
				return filepath.SkipDir // a stub of golden-path skeletons, not a package (CLAUDE.md); never deployed
			}
			if info.IsDir() || !(strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")) {
				return nil
			}
			raw, rerr := os.ReadFile(p)
			if rerr != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			for _, ref := range pinnedImageRefs(string(raw)) {
				refs[ref] = append(refs[ref], label+"/"+rel)
			}
			return nil
		})
	}
	collect(filepath.Join(out, "packages"), "stack")
	collect("resources", "resources")
	if len(refs) < 100 {
		t.Fatalf("only %d image references found; the scan is not reading the stack", len(refs))
	}

	names := make([]string, 0, len(refs))
	for r := range refs {
		names = append(names, r)
	}
	sort.Strings(names)

	client := &http.Client{Timeout: 30 * time.Second}
	type verdict struct{ ref, problem string }
	results := make(chan verdict, len(names))
	sem := make(chan struct{}, 12)
	var wg sync.WaitGroup
	for _, ref := range names {
		wg.Add(1)
		go func(ref string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results <- verdict{ref, imageProblem(client, ref)}
		}(ref)
	}
	wg.Wait()
	close(results)

	missing := 0
	for v := range results {
		if v.problem == "" {
			continue
		}
		if why, ok := knownMissingImages[v.ref]; ok {
			t.Logf("KNOWN %s: %s — %s", v.ref, v.problem, why)
			continue
		}
		where := refs[v.ref]
		if len(where) > 3 {
			where = append(where[:3], fmt.Sprintf("… %d more", len(refs[v.ref])-3))
		}
		if strings.HasPrefix(v.problem, "unreachable") {
			t.Logf("SKIP %s: %s (%s)", v.ref, v.problem, strings.Join(where, ", "))
			continue
		}
		missing++
		t.Errorf("%s: %s — pinned in %s", v.ref, v.problem, strings.Join(where, ", "))
	}
	t.Logf("checked %d distinct image references, %d missing", len(names), missing)
}

// knownMissingImages are images a package pins that cannot be pulled today,
// each in a package no profile enables. Listed here so the gap is visible in
// every run; a package that is ENABLED anywhere must never appear in it.
var knownMissingImages = map[string]string{
	"quay.io/minio/minio:RELEASE.2024-12-18T13-15-44Z": "data/minio is disabled in every profile (RustFS is the object store); MinIO withdrew its public images in 2025, so enabling it needs a new image source first",
	"quay.io/minio/mc:RELEASE.2024-11-21T17-21-54Z":    "data/minio, as above",
}

// YAML `image:` lines AND the HCL `<x>_image = "…"` / `image = "…"` assignments
// of the Coder templates carried inside ConfigMaps: the envbuilder pin lived
// there, was a tag that never existed, and this check could not see it.
var imageLine = regexp.MustCompile(`(?m)^\s*(?:-\s*)?(?:image:\s*|[a-z_]*image\s*=\s*)["']?([^"'\s#]+)`)

// pinnedImageRefs returns the literal image references in a manifest: those
// with a tag or digest and no template syntax left in them.
func pinnedImageRefs(text string) []string {
	var out []string
	for _, m := range imageLine.FindAllStringSubmatch(text, -1) {
		ref := m[1]
		if strings.ContainsAny(ref, "{}$<>") || !strings.ContainsAny(ref, ":@") {
			continue // rendered later, or a map key named image, or no tag at all
		}
		if strings.HasSuffix(ref, ":") {
			continue
		}
		out = append(out, ref)
	}
	return out
}

// splitImageRef turns "quay.io/a/b:1.2@sha256:..." into registry, repository
// and the reference to ask for (the digest when there is one).
func splitImageRef(ref string) (registry, repo, tagOrDigest string) {
	name := ref
	if i := strings.Index(name, "@"); i >= 0 {
		tagOrDigest = name[i+1:]
		name = name[:i]
	}
	if i := strings.LastIndex(name, ":"); i >= 0 && !strings.Contains(name[i:], "/") {
		if tagOrDigest == "" {
			tagOrDigest = name[i+1:]
		}
		name = name[:i]
	}
	registry = "registry-1.docker.io"
	if i := strings.Index(name, "/"); i >= 0 && (strings.ContainsAny(name[:i], ".:") || name[:i] == "localhost") {
		registry, name = name[:i], name[i+1:]
	}
	if registry == "docker.io" || registry == "index.docker.io" {
		registry = "registry-1.docker.io"
	}
	if registry == "registry-1.docker.io" && !strings.Contains(name, "/") {
		name = "library/" + name // official images: docker.io/busybox is library/busybox
	}
	return registry, name, tagOrDigest
}

const manifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"

var bearerParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// imageProblem returns "" when the registry has the reference, a reason when
// it does not, and a reason starting "unreachable" when it could not be asked.
func imageProblem(client *http.Client, ref string) string {
	registry, repo, tag := splitImageRef(ref)
	if strings.Contains(registry, "svc.cluster.local") || strings.HasPrefix(registry, "harbor.") || strings.HasPrefix(registry, "localhost") {
		return "" // in-cluster registries are not reachable from here
	}
	url := fmt.Sprintf("https://%s/v2/%s/manifests/%s", registry, repo, tag)
	do := func(token string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodHead, url, nil)
		req.Header.Set("Accept", manifestAccept)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return client.Do(req)
	}
	resp, err := do("")
	if err != nil {
		return "unreachable: " + err.Error()
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		token, terr := anonymousToken(client, resp.Header.Get("WWW-Authenticate"), repo)
		if terr != nil {
			return "unreachable: " + terr.Error()
		}
		if resp, err = do(token); err != nil {
			return "unreachable: " + err.Error()
		}
		resp.Body.Close()
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		return ""
	case resp.StatusCode == http.StatusNotFound:
		return "the registry has no such tag or digest (404)"
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Sprintf("the registry refuses anonymous reads (%d) — the image is private or the repository does not exist", resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return fmt.Sprintf("unreachable: HTTP %d", resp.StatusCode)
	default:
		return fmt.Sprintf("unexpected HTTP %d", resp.StatusCode)
	}
}

func anonymousToken(client *http.Client, challenge, repo string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", fmt.Errorf("no bearer challenge (%q)", challenge)
	}
	params := map[string]string{}
	for _, m := range bearerParam.FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	if params["realm"] == "" {
		return "", fmt.Errorf("bearer challenge without a realm")
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + repo + ":pull"
	}
	req, _ := http.NewRequest(http.MethodGet, params["realm"], nil)
	q := req.URL.Query()
	if params["service"] != "" {
		q.Set("service", params["service"])
	}
	q.Set("scope", scope)
	req.URL.RawQuery = q.Encode()
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("token response: %w", err)
	}
	if body.Token != "" {
		return body.Token, nil
	}
	return body.AccessToken, nil
}

// The parser is what decides which registry gets asked; a wrong split would
// make every Docker Hub image look missing, or every image look present.
func TestSplitImageRefFollowsTheDockerNamingRules(t *testing.T) {
	for _, c := range []struct{ in, reg, repo, ref string }{
		{"nginx:1.27", "registry-1.docker.io", "library/nginx", "1.27"},
		{"airbyte/server:2.0.1", "registry-1.docker.io", "airbyte/server", "2.0.1"},
		{"docker.io/bitnami/valkey:latest", "registry-1.docker.io", "bitnami/valkey", "latest"},
		{"docker.io/busybox:1.36", "registry-1.docker.io", "library/busybox", "1.36"},
		{"quay.io/cilium/cilium:v1.20.5", "quay.io", "cilium/cilium", "v1.20.5"},
		{"ghcr.io/a/b/c:v1@sha256:abc", "ghcr.io", "a/b/c", "sha256:abc"},
		{"registry.k8s.io/pause:3.10", "registry.k8s.io", "pause", "3.10"},
		{"localhost:5000/x:1", "localhost:5000", "x", "1"},
	} {
		reg, repo, ref := splitImageRef(c.in)
		if reg != c.reg || repo != c.repo || ref != c.ref {
			t.Errorf("%s: got %s %s %s, want %s %s %s", c.in, reg, repo, ref, c.reg, c.repo, c.ref)
		}
	}
	if got := pinnedImageRefs("        image: airbyte/x:2.0.1\n  image: \"{{ .Img }}\"\n  image:\n    tag: x\n  - image: quay.io/a:1 # c\n"); strings.Join(got, ",") != "airbyte/x:2.0.1,quay.io/a:1" {
		t.Errorf("pinnedImageRefs: got %v", got)
	}
}
