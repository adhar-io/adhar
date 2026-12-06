package aws

import (
	"fmt"
	"strconv"
	"strings"

	provider "adhar-io/adhar/platform/providers"
)

// awsNodeNaming is how one self-managed AWS cluster names its instances (the
// Name tag) and its Kubernetes nodes.
//
// A cluster built with simple names (platform/providers/node_names.go) tags its
// control plane `<c>-cp-0` and its workers `<c>-<group>-<n>` from 0, and every
// node registers under its Name tag — with an explicit providerID
// `aws:///<az>/<instance-id>`, which is what lets the AWS cloud-controller-manager
// find it. The CCM resolves a node by spec.providerID first and falls back to
// matching the node NAME against the instance's private DNS name only when no
// providerID is set (cloud-provider-aws pkg/providers/v1/instances_v2.go
// getProviderID; ELB targets come from providerIDs too, aws_loadbalancer.go
// findInstancesForELB → mapToAWSInstanceIDsTolerant). A node named `adhar-cp-0`
// with no providerID would be "instance not found" and stay uninitialized.
//
// A cluster built before simple names (`<c>-master-1`, workers from 1, nodes
// named by private DNS name, no providerID) keeps exactly that for every
// machine added to it later: its nodes are never renamed one by one, and a
// scale-up joins a worker exactly the way the old release did.
//
// The scheme is read from the CLOUD — the control plane's Name tag — never from
// local state, because the in-cluster autoscaler has no local state.
type awsNodeNaming struct {
	cluster string
	legacy  bool
}

// awsSimpleNaming is the scheme every NEW cluster is built with.
func awsSimpleNaming(cluster string) awsNodeNaming {
	return awsNodeNaming{cluster: cluster}
}

// awsNamingFromMasters decides an EXISTING cluster's scheme from its control
// plane: simple only when a master's Name tag is `<c>-cp-<n>`. Anything else —
// `<c>-master-<n>`, or no Name tag at all — is the legacy scheme, which is what
// every cluster built before simple names is, and what changes nothing.
func awsNamingFromMasters(cluster string, masters []NodeInfo) awsNodeNaming {
	for _, m := range masters {
		if idx, ok := strings.CutPrefix(m.Name, provider.ControlPlaneNamePrefix(cluster)); ok {
			if _, err := strconv.Atoi(idx); err == nil {
				return awsNodeNaming{cluster: cluster}
			}
		}
	}
	return awsNodeNaming{cluster: cluster, legacy: true}
}

// controlPlaneName is the Name tag of control-plane instance i (0-based).
func (n awsNodeNaming) controlPlaneName(i int) string {
	if n.legacy {
		return fmt.Sprintf("%s-%s-%d", n.cluster, provider.LegacyControlPlaneRole, i+1)
	}
	return provider.ControlPlaneNodeName(n.cluster, i)
}

// group is how one node group's workers are named. Both schemes name a worker
// `<c>-<group>-<n>`; they differ only in where the numbering starts (the legacy
// create path numbered from 1, and its scale plan filled from 1).
func (n awsNodeNaming) group(nodeGroup string) provider.GroupNaming {
	first := 0
	if n.legacy {
		first = 1
	}
	return provider.GroupNaming{Prefix: provider.WorkerNamePrefix(n.cluster, nodeGroup), First: first}
}

// workerName is the Name tag of the i-th (0-based) worker the create path
// makes in a node group.
func (n awsNodeNaming) workerName(nodeGroup string, i int) string {
	g := n.group(nodeGroup)
	return fmt.Sprintf("%s%d", g.Prefix, g.First+i)
}

// nodeName is the Kubernetes node name an instance registers (or registered)
// under: its private DNS name in a legacy cluster, its Name tag in a simple one.
// Either falls back to the other when it is unknown.
func (n awsNodeNaming) nodeName(node NodeInfo) string {
	if n.legacy {
		if node.PrivateDNSName != "" {
			return node.PrivateDNSName
		}
		return node.Name
	}
	if node.Name != "" {
		return node.Name
	}
	return node.PrivateDNSName
}

// awsProviderID is the providerID the AWS CCM reads, `aws:///<az>/<instance-id>`
// (the form cloud-provider-aws itself builds in InstanceID), or "" when either
// part is unknown.
func awsProviderID(node NodeInfo) string {
	az, id := strings.TrimSpace(node.AvailabilityZone), strings.TrimSpace(node.InstanceId)
	if az == "" || id == "" {
		return ""
	}
	return "aws:///" + az + "/" + id
}

// identity is what a node about to join registers as: the kubelet's identity
// and kubeadm's node name, which must agree. A simple-named node without a
// providerID is refused rather than joined: the CCM could never find it, so it
// would stay tainted uninitialized and nothing would schedule on it.
func (n awsNodeNaming) identity(node NodeInfo) (provider.NodeIdentity, string, error) {
	if n.legacy {
		return provider.NodeIdentity{Name: node.PrivateDNSName}, node.PrivateDNSName, nil
	}
	if node.Name == "" {
		return provider.NodeIdentity{}, "", fmt.Errorf("instance %s has no Name tag to register its node under", node.InstanceId)
	}
	id := awsProviderID(node)
	if id == "" {
		return provider.NodeIdentity{}, "", fmt.Errorf("instance %s (%s): availability zone or instance id unknown, so no providerID for the AWS CCM to find it by", node.Name, node.InstanceId)
	}
	return provider.NodeIdentity{Name: node.Name, ProviderID: id}, node.Name, nil
}
