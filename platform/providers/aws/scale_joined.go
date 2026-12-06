package aws

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
)

// awsWorkerVMs is one node group's instances (keyed by Name tag) as a scale
// decision sees them. A node on AWS is named by the instance's private DNS
// name (ip-10-…), never its Name tag, so the planner can only find it by
// address: the private IP the kubelet registers with is always included. An
// instance with no LaunchTime is Young: never discard what you cannot date.
func awsWorkerVMs(prefix string, members map[string]NodeInfo, now time.Time) []provider.WorkerVM {
	names := make([]string, 0, len(members))
	for name := range members {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	vms := make([]provider.WorkerVM, 0, len(names))
	for _, name := range names {
		n := members[name]
		var addrs []string
		for _, a := range []string{n.PrivateIP, n.PublicIP, n.PrivateDNSName} {
			if a != "" {
				addrs = append(addrs, a)
			}
		}
		vms = append(vms, provider.WorkerVM{
			Name:  name,
			Addrs: addrs,
			Young: n.CreatedAt.IsZero() || now.Sub(n.CreatedAt) < provider.OrphanGrace,
		})
	}
	return vms
}

// awsRegisteredNodeName is the Kubernetes node name a worker instance is
// registered under, as the control plane reports it (found by address, so a
// legacy node's private DNS name and a simple node's Name tag are both right),
// falling back to the name the cluster's scheme gives it when the control plane
// could not be asked.
func awsRegisteredNodeName(joined provider.JoinedNodes, naming awsNodeNaming, n NodeInfo) string {
	if name := joined.NodeName(n.Name, n.PrivateIP, n.PublicIP, n.PrivateDNSName); name != "" {
		return name
	}
	return naming.nodeName(n)
}

// prepareAndJoinAWSWorker takes a fresh instance through node prep, the
// external cloud-provider kubelet flags and kubeadm join, registering it under
// the name its cluster's scheme gives it (awsNodeNaming.identity): the Name tag
// with a providerID, or — in a cluster built before simple names — its private
// DNS name.
//
// The EBS CSI driver is a platform addon on AWS, so a worker carries the CSI
// startup taint until its CSINode registers; no cloud-controller-manager is
// installed yet (docs/PROVIDERS.md). externalCCM MUST be true, exactly as it is
// for a worker created by `adhar up` (provider_cluster.go). It was false, and
// the whole chain downstream of it failed silently:
//
//	no --cloud-provider=external  ->  kubelet registers with no
//	uninitialized taint, so the CCM never touches the node  ->
//	.spec.providerID stays empty  ->  the EBS CSI node plugin cannot
//	identify its instance ("node providerID empty, cannot parse", after
//	IMDS also times out on the pod network) and crash-loops  ->  no
//	CSINode object is published  ->  the autoscaler never lifts
//	node.adhar.io/csi-not-ready:NoSchedule.
//
// The visible result is an autoscaled node that is Ready and completely EMPTY
// while pods stay Pending: measured at 5 nodes with two sitting at 3% CPU and
// 27 pods unschedulable.
func prepareAndJoinAWSWorker(ctx context.Context, signer ssh.Signer, node *NodeInfo, joinCmd string, naming awsNodeNaming) error {
	id, nodeName, err := naming.identity(*node)
	if err != nil {
		return err
	}
	if err := provider.WaitForNodePrep(ctx, signer, awsSSHUser, node.PublicIP, 15*time.Minute); err != nil {
		return fmt.Errorf("not ready: %w", err)
	}
	if err := provider.EnableWorkerKubelet(signer, awsSSHUser, node.PublicIP, node.PrivateIP, true, true, provider.WorkerRegistration(node.Name), id); err != nil {
		return err
	}
	return provider.KubeadmJoinWorker(signer, awsSSHUser, node.PublicIP, joinCmd, nodeName)
}

// instanceZone is an instance's availability zone, "" when EC2 did not say.
func instanceZone(inst ec2types.Instance) string {
	if inst.Placement == nil {
		return ""
	}
	return aws.ToString(inst.Placement.AvailabilityZone)
}
