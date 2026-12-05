// Throw-away (dot-directory: ignored by ./... patterns). Stages the working
// tree's platform/stack/{packages,environments} exactly as the live
// platform's seed would render them (StageStackAsSeeded, the same call
// `adhar upgrade` diffs with) and copies the result to -out, so individual
// files can be pushed to Gitea without skipping the host rewrite.
// Delete this directory when the live fixes are done.
package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/controllers/adharplatform"
	"adhar-io/adhar/platform/k8s"
	"adhar-io/adhar/platform/utils"
)

func main() {
	out := flag.String("out", "", "directory to write <repo>/... into")
	kctx := flag.String("context", "adhar", "kube context")
	flag.Parse()
	if *out == "" {
		fmt.Fprintln(os.Stderr, "-out is required")
		os.Exit(2)
	}
	ctx := context.Background()
	rc, err := config.GetConfigWithContext(*kctx)
	must(err)
	scheme := k8s.GetScheme()
	c, err := client.New(rc, client.Options{Scheme: scheme})
	must(err)
	var list v1alpha1.AdharPlatformList
	must(c.List(ctx, &list, client.InNamespace(globals.AdharSystemNamespace)))
	if len(list.Items) != 1 {
		must(fmt.Errorf("want exactly one AdharPlatform, found %d", len(list.Items)))
	}
	tmp, err := os.MkdirTemp("", "adhar-stage-")
	must(err)
	defer os.RemoveAll(tmp)
	stackDir, err := filepath.Abs("platform/stack")
	must(err)
	r := &adharplatform.AdharPlatformReconciler{
		Client: c, Scheme: scheme, Config: list.Items[0].Spec.BuildCustomization,
		TempDir: tmp, StackDir: stackDir, RepoMap: utils.NewRepoLock(),
	}
	for _, repo := range []string{"packages", "environments"} {
		staged, cleanup, err := r.StageStackAsSeeded(ctx, filepath.Join(stackDir, repo))
		must(err)
		dst := filepath.Join(*out, repo)
		must(os.RemoveAll(dst))
		must(copyTree(staged, dst))
		cleanup()
		fmt.Println("staged", repo, "->", dst)
	}
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(t, 0o755)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, _ := d.Info()
		return os.WriteFile(t, b, info.Mode().Perm())
	})
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
