/*
Copyright 2026 The Adhar Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package adharplatform

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"adhar-io/adhar/globals"
)

// On Civo's managed k3s the k3s SERVER — API server, controllers, datastore —
// may or may not run on one of the cluster's own nodes, and the platform must
// keep its pods off it only when it does.
//
// This used to be decided by address: the one node with an ExternalIP is the
// node whose public IP Civo publishes as `master_ip` and `api_endpoint`, and
// the 2026-10-15 run read that as "the control plane is ON that node". It was
// never observed, and on 2026-12-14 it was observed NOT to be: on a 1.35.0-k3s1
// cluster in mum1 that node ran `k3s agent`, nothing on it listened on :6443,
// and every node's agent load balancer pointed at the server on 192.168.1.2 —
// an address none of the cluster's nodes holds, a control plane Civo hosts in
// its own infrastructure. The address rule therefore tainted an ordinary
// worker (that day the 64 GB models node), and the provider bought an extra
// instance on every scale-up to make up for it.
//
// So the server is identified the way k3s identifies it: k3s labels every node
// it runs a server on `node-role.kubernetes.io/control-plane=true` at
// registration. A node carrying that label (value "true", which is k3s's; the
// reservation below writes "") is tainted
// `node-role.kubernetes.io/control-plane:NoSchedule` before anything is
// installed, so a cluster whose server DOES share a node with the platform is
// still protected; a cluster with no such node has its control plane hosted
// and nothing is reserved. Civo's own DaemonSets (Cilium, CSI) tolerate the
// taint as DaemonSets do.
//
// Only for `provider: civo` in `clusterMode: managed`: on EKS/AKS/GKE/DOKS the
// control plane is genuinely hosted and no node is special; on compute mode
// kubeadm already did this; on a provided cluster the nodes are not ours.

const (
	controlPlaneTaintKey   = "node-role.kubernetes.io/control-plane"
	controlPlaneRoleLabel  = "node-role.kubernetes.io/control-plane"
	civoProviderName       = "civo"
	controlPlaneAnnotation = "adhar.io/control-plane-reserved"
	// k3sMasterRoleLabel is the older role label k3s sets beside the
	// control-plane one on every server node.
	k3sMasterRoleLabel = "node-role.kubernetes.io/master"
)

// managedControlPlaneOnNodes reports whether this cluster's managed control
// plane runs on one of its own nodes, so that node must be kept for it.
func managedControlPlaneOnNodes(providerName, clusterMode string) bool {
	return providerName == civoProviderName && clusterMode == "managed"
}

// controlPlaneReserveWait bounds how long the foundation install waits for the
// cluster's nodes to register, so that a k3s server among them can be
// recognised before anything is scheduled. Past it the install proceeds
// unprotected rather than never, and says so.
const controlPlaneReserveWait = 5 * time.Minute

// reserveManagedControlPlaneNode taints and labels every node k3s runs a
// server on. Idempotent; a cluster with no such node (its control plane is
// hosted) or whose provider hosts its control plane is left alone.
//
// pending reports that no node has registered yet, so whether the server shares
// a node cannot be known; the caller must not install anything until it can,
// because NoSchedule does not move what already landed (on 2026-10-20 Argo CD,
// Gitea, Crossplane and Falco were scheduled two minutes before a reservation).
func (r *AdharPlatformReconciler) reserveManagedControlPlaneNode(ctx context.Context) (pending bool, err error) {
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace}
	if err := r.Get(ctx, key, cm); err != nil {
		return false, nil // no spec: nothing is known about the cloud, nothing to reserve
	}
	if !managedControlPlaneOnNodes(cm.Data["provider"], cm.Data[globals.ClusterSpecClusterModeKey]) {
		return false, nil
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return true, fmt.Errorf("listing nodes to find a k3s server among them: %w", err)
	}
	if len(nodes.Items) == 0 {
		return true, nil
	}
	logger := log.FromContext(ctx)
	for _, server := range k3sServerNodes(nodes.Items) {
		if hasControlPlaneTaint(server) {
			continue
		}
		patch := client.MergeFrom(server.DeepCopy())
		server.Spec.Taints = append(server.Spec.Taints, corev1.Taint{Key: controlPlaneTaintKey, Effect: corev1.TaintEffectNoSchedule})
		if server.Annotations == nil {
			server.Annotations = map[string]string{}
		}
		server.Annotations[controlPlaneAnnotation] = "the managed control plane (k3s server) runs here; platform pods are kept off it"
		if err := r.Patch(ctx, server, patch); err != nil {
			return true, fmt.Errorf("tainting the control-plane node %s: %w", server.Name, err)
		}
		logger.Info("Reserved a node that runs the managed k3s server", "node", server.Name)
	}
	return false, nil
}

// k3sServerNodes returns the nodes k3s itself labelled as running a server.
// Which node holds the cluster's public address says nothing about it: on
// Civo that node is an agent like the others (see the comment above).
func k3sServerNodes(nodes []corev1.Node) []*corev1.Node {
	var servers []*corev1.Node
	for i := range nodes {
		l := nodes[i].Labels
		if l[controlPlaneRoleLabel] == "true" || l[k3sMasterRoleLabel] == "true" {
			servers = append(servers, &nodes[i])
		}
	}
	return servers
}

func hasControlPlaneTaint(n *corev1.Node) bool {
	for _, t := range n.Spec.Taints {
		if t.Key == controlPlaneTaintKey && t.Effect == corev1.TaintEffectNoSchedule {
			return true
		}
	}
	return false
}
