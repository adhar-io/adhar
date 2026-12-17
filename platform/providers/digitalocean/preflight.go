package digitalocean

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/digitalocean/godo"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Preflight proves the account can build THIS cluster before any droplet is
// created.
//
// DigitalOcean used the generic probe until 2026-12-17: list clusters and VPCs,
// which passes for any working token. A `prod` bring-up in blr1 asked for an
// m-4vcpu-32gb control plane, passed preflight, and the create then failed with
// `422 Size is not available in this region` — DigitalOcean offers a size per
// region and withdraws one from a region when it runs short, so a size slug
// that is valid, and offered elsewhere, is no promise. GET /v2/sizes already
// says, per slug, whether it is available and in which regions; this reads it
// once and checks every size the create path will ask for.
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
		Detail: "the DigitalOcean API answered for this token"}}

	var sizes map[string]godo.Size
	if s, err := p.sizesBySlug(ctx); err == nil {
		sizes = s
	}
	return append(checks, doSizeChecks(p.requestedSizes(spec), p.preflightRegion(spec), sizes)...)
}

// preflightRegion is the region the create path builds in: DOKS takes the
// spec's region when it names one, droplets always use the provider's.
func (p *Provider) preflightRegion(spec *types.ClusterSpec) string {
	if p.config.isManaged() && spec != nil && spec.Region != "" {
		return spec.Region
	}
	return p.config.Region
}

// requestedSizes lists every distinct size the create path resolves, through
// the same functions it uses (controlPlaneSize / workerSize), so the check and
// the create can never disagree about which slug is launched. Both create paths
// build a default pool when the spec declares no node group.
func (p *Provider) requestedSizes(spec *types.ClusterSpec) []provider.MachineRequest {
	managed := p.config.isManaged()
	return provider.PlannedMachines(spec, managed, p.config.controlPlaneSize(spec),
		func(group string) string { return p.config.workerSize(group, "", managed) }, true)
}

// doSizeChecks decides, from the account's size list (nil = unreadable), whether
// each requested size can be created in the region.
func doSizeChecks(reqs []provider.MachineRequest, region string, sizes map[string]godo.Size) []provider.Check {
	if sizes == nil {
		// Unknown is not a failure: the create itself is the authority, and a
		// size list that cannot be read must not block a bring-up that works.
		return []provider.Check{{Name: "droplet sizes", Status: provider.CheckWarn,
			Detail: "could not list droplet sizes; whether the configured sizes are offered in " + region + " is unverified"}}
	}
	checks := make([]provider.Check, 0, len(reqs))
	for _, r := range reqs {
		checks = append(checks, doSizeCheck(r, region, sizes))
	}
	return checks
}

func doSizeCheck(r provider.MachineRequest, region string, sizes map[string]godo.Size) provider.Check {
	name := provider.MachineCheckName("droplet size", r)
	key := provider.MachineConfigKey(r.Roles)
	s, ok := sizes[r.Type]
	if !ok {
		return provider.Check{Name: name, Status: provider.CheckFail,
			Detail: fmt.Sprintf("this account is not offered a droplet size %q", r.Type),
			Fix:    sizeFix(key, region, nil, sizes)}
	}
	if !s.Available {
		return provider.Check{Name: name, Status: provider.CheckFail,
			Detail: fmt.Sprintf("%s is currently unavailable in every region", r.Type),
			Fix:    sizeFix(key, region, &s, sizes)}
	}
	if !offeredIn(s, region) {
		detail := fmt.Sprintf("%s is not available in %s", r.Type, region)
		if len(s.Regions) > 0 {
			detail += " (offered in " + strings.Join(s.Regions, ", ") + ")"
		}
		return provider.Check{Name: name, Status: provider.CheckFail, Detail: detail,
			Fix: sizeFix(key, region, &s, sizes)}
	}
	return provider.Check{Name: name, Status: provider.CheckPass,
		Detail: fmt.Sprintf("%s is available in %s", r.Type, region)}
}

func offeredIn(s godo.Size, region string) bool {
	for _, r := range s.Regions {
		if strings.EqualFold(r, region) {
			return true
		}
	}
	return false
}

// sizeFix names sizes that ARE available in the region and at least as large as
// the one asked for — the same family first, then the cheapest — so the remedy
// is a slug to paste rather than a trip to the size list.
func sizeFix(key, region string, want *godo.Size, sizes map[string]godo.Size) string {
	alts := sizeAlternatives(want, region, sizes, 3)
	fix := fmt.Sprintf("set %s to a size offered in %s", key, region)
	if len(alts) > 0 {
		fix += ", e.g. " + strings.Join(alts, ", ")
	}
	if want != nil && want.Available && len(want.Regions) > 0 {
		fix += fmt.Sprintf(" — or move the cluster to a region that offers %s", want.Slug)
	}
	return fix + " (`doctl compute size list` shows the current list)"
}

func sizeAlternatives(want *godo.Size, region string, sizes map[string]godo.Size, n int) []string {
	family := ""
	if want != nil {
		family = sizeFamily(want.Slug)
	}
	var cands []godo.Size
	for _, s := range sizes {
		if !s.Available || !offeredIn(s, region) || strings.HasPrefix(s.Slug, "gpu-") {
			continue
		}
		if want != nil && (want.Slug == s.Slug || s.Vcpus < want.Vcpus || s.Memory < want.Memory) {
			continue
		}
		cands = append(cands, s)
	}
	sort.Slice(cands, func(i, j int) bool {
		fi, fj := sizeFamily(cands[i].Slug) == family, sizeFamily(cands[j].Slug) == family
		if fi != fj {
			return fi
		}
		if cands[i].PriceMonthly != cands[j].PriceMonthly {
			return cands[i].PriceMonthly < cands[j].PriceMonthly
		}
		return cands[i].Slug < cands[j].Slug
	})
	out := make([]string, 0, n)
	for _, s := range cands {
		if len(out) == n {
			break
		}
		out = append(out, s.Slug)
	}
	return out
}

// sizeFamily is a slug's family prefix: "m" for m-4vcpu-32gb, "g" for
// g-8vcpu-32gb, "m3" for m3-4vcpu-32gb.
func sizeFamily(slug string) string {
	if i := strings.Index(slug, "-"); i > 0 {
		return slug[:i]
	}
	return slug
}

var _ provider.Preflighter = (*Provider)(nil)
