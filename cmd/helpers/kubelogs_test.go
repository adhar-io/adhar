package helpers

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

type syncedChecker struct{ ch chan struct{} }

func (c syncedChecker) Name() string          { return "SharedIndexInformer *v1alpha1.DataPlane" }
func (c syncedChecker) Done() <-chan struct{} { return c.ch }
func newSyncedChecker() cache.DoneChecker {
	c := syncedChecker{make(chan struct{})}
	close(c.ch)
	return c
}

// captureStderr runs fn with os.Stderr pointed at a pipe and returns what was
// written. klog writes to os.Stderr directly (it reads the variable on every
// write), which is exactly the path that bypassed the live checklist.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	func() {
		defer func() { os.Stderr = orig }()
		fn()
		klog.Flush()
	}()
	_ = w.Close()
	return <-done
}

// `adhar up` (2026-12-17, the first run on client-go 0.38) printed hundreds of
//
//	I1217 11:45:43.032959 63058 informers.go:302] "Done waiting" for="cache sync" …
//
// through the live checklist: cache.WaitFor logs at V(0) through
// klog.FromContext, and klog.SetOutput(io.Discard) — what the CLI called to
// silence klog — does nothing while klog logs to stderr, which is its default.
func TestQuietKubernetesLogsSilenceInformerSyncChatter(t *testing.T) {
	restore := RouteKubernetesLogs(false)
	t.Cleanup(klog.ClearLogger)

	quiet := captureStderr(t, func() {
		cache.WaitFor(context.Background(), "cache sync", newSyncedChecker())
		klog.InfoS("Waiting", "for", "event handler sync")
		klog.ErrorS(nil, "couldn't get resource list for metrics.k8s.io/v1beta1")
	})
	if quiet != "" {
		t.Errorf("klog reached the terminal while the checklist owned it:\n%s", quiet)
	}

	// The capture is not vacuous: once restored, the same call is visible.
	restore()
	loud := captureStderr(t, func() {
		cache.WaitFor(context.Background(), "cache sync", newSyncedChecker())
	})
	if !strings.Contains(loud, "Done waiting") {
		t.Fatalf("restoring klog did not bring its output back (or the capture is broken): %q", loud)
	}
}

// klog.SetOutput only redirects klog's log FILES; with logtostderr=true (the
// default) output still goes to stderr. Calling it to silence klog is the bug
// above, so nothing in the CLI or the platform may do so again.
func TestNothingSilencesKlogWithSetOutput(t *testing.T) {
	root := filepath.Join("..", "..")
	var offenders []string
	for _, dir := range []string{"cmd", "platform"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if strings.Contains(string(b), "klog.SetOutput(") {
				offenders = append(offenders, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(offenders) > 0 {
		t.Errorf("klog.SetOutput does not silence klog while it logs to stderr; use helpers.RouteKubernetesLogs:\n  %s",
			strings.Join(offenders, "\n  "))
	}
}
