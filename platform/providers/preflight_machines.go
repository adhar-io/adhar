package provider

import "adhar-io/adhar/platform/types"

// MachineRequest is one machine type a create will ask the cloud for, and what
// for ("control plane", "node group workers", …).
type MachineRequest struct {
	Type  string
	Roles []string
}

// PlannedMachines lists every DISTINCT machine type a cluster's create path will
// launch, so a provider's preflight can check each one against the region.
//
// Each provider used to check ONE type: AWS the first node group's (else the
// control plane's), Azure the same, GCP none at all, DigitalOcean none. A
// control plane sized differently from the workers — the norm, since every
// shipped config sets both — or a models/batch pool of its own type was never
// looked at, and a type the region does not offer failed at the first launch
// with the network already built (DigitalOcean, blr1, 2026-12-17).
//
// The caller passes its OWN resolvers, the functions its create path uses, so
// the check and the create can never disagree about which type is launched:
//
//   - cpType is the control plane's type; ignored when managed (the cloud runs
//     the control plane, nothing is launched for it).
//   - workerType resolves a node group's type from the group's own (possibly
//     empty) InstanceType.
//   - defaultPool adds the type the create uses when the spec has NO node
//     groups, for providers whose create builds a default pool then.
func PlannedMachines(spec *types.ClusterSpec, managed bool, cpType string, workerType func(groupType string) string, defaultPool bool) []MachineRequest {
	var out []MachineRequest
	add := func(t, role string) {
		if t == "" {
			return
		}
		for i := range out {
			if out[i].Type == t {
				out[i].Roles = append(out[i].Roles, role)
				return
			}
		}
		out = append(out, MachineRequest{Type: t, Roles: []string{role}})
	}
	if !managed {
		add(cpType, "control plane")
	}
	groups := 0
	if spec != nil {
		for _, ng := range spec.NodeGroups {
			add(workerType(ng.InstanceType), "node group "+ng.Name)
			groups++
		}
	}
	if groups == 0 && defaultPool {
		add(workerType(""), "workers")
	}
	return out
}

// MachineConfigKey names the provider-config key that sets the type for these
// roles, for a check's remedy.
func MachineConfigKey(roles []string) string {
	cp, workers := false, false
	for _, r := range roles {
		if r == "control plane" {
			cp = true
		} else {
			workers = true
		}
	}
	switch {
	case cp && workers:
		return "controlPlaneMachineType / workerMachineType"
	case cp:
		return "controlPlaneMachineType"
	default:
		return "workerMachineType"
	}
}

// MachineCheckName is the check name for one requested type, shared so every
// provider reports it the same way.
func MachineCheckName(noun string, r MachineRequest) string {
	name := noun + " " + r.Type + " ("
	for i, role := range r.Roles {
		if i > 0 {
			name += ", "
		}
		name += role
	}
	return name + ")"
}
