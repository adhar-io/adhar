/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package azure

// Highly available control planes in compute mode: several `<cluster>-cp-<n>`
// VMs running stacked etcd behind the API load balancer (api_loadbalancer.go),
// bootstrapped by the shared provider.BootstrapHAControlPlane.
//
// A cluster is treated as highly available when the spec asks for more than one
// control plane OR the API load balancer's address already exists: a cluster
// built highly available keeps reaching its API through that address even if a
// later spec says one, and the quorum rules (ValidateControlPlaneRemoval) refuse
// shrinking it to one anyway.

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// controlPlaneIPKey is the cluster metadata key holding a control plane's
// PUBLIC address — what the CLI reaches over SSH. On a single control plane the
// API endpoint already is that address; on a highly available one the endpoint
// is the API load balancer, which forwards 6443 and nothing else, so SSH to it
// would hang.
const controlPlaneIPKey = "controlPlaneIP"

// controlPlaneIndex is the trailing index of a control-plane VM name.
func controlPlaneIndex(vm string) int {
	i := strings.LastIndex(vm, "-")
	if i < 0 {
		return -1
	}
	n, err := strconv.Atoi(vm[i+1:])
	if err != nil {
		return -1
	}
	return n
}

// planControlPlanes decides what a (re-)run of `adhar up` does to the control
// planes the resource group already holds, BEFORE any new VM is created: it
// returns the control planes to retire (highest index first) or refuses.
//
// createMasterNodes always builds `<cluster>-cp-0` … `<cluster>-cp-<desired-1>`
// (existing ones are re-applied, missing ones created and later joined), so
// growing needs nothing here. Shrinking retires every control plane at an index
// of desired or above, and only as many as etcd's quorum allows in one go.
//
// A cluster that has control planes but no API load balancer was built with a
// single control plane on its own address, and its certificates and every
// kubeconfig name that address: it cannot be moved behind a load balancer in
// place, so asking it for more control planes is refused here, before a single
// billable VM is created, rather than by BootstrapHAControlPlane afterwards.
func planControlPlanes(naming vmNaming, existing []string, desired int, haEndpoint bool) ([]string, error) {
	seen := map[string]bool{}
	var current []string
	for _, vm := range existing {
		if naming.isControlPlane(vm) && !seen[vm] {
			seen[vm] = true
			current = append(current, vm)
		}
	}
	if desired > 1 && len(current) > 0 && !haEndpoint {
		return nil, fmt.Errorf("cluster %s already has %d control plane(s) reached on a machine's own address and no API "+
			"load balancer (%s): a cluster built with one control plane cannot be made highly available in place, "+
			"because its certificates and every kubeconfig name that address. Build a new cluster with "+
			"controlPlane.replicas: %d, or keep this one at %d", naming.cluster, len(current),
			apiLoadBalancerName(naming.cluster), desired, len(current))
	}
	var remove []string
	for _, vm := range current {
		if controlPlaneIndex(vm) >= desired {
			remove = append(remove, vm)
		}
	}
	if len(remove) == 0 {
		return nil, nil
	}
	if err := provider.ValidateControlPlaneRemoval(len(current), len(remove)); err != nil {
		return nil, fmt.Errorf("cluster %s: %w; shrink it a step at a time (re-run with an odd count each time)", naming.cluster, err)
	}
	sort.Slice(remove, func(a, b int) bool { return controlPlaneIndex(remove[a]) > controlPlaneIndex(remove[b]) })
	return remove, nil
}

// existingControlPlanes lists the control-plane VMs of this cluster that the
// resource group holds. A VM tagged for ANOTHER cluster is never counted, even
// when its name would parse.
func (p *Provider) existingControlPlanes(ctx context.Context, rg string, naming vmNaming) ([]string, error) {
	api, err := p.volumeClient()
	if err != nil {
		return nil, err
	}
	vms, err := api.listVMsInGroup(ctx, rg)
	if err != nil {
		return nil, fmt.Errorf("listing the VMs in resource group %s to count cluster %s's control planes: %w", rg, naming.cluster, err)
	}
	var out []string
	for _, vm := range vms {
		if vm == nil || vm.Name == nil {
			continue
		}
		if c := tagValue(vm.Tags, azureClusterTag); c != "" && c != naming.cluster {
			continue
		}
		if naming.isControlPlane(*vm.Name) {
			out = append(out, *vm.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// haMachines turns the control-plane VMs into BootstrapHAControlPlane's
// machines: cp-0 first (it runs `kubeadm init`), each advertising its private
// address and registering under its VM name on a simple-named cluster.
func haMachines(nodes []NodeInfo, naming vmNaming) []provider.ControlPlaneMachine {
	sorted := append([]NodeInfo(nil), nodes...)
	sort.SliceStable(sorted, func(a, b int) bool {
		return controlPlaneIndex(sorted[a].VMName) < controlPlaneIndex(sorted[b].VMName)
	})
	out := make([]provider.ControlPlaneMachine, 0, len(sorted))
	for _, n := range sorted {
		m := provider.ControlPlaneMachine{Name: n.VMName, PublicIP: n.PublicIP, PrivateIP: n.PrivateIP}
		if names := naming.nodeName(n.VMName); len(names) > 0 {
			m.NodeName = names[0]
		}
		out = append(out, m)
	}
	return out
}

// bootstrapHAControlPlanes builds (or finishes) the highly available control
// plane behind the API load balancer and returns the worker join command, which
// names the load balancer.
func (p *Provider) bootstrapHAControlPlanes(ctx context.Context, signer ssh.Signer, spec *types.ClusterSpec, infra *ClusterInfrastructure) (string, error) {
	naming := infra.naming
	machines := haMachines(infra.MasterNodes, naming)
	for _, m := range machines {
		if m.PublicIP == "" {
			return "", fmt.Errorf("control-plane VM %s has no public IP", m.Name)
		}
	}
	rg := infra.ResourceGroupName
	return provider.BootstrapHAControlPlane(ctx, signer, azureSSHUser, provider.HAControlPlaneBootstrap{
		Endpoint:           infra.APIAddress,
		Machines:           machines,
		PodCIDR:            provider.PodCIDROrDefault(spec),
		APIServerExtraArgs: spec.ControlPlane.APIServer.ExtraArgs,
		// External cloud provider on every control plane, exactly as the
		// single control plane gets it.
		Prepare: func(master provider.ControlPlaneMachine) error {
			return provider.EnableExternalCloudProvider(signer, azureSSHUser, master.PublicIP, master.PrivateIP, true, false, naming.identity(master.Name)...)
		},
		AddBackend: func(ctx context.Context, m provider.ControlPlaneMachine) error {
			return p.addAPIBackend(ctx, rg, naming.cluster, m.Name)
		},
	})
}

// retireControlPlanes takes the planned control planes out of a running highly
// available cluster: etcd membership and node first (RetireControlPlane, through
// a surviving control plane), then the API load balancer, then the machine.
// planControlPlanes already checked the quorum.
func (p *Provider) retireControlPlanes(ctx context.Context, signer ssh.Signer, rg string, naming vmNaming, survivorIP string, remove []string) error {
	api, err := p.apiLBClient()
	if err != nil {
		return err
	}
	for _, vm := range remove {
		departingIP := ""
		if pip, err := api.getPublicIP(ctx, rg, vm+"-pip"); err == nil {
			departingIP = publicIPAddress(pip)
		}
		node := vm
		if names := naming.nodeName(vm); len(names) > 0 {
			node = names[0]
		}
		log.Printf("Retiring control plane %s from cluster %s", vm, naming.cluster)
		if err := provider.RetireControlPlane(signer, azureSSHUser, survivorIP, departingIP, node); err != nil {
			return fmt.Errorf("retiring control plane %s: %w", vm, err)
		}
		if err := p.removeAPIBackend(ctx, rg, naming.cluster, vm); err != nil {
			return err
		}
		if err := p.deleteNodeVM(ctx, rg, vm); err != nil {
			return err
		}
		log.Printf("Removed control plane %s from cluster %s", vm, naming.cluster)
	}
	return nil
}

// deleteNodeVM deletes a node's VM (its OS disk goes with it), then its NIC and
// public IP, in the order Azure requires.
func (p *Provider) deleteNodeVM(ctx context.Context, rg, vm string) error {
	poller, err := p.virtualMachineClient.BeginDelete(ctx, rg, vm, nil)
	if err == nil {
		_, err = poller.PollUntilDone(ctx, nil)
	}
	if err != nil && !azureNotFound(err) {
		return fmt.Errorf("deleting VM %s: %w", vm, err)
	}
	if poller, err := p.networkInterfaceClient.BeginDelete(ctx, rg, vm+"-nic", nil); err == nil {
		if _, err := poller.PollUntilDone(ctx, nil); err != nil {
			log.Printf("Warning: NIC %s-nic was not deleted: %v", vm, err)
		}
	}
	if poller, err := p.publicIPClient.BeginDelete(ctx, rg, vm+"-pip", nil); err == nil {
		if _, err := poller.PollUntilDone(ctx, nil); err != nil {
			log.Printf("Warning: public IP %s-pip was not released: %v", vm, err)
		}
	}
	return nil
}

// controlPlaneSSHIP is the control-plane address the CLI reaches over SSH: the
// recorded control-plane address of a highly available cluster, else the
// endpoint's own host (a single control plane is reached on its endpoint).
func controlPlaneSSHIP(cluster *types.Cluster) string {
	if cluster == nil {
		return ""
	}
	if ip, ok := cluster.Metadata[controlPlaneIPKey].(string); ok && ip != "" {
		return ip
	}
	return masterIPFromEndpoint(cluster.Endpoint)
}

// otherControlPlanes are the control-plane VMs other than the one an upgrade
// starts on, in index order: `kubeadm upgrade node` runs on each of them.
func otherControlPlanes(naming vmNaming, vms []string, first string) []string {
	var out []string
	for _, vm := range vms {
		if naming.isControlPlane(vm) && vm != first {
			out = append(out, vm)
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return controlPlaneIndex(out[a]) < controlPlaneIndex(out[b]) })
	return out
}

// refuseControlPlaneGroup refuses a worker scale path for a node group named
// after the control plane's role (`cp`, or `master` on the legacy scheme): its
// members would be `<cluster>-cp-<n>`, the control planes themselves, so
// scaling it to zero would drain and delete every control plane as if it were a
// worker, and growing it would collide with their names.
func refuseControlPlaneGroup(group string) error {
	for _, r := range provider.ReservedNodeGroupNames {
		if strings.EqualFold(strings.TrimSpace(group), r) {
			return fmt.Errorf("node group %q is the control plane's own name and cannot be scaled as workers; "+
				"control planes are set with controlPlane.replicas and `adhar up`", group)
		}
	}
	return nil
}

// workerVMs drops the control planes from a VM list a worker path plans from.
func workerVMs(naming vmNaming, vms []string) []string {
	out := make([]string, 0, len(vms))
	for _, vm := range vms {
		if !naming.isControlPlane(vm) {
			out = append(out, vm)
		}
	}
	return out
}
