package gcp

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Preflight proves this project lets the configured service account build the
// cluster, before anything is created.
//
// GCP used the generic probe until 2026-12-09: one `instances.list`, which
// passes for any account with a compute role. The first `clusterMode: managed`
// run then passed preflight with a service account that held no GKE role,
// created the VPC and subnet, and failed on `container.clusters.get` — leaving
// both behind. GCP answers the real question directly:
// projects.testIamPermissions returns which of a list of permissions the
// caller holds, without creating or changing anything, so this asks for every
// permission the chosen mode's create path uses.
func (p *Provider) Preflight(ctx context.Context, spec *types.ClusterSpec) []provider.Check {
	if err := p.ValidatePermissions(ctx); err != nil {
		return []provider.Check{{
			Name:   "credentials and API access",
			Status: provider.CheckFail,
			Detail: err.Error(),
			Fix:    provider.ExplainAccessError(err),
		}}
	}
	checks := []provider.Check{{Name: "credentials and API access", Status: provider.CheckPass,
		Detail: "the Compute Engine API answered for project " + p.config.ProjectID}}
	checks = append(checks, p.permissionCheck(ctx, spec))
	if c, ok := p.volumeCheck(ctx, spec); ok {
		checks = append(checks, c)
	}
	return append(checks, p.preflightMachineTypes(ctx, spec)...)
}

// plannedMachineTypes is every type the create builds, resolved through the
// create path's own functions. Compute mode builds no worker when the spec has
// no node group; GKE builds a default pool (createManagedCluster).
func (p *Provider) plannedMachineTypes(spec *types.ClusterSpec) []provider.MachineRequest {
	managed := p.isManagedMode()
	return provider.PlannedMachines(spec, managed, p.config.controlPlaneSize(spec),
		func(group string) string { return p.config.workerSize(group, "", managed) }, managed)
}

// preflightMachineTypes catches a machine type the cluster's zone does not sell.
//
// GCP had no such check: a type the zone lacks (C3 and N4 are in only some
// zones of a region, and the family names hide it) failed at the first
// instances.insert, or GKE's node-pool create, after the network, subnet and
// firewall rules already existed. Every instance and every GKE node pool is in
// the ONE configured zone, so that is the zone asked about, per distinct type.
func (p *Provider) preflightMachineTypes(ctx context.Context, spec *types.ClusterSpec) []provider.Check {
	reqs := p.plannedMachineTypes(spec)
	if len(reqs) == 0 {
		return nil
	}
	if p.machineTypesClient == nil || p.config.Zone == "" {
		return []provider.Check{{Name: "machine types", Status: provider.CheckWarn,
			Detail: "could not ask the zone which machine types it offers; not checked"}}
	}
	offered := map[string]bool{}
	for _, r := range reqs {
		_, err := p.machineTypesClient.Get(ctx, &computepb.GetMachineTypeRequest{
			Project: p.config.ProjectID, Zone: p.config.Zone, MachineType: r.Type})
		switch {
		case err == nil:
			offered[r.Type] = true
		case gcpNotFound(err):
			offered[r.Type] = false
		}
		// Any other error leaves the type absent from the map: unknown.
	}
	return gcpMachineTypeChecks(reqs, p.config.Zone, offered)
}

// gcpMachineTypeChecks judges each requested type: offered maps a type to
// whether the zone sells it, and a type missing from it could not be read.
func gcpMachineTypeChecks(reqs []provider.MachineRequest, zone string, offered map[string]bool) []provider.Check {
	checks := make([]provider.Check, 0, len(reqs))
	for _, r := range reqs {
		name := provider.MachineCheckName("machine type", r)
		ok, known := offered[r.Type]
		switch {
		case !known:
			checks = append(checks, provider.Check{Name: name, Status: provider.CheckWarn,
				Detail: fmt.Sprintf("could not confirm %s is offered in %s", r.Type, zone)})
		case !ok:
			checks = append(checks, provider.Check{Name: name, Status: provider.CheckFail,
				Detail: fmt.Sprintf("%s is not offered in zone %s", r.Type, zone),
				Fix: fmt.Sprintf("set %s to a type the zone sells (`gcloud compute machine-types list --zones %s`), "+
					"or set zone to one that sells %s (`gcloud compute machine-types list --filter=name=%s`)",
					provider.MachineConfigKey(r.Roles), zone, r.Type, r.Type)})
		default:
			checks = append(checks, provider.Check{Name: name, Status: provider.CheckPass,
				Detail: "offered in zone " + zone})
		}
	}
	return checks
}

// gcpNotFound reports whether a Compute API error is a 404, i.e. an answer
// ("no such thing here"), not a failure to ask.
func gcpNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "404") || strings.Contains(msg, "notfound") || strings.Contains(msg, "not found")
}

// gcpPermission is one permission the create path uses and the predefined role
// that grants it, for the remedy.
type gcpPermission struct{ name, role string }

// computePermissions are what both modes do with Compute Engine: the VPC
// network and subnet come from the same helpers in either mode.
var computePermissions = []gcpPermission{
	{"compute.networks.create", "roles/compute.networkAdmin"},
	{"compute.networks.get", "roles/compute.networkAdmin"},
	{"compute.subnetworks.create", "roles/compute.networkAdmin"},
	{"compute.subnetworks.get", "roles/compute.networkAdmin"},
	{"compute.firewalls.create", "roles/compute.securityAdmin"},
}

// kubeadmPermissions are compute mode's: the instances and their disks. The
// nodes run as a service account, which the caller must be allowed to attach.
var kubeadmPermissions = []gcpPermission{
	{"compute.instances.create", "roles/compute.instanceAdmin.v1"},
	{"compute.instances.delete", "roles/compute.instanceAdmin.v1"},
	{"compute.disks.create", "roles/compute.instanceAdmin.v1"},
	{"iam.serviceAccounts.actAs", "roles/iam.serviceAccountUser"},
}

// gkePermissions are managed mode's. The cluster and its operations need
// container.clusters.*; installing the platform INTO the cluster goes through
// GKE's IAM authorizer, which admits the CRDs and cluster-wide RBAC the
// platform applies only for a role that grants them (Kubernetes Engine Admin
// does; Cluster Admin manages clusters but cannot write inside them). The node
// pools run as the Compute Engine default service account, hence actAs.
var gkePermissions = []gcpPermission{
	{"container.clusters.create", "roles/container.admin"},
	{"container.clusters.get", "roles/container.admin"},
	{"container.clusters.update", "roles/container.admin"},
	{"container.clusters.delete", "roles/container.admin"},
	{"container.operations.get", "roles/container.admin"},
	{"container.customResourceDefinitions.create", "roles/container.admin"},
	{"container.clusterRoleBindings.create", "roles/container.admin"},
	{"iam.serviceAccounts.actAs", "roles/iam.serviceAccountUser"},
}

// haPermissions are what a highly available compute-mode control plane adds:
// its API load balancer (api_lb.go). Asked only for such a spec, so a
// single-control-plane create is checked exactly as before.
var haPermissions = []gcpPermission{
	{"compute.addresses.create", "roles/compute.loadBalancerAdmin"},
	{"compute.addresses.use", "roles/compute.loadBalancerAdmin"},
	{"compute.forwardingRules.create", "roles/compute.loadBalancerAdmin"},
	{"compute.regionBackendServices.create", "roles/compute.loadBalancerAdmin"},
	{"compute.regionBackendServices.use", "roles/compute.loadBalancerAdmin"},
	{"compute.regionHealthChecks.create", "roles/compute.loadBalancerAdmin"},
	{"compute.regionHealthChecks.useReadOnly", "roles/compute.loadBalancerAdmin"},
	{"compute.instanceGroups.create", "roles/compute.instanceAdmin.v1"},
	{"compute.instanceGroups.update", "roles/compute.instanceAdmin.v1"},
	{"compute.instanceGroups.use", "roles/compute.instanceAdmin.v1"},
}

// requiredPermissions is what the create path of a mode uses.
func requiredPermissions(managed bool) []gcpPermission {
	return requiredPermissionsFor(managed, false)
}

// requiredPermissionsFor is requiredPermissions with the highly available
// control plane's load balancer added when ha (compute mode only — a managed
// control plane is the cloud's).
func requiredPermissionsFor(managed, ha bool) []gcpPermission {
	out := append([]gcpPermission(nil), computePermissions...)
	if managed {
		return append(out, gkePermissions...)
	}
	out = append(out, kubeadmPermissions...)
	if ha {
		out = append(out, haPermissions...)
	}
	return out
}

func (p *Provider) permissionCheck(ctx context.Context, spec *types.ClusterSpec) provider.Check {
	const name = "IAM permissions for the create"
	mode := "compute (kubeadm on Compute Engine)"
	managed := p.isManagedMode()
	if managed {
		mode = "managed (GKE)"
	}
	if p.testPermissions == nil {
		return provider.Check{Name: name, Status: provider.CheckWarn,
			Detail: "the Resource Manager API client could not be built, so the service account's permissions are unverified"}
	}
	want := requiredPermissionsFor(managed, spec != nil && provider.IsHAControlPlane(spec))
	names := make([]string, 0, len(want))
	for _, w := range want {
		names = append(names, w.name)
	}
	held, err := p.testPermissions(ctx, names)
	if err != nil {
		return provider.Check{Name: name, Status: provider.CheckWarn,
			Detail: "could not ask projects.testIamPermissions: " + err.Error(),
			Fix:    "enable cloudresourcemanager.googleapis.com on " + p.config.ProjectID + " so the preflight can check permissions"}
	}
	return judgePermissions(p.config.ProjectID, mode, want, held)
}

// judgePermissions turns testIamPermissions' answer into the check: every
// missing permission named, and the roles that grant them.
func judgePermissions(project, mode string, want []gcpPermission, held []string) provider.Check {
	const name = "IAM permissions for the create"
	has := map[string]bool{}
	for _, h := range held {
		has[h] = true
	}
	var missing []string
	roles := map[string]bool{}
	for _, w := range want {
		if !has[w.name] {
			missing = append(missing, w.name)
			roles[w.role] = true
		}
	}
	if len(missing) == 0 {
		return provider.Check{Name: name, Status: provider.CheckPass,
			Detail: fmt.Sprintf("the service account holds the %d permissions a %s create uses", len(want), mode)}
	}
	grant := make([]string, 0, len(roles))
	for r := range roles {
		grant = append(grant, r)
	}
	sort.Strings(grant)
	var fix strings.Builder
	fmt.Fprintf(&fix, "Grant the service account %s on project %s, as a project owner, e.g.:", strings.Join(grant, " and "), project)
	for _, r := range grant {
		fmt.Fprintf(&fix, "\n    gcloud projects add-iam-policy-binding %s --member serviceAccount:<service-account-email> --role %s", project, r)
	}
	return provider.Check{Name: name, Status: provider.CheckFail,
		Detail: fmt.Sprintf("a %s create needs %d permission(s) the service account does not hold: %s", mode, len(missing), strings.Join(missing, ", ")),
		Fix:    fix.String()}
}
