package civo

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/civo/civogo"

	"adhar-io/adhar/platform/types"
)

// civoAPIProbeTimeout bounds the reachability probe of a cluster's API.
var civoAPIProbeTimeout = 5 * time.Second

// probeKubeAPI reports whether anything accepts a connection on the cluster's
// API endpoint. Civo's own conditions stayed True while a managed cluster's
// k3s API timed out for every client (mum1, 2026-12-13), so health cannot be
// read from Civo alone.
func probeKubeAPI(endpoint string) error {
	host := endpoint
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		host = u.Host
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "6443")
	}
	conn, err := net.DialTimeout("tcp", host, civoAPIProbeTimeout)
	if err != nil {
		return err
	}
	return conn.Close()
}

// GetClusterHealth reports the cluster from Civo's view AND from its API:
// managed — Civo's status, every condition, every pool's instances;
// compute — every instance's state. Both probe the Kubernetes API endpoint.
func (p *Provider) GetClusterHealth(ctx context.Context, clusterID string) (*types.HealthStatus, error) {
	components := map[string]types.ComponentHealth{}
	status := "healthy"
	degrade := func(to string) {
		if status == "healthy" || to == "unhealthy" {
			status = to
		}
	}
	var endpoint string
	if p.isComputeCluster(clusterID) {
		instances, err := p.computeClusterInstances(computeClusterName(clusterID))
		if err != nil {
			return nil, err
		}
		if len(instances) == 0 {
			return nil, fmt.Errorf("no instances found for Civo compute cluster %s", clusterID)
		}
		for _, inst := range instances {
			s := "healthy"
			if !strings.EqualFold(inst.Status, "ACTIVE") {
				s = "degraded"
				degrade("degraded")
			}
			components["instance/"+inst.Hostname] = types.ComponentHealth{Status: s, Message: inst.Status}
			if isComputeMaster(&inst) && inst.PublicIP != "" && endpoint == "" {
				endpoint = inst.PublicIP
			}
		}
		// A highly available control plane is probed where its clients reach
		// it: the API load balancer.
		if len(sortedComputeMasters(instances)) > 1 {
			if lb, err := p.findComputeAPILB(computeClusterName(clusterID)); err == nil && lb != nil && lb.PublicIP != "" {
				endpoint = lb.PublicIP
			}
		}
	} else {
		id, err := p.resolveCivoClusterID(clusterID)
		if err != nil {
			return nil, err
		}
		c, err := p.client.GetKubernetesCluster(id)
		if err != nil {
			return nil, fmt.Errorf("reading Civo cluster %s: %w", clusterID, err)
		}
		status = civoClusterHealth(c, components)
		endpoint = c.APIEndPoint
		if endpoint == "" {
			endpoint = c.MasterIP
		}
	}
	if endpoint != "" {
		if err := probeKubeAPI(endpoint); err != nil {
			components["kubernetes-api"] = types.ComponentHealth{Status: "unhealthy",
				Message: fmt.Sprintf("%s does not accept connections: %v", endpoint, err)}
			degrade("unhealthy")
		} else {
			components["kubernetes-api"] = types.ComponentHealth{Status: "healthy", Message: endpoint + " accepts connections"}
		}
	}
	return &types.HealthStatus{Status: status, Components: components, LastCheck: time.Now()}, nil
}

// civoClusterHealth maps a managed cluster's status, conditions and pools.
func civoClusterHealth(c *civogo.KubernetesCluster, components map[string]types.ComponentHealth) string {
	status := "healthy"
	switch {
	case strings.EqualFold(c.Status, "ACTIVE") && c.Ready:
	case strings.EqualFold(c.Status, "BUILDING"), strings.EqualFold(c.Status, "INSTANCE-CREATE"):
		status = "provisioning"
	case strings.EqualFold(c.Status, "UPGRADING"), strings.EqualFold(c.Status, "SCALING"):
		status = "degraded"
	default:
		status = "unhealthy"
	}
	components["control-plane"] = types.ComponentHealth{Status: strings.ToLower(c.Status), Message: fmt.Sprintf("ready=%t version=%s", c.Ready, c.KubernetesVersion)}
	for _, cond := range c.Conditions {
		s := "healthy"
		if !strings.EqualFold(string(cond.Status), "True") {
			s = "degraded"
			if status == "healthy" {
				status = "degraded"
			}
		}
		components["condition/"+cond.Type] = types.ComponentHealth{Status: s, Message: cond.Message}
	}
	for _, pool := range c.Pools {
		active := 0
		for _, inst := range pool.Instances {
			if strings.EqualFold(inst.Status, "ACTIVE") {
				active++
			}
		}
		s := "healthy"
		if active < pool.Count {
			s = "degraded"
			if status == "healthy" {
				status = "degraded"
			}
		}
		components["node-pool/"+pool.ID] = types.ComponentHealth{Status: s, Message: fmt.Sprintf("%d/%d instances active (%s)", active, pool.Count, pool.Size)}
	}
	return status
}

// GetClusterMetrics reports CAPACITY from Civo's size catalogue; usage needs
// metrics-server inside the cluster, as for every other provider.
func (p *Provider) GetClusterMetrics(ctx context.Context, clusterID string) (*types.Metrics, error) {
	counts := map[string]int{}
	if p.isComputeCluster(clusterID) {
		instances, err := p.computeClusterInstances(computeClusterName(clusterID))
		if err != nil {
			return nil, err
		}
		for _, inst := range instances {
			counts[inst.Size]++
		}
	} else {
		id, err := p.resolveCivoClusterID(clusterID)
		if err != nil {
			return nil, err
		}
		pools, err := p.client.ListKubernetesClusterPools(id)
		if err != nil {
			return nil, fmt.Errorf("listing pools of Civo cluster %s: %w", clusterID, err)
		}
		for _, pool := range pools {
			counts[pool.Size] += pool.Count
		}
	}
	sizes, err := p.client.ListInstanceSizes()
	if err != nil {
		return nil, fmt.Errorf("listing Civo sizes: %w", err)
	}
	cpu, ramMB, diskGB := civoCapacity(sizes, counts)
	const usage = "unknown (requires metrics-server)"
	return &types.Metrics{
		CPU:    types.MetricValue{Usage: usage, Capacity: fmt.Sprintf("%d cores", cpu)},
		Memory: types.MetricValue{Usage: usage, Capacity: fmt.Sprintf("%dGi", ramMB/1024)},
		Disk:   types.MetricValue{Usage: usage, Capacity: fmt.Sprintf("%dGi", diskGB)},
	}, nil
}

func civoCapacity(sizes []civogo.InstanceSize, counts map[string]int) (cpu, ramMB, diskGB int) {
	for _, s := range sizes {
		if n := counts[s.Name]; n > 0 {
			cpu += n * s.CPUCores
			ramMB += n * s.RAMMegabytes
			diskGB += n * s.DiskGigabytes
		}
	}
	return
}

// InstallAddon and UninstallAddon are not offered: the platform installs its
// add-ons through GitOps on every provider, and Civo marketplace apps are
// deliberately removed at create (civoRemovedDefaultApps).
func (p *Provider) InstallAddon(ctx context.Context, clusterID, addonName string, config map[string]interface{}) error {
	return fmt.Errorf("Civo add-ons are installed through the platform's GitOps packages, not the Civo marketplace")
}

func (p *Provider) UninstallAddon(ctx context.Context, clusterID, addonName string) error {
	return fmt.Errorf("Civo add-ons are managed through the platform's GitOps packages, not the Civo marketplace")
}

// ListAddons lists what Civo installed into a managed cluster (its marketplace
// applications); a compute cluster's add-ons are the platform's own.
func (p *Provider) ListAddons(ctx context.Context, clusterID string) ([]string, error) {
	if p.isComputeCluster(clusterID) {
		return []string{"cilium", "coredns", "local-path-provisioner"}, nil
	}
	id, err := p.resolveCivoClusterID(clusterID)
	if err != nil {
		return nil, err
	}
	c, err := p.client.GetKubernetesCluster(id)
	if err != nil {
		return nil, fmt.Errorf("reading Civo cluster %s: %w", clusterID, err)
	}
	var out []string
	for _, a := range c.InstalledApplications {
		out = append(out, a.Name)
	}
	sort.Strings(out)
	return out, nil
}

// GetClusterCost is unavailable: Civo's size catalogue publishes no prices
// (cpu, ram, disk only; checked 2026-12-13), and a figure from a hard-coded
// price list would be wrong the day Civo changes it.
func (p *Provider) GetClusterCost(ctx context.Context, clusterID string) (float64, error) {
	return 0, fmt.Errorf("Civo's API publishes no prices; see the Civo dashboard's billing page")
}

func (p *Provider) GetCostBreakdown(ctx context.Context, clusterID string) (map[string]float64, error) {
	return nil, fmt.Errorf("Civo's API publishes no prices; see the Civo dashboard's billing page")
}

// InvestigateCluster prints a diagnostic report: Civo's view (status,
// conditions, pools/instances) and whether the API endpoint answers.
func (p *Provider) InvestigateCluster(ctx context.Context, clusterID string) error {
	h, err := p.GetClusterHealth(ctx, clusterID)
	if err != nil {
		return err
	}
	fmt.Printf("Civo cluster %s: %s\n", clusterID, h.Status)
	names := make([]string, 0, len(h.Components))
	for n := range h.Components {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := h.Components[n]
		fmt.Printf("  %-40s %-12s %s\n", n, c.Status, c.Message)
	}
	return nil
}
