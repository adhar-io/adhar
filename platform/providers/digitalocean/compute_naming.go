package digitalocean

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/digitalocean/godo"

	"adhar-io/adhar/platform/config"
	provider "adhar-io/adhar/platform/providers"
)

// computeNaming is how one compute-mode cluster names its droplets — and
// therefore its Kubernetes nodes, which take the droplet's name.
//
// A NEW cluster takes the simple names every self-managed provider shares
// (provider.ControlPlaneNodeName / WorkerNodeName): `<cluster>-cp-0` and
// `<cluster>-<group>-<n>` from 0. A cluster built before them keeps
// `adhar-<cluster>-master-1` and `adhar-<cluster>-<group>-<n>` from 1 for every
// droplet it ever adds, so it is never renamed node by node and a re-run of
// `adhar up` adopts its droplets instead of building beside them.
//
// Node name == droplet name under both. The DigitalOcean CCM (v0.1.62,
// do/droplets.go InstanceMetadata) finds a node's droplet BY NAME when the node
// carries no providerID — and the kubelet sets none — so a node registered under
// any other name would never be initialised, and would keep
// node.cloudprovider.kubernetes.io/uninitialized:NoSchedule forever. The droplet's
// hostname is already its name; the simple scheme also pins the name explicitly
// (kubeadm --node-name and the kubelet's --hostname-override), so what the node
// registers as never depends on the image's hostname handling.
type computeNaming struct {
	cluster string
	legacy  bool
}

// legacyPrefix is the common prefix of every droplet name of a cluster built
// before simple names.
func (n computeNaming) legacyPrefix() string { return "adhar-" + n.cluster + "-" }

func (n computeNaming) masterName() string {
	if n.legacy {
		return n.legacyPrefix() + "master-1"
	}
	return provider.ControlPlaneNodeName(n.cluster, 0)
}

// group is how a node group's droplets are named: new droplets take the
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

// defaultWorkers names the workers of a spec that declares no node group: two,
// in the legacy `worker` group or the simple `workers` one.
func (n computeNaming) defaultWorkers() []string {
	if n.legacy {
		return []string{n.legacyPrefix() + "worker-1", n.legacyPrefix() + "worker-2"}
	}
	return []string{
		provider.WorkerNodeName(n.cluster, config.PrimaryNodeGroupName, 0),
		provider.WorkerNodeName(n.cluster, config.PrimaryNodeGroupName, 1),
	}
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

// identity is what the kubelet registers under: the droplet's name on a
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

// computeNamingFor decides a cluster's scheme from its droplets (already
// narrowed to the cluster's own tag): the control-plane droplet's name when
// there is one, otherwise the names of the rest. A cluster with no droplets is
// new.
//
// A legacy name is recognised by `adhar-<cluster>-`. For a cluster literally
// named so that its simple names also start that way (cluster `adhar`, group
// `adhar`), the control plane decides; without one, a legacy name counts only
// when no name is simple-and-not-legacy.
func computeNamingFor(cluster string, droplets []godo.Droplet) computeNaming {
	n := computeNaming{cluster: cluster}
	for _, d := range droplets {
		if isComputeMasterDroplet(d) {
			n.legacy = strings.HasPrefix(d.Name, n.legacyPrefix()+provider.LegacyControlPlaneRole+"-")
			return n
		}
	}
	legacyNames, simpleNames := 0, 0
	for _, d := range droplets {
		switch {
		case strings.HasPrefix(d.Name, n.legacyPrefix()):
			legacyNames++
		case strings.HasPrefix(d.Name, cluster+"-"):
			simpleNames++
		}
	}
	n.legacy = legacyNames > 0 && simpleNames == 0
	return n
}

func isComputeMasterDroplet(d godo.Droplet) bool {
	for _, t := range d.Tags {
		if t == computeMasterTag {
			return true
		}
	}
	return false
}

// groupIndex parses name as a member of g under any of its prefixes.
func groupIndex(g provider.GroupNaming, name string) (int, bool) {
	for _, p := range append([]string{g.Prefix}, g.Also...) {
		if idx, ok := strings.CutPrefix(name, p); ok {
			if i, err := strconv.Atoi(idx); err == nil && i >= 0 {
				return i, true
			}
		}
	}
	return 0, false
}

// dropletNodeName is the name a worker droplet's node REALLY carries, for a
// drain: the node at its address when the control plane answered, else the
// droplet's name (which it registered under on either scheme).
func dropletNodeName(d godo.Droplet, joined provider.JoinedNodes) string {
	priv, _ := d.PrivateIPv4()
	pub, _ := d.PublicIPv4()
	if n := joined.NodeName(d.Name, priv, pub); n != "" {
		return n
	}
	return d.Name
}
