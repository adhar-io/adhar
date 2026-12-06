package gcp

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"
	"adhar-io/adhar/platform/types"
)

// A 1 + 2 cluster (autoscaling to 4) on 100 GB boot disks, plus the 200 GB
// models pool disk already on SSD.
func autoSpec() *types.ClusterSpec {
	return &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 1}, NodeGroups: []types.NodeGroupSpec{
		{Name: "workers", Replicas: 2, AutoScaling: types.AutoScalingSpec{MinReplicas: 2, MaxReplicas: 4}},
		{Name: globals.ModelNodeGroupName, Replicas: 1, DiskSizeGB: 200, DiskType: "pd-balanced"},
	}}
}

func ssd(limit, used float64) (map[string]float64, map[string]float64) {
	return map[string]float64{"SSD_TOTAL_GB": limit}, map[string]float64{"SSD_TOTAL_GB": used}
}

// SSD is budgeted at the STARTING size: 2 workers × 100 + models 200 = 400 GB;
// the control plane 100 more. At maxWorkers (4) the workers are 400 GB. Boot
// disks never take the last ssdHeadroomGB (50), which CI workspaces draw.
func TestAutoDiskTypeTakesPdBalancedWhereSSDQuotaHoldsIt(t *testing.T) {
	limits, usage := ssd(1000, 100) // 900 available: everything fits, even at maxWorkers
	d := resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "us-central1")
	if d.controlPlane != "pd-balanced" || d.workers != "pd-balanced" || d.warning != "" {
		t.Errorf("all fits: %+v", d)
	}
	limits, usage = ssd(500, 50) // 450 - 50 headroom: starting workers + models (400) fit, the control plane does not
	d = resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "us-central1")
	if d.controlPlane != "pd-standard" || d.workers != "pd-balanced" {
		t.Errorf("workers fit, control plane does not: %+v", d)
	}
	// The live GCP case (2026-12-05): maxWorkers far above the starting size
	// used to deny SSD to the whole cluster. The starting cluster fits, so it is
	// on SSD, and a note (not a warning: nothing is wrong with this bring-up)
	// says what the autoscaler's extra workers get.
	limits, usage = ssd(600, 0) // start 400 + cp 100 + 50 headroom fit; full 600 + cp does not
	d = resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "us-central1")
	if d.controlPlane != "pd-balanced" || d.workers != "pd-balanced" {
		t.Fatalf("the starting cluster fits SSD_TOTAL_GB but did not get it: %+v", d)
	}
	if d.warning != "" {
		t.Errorf("a cluster whose starting size fits SSD is warned about: %s", d.warning)
	}
	for _, want := range []string{"not all 4 at maxWorkers", "take pd-standard", "at least 750 GB"} {
		if !strings.Contains(d.note, want) {
			t.Errorf("note lacks %q: %s", want, d.note)
		}
	}
	// The headroom is real: a cluster that would fill the quota to the last GB
	// leaves its control plane on pd-standard rather than starve CI.
	limits, usage = ssd(500, 0) // 400 + 100 = 500 = the whole quota
	if d := resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "r"); d.controlPlane != "pd-standard" || d.workers != "pd-balanced" {
		t.Errorf("boot disks took the CI workspaces' headroom: %+v", d)
	}
	// A smaller control-plane disk is what fits it back (control_plane_disk_size_gb).
	if d := resolveAutoDiskTypes(autoSpec(), 100, 50, limits, usage, true, "r"); d.controlPlane != "pd-balanced" || d.workers != "pd-balanced" {
		t.Errorf("a 50 GB control-plane disk was budgeted at the workers' 100: %+v", d)
	}
}

func TestAutoDiskTypeFallsBackToPdStandardAndSaysWhy(t *testing.T) {
	limits, usage := ssd(250, 0) // the default: 400 GB of starting workers + models do not fit
	d := resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "us-central1")
	if d.controlPlane != "pd-standard" || d.workers != "pd-standard" {
		t.Fatalf("short quota: %+v", d)
	}
	for _, want := range []string{"SSD_TOTAL_GB", "250 GB available of 250", "need 400 GB", "starting workers 200 GB", "models pool 200 GB",
		"50 GB left free for CI workspaces", "NotReady", "slow builds", "raise SSD_TOTAL_GB to at least 750 GB", "disk_type: pd-balanced"} {
		if !strings.Contains(d.warning, want) {
			t.Errorf("warning lacks %q:\n%s", want, d.warning)
		}
	}
	// Usage counts.
	limits, usage = ssd(1000, 700)
	if d := resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "r"); d.workers != "pd-standard" {
		t.Errorf("SSD already in use was not counted: %+v", d)
	}
}

// pd-standard throughput scales with size: a pd-standard disk auto chooses gets
// the 300 GB floor where DISKS_TOTAL_GB holds it for every node at full size.
func TestAutoPdStandardIsSizedForThroughput(t *testing.T) {
	quota := func(ssdLimit, disksLimit float64) (map[string]float64, map[string]float64) {
		return map[string]float64{"SSD_TOTAL_GB": ssdLimit, "DISKS_TOTAL_GB": disksLimit}, map[string]float64{}
	}
	limits, usage := quota(250, 4096) // SSD short; 5 nodes at full size × 300 = 1500 fits
	d := resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "r")
	if d.workers != "pd-standard" || d.pdStandardGB != pdStandardFloorGB || !strings.Contains(d.warning, "300 GB (not 100)") {
		t.Errorf("pd-standard fallback not sized for throughput: %+v", d)
	}
	limits, usage = quota(250, 1000) // DISKS_TOTAL_GB cannot hold 1500: configured size
	if d := resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "r"); d.pdStandardGB != 0 {
		t.Errorf("floored past DISKS_TOTAL_GB: %+v", d)
	}
	limits, usage = quota(250, 4096) // a disk already at the floor is left alone
	if d := resolveAutoDiskTypes(autoSpec(), 300, 0, limits, usage, true, "r"); d.pdStandardGB != 0 {
		t.Errorf("a 300 GB disk was resized: %+v", d)
	}
	limits, usage = quota(450, 4096) // only the control plane is pd-standard, and it is floored
	if d := resolveAutoDiskTypes(autoSpec(), 100, 0, limits, usage, true, "r"); d.controlPlane != "pd-standard" || d.workers != "pd-balanced" || d.pdStandardGB != pdStandardFloorGB {
		t.Errorf("pd-standard control plane not floored: %+v", d)
	}
	// What createComputeInstance and the quota preflight read.
	c := &Config{DiskType: "auto", DiskSize: 100, resolvedCPDiskType: "pd-standard", resolvedWorkerDiskType: "pd-balanced", resolvedPdStandardGB: 300}
	if c.bootDiskGB(c.controlPlaneDiskType(), 100) != 300 || c.bootDiskGB(c.workerDiskType(), 100) != 100 {
		t.Errorf("boot disk sizes: control plane %d, worker %d", c.bootDiskGB(c.controlPlaneDiskType(), 100), c.bootDiskGB(c.workerDiskType(), 100))
	}
	if got := gcpDiskNeeds(autoSpec(), c.bootDiskGB("pd-standard", 100), 100, "pd-standard", "pd-balanced"); got["DISKS_TOTAL_GB"] != 300 {
		t.Errorf("the preflight counts the control plane at %d GB, not the 300 it gets", got["DISKS_TOTAL_GB"])
	}
	if (&Config{DiskType: "pd-standard", resolvedPdStandardGB: 300}).bootDiskGB("pd-standard", 100) != 100 {
		t.Error("an explicit pd-standard was resized")
	}
}

// A scale-up under auto takes SSD while the quota holds the new workers and
// pd-standard (floored, warned) once it does not; unreadable quotas keep the
// group's type.
func TestScaledWorkersStayOnSSDWhereTheQuotaAllows(t *testing.T) {
	q := func(ssdLimit, ssdUsed float64) (map[string]float64, map[string]float64) {
		return map[string]float64{"SSD_TOTAL_GB": ssdLimit, "DISKS_TOTAL_GB": 4096}, map[string]float64{"SSD_TOTAL_GB": ssdUsed}
	}
	limits, usage := q(500, 350) // 150 available, 50 of it kept for CI workspaces
	if d := scaleDiskDecision("pd-balanced", 1, 100, limits, usage, true, "r"); d.workers != "pd-balanced" || d.warning != "" {
		t.Errorf("one more fits: %+v", d)
	}
	// The autoscaler never takes the CI workspaces' headroom either.
	if d := scaleDiskDecision("pd-balanced", 1, 100, limits, map[string]float64{"SSD_TOTAL_GB": 400}, true, "r"); d.workers != "pd-standard" {
		t.Errorf("a scale-up took the last 100 GB, leaving CI none: %+v", d)
	}
	d := scaleDiskDecision("pd-balanced", 2, 100, limits, usage, true, "r")
	if d.workers != "pd-standard" || d.pdStandardGB != pdStandardFloorGB {
		t.Fatalf("over quota: %+v", d)
	}
	for _, want := range []string{"150 GB available of 500", "2 new worker(s) need 200 GB", "300 GB pd-standard", "at least 600 GB"} {
		if !strings.Contains(d.warning, want) {
			t.Errorf("warning lacks %q: %s", want, d.warning)
		}
	}
	// A group that started on pd-standard gets SSD once the quota holds it.
	if d := scaleDiskDecision("pd-standard", 1, 100, limits, usage, true, "r"); d.workers != "pd-balanced" {
		t.Errorf("quota now holds it, yet: %+v", d)
	}
	if d := scaleDiskDecision("pd-balanced", 3, 100, nil, nil, false, "r"); d.workers != "pd-balanced" || d.pdStandardGB != 0 || d.warning != "" {
		t.Errorf("unreadable quota changed the inherited type: %+v", d)
	}
	// Through the provider, with no quota client: the inherited type, as before.
	p := &Provider{config: &Config{DiskType: "auto", DiskSize: 100}}
	p.resolveScaleDiskType(context.Background(), []NodeInfo{{InstanceName: "adhar-worker-workers-0", DiskType: "pd-balanced"}}, "adhar-worker-workers-", 2)
	if p.config.workerDiskType() != "pd-balanced" {
		t.Errorf("scale path without quotas: %s", p.config.workerDiskType())
	}
	// An explicit type is never touched.
	p = &Provider{config: &Config{DiskType: "pd-ssd", DiskSize: 100}}
	p.resolveScaleDiskType(context.Background(), nil, "", 5)
	if p.config.workerDiskType() != "pd-ssd" || p.config.resolvedPdStandardGB != 0 {
		t.Errorf("explicit pd-ssd changed: %s %d", p.config.workerDiskType(), p.config.resolvedPdStandardGB)
	}
}

func TestAnUnreadableSSDQuotaKeepsPdStandardAndWarns(t *testing.T) {
	for name, tc := range map[string]struct {
		limits map[string]float64
		ok     bool
	}{
		"probe error":    {nil, false},
		"metric missing": {map[string]float64{"CPUS": 24}, true},
	} {
		d := resolveAutoDiskTypes(autoSpec(), 100, 0, tc.limits, map[string]float64{}, tc.ok, "us-central1")
		if d.workers != "pd-standard" || d.controlPlane != "pd-standard" ||
			!strings.Contains(d.warning, "could not read the SSD_TOTAL_GB quota") || !strings.Contains(d.warning, "disk_type: pd-balanced") {
			t.Errorf("%s: %+v", name, d)
		}
	}
	// End to end through the provider: no clients = unreadable, never a
	// failure, and the warning goes through the logger (which `adhar up`
	// routes above its checklist), never straight to the terminal.
	var buf bytes.Buffer
	prev := logger.Output()
	logger.SetOutput(&buf)
	defer logger.SetOutput(prev)
	p := &Provider{config: &Config{Region: "us-central1", DiskSize: 100}}
	p.resolveAutoDiskType(context.Background(), autoSpec())
	if p.config.workerDiskType() != "pd-standard" || !strings.Contains(buf.String(), "SSD_TOTAL_GB") {
		t.Errorf("worker disk %s, logged %q", p.config.workerDiskType(), buf.String())
	}
	src, err := os.ReadFile("disk_auto.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"log.Print", "fmt.Fprint", "os.Stderr"} {
		if strings.Contains(string(src), banned) {
			t.Errorf("disk_auto.go writes around the logger (%s)", banned)
		}
	}
}

// An explicit disk_type is honoured exactly: never resolved, never inherited,
// and an explicit SSD type that does not fit is still refused.
func TestAnExplicitDiskTypeIsHonouredExactly(t *testing.T) {
	for _, dt := range []string{"pd-standard", "pd-balanced", "pd-ssd"} {
		c := &Config{DiskType: dt}
		if c.isAutoDiskType() {
			t.Errorf("%s read as auto", dt)
		}
		p := &Provider{config: c}
		p.resolveAutoDiskType(context.Background(), autoSpec())
		c.inheritAutoDiskType([]NodeInfo{{InstanceName: "x-worker-workers-0", DiskType: "pd-extreme"}}, "")
		if c.workerDiskType() != dt || c.controlPlaneDiskType() != dt {
			t.Errorf("explicit %s became worker %s / control plane %s", dt, c.workerDiskType(), c.controlPlaneDiskType())
		}
	}
	// Each role gets its own resolved type.
	if c := (&Config{resolvedCPDiskType: "pd-standard", resolvedWorkerDiskType: "pd-balanced"}); c.bootDiskType(true) != "pd-standard" || c.bootDiskType(false) != "pd-balanced" {
		t.Errorf("per-role boot disks: control plane %s, worker %s", c.bootDiskType(true), c.bootDiskType(false))
	}
	// Even a stale resolution never overrides an explicit type.
	if c := (&Config{DiskType: "pd-ssd", resolvedWorkerDiskType: "pd-standard", resolvedCPDiskType: "pd-standard"}); c.workerDiskType() != "pd-ssd" || c.controlPlaneDiskType() != "pd-ssd" {
		t.Errorf("a resolution overrode explicit pd-ssd: %s / %s", c.workerDiskType(), c.controlPlaneDiskType())
	}
	for _, dt := range []string{"", "auto", "AUTO"} {
		if !(&Config{DiskType: dt}).isAutoDiskType() {
			t.Errorf("%q is not auto", dt)
		}
	}
	c := &Config{DiskSize: 100, DiskType: "pd-balanced"}
	limits, usage := ssd(250, 0)
	if got := strings.Join(c.quotaProblems(autoSpec(), limits, usage), "\n"); !strings.Contains(got, "SSD_TOTAL_GB: need 500 GB") {
		t.Errorf("an explicit pd-balanced over quota was not refused: %q", got)
	}
	// And auto, once resolved, is counted as what it resolved to.
	auto := &Config{DiskSize: 100, resolvedCPDiskType: "pd-standard", resolvedWorkerDiskType: "pd-balanced"}
	got := gcpDiskNeeds(autoSpec(), 100, 100, auto.controlPlaneDiskType(), auto.workerDiskType())
	if got["SSD_TOTAL_GB"] != 2*100+200 || got["DISKS_TOTAL_GB"] != 100 {
		t.Errorf("resolved disk needs = %v", got)
	}
}

// Scale paths never resolve auto again: a scaled worker gets the disk its
// cluster's workers were created with (their adhar-boot-disk label).
func TestAutoscaledWorkersGetTheRecordedDiskType(t *testing.T) {
	workers := []NodeInfo{
		{InstanceName: "adhar-worker-models-0", DiskType: "pd-balanced"},
		{InstanceName: "adhar-worker-workers-0", DiskType: "pd-balanced"},
	}
	c := &Config{DiskType: "auto"}
	c.inheritAutoDiskType(workers, "adhar-worker-workers-")
	if c.workerDiskType() != "pd-balanced" {
		t.Errorf("group's recorded type not inherited: %s", c.workerDiskType())
	}
	// A group's OWN recorded type wins over another group's.
	c = &Config{DiskType: "auto"}
	c.inheritAutoDiskType([]NodeInfo{{InstanceName: "adhar-worker-workers-0", DiskType: "pd-standard"},
		{InstanceName: "adhar-worker-batch-0", DiskType: "pd-balanced"}}, "adhar-worker-batch-")
	if c.workerDiskType() != "pd-balanced" {
		t.Errorf("the batch group inherited %s, not its own pd-balanced", c.workerDiskType())
	}
	// A new group takes any general worker's type — never the models pool's.
	c = &Config{DiskType: "auto"}
	c.inheritAutoDiskType([]NodeInfo{{InstanceName: "adhar-worker-models-0", DiskType: "pd-balanced"},
		{InstanceName: "adhar-worker-workers-0", DiskType: "pd-standard"}}, "adhar-worker-batch-")
	if c.workerDiskType() != "pd-standard" {
		t.Errorf("a new group inherited %s", c.workerDiskType())
	}
	c = &Config{DiskType: "auto"}
	c.inheritAutoDiskType([]NodeInfo{{InstanceName: "adhar-worker-models-0", DiskType: "pd-balanced"}}, "")
	if c.workerDiskType() != "pd-standard" {
		t.Errorf("only the models pool recorded a type, yet workers got %s", c.workerDiskType())
	}
	// A cluster from before auto (no label) ran pd-standard.
	c = &Config{DiskType: "auto"}
	c.inheritAutoDiskType([]NodeInfo{{InstanceName: "adhar-worker-workers-0"}}, "adhar-worker-workers-")
	if c.workerDiskType() != "pd-standard" {
		t.Errorf("unlabelled cluster: %s", c.workerDiskType())
	}
	// A type resolved at create time is not replaced by inheritance.
	c = &Config{DiskType: "auto", resolvedWorkerDiskType: "pd-balanced"}
	c.inheritAutoDiskType([]NodeInfo{{InstanceName: "adhar-worker-workers-0", DiskType: "pd-standard"}}, "")
	if c.workerDiskType() != "pd-balanced" {
		t.Errorf("create-time resolution overridden: %s", c.workerDiskType())
	}
	// The label is what rediscovery (the in-cluster autoscaler, which has no
	// state file) reads the type from.
	insts := []*computepb.Instance{{
		Name: proto.String("adhar-worker-workers-0"), Tags: &computepb.Tags{Items: []string{instanceTag("adhar")}},
		Labels: map[string]string{bootDiskLabel: "pd-balanced"},
	}}
	if got := workerNodesFromInstances("adhar", "z", insts); len(got) != 1 || got[0].DiskType != "pd-balanced" {
		t.Errorf("rediscovered workers: %+v", got)
	}
}

// The decisions above only matter if the paths that build instances use them:
// createComputeInstance sizes the boot disk through bootDiskGB, and both scale
// paths (`adhar cluster scale`'s UpdateCluster and ScaleNodeGroup, which the
// node autoscaler drives) resolve the new workers' disk through
// resolveScaleDiskType rather than only inheriting the group's type.
func TestInstancePathsUseTheAutoDiskDecisions(t *testing.T) {
	src, err := os.ReadFile("provider.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if !strings.Contains(s, "diskSizeGb = p.config.bootDiskGB(diskTypeName, diskSizeGb)") {
		t.Error("createComputeInstance does not size the boot disk through bootDiskGB: a pd-standard disk auto chose keeps its 12 MB/s size")
	}
	if n := strings.Count(s, "p.resolveScaleDiskType(ctx, "); n != 2 {
		t.Errorf("%d scale paths resolve the new workers' disk through resolveScaleDiskType, want 2", n)
	}
	if strings.Contains(s, "p.config.inheritAutoDiskType(") {
		t.Error("a scale path still only inherits the group's disk type: workers added past the SSD quota fail, and a raised quota never reaches them")
	}
	if !strings.Contains(s, "cpGB, workerGB := c.bootDiskGB(") {
		t.Error("the quota preflight does not count the boot disks at the size auto gives them")
	}
}
