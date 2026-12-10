package adharplatform

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// harbor-core serves only HTTPS (internal TLS; Service port 443 → 8443). A
// client that names http://harbor-core with no port goes to port 80, which
// the Service does not have, and waits out its timeout: the kpack nudge burned
// five minutes per bring-up that way (2026-11-22), and the platform tasks
// harbor-garbage-collect and image-scan-sweep failed every run (curl exit 28,
// then "No scanner is registered" — EKS W0 acceptance, 2026-12-10).
func TestNothingCallsHarborCoreOverPlainHTTP(t *testing.T) {
	plain := regexp.MustCompile(`http://harbor-core(\.[a-z0-9.-]+)?(?::80)?([/"'\s]|$)`)
	root := "../../stack/packages"
	seen := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := filepath.Ext(path); ext != ".yaml" && ext != ".tmpl" && ext != ".sh" && ext != ".py" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if strings.Contains(line, "harbor-core") {
				seen++
			}
			if plain.MatchString(line) {
				t.Errorf("%s:%d calls harbor-core over plain HTTP (port 80, which the Service does not serve): %s", path, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 5 {
		t.Fatalf("saw %d lines naming harbor-core; the walk is not reading the stack", seen)
	}
}
