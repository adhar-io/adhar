package adharplatform

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// Harbor's install.yaml is a rendered chart, and until 2026-11-27 it carried
// four fixes applied to the OUTPUT by hand: a stable token CA, probe timeouts,
// harbor-core's and the database's probe budgets. A plain re-render dropped all
// of them without a word. generate-manifests.sh now re-applies each one itself;
// the probe fixes are pinned by TestNoProbeShipsAOneSecondTimeout,
// TestPipelineCriticalRegistriesTolerateAHiccup and
// TestHarborDatabaseSurvivesALoadedNode. These pin the remaining three things a
// re-render can change silently, and — at the end, against the registry — the
// one thing a version bump changes that no rendered file shows.

const harborTokenCAFingerprint = "64ff2090d22ab70dda46e4819e3d53714e2641531857498d7e294a2549fb0b4b"

func harborPackageFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "application", "harbor", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The chart mints a NEW token-signing CA on every render unless it is handed
// one. A new CA invalidates every token Harbor has issued, and core and the
// registry disagree about who signs until both have rolled — every push and
// pull in between is a 401 that names neither. The fingerprint is of the public
// certificate; changing it is a deliberate rotation, never a side effect of a
// version bump.
func TestHarborTokenCASurvivesARegeneration(t *testing.T) {
	var crt, key string
	for _, doc := range yamlDocs(t, filepath.Join(stackPackagesDir(t), "application", "harbor", "manifests", "install.yaml")) {
		meta, _ := doc["metadata"].(map[string]any)
		if doc["kind"] != "Secret" || meta["name"] != "harbor-core" {
			continue
		}
		crt, _ = dig(doc, "data", "tls.crt").(string)
		key, _ = dig(doc, "data", "tls.key").(string)
	}
	raw, err := base64.StdEncoding.DecodeString(crt)
	if err != nil || len(raw) == 0 {
		t.Fatalf("Secret/harbor-core carries no token certificate (tls.crt): %v", err)
	}
	// Core signs every token with tls.key and the registry verifies it against
	// tls.crt. A key that is not this certificate's is the same outage as a new
	// CA with nothing to show for it: the fingerprint below still matches.
	rawKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(rawKey) == 0 {
		t.Fatalf("Secret/harbor-core carries no token signing key (tls.key): %v", err)
	}
	if _, err := tls.X509KeyPair(raw, rawKey); err != nil {
		t.Errorf("Secret/harbor-core tls.key is not the private key of tls.crt (%v): the registry would reject every "+
			"token core signs", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatal("Secret/harbor-core tls.crt is not PEM")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		t.Fatalf("Secret/harbor-core tls.crt does not parse: %v", err)
	}
	sum := sha256.Sum256(block.Bytes)
	if got := hex.EncodeToString(sum[:]); got != harborTokenCAFingerprint {
		t.Errorf("harbor-token-ca changed (sha256 %s, want %s): the chart mints a new one on every render, and "+
			"shipping it invalidates every issued registry token. generate-manifests.sh carries the committed pair "+
			"forward; if this is a deliberate rotation, update the fingerprint", got, harborTokenCAFingerprint)
	}
}

// One Harbor release, everywhere it is recorded. The generator sets the image
// tags itself (the chart for a patch release can lag the release), so a chart
// that grows an image the tag list does not name would ship a mixed release —
// core migrating the database to a schema the old jobservice cannot read.
func TestHarborShipsOneReleaseAndRecordsItEverywhere(t *testing.T) {
	gen := harborPackageFile(t, "generate-manifests.sh")
	pin := func(name string) string {
		m := regexp.MustCompile(`(?m)^` + name + `="([^"]+)"$`).FindStringSubmatch(gen)
		if m == nil {
			t.Fatalf("generate-manifests.sh no longer sets %s", name)
		}
		return m[1]
	}
	chart, release := pin("CHART_VERSION"), pin("HARBOR_VERSION")

	install := harborPackageFile(t, "manifests/install.yaml")
	images := regexp.MustCompile(`(?m)^\s+image:\s*"?([^"\s]+)"?\s*$`).FindAllStringSubmatch(install, -1)
	if len(images) < 10 {
		t.Fatalf("found only %d images in Harbor's install.yaml; this guard is no longer finding them", len(images))
	}
	for _, m := range images {
		if !strings.HasPrefix(m[1], "docker.io/goharbor/") || !strings.HasSuffix(m[1], ":"+release) {
			t.Errorf("image %s is not docker.io/goharbor/*:%s — every Harbor component must run the same release", m[1], release)
		}
	}
	for _, m := range regexp.MustCompile(`app\.kubernetes\.io/version: "([^"]+)"`).FindAllStringSubmatch(install, -1) {
		if "v"+m[1] != release {
			t.Errorf("install.yaml is labelled version %s but runs %s", m[1], release)
			break
		}
	}
	if contract := harborPackageFile(t, "adhar-package.yaml"); !strings.Contains(contract, "\nversion: \""+chart+"\"\n") {
		t.Errorf("adhar-package.yaml does not record chart version %s, which generate-manifests.sh renders", chart)
	}
}

// The kind node's containerd dials harbor-core by this fixed ClusterIP (its
// resolver cannot resolve the Service name), and the core certificate carries
// it as an IP SAN. The chart cannot set it; the generator injects it.
func TestHarborCoreKeepsItsPinnedClusterIP(t *testing.T) {
	const pinned = "10.96.222.222"
	var got any
	for _, doc := range yamlDocs(t, filepath.Join(stackPackagesDir(t), "application", "harbor", "manifests", "install.yaml")) {
		meta, _ := doc["metadata"].(map[string]any)
		if doc["kind"] == "Service" && meta["name"] == "harbor-core" {
			got = dig(doc, "spec", "clusterIP")
		}
	}
	if got != pinned {
		t.Errorf("Service/harbor-core clusterIP is %v, want %s: nodes pull kpack-built images through that address", got, pinned)
	}
	kind, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "..", "..", "providers", "kind", "config.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kind), `HarborCorePinnedClusterIP = "`+pinned+`"`) {
		t.Errorf("the kind provider no longer dials %s; it and the harbor package must agree", pinned)
	}
}

// Until v2.16.0 (the first release with real linux/arm64 images) Harbor
// published amd64 images only, and on an arm64 node — every local Kind
// cluster on Apple Silicon — it ran because of one containerd detail: a tag
// that resolves to a SINGLE manifest is pulled without a platform check and the
// node emulates amd64, while a tag that resolves to an image INDEX is searched
// for linux/arm64 and fails with `no match for platform in manifest` when it
// has none. v2.15.2 and v2.15.4 are single manifests. v2.15.5 was published as
// an index of linux/amd64 plus a build attestation, so the bump to it
// (2026-11-27) would have left every Harbor pod of a local `adhar up` in
// ErrImagePull — and nothing in the rendered YAML differs but the tag.
//
// The registry is the only place this shows, so it is a NETWORK TEST and
// opt-in, like TestPinnedUpstreamRefsStillResolve; generate-manifests.sh makes
// the same check on every render. Run it when bumping Harbor:
//
//	ADHAR_NET_TESTS=1 go test ./platform/controllers/adharplatform/ -run TestHarborImagesCanBePulledByAnArm64Node
func TestHarborImagesCanBePulledByAnArm64Node(t *testing.T) {
	if os.Getenv("ADHAR_NET_TESTS") != "1" {
		t.Skip("network test; set ADHAR_NET_TESTS=1 to ask Docker Hub how each Harbor tag resolves")
	}
	const accept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
		"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
	client := &http.Client{Timeout: 30 * time.Second}
	get := func(t *testing.T, url, bearer string) (string, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", accept)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Skipf("could not reach %s (%v) — treating an unreachable network as no result", url, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			t.Skipf("reading %s: %v", url, err)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			t.Skipf("%s: Docker Hub rate limit — no result", url)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s returned %d: the image does not exist under that tag", url, resp.StatusCode)
		}
		return resp.Header.Get("Content-Type"), body
	}

	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s+image:\s*"?([^"\s]+)"?\s*$`).FindAllStringSubmatch(harborPackageFile(t, "manifests/install.yaml"), -1) {
		seen[m[1]] = true
	}
	if len(seen) < 10 {
		t.Fatalf("found only %d distinct images in Harbor's install.yaml; this guard is no longer finding them", len(seen))
	}
	for image := range seen {
		t.Run(image, func(t *testing.T) {
			ref := regexp.MustCompile(`^docker\.io/([a-z0-9._/-]+):([A-Za-z0-9._-]+)$`).FindStringSubmatch(image)
			if ref == nil {
				t.Fatalf("%s is not a docker.io/<repo>:<tag> reference; teach this test its registry", image)
			}
			var token struct {
				Token string `json:"token"`
			}
			_, raw := get(t, "https://auth.docker.io/token?service=registry.docker.io&scope=repository:"+ref[1]+":pull", "")
			if err := json.Unmarshal(raw, &token); err != nil || token.Token == "" {
				t.Skipf("no pull token for %s (%v)", ref[1], err)
			}
			kind, body := get(t, "https://registry-1.docker.io/v2/"+ref[1]+"/manifests/"+ref[2], token.Token)
			if !strings.Contains(kind, "index") && !strings.Contains(kind, "manifest.list") {
				return // a single manifest: pulled on any node
			}
			var index struct {
				Manifests []struct {
					Platform struct {
						OS           string `json:"os"`
						Architecture string `json:"architecture"`
					} `json:"platform"`
				} `json:"manifests"`
			}
			if err := json.Unmarshal(body, &index); err != nil {
				t.Fatalf("%s: unreadable image index: %v", image, err)
			}
			var platforms []string
			for _, m := range index.Manifests {
				if p := m.Platform.OS + "/" + m.Platform.Architecture; p != "unknown/unknown" {
					platforms = append(platforms, p)
				}
			}
			sort.Strings(platforms)
			for _, p := range platforms {
				if p == "linux/arm64" {
					return
				}
			}
			t.Errorf("%s is an image index with %v and no linux/arm64: an arm64 node cannot pull it (`no match for "+
				"platform in manifest`), where it pulls a single amd64 manifest and runs it under emulation. Stay on "+
				"the release whose tags are single manifests, or pin the linux/amd64 manifests by digest", image, platforms)
		})
	}
}
