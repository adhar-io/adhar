package gcp

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	computepb "cloud.google.com/go/compute/apiv1/computepb"
)

// A zone STOCKOUT is GCP running out of a machine type or disk in one zone:
// ZONE_RESOURCE_POOL_EXHAUSTED[_WITH_DETAILS], with a reason such as
// persistent_disk_availability or resource_availability. It is not a quota and
// nothing in the configuration is wrong, and the raw error says neither — nor
// which zones could take the machine instead.
//
// Live on 2026-12-17: `adhar up` on asia-southeast1 built the VPC, subnet and
// five firewall rules, then failed on the very first machine with "A 50GB
// pd-balanced disk is currently unavailable in the asia-southeast1-a zone". The
// whole compute-mode cluster lives in ONE zone (providers.gcp.config.zone: its
// nodes, the API load balancer's instance group), so the remedy depends on
// whether anything zonal exists yet:
//
//   - the FIRST control-plane machine: nothing is in the zone, so the cluster
//     can move — name the region's other zones that offer the machine type
//     (the network and firewall are regional/global and are reused);
//   - any later machine: the cluster already runs in the zone, and a different
//     zone would split it — retry later, or use a machine type the zone has.

// remedySeparator attaches advice to an error; cmd/up's failure panel splits
// on it and keeps the advice whole (provision_summary.go remedyMarker).
const remedySeparator = "\n\n  → "

// zoneStockoutError is a failed instance create that GCP refused for capacity.
type zoneStockoutError struct {
	err         error
	zone        string
	region      string
	machineType string
	// otherZones are the region's other zones that offer machineType; empty
	// when they could not be read.
	otherZones []string
	// movable: nothing of the cluster is in the zone yet, so it can move.
	movable bool
}

func (e *zoneStockoutError) Unwrap() error { return e.err }

func (e *zoneStockoutError) Error() string {
	return e.err.Error() + remedySeparator + e.remedy()
}

func (e *zoneStockoutError) remedy() string {
	what := fmt.Sprintf("GCP has no capacity right now for a %s machine (or its boot disk) in zone %s. "+
		"This is a zone stockout: not a quota, and nothing in the configuration is wrong.", e.machineType, e.zone)
	if !e.movable {
		return what + fmt.Sprintf(" This cluster already runs in %s, so do NOT change providers.gcp.config.zone — "+
			"a node in another zone would split it. Re-run later, when %s has capacity again, or pick a machine "+
			"type that zone can still supply.", e.zone, e.zone)
	}
	move := fmt.Sprintf(" Nothing of the cluster is in %s yet, so it can move: set providers.gcp.config.zone to ", e.zone)
	if len(e.otherZones) > 0 {
		move += fmt.Sprintf("another zone of %s that offers %s (%s)", e.region, e.machineType, strings.Join(e.otherZones, ", "))
	} else {
		move += fmt.Sprintf("another zone of %s", e.region)
	}
	return what + move + " and run adhar up again — the VPC, subnet and firewall rules already created are reused. " +
		"Or re-run later in the same zone."
}

// isZoneStockout reports whether err is GCP refusing an instance for capacity.
func isZoneStockout(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ZONE_RESOURCE_POOL_EXHAUSTED") ||
		strings.Contains(msg, "persistent_disk_availability") ||
		strings.Contains(msg, "resource_availability")
}

// asZoneStockout returns err as a zoneStockoutError when it is a stockout,
// otherwise err unchanged. The alternatives are read best effort.
func (p *Provider) asZoneStockout(ctx context.Context, err error, machineType string) error {
	if !isZoneStockout(err) {
		return err
	}
	return &zoneStockoutError{
		err: err, zone: p.config.Zone, region: p.config.Region, machineType: machineType,
		otherZones: p.zonesOffering(ctx, machineType),
	}
}

// markMovable records that the stockout hit the cluster's first machine.
func markMovable(err error) error {
	var se *zoneStockoutError
	if errors.As(err, &se) {
		se.movable = true
	}
	return err
}

// zonesOffering lists the region's zones, other than the configured one, that
// offer machineType. Best effort: nil when the region cannot be read.
func (p *Provider) zonesOffering(ctx context.Context, machineType string) []string {
	if p.regionsClient == nil {
		return nil
	}
	r, err := p.regionsClient.Get(ctx, &computepb.GetRegionRequest{Project: p.config.ProjectID, Region: p.config.Region})
	if err != nil {
		return nil
	}
	var out []string
	for _, url := range r.GetZones() {
		z := path.Base(url)
		if z == "" || z == p.config.Zone {
			continue
		}
		if p.machineTypesClient != nil && machineType != "" {
			if _, err := p.machineTypesClient.Get(ctx, &computepb.GetMachineTypeRequest{
				Project: p.config.ProjectID, Zone: z, MachineType: machineType}); err != nil && gcpNotFound(err) {
				continue
			}
		}
		out = append(out, z)
	}
	sort.Strings(out)
	return out
}
