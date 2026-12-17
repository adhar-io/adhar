package helpers

import (
	stdlog "log"
	"os"

	"github.com/go-logr/logr"
	"github.com/go-logr/stdr"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
)

// RouteKubernetesLogs decides where the two Kubernetes logging stacks write
// while a CLI command runs: controller-runtime's logger, and klog — which
// client-go and controller-runtime's informers log through.
//
// Verbose: controller-runtime logs to stderr at V(1), klog keeps its own text
// output on stderr. Both are the diagnostic a stalled run needs.
//
// Otherwise both are DISCARDED, and klog is silenced by installing a logger,
// not by redirecting its output. klog defaults to `logtostderr=true`, and on
// that path `klog.SetOutput` changes nothing: it only redirects the log FILES.
// What the CLI used to call for years therefore never silenced klog at all; it
// only looked as if it did because client-go rarely logged at INFO. client-go
// 0.38's cache.WaitFor logs "Waiting" / "Done waiting" at V(0) for every
// informer, through klog.FromContext — which, with no logger in the context,
// falls back to klog's global one — and `adhar up` printed hundreds of
// `I1217 … informers.go:302] "Done waiting" for="cache sync"` lines through
// the live checklist (2026-12-17). A logger installed with ContextualLogger(true)
// is what both klog's own calls AND that contextual fallback end up at.
//
// The returned function restores klog's default output; callers that hand the
// terminal back (the cloud checklist) use it, the rest may ignore it.
func RouteKubernetesLogs(verbose bool) (restore func()) {
	if verbose {
		stdr.SetVerbosity(1)
		ctrl.SetLogger(stdr.New(stdlog.New(os.Stderr, "", stdlog.LstdFlags)))
		klog.ClearLogger()
		return func() {}
	}
	ctrl.SetLogger(logr.Discard())
	klog.SetLoggerWithOptions(logr.Discard(), klog.ContextualLogger(true))
	return klog.ClearLogger
}
