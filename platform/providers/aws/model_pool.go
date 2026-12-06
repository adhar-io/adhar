package aws

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The models node pool on AWS (platform/providers/model_pool.go).

// awsPInstancesQuotaCode is "Running On-Demand P instances", counted in vCPUs,
// 0 on a new account.
const awsPInstancesQuotaCode = "L-417A185B"

// awsOnDemandRegions lists, for a GPU type AWS sells On-Demand only in SOME
// regions, those regions. p5.4xlarge (one H100) is On-Demand in these five;
// elsewhere it is sold as Capacity Blocks, which an always-on models node
// cannot be built from (https://aws.amazon.com/about-aws/whats-new/2025/08/amazon-p5-single-gpu-instances-now-available).
var awsOnDemandRegions = map[string][]string{
	"p5.4xlarge": {"eu-west-2", "ap-south-1", "ap-southeast-3", "ap-northeast-1", "sa-east-1"},
}

// awsStandardFamily reports whether an instance type is metered by "Running
// On-Demand Standard (A, C, D, H, I, M, R, T, Z) instances". The accelerated
// families (P, G, Inf, Trn, DL, F, VT) and X have quotas of their own. An empty
// type is the provider's default worker, which is standard.
func awsStandardFamily(instanceType string) bool {
	t := strings.ToLower(strings.TrimSpace(instanceType))
	if t == "" {
		return true
	}
	for _, accel := range []string{"inf", "trn", "dl", "vt"} {
		if strings.HasPrefix(t, accel) {
			return false
		}
	}
	return strings.ContainsRune("acdhimrtz", rune(t[0]))
}

// awsModelPoolRoot is the root volume of a node of nodeGroup: a models-pool
// node gets at least the pool's size for its instance type (a GPU node's is
// larger: provider.ModelPoolDisk), on gp3 when the configured type is a
// magnetic one (standard, st1, sc1), so its model cache never sits on HDD.
func awsModelPoolRoot(nodeGroup, instanceType string, size int32, volType ec2types.VolumeType) (int32, ec2types.VolumeType) {
	gb, dt, ok := provider.ModelPoolDisk("aws", nodeGroup, instanceType)
	if !ok {
		return size, volType
	}
	if size < gb {
		size = gb
	}
	switch volType {
	case ec2types.VolumeTypeStandard, ec2types.VolumeTypeSt1, ec2types.VolumeTypeSc1:
		volType = ec2types.VolumeType(dt)
	}
	return size, volType
}

// awsGPUQuotaInputs is what the probe read.
type awsGPUQuotaInputs struct {
	region string
	// offered: some AZ of the region lists the type; offeredKnown false = unread.
	offered, offeredKnown bool
	// limit is the P-instances quota in vCPUs; limitKnown false = unread.
	limit      float64
	limitKnown bool
}

// awsGPUQuotaVerdict decides from what was read.
func awsGPUQuotaVerdict(m provider.ModelMachine, nodes int, in awsGPUQuotaInputs) provider.GPUQuota {
	need := float64(provider.QuotaUnits("aws", m, nodes))
	if regions, limited := awsOnDemandRegions[m.Type]; limited && !contains(regions, in.region) {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("%s is sold On-Demand only in %s; in %s it is Capacity Blocks only",
				m.Type, strings.Join(regions, ", "), in.region)}
	}
	if in.offeredKnown && !in.offered {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("%s is not offered in any availability zone of %s", m.Type, in.region)}
	}
	if !in.limitKnown {
		return provider.GPUQuota{Status: provider.GPUQuotaUnknown, Quota: m.Quota,
			Detail: "could not read " + awsPInstancesQuotaCode + " in " + in.region}
	}
	if in.limit < need {
		return provider.GPUQuota{Status: provider.GPUQuotaUnavailable, Quota: m.Quota,
			Detail: fmt.Sprintf("%s is %.0f vCPU in %s, need %.0f", awsPInstancesQuotaCode, in.limit, in.region, need)}
	}
	return provider.GPUQuota{Status: provider.GPUQuotaAvailable, Quota: m.Quota,
		Detail: fmt.Sprintf("%s allows %.0f vCPU in %s (need %.0f)", awsPInstancesQuotaCode, in.limit, in.region, need)}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ProbeGPUQuota implements provider.GPUQuotaProber. Read-only:
// DescribeInstanceTypeOfferings and servicequotas:GetServiceQuota.
func (p *Provider) ProbeGPUQuota(ctx context.Context, m provider.ModelMachine, nodes int) provider.GPUQuota {
	in := awsGPUQuotaInputs{region: p.config.Region}
	if p.ec2Client != nil {
		out, err := p.ec2Client.DescribeInstanceTypeOfferings(ctx, &ec2.DescribeInstanceTypeOfferingsInput{
			LocationType: ec2types.LocationTypeAvailabilityZone,
			Filters:      []ec2types.Filter{{Name: aws.String("instance-type"), Values: []string{m.Type}}},
		})
		if err == nil {
			in.offered, in.offeredKnown = len(out.InstanceTypeOfferings) > 0, true
		}
	}
	if p.quotaClient != nil {
		q, err := p.quotaClient.GetServiceQuota(ctx, &servicequotas.GetServiceQuotaInput{
			ServiceCode: aws.String(ec2ServiceQuotaCode), QuotaCode: aws.String(awsPInstancesQuotaCode)})
		if err == nil && q.Quota != nil && q.Quota.Value != nil {
			in.limit, in.limitKnown = *q.Quota.Value, true
		}
	}
	return awsGPUQuotaVerdict(m, nodes, in)
}

// eksModelPoolNodegroup shapes an EKS node group for the models pool: its own
// disk (EKS's default is 20 GiB, which cannot hold one model) and, for a GPU
// type, the NVIDIA-accelerated AL2023 AMI — driver and container toolkit, but
// no device plugin, which `adhar up` applies (provider.NeedsNVIDIADevicePlugin).
func eksModelPoolNodegroup(in *eks.CreateNodegroupInput, ng *types.NodeGroupSpec, instanceType string) {
	if ng.DiskSizeGB > 0 {
		in.DiskSize = aws.Int32(ng.DiskSizeGB)
	}
	if ng.GPUs > 0 || awsGPUFamily(instanceType) {
		in.AmiType = ekstypes.AMITypesAl2023X8664Nvidia
	}
}

// awsGPUFamily reports whether an instance type carries an NVIDIA GPU: the P
// and G families (p5, p4de, g6e…).
func awsGPUFamily(instanceType string) bool {
	t := strings.ToLower(strings.TrimSpace(instanceType))
	return len(t) > 1 && (t[0] == 'p' || t[0] == 'g') && t[1] >= '0' && t[1] <= '9'
}

// ProbeClusterQuota implements provider.ClusterQuotaProber: the preflight's
// vCPU quota check (Running On-Demand Standard, the cluster at full size) on a
// spec, read-only. A GPU node is not in it (awsStandardFamily): its P quota is
// ProbeGPUQuota's.
func (p *Provider) ProbeClusterQuota(ctx context.Context, spec *types.ClusterSpec) provider.GPUQuota {
	return provider.QuotaAnswerFromCheck(p.preflightQuota(ctx, spec))
}
