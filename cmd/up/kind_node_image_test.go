package up

import (
	"context"
	"errors"
	"testing"

	"adhar-io/adhar/globals"
)

// The platform default is a Kubernetes minor Kind may have no node image for
// yet (v1.38.0 on 2026-12-17). `adhar up` must refuse that BEFORE it sets up
// certificate trust, registry caches and the checklist — but only when it is
// about to create the cluster: a running cluster is not refused for the image
// it would have been created from.
func TestLocalKindVersionChecksTheNodeImageOnlyWhenCreating(t *testing.T) {
	prevV, prevR, prevE, prevX, prevExp, prevN := kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit, newestKindNodeVersion
	t.Cleanup(func() {
		kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit, newestKindNodeVersion = prevV, prevR, prevE, prevX, prevExp, prevN
	})
	// Asked for explicitly: refused, never swapped for another version.
	kubeVersionExplicit = true
	newestKindNodeVersion = func(context.Context) string {
		t.Fatal("an explicit --kube-version fell back to another node image")
		return ""
	}

	unpublished := errors.New("kindest/node:v1.38.0 is not published")
	var checked []string
	ensureKindNodeImage = func(_ context.Context, v string) (string, error) {
		checked = append(checked, v)
		return "", unpublished
	}
	kubeVersion = globals.DefaultKubernetesVersion

	for _, tc := range []struct {
		name             string
		exists, recreate bool
		wantChecked      bool
	}{
		{"no cluster yet", false, false, true},
		{"--recreate", true, true, true},
		{"existing cluster", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checked = nil
			recreateCluster = tc.recreate
			kindClusterExists = func(string) (bool, error) { return tc.exists, nil }
			v, err := localKindVersion(t.Context(), globals.DefaultClusterName)
			if tc.wantChecked {
				if !errors.Is(err, unpublished) || len(checked) != 1 || checked[0] != globals.DefaultKubernetesVersion {
					t.Fatalf("got %q, %v (checked %v); want the node-image refusal", v, err, checked)
				}
				return
			}
			if err != nil || v != globals.DefaultKubernetesVersion || len(checked) != 0 {
				t.Fatalf("existing cluster: got %q, %v (checked %v); want the version, unchecked", v, err, checked)
			}
		})
	}
}

// The DEFAULT with no node image yet runs the newest published one: refusing
// it failed every plain `adhar up`, and CI's e2e on every commit after the
// v1.38.0 default landed (2026-12-17). Once the default's image is published it
// is used as is, with no fallback.
func TestTheDefaultKindVersionFallsBackToTheNewestPublishedNodeImage(t *testing.T) {
	prevV, prevR, prevE, prevX, prevExp, prevN := kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit, newestKindNodeVersion
	t.Cleanup(func() {
		kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists, kubeVersionExplicit, newestKindNodeVersion = prevV, prevR, prevE, prevX, prevExp, prevN
	})
	kubeVersion, kubeVersionExplicit, recreateCluster = globals.DefaultKubernetesVersion, false, true
	kindClusterExists = func(string) (bool, error) { return true, nil }

	published := map[string]bool{"v1.37.0": true}
	ensureKindNodeImage = func(_ context.Context, v string) (string, error) {
		if published[v] {
			return v, nil
		}
		return "", errors.New("kindest/node:" + v + " is not published")
	}
	newestKindNodeVersion = func(context.Context) string { return "v1.37.0" }

	v, err := localKindVersion(t.Context(), globals.DefaultClusterName)
	if err != nil || v != "v1.37.0" {
		t.Fatalf("default with no node image: got %q, %v; want the newest published v1.37.0", v, err)
	}

	published[globals.DefaultKubernetesVersion] = true
	v, err = localKindVersion(t.Context(), globals.DefaultClusterName)
	if err != nil || v != globals.DefaultKubernetesVersion {
		t.Fatalf("default once published: got %q, %v; want %s itself", v, err, globals.DefaultKubernetesVersion)
	}

	// Nothing newer to fall back to (Docker Hub unreachable AND no vendored image): the refusal stands.
	delete(published, globals.DefaultKubernetesVersion)
	newestKindNodeVersion = func(context.Context) string { return "" }
	if _, err := localKindVersion(t.Context(), globals.DefaultClusterName); err == nil {
		t.Fatal("no published node image anywhere, and the default was let through")
	}
}
