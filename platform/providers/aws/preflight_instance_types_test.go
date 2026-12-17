package aws

import (
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Every instance (control plane, workers, EKS node groups) launches into the
// public subnet, which is in the FIRST zone subnetZones picks; the preflight must
// check that zone, every distinct type, and say which key to change.
func TestInstanceTypesAreCheckedInTheZoneTheClusterLaunchesIn(t *testing.T) {
	reqs := []provider.MachineRequest{
		{Type: "m6i.xlarge", Roles: []string{"control plane"}},
		{Type: "r6i.xlarge", Roles: []string{"node group workers"}},
		{Type: "r7i.48xlarge", Roles: []string{"node group batch"}},
	}
	offered := map[string][]string{
		"m6i.xlarge": {"us-east-1b", "us-east-1a"},
		"r6i.xlarge": {"us-east-1b", "us-east-1c"},
	}
	checks := awsInstanceTypeChecks(reqs, "us-east-1", "us-east-1a", offered)
	if len(checks) != 3 {
		t.Fatalf("one check per type, got %+v", checks)
	}
	if checks[0].Status != provider.CheckPass || checks[0].Detail != "offered in us-east-1a" {
		t.Errorf("control plane: %+v", checks[0])
	}
	w := checks[1]
	if w.Status != provider.CheckFail || !strings.Contains(w.Detail, "offered in us-east-1b, us-east-1c but not in us-east-1a") {
		t.Errorf("a type missing from the LAUNCH zone must fail even though the region has it: %+v", w)
	}
	if !strings.Contains(w.Fix, "availabilityZones") || !strings.Contains(w.Fix, "start with us-east-1b") || !strings.Contains(w.Fix, "workerMachineType") {
		t.Errorf("fix: %q", w.Fix)
	}
	b := checks[2]
	if b.Status != provider.CheckFail || !strings.Contains(b.Detail, "not offered in any availability zone of us-east-1") || !strings.Contains(b.Name, "node group batch") {
		t.Errorf("absent from the region: %+v", b)
	}
	// Zone unknown: offered anywhere in the region is enough.
	if c := awsInstanceTypeChecks(reqs[1:2], "us-east-1", "", offered)[0]; c.Status != provider.CheckPass {
		t.Errorf("unknown zone: %+v", c)
	}
}

func TestSubnetZonesPrefersConfigurationThenTheRegionsFirstTwo(t *testing.T) {
	cases := []struct {
		avail, conf   []string
		first, second string
	}{
		{[]string{"a", "b", "c"}, nil, "a", "b"},
		{[]string{"a"}, nil, "a", "a"},
		{[]string{"a", "b"}, []string{"c"}, "c", "c"},
		{[]string{"a", "b"}, []string{"c", "b"}, "c", "b"},
		{nil, nil, "", ""},
	}
	for _, c := range cases {
		f, s := subnetZones(c.avail, c.conf)
		if f != c.first || s != c.second {
			t.Errorf("subnetZones(%v, %v) = %s, %s; want %s, %s", c.avail, c.conf, f, s, c.first, c.second)
		}
	}
}

func TestEveryDistinctTypeTheCreateLaunchesIsPlanned(t *testing.T) {
	p := &Provider{config: &Config{ControlPlaneInstanceType: "m6i.xlarge", WorkerInstanceType: "r6i.xlarge"}}
	reqs := p.plannedInstanceTypes(&types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{
		{Name: "workers"}, {Name: "models", InstanceType: "m6i.4xlarge"},
	}})
	got := []string{}
	for _, r := range reqs {
		got = append(got, r.Type+"="+strings.Join(r.Roles, "+"))
	}
	if strings.Join(got, " ") != "m6i.xlarge=control plane r6i.xlarge=node group workers m6i.4xlarge=node group models" {
		t.Errorf("compute: %v", got)
	}
	// Compute with no node group launches no worker; EKS builds a default pool and no control plane.
	if reqs := p.plannedInstanceTypes(&types.ClusterSpec{}); len(reqs) != 1 || reqs[0].Type != "m6i.xlarge" {
		t.Errorf("compute, no groups: %+v", reqs)
	}
	p.config.ClusterMode = "managed"
	if reqs := p.plannedInstanceTypes(&types.ClusterSpec{}); len(reqs) != 1 || reqs[0].Type != "r6i.xlarge" || reqs[0].Roles[0] != "workers" {
		t.Errorf("managed, no groups: %+v", reqs)
	}
}
