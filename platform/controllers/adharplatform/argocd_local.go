package adharplatform

import (
	"bytes"
	"fmt"

	"adhar-io/adhar/api/v1alpha1"
)

// localArgoCDParams are the argocd-cmd-params-cm values a local (Kind)
// platform runs with instead of the generated ones, which are sized for a
// cloud control plane.
//
// On one Kind node the Argo CD application controller was the largest consumer
// after the API server (~1.1 CPU, 1.5 GB with the repo server, 2026-12-08), and
// every comparison it runs is a server-side dry-run through the API server and
// Kyverno's webhooks, so its concurrency is multiplied into theirs. The local
// profile has about two dozen Applications:
//   - 4 status processors (16) still compare a fifth of them at once, and cap
//     the bursts in which every app is re-compared together (a push to the
//     packages repo flips them all);
//   - 4 operation processors (8): a local sync is gated by sync waves and
//     waits on pods, not on processor slots;
//   - repo-server parallelism 2 (unlimited): manifest generation of the large
//     packages (Kyverno's ~90k-line install) is what spikes its memory.
//
// Each entry names the generated value it replaces, and the rewrite FAILS if
// that line is not in the manifest: a regenerated chart that renames or
// re-quotes a key stops the local install loudly instead of silently running
// the cloud value. Guard: TestLocalArgoCDRunsWithLocalConcurrency.
var localArgoCDParams = []struct{ key, generated, local string }{
	{"controller.status.processors", `"16"`, `"4"`},
	{"controller.operation.processors", `"8"`, `"4"`},
	{"reposerver.parallelism.limit", `"0"`, `"2"`},
}

// isLocalPlatform reports whether the platform runs on Kind, the provider the
// local profile (adhar-appset-local.yaml) is chosen for.
func isLocalPlatform(resource *v1alpha1.AdharPlatform) bool {
	return resource.Spec.Provider == "" || resource.Spec.Provider == v1alpha1.ProviderKind
}

// withLocalArgoCDParams rewrites argocd-cmd-params-cm in the install manifest
// to the local values. The ConfigMap is read into the pods' environment at
// start, so on an existing cluster the values take effect when the controller
// and repo server next restart.
func withLocalArgoCDParams(manifest []byte) ([]byte, error) {
	out := manifest
	for _, p := range localArgoCDParams {
		from := []byte("\n  " + p.key + ": " + p.generated + "\n")
		if n := bytes.Count(out, from); n != 1 {
			return nil, fmt.Errorf("argocd-cmd-params-cm: expected %s: %s exactly once in the install manifest, found %d; regenerate localArgoCDParams with the chart", p.key, p.generated, n)
		}
		out = bytes.Replace(out, from, []byte("\n  "+p.key+": "+p.local+"\n"), 1)
	}
	return out, nil
}
