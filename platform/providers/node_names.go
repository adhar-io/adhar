package provider

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"adhar-io/adhar/globals"
)

// ─── Machine and node names on a self-managed (compute-mode) cluster ────────
//
// A compute-mode cluster names every machine
//
//	<cluster>-cp-<n>        the control plane
//	<cluster>-<group>-<n>   a worker of node group <group> (workers, models, batch, …)
//
// with n from 0, and the Kubernetes NODE carries exactly the same name: no DNS
// domain, no `master`, no `worker-workers`. kubeadm is given it as the node name
// and the kubelet as --hostname-override, so the cloud's own hostname (GCE's
// `<instance>.<zone>.c.<project>.internal`, EC2's `ip-10-0-1-5.<region>.compute.internal`)
// never becomes the node name.
//
// Node name == instance name is not cosmetic. Two cloud-controller-managers
// find a node's instance BY NAME and nothing else:
//
//   - GCE: the external load balancer's target pool is built from
//     getInstancesByNames(nodeNames(nodes)), and canonicalizeInstanceName drops
//     everything after the first dot (cloud-provider-gcp
//     providers/gce/gce_loadbalancer_external.go, gce_util.go). A node whose name
//     is not its instance's is silently left out of the Gateway's pool.
//   - Azure (vmType standard): the LB backend pool and every disk attach call
//     mapNodeNameToVMName(nodeName) (cloud-provider-azure
//     pkg/provider/azure_standard.go EnsureHostInPool,
//     azure_controller_standard.go AttachDisk).
//
// DigitalOcean's CCM finds the droplet by name when the node has no providerID
// (do/droplets.go InstanceMetadata → dropletByName). AWS's is the exception: it
// resolves a node by spec.providerID, and only falls back to the private DNS
// name when none is set (cloud-provider-aws instances_v2.go getProviderID, ELB
// targets from mapToAWSInstanceIDsTolerant). An EC2 node therefore takes the
// simple name only together with an explicit --provider-id (NodeIdentity).
//
// EXISTING clusters keep the names they were built with. Each provider decides
// a cluster's scheme from its control-plane instance (legacy `-master-`, new
// `-cp-`) and names every machine it adds to that cluster the same way, so an
// existing cluster is never renamed node by node and never half-renamed by a
// re-run of `adhar up`. Discovery and teardown accept both schemes, so nothing
// built under the old names is left billing.

// ControlPlaneRole is the role segment of a control-plane machine's name.
const ControlPlaneRole = globals.ControlPlaneNodeRole

// LegacyControlPlaneRole is the role segment every provider used for the
// control plane before simple names (`<…>-master-<n>`). Still recognised by
// discovery and teardown, and reserved as a node-group name for that reason.
const LegacyControlPlaneRole = globals.LegacyControlPlaneNodeRole

// ControlPlaneNamePrefix is "<cluster>-cp-".
func ControlPlaneNamePrefix(cluster string) string {
	return cluster + "-" + ControlPlaneRole + "-"
}

// ControlPlaneNodeName is "<cluster>-cp-<i>": the control-plane machine's
// instance name and its Kubernetes node name.
func ControlPlaneNodeName(cluster string, i int) string {
	return fmt.Sprintf("%s%d", ControlPlaneNamePrefix(cluster), i)
}

// WorkerNamePrefix is "<cluster>-<group>-".
func WorkerNamePrefix(cluster, group string) string {
	return cluster + "-" + group + "-"
}

// WorkerNodeName is "<cluster>-<group>-<i>": a worker's instance name and its
// Kubernetes node name.
func WorkerNodeName(cluster, group string, i int) string {
	return fmt.Sprintf("%s%d", WorkerNamePrefix(cluster, group), i)
}

// IsControlPlaneMachine reports whether name is a control-plane machine of
// cluster under either scheme the given legacy prefixes describe — the simple
// `<cluster>-cp-<n>` always, plus any legacy control-plane prefix the provider
// passes (`<cluster>-master-`, `adhar-<cluster>-master-`).
func IsControlPlaneMachine(cluster, name string, legacyPrefixes ...string) bool {
	for _, p := range append([]string{ControlPlaneNamePrefix(cluster)}, legacyPrefixes...) {
		if idx, ok := strings.CutPrefix(name, p); ok {
			if _, err := strconv.Atoi(idx); err == nil {
				return true
			}
		}
	}
	return false
}

// ReservedNodeGroupNames are the names a configured node group may not take,
// because they are the control plane's role segment under either scheme: a
// group called `cp` would name its workers `<cluster>-cp-<n>`, exactly the
// control plane's name, and one called `master` the legacy control plane's.
var ReservedNodeGroupNames = []string{ControlPlaneRole, LegacyControlPlaneRole}

// ShortNodeName drops a DNS domain: GCE registers a node as
// `<instance>.<zone>.c.<project>.internal` when nothing overrides it, and that
// is the instance name up to the first dot (as the GCE CCM canonicalises it).
func ShortNodeName(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.IndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return name
}

// NodeIdentity is what a node registers under: its Kubernetes node name and,
// where the cloud's CCM resolves nodes by it rather than by name (AWS), its
// spec.providerID. The zero value changes nothing — the kubelet keeps the
// machine's own hostname, exactly as before simple names.
type NodeIdentity struct {
	// Name becomes --hostname-override (and must also be kubeadm's node name).
	Name string
	// ProviderID becomes --provider-id, e.g. aws:///ap-southeast-1a/i-0abc….
	ProviderID string
}

// GroupNaming is how one node group's machines are named: the prefix a NEW
// machine takes, the lowest index it may take, and any other prefixes older
// machines of the SAME group carry. Membership and index reservation span every
// prefix, so a group whose machines carry both forms (built under the legacy
// names, extended under the simple ones, or the other way round) is counted
// once and never handed an index one of its machines already uses.
type GroupNaming struct {
	Prefix string
	First  int
	Also   []string
}

// member parses name as a member of the group under any of its prefixes.
func (g GroupNaming) member(name string) (int, bool) {
	for _, p := range append([]string{g.Prefix}, g.Also...) {
		if p == "" {
			continue
		}
		if idx, ok := strings.CutPrefix(name, p); ok {
			if i, err := strconv.Atoi(idx); err == nil && i >= 0 {
				return i, true
			}
		}
	}
	return 0, false
}

// IsMember reports whether name belongs to the group under any of its prefixes.
func (g GroupNaming) IsMember(name string) bool {
	_, ok := g.member(name)
	return ok
}

// Plan is WorkerScalePlan for a group that may carry several name forms: new
// machines take g.Prefix at the lowest index no member under ANY form uses,
// removals take the highest-indexed members first.
func (g GroupNaming) Plan(current []string, desired int) (add, remove []string) {
	if desired < 0 {
		desired = 0
	}
	type m struct {
		idx  int
		name string
	}
	var members []m
	used := map[int]bool{}
	seen := map[string]bool{}
	for _, name := range current {
		if seen[name] {
			continue
		}
		if i, ok := g.member(name); ok {
			seen[name] = true
			members = append(members, m{i, name})
			used[i] = true
		}
	}
	switch {
	case desired > len(members):
		for i := g.First; len(add) < desired-len(members); i++ {
			if !used[i] {
				add = append(add, fmt.Sprintf("%s%d", g.Prefix, i))
			}
		}
	case desired < len(members):
		sort.Slice(members, func(a, b int) bool {
			if members[a].idx != members[b].idx {
				return members[a].idx > members[b].idx
			}
			return members[a].name > members[b].name
		})
		for _, mm := range members[:len(members)-desired] {
			remove = append(remove, mm.name)
		}
	}
	return add, remove
}
