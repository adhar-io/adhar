package civo

import (
	"context"
	"fmt"
	"strings"

	"github.com/civo/civogo"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Preflight implements provider.Preflighter: the credential probe the generic
// path ran, plus the account's core and RAM quota against the cluster at FULL
// size.
//
// Civo had no preflight, so a mum1 account with a 70-core limit accepted
// maxWorkers: 10 of g4c.kube.small (80 cores of workers alone) beside a 32-core
// models node, and the cluster booted at its floor. The autoscaler then asked
// Civo for nodes the account could never hold (2026-12-12). Sizing to the
// starting count is the trap provider.QuotaCheck describes.
func (p *Provider) Preflight(ctx context.Context, spec *types.ClusterSpec) []provider.Check {
	if err := p.ValidatePermissions(ctx); err != nil {
		return []provider.Check{{Name: "credentials and API access", Status: provider.CheckFail,
			Detail: err.Error(), Fix: provider.ExplainAccessError(err)}}
	}
	checks := []provider.Check{{Name: "credentials and API access", Status: provider.CheckPass,
		Detail: "the Civo API answered with this token"}}

	checks = append(checks, p.placementChecks(spec)...)
	checks = append(checks, p.managedControlPlaneChecks(spec)...)
	checks = append(checks, p.ignoredConfigChecks()...)

	size := p.fullSize(spec)
	if len(size.unknown) > 0 {
		checks = append(checks, provider.Check{Name: "Civo quota", Status: provider.CheckWarn,
			Detail: fmt.Sprintf("cannot size %v, so the quota check counts only the sizes it knows", size.unknown),
			Fix:    "check `civo kubernetes size` and the account quota by hand"})
	}
	q, err := p.client.GetQuota()
	if err != nil {
		c := provider.QuotaCheck("Civo core quota", 0, float64(size.cpu()), "cores", civoQuotaRaise)
		c.Detail = "could not read the quota: " + err.Error()
		return append(checks, c)
	}
	checks = append(checks, size.checks(q)...)
	return append(checks, p.apiLoadBalancerChecks(spec, q)...)
}

// apiLoadBalancerChecks refuses a highly available compute cluster the account
// has no load balancer left for. Unlike the Gateway's, the API load balancer
// is not optional — no control plane is reachable without it — so a full
// quota is a refusal, before a single instance bills. A re-run whose load
// balancer already exists needs none.
func (p *Provider) apiLoadBalancerChecks(spec *types.ClusterSpec, q *civogo.Quota) []provider.Check {
	if p.config == nil || provider.ClusterModeIsManaged(p.config.ClusterMode) || !provider.IsHAControlPlane(spec) {
		return nil
	}
	if lb, err := p.findComputeAPILB(spec.Name); err == nil && lb != nil {
		return nil
	}
	if short := apiLBQuotaShortfall(q); short != "" {
		return []provider.Check{{Name: "Civo load-balancer quota", Status: provider.CheckFail,
			Detail: "a highly available control plane needs a load balancer for its API: " + short,
			Fix:    civoQuotaRaise + " Or set controlPlaneReplicas: 1 (no load balancer)."}}
	}
	return []provider.Check{{Name: "Civo load-balancer quota", Status: provider.CheckPass,
		Detail: fmt.Sprintf("room for the API load balancer of %d control planes", provider.ControlPlaneCount(spec))}}
}

// managedControlPlaneChecks refuses, before anything bills, a managed Civo
// cluster as the platform's own cluster. Civo HOSTS the k3s server: it runs on
// none of the cluster's nodes, its size cannot be chosen, and there is no HA
// option. Its memory ceiling is the cause of every managed bring-up that ever
// failed here (7 of 7, 2026-10 to 2026-12-14). Measured 2026-12-15 on a bare
// 1-node cluster (k3s 1.35.0) with the server's own /metrics: idle at ~560 MB
// RSS, it died at ~1.6 GB while applying the platform's CRDs, after about 60
// of 281 (~5.4 MB of the corpus's 17 MB of schema), and never came back —
// TLS handshakes to :6443 time out while Civo reports the cluster ACTIVE with
// every condition True. The CRDs are persisted, so every restart reloads them
// and dies again. The bootstrap alone (Argo CD, CNPG, Gateway API, Crossplane
// and 45 XRDs) is at that edge, and even with every schema description stripped
// the platform's CRDs are 5.5 MB. No profile fits, so this is a refusal, not
// a warning.
func (p *Provider) managedControlPlaneChecks(spec *types.ClusterSpec) []provider.Check {
	if p.config == nil || !provider.ClusterModeIsManaged(p.config.ClusterMode) {
		return nil
	}
	if spec != nil && (spec.ControlPlane.HighAvailability || spec.ControlPlane.Replicas > 1) {
		return []provider.Check{{Name: "Civo control plane", Status: provider.CheckFail,
			Detail: "a highly available control plane was requested, and managed Civo has none: Civo hosts a single k3s server whose size cannot be chosen",
			Fix:    "set `clusterMode: compute` (kubeadm control planes on instances you size — three behind a Civo load balancer when highly available), or drop `highAvailability` / control-plane replicas"}}
	}
	return []provider.Check{{Name: "Civo control plane", Status: provider.CheckFail,
		Detail: "managed Civo hosts the k3s server off the cluster with a fixed memory ceiling (~1.6 GB); it dies permanently after ~60 of the platform's CRDs, while Civo keeps reporting the cluster ACTIVE",
		Fix:    "set `clusterMode: compute` for this provider (kubeadm on Civo instances, live-verified with the full profile)"}}
}

// ignoredConfigChecks names every configuration key that was given and that
// this provider does not act on — in managed mode the compute-only
// firewall_rules too (Civo builds a managed cluster's firewall). Parsed and
// silently dropped, each of them read as applied.
func (p *Provider) ignoredConfigChecks() []provider.Check {
	if p.config == nil {
		return nil
	}
	ignored := append([]string{}, p.config.ignored...)
	if provider.ClusterModeIsManaged(p.config.ClusterMode) && len(p.config.FirewallRules) > 0 {
		ignored = append(ignored, "firewall_rules (Civo builds a managed cluster's firewall; they apply in compute mode)")
	}
	if len(ignored) == 0 {
		return nil
	}
	return []provider.Check{{Name: "Civo configuration", Status: provider.CheckWarn,
		Detail: "not applied: " + strings.Join(ignored, "; "),
		Fix:    "remove these keys from the Civo provider's config, or use the setting each one names"}}
}

const civoQuotaRaise = "Ask Civo to raise the account quota (Settings → Quota → request an increase); it is reviewed by support, not instant."

// civoFullSize is a cluster counted at its maximum: fixed* is what exists
// whatever the worker count (a compute cluster's control plane, the models and
// batch pools), perWorker* one general worker.
type civoFullSize struct {
	fixedCPU, fixedRAM, fixedDisk             int
	perWorkerCPU, perWorkerRAM, perWorkerDisk int
	start, max                                int
	unknown                                   []string
}

func (s civoFullSize) cpu() int  { return s.fixedCPU + s.max*s.perWorkerCPU }
func (s civoFullSize) ram() int  { return s.fixedRAM + s.max*s.perWorkerRAM }
func (s civoFullSize) disk() int { return s.fixedDisk + s.max*s.perWorkerDisk }

func (s civoFullSize) checks(q *civogo.Quota) []provider.Check {
	cores := provider.QuotaCheck("Civo core quota", float64(q.CPUCoreLimit), float64(s.cpu()), "cores", civoQuotaRaise)
	ram := provider.QuotaCheck("Civo RAM quota", float64(q.RAMMegabytesLimit)/1024, float64(s.ram()), "GiB", civoQuotaRaise)
	out := []provider.Check{cores, ram}
	// Every node's root disk counts against the account's disk quota — a
	// g3.2xlarge is 200 GB of a 1000 GB account — and on a compute cluster
	// sized for RAM that is the limit reached first. Unchecked, the cluster
	// builds at its floor and the autoscaler's node is refused by Civo.
	if q.DiskGigabytesLimit > 0 && s.disk() > 0 {
		disk := provider.QuotaCheck("Civo disk quota", float64(q.DiskGigabytesLimit), float64(s.disk()), "GB", civoQuotaRaise)
		if disk.Failed() {
			if hint := provider.QuotaFitHint(float64(q.DiskGigabytesLimit), float64(s.fixedDisk), float64(s.perWorkerDisk), s.start, "GB"); hint != "" {
				disk.Fix += " " + hint
			}
		}
		out = append(out, disk)
	}
	if cores.Failed() {
		if hint := provider.QuotaFitHint(float64(q.CPUCoreLimit), float64(s.fixedCPU), float64(s.perWorkerCPU), s.start, "cores"); hint != "" {
			cores.Fix += " " + hint
		}
	}
	if ram.Failed() {
		if hint := provider.QuotaFitHint(float64(q.RAMMegabytesLimit)/1024, float64(s.fixedRAM), float64(s.perWorkerRAM), s.start, "GiB"); hint != "" {
			ram.Fix += " " + hint
		}
	}
	out[0], out[1] = cores, ram
	return out
}

// fullSize counts spec at maxWorkers. A managed cluster's control plane is
// hosted by Civo and costs no quota: every node of the general pool is a
// worker (the node at master_ip runs `k3s agent`, observed 2026-12-14).
func (p *Provider) fullSize(spec *types.ClusterSpec) civoFullSize {
	managed := provider.ClusterModeIsManaged(p.config.ClusterMode)
	var s civoFullSize
	diskOf := map[string]int{}
	if sizes, err := p.client.ListInstanceSizes(); err == nil {
		for _, sz := range sizes {
			diskOf[sz.Name] = sz.DiskGigabytes
		}
	}
	add := func(size string, n int, cpu, ram, disk *int) {
		c, r := provider.EstimateVCPU("civo", size), provider.EstimateMemoryGiB("civo", size)
		if c == 0 || r == 0 {
			s.unknown = append(s.unknown, size)
			return
		}
		*cpu += n * c
		*ram += n * r
		*disk += n * diskOf[size]
	}
	if !managed {
		cp, replicas := p.config.controlPlaneSize(nil), provider.ControlPlaneCount(spec)
		if spec != nil && spec.ControlPlane.InstanceType != "" {
			cp = spec.ControlPlane.InstanceType
		}
		add(cp, replicas, &s.fixedCPU, &s.fixedRAM, &s.fixedDisk)
	}
	general := false
	if spec != nil {
		for _, ng := range spec.NodeGroups {
			size := p.config.workerSize(ng.InstanceType, "", managed)
			n := ng.Replicas
			if ng.AutoScaling.MaxReplicas > n {
				n = ng.AutoScaling.MaxReplicas
			}
			if n < 1 {
				n = 1
			}
			if ng.Labels[globals.BatchNodePoolLabel] != "" || general {
				add(size, n, &s.fixedCPU, &s.fixedRAM, &s.fixedDisk)
				continue
			}
			general = true
			s.start, s.max = ng.Replicas, n
			if s.start < 1 {
				s.start = 1
			}
			add(size, 1, &s.perWorkerCPU, &s.perWorkerRAM, &s.perWorkerDisk)
		}
	}
	if !general {
		n := p.config.DefaultNodeCount
		if n < 1 {
			n = 1
		}
		s.start, s.max = n, n
		size := p.config.workerSize("", "", managed)
		add(size, 1, &s.perWorkerCPU, &s.perWorkerRAM, &s.perWorkerDisk)
	}
	return s
}

// plannedSizes lists the machine sizes the cluster will be built from.
func (p *Provider) plannedSizes(spec *types.ClusterSpec) []string {
	managed := provider.ClusterModeIsManaged(p.config.ClusterMode)
	seen := map[string]bool{}
	var out []string
	add := func(size string) {
		if size != "" && !seen[size] {
			seen[size] = true
			out = append(out, size)
		}
	}
	if !managed {
		cp := p.config.controlPlaneSize(nil)
		if spec != nil && spec.ControlPlane.InstanceType != "" {
			cp = spec.ControlPlane.InstanceType
		}
		add(cp)
	}
	if spec != nil {
		for _, ng := range spec.NodeGroups {
			add(p.config.workerSize(ng.InstanceType, "", managed))
		}
	}
	if len(out) == 0 || (!managed && len(out) == 1) {
		add(p.config.workerSize("", "", managed))
	}
	return out
}

// placementChecks refuses a region or a machine size Civo will not build,
// BEFORE anything billable exists. Civo lists instance sizes (g4c.small) and
// Kubernetes pool sizes (g4c.kube.small) separately: a compute cluster given a
// `.kube.` size passed preflight and failed at CreateInstance with the network,
// firewall, SSH key and control plane already created.
func (p *Provider) placementChecks(spec *types.ClusterSpec) []provider.Check {
	managed := provider.ClusterModeIsManaged(p.config.ClusterMode)
	var checks []provider.Check
	if regions, err := p.client.ListRegions(); err != nil {
		checks = append(checks, provider.Check{Name: "Civo region", Status: provider.CheckWarn,
			Detail: "could not list regions: " + err.Error()})
	} else {
		checks = append(checks, civoRegionCheck(regions, p.config.Region, managed))
	}
	sizes, err := p.client.ListInstanceSizes()
	if err != nil {
		return append(checks, provider.Check{Name: "Civo machine sizes", Status: provider.CheckWarn,
			Detail: "could not list sizes: " + err.Error()})
	}
	return append(checks, civoSizeCheck(sizes, p.plannedSizes(spec), managed))
}

func civoRegionCheck(regions []civogo.Region, code string, managed bool) provider.Check {
	c := provider.Check{Name: "Civo region"}
	var codes []string
	for _, r := range regions {
		codes = append(codes, r.Code)
		if !strings.EqualFold(r.Code, code) {
			continue
		}
		switch {
		case r.OutOfCapacity:
			c.Status, c.Detail, c.Fix = provider.CheckFail, fmt.Sprintf("Civo reports region %s out of capacity", r.Code), "choose another region"
		case managed && !r.Features.Kubernetes:
			c.Status, c.Detail, c.Fix = provider.CheckFail, fmt.Sprintf("region %s offers no managed Kubernetes", r.Code), "choose another region, or clusterMode: compute"
		case !managed && !r.Features.Iaas:
			c.Status, c.Detail, c.Fix = provider.CheckFail, fmt.Sprintf("region %s offers no instances", r.Code), "choose another region"
		default:
			c.Status, c.Detail = provider.CheckPass, fmt.Sprintf("region %s is available", r.Code)
		}
		return c
	}
	c.Status, c.Detail, c.Fix = provider.CheckFail, fmt.Sprintf("Civo has no region %q", code), "use one of: "+strings.Join(codes, ", ")
	return c
}

// civoSizeCheck requires every planned size to exist, be selectable, and be of
// the family the mode builds from: Kubernetes pool sizes for managed, instance
// sizes for compute.
func civoSizeCheck(sizes []civogo.InstanceSize, planned []string, managed bool) provider.Check {
	wantType, mode := "instance", "compute"
	if managed {
		wantType, mode = "kubernetes", "managed"
	}
	byName := map[string]civogo.InstanceSize{}
	for _, s := range sizes {
		byName[s.Name] = s
	}
	var problems, fixes []string
	for _, name := range planned {
		s, ok := byName[name]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s does not exist in this region", name))
		case !strings.EqualFold(s.Type, wantType):
			problems = append(problems, fmt.Sprintf("%s is a %s size, but clusterMode %s builds from %s sizes", name, s.Type, mode, wantType))
			if alt := civoSizeInFamily(name, managed); byName[alt].Name != "" {
				fixes = append(fixes, fmt.Sprintf("use %s instead of %s", alt, name))
			}
		case !s.Selectable:
			problems = append(problems, fmt.Sprintf("%s is not selectable", name))
		}
	}
	if len(problems) == 0 {
		return provider.Check{Name: "Civo machine sizes", Status: provider.CheckPass,
			Detail: fmt.Sprintf("%s are available %s sizes", strings.Join(planned, ", "), wantType)}
	}
	fix := "pick sizes from `civo size ls` (type " + wantType + ")"
	if len(fixes) > 0 {
		fix = strings.Join(fixes, "; ")
	}
	return provider.Check{Name: "Civo machine sizes", Status: provider.CheckFail,
		Detail: strings.Join(problems, "; "), Fix: fix}
}

// civoSizeInFamily maps g4c.kube.small <-> g4c.small, the same machine in the
// other family.
func civoSizeInFamily(name string, managed bool) string {
	if managed {
		if i := strings.Index(name, "."); i > 0 && !strings.Contains(name, ".kube.") {
			return name[:i] + ".kube" + name[i:]
		}
		return name
	}
	return strings.Replace(name, ".kube.", ".", 1)
}
