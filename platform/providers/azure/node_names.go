package azure

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"

	provider "adhar-io/adhar/platform/providers"
)

// VM and node names on a self-managed Azure cluster (platform/providers/node_names.go).
//
// A cluster built from now on names its VMs `<cluster>-cp-<n>` and
// `<cluster>-<group>-<n>` (n from 0), sets the OS computer name to the same
// string, and registers each node under it (kubeadm --node-name, kubelet
// --hostname-override). Node name == VM name is REQUIRED here, not cosmetic:
// cloud-provider-azure with vmType "standard" maps a node to its VM by name for
// the load balancer's backend pool (azure_standard.go EnsureHostInPool →
// mapNodeNameToVMName) and for every disk attach (azure_controller_standard.go).
//
// A cluster built before this names its VMs `<cluster>-master-<n>` and
// `<cluster>-worker-<group>-<n>` and keeps doing so for every VM it ever adds
// (vmNaming.legacy): its nodes register exactly as they always have, a re-run
// of `adhar up` never creates a second control plane under the new name, and a
// scale-up never doubles a group by counting only one name form.

// azureClusterTag names the cluster a VM, NIC or public IP belongs to. Azure
// tag names cannot contain '/', hence not `adhar.io/cluster`. Name parsing alone
// cannot attribute a simple name: `adhar-dev-cp-0` is cluster `adhar-dev`'s
// control plane, or a worker of cluster `adhar`'s group `dev-cp`.
const azureClusterTag = "adharCluster"

// legacyControlPlanePrefix is `<cluster>-master-`.
func legacyControlPlanePrefix(cluster string) string {
	return cluster + "-" + provider.LegacyControlPlaneRole + "-"
}

// legacyWorkerPrefix is `<cluster>-worker-<group>-`.
func legacyWorkerPrefix(cluster, group string) string {
	return cluster + "-worker-" + group + "-"
}

// vmNaming is how one cluster's VMs are named.
type vmNaming struct {
	cluster string
	legacy  bool
}

func (n vmNaming) controlPlane(i int) string {
	if n.legacy {
		return legacyControlPlanePrefix(n.cluster) + strconv.Itoa(i)
	}
	return provider.ControlPlaneNodeName(n.cluster, i)
}

func (n vmNaming) worker(group string, i int) string {
	if n.legacy {
		return legacyWorkerPrefix(n.cluster, group) + strconv.Itoa(i)
	}
	return provider.WorkerNodeName(n.cluster, group, i)
}

// group is the node group's naming for a scale plan. Both forms are members;
// new VMs take this cluster's form. The legacy form keeps the first index
// WorkerScalePlan always used (1), so an existing cluster scales exactly as
// before.
func (n vmNaming) group(group string) provider.GroupNaming {
	simple := provider.WorkerNamePrefix(n.cluster, group)
	legacy := legacyWorkerPrefix(n.cluster, group)
	if n.legacy {
		return provider.GroupNaming{Prefix: legacy, First: 1, Also: []string{simple}}
	}
	return provider.GroupNaming{Prefix: simple, First: 0, Also: []string{legacy}}
}

// identity is what the kubelet registers under: the VM name for a simple-named
// cluster, nothing (the machine's own hostname, as always) for a legacy one.
func (n vmNaming) identity(vm string) []provider.NodeIdentity {
	if n.legacy {
		return nil
	}
	return []provider.NodeIdentity{{Name: vm}}
}

// nodeName is kubeadm's --node-name, matching identity.
func (n vmNaming) nodeName(vm string) []string {
	if n.legacy {
		return nil
	}
	return []string{vm}
}

// isControlPlane reports whether vm is this cluster's control plane under
// either form.
func (n vmNaming) isControlPlane(vm string) bool {
	return provider.IsControlPlaneMachine(n.cluster, vm, legacyControlPlanePrefix(n.cluster))
}

// isWorker reports whether vm is one of this cluster's workers under either
// form (any group).
func (n vmNaming) isWorker(vm string) bool {
	if n.isControlPlane(vm) || !strings.HasPrefix(vm, n.cluster+"-") {
		return false
	}
	return trailingIndex.MatchString(vm)
}

var trailingIndex = regexp.MustCompile(`-[0-9]+$`)

// namingFor decides a cluster's scheme from the VMs it already has. A legacy
// control plane makes it legacy; so do legacy workers with no simple control
// plane (a cluster whose master is gone still names its workers the old way).
// No VMs at all is a new cluster.
func namingFor(cluster string, vms []string) vmNaming {
	legacyCP := legacyControlPlanePrefix(cluster)
	simpleCP, legacyWorker := false, false
	for _, vm := range vms {
		switch {
		case provider.IsControlPlaneMachine(cluster, vm, legacyCP) && strings.HasPrefix(vm, legacyCP):
			return vmNaming{cluster: cluster, legacy: true}
		case provider.IsControlPlaneMachine(cluster, vm):
			simpleCP = true
		case legacyWorkerVM(cluster, vm):
			legacyWorker = true
		}
	}
	return vmNaming{cluster: cluster, legacy: legacyWorker && !simpleCP}
}

// legacyWorkerVM matches `<cluster>-worker-<group>-<n>`.
func legacyWorkerVM(cluster, vm string) bool {
	rest, ok := strings.CutPrefix(vm, cluster+"-worker-")
	if !ok {
		return false
	}
	i := strings.LastIndex(rest, "-")
	return i > 0 && trailingIndex.MatchString(rest)
}

// vmCluster names the cluster a VM (or a resource named after one) belongs
// to: its adharCluster tag when it has one, else the legacy role markers, else
// a simple control-plane name. "" when it cannot tell — an untagged simple
// worker name is ambiguous and is never guessed.
func vmCluster(name string, tags map[string]*string) string {
	if c := tagValue(tags, azureClusterTag); c != "" {
		return c
	}
	for _, sep := range []string{"-master-", "-worker-", "-control-plane-"} {
		if idx := strings.Index(name, sep); idx > 0 {
			return name[:idx]
		}
	}
	if m := simpleControlPlane.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return ""
}

var simpleControlPlane = regexp.MustCompile(`^(.+)-` + provider.ControlPlaneRole + `-[0-9]+$`)

// nodeResourceCluster is vmCluster for a NIC or public IP named after its VM
// (`<vm>-nic`, `<vm>-pip`).
func nodeResourceCluster(name string, tags map[string]*string) string {
	if c := tagValue(tags, azureClusterTag); c != "" {
		return c
	}
	for _, suffix := range []string{"-pip", "-nic"} {
		if vm, ok := strings.CutSuffix(name, suffix); ok {
			return vmCluster(vm, nil)
		}
	}
	return vmCluster(name, nil)
}

// clusterTags are the tags every VM, NIC and public IP of a cluster carries.
func clusterTags(cluster string, extra map[string]*string) map[string]*string {
	tags := map[string]*string{
		"managedBy": stringPtr("adhar-platform"),
		"purpose":   stringPtr("kubernetes-cluster"),
	}
	if cluster != "" {
		tags[azureClusterTag] = stringPtr(cluster)
	}
	for k, v := range extra {
		tags[k] = v
	}
	return tags
}

// siblingClusters are the OTHER clusters sharing a resource group whose names
// extend this one's (`adhar-dev` for `adhar`): a by-prefix search for
// `adhar-` would otherwise take their resources too.
func siblingClusters(cluster string, seen []string) []string {
	var out []string
	dup := map[string]bool{}
	for _, c := range seen {
		if c != cluster && strings.HasPrefix(c, cluster+"-") && !dup[c] {
			dup[c] = true
			out = append(out, c)
		}
	}
	return out
}

// ownsByPrefix decides whether a resource found by the `<cluster>-` prefix
// search is this cluster's: a tag decides when there is one; otherwise the
// prefix, unless the name is a sibling cluster's (`<sibling>-…`).
func ownsByPrefix(name string, tags map[string]*string, cluster string, siblings []string) bool {
	if c := tagValue(tags, azureClusterTag); c != "" {
		return c == cluster
	}
	if !strings.HasPrefix(name, cluster+"-") {
		return false
	}
	for _, s := range siblings {
		if strings.HasPrefix(name, s+"-") {
			return false
		}
	}
	return true
}

// existingNaming decides how a cluster being CREATED names its VMs, from the
// VMs its resource group already holds (and any the local state remembers).
// A listing failure is an error, never "no VMs": guessing "new" for an existing
// legacy cluster would build a second control plane beside the first.
func (p *Provider) existingNaming(ctx context.Context, rg, cluster string) (vmNaming, error) {
	var names []string
	if t := p.resourceTrackers["azure-"+cluster]; t != nil {
		names = append(names, t.VirtualMachines...)
	}
	if p.virtualMachineClient != nil {
		pager := p.virtualMachineClient.NewListPager(rg, nil)
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				return vmNaming{}, fmt.Errorf("listing the VMs in resource group %s to decide how cluster %s names its machines: %w", rg, cluster, err)
			}
			for _, v := range page.Value {
				if v != nil && v.Name != nil && ownsByPrefix(*v.Name, v.Tags, cluster, nil) {
					names = append(names, *v.Name)
				}
			}
		}
	}
	n := namingFor(cluster, names)
	if n.legacy {
		log.Printf("Cluster %s was built with the legacy VM names (%s0); every VM it adds keeps them", cluster, legacyControlPlanePrefix(cluster))
	}
	return n, nil
}

// siblingClustersIn lists the clusters in a resource group whose names extend
// this one's, from what names them: each VM (vmCluster) and each
// `<cluster>-vnet` / `<cluster>-nsg`. Best effort — a listing that fails adds
// nothing, and the prefix rule then applies as it always did.
func (p *Provider) siblingClustersIn(ctx context.Context, rg, cluster string) []string {
	var seen []string
	if p.virtualMachineClient != nil {
		pager := p.virtualMachineClient.NewListPager(rg, nil)
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				break
			}
			for _, v := range page.Value {
				if v != nil && v.Name != nil {
					seen = append(seen, vmCluster(*v.Name, v.Tags))
				}
			}
		}
	}
	if p.virtualNetworkClient != nil {
		pager := p.virtualNetworkClient.NewListPager(rg, nil)
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				break
			}
			for _, v := range page.Value {
				if v != nil && v.Name != nil {
					if c, ok := strings.CutSuffix(*v.Name, "-vnet"); ok {
						seen = append(seen, c)
					}
				}
			}
		}
	}
	if p.networkSecurityGroupClient != nil {
		pager := p.networkSecurityGroupClient.NewListPager(rg, nil)
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				break
			}
			for _, g := range page.Value {
				if g != nil && g.Name != nil {
					if c, ok := strings.CutSuffix(*g.Name, "-nsg"); ok {
						seen = append(seen, c)
					}
				}
			}
		}
	}
	return siblingClusters(cluster, seen)
}
