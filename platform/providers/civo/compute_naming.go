package civo

import (
	"fmt"
	"strings"

	"github.com/civo/civogo"

	"adhar-io/adhar/platform/config"
	provider "adhar-io/adhar/platform/providers"
)

// computeNaming is how one compute-mode cluster names its instances — and
// therefore its Kubernetes nodes, which register under the instance hostname.
//
// A NEW cluster takes the simple names every self-managed provider shares
// (provider.ControlPlaneNodeName / WorkerNodeName): `<cluster>-cp-0` and
// `<cluster>-<group>-<n>` from 0. A cluster built before them keeps
// `adhar-<cluster>-master-1` and `adhar-<cluster>-<group>-<n>` from 1 (default
// group `worker`) for every instance it ever adds, so it is never renamed node by
// node and a re-run of `adhar up` adopts its instances instead of building
// beside them.
//
// Civo compute runs no cloud-controller-manager (civoComputeHasExternalCCM), so
// nothing outside the platform maps a node to its instance; the platform's own
// paths match by address first (JoinedNodes) and by name second. The simple
// scheme still pins the node name explicitly (kubeadm --node-name and the
// kubelet's --hostname-override) so it never depends on the image's hostname
// handling.
type computeNaming struct {
	cluster string
	legacy  bool
}

func (n computeNaming) legacyPrefix() string { return "adhar-" + n.cluster + "-" }

func (n computeNaming) masterName() string {
	if n.legacy {
		return n.legacyPrefix() + "master-1"
	}
	return provider.ControlPlaneNodeName(n.cluster, 0)
}

// defaultGroup is the group a scale call without one means: `worker` on a
// legacy cluster (what it created when its spec declared none), `workers` on a
// simple one.
func (n computeNaming) defaultGroup() string {
	if n.legacy {
		return "worker"
	}
	return config.PrimaryNodeGroupName
}

// group is how a node group's instances are named: new instances take the
// cluster's own scheme, and the other scheme's names still count as members and
// still hold their index.
func (n computeNaming) group(name string) provider.GroupNaming {
	legacy := n.legacyPrefix() + name + "-"
	simple := provider.WorkerNamePrefix(n.cluster, name)
	if n.legacy {
		return provider.GroupNaming{Prefix: legacy, First: 1, Also: []string{simple}}
	}
	return provider.GroupNaming{Prefix: simple, First: 0, Also: []string{legacy}}
}

// createNames names count workers of a node group at create time.
func (n computeNaming) createNames(group string, count int) []string {
	g := n.group(group)
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, fmt.Sprintf("%s%d", g.Prefix, g.First+i))
	}
	return out
}

// identity is what the kubelet registers under: the instance's name on a
// simple-named cluster, nothing on a legacy one (it keeps registering exactly
// as it always has).
func (n computeNaming) identity(name string) []provider.NodeIdentity {
	if n.legacy {
		return nil
	}
	return []provider.NodeIdentity{{Name: name}}
}

// nodeName is kubeadm's --node-name, matching identity.
func (n computeNaming) nodeName(name string) []string {
	if n.legacy {
		return nil
	}
	return []string{name}
}

// computeNamingFor decides a cluster's scheme from its instances (already
// narrowed to the cluster's own tag): the control plane's hostname when there
// is one, otherwise the hostnames of the rest. A cluster with no instances is
// new. A legacy hostname starts `adhar-<cluster>-`; for a cluster whose simple
// names can start that way too (cluster `adhar`, group `adhar`) the control
// plane decides, and without one a legacy name counts only when no hostname is
// simple-and-not-legacy.
func computeNamingFor(cluster string, instances []civogo.Instance) computeNaming {
	n := computeNaming{cluster: cluster}
	for i := range instances {
		if isComputeMaster(&instances[i]) {
			n.legacy = strings.HasPrefix(instances[i].Hostname, n.legacyPrefix()+provider.LegacyControlPlaneRole+"-")
			return n
		}
	}
	legacyNames, simpleNames := 0, 0
	for _, inst := range instances {
		switch {
		case strings.HasPrefix(inst.Hostname, n.legacyPrefix()):
			legacyNames++
		case strings.HasPrefix(inst.Hostname, cluster+"-"):
			simpleNames++
		}
	}
	n.legacy = legacyNames > 0 && simpleNames == 0
	return n
}

// civoInstanceNodeName is the name an instance's node REALLY carries, for a
// drain: the node at its address when the control plane answered, else the
// hostname (which it registered under on either scheme).
func civoInstanceNodeName(inst civogo.Instance, joined provider.JoinedNodes) string {
	if n := joined.NodeName(inst.Hostname, civoWorkerAddrs(inst)...); n != "" {
		return n
	}
	return inst.Hostname
}
