package azure

import (
	"testing"

	provider "adhar-io/adhar/platform/providers"
)

// A worker added by the autoscaler must match the node group it joins.
// Reading the provider-level VMSize instead gave every scaled worker the
// CONTROL PLANE's size: a cluster built with 4-vCPU Standard_E4bds_v5 workers
// grew 2-vCPU Standard_E2bds_v5 ones, so each new node brought half the CPU
// and — because an Azure VM's data-disk budget scales with its size — half the
// volume attach slots (4 rather than 8) that the scale-up was counting on.
func TestScaledWorkerTakesTheNodeGroupSizeNotTheControlPlaneSize(t *testing.T) {
	const prefix = "dev-worker-workers-"
	vms := []string{"dev-master-0", prefix + "0", prefix + "1"}
	sizes := map[string]string{
		"dev-master-0": "Standard_E2bds_v5",
		prefix + "0":   "Standard_E4bds_v5",
		prefix + "1":   "Standard_E4bds_v5",
	}
	got := pickWorkerVMSize(vms, provider.GroupNaming{Prefix: prefix}, "Standard_E2bds_v5", func(n string) string { return sizes[n] })
	if got != "Standard_E4bds_v5" {
		t.Fatalf("scaled worker size = %q, want the node group's Standard_E4bds_v5", got)
	}
}

func TestWorkerVMSizeFallsBackOnlyWhenTheGroupIsEmpty(t *testing.T) {
	got := pickWorkerVMSize([]string{"dev-master-0"}, provider.GroupNaming{Prefix: "dev-worker-workers-"}, "Standard_E2bds_v5",
		func(string) string { return "Standard_E2bds_v5" })
	if got != "Standard_E2bds_v5" {
		t.Fatalf("empty node group should fall back to the configured size, got %q", got)
	}
}

// An unreadable member (a VM mid-delete) must not decide the size on its own.
func TestWorkerVMSizeSkipsMembersThatReportNoSize(t *testing.T) {
	const prefix = "dev-worker-workers-"
	sizes := map[string]string{prefix + "0": "", prefix + "1": "Standard_E4bds_v5"}
	got := pickWorkerVMSize([]string{prefix + "0", prefix + "1"}, provider.GroupNaming{Prefix: prefix}, "Standard_E2bds_v5",
		func(n string) string { return sizes[n] })
	if got != "Standard_E4bds_v5" {
		t.Fatalf("got %q, want the size of the member that could be read", got)
	}
}

// The size is read from the group's members under EITHER name form: a
// simple-named cluster's `dev-workers-0` and a legacy `dev-worker-workers-0`
// both describe the group, and neither the control plane (`dev-cp-0`,
// `dev-master-0`) nor another group does.
func TestWorkerVMSizeReadsMembersUnderBothNames(t *testing.T) {
	sizes := map[string]string{
		"dev-cp-0":             "Standard_E2bds_v5",
		"dev-master-0":         "Standard_E2bds_v5",
		"dev-models-0":         "Standard_E16bds_v5",
		"dev-workers-0":        "Standard_E4bds_v5",
		"dev-worker-workers-0": "Standard_E8bds_v5",
	}
	size := func(n string) string { return sizes[n] }
	simple := vmNaming{cluster: "dev"}.group("workers")
	if got := pickWorkerVMSize([]string{"dev-cp-0", "dev-models-0", "dev-workers-0"}, simple, "fallback", size); got != "Standard_E4bds_v5" {
		t.Errorf("simple-named group: got %q", got)
	}
	legacy := vmNaming{cluster: "dev", legacy: true}.group("workers")
	if got := pickWorkerVMSize([]string{"dev-master-0", "dev-worker-workers-0"}, legacy, "fallback", size); got != "Standard_E8bds_v5" {
		t.Errorf("legacy group: got %q", got)
	}
	// A mixed group: a legacy cluster whose only readable member carries the
	// simple name still takes that member's size.
	if got := pickWorkerVMSize([]string{"dev-master-0", "dev-workers-0"}, legacy, "fallback", size); got != "Standard_E4bds_v5" {
		t.Errorf("mixed group: got %q", got)
	}
	if got := pickWorkerVMSize([]string{"dev-cp-0", "dev-master-0", "dev-models-0"}, simple, "fallback", size); got != "fallback" {
		t.Errorf("no member of the group: got %q, want the fallback", got)
	}
}
