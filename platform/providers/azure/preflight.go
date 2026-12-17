package azure

import (
	"context"
	"fmt"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// requiredNamespaces are the resource providers a kubeadm-on-VMs cluster cannot be
// built without.
//
// A fresh subscription has these UNREGISTERED, and the failure that causes is one
// of the least helpful in Azure: the create fails with
// `MissingSubscriptionRegistration` naming the namespace, not the VM you asked for,
// and only after the resource group and network already exist. Measured on
// subscription b8e6d308 (2026-09-26): Microsoft.Compute and Microsoft.Storage were
// both NotRegistered while Microsoft.Network was fine.
var requiredNamespaces = []string{
	"Microsoft.Compute",
	"Microsoft.Network",
	"Microsoft.Storage",
}

// requiredNamespacesFor adds what the cluster mode needs on top. An AKS cluster
// is a Microsoft.ContainerService resource, and a subscription that has never
// run one has that provider unregistered: the SDK then tries to register it
// with the platform's own credential, which may not hold
// `Microsoft.ContainerService/register/action`, and the create dies with a 403
// AuthorizationFailed that names neither AKS nor the remedy (subscription
// b8e6d308, 2026-12-09 — the first `clusterMode: managed` run on Azure).
func requiredNamespacesFor(managed bool) []string {
	out := append([]string(nil), requiredNamespaces...)
	if managed {
		out = append(out, "Microsoft.ContainerService")
	}
	return out
}

// Preflight proves this subscription can build the cluster before anything exists.
//
// The checks are ordered by how early they would otherwise bite, and each one
// reports the remedy rather than only the symptom.
func (p *Provider) Preflight(ctx context.Context, spec *types.ClusterSpec) []provider.Check {
	var checks []provider.Check

	// 1. Can we talk to the subscription at all, and is the resource group there?
	//    Everything else is meaningless if not.
	if p.resourceGroupClient != nil && p.config.ResourceGroup != "" {
		if _, err := p.resourceGroupClient.Get(ctx, p.config.ResourceGroup, nil); err != nil {
			return append(checks, provider.Check{
				Name:   "resource group " + p.config.ResourceGroup,
				Status: provider.CheckFail,
				Detail: err.Error(),
				Fix: fmt.Sprintf("Create it, or point `resourceGroup` at one that exists: "+
					"az group create --name %s --location %s", p.config.ResourceGroup, p.config.Location),
			})
		}
		checks = append(checks, provider.Check{
			Name:   "resource group " + p.config.ResourceGroup,
			Status: provider.CheckPass,
			Detail: "exists and is readable",
		})
	}

	checks = append(checks, p.preflightNamespaces(ctx)...)
	checks = append(checks, p.preflightCloudCredential())
	checks = append(checks, p.preflightVMSizes(ctx, spec)...)
	checks = append(checks, p.preflightQuota(ctx, spec))
	return checks
}

// preflightCloudCredential checks that the adhar-controlplane controllers will have a
// credential, BEFORE anything billable is created.
//
// azureCloudConfig refuses to write an azure.json that cannot authenticate, but
// it runs during cloud integration — after the VNet, the NSG, the public IPs
// and every VM already exist. A live run on 2026-10-04 failed at 3m50s having
// created three VMs (one Standard_E2bds_v5, two Standard_E4bds_v5) and three
// public IPs, all of which kept billing after the command exited with an error.
// The condition is known from configuration alone and needs no network call, so
// there is no reason to learn it late.
//
// `az login` is the trap: it is enough to CREATE the cluster, which is why
// everything up to this point succeeds, but a CLI token belongs to the operator
// and cannot be handed to a controller inside the cluster.
func (p *Provider) preflightCloudCredential() provider.Check {
	const name = "cloud-provider credential"

	// AKS gets a system-assigned identity from Azure (see managed.go) and no
	// azure.json of ours, so none of this applies.
	if p.isManagedMode() {
		return provider.Check{
			Name:   name,
			Status: provider.CheckPass,
			Detail: "managed AKS: Azure assigns the cluster identity",
		}
	}

	if strings.TrimSpace(p.config.ClientSecret) != "" {
		detail := "service principal configured"
		if strings.TrimSpace(p.config.ClientID) == "" || strings.TrimSpace(p.config.TenantID) == "" {
			return provider.Check{
				Name:   name,
				Status: provider.CheckFail,
				Detail: "clientSecret is set but clientId or tenantId is empty — all three are required",
				Fix:    credentialFixHint(p.config.SubscriptionID, p.config.ResourceGroup),
			}
		}
		return provider.Check{Name: name, Status: provider.CheckPass, Detail: detail}
	}

	// useManagedIdentity satisfies azureCloudConfig but cannot work on a cluster
	// this provider builds: nothing here assigns an identity to the VMs or grants
	// it a role (only the AKS path does, managed.go). Accepting the flag would
	// trade a fast, clear failure for a cloud-controller-manager that crash-loops
	// after the whole bootstrap has run.
	if p.config.UseManagedIdentity {
		return provider.Check{
			Name:   name,
			Status: provider.CheckFail,
			Detail: "useManagedIdentity is set, but this provider does not assign a managed identity " +
				"to the VMs it creates, nor grant it a role — the cloud-controller-manager would get no token",
			Fix: "Use a service principal instead, or `clusterMode: aks` where Azure assigns the identity. " +
				credentialFixHint(p.config.SubscriptionID, p.config.ResourceGroup),
		}
	}

	return provider.Check{
		Name:   name,
		Status: provider.CheckFail,
		Detail: "no service principal: `az login` can create the cluster, but the adhar-controlplane " +
			"cloud-controller-manager cannot use an operator's CLI token, so no load balancer is created " +
			"and every platform hostname stays unreachable",
		Fix: credentialFixHint(p.config.SubscriptionID, p.config.ResourceGroup),
	}
}

// credentialFixHint spells out the one command and the three fields, because
// the fix is mechanical and the cost of guessing it is a torn-down cluster.
func credentialFixHint(subscriptionID, resourceGroup string) string {
	scope := "/subscriptions/" + subscriptionID
	if resourceGroup != "" {
		scope += "/resourceGroups/" + resourceGroup
	}
	return fmt.Sprintf("az ad sp create-for-rbac --name adhar-platform --role Contributor --scopes %s "+
		"— then set providers.azure.clientId, clientSecret and tenantId from its output "+
		"(or export AZURE_CLIENT_ID, AZURE_CLIENT_SECRET, AZURE_TENANT_ID)", scope)
}

// preflightNamespaces reports any resource provider that is not registered.
//
// Registration is idempotent, takes a few minutes, and is nobody's idea of an
// interesting prerequisite — which is exactly why it should be checked rather than
// discovered halfway through a create.
func (p *Provider) preflightNamespaces(ctx context.Context) []provider.Check {
	if p.providersClient == nil {
		return nil
	}
	var out []provider.Check
	for _, ns := range requiredNamespacesFor(p.isManagedMode()) {
		resp, err := p.providersClient.Get(ctx, ns, nil)
		if err != nil {
			out = append(out, provider.Check{
				Name:   "resource provider " + ns,
				Status: provider.CheckWarn,
				Detail: "could not read its registration state: " + err.Error(),
				Fix:    provider.ExplainAccessError(err),
			})
			continue
		}
		state := ""
		if resp.RegistrationState != nil {
			state = *resp.RegistrationState
		}
		switch {
		case strings.EqualFold(state, "Registered"):
			out = append(out, provider.Check{
				Name:   "resource provider " + ns,
				Status: provider.CheckPass,
				Detail: "Registered",
			})
		case strings.EqualFold(state, "Registering"):
			// Not a failure: it finishes on its own, usually within minutes.
			out = append(out, provider.Check{
				Name:   "resource provider " + ns,
				Status: provider.CheckWarn,
				Detail: "still Registering — it will finish on its own",
				Fix:    "Wait for it: az provider show -n " + ns + " --query registrationState",
			})
		default:
			out = append(out, provider.Check{
				Name:   "resource provider " + ns,
				Status: provider.CheckFail,
				Detail: fmt.Sprintf("%s — no resource of this type can be created", state),
				Fix:    "az provider register --namespace " + ns + "   (takes a few minutes)",
			})
		}
	}
	return out
}

// plannedVMSizes is every size the create builds, resolved through the create
// path's own functions. Compute mode builds no worker when the spec has no node
// group; AKS builds a default system pool (createManagedCluster).
func (p *Provider) plannedVMSizes(spec *types.ClusterSpec) []provider.MachineRequest {
	managed := p.isManagedMode()
	return provider.PlannedMachines(spec, managed, p.config.controlPlaneSize(spec),
		func(group string) string { return p.config.workerSize(group, "", managed) }, managed)
}

// preflightVMSizes catches a size this region or subscription will not build —
// otherwise a create fails only when the first VM is requested, with the
// network already built.
//
// It used to check ONE size, the first node group's (else the control plane's):
// a control plane sized differently from the workers — every shipped config
// does that — or a models/batch pool of its own size was never checked. The
// region's size list and the subscription's SKU restrictions are each read
// ONCE here, however many sizes there are.
func (p *Provider) preflightVMSizes(ctx context.Context, spec *types.ClusterSpec) []provider.Check {
	reqs := p.plannedVMSizes(spec)
	if len(reqs) == 0 {
		return nil
	}
	if p.vmSizesClient == nil {
		return []provider.Check{{Name: "VM sizes", Status: provider.CheckWarn,
			Detail: "could not list the region's VM sizes; not checked"}}
	}
	cores, err := p.regionVMSizeCores(ctx)
	if err != nil {
		return []provider.Check{{Name: "VM sizes", Status: provider.CheckWarn,
			Detail: "could not list the region's VM sizes: " + err.Error()}}
	}
	return azureVMSizeChecks(reqs, p.config.Location, cores, p.skuRestrictions(ctx))
}

// azureVMSizeChecks judges each requested size: offered in the region (cores,
// keyed by lower-cased name), and not restricted for this subscription.
//
// Supported is not the same as AVAILABLE. VirtualMachineSizes.List said
// Standard_D4s_v3 was fine in malaysiawest; the create then failed at the first
// VM with `409 SkuNotAvailable: … Capacity Restrictions: Standard_D4s_v3` after
// the network, security group, public IP and NIC already existed (2026-09-26).
// Only ResourceSKUs carries the per-subscription restrictions that cause that.
func azureVMSizeChecks(reqs []provider.MachineRequest, location string, cores map[string]int, restrictions map[string]string) []provider.Check {
	checks := make([]provider.Check, 0, len(reqs))
	for _, r := range reqs {
		name := provider.MachineCheckName("VM size", r)
		key := provider.MachineConfigKey(r.Roles)
		n := cores[strings.ToLower(r.Type)]
		if n == 0 {
			checks = append(checks, provider.Check{Name: name, Status: provider.CheckFail,
				Detail: fmt.Sprintf("%s is not offered in %s", r.Type, location),
				Fix: fmt.Sprintf("set %s to a size this region has: "+
					"az vm list-skus --location %s --resource-type virtualMachines -o table", key, location)})
			continue
		}
		if why := restrictions[strings.ToLower(r.Type)]; why != "" {
			checks = append(checks, provider.Check{Name: name, Status: provider.CheckFail,
				Detail: fmt.Sprintf("%s is supported in %s but NOT available to this subscription: %s", r.Type, location, why),
				Fix: fmt.Sprintf("set %s to a size with no restrictions: "+
					"az vm list-skus --location %s --resource-type virtualMachines "+
					"--query \"[?!restrictions && capabilities[?name=='vCPUs' && value=='%d']].name\" -o tsv",
					key, location, n)})
			continue
		}
		checks = append(checks, provider.Check{Name: name, Status: provider.CheckPass,
			Detail: fmt.Sprintf("available to this subscription in %s, %d vCPU each", location, n)})
	}
	return checks
}

// regionVMSizeCores lists the region's VM sizes once: lower-cased name → vCPUs.
func (p *Provider) regionVMSizeCores(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	pager := p.vmSizesClient.NewListPager(p.config.Location, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, s := range page.Value {
			if s == nil || s.Name == nil || s.NumberOfCores == nil {
				continue
			}
			out[strings.ToLower(*s.Name)] = int(*s.NumberOfCores)
		}
	}
	return out, nil
}

// skuRestrictions reads, once, why this subscription cannot launch each
// restricted VM size in this location: lower-cased name → reasons. A size with
// no restriction is absent. nil when the list cannot be read — unreadable is not
// a reason to block, or the check would be stricter than the create itself.
func (p *Provider) skuRestrictions(ctx context.Context) map[string]string {
	if p.resourceSKUsClient == nil {
		return nil
	}
	filter := fmt.Sprintf("location eq '%s'", p.config.Location)
	pager := p.resourceSKUsClient.NewListPager(&armcompute.ResourceSKUsClientListOptions{
		Filter: &filter,
	})
	out := map[string]string{}
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil
		}
		for _, sku := range page.Value {
			if sku == nil || sku.Name == nil {
				continue
			}
			if sku.ResourceType == nil || !strings.EqualFold(*sku.ResourceType, "virtualMachines") {
				continue
			}
			var reasons []string
			for _, r := range sku.Restrictions {
				if r == nil {
					continue
				}
				reason := ""
				if r.ReasonCode != nil {
					reason = string(*r.ReasonCode)
				}
				scope := ""
				if r.Type != nil {
					scope = string(*r.Type)
				}
				if reason != "" || scope != "" {
					reasons = append(reasons, strings.TrimSpace(reason+" "+scope))
				}
			}
			if len(reasons) > 0 {
				out[strings.ToLower(*sku.Name)] = strings.Join(reasons, "; ")
			}
		}
	}
	return out
}

// preflightQuota compares the subscription's vCPU limits against the cluster at
// FULL size — control plane plus every node group's autoscaling MAXIMUM.
//
// checkQuota (called during the create) sizes against the STARTING replica count,
// which is the right question for "can I build this now". It is the wrong question
// for "will this platform work": the cluster boots on its floor, the catalogue needs
// more, the autoscaler asks, and the request is refused by a limit nobody checked.
// Azure enforces a per-family limit AND a region-wide total, and a create can fail
// on either, so both are reported.
func (p *Provider) preflightQuota(ctx context.Context, spec *types.ClusterSpec) provider.Check {
	need, detail := p.plannedVCPUs(ctx, spec)
	size := plannedVMSize(spec, p.config.workerSize("", "", false))
	if need == 0 {
		// preflightVMSizes already reported an unresolvable size; do not fail twice
		// for one cause.
		return provider.Check{
			Name:   "vCPU quota",
			Status: provider.CheckWarn,
			Detail: "skipped: no VM size could be resolved",
		}
	}
	raise := fmt.Sprintf("Raise BOTH \"Total Regional vCPUs\" and \"%s\" for %s "+
		"(Azure portal → Subscriptions → Usage + quotas). Check with: "+
		"az vm list-usage --location %s -o table",
		vmSizeFamilyQuotaName(size), p.config.Location, p.config.Location)

	if p.usageClient == nil {
		return provider.QuotaCheck("vCPU quota", 0, float64(need), "vCPU", raise)
	}
	var usages []*armcompute.Usage
	pager := p.usageClient.NewListPager(p.config.Location, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			c := provider.QuotaCheck("vCPU quota", 0, float64(need), "vCPU", raise)
			c.Detail = "could not read quotas: " + err.Error()
			return c
		}
		usages = append(usages, page.Value...)
	}

	// The tightest of the limits that apply is what actually stops a create.
	// The worker family holds the cluster minus the nodes another family
	// meters (the models pool's GPU VM, otherFamilyVCPUs); the regional total
	// holds everything.
	familyNeed := need - p.otherFamilyVCPUs(ctx, spec)
	var limit int64 = -1
	var limiting string
	limitNeed := need
	for _, u := range usages {
		if u == nil || u.Name == nil || u.Name.LocalizedValue == nil || u.Limit == nil {
			continue
		}
		name := *u.Name.LocalizedValue
		regional := strings.Contains(name, "Total Regional vCPUs")
		family := vmSizeFamilyQuotaName(size) != "" && strings.EqualFold(name, vmSizeFamilyQuotaName(size))
		if !regional && !family {
			continue
		}
		n := need
		if !regional {
			n = familyNeed
		}
		// Tightest = least headroom against what THIS limit must hold.
		if limit < 0 || *u.Limit-int64(n) < limit-int64(limitNeed) {
			limit, limiting, limitNeed = *u.Limit, name, n
		}
	}
	if limit < 0 {
		return provider.QuotaCheck("vCPU quota", 0, float64(need), "vCPU", raise)
	}
	c := provider.QuotaCheck("vCPU quota", float64(limit), float64(limitNeed), "vCPU", raise)
	c.Name = "vCPU quota (" + limiting + ")"
	c.Detail = fmt.Sprintf("%s: limit %d, cluster needs %d at full size (%s)",
		limiting, limit, limitNeed, detail)
	if limit < int64(limitNeed) {
		c.Status = provider.CheckFail
		if hint := p.quotaFitHint(ctx, spec, float64(limit)); hint != "" {
			c.Fix += " " + hint
		}
	}
	return c
}

// quotaFitHint names the largest maxWorkers the tightest limit pays for, sized
// the way plannedVCPUs sizes. With several node groups there is no single
// ceiling to name, so it says nothing.
func (p *Provider) quotaFitHint(ctx context.Context, spec *types.ClusterSpec, limit float64) string {
	if spec == nil || len(spec.NodeGroups) != 1 {
		return ""
	}
	// Every control plane of a highly available one costs its vCPU too.
	cpReplicas := provider.ControlPlaneCount(spec)
	ng := spec.NodeGroups[0]
	cp := p.vmSizeCores(ctx, p.config.Location, p.config.controlPlaneSize(spec))
	worker := p.vmSizeCores(ctx, p.config.Location, p.config.workerSize(ng.InstanceType, "", false))
	return provider.QuotaFitHint(limit, float64(cpReplicas*cp), float64(worker), ng.Replicas, "vCPU")
}

// plannedVCPUs is the cluster's vCPU appetite at FULL size, counting the control
// plane and each node group with THEIR OWN VM size.
//
// Sizing every node at the worker's size was wrong in both directions. It refused a
// create that would have succeeded: a control plane deliberately made smaller than
// the workers (2 vCPU + 2×4 = 10, exactly a 10 vCPU quota) was costed as 3×4 = 12
// and the whole create was blocked (centralindia, 2026-09-26). It would equally
// under-count a control plane LARGER than the workers.
//
// The provider already supports the distinction — `spec.ControlPlane.InstanceType`
// falls back to `config.vmSize` while node groups carry their own — so the check has
// to honour it too.
func (p *Provider) plannedVCPUs(ctx context.Context, spec *types.ClusterSpec) (int, string) {
	if spec == nil {
		return 0, ""
	}
	cores := func(size string) int {
		if size == "" {
			return 0
		}
		return p.vmSizeCores(ctx, p.config.Location, size)
	}

	cpSize := p.config.controlPlaneSize(spec)
	// Every control plane of a highly available one costs its vCPU too.
	cpReplicas := provider.ControlPlaneCount(spec)
	cpCores := cores(cpSize)
	total := cpReplicas * cpCores
	parts := []string{fmt.Sprintf("%d × %s at %d vCPU", cpReplicas, cpSize, cpCores)}

	for _, ng := range spec.NodeGroups {
		n := ng.Replicas
		if m := ng.AutoScaling.MaxReplicas; m > n {
			n = m
		}
		if n <= 0 {
			continue
		}
		size := p.config.workerSize(ng.InstanceType, "", false)
		c := cores(size)
		total += n * c
		parts = append(parts, fmt.Sprintf("%d × %s at %d vCPU", n, size, c))
	}
	return total, strings.Join(parts, " + ")
}
