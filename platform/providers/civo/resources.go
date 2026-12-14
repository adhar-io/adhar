package civo

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/civo/civogo"
	"k8s.io/apimachinery/pkg/api/resource"

	"adhar-io/adhar/platform/types"
)

// The provider interface's network, load-balancer and volume operations,
// mapped onto Civo's own objects: a VPC is a Civo NETWORK, storage is a Civo
// VOLUME. Every one of them was a "not implemented" stub; nothing in the
// platform called them, but `adhar` exposes them per provider and every other
// cloud answers.

// civoVPCLabel names a network the platform creates on request.
const civoVPCLabelPrefix = "adhar-vpc-"

func civoNetworkToVPC(n *civogo.Network) *types.VPC {
	status := strings.ToLower(n.Status)
	if status == "" || status == "active" {
		status = "available"
	}
	return &types.VPC{ID: n.ID, CIDR: n.CIDR, Status: status, Tags: map[string]string{"label": n.Label}}
}

// CreateVPC creates a Civo network, with the requested IPv4 CIDR when given
// (Civo picks one otherwise).
func (p *Provider) CreateVPC(ctx context.Context, spec *types.VPCSpec) (*types.VPC, error) {
	label := civoVPCLabelPrefix + strconv.FormatInt(time.Now().Unix(), 10)
	if spec != nil && spec.Tags["name"] != "" {
		label = spec.Tags["name"]
	}
	cfg := civogo.NetworkConfig{Label: label, Region: p.config.Region}
	if spec != nil && spec.CIDR != "" {
		cfg.CIDRv4 = spec.CIDR
	}
	res, err := p.client.CreateNetwork(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating Civo network %s: %w", label, err)
	}
	if n, err := p.client.GetNetwork(res.ID); err == nil {
		return civoNetworkToVPC(n), nil
	}
	return &types.VPC{ID: res.ID, CIDR: cfg.CIDRv4, Status: "available", Tags: map[string]string{"label": label}}, nil
}

// DeleteVPC deletes a Civo network. Civo's default network is refused here:
// every instance without a network of its own lives on it.
func (p *Provider) DeleteVPC(ctx context.Context, vpcID string) error {
	n, err := p.client.GetNetwork(vpcID)
	if err != nil {
		if civoNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading Civo network %s: %w", vpcID, err)
	}
	if n.Default {
		return fmt.Errorf("network %s (%s) is the region's default network; Civo does not delete it", n.Label, vpcID)
	}
	if _, err := p.client.DeleteNetwork(vpcID); err != nil && !civoNotFound(err) {
		return fmt.Errorf("deleting Civo network %s: %w", vpcID, err)
	}
	return nil
}

func (p *Provider) GetVPC(ctx context.Context, vpcID string) (*types.VPC, error) {
	n, err := p.client.GetNetwork(vpcID)
	if err != nil {
		return nil, fmt.Errorf("reading Civo network %s: %w", vpcID, err)
	}
	return civoNetworkToVPC(n), nil
}

func (p *Provider) ListVPCs(ctx context.Context) ([]*types.VPC, error) {
	networks, err := p.client.ListNetworks()
	if err != nil {
		return nil, fmt.Errorf("listing Civo networks: %w", err)
	}
	out := make([]*types.VPC, 0, len(networks))
	for i := range networks {
		out = append(out, civoNetworkToVPC(&networks[i]))
	}
	return out, nil
}

func civoLoadBalancerToLB(lb *civogo.LoadBalancer) *types.LoadBalancer {
	endpoint := lb.PublicIP
	if endpoint == "" {
		endpoint = lb.PrivateIP
	}
	tags := map[string]string{"name": lb.Name}
	if lb.ClusterID != "" {
		tags["cluster"] = lb.ClusterID
	}
	if lb.ServiceName != "" {
		tags["service"] = lb.ServiceName
	}
	return &types.LoadBalancer{ID: lb.ID, Type: "network", Endpoint: endpoint, Status: strings.ToLower(lb.State), Tags: tags}
}

// CreateLoadBalancer is refused, with the reason. A Civo load balancer needs
// its backends named (instance IPs and ports) and the spec carries none; on a
// managed cluster Civo's cloud-controller-manager creates one for each
// Service of type LoadBalancer, and a compute cluster serves its edge from the
// nodes (the host-network Gateway). A balancer created here would front
// nothing.
func (p *Provider) CreateLoadBalancer(ctx context.Context, spec *types.LoadBalancerSpec) (*types.LoadBalancer, error) {
	return nil, fmt.Errorf("Civo load balancers are created by the cluster, not by adhar: on a managed cluster a Service of type LoadBalancer gets one from Civo's cloud controller; a compute cluster serves its edge from the nodes")
}

func (p *Provider) DeleteLoadBalancer(ctx context.Context, lbID string) error {
	if _, err := p.client.DeleteLoadBalancer(lbID); err != nil && !civoNotFound(err) {
		return fmt.Errorf("deleting Civo load balancer %s: %w", lbID, err)
	}
	return nil
}

func (p *Provider) GetLoadBalancer(ctx context.Context, lbID string) (*types.LoadBalancer, error) {
	lb, err := p.client.GetLoadBalancer(lbID)
	if err != nil {
		return nil, fmt.Errorf("reading Civo load balancer %s: %w", lbID, err)
	}
	return civoLoadBalancerToLB(lb), nil
}

func (p *Provider) ListLoadBalancers(ctx context.Context) ([]*types.LoadBalancer, error) {
	lbs, err := p.client.ListLoadBalancers()
	if err != nil {
		return nil, fmt.Errorf("listing Civo load balancers: %w", err)
	}
	out := make([]*types.LoadBalancer, 0, len(lbs))
	for i := range lbs {
		out = append(out, civoLoadBalancerToLB(&lbs[i]))
	}
	return out, nil
}

// civoVolumeGigabytes reads a storage size ("100Gi", "100G", "100GB", "100")
// as whole gigabytes, rounding up: Civo sizes volumes in GB, and rounding
// down would hand back less than was asked for.
func civoVolumeGigabytes(size string) (int, error) {
	s := strings.TrimSpace(size)
	if s == "" {
		return 0, fmt.Errorf("a volume needs a size")
	}
	if strings.HasSuffix(s, "GB") || strings.HasSuffix(s, "gb") {
		s = s[:len(s)-1]
	}
	if _, err := strconv.Atoi(s); err == nil {
		s += "G"
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, fmt.Errorf("volume size %q: %w", size, err)
	}
	gb := int(math.Ceil(float64(q.Value()) / 1e9))
	if gb < 1 {
		return 0, fmt.Errorf("volume size %q is under 1 GB", size)
	}
	return gb, nil
}

func civoVolumeToStorage(v *civogo.Volume) *types.Storage {
	tags := map[string]string{"name": v.Name}
	if v.ClusterID != "" {
		tags["cluster"] = v.ClusterID
	}
	if v.InstanceID != "" {
		tags["instance"] = v.InstanceID
	}
	vt := v.VolumeType
	if vt == "" {
		vt = "block"
	}
	return &types.Storage{ID: v.ID, Type: vt, Size: fmt.Sprintf("%dGB", v.SizeGigabytes), Status: strings.ToLower(v.Status), Tags: tags}
}

// CreateStorage creates a Civo volume. The spec's tags name the volume
// ("name") and the network it lives on ("network"); a volume attaches only to
// instances on its own network, so without one it takes the region's default.
func (p *Provider) CreateStorage(ctx context.Context, spec *types.StorageSpec) (*types.Storage, error) {
	if spec == nil {
		return nil, fmt.Errorf("a volume needs a spec")
	}
	gb, err := civoVolumeGigabytes(spec.Size)
	if err != nil {
		return nil, err
	}
	name := spec.Tags["name"]
	if name == "" {
		name = "adhar-volume-" + strconv.FormatInt(time.Now().Unix(), 10)
	}
	networkID := spec.Tags["network"]
	if networkID == "" {
		n, err := p.client.GetDefaultNetwork()
		if err != nil {
			return nil, fmt.Errorf("finding the region's default network for volume %s: %w", name, err)
		}
		networkID = n.ID
	}
	cfg := &civogo.VolumeConfig{Name: name, NetworkID: networkID, Region: p.config.Region, SizeGigabytes: gb}
	if spec.Type != "" && spec.Type != "block" {
		cfg.VolumeType = spec.Type
	}
	res, err := p.client.NewVolume(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating Civo volume %s (%d GB): %w", name, gb, err)
	}
	if v, err := p.client.GetVolume(res.ID); err == nil {
		return civoVolumeToStorage(v), nil
	}
	return &types.Storage{ID: res.ID, Type: "block", Size: fmt.Sprintf("%dGB", gb), Status: "creating", Tags: map[string]string{"name": name}}, nil
}

// DeleteStorage deletes a Civo volume. An attached volume is refused rather
// than detached: it is somebody's data, in use.
func (p *Provider) DeleteStorage(ctx context.Context, storageID string) error {
	v, err := p.client.GetVolume(storageID)
	if err != nil {
		if civoNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading Civo volume %s: %w", storageID, err)
	}
	if v.InstanceID != "" {
		return fmt.Errorf("Civo volume %s (%s) is attached to instance %s; detach it first", v.Name, storageID, v.InstanceID)
	}
	if _, err := p.client.DeleteVolume(storageID); err != nil && !civoNotFound(err) {
		return fmt.Errorf("deleting Civo volume %s: %w", storageID, err)
	}
	return nil
}

func (p *Provider) GetStorage(ctx context.Context, storageID string) (*types.Storage, error) {
	v, err := p.client.GetVolume(storageID)
	if err != nil {
		return nil, fmt.Errorf("reading Civo volume %s: %w", storageID, err)
	}
	return civoVolumeToStorage(v), nil
}

// BackupCluster is not a Civo operation: neither a managed cluster (its
// control plane is Civo's) nor a compute cluster (etcd on the control-plane
// instance) is restored from instance snapshots. The platform's backup is
// Velero plus CNPG's barman archives in the object store — `adhar backup`.
func (p *Provider) BackupCluster(ctx context.Context, clusterID string) (*types.Backup, error) {
	return nil, fmt.Errorf("cluster backup is not a Civo operation; use `adhar backup` (Velero, plus CNPG's barman archives in the object store)")
}

// RestoreCluster: see BackupCluster.
func (p *Provider) RestoreCluster(ctx context.Context, backupID string, targetClusterID string) error {
	return fmt.Errorf("cluster restore is not a Civo operation; use `adhar restore` (Velero)")
}
