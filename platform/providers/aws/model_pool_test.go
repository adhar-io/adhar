package aws

import (
	"strings"
	"testing"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

func TestAWSGPUQuotaVerdict(t *testing.T) {
	p5, _ := provider.ModelMachineFor("aws", "p5.4xlarge")
	ok := awsGPUQuotaInputs{region: "eu-west-2", offered: true, offeredKnown: true, limit: 16, limitKnown: true}
	if q := awsGPUQuotaVerdict(p5, 1, ok); q.Status != provider.GPUQuotaAvailable {
		t.Fatalf("16 vCPU of P quota in London: %+v", q)
	}
	// us-east-1 sells p5.4xlarge as Capacity Blocks only: no always-on node.
	us := ok
	us.region = "us-east-1"
	if q := awsGPUQuotaVerdict(p5, 1, us); q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, "Capacity Blocks") {
		t.Errorf("us-east-1: %+v", q)
	}
	zero := ok
	zero.limit = 0
	if q := awsGPUQuotaVerdict(p5, 1, zero); q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, awsPInstancesQuotaCode) {
		t.Errorf("a new account's P quota (0): %+v", q)
	}
	if q := awsGPUQuotaVerdict(p5, 2, ok); q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, "need 32") {
		t.Errorf("two p5.4xlarge on 16 vCPU: %+v", q)
	}
	unread := ok
	unread.limitKnown = false
	if q := awsGPUQuotaVerdict(p5, 1, unread); q.Status != provider.GPUQuotaUnknown {
		t.Errorf("unread quota: %+v", q)
	}
	notOffered := ok
	notOffered.offered = false
	if q := awsGPUQuotaVerdict(p5, 1, notOffered); q.Status != provider.GPUQuotaUnavailable {
		t.Errorf("not offered: %+v", q)
	}
}

// The P family has its own quota: counted against Running On-Demand Standard,
// a GPU models node made the standard preflight refuse clusters that fit.
func TestGPUNodesAreNotChargedToTheStandardQuota(t *testing.T) {
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1, InstanceType: "m6i.xlarge"}, NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2, InstanceType: "r6i.xlarge"},
		{Name: globals.ModelNodeGroupName, Replicas: 1, InstanceType: "p5.4xlarge"},
	}}
	if got := neededVCPUs(spec); got != 12 {
		t.Errorf("standard vCPU need = %d, want 12 (the p5's 16 are P-quota)", got)
	}
	if got := plannedNodeCount(spec); got != 3 {
		t.Errorf("standard node count = %d, want 3", got)
	}
	spec.NodeGroups[1].InstanceType = "r6i.2xlarge" // a CPU models node IS standard
	if got := neededVCPUs(spec); got != 20 {
		t.Errorf("with a CPU models node the standard need = %d, want 20", got)
	}
	for typ, want := range map[string]bool{"r6i.2xlarge": true, "m6i.xlarge": true, "t3.medium": true, "": true,
		"p5.4xlarge": false, "g6e.xlarge": false, "inf2.xlarge": false, "dl1.24xlarge": false, "trn1.2xlarge": false, "x2idn.16xlarge": false} {
		if got := awsStandardFamily(typ); got != want {
			t.Errorf("awsStandardFamily(%q) = %v, want %v", typ, got, want)
		}
	}
}

func TestTheModelsNodeRootVolumeIsLargeAndSSD(t *testing.T) {
	size, vt := awsModelPoolRoot(globals.ModelNodeGroupName, "p5.4xlarge", 100, ec2types.VolumeTypeSt1)
	if size != 200 || vt != ec2types.VolumeTypeGp3 {
		t.Errorf("GPU models root = %d %s, want 200 gp3", size, vt)
	}
	if size, vt := awsModelPoolRoot(globals.ModelNodeGroupName, "r6i.2xlarge", 50, ec2types.VolumeTypeSt1); size != 100 || vt != ec2types.VolumeTypeGp3 {
		t.Errorf("CPU models root = %d %s, want 100 gp3", size, vt)
	}
	if size, vt := awsModelPoolRoot(globals.ModelNodeGroupName, "p5.4xlarge", 256, ec2types.VolumeTypeIo2); size != 256 || vt != ec2types.VolumeTypeIo2 {
		t.Errorf("a larger SSD root was shrunk or changed: %d %s", size, vt)
	}
	if size, vt := awsModelPoolRoot("workers", "r6i.2xlarge", 100, ec2types.VolumeTypeSt1); size != 100 || vt != ec2types.VolumeTypeSt1 {
		t.Errorf("a general worker's root changed: %d %s", size, vt)
	}
}

func TestEKSModelsNodegroupUsesTheNVIDIAAMIAndItsDisk(t *testing.T) {
	in := &eks.CreateNodegroupInput{}
	eksModelPoolNodegroup(in, &types.NodeGroupSpec{Name: globals.ModelNodeGroupName, DiskSizeGB: 200, GPUs: 1}, "p5.4xlarge")
	if in.AmiType != ekstypes.AMITypesAl2023X8664Nvidia || in.DiskSize == nil || *in.DiskSize != 200 {
		t.Errorf("GPU node group: ami=%s disk=%v", in.AmiType, in.DiskSize)
	}
	in = &eks.CreateNodegroupInput{}
	eksModelPoolNodegroup(in, &types.NodeGroupSpec{Name: globals.ModelNodeGroupName, DiskSizeGB: 200}, "r6i.2xlarge")
	if in.AmiType != "" {
		t.Errorf("a CPU node group got %s", in.AmiType)
	}
}

// A 16-vCPU Standard quota holds the general cluster (12) but not the models
// CPU node beside it (20): placement auto must read that as "skip".
func TestAWSClusterQuotaShortWithTheModelsNode(t *testing.T) {
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1, InstanceType: "m6i.xlarge"}, NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2, InstanceType: "r6i.xlarge"},
		{Name: globals.ModelNodeGroupName, Replicas: 1, InstanceType: "r6i.2xlarge"},
	}}
	q := provider.QuotaAnswerFromCheck(provider.QuotaCheck("EC2 vCPU quota", 16, float64(neededVCPUs(spec)), "vCPU", "raise L-1216C47A"))
	if q.Status != provider.GPUQuotaUnavailable || !strings.Contains(q.Detail, "limit is 16") || !strings.Contains(q.Detail, "needs 20") {
		t.Errorf("answer: %+v", q)
	}
}
