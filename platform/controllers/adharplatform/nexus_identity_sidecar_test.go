package adharplatform

import (
	"regexp"
	"strconv"
	"testing"
)

// The Nexus SSO proxy's nginx sidecar sets a header whose NAME is generated per
// cluster (`X-Adhar-Sso-` + the Password generator's length). nginx keeps the
// names of the headers a location sets in a hash whose buckets default to 64
// bytes; a name that does not fit is not an error at request time but at START:
// "could not build proxy_headers_hash", and the sidecar crash-loops. On the
// first cluster with the generated header (Civo, 2027-01-01) it had restarted 37
// times and Nexus could not be opened at all. Reproduced with `nginx -t` on
// nginxinc/nginx-unprivileged:1.30-alpine: 64 fails on a 52-byte name, 128 passes.
func TestNexusIdentitySidecarFitsItsHeaderName(t *testing.T) {
	gen := readStackFile(t, "application/nexus/manifests/sso-header.yaml")
	length := regexp.MustCompile(`(?m)^\s+length:\s*(\d+)\s*$`).FindStringSubmatch(gen)
	prefix := regexp.MustCompile(`header:\s*"([^"{]*)\{\{\s*\.password\s*\}\}"`).FindStringSubmatch(gen)
	if length == nil || prefix == nil {
		t.Fatal("sso-header.yaml no longer has a Password generator `length:` and a `header: \"<prefix>{{ .password }}\"` " +
			"template; this guard derives the header name's length from both")
	}
	n, _ := strconv.Atoi(length[1])
	nameLen := len(prefix[1]) + n

	sidecar := readStackFile(t, "application/nexus/manifests/dashboard-sso.yaml")
	m := regexp.MustCompile(`(?m)^\s*proxy_headers_hash_bucket_size\s+(\d+)\s*;`).FindStringSubmatch(sidecar)
	if m == nil {
		t.Fatalf("the nexus-sso-identity nginx config sets no proxy_headers_hash_bucket_size; the default 64 cannot "+
			"hold the %d-byte generated header name and nginx refuses to start", nameLen)
	}
	bucket, _ := strconv.Atoi(m[1])
	// A hash element is the name plus its length and value pointer, aligned:
	// keep a pointer-sized margin and a power of two, which is what nginx rounds to.
	if bucket < nameLen+32 || bucket&(bucket-1) != 0 {
		t.Errorf("proxy_headers_hash_bucket_size %d does not fit the %d-byte header name with headroom "+
			"(want a power of two >= %d)", bucket, nameLen, nameLen+32)
	}
}
