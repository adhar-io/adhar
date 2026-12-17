package gcp

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The error `adhar up` printed on 2026-12-17 (asia-southeast1-a, first machine).
const liveStockout = `operation failed: errors:{code:"ZONE_RESOURCE_POOL_EXHAUSTED" error_details:{localized_message:{locale:"en-US" message:"A 50GB pd-balanced disk is currently unavailable in the asia-southeast1-a zone. Please try your request again in another zone."}} error_details:{error_info:{domain:"compute.googleapis.com" metadatas:{key:"diskType" value:"pd-balanced"} reason:"persistent_disk_availability"}} message:"The zone 'projects/adhar-cloud/zones/asia-southeast1-a' does not have enough resources available to fulfill the request.  Try a different zone, or try again later."}`

func TestAZoneStockoutIsRecognisedAndNothingElseIs(t *testing.T) {
	if !isZoneStockout(errors.New(liveStockout)) {
		t.Fatal("the live ZONE_RESOURCE_POOL_EXHAUSTED error was not recognised")
	}
	if !isZoneStockout(errors.New(`code:"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"`)) {
		t.Fatal("the _WITH_DETAILS variant was not recognised")
	}
	for _, other := range []string{
		`Quota 'CPUS_ALL_REGIONS' exceeded. Limit: 12.0 globally.`,
		`googleapi: Error 403: Required 'compute.instances.create' permission`,
		`The resource 'projects/p/zones/z/instances/adhar-cp-0' already exists`,
	} {
		if isZoneStockout(errors.New(other)) {
			t.Errorf("%q was read as a stockout", other)
		}
	}
	if isZoneStockout(nil) {
		t.Error("nil was read as a stockout")
	}
}

func stockout(movable bool, zones []string) error {
	return &zoneStockoutError{
		err: fmt.Errorf("failed to wait for instance creation: %w", errors.New(liveStockout)), zone: "asia-southeast1-a",
		region: "asia-southeast1", machineType: "e2-standard-8", otherZones: zones, movable: movable,
	}
}

func TestTheFirstMachinesStockoutNamesTheZonesItCanMoveTo(t *testing.T) {
	err := markMovable(stockout(false, []string{"asia-southeast1-b", "asia-southeast1-c"}))
	// Wrapped as createMasterNodes and CreateCluster wrap it.
	msg := fmt.Errorf("failed to create cluster infrastructure: %w",
		fmt.Errorf("failed to create master node adhar-cp-0: %w", err)).Error()

	if strings.Count(msg, remedySeparator) != 1 {
		t.Fatalf("the remedy must be attached exactly once:\n%s", msg)
	}
	remedy := msg[strings.Index(msg, remedySeparator)+len(remedySeparator):]
	for _, want := range []string{"zone stockout", "not a quota", "providers.gcp.config.zone",
		"asia-southeast1-b, asia-southeast1-c", "e2-standard-8", "reused"} {
		if !strings.Contains(remedy, want) {
			t.Errorf("remedy lacks %q:\n%s", want, remedy)
		}
	}
	if strings.Contains(remedy, "do NOT change") {
		t.Errorf("a movable stockout must not forbid moving:\n%s", remedy)
	}
	var se *zoneStockoutError
	if !errors.As(errors.New(msg), &se) && !errors.As(fmt.Errorf("x: %w", err), &se) {
		t.Error("the stockout must stay reachable through errors.As")
	}
}

func TestALaterMachinesStockoutNeverSuggestsMovingTheZone(t *testing.T) {
	remedy := stockout(false, []string{"asia-southeast1-b"}).Error()
	if !strings.Contains(remedy, "do NOT change providers.gcp.config.zone") {
		t.Errorf("a cluster already in the zone must be told not to move:\n%s", remedy)
	}
	if strings.Contains(remedy, "asia-southeast1-b") {
		t.Errorf("a non-movable remedy must not offer another zone:\n%s", remedy)
	}
}

func TestAStockoutWithUnreadableZonesStillSaysWhatToDo(t *testing.T) {
	remedy := markMovable(stockout(false, nil)).Error()
	if !strings.Contains(remedy, "another zone of asia-southeast1") {
		t.Errorf("remedy without a zone list:\n%s", remedy)
	}
}

func TestMarkMovableLeavesOtherErrorsAlone(t *testing.T) {
	plain := errors.New("quota exceeded")
	if got := markMovable(plain); got != plain {
		t.Errorf("markMovable changed a non-stockout error: %v", got)
	}
}

// cmd/up's failure panel splits cause from remedy on this exact string
// (provision_summary.go remedyMarker); a different one would bury the remedy.
func TestTheRemedySeparatorIsTheOneTheFailurePanelSplitsOn(t *testing.T) {
	if remedySeparator != "\n\n  → " {
		t.Fatalf("remedySeparator = %q; cmd/up splits on %q", remedySeparator, "\n\n  → ")
	}
}
