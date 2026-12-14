package civo

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/civo/civogo"
	corev1 "k8s.io/api/core/v1"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// A compute cluster's node groups are its worker instances grouped by name:
// `<cluster>-<group>-<n>` (or the legacy `adhar-<cluster>-<group>-<n>`), the
// same names the scale path creates and plans by (computeNaming.group). Civo
// has no node-group object to ask, so the hostnames ARE the groups — which is
// why every node-group method below reads the instances, never local state:
// the adhar-controlplane autoscaler has none.

// computeWorkerGroupOf is the group a worker hostname belongs to, or "" when
// the name is not one this cluster's scheme produces.
func computeWorkerGroupOf(naming computeNaming, hostname string) string {
	var rest string
	switch {
	case strings.HasPrefix(hostname, naming.legacyPrefix()):
		rest = strings.TrimPrefix(hostname, naming.legacyPrefix())
	case strings.HasPrefix(hostname, naming.cluster+"-"):
		rest = strings.TrimPrefix(hostname, naming.cluster+"-")
	default:
		return ""
	}
	i := strings.LastIndex(rest, "-")
	if i <= 0 {
		return ""
	}
	if _, err := strconv.Atoi(rest[i+1:]); err != nil {
		return ""
	}
	return rest[:i]
}

func isComputeWorker(inst *civogo.Instance) bool {
	for _, t := range inst.Tags {
		if t == computeWorkerTag {
			return true
		}
	}
	return false
}

// computeWorkerGroups lists a compute cluster's worker instances by group.
func computeWorkerGroups(clusterName string, instances []civogo.Instance) (computeNaming, map[string][]civogo.Instance) {
	naming := computeNamingFor(clusterName, instances)
	groups := map[string][]civogo.Instance{}
	for _, inst := range instances {
		if !isComputeWorker(&inst) {
			continue
		}
		if g := computeWorkerGroupOf(naming, inst.Hostname); g != "" {
			groups[g] = append(groups[g], inst)
		}
	}
	return naming, groups
}

func (p *Provider) computeNodeGroup(group string, members []civogo.Instance) *types.NodeGroup {
	size := ""
	created := time.Time{}
	status := types.NodeGroupStatusReady
	for _, m := range members {
		if size == "" {
			size = m.Size
		}
		if m.Status != "ACTIVE" {
			status = types.NodeGroupStatusScaling
		}
		if !m.CreatedAt.IsZero() && (created.IsZero() || m.CreatedAt.Before(created)) {
			created = m.CreatedAt
		}
	}
	if size == "" {
		// An empty group (scaled to zero, or the batch pool before its first
		// job): the size its next node will take.
		size = p.config.scaleWorkerSize(group, "")
	}
	return &types.NodeGroup{
		Name:         group,
		Replicas:     len(members),
		InstanceType: size,
		Status:       status,
		CreatedAt:    created,
		UpdatedAt:    time.Now(),
	}
}

func (p *Provider) computeListNodeGroups(clusterID string) ([]*types.NodeGroup, error) {
	name := computeClusterName(clusterID)
	instances, err := p.computeClusterInstances(name)
	if err != nil {
		return nil, err
	}
	if len(instances) == 0 {
		return nil, fmt.Errorf("compute cluster %s not found", name)
	}
	_, groups := computeWorkerGroups(name, instances)
	names := make([]string, 0, len(groups))
	for g := range groups {
		names = append(names, g)
	}
	sort.Strings(names)
	out := make([]*types.NodeGroup, 0, len(names))
	for _, g := range names {
		out = append(out, p.computeNodeGroup(g, groups[g]))
	}
	return out, nil
}

func (p *Provider) computeGetNodeGroup(clusterID, nodeGroupName string) (*types.NodeGroup, error) {
	name := computeClusterName(clusterID)
	instances, err := p.computeClusterInstances(name)
	if err != nil {
		return nil, err
	}
	if len(instances) == 0 {
		return nil, fmt.Errorf("compute cluster %s not found", name)
	}
	naming, groups := computeWorkerGroups(name, instances)
	if nodeGroupName == "" {
		nodeGroupName = naming.defaultGroup()
	}
	// A group with no members is still a group (zero replicas): the autoscaler
	// reads the batch pool before its first node exists.
	return p.computeNodeGroup(nodeGroupName, groups[nodeGroupName]), nil
}

// computeAddNodeGroup creates a group's workers. A compute node registers its
// labels and taints from its group NAME (provider.WorkerRegistration: the
// batch and models pools), not from the request, so a request carrying labels
// or taints for any other group is refused: accepting it would build nodes
// without them, and a taint that is silently dropped lets every pod land there.
func (p *Provider) computeAddNodeGroup(ctx context.Context, clusterID string, spec *types.NodeGroupSpec) (*types.NodeGroup, error) {
	if spec.Name == "" {
		return nil, fmt.Errorf("a node group needs a name")
	}
	if len(spec.Labels) > 0 || len(spec.Taints) > 0 {
		probe := provider.WorkerNamePrefix(computeClusterName(clusterID), spec.Name) + "0"
		if !provider.IsBatchPoolMachine(probe) && !provider.IsModelPoolMachine(probe) {
			return nil, fmt.Errorf("compute-mode Civo nodes register labels and taints by node-group name (batch, models); node group %q cannot carry %d label(s) and %d taint(s)", spec.Name, len(spec.Labels), len(spec.Taints))
		}
	}
	existing, err := p.computeGetNodeGroup(clusterID, spec.Name)
	if err != nil {
		return nil, err
	}
	if existing.Replicas > 0 {
		return nil, fmt.Errorf("node group %q already has %d node(s); scale it instead", spec.Name, existing.Replicas)
	}
	count := spec.Replicas
	if count <= 0 {
		count = 1
	}
	size := ""
	if spec.InstanceType != "" {
		size = p.config.workerSize(spec.InstanceType, "", false)
	}
	if err := p.scaleComputeWorkers(ctx, clusterID, spec.Name, count, size); err != nil {
		return nil, err
	}
	return p.computeGetNodeGroup(clusterID, spec.Name)
}

// civoPoolConfigFor is the managed pool a node group asks for, taints
// included: a pool built without its group's NoSchedule taint lets every
// general pod onto the batch or models node. A dedicated group also carries
// its adhar.io/node-pool label, which is how civoPoolFor finds it by name.
func (p *Provider) civoPoolConfigFor(ng types.NodeGroupSpec) civogo.KubernetesClusterPoolConfig {
	count := ng.Replicas
	if count <= 0 {
		count = 1
	}
	taints := []corev1.Taint{}
	for _, t := range ng.Taints {
		taints = append(taints, corev1.Taint{Key: t.Key, Value: t.Value, Effect: corev1.TaintEffect(t.Effect)})
	}
	return civogo.KubernetesClusterPoolConfig{
		Region: p.config.Region,
		Count:  count,
		Size:   p.config.workerSize(ng.InstanceType, "", true),
		Labels: ng.Labels,
		Taints: taints,
	}
}

// managedNodeGroupName is how ListNodeGroups names a managed pool: by its
// adhar.io/node-pool label, the general pool by the configuration's name for
// it when it is the only unlabelled one, and by pool ID only when neither
// identifies it — the names GetNodeGroup and ScaleNodeGroup accept.
func managedNodeGroupName(pools []civogo.KubernetesPool, i int) string {
	if v := pools[i].Labels[globals.BatchNodePoolLabel]; v != "" {
		return v
	}
	unlabelled := 0
	for _, pool := range pools {
		if pool.Labels[globals.BatchNodePoolLabel] == "" {
			unlabelled++
		}
	}
	if unlabelled == 1 {
		return config.PrimaryNodeGroupName
	}
	return pools[i].ID
}
