package civo

import (
	"strings"
	"testing"

	"github.com/civo/civogo"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// mum1, 2026-12-13.
var liveSizes = []civogo.InstanceSize{
	{Name: "g3.2xlarge", Type: "Instance", Selectable: true},
	{Name: "g4c.small", Type: "Instance", Selectable: true},
	{Name: "g4c.kube.small", Type: "Kubernetes", Selectable: true},
	{Name: "g4m.kube.large", Type: "Kubernetes", Selectable: true},
	{Name: "g4c.kube.retired", Type: "Kubernetes", Selectable: false},
}

// A compute cluster given a Kubernetes pool size used to pass preflight and
// fail at CreateInstance with the network, firewall and control plane built.
func TestCivoSizesMustBeOfTheModesFamily(t *testing.T) {
	c := civoSizeCheck(liveSizes, []string{"g3.2xlarge", "g4c.kube.small"}, false)
	if c.Status != provider.CheckFail || !strings.Contains(c.Fix, "g4c.small") {
		t.Errorf("compute with g4c.kube.small: %+v; want a failure suggesting g4c.small", c)
	}
	c = civoSizeCheck(liveSizes, []string{"g4c.small"}, true)
	if c.Status != provider.CheckFail || !strings.Contains(c.Fix, "g4c.kube.small") {
		t.Errorf("managed with g4c.small: %+v; want a failure suggesting g4c.kube.small", c)
	}
	if c := civoSizeCheck(liveSizes, []string{"g4c.kube.small", "g4m.kube.large"}, true); c.Status != provider.CheckPass {
		t.Errorf("managed with kube sizes: %+v", c)
	}
	if c := civoSizeCheck(liveSizes, []string{"g9.huge"}, true); c.Status != provider.CheckFail {
		t.Errorf("an unknown size must fail: %+v", c)
	}
	if c := civoSizeCheck(liveSizes, []string{"g4c.kube.retired"}, true); c.Status != provider.CheckFail {
		t.Errorf("an unselectable size must fail: %+v", c)
	}
}

func TestCivoRegionCheck(t *testing.T) {
	regions := []civogo.Region{
		{Code: "mum1", Features: civogo.Feature{Kubernetes: true, Iaas: true}},
		{Code: "lon1", OutOfCapacity: true, Features: civogo.Feature{Kubernetes: true, Iaas: true}},
		{Code: "vm1", Features: civogo.Feature{Iaas: true}},
	}
	for _, tc := range []struct {
		code    string
		managed bool
		want    provider.CheckStatus
	}{
		{"mum1", true, provider.CheckPass},
		{"MUM1", false, provider.CheckPass},
		{"lon1", true, provider.CheckFail},
		{"vm1", true, provider.CheckFail},
		{"vm1", false, provider.CheckPass},
		{"xyz1", false, provider.CheckFail},
	} {
		if got := civoRegionCheck(regions, tc.code, tc.managed); got.Status != tc.want {
			t.Errorf("%s managed=%v: %+v, want %v", tc.code, tc.managed, got, tc.want)
		}
	}
}

// What is checked must be what will be built: the compute control plane plus
// every node group's size, resolved the way create resolves them.
func TestPlannedSizesCoverEveryRole(t *testing.T) {
	p := &Provider{config: &Config{ClusterMode: "compute", ControlPlaneSize: "g3.2xlarge"}}
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{InstanceType: "g4c.kube.small"}, {InstanceType: "g4m.kube.large"}}}
	got := strings.Join(p.plannedSizes(spec), ",")
	for _, want := range []string{"g3.2xlarge", "g4c.kube.small", "g4m.kube.large"} {
		if !strings.Contains(got, want) {
			t.Errorf("planned sizes %s miss %s", got, want)
		}
	}
}
