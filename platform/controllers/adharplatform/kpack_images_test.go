package adharplatform

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var (
	kpackAPIVersion = regexp.MustCompile(`(?m)^apiVersion:\s*["']?kpack\.io/`)
	kpackBuildKind  = regexp.MustCompile(`(?m)^kind:\s*["']?(Image|Build)["']?\s*$`)
	yamlDocSplit    = regexp.MustCompile(`(?m)^---\s*$`)
)

// GCP, 2026-12-05: the stack shipped a demo kpack Image (`sample-app`, built
// from github.com/paketo-buildpacks/samples) in adhar-supply-chain. Its first
// build pod was admitted at 02:40:38, three seconds before the Kyverno webhook
// for `kpack-build-ca-trust` — a policy in ANOTHER Application, which no sync
// wave can order against — was configured, so the pod never got the platform
// CA, failed `x509: certificate signed by unknown authority` against Harbor,
// and kpack never retried: a permanent Init:Error pod and one more build
// competing for CPU during the bring-up, for an image nothing used.
//
// The platform's builds are app-ci's (Tekton, which mounts the CA itself).
// Nothing in the stack or the control plane may declare a kpack Image or
// Build: kpack runs only the ClusterBuilder. A kpack Image that must come back
// has to wait for that policy to be ready first.
func TestNoKpackImageShipsWithThePlatform(t *testing.T) {
	roots := []string{
		filepath.Join(stackRoot(t), "packages"),
		filepath.Join(stackRoot(t), "..", "controlplane", "configuration"),
	}
	exts := map[string]bool{".yaml": true, ".yml": true, ".tmpl": true}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !exts[filepath.Ext(path)] {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, doc := range yamlDocSplit.Split(string(b), -1) {
				if kpackAPIVersion.MatchString(doc) && kpackBuildKind.MatchString(doc) {
					rel, _ := filepath.Rel(stackRoot(t), path)
					t.Errorf("%s declares a kpack %s: kpack build pods race the kpack-build-ca-trust policy on a fresh cluster and a failed build is never retried; build through app-ci",
						rel, kpackBuildKind.FindStringSubmatch(doc)[1])
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
