package gcp

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"

	"adhar-io/adhar/platform/config"
	provider "adhar-io/adhar/platform/providers"
)

// gcpPrimaryNodeGroup is the group UpdateCluster's flat worker count grows.
const gcpPrimaryNodeGroup = config.PrimaryNodeGroupName

// Machine and node names on a GCP compute-mode cluster (shared scheme:
// platform/providers/node_names.go).
//
//	simple (new clusters)   <cluster>-cp-<n>       <cluster>-<group>-<n>
//	legacy (built before)   <cluster>-master-<n>   <cluster>-worker-<group>-<n>
//
// Under the simple scheme the Kubernetes node carries the instance name
// exactly: kubeadm gets it as the node name and the kubelet as
// --hostname-override, so GCE's own hostname (<instance>.<zone>.c.<project>.internal)
// never becomes the node name. Node name == instance name is load-bearing on
// GCP: the GCE CCM builds the external load balancer's target pool from
// getInstancesByNames(nodeNames(nodes)), canonicalising each node name by
// dropping everything after the first dot — a node that is not named after its
// instance is left out of the Gateway's pool. No providerID is needed.
//
// A legacy cluster keeps its scheme for every machine added to it (a re-run of
// `adhar up`, `adhar cluster scale`, the in-cluster autoscaler), with exactly
// the kubelet and kubeadm arguments it always had: its nodes registered under
// their FQDN, and a renamed sibling would gain nothing and risk a duplicate.
// The scheme is read from the CONTROL-PLANE INSTANCE that exists in the cloud
// (gcpNamingFor / clusterUsesLegacyNames), never from local state alone.

// gcpNaming is how one cluster names its machines.
type gcpNaming struct {
	cluster string
	legacy  bool
}

// gcpLegacyControlPlanePrefix is "<cluster>-master-".
func gcpLegacyControlPlanePrefix(cluster string) string {
	return cluster + "-" + provider.LegacyControlPlaneRole + "-"
}

// gcpLegacyWorkerPrefix is "<cluster>-worker-<group>-".
func gcpLegacyWorkerPrefix(cluster, group string) string {
	return cluster + "-worker-" + group + "-"
}

// controlPlane is the i-th control-plane instance's name.
func (n gcpNaming) controlPlane(i int) string {
	if n.legacy {
		return gcpLegacyControlPlanePrefix(n.cluster) + strconv.Itoa(i)
	}
	return provider.ControlPlaneNodeName(n.cluster, i)
}

// worker is the i-th worker instance's name in a group.
func (n gcpNaming) worker(group string, i int) string {
	if n.legacy {
		return gcpLegacyWorkerPrefix(n.cluster, group) + strconv.Itoa(i)
	}
	return provider.WorkerNodeName(n.cluster, group, i)
}

// group is how a node group's members are recognised and new ones named:
// this scheme's prefix for new machines, the other scheme's as well for
// membership, so a group carrying both forms is counted once per machine.
// A legacy group keeps planning new indices from 1, as it always has.
func (n gcpNaming) group(group string) provider.GroupNaming {
	simple, legacy := provider.WorkerNamePrefix(n.cluster, group), gcpLegacyWorkerPrefix(n.cluster, group)
	if n.legacy {
		return provider.GroupNaming{Prefix: legacy, First: 1, Also: []string{simple}}
	}
	return provider.GroupNaming{Prefix: simple, First: 0, Also: []string{legacy}}
}

// identity is what the kubelet of a machine of this cluster registers under:
// the instance name under the simple scheme, nothing (the machine's own
// hostname, as before) under the legacy one.
func (n gcpNaming) identity(instance string) []provider.NodeIdentity {
	if n.legacy || instance == "" {
		return nil
	}
	return []provider.NodeIdentity{{Name: instance}}
}

// kubeadmName is kubeadm's --node-name for a machine, matching identity.
func (n gcpNaming) kubeadmName(instance string) []string {
	if n.legacy || instance == "" {
		return nil
	}
	return []string{instance}
}

// isLegacyControlPlane reports whether an instance is this cluster's control
// plane under the LEGACY name.
func isLegacyControlPlane(cluster, instance string) bool {
	return provider.IsControlPlaneMachine(cluster, instance, gcpLegacyControlPlanePrefix(cluster)) &&
		!provider.IsControlPlaneMachine(cluster, instance)
}

// isGCPControlPlane reports whether an instance is this cluster's control
// plane under either scheme.
func isGCPControlPlane(cluster, instance string) bool {
	return provider.IsControlPlaneMachine(cluster, instance, gcpLegacyControlPlanePrefix(cluster))
}

// gcpNamingFor reads a cluster's scheme from its control-plane instances: a
// cluster whose control plane is `<cluster>-master-<n>` is legacy. A cluster
// with none (not built yet) takes the simple scheme.
func gcpNamingFor(cluster string, masters []NodeInfo) gcpNaming {
	for _, m := range masters {
		if isLegacyControlPlane(cluster, m.InstanceName) {
			return gcpNaming{cluster: cluster, legacy: true}
		}
	}
	return gcpNaming{cluster: cluster}
}

// isGCPWorkerName reports whether an instance name is a worker's name for this
// cluster under either scheme: `<cluster>-worker-<…>` (legacy) or
// `<cluster>-<group>-<n>` that is not the control plane. Membership of the
// CLUSTER is decided separately (instanceBelongsToCluster, by tag): the simple
// form alone cannot tell cluster `adhar`'s group `dev-x` from cluster
// `adhar-dev`'s group `x`.
func isGCPWorkerName(cluster, instance string) bool {
	if isGCPControlPlane(cluster, instance) {
		return false
	}
	if strings.HasPrefix(instance, cluster+"-worker-") {
		return true
	}
	rest, ok := strings.CutPrefix(instance, cluster+"-")
	if !ok {
		return false
	}
	i := strings.LastIndex(rest, "-")
	if i <= 0 {
		return false
	}
	_, err := strconv.Atoi(rest[i+1:])
	return err == nil
}

// controlPlaneCandidates are the names a cluster's control plane may carry,
// simple first: every replica a control plane may have (provider.
// MaxControlPlanes — a highly available cluster of five or seven has members
// past index 3, and a rediscovered cluster missing them would be upgraded and
// scaled without them), under both schemes.
func controlPlaneCandidates(cluster string) []string {
	var out []string
	for _, legacy := range []bool{false, true} {
		n := gcpNaming{cluster: cluster, legacy: legacy}
		for i := 0; i < provider.MaxControlPlanes; i++ {
			out = append(out, n.controlPlane(i))
		}
	}
	return out
}

// clusterUsesLegacyNames reports whether a control-plane instance of this
// cluster already exists under the legacy name. CreateCluster asks it before
// naming anything: a re-run against a cluster built before simple names must
// not create `<cluster>-cp-0` — a second control plane running `kubeadm init`
// — nor a second set of workers beside the old ones.
//
// It fails CLOSED: only "not found" for every candidate means "no legacy
// control plane". Any other answer (an expired credential, a timeout) is an
// error, because guessing "new" on a legacy cluster is the one wrong guess that
// builds a second cluster.
func (p *Provider) clusterUsesLegacyNames(ctx context.Context, cluster, zone string) (bool, error) {
	if p.instanceClient == nil {
		return false, nil
	}
	legacy := gcpNaming{cluster: cluster, legacy: true}
	for i := 0; i < provider.MaxControlPlanes; i++ {
		_, err := p.instanceClient.Get(ctx, &computepb.GetInstanceRequest{
			Project:  p.config.ProjectID,
			Zone:     zone,
			Instance: legacy.controlPlane(i),
		})
		if found, ferr := controlPlaneLookup(legacy.controlPlane(i), err); found || ferr != nil {
			return found, ferr
		}
	}
	return false, nil
}

// controlPlaneLookup reads one control-plane lookup: found, not there (404), or
// unknown — which is an error, never "not there".
func controlPlaneLookup(name string, err error) (bool, error) {
	switch {
	case err == nil:
		return true, nil
	case isNotFound(err):
		return false, nil
	}
	return false, fmt.Errorf("checking for an existing control plane %s: %w", name, err)
}

// retireNodeName is the NODE a worker instance being removed is drained under:
// the node registered at one of its addresses (a legacy node's name is GCE's
// FQDN), else the node of that name or its FQDN form. "" when the instance
// never became a node — there is then nothing to drain, and draining the
// instance name could hit a different node that shares it.
func retireNodeName(joined provider.JoinedNodes, instance string, workers []NodeInfo) string {
	var addrs []string
	for _, w := range workers {
		if w.InstanceName == instance {
			addrs = append(addrs, w.PrivateIP, w.PublicIP)
		}
	}
	if len(joined.Names) == 0 {
		// The control plane could not be asked: drain by the instance name, as
		// before (on a simple-named cluster that IS the node name).
		return instance
	}
	return joined.NodeName(instance, addrs...)
}

// isModelsWorker reports whether an instance is a models-pool node under either
// scheme (`<cluster>-models-<n>` or `<cluster>-worker-models-<n>`).
func isModelsWorker(instance string) bool {
	return provider.IsModelPoolMachine(instance)
}
