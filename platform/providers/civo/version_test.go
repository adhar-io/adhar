package civo

import (
	"strings"
	"testing"

	"github.com/civo/civogo"

	"adhar-io/adhar/globals"
)

// The versions mum1 listed on 2026-12-13.
var liveCivoVersions = []civogo.KubernetesVersion{
	{Version: "1.37.0-k3s1", Type: "development", ClusterType: "k3s"},
	{Version: "1.36.0-k3s1", Type: "development", ClusterType: "k3s"},
	{Version: "1.35.0-k3s1", Type: "stable", Default: true, ClusterType: "k3s"},
	{Version: "1.34.2-k3s1", Type: "deprecated", ClusterType: "k3s"},
	{Version: "1.34.1-k3s1", Type: "deprecated", ClusterType: "k3s"},
	{Version: "1.27.0", Type: "stable", Default: true, ClusterType: "talos"},
}

func TestCivoVersionSelection(t *testing.T) {
	for _, tc := range []struct {
		requested string
		explicit  bool
		want      string
		warn      string
		wantErr   bool
	}{
		// The platform default must land on Civo's STABLE release: matched by
		// prefix it put every managed cluster on the 1.37 development build.
		{globals.DefaultKubernetesVersion, false, "1.35.0-k3s1", "stable", false},
		{"", false, "1.35.0-k3s1", "", false},
		{"v1.36", true, "1.36.0-k3s1", "development", false},
		{"1.35.0", true, "1.35.0-k3s1", "", false},
		{"1.37.0-k3s1", true, "1.37.0-k3s1", "development", false},
		// An explicit version means what it says.
		{"v1.37.0", true, "1.37.0-k3s1", "development", false},
		// ...and one Civo does not offer is an error, not Civo's default.
		{"v1.38.0", true, "", "", true},
		// Deprecated only when named exactly; never a talos image.
		{"1.34", true, "", "", true},
		{"1.34.2-k3s1", true, "1.34.2-k3s1", "deprecated", false},
		{"1.27", true, "", "", true},
		// No silent fallback to some other version.
		{"1.99", true, "", "", true},
	} {
		got, warning, err := pickCivoVersion(liveCivoVersions, tc.requested, tc.explicit)
		if (err != nil) != tc.wantErr {
			t.Errorf("%q explicit=%v: err=%v, wantErr=%v", tc.requested, tc.explicit, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("%q explicit=%v -> %q, want %q", tc.requested, tc.explicit, got, tc.want)
		}
		if (tc.warn == "") != (warning == "") || !strings.Contains(warning, tc.warn) {
			t.Errorf("%q explicit=%v: warning %q, want one mentioning %q", tc.requested, tc.explicit, warning, tc.warn)
		}
	}
}

func TestCivoVersionLess(t *testing.T) {
	if !civoVersionLess("1.35.0-k3s1", "1.37.0-k3s1") || civoVersionLess("1.37.0-k3s1", "1.35.0-k3s1") || civoVersionLess("1.35.0-k3s1", "1.35.0-k3s1") {
		t.Error("civoVersionLess orders major.minor.patch wrongly")
	}
	if !civoVersionLess("1.35.2-k3s1", "1.35.10-k3s1") {
		t.Error("patch must compare numerically")
	}
}

// Within one minor a stable build wins over a newer development build.
func TestCivoVersionPrefersStableWithinAMinor(t *testing.T) {
	vs := []civogo.KubernetesVersion{
		{Version: "1.35.1-k3s1", Type: "development", ClusterType: "k3s"},
		{Version: "1.35.0-k3s1", Type: "stable", ClusterType: "k3s"},
	}
	if got, _, err := pickCivoVersion(vs, "1.35", true); err != nil || got != "1.35.0-k3s1" {
		t.Errorf("1.35 -> %q, %v; want the stable 1.35.0-k3s1", got, err)
	}
}
