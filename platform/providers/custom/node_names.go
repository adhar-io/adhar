package custom

import (
	provider "adhar-io/adhar/platform/providers"
)

// customWorkerGroup is the custom provider's single node group.
const customWorkerGroup = "workers"

// hostNodeNames decides the node names the custom provider's hosts join under.
//
// The hosts are the operator's own machines, so their hostnames are whatever
// the operator chose; the cluster's NODES still take the simple names every
// compute-mode provider uses (provider.ControlPlaneNodeName /
// provider.WorkerNodeName: `<cluster>-cp-0`, `<cluster>-workers-<n>`), given to
// kubeadm as --node-name, which writes the kubelet's --hostname-override itself.
// There is no instance and no CCM here, and membership and retirement already
// go by ADDRESS (JoinedNodes.Has, NodeNameForIP), so nothing maps a node back to
// a host by name.
//
// A cluster built before simple names has a control plane registered under its
// host's hostname; it keeps that scheme, and every host joined to it later
// joins under its own hostname too (an empty name: kubeadm's default) — so an
// existing cluster is never half-renamed. A new worker never takes a name a
// node already holds: the lowest index no registered node uses.
//
// master is "" for a legacy cluster; workers maps each not-yet-joined worker
// IP to its name, and is empty for a legacy cluster.
func hostNodeNames(cluster, masterIP string, workerIPs []string, joined provider.JoinedNodes) (master string, workers map[string]string) {
	workers = map[string]string{}
	cp := provider.ControlPlaneNodeName(cluster, 0)
	if registered := joined.NodeAt[masterIP]; registered != "" && registered != cp {
		return "", workers
	}
	var pending []string
	for _, ip := range workerIPs {
		if !joined.Has("", ip) {
			pending = append(pending, ip)
		}
	}
	group := provider.GroupNaming{Prefix: provider.WorkerNamePrefix(cluster, customWorkerGroup), First: 0}
	var existing []string
	for name := range joined.Names {
		if group.IsMember(name) {
			existing = append(existing, name)
		}
	}
	add, _ := group.Plan(existing, len(existing)+len(pending))
	for i, ip := range pending {
		workers[ip] = add[i]
	}
	return cp, workers
}
