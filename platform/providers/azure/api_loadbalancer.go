/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package azure

// The API load balancer of a highly available control plane (compute mode).
//
// A cluster with more than one control plane is reached through ONE address
// that is not any machine's own: kubeadm's controlPlaneEndpoint, every
// kubeconfig and the API server certificate name it, and the workers join
// through it. On Azure that is a Standard public IP fronting a Standard load
// balancer whose single rule forwards TCP 6443 to the control planes' NICs, with
// a TCP health probe on 6443 so a control plane whose API server is down stops
// receiving connections.
//
// Three choices are deliberate:
//
//   - Membership is per NIC ip configuration (`<vm>-nic`, ip configuration
//     `internal`), not per address: Azure ties a NIC-based backend pool to the
//     NIC itself, and an ip configuration can sit in only ONE public load
//     balancer's pool. The cloud-provider-azure CCM manages the cluster's
//     Service load balancer (named after the cluster) and must therefore never
//     take a control plane's NIC: kubeadm labels every control-plane node
//     node.kubernetes.io/exclude-from-external-load-balancers, which the CCM
//     honours.
//   - The rule disables outbound SNAT. Every VM has its own instance public IP,
//     which is how it reaches the internet; the API rule exists for inbound
//     traffic only, and letting it claim outbound SNAT would make Azure refuse
//     a second load balancer (the CCM's) that wants the same NICs for outbound.
//   - Floating IP stays off: the API server listens on the machine's own
//     address, not on the frontend's.
//
// Names are deterministic (`<cluster>-api-lb`, `<cluster>-api-pip`) and carry
// the cluster's adharCluster tag, so a re-run finds them, discovery can tell an
// HA cluster from a single control plane, and the teardown's by-prefix sweeps
// claim them for exactly this cluster.

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork"

	provider "adhar-io/adhar/platform/providers"
)

const (
	apiLBFrontendName    = "kube-apiserver"
	apiLBBackendPoolName = "control-planes"
	apiLBProbeName       = "kube-apiserver"
	apiLBRuleName        = "kube-apiserver"
	// apiLBNICIPConfig is the ip configuration createNetworkInterface gives
	// every node's NIC.
	apiLBNICIPConfig = "internal"
)

// apiLoadBalancerName is `<cluster>-api-lb`.
func apiLoadBalancerName(cluster string) string { return cluster + "-api-lb" }

// apiPublicIPName is `<cluster>-api-pip`.
func apiPublicIPName(cluster string) string { return cluster + "-api-pip" }

// networkResourceID is the ARM id of a Microsoft.Network resource.
func networkResourceID(subscription, rg, kind, name string) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/%s/%s", subscription, rg, kind, name)
}

// apiBackendPoolID is the id of the API load balancer's backend pool.
func apiBackendPoolID(subscription, rg, cluster string) string {
	return networkResourceID(subscription, rg, "loadBalancers", apiLoadBalancerName(cluster)) +
		"/backendAddressPools/" + apiLBBackendPoolName
}

// apiPublicIPSpec is the API load balancer's frontend address: Standard SKU
// (a Standard load balancer refuses a Basic address) and therefore Static.
func apiPublicIPSpec(location, cluster string) armnetwork.PublicIPAddress {
	return armnetwork.PublicIPAddress{
		Location: toPtr(location),
		Properties: &armnetwork.PublicIPAddressPropertiesFormat{
			PublicIPAllocationMethod: toPtr(armnetwork.IPAllocationMethodStatic),
		},
		SKU: &armnetwork.PublicIPAddressSKU{
			Name: toPtr(armnetwork.PublicIPAddressSKUNameStandard),
		},
		Tags: clusterTags(cluster, map[string]*string{"role": stringPtr("api-server")}),
	}
}

// apiLoadBalancerSpec is the whole API load balancer: one frontend on the API
// public IP, one backend pool, a TCP probe on 6443 and one rule forwarding
// TCP 6443 → 6443.
func apiLoadBalancerSpec(location, subscription, rg, cluster string) armnetwork.LoadBalancer {
	lbID := networkResourceID(subscription, rg, "loadBalancers", apiLoadBalancerName(cluster))
	port := int32(provider.APIServerPort)
	return armnetwork.LoadBalancer{
		Location: toPtr(location),
		SKU: &armnetwork.LoadBalancerSKU{
			Name: toPtr(armnetwork.LoadBalancerSKUNameStandard),
			Tier: toPtr(armnetwork.LoadBalancerSKUTierRegional),
		},
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{{
				Name: stringPtr(apiLBFrontendName),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{
						ID: stringPtr(networkResourceID(subscription, rg, "publicIPAddresses", apiPublicIPName(cluster))),
					},
				},
			}},
			BackendAddressPools: []*armnetwork.BackendAddressPool{{
				Name: stringPtr(apiLBBackendPoolName),
			}},
			Probes: []*armnetwork.Probe{{
				Name: stringPtr(apiLBProbeName),
				Properties: &armnetwork.ProbePropertiesFormat{
					Protocol:          toPtr(armnetwork.ProbeProtocolTCP),
					Port:              toPtr(port),
					IntervalInSeconds: toPtr(int32(5)),
					NumberOfProbes:    toPtr(int32(2)),
				},
			}},
			LoadBalancingRules: []*armnetwork.LoadBalancingRule{{
				Name: stringPtr(apiLBRuleName),
				Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
					Protocol:     toPtr(armnetwork.TransportProtocolTCP),
					FrontendPort: toPtr(port),
					BackendPort:  toPtr(port),
					FrontendIPConfiguration: &armnetwork.SubResource{
						ID: stringPtr(lbID + "/frontendIPConfigurations/" + apiLBFrontendName),
					},
					BackendAddressPool: &armnetwork.SubResource{
						ID: stringPtr(lbID + "/backendAddressPools/" + apiLBBackendPoolName),
					},
					Probe: &armnetwork.SubResource{
						ID: stringPtr(lbID + "/probes/" + apiLBProbeName),
					},
					DisableOutboundSnat:  toPtr(true),
					EnableFloatingIP:     toPtr(false),
					EnableTCPReset:       toPtr(true),
					IdleTimeoutInMinutes: toPtr(int32(30)),
					LoadDistribution:     toPtr(armnetwork.LoadDistributionDefault),
				},
			}},
		},
		Tags: clusterTags(cluster, map[string]*string{"role": stringPtr("api-server")}),
	}
}

// apiLoadBalancerComplete reports whether an existing load balancer already
// carries the pool and the 6443 rule apiLoadBalancerSpec builds. Anything less
// (a create that stopped half-way, a rule removed by hand) is re-applied.
func apiLoadBalancerComplete(lb *armnetwork.LoadBalancer) bool {
	if lb == nil || lb.Properties == nil {
		return false
	}
	pool := false
	for _, b := range lb.Properties.BackendAddressPools {
		if b != nil && b.Name != nil && *b.Name == apiLBBackendPoolName {
			pool = true
		}
	}
	rule := false
	for _, r := range lb.Properties.LoadBalancingRules {
		if r == nil || r.Properties == nil || r.Properties.FrontendPort == nil || r.Properties.BackendPort == nil {
			continue
		}
		if *r.Properties.FrontendPort == provider.APIServerPort && *r.Properties.BackendPort == provider.APIServerPort {
			rule = true
		}
	}
	return pool && rule
}

// apiIPConfig is the NIC ip configuration the API backend pool holds: the one
// named `internal`, else the primary one, else the first.
func apiIPConfig(nic *armnetwork.Interface) *armnetwork.InterfaceIPConfiguration {
	if nic == nil || nic.Properties == nil {
		return nil
	}
	var primary, first *armnetwork.InterfaceIPConfiguration
	for _, c := range nic.Properties.IPConfigurations {
		if c == nil {
			continue
		}
		if c.Name != nil && *c.Name == apiLBNICIPConfig {
			return c
		}
		if first == nil {
			first = c
		}
		if primary == nil && c.Properties != nil && c.Properties.Primary != nil && *c.Properties.Primary {
			primary = c
		}
	}
	if primary != nil {
		return primary
	}
	return first
}

// nicWithAPIBackend puts a NIC's ip configuration in the API backend pool. It
// reports whether anything changed, so a NIC already in the pool is not
// rewritten (a NIC update briefly reprograms the host's networking).
func nicWithAPIBackend(nic *armnetwork.Interface, poolID string) (bool, error) {
	cfg := apiIPConfig(nic)
	if cfg == nil {
		return false, fmt.Errorf("NIC has no ip configuration to put behind the API load balancer")
	}
	if cfg.Properties == nil {
		cfg.Properties = &armnetwork.InterfaceIPConfigurationPropertiesFormat{}
	}
	for _, p := range cfg.Properties.LoadBalancerBackendAddressPools {
		if p != nil && p.ID != nil && strings.EqualFold(*p.ID, poolID) {
			return false, nil
		}
	}
	cfg.Properties.LoadBalancerBackendAddressPools = append(cfg.Properties.LoadBalancerBackendAddressPools,
		&armnetwork.BackendAddressPool{ID: stringPtr(poolID)})
	return true, nil
}

// nicWithoutAPIBackend takes a NIC's ip configuration out of the API backend
// pool, leaving every other pool membership (the CCM's) alone.
func nicWithoutAPIBackend(nic *armnetwork.Interface, poolID string) bool {
	cfg := apiIPConfig(nic)
	if cfg == nil || cfg.Properties == nil {
		return false
	}
	kept := cfg.Properties.LoadBalancerBackendAddressPools[:0]
	changed := false
	for _, p := range cfg.Properties.LoadBalancerBackendAddressPools {
		if p != nil && p.ID != nil && strings.EqualFold(*p.ID, poolID) {
			changed = true
			continue
		}
		kept = append(kept, p)
	}
	cfg.Properties.LoadBalancerBackendAddressPools = kept
	return changed
}

// keepBackendPools carries an existing NIC's load-balancer memberships into the
// NIC createNetworkInterface is about to PUT. A re-run of `adhar up` re-applies
// every node's NIC, and a PUT without them would take each control plane out of
// the API load balancer (and each worker out of the CCM's Service load
// balancer) until something put it back.
func keepBackendPools(desired, existing *armnetwork.Interface) {
	from := apiIPConfig(existing)
	to := apiIPConfig(desired)
	if from == nil || from.Properties == nil || to == nil || to.Properties == nil {
		return
	}
	if len(to.Properties.LoadBalancerBackendAddressPools) == 0 {
		to.Properties.LoadBalancerBackendAddressPools = from.Properties.LoadBalancerBackendAddressPools
	}
}

// azureAPILBAPI is the slice of Azure the API load balancer uses. Tests set
// Provider.apiLBAPI.
type azureAPILBAPI interface {
	getPublicIP(ctx context.Context, rg, name string) (*armnetwork.PublicIPAddress, error)
	createPublicIP(ctx context.Context, rg, name string, ip armnetwork.PublicIPAddress) error
	getLoadBalancer(ctx context.Context, rg, name string) (*armnetwork.LoadBalancer, error)
	createLoadBalancer(ctx context.Context, rg, name string, lb armnetwork.LoadBalancer) error
	getNIC(ctx context.Context, rg, name string) (*armnetwork.Interface, error)
	updateNIC(ctx context.Context, rg, name string, nic armnetwork.Interface) error
}

type armAPILBAPI struct {
	ips  *armnetwork.PublicIPAddressesClient
	lbs  *armnetwork.LoadBalancersClient
	nics *armnetwork.InterfacesClient
}

func (a armAPILBAPI) getPublicIP(ctx context.Context, rg, name string) (*armnetwork.PublicIPAddress, error) {
	resp, err := a.ips.Get(ctx, rg, name, nil)
	if err != nil {
		return nil, err
	}
	return &resp.PublicIPAddress, nil
}

func (a armAPILBAPI) createPublicIP(ctx context.Context, rg, name string, ip armnetwork.PublicIPAddress) error {
	poller, err := a.ips.BeginCreateOrUpdate(ctx, rg, name, ip, nil)
	if err != nil {
		return err
	}
	_, err = poller.PollUntilDone(ctx, nil)
	return err
}

func (a armAPILBAPI) getLoadBalancer(ctx context.Context, rg, name string) (*armnetwork.LoadBalancer, error) {
	resp, err := a.lbs.Get(ctx, rg, name, nil)
	if err != nil {
		return nil, err
	}
	return &resp.LoadBalancer, nil
}

func (a armAPILBAPI) createLoadBalancer(ctx context.Context, rg, name string, lb armnetwork.LoadBalancer) error {
	poller, err := a.lbs.BeginCreateOrUpdate(ctx, rg, name, lb, nil)
	if err != nil {
		return err
	}
	_, err = poller.PollUntilDone(ctx, nil)
	return err
}

func (a armAPILBAPI) getNIC(ctx context.Context, rg, name string) (*armnetwork.Interface, error) {
	resp, err := a.nics.Get(ctx, rg, name, nil)
	if err != nil {
		return nil, err
	}
	return &resp.Interface, nil
}

func (a armAPILBAPI) updateNIC(ctx context.Context, rg, name string, nic armnetwork.Interface) error {
	poller, err := a.nics.BeginCreateOrUpdate(ctx, rg, name, nic, nil)
	if err != nil {
		return err
	}
	_, err = poller.PollUntilDone(ctx, nil)
	return err
}

func (p *Provider) apiLBClient() (azureAPILBAPI, error) {
	if p.apiLBAPI != nil {
		return p.apiLBAPI, nil
	}
	if p.publicIPClient == nil || p.loadBalancerClient == nil || p.networkInterfaceClient == nil {
		return nil, fmt.Errorf("the Azure public IP, load balancer and network interface clients are not initialised")
	}
	return armAPILBAPI{ips: p.publicIPClient, lbs: p.loadBalancerClient, nics: p.networkInterfaceClient}, nil
}

// publicIPAddress is an address resource's IP, "" while Azure has not
// allocated one.
func publicIPAddress(ip *armnetwork.PublicIPAddress) string {
	if ip == nil || ip.Properties == nil || ip.Properties.IPAddress == nil {
		return ""
	}
	return *ip.Properties.IPAddress
}

// ensureAPILoadBalancer creates (or, on a re-run, finds and repairs) the API
// public IP and load balancer, and returns the address the control plane is
// reached through. Nothing is created for a single control plane: its callers
// only reach here when ControlPlaneCount > 1.
func (p *Provider) ensureAPILoadBalancer(ctx context.Context, rg, cluster string) (string, error) {
	api, err := p.apiLBClient()
	if err != nil {
		return "", err
	}
	pipName := apiPublicIPName(cluster)
	pip, err := api.getPublicIP(ctx, rg, pipName)
	if err != nil && !azureNotFound(err) {
		return "", fmt.Errorf("reading API public IP %s: %w", pipName, err)
	}
	if err != nil {
		log.Printf("Creating API public IP %s", pipName)
		if err := api.createPublicIP(ctx, rg, pipName, apiPublicIPSpec(p.config.Location, cluster)); err != nil {
			return "", fmt.Errorf("creating API public IP %s: %w", pipName, err)
		}
		if pip, err = api.getPublicIP(ctx, rg, pipName); err != nil {
			return "", fmt.Errorf("reading API public IP %s: %w", pipName, err)
		}
	}
	address := publicIPAddress(pip)
	if address == "" {
		return "", fmt.Errorf("API public IP %s has no address allocated", pipName)
	}

	lbName := apiLoadBalancerName(cluster)
	lb, err := api.getLoadBalancer(ctx, rg, lbName)
	switch {
	case err != nil && !azureNotFound(err):
		return "", fmt.Errorf("reading API load balancer %s: %w", lbName, err)
	case err == nil && apiLoadBalancerComplete(lb):
		log.Printf("API load balancer %s already exists", lbName)
	default:
		log.Printf("Creating API load balancer %s (TCP %d → control planes) on %s", lbName, provider.APIServerPort, address)
		if err := api.createLoadBalancer(ctx, rg, lbName, apiLoadBalancerSpec(p.config.Location, p.config.SubscriptionID, rg, cluster)); err != nil {
			return "", fmt.Errorf("creating API load balancer %s: %w", lbName, err)
		}
	}
	return address, nil
}

// apiLoadBalancerAddress is the API public IP's address, "" (and no error) when
// the cluster has none — a single control plane.
func (p *Provider) apiLoadBalancerAddress(ctx context.Context, rg, cluster string) (string, error) {
	api, err := p.apiLBClient()
	if err != nil {
		return "", err
	}
	pip, err := api.getPublicIP(ctx, rg, apiPublicIPName(cluster))
	if azureNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading API public IP %s: %w", apiPublicIPName(cluster), err)
	}
	return publicIPAddress(pip), nil
}

// addAPIBackend puts a control plane's NIC behind the API load balancer.
// Idempotent: a NIC already in the pool is left untouched.
func (p *Provider) addAPIBackend(ctx context.Context, rg, cluster, vmName string) error {
	api, err := p.apiLBClient()
	if err != nil {
		return err
	}
	nicName := vmName + "-nic"
	nic, err := api.getNIC(ctx, rg, nicName)
	if err != nil {
		return fmt.Errorf("reading NIC %s: %w", nicName, err)
	}
	changed, err := nicWithAPIBackend(nic, apiBackendPoolID(p.config.SubscriptionID, rg, cluster))
	if err != nil {
		return fmt.Errorf("NIC %s: %w", nicName, err)
	}
	if !changed {
		return nil
	}
	if err := api.updateNIC(ctx, rg, nicName, *nic); err != nil {
		return fmt.Errorf("adding NIC %s to the API load balancer: %w", nicName, err)
	}
	log.Printf("Control plane %s is behind API load balancer %s", vmName, apiLoadBalancerName(cluster))
	return nil
}

// removeAPIBackend takes a control plane's NIC out of the API load balancer
// (before its machine is deleted). A NIC that no longer exists is not an error.
func (p *Provider) removeAPIBackend(ctx context.Context, rg, cluster, vmName string) error {
	api, err := p.apiLBClient()
	if err != nil {
		return err
	}
	nicName := vmName + "-nic"
	nic, err := api.getNIC(ctx, rg, nicName)
	if azureNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading NIC %s: %w", nicName, err)
	}
	if !nicWithoutAPIBackend(nic, apiBackendPoolID(p.config.SubscriptionID, rg, cluster)) {
		return nil
	}
	if err := api.updateNIC(ctx, rg, nicName, *nic); err != nil {
		return fmt.Errorf("removing NIC %s from the API load balancer: %w", nicName, err)
	}
	return nil
}
