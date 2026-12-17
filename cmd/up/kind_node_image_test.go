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
	prevV, prevR, prevE, prevX := kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists
	t.Cleanup(func() {
		kubeVersion, recreateCluster, ensureKindNodeImage, kindClusterExists = prevV, prevR, prevE, prevX
	})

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
