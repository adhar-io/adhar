package provider

import (
	"strings"
	"testing"
)

// The platform default (v1.38.0 on 2026-12-17) runs ahead of every managed
// service. A managed create must refuse a minor the cloud does not offer, and
// say which one it does, before it builds anything.
func TestCheckManagedVersionOffered(t *testing.T) {
	offered := []string{"1.35", "1.37.2-gke.1100", "1.36.4", "junk", "1.37.2-do.1"}
	for _, tc := range []struct {
		requested string
		offered   []string
		wantErr   bool
	}{
		{"v1.37.0", offered, false},
		{"1.36", offered, false},
		{"", offered, false},                 // the service picks
		{"latest", offered, false},           // not a version: the cloud judges
		{"v1.38.0", nil, false},              // the cloud could not be asked
		{"v1.38.0", []string{"junk"}, false}, // nothing to compare against
		{"v1.38.0", offered, true},
		{"v1.34.0", offered, true},
	} {
		err := CheckManagedVersionOffered("EKS", tc.requested, tc.offered)
		if (err != nil) != tc.wantErr {
			t.Errorf("%q against %v: err=%v, wantErr=%v", tc.requested, tc.offered, err, tc.wantErr)
		}
	}

	err := CheckManagedVersionOffered("GKE", "v1.38.0", []string{"1.9", "1.37.2-gke.1100", "1.36.4"})
	if err == nil {
		t.Fatal("1.38 accepted")
	}
	for _, want := range []string{"GKE does not offer Kubernetes 1.38", "newest version it offers is 1.37", "kubeVersion: v1.37", "--kube-version v1.37"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err, want)
		}
	}
}
