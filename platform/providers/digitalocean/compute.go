package digitalocean

// Self-managed ("compute") cluster mode: provision raw droplets and bootstrap
// Kubernetes on them with kubeadm, mirroring the platform's Kind flow —
// containerd runtime, kube-proxy skipped (Cilium installed by the adhar
// bootstrap replaces it), and no CNI preinstalled. Nodes therefore stay
// NotReady until the platform bootstrap installs Cilium; the cluster is
// considered created once the API server answers.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/digitalocean/godo"
	"golang.org/x/crypto/ssh"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

const (
	// computeClusterTag marks every droplet belonging to a compute-mode
	// cluster; the per-cluster tag is computeClusterTagPrefix + name.
	computeClusterTagPrefix = "adhar-cluster-"
	computeMasterTag        = "adhar-role-master"
	computeWorkerTag        = "adhar-role-worker"

	// Droplets allow direct root SSH with the injected key.
	computeSSHUser = "root"
)

// computeClusterName normalizes a cluster ID/name for compute-mode resources.
func computeClusterName(name string) string {
	return strings.TrimPrefix(name, computeClusterTagPrefix)
}

func computeClusterTag(name string) string {
	return computeClusterTagPrefix + computeClusterName(name)
}

// ensureSSHKey loads/creates the per-cluster keypair and makes sure the
// public key is registered with DigitalOcean so new droplets accept it for
// the root user.
func (p *Provider) ensureSSHKey(ctx context.Context, clusterName string) (*godo.Key, ssh.Signer, error) {
	signer, pubKey, err := provider.EnsureClusterSSHKey(clusterName)
	if err != nil {
		return nil, nil, err
	}

	keyName := "adhar-" + clusterName

	keys, _, err := p.client.Keys.List(ctx, &godo.ListOptions{PerPage: 200})
	if err != nil {
		// Not fatal on its own -- Create below still reports a real conflict --
		// but silently swallowing it used to hide auth failures behind a
		// confusing droplet-create error, so say what happened.
		log.Printf("listing DigitalOcean SSH keys failed (%v); attempting to register %s", err, keyName)
	}

	// Reuse the registered key ONLY when it is the same key we hold locally.
	//
	// Matching on name alone is wrong after a delete/recreate: the private half
	// lives in the cluster state directory, which `adhar cluster delete` removes,
	// so the next `adhar up` generates a FRESH keypair while an old key of the
	// same name is still registered. Reusing that id builds a cluster whose
	// droplets trust a key nobody has -- every later SSH step (kubeadm join,
	// scale, the autoscaler) then fails with no obvious cause. DigitalOcean also
	// rejected the stale id outright with
	//   422 ... are invalid key identifiers for Droplet creation
	// which is what surfaced the bug.
	want := normalizeAuthorizedKey(pubKey)
	for i := range keys {
		if keys[i].Name != keyName {
			continue
		}
		if normalizeAuthorizedKey(keys[i].PublicKey) == want {
			return &keys[i], signer, nil
		}
		log.Printf("DigitalOcean SSH key %q (id %d) does not match the local private key; replacing it", keyName, keys[i].ID)
		if _, err := p.client.Keys.DeleteByID(ctx, keys[i].ID); err != nil {
			return nil, nil, fmt.Errorf("replacing stale DigitalOcean SSH key %q (id %d): %w", keyName, keys[i].ID, err)
		}
		break
	}

	key, _, err := p.client.Keys.Create(ctx, &godo.KeyCreateRequest{
		Name:      keyName,
		PublicKey: pubKey,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to register SSH key with DigitalOcean: %w", err)
	}
	return key, signer, nil
}

// normalizeAuthorizedKey reduces an authorized-keys line to the parts that
// identify the key -- its type and base64 body -- so a differing trailing
// comment does not make two copies of the same key look different.
func normalizeAuthorizedKey(s string) string {
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return strings.TrimSpace(s)
	}
	return fields[0] + " " + fields[1]
}

// ensureComputeVPC returns the VPC UUID to place the cluster in: an explicitly
// configured VPC, or a per-cluster VPC created on demand.
func (p *Provider) ensureComputeVPC(ctx context.Context, clusterName string) (string, error) {
	if p.config.VPCUUID != "" {
		return p.config.VPCUUID, nil
	}

	vpcName := fmt.Sprintf("adhar-%s-vpc", clusterName)
	vpcs, _, err := p.client.VPCs.List(ctx, &godo.ListOptions{PerPage: 200})
	if err == nil {
		for _, v := range vpcs {
			if v.Name != vpcName {
				continue
			}
			if v.RegionSlug == p.config.Region {
				return v.ID, nil
			}
			// The name is taken in ANOTHER region. DigitalOcean VPC names are
			// unique per ACCOUNT, not per region, so creating ours here would be
			// refused with "a VPC with the same name already exists".
			if err := p.releaseVPCNameFromOtherRegion(ctx, v); err != nil {
				return "", err
			}
		}
	}

	// Accounts routinely hold other VPCs; on a range-overlap rejection walk
	// alternative /16s instead of failing the whole cluster creation.
	candidates := []string{p.config.VPCCIDR}
	for _, second := range []int{20, 21, 22, 23, 24, 25, 26, 27} {
		candidates = append(candidates, fmt.Sprintf("10.%d.0.0/16", second))
	}
	var lastErr error
	for _, cidr := range candidates {
		vpc, _, err := p.client.VPCs.Create(ctx, &godo.VPCCreateRequest{
			Name:       vpcName,
			RegionSlug: p.config.Region,
			IPRange:    cidr,
		})
		if err == nil {
			if cidr != p.config.VPCCIDR {
				log.Printf("VPC CIDR %s overlapped an existing network; using %s instead", p.config.VPCCIDR, cidr)
			}
			return vpc.ID, nil
		}
		lastErr = err
		if !strings.Contains(err.Error(), "overlaps") {
			break
		}
	}
	return "", fmt.Errorf("failed to create VPC %s: %w", vpcName, lastErr)
}

// releaseVPCNameFromOtherRegion frees this cluster's VPC name when a VPC of that
// name sits in another region.
//
// A create that fails after the VPC is made leaves the VPC behind — that is how
// a re-run resumes — and a region change then collides with it: the first
// DigitalOcean bring-up asked for sizes blr1 did not offer, created
// adhar-adhar-vpc in blr1 and stopped; the re-run in sgp1 was refused with
// `422 a VPC with the same name already exists in your account` (2026-12-17).
// An EMPTY VPC with this cluster's name is that leftover, and deleting it is
// the only way to build the cluster under its name elsewhere. One that still
// has members is a live cluster of the same name in the other region, and is
// never touched.
func (p *Provider) releaseVPCNameFromOtherRegion(ctx context.Context, v *godo.VPC) error {
	members, _, err := p.client.VPCs.ListMembers(ctx, v.ID, nil, &godo.ListOptions{PerPage: 200})
	if err != nil {
		return fmt.Errorf("VPC %s already exists in %s and its members could not be read, so it was left alone: %w "+
			"(DigitalOcean VPC names are unique per account; delete it, or name this cluster differently)", v.Name, v.RegionSlug, err)
	}
	if verdict := staleVPCVerdict(v, p.config.Region, members); verdict != "" {
		return errors.New(verdict)
	}
	log.Printf("VPC %s in %s is empty (left by an earlier run in that region); deleting it so the cluster can use the name in %s",
		v.Name, v.RegionSlug, p.config.Region)
	if _, err := p.client.VPCs.Delete(ctx, v.ID); err != nil {
		return fmt.Errorf("VPC %s is left empty in %s and could not be deleted: %w (delete it, then re-run)", v.Name, v.RegionSlug, err)
	}
	return nil
}

// staleVPCVerdict is "" when a same-named VPC in another region may be deleted
// (it has no members), else the refusal naming what still uses it.
func staleVPCVerdict(v *godo.VPC, region string, members []*godo.VPCMember) string {
	if len(members) == 0 {
		return ""
	}
	names := make([]string, 0, len(members))
	for _, m := range members {
		n := m.Name
		if n == "" {
			n = m.URN
		}
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > 5 {
		names = append(names[:5], fmt.Sprintf("+%d more", len(members)-5))
	}
	return fmt.Sprintf("VPC %s already exists in %s and is in use (%s): a cluster of this name runs there. "+
		"DigitalOcean VPC names are unique per account, so it cannot be built in %s under the same name — "+
		"tear the %s cluster down, or give this one another name",
		v.Name, v.RegionSlug, strings.Join(names, ", "), region, v.RegionSlug)
}

// ensureComputeFirewall creates the cluster firewall targeting the cluster tag:
// SSH + Kubernetes API + NodePort range from anywhere, everything between
// cluster members, all egress.
// computeVPCCIDR returns a VPC's IP range, or "" when it cannot be read. The
// firewall falls back to tag-only rules in that case.
func (p *Provider) computeVPCCIDR(ctx context.Context, vpcUUID string) string {
	if vpcUUID == "" {
		return ""
	}
	vpc, _, err := p.client.VPCs.Get(ctx, vpcUUID)
	if err != nil || vpc == nil {
		log.Printf("Warning: could not read VPC %s to build firewall rules: %v", vpcUUID, err)
		return ""
	}
	return vpc.IPRange
}

func (p *Provider) ensureComputeFirewall(ctx context.Context, clusterName, vpcCIDR string) (string, error) {
	fwName := fmt.Sprintf("adhar-%s-fw", clusterName)
	tag := computeClusterTag(clusterName)

	// The firewall references the cluster tag as a source and target; the DO
	// API rejects that (422) unless the tag already exists, and no droplet has
	// created it implicitly yet at this point.
	if _, _, err := p.client.Tags.Create(ctx, &godo.TagCreateRequest{Name: tag}); err != nil &&
		!strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "409") {
		return "", fmt.Errorf("failed to create cluster tag %s: %w", tag, err)
	}

	existingID := ""
	fws, _, err := p.client.Firewalls.List(ctx, &godo.ListOptions{PerPage: 200})
	if err == nil {
		for _, fw := range fws {
			if fw.Name == fwName {
				existingID = fw.ID
				break
			}
		}
	}

	anywhere := &godo.Sources{Addresses: []string{"0.0.0.0/0", "::/0"}}
	clusterSrc := &godo.Sources{Tags: []string{tag}}
	req := &godo.FirewallRequest{
		Name: fwName,
		Tags: []string{tag},
		InboundRules: []godo.InboundRule{
			{Protocol: "tcp", PortRange: "22", Sources: anywhere},
			{Protocol: "tcp", PortRange: "6443", Sources: anywhere},
			{Protocol: "tcp", PortRange: "30000-32767", Sources: anywhere},
			{Protocol: "udp", PortRange: "30000-32767", Sources: anywhere},
			// The DigitalOcean LoadBalancer the CCM provisions for the platform
			// Gateway forwards 80/443 to the droplets and health-checks the
			// kube-proxy-compatible healthz on 10256 (served by Cilium). Without
			// these the LB marks every backend unhealthy and refuses all traffic.
			{Protocol: "tcp", PortRange: "80", Sources: anywhere},
			{Protocol: "tcp", PortRange: "443", Sources: anywhere},
			{Protocol: "tcp", PortRange: "10256", Sources: anywhere},
			// Unrestricted traffic between cluster members (etcd, kubelet,
			// Cilium VXLAN/Geneve/health, etc.).
			{Protocol: "tcp", PortRange: "1-65535", Sources: clusterSrc},
			{Protocol: "udp", PortRange: "1-65535", Sources: clusterSrc},
			{Protocol: "icmp", Sources: clusterSrc},
		},
		OutboundRules: []godo.OutboundRule{
			{Protocol: "tcp", PortRange: "1-65535", Destinations: &godo.Destinations{Addresses: []string{"0.0.0.0/0", "::/0"}}},
			{Protocol: "udp", PortRange: "1-65535", Destinations: &godo.Destinations{Addresses: []string{"0.0.0.0/0", "::/0"}}},
			{Protocol: "icmp", Destinations: &godo.Destinations{Addresses: []string{"0.0.0.0/0", "::/0"}}},
		},
	}

	// Peers sharing the VPC. Adhar normally gives every cluster its own VPC,
	// in which case this is the tag rule said a second way. It matters when an
	// operator deliberately places two Adhar clusters in one VPC to join them
	// in a Cilium Cluster Mesh: the tag-scoped rules above stop at the cluster
	// boundary, so without this the peers can reach each other's NodePorts
	// (open to the world) but not each other's VXLAN tunnel (8472/udp) — the
	// clustermesh control plane connects and every cross-cluster packet is
	// dropped.
	if vpcCIDR != "" {
		vpcSrc := &godo.Sources{Addresses: []string{vpcCIDR}}
		req.InboundRules = append(req.InboundRules,
			godo.InboundRule{Protocol: "tcp", PortRange: "1-65535", Sources: vpcSrc},
			godo.InboundRule{Protocol: "udp", PortRange: "1-65535", Sources: vpcSrc},
			godo.InboundRule{Protocol: "icmp", Sources: vpcSrc},
		)
	}

	// Converge an existing firewall instead of leaving it on whatever rule set
	// it was created with: rules added by a later release (the VPC peer rules
	// above) have to reach clusters that already exist.
	if existingID != "" {
		fw, _, err := p.client.Firewalls.Update(ctx, existingID, req)
		if err != nil {
			log.Printf("Warning: could not update firewall %s: %v", fwName, err)
			return existingID, nil
		}
		return fw.ID, nil
	}

	fw, _, err := p.client.Firewalls.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("failed to create firewall %s: %w", fwName, err)
	}
	return fw.ID, nil
}

// createComputeDroplet creates one droplet for the cluster and waits until it
// is active with a public IP.
func (p *Provider) createComputeDroplet(ctx context.Context, name, vpcUUID string, keyID int, size, userData string, tags []string) (*godo.Droplet, error) {
	req := &godo.DropletCreateRequest{
		Name:   name,
		Region: p.config.Region,
		Size:   size,
		Image:  godo.DropletCreateImage{Slug: p.config.Image},
		SSHKeys: []godo.DropletCreateSSHKey{
			{ID: keyID},
		},
		VPCUUID:  vpcUUID,
		Tags:     tags,
		UserData: userData,
	}

	droplet, _, err := p.client.Droplets.Create(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create droplet %s: %w", name, err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for {
		d, _, err := p.client.Droplets.Get(waitCtx, droplet.ID)
		if err == nil && d.Status == "active" {
			if ip, _ := d.PublicIPv4(); ip != "" {
				return d, nil
			}
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("droplet %s did not become active in time", name)
		case <-time.After(10 * time.Second):
		}
	}
}

// createComputeCluster provisions droplets and bootstraps Kubernetes on them
// with kubeadm.
func (p *Provider) createComputeCluster(ctx context.Context, spec *types.ClusterSpec) (*types.Cluster, error) {
	name := computeClusterName(spec.Name)
	log.Printf("Creating self-managed Kubernetes cluster %q on DigitalOcean droplets", name)

	k8sMinor := provider.K8sMinorFromVersion(spec.Version)
	userData := provider.KubeadmNodePrepScript(k8sMinor)
	tag := computeClusterTag(name)

	key, signer, err := p.ensureSSHKey(ctx, name)
	if err != nil {
		return nil, err
	}
	vpcUUID, err := p.ensureComputeVPC(ctx, name)
	if err != nil {
		return nil, err
	}
	if _, err := p.ensureComputeFirewall(ctx, name, p.computeVPCCIDR(ctx, vpcUUID)); err != nil {
		return nil, err
	}

	// Control-plane droplet
	masterSize := p.config.controlPlaneSize(spec)
	existing, err := p.computeClusterDroplets(ctx, name)
	if err != nil {
		return nil, err
	}
	existingByName := map[string]*godo.Droplet{}
	var existingMaster *godo.Droplet
	for i := range existing {
		existingByName[existing[i].Name] = &existing[i]
		if isComputeMasterDroplet(existing[i]) && existingMaster == nil {
			existingMaster = &existing[i]
		}
	}
	// The cluster's naming scheme, decided from what already exists: a cluster
	// built before simple names keeps adhar-<cluster>-master-1 and its workers'
	// names, so this re-run adopts them rather than building a second control
	// plane and a second set of workers beside them.
	naming := computeNamingFor(name, existing)

	// A highly available control plane — several control planes behind an
	// API load balancer — or a cluster that already HAS several (whatever the
	// spec now says: shrinking it is planned, and refused if etcd could lose
	// quorum) takes its own path. One control plane on its own address is
	// built exactly as it always was, below.
	if wantsHAControlPlane(spec, existing) {
		return p.createHAComputeCluster(ctx, spec, name, naming, existing, existingByName, vpcUUID, key.ID, signer, userData, k8sMinor)
	}

	// Adopt already-provisioned droplets so an interrupted `adhar up` can be
	// re-run without duplicating infrastructure; kubeadm init/join and the
	// cloud-integration steps below are individually idempotent. The control
	// plane is adopted by its role tag, whatever it is called.
	masterName := naming.masterName()
	master := existingMaster
	if master == nil {
		master, err = p.createComputeDroplet(ctx, masterName, vpcUUID, key.ID, masterSize, userData, []string{tag, computeMasterTag})
		if err != nil {
			return nil, err
		}
	} else {
		log.Printf("Adopting existing control-plane droplet %s", master.Name)
	}
	masterIP, _ := master.PublicIPv4()
	masterPrivateIP, _ := master.PrivateIPv4()

	workerDroplets, err := p.ensureComputeWorkers(ctx, spec, naming, existingByName, vpcUUID, key.ID, tag, userData)
	if err != nil {
		return nil, err
	}

	// Wait for node preparation, then drive kubeadm over SSH.
	if err := provider.WaitForNodePrep(ctx, signer, computeSSHUser, masterIP, 15*time.Minute); err != nil {
		return nil, fmt.Errorf("control-plane node not ready: %w", err)
	}

	if err := provider.EnableExternalCloudProvider(signer, computeSSHUser, masterIP, masterPrivateIP, true, false, naming.identity(master.Name)...); err != nil {
		return nil, fmt.Errorf("failed to enable external cloud provider on master: %w", err)
	}
	joinCmd, err := provider.KubeadmInitMaster(signer, computeSSHUser, masterIP, masterPrivateIP, provider.PodCIDROrDefault(spec), spec.ControlPlane.APIServer.ExtraArgs, naming.nodeName(master.Name)...)
	if err != nil {
		return nil, err
	}

	if err := p.joinComputeWorkers(ctx, signer, masterIP, joinCmd, workerDroplets, naming); err != nil {
		return nil, err
	}

	if err := p.installDOCloudIntegration(signer, masterIP, vpcUUID, computeVolumeTag(tag, spec.ClusterInstallID)); err != nil {
		return nil, err
	}

	cluster := &types.Cluster{
		ID:        tag,
		Name:      name,
		Provider:  "digitalocean",
		Region:    p.config.Region,
		Version:   k8sMinor,
		Status:    types.ClusterStatusRunning,
		Endpoint:  fmt.Sprintf("https://%s:6443", masterIP),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"mode":        "compute",
			"region":      p.config.Region,
			"vpc":         vpcUUID,
			"masterIP":    masterIP,
			"workerNodes": len(workerDroplets),
		},
	}
	p.clusters[cluster.ID] = cluster

	log.Printf("Self-managed cluster %q is up: API %s (%d workers). Nodes stay NotReady until the platform bootstrap installs Cilium.", name, cluster.Endpoint, len(workerDroplets))
	return cluster, nil
}

// computeClusterDroplets returns the droplets belonging to a compute cluster.
func (p *Provider) computeClusterDroplets(ctx context.Context, clusterName string) ([]godo.Droplet, error) {
	tag := computeClusterTag(clusterName)
	var all []godo.Droplet
	opts := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		page, resp, err := p.client.Droplets.ListByTag(ctx, tag, opts)
		if err != nil {
			return nil, fmt.Errorf("failed to list droplets for cluster %s: %w", clusterName, err)
		}
		all = append(all, page...)
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		current, err := resp.Links.CurrentPage()
		if err != nil {
			break
		}
		opts.Page = current + 1
	}
	return all, nil
}

// computeMasterIP finds the public IP of the cluster's control-plane droplet.
func (p *Provider) computeMasterIP(ctx context.Context, clusterName string) (string, error) {
	droplets, err := p.computeClusterDroplets(ctx, clusterName)
	if err != nil {
		return "", err
	}
	for _, d := range droplets {
		for _, t := range d.Tags {
			if t == computeMasterTag {
				ip, err := d.PublicIPv4()
				if err != nil || ip == "" {
					return "", fmt.Errorf("control-plane droplet %s has no public IP", d.Name)
				}
				return ip, nil
			}
		}
	}
	return "", fmt.Errorf("no control-plane droplet found for cluster %s", clusterName)
}

// computeGetKubeconfig fetches admin.conf from the control-plane node and
// rewrites the server endpoint to the public IP.
func (p *Provider) computeGetKubeconfig(ctx context.Context, clusterName string) (string, error) {
	masterIP, err := p.computeMasterIP(ctx, clusterName)
	if err != nil {
		return "", err
	}
	signer, err := provider.LoadClusterSSHKey(clusterName)
	if err != nil {
		return "", err
	}
	return provider.FetchAdminKubeconfig(signer, computeSSHUser, masterIP)
}

// computeClusterFromDroplets summarizes a compute cluster from its droplets.
func (p *Provider) computeClusterFromDroplets(clusterName string, droplets []godo.Droplet) *types.Cluster {
	status := types.ClusterStatusRunning
	endpoint := ""
	workers := 0
	var created time.Time
	for _, d := range droplets {
		if d.Status != "active" {
			status = types.ClusterStatusCreating
		}
		isMaster := false
		for _, t := range d.Tags {
			if t == computeMasterTag {
				isMaster = true
			}
		}
		if isMaster {
			if ip, _ := d.PublicIPv4(); ip != "" {
				endpoint = fmt.Sprintf("https://%s:6443", ip)
			}
		} else {
			workers++
		}
		if t, err := time.Parse(time.RFC3339, d.Created); err == nil && (created.IsZero() || t.Before(created)) {
			created = t
		}
	}
	// A highly available control plane is reached through its API load
	// balancer, never through whichever control plane was listed last.
	if masters := len(sortedMasters(droplets)); masters > 1 {
		if ep := p.computeAPIEndpoint(clusterName); ep != "" {
			endpoint = ep
		}
	}
	return &types.Cluster{
		ID:        computeClusterTag(clusterName),
		Name:      clusterName,
		Provider:  "digitalocean",
		Region:    p.config.Region,
		Status:    status,
		Endpoint:  endpoint,
		CreatedAt: created,
		UpdatedAt: time.Now(),
		Metadata: map[string]interface{}{
			"mode":        "compute",
			"workerNodes": workers,
		},
	}
}

// listComputeClusters discovers compute-mode clusters from droplet tags.
func (p *Provider) listComputeClusters(ctx context.Context) ([]*types.Cluster, error) {
	byCluster := map[string][]godo.Droplet{}
	opts := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		page, resp, err := p.client.Droplets.List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("failed to list droplets: %w", err)
		}
		for _, d := range page {
			for _, t := range d.Tags {
				if strings.HasPrefix(t, computeClusterTagPrefix) {
					byCluster[strings.TrimPrefix(t, computeClusterTagPrefix)] = append(byCluster[strings.TrimPrefix(t, computeClusterTagPrefix)], d)
				}
			}
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		current, err := resp.Links.CurrentPage()
		if err != nil {
			break
		}
		opts.Page = current + 1
	}

	var clusters []*types.Cluster
	for name, droplets := range byCluster {
		clusters = append(clusters, p.computeClusterFromDroplets(name, droplets))
	}
	return clusters, nil
}

// deleteComputeCluster tears down all cloud resources of a compute cluster:
// droplets (by tag), the firewall, the per-cluster VPC, the registered SSH
// key, and local state.
func (p *Provider) deleteComputeCluster(ctx context.Context, clusterName string) error {
	name := computeClusterName(clusterName)
	tag := computeClusterTag(name)
	log.Printf("Deleting self-managed cluster %q (droplets tagged %s)", name, tag)

	// Remember which droplets belong to this cluster BEFORE they are deleted:
	// it is the only reliable way to recognise the load balancers the cloud
	// controller created for it (see deleteComputeLoadBalancers).
	clusterDroplets := map[int]bool{}
	if existing, err := p.computeClusterDroplets(ctx, name); err == nil {
		for i := range existing {
			clusterDroplets[existing[i].ID] = true
		}
	} else {
		log.Printf("Warning: could not enumerate droplets of cluster %s before deletion: %v", name, err)
	}

	if _, err := p.client.Droplets.DeleteByTag(ctx, tag); err != nil {
		return fmt.Errorf("failed to delete droplets for cluster %s: %w", name, err)
	}

	// Wait for droplets to disappear so the VPC can be removed.
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for {
		droplets, err := p.computeClusterDroplets(waitCtx, name)
		if err == nil && len(droplets) == 0 {
			break
		}
		select {
		case <-waitCtx.Done():
			log.Printf("Warning: droplets of cluster %s still present after timeout; continuing cleanup", name)
		case <-time.After(10 * time.Second):
			continue
		}
		break
	}

	// Cloud resources the cluster created for itself and that outlive its
	// droplets: the Gateway's LoadBalancer (DO CCM) and the block-storage
	// volumes behind PersistentVolumes (DO CSI, tagged with the cluster tag by
	// installDOCloudIntegration). Left behind they keep billing and block the
	// VPC deletion below.
	p.deleteComputeLoadBalancers(ctx, name, clusterDroplets)
	if !p.config.KeepClusterVolumes {
		// `adhar cluster delete` and --recreate: the volumes go with the
		// cluster, as they always have — by its name tag, or by its install id
		// for a cluster created since volumes carry one. Under `adhar down` its
		// own volume step lists them, asks, and verifies instead.
		ownTags := []string{tag}
		if inst, err := provider.ActiveClusterInstall("digitalocean", p.config.Region, name); err == nil && inst != nil && inst.ID != "" {
			ownTags = append(ownTags, provider.DigitalOceanClusterIDTag(inst.ID))
		}
		p.deleteComputeVolumes(ctx, ownTags...)
	} else if p.config.PurgeOrphanedVolumes {
		// `adhar down --purge-orphaned-volumes` with the cluster still there:
		// the cluster's own volumes stay for the volume step (no own tag is
		// passed, so only the purge branch can match), but the purge asked for
		// still runs. v0.1.66 skipped the whole call under `adhar down`, so the
		// flag silently did nothing whenever the cluster was found — the one
		// provider where it did. Every volume a cluster tag claims (an install
		// id included) is never an orphan (namesACluster).
		p.deleteComputeVolumes(ctx)
	}

	// Firewall
	if fws, _, err := p.client.Firewalls.List(ctx, &godo.ListOptions{PerPage: 200}); err == nil {
		for _, fw := range fws {
			if fw.Name == fmt.Sprintf("adhar-%s-fw", name) {
				if _, err := p.client.Firewalls.Delete(ctx, fw.ID); err != nil {
					log.Printf("Warning: failed to delete firewall %s: %v", fw.Name, err)
				}
			}
		}
	}

	// Per-cluster VPC (only the one we created by naming convention). DO keeps
	// reporting membership for a short window after droplet deletion, so retry
	// the 409 with backoff instead of leaving the VPC behind.
	if vpcs, _, err := p.client.VPCs.List(ctx, &godo.ListOptions{PerPage: 200}); err == nil {
		for _, v := range vpcs {
			if v.Name == fmt.Sprintf("adhar-%s-vpc", name) {
				var delErr error
				for attempt := 0; attempt < 6; attempt++ {
					if _, delErr = p.client.VPCs.Delete(ctx, v.ID); delErr == nil {
						break
					}
					time.Sleep(10 * time.Second)
				}
				if delErr != nil {
					log.Printf("Warning: failed to delete VPC %s after retries: %v", v.Name, delErr)
				}
			}
		}
	}

	// Only the per-cluster tag. The role tags are shared by every Adhar
	// cluster in the account, and deleting a DigitalOcean tag strips it from
	// all of them — which silently breaks the surviving clusters, because
	// `adhar cluster scale`, the upgrade path and the node autoscaler all find
	// the control plane by adhar-role-master.
	//
	// Under `adhar down` the tag is also EVIDENCE: a cluster from before
	// volumes carried an install id had its CSI driver tag them with this very
	// tag, and `adhar down` offers such volumes by it once no droplet carries
	// it (LegacyVolumes). Deleting it here — before that step runs — would
	// strip it from the volumes being kept and leave them unattributable, so it
	// stays while any volume carries it; the volume step removes it once none
	// does (AfterClusterVolumes).
	current, _, getErr := p.client.Tags.Get(ctx, tag)
	if nameTagMayBeDeleted(p.config.KeepClusterVolumes, current, getErr) {
		if _, err := p.client.Tags.Delete(ctx, tag); err != nil {
			log.Printf("Note: tag %s not deleted: %v", tag, err)
		}
	} else {
		log.Printf("Kept tag %s: block volumes of this cluster still carry it, and `adhar down` offers them by it", tag)
	}

	// Registered SSH key
	if keys, _, err := p.client.Keys.List(ctx, &godo.ListOptions{PerPage: 200}); err == nil {
		for _, k := range keys {
			if k.Name == "adhar-"+name {
				if _, err := p.client.Keys.DeleteByID(ctx, k.ID); err != nil {
					log.Printf("Warning: failed to delete SSH key %s: %v", k.Name, err)
				}
			}
		}
	}

	// Local state
	provider.RemoveClusterState(name)

	delete(p.clusters, tag)
	delete(p.clusters, name)
	log.Printf("Deleted self-managed cluster %q", name)
	return nil
}

// deleteComputeLoadBalancers removes every LoadBalancer living in the
// cluster's VPC (the DO cloud-controller-manager creates them for Service
// type=LoadBalancer — the platform Gateway — and nothing deletes them once the
// cluster's droplets are gone) and waits for them to disappear so the VPC can
// be deleted afterwards.
// deleteComputeLoadBalancers removes the load balancers DigitalOcean's cloud
// controller created for this cluster (the platform Gateway's, typically).
//
// They are matched by their backend droplets, not by VPC. Matching on a
// per-cluster VPC was wrong twice over: it missed every load balancer when the
// cluster was placed in an existing VPC (`providers.digitalocean.config.vpc_uuid`
// — which is exactly what a Cluster Mesh needs), silently leaving a billing
// load balancer behind, and in that same shared-VPC case a VPC match would have
// swept up a *sibling* cluster's load balancer. A load balancer is this
// cluster's when every droplet behind it is.
//
// The cluster's own API load balancer (a highly available control plane) is
// matched DELIBERATELY, by its name or the cluster tag it was created with —
// not by its droplets: on a cluster rediscovered after a teardown that deleted
// the droplets and then failed, it fronts no droplet at all, and the droplet
// match would leave it billing (and holding the VPC) for ever. So the listing
// runs even when no droplet is known.
func (p *Provider) deleteComputeLoadBalancers(ctx context.Context, name string, clusterDroplets map[int]bool) {
	lbs, _, err := p.client.LoadBalancers.List(ctx, &godo.ListOptions{PerPage: 200})
	if err != nil {
		log.Printf("Warning: listing load balancers: %v", err)
		return
	}
	var deleted []string
	for _, lb := range lbs {
		if !isComputeAPILoadBalancer(lb, name) && !ownedByCluster(lb.DropletIDs, clusterDroplets) {
			continue
		}
		if _, err := p.client.LoadBalancers.Delete(ctx, lb.ID); err != nil {
			log.Printf("Warning: failed to delete load balancer %s (%s): %v", lb.Name, lb.IP, err)
			continue
		}
		log.Printf("Deleted load balancer %s (%s) of cluster %q", lb.Name, lb.IP, name)
		deleted = append(deleted, lb.ID)
	}
	for _, id := range deleted {
		for attempt := 0; attempt < 12; attempt++ {
			if _, resp, err := p.client.LoadBalancers.Get(ctx, id); err != nil && resp != nil && resp.StatusCode == 404 {
				break
			}
			time.Sleep(5 * time.Second)
		}
	}
}

// PurgeOrphanedVolumes removes unattached PersistentVolume-shaped block storage
// WITHOUT needing a live cluster, so the advice a teardown prints stays usable
// after the cluster is gone.
//
// deleteComputeVolumes only runs inside cluster deletion, and it needs the
// cluster's tag. Once the cluster was deleted there was no way to reach the
// purge at all: the lookup found nothing and the sweep was never called, so
// `--purge-orphaned-volumes` was a no-op exactly when an operator reads the
// warning and tries it. (Found on GCP, where 74 disks / 771 GB were left behind
// that way on 2026-09-26; DigitalOcean had the same shape of gap.)
//
// Only volumes that are DETACHED, named `pvc-*`, and claimed by no other Adhar
// cluster are removed — the same three conditions deleteComputeVolumes uses, so
// this cannot take a volume still in use by a cluster that is still running.
func (p *Provider) PurgeOrphanedVolumes(ctx context.Context) (deleted int, errs []string) {
	vols, _, err := p.client.Storage.ListVolumes(ctx, &godo.ListVolumeParams{
		Region:      p.config.Region,
		ListOptions: &godo.ListOptions{PerPage: 200},
	})
	if err != nil {
		return 0, []string{fmt.Sprintf("listing volumes: %v", err)}
	}
	for _, v := range vols {
		otherCluster := false
		for _, t := range v.Tags {
			if namesACluster(t) {
				otherCluster = true
			}
		}
		if otherCluster || len(v.DropletIDs) > 0 || !strings.HasPrefix(v.Name, "pvc-") {
			continue
		}
		var delErr error
		for attempt := 0; attempt < 6; attempt++ {
			if _, delErr = p.client.Storage.DeleteVolume(ctx, v.ID); delErr == nil {
				break
			}
			time.Sleep(10 * time.Second)
		}
		if delErr != nil {
			errs = append(errs, fmt.Sprintf("deleting volume %s (%s): %v", v.Name, v.ID, delErr))
			continue
		}
		log.Printf("Deleted orphaned volume %s (%d GiB)", v.Name, v.SizeGigaBytes)
		deleted++
	}
	return deleted, errs
}

// deleteComputeVolumes removes the block-storage volumes tagged with the
// cluster tag (every volume the cluster's CSI driver created, see the --do-tag
// flag set by installDOCloudIntegration). Volumes are detached once their
// droplets are gone, so plain deletion suffices; an attached volume (droplet
// deletion still settling) is retried briefly.
func (p *Provider) deleteComputeVolumes(ctx context.Context, ownTags ...string) {
	own := map[string]bool{}
	for _, t := range ownTags {
		own[t] = true
	}
	vols, _, err := p.client.Storage.ListVolumes(ctx, &godo.ListVolumeParams{
		Region:      p.config.Region,
		ListOptions: &godo.ListOptions{PerPage: 200},
	})
	if err != nil {
		log.Printf("Warning: listing volumes: %v", err)
		return
	}
	for _, v := range vols {
		tagged, otherCluster := false, false
		for _, t := range v.Tags {
			if own[t] {
				tagged = true
			} else if namesACluster(t) {
				// Another cluster's name tag, another install's id tag (which
				// shares the prefix on purpose, DigitalOceanClusterIDTag), or a
				// DOKS cluster's k8s tags.
				otherCluster = true
			}
		}
		// Opt-in purge: unattached PersistentVolume-shaped volumes that no other
		// cluster claims (created before per-cluster tagging existed).
		orphan := p.config.PurgeOrphanedVolumes && !otherCluster && len(v.DropletIDs) == 0 && strings.HasPrefix(v.Name, "pvc-")
		if !tagged && !orphan {
			continue
		}
		var delErr error
		for attempt := 0; attempt < 6; attempt++ {
			if _, delErr = p.client.Storage.DeleteVolume(ctx, v.ID); delErr == nil {
				break
			}
			time.Sleep(10 * time.Second)
		}
		if delErr != nil {
			log.Printf("Warning: failed to delete volume %s (%s): %v", v.Name, v.ID, delErr)
			continue
		}
		log.Printf("Deleted volume %s (%d GiB)", v.Name, v.SizeGigaBytes)
	}
}

// isComputeCluster reports whether the given cluster ID/name refers to a
// compute-mode cluster (by tag prefix or droplet discovery).
func (p *Provider) isComputeCluster(ctx context.Context, clusterID string) bool {
	if strings.HasPrefix(clusterID, computeClusterTagPrefix) {
		return true
	}
	// A provider configured for kubeadm-on-droplets never owns a DOKS cluster,
	// so the answer must not depend on the API. It did: when the droplet
	// listing failed ("context canceled" on an autoscaler tick that ran out of
	// time) this returned false and ScaleNodeGroup went on to "Scaling node
	// pool workers in DOKS cluster adhar" — a cluster that is not DOKS
	// (2026-10-17). A lookup failure must never flip the cluster's MODE.
	if p.config != nil && !p.config.isManaged() {
		return true
	}
	droplets, err := p.computeClusterDroplets(ctx, clusterID)
	return err == nil && len(droplets) > 0
}

// upgradeComputeCluster performs an in-place kubeadm upgrade of a compute
// cluster: control plane first, then every worker.
func (p *Provider) upgradeComputeCluster(ctx context.Context, clusterID, version string) error {
	name := computeClusterName(clusterID)
	log.Printf("Upgrading self-managed cluster %q to %s via kubeadm", name, version)

	droplets, err := p.computeClusterDroplets(ctx, name)
	if err != nil {
		return err
	}
	masterIP, otherMasters, workerIPs := upgradeTargets(droplets)
	if masterIP == "" {
		return fmt.Errorf("no reachable control-plane droplet for cluster %s", name)
	}
	signer, err := provider.LoadClusterSSHKey(name)
	if err != nil {
		return err
	}
	if err := kubeadmUpgradeCluster(ctx, signer, computeSSHUser, masterIP, workerIPs, version, otherMasters...); err != nil {
		return fmt.Errorf("kubeadm upgrade of cluster %s failed: %w", name, err)
	}
	log.Printf("Successfully upgraded cluster %q to %s", name, version)
	return nil
}

// scaleComputeWorkers scales the worker set of a compute cluster to the
// desired count: new droplets are prepared and kubeadm-joined; excess workers
// are drained and removed from the cluster before their droplets are deleted.
func (p *Provider) scaleComputeWorkers(ctx context.Context, clusterID, nodeGroup string, desired int) error {
	name := computeClusterName(clusterID)
	if desired < 0 {
		return fmt.Errorf("desired worker count must be >= 0")
	}
	if nodeGroup == "" {
		nodeGroup = "workers"
	}

	droplets, err := p.computeClusterDroplets(ctx, name)
	if err != nil {
		return err
	}
	var masterIP string
	var workers []godo.Droplet
	for _, d := range droplets {
		isMaster := false
		for _, t := range d.Tags {
			if t == computeMasterTag {
				isMaster = true
			}
		}
		if isMaster {
			masterIP, _ = d.PublicIPv4()
		} else {
			workers = append(workers, d)
		}
	}
	if masterIP == "" {
		return fmt.Errorf("no reachable control-plane droplet for cluster %s", name)
	}
	signer, err := provider.LoadClusterSSHKey(name)
	if err != nil {
		return err
	}

	// New workers take the cluster's own naming scheme (computeNamingFor: the
	// simple <cluster>-<group>-<n>, or adhar-<cluster>-<group>-<n> on a cluster
	// built before it) and the same droplet size as the existing workers, so a
	// scaled cluster stays homogeneous. Only this group's droplets count: the
	// batch node pool is a group of its own (nodeGroupDroplets).
	naming := computeNamingFor(name, droplets)
	workers = sortedByIndex(nodeGroupDroplets(workers, nodeGroup))
	membersSize := ""
	if len(workers) > 0 {
		membersSize = workers[0].SizeSlug
	}
	// An EMPTY batch pool takes the pool's own size (scaleWorkerSize).
	size := p.config.scaleWorkerSize(nodeGroup, membersSize)

	// Count NODES, not droplets: a droplet whose join failed is not capacity
	// (see reconcileWorkers). One that has been an orphan past the grace period
	// is discarded — deleted as a droplet only; it has no node to drain, and
	// draining by its name would hit whichever real node shares it.
	joined := provider.KubeadmJoinedNodes(signer, computeSSHUser, masterIP)
	set := reconcileWorkers(workers, joined, time.Now())
	for _, d := range set.Stale {
		log.Printf("Worker droplet %s (%d) never joined the cluster; discarding it", d.Name, d.ID)
		if _, err := p.client.Droplets.Delete(ctx, d.ID); err != nil {
			return fmt.Errorf("discarding unjoined droplet %s: %w", d.Name, err)
		}
	}
	inUse := make([]string, 0, len(workers)+len(joined.Names))
	for _, d := range workers {
		inUse = append(inUse, d.Name)
	}
	for n := range joined.Names {
		inUse = append(inUse, n)
	}

	current := len(set.Members) + len(set.InFlight)
	switch {
	case desired > current:
		key, _, err := p.ensureSSHKey(ctx, name)
		if err != nil {
			return err
		}
		vpcUUID, err := p.ensureComputeVPC(ctx, name)
		if err != nil {
			return err
		}
		// A worker added later must run the SAME Kubernetes minor as the
		// cluster it joins. Using the CLI's compiled-in default would add a
		// v1.37 node to a v1.36 cluster — a version skew kubeadm rejects — and
		// this path is what both `adhar cluster scale` and the node autoscaler
		// drive, so ask the control plane what it actually runs.
		k8sMinor := provider.KubeadmDefaultK8sMinor
		if out, verr := provider.SSHRun(signer, computeSSHUser, masterIP, "kubeadm version -o short", time.Minute); verr == nil {
			k8sMinor = provider.K8sMinorFromVersion(strings.TrimSpace(out))
		}
		userData := provider.KubeadmNodePrepScript(k8sMinor)
		joinCmd, err := provider.SSHRun(signer, computeSSHUser, masterIP, "kubeadm token create --print-join-command", 2*time.Minute)
		if err != nil {
			return fmt.Errorf("failed to create join token: %w", err)
		}
		joinCmd = strings.TrimSpace(joinCmd)
		tag := computeClusterTag(name)
		for _, nodeName := range nextWorkerNames(naming.group(nodeGroup), inUse, desired-current) {
			d, err := p.createComputeDroplet(ctx, nodeName, vpcUUID, key.ID, size, userData, []string{tag, computeWorkerTag})
			if err != nil {
				return err
			}
			if err := p.prepareAndJoinComputeWorker(ctx, signer, d, joinCmd, naming); err != nil {
				// A droplet that did not join is not capacity, only cost, and
				// left behind it is counted as a worker by the next decision.
				if _, derr := p.client.Droplets.Delete(ctx, d.ID); derr != nil {
					log.Printf("Warning: could not discard droplet %s after its failed join: %v", nodeName, derr)
				}
				return fmt.Errorf("new worker %s: %w", nodeName, err)
			}
		}
	case desired < current:
		// Remove the highest-indexed MEMBERS first (in-flight droplets are
		// left to finish): drain + remove from the cluster on the control
		// plane, then delete the droplet.
		for i := len(set.Members) - 1; i >= 0 && len(set.InFlight)+i >= desired; i-- {
			if err := p.retireComputeWorker(ctx, signer, masterIP, set.Members[i], dropletNodeName(set.Members[i], joined)); err != nil {
				return err
			}
		}
	}

	log.Printf("Scaled cluster %q workers to %d", name, desired)
	return nil
}

// prepareAndJoinComputeWorker takes a fresh droplet through node prep, the
// external cloud-provider kubelet flags and kubeadm join.
func (p *Provider) prepareAndJoinComputeWorker(ctx context.Context, signer ssh.Signer, d *godo.Droplet, joinCmd string, naming computeNaming) error {
	ip, _ := d.PublicIPv4()
	if err := provider.WaitForNodePrep(ctx, signer, computeSSHUser, ip, 15*time.Minute); err != nil {
		return fmt.Errorf("not ready: %w", err)
	}
	privIP, _ := d.PrivateIPv4()
	if err := provider.EnableWorkerKubelet(signer, computeSSHUser, ip, privIP, true, true, provider.WorkerRegistration(d.Name), naming.identity(d.Name)...); err != nil {
		return err
	}
	return provider.KubeadmJoinWorker(signer, computeSSHUser, ip, joinCmd, naming.nodeName(d.Name)...)
}

// retireComputeWorker takes one worker out of service: drained and deleted
// from the Kubernetes cluster via the control plane's admin kubeconfig, then
// the droplet itself. A drain that reports an error is not fatal — the node is
// going away regardless and blocking here would leave a cordoned node and a
// billed droplet behind. nodeName is the name the node REALLY carries
// (dropletNodeName), which a drain must use.
func (p *Provider) retireComputeWorker(ctx context.Context, signer ssh.Signer, masterIP string, d godo.Droplet, nodeName string) error {
	// Drain + delete the Node object first (shared with every raw-compute
	// provider), then the droplet. A failed drain is logged, not fatal: the
	// droplet is going away regardless.
	if err := provider.RetireWorker(signer, computeSSHUser, masterIP, nodeName); err != nil {
		if provider.IsRetireRefused(err) {
			return err
		}
		log.Printf("Warning: %v", err)
	}
	if _, err := p.client.Droplets.Delete(ctx, d.ID); err != nil {
		return fmt.Errorf("deleting droplet %s: %w", d.Name, err)
	}
	log.Printf("Removed worker %s (droplet %d)", d.Name, d.ID)
	return nil
}

// RemoveWorkerNode implements provider.NodeRemover for compute-mode clusters:
// it retires the one worker the caller named instead of the highest-indexed
// one. The node autoscaler uses it to remove the specific node it chose and
// already drained; managed DOKS clusters have no such API (the node pool owns
// its members), so they are rejected rather than silently scaling something
// else.
func (p *Provider) RemoveWorkerNode(ctx context.Context, clusterID string, nodeName string) error {
	if !p.isComputeCluster(ctx, clusterID) {
		return fmt.Errorf("removing an individual node is not supported for managed DOKS cluster %s; scale the node pool instead", clusterID)
	}
	name := computeClusterName(clusterID)
	droplets, err := p.computeClusterDroplets(ctx, name)
	if err != nil {
		return err
	}
	var masterIP string
	var target *godo.Droplet
	for i := range droplets {
		d := droplets[i]
		isMaster := false
		for _, t := range d.Tags {
			if t == computeMasterTag {
				isMaster = true
			}
		}
		if isMaster {
			masterIP, _ = d.PublicIPv4()
			continue
		}
		if removalTarget(d, nodeName) {
			target = &droplets[i]
		}
	}
	if masterIP == "" {
		return fmt.Errorf("no reachable control-plane droplet for cluster %s", name)
	}
	if target == nil {
		// Nothing to delete: the droplet is already gone (a retry after a
		// partial removal), so report success and let the caller reconcile the
		// leftover Node object.
		log.Printf("Worker %q not found in cluster %q; nothing to remove", nodeName, name)
		return nil
	}
	signer, err := provider.LoadClusterSSHKey(name)
	if err != nil {
		return err
	}
	log.Printf("Removing worker %q from cluster %q", nodeName, name)
	return p.retireComputeWorker(ctx, signer, masterIP, *target, nodeName)
}

// DigitalOcean cloud integration for self-managed clusters: the external
// cloud-controller-manager gives Service type=LoadBalancer real DO load
// balancers (required by the platform's cloud Gateway) and node lifecycle;
// the CSI driver provides the do-block-storage StorageClass every stateful
// platform component needs. Versions are pinned; manifests are applied on the
// control plane via kubectl so no local tooling is required.
const (
	doCCMManifestURL = "https://raw.githubusercontent.com/digitalocean/digitalocean-cloud-controller-manager/master/releases/digitalocean-cloud-controller-manager/v0.1.62.yml"
	doCSIReleaseBase = "https://raw.githubusercontent.com/digitalocean/csi-digitalocean/master/deploy/kubernetes/releases/csi-digitalocean-v4.14.0"
	kubectlAdminBase = "kubectl --kubeconfig /etc/kubernetes/admin.conf"
)

// nameTagMayBeDeleted decides whether deleteComputeCluster may delete the
// cluster's name tag. Always, unless `adhar down` is keeping the cluster's
// volumes for its own step AND some volume still carries the tag (or the tag
// could not be read, which proves nothing either way).
func nameTagMayBeDeleted(keepClusterVolumes bool, tag *godo.Tag, getErr error) bool {
	if !keepClusterVolumes {
		return true
	}
	if getErr != nil {
		return false
	}
	return tag == nil || tag.Resources == nil || tag.Resources.Volumes == nil || tag.Resources.Volumes.Count == 0
}

// computeVolumeTag is the one tag the CSI driver puts on every volume it
// creates (`--do-tag` takes exactly one): the install id when the cluster has
// one, else — for a path that creates no install record — the cluster's name
// tag, as before.
//
// Not the name tag when there is an id. A name is reused: the account that
// leaked volumes on AWS had run many clusters called "adhar" in one region, and
// a volume tagged `adhar-cluster-adhar` cannot say which of them it was —
// so a teardown deleting "everything tagged adhar-cluster-adhar" also deletes
// the volumes an earlier teardown was told to KEEP.
func computeVolumeTag(clusterTag, installID string) string {
	if installID != "" {
		return provider.DigitalOceanClusterIDTag(installID)
	}
	return clusterTag
}

// installDOCloudIntegration applies the token secret, CCM, CSI driver and
// marks do-block-storage as the default StorageClass, all via the control
// plane's admin kubeconfig.
func (p *Provider) installDOCloudIntegration(signer ssh.Signer, masterIP, vpcUUID, volumeTag string) error {
	for _, st := range p.doCloudIntegrationSteps(vpcUUID, volumeTag) {
		if out, err := provider.SSHRun(signer, computeSSHUser, masterIP, st.Cmd, 5*time.Minute); err != nil {
			return fmt.Errorf("cloud integration step %q failed: %w (output: %s)", st.Desc, err, provider.LastLines(out, 8))
		}
	}
	log.Printf("DigitalOcean cloud integration installed (CCM %s, CSI %s)", "v0.1.62", "v4.14.0")
	return nil
}

// doCloudIntegrationSteps lists the integration steps. volumeTag is the tag
// every CSI volume gets (computeVolumeTag).
func (p *Provider) doCloudIntegrationSteps(vpcUUID, volumeTag string) []provider.IntegrationStep {
	steps := []struct {
		desc string
		cmd  string
	}{
		{"cloud token secret", kubectlAdminBase + " -n kube-system get secret digitalocean >/dev/null 2>&1 || " +
			kubectlAdminBase + " -n kube-system create secret generic digitalocean --from-literal=access-token='" + p.token + "'"},
		{"cloud-controller-manager", kubectlAdminBase + " apply -f " + doCCMManifestURL},
		{"CSI CRDs", kubectlAdminBase + " apply -f " + doCSIReleaseBase + "/crds.yaml"},
		{"CSI driver", kubectlAdminBase + " apply -f " + doCSIReleaseBase + "/driver.yaml"},
		// Tag every volume the CSI driver creates with the cluster's install id
		// (computeVolumeTag) so `adhar down` can find and remove exactly this
		// cluster's volumes (DO volumes outlive their droplets and keep
		// billing). Container index 4 is csi-do-plugin in the pinned CSI
		// release; the grep keeps the patch idempotent.
		{"CSI volume tag", kubectlAdminBase + " -n kube-system get statefulset csi-do-controller -o jsonpath='{.spec.template.spec.containers[4].args}' | grep -q -- '--do-tag' || " +
			kubectlAdminBase + ` -n kube-system patch statefulset csi-do-controller --type=json -p '[{"op":"add","path":"/spec/template/spec/containers/4/args/-","value":"--do-tag=` + volumeTag + `"}]'`},
		{"CSI snapshot controller", kubectlAdminBase + " apply -f " + doCSIReleaseBase + "/snapshot-controller.yaml"},
		// The node plugin is what lifts the CSI startup taint (its CSINode is
		// the signal), so it must run on a tainted node. The upstream DaemonSet
		// ships with no tolerations at all.
		{"CSI node taint toleration", kubectlAdminBase + " -n kube-system get daemonset csi-do-node -o jsonpath='{.spec.template.spec.tolerations}' | grep -q " + globals.NodeCSIStartupTaint + " || " +
			kubectlAdminBase + ` -n kube-system patch daemonset csi-do-node --type=json -p '[{"op":"add","path":"/spec/template/spec/tolerations","value":[{"key":"` + globals.NodeCSIStartupTaint + `","operator":"Exists","effect":"NoSchedule"}]}]'`},
		// Without the cluster VPC pin the CCM creates load balancers in the
		// region's default VPC and droplet targeting fails with 422.
		{"CCM cluster VPC", kubectlAdminBase + " -n kube-system set env deploy/digitalocean-cloud-controller-manager DO_CLUSTER_VPC_ID=" + vpcUUID},
		// do-block-storage is demoted, NOT made the default. A droplet accepts
		// only 7 attached block volumes, which is the wall this provider has
		// hit since it was first verified: the stack asks for ~90
		// PersistentVolumeClaims, so past ~28 volumes on four workers every
		// remaining stateful pod stayed Pending on "exceed max volume count"
		// with the nodes barely half used. Node-local volumes have no attach
		// limit and are the default now; anything that must outlive its node
		// names do-block-storage explicitly.
		{"do-block-storage is not the default", kubectlAdminBase + ` patch storageclass do-block-storage -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"false"}}}'`},
	}
	// `adhar-block` is the name the PACKAGES ask for, and DigitalOcean was the
	// one cloud that never created it.
	//
	// AWS, Azure and GCP each publish an `adhar-block` StorageClass over their
	// own CSI driver; this provider only demoted `do-block-storage` and left a
	// comment telling applications to name that instead. They do not: `nexus`
	// and `rustfs` both name `adhar-block`, because a package manifest cannot
	// know which cloud it will land on. So on DigitalOcean their claims bound to
	// nothing and stayed Pending for ever.
	//
	// The symptom appears three hops from the cause, which is why this survived:
	// the nexus PVC is Pending → the nexus pod is Pending → its PostSync hook
	// never runs → `nexus-credentials` is never published → and the adhar-kit
	// and adhar-ui release pipelines fail at `build`/`publish` with
	// CreateContainerConfigError, which reads like a broken pipeline rather than
	// missing storage (live 2026-10-12).
	//
	// Non-default on purpose, like the others: a droplet accepts only 7 attached
	// volumes and the stack asks for ~90 claims, so node-local stays the default
	// and this exists for the few workloads that must outlive their node.
	for _, st := range []provider.IntegrationStep{
		provider.StepStorageClass("adhar-block", "dobs.csi.digitalocean.com", nil, false),
		provider.StepClearDefaultStorageClass("adhar-block"),
	} {
		steps = append(steps, struct {
			desc string
			cmd  string
		}{st.Desc, st.Cmd})
	}
	for _, st := range provider.StepNodeLocalStorageClass(globals.DefaultStorageClass) {
		steps = append(steps, struct {
			desc string
			cmd  string
		}{st.Desc, st.Cmd})
	}
	out := make([]provider.IntegrationStep, 0, len(steps))
	for _, st := range steps {
		out = append(out, provider.IntegrationStep{Desc: st.desc, Cmd: st.cmd})
	}
	return out
}

// ownedByCluster reports whether every droplet in ids belongs to the cluster —
// and that there is at least one, so an already-drained load balancer is not
// claimed by whichever cluster happens to be deleted first.
func ownedByCluster(ids []int, clusterDroplets map[int]bool) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if !clusterDroplets[id] {
			return false
		}
	}
	return true
}

// doksClusterDroplets returns the droplet ids backing a DOKS cluster's node
// pools, so a managed teardown can recognise what the cluster's own controllers
// created for it.
//
// It must be called BEFORE Kubernetes.Delete: once the cluster is gone its node
// pools are gone with it, every volume it provisioned is detached and
// unclaimed, and no load balancer can be attributed.
func (p *Provider) doksClusterDroplets(ctx context.Context, clusterID string) map[int]bool {
	droplets := map[int]bool{}
	pools, _, err := p.client.Kubernetes.ListNodePools(ctx, clusterID, &godo.ListOptions{PerPage: 200})
	if err != nil {
		log.Printf("Warning: could not enumerate DOKS node pools of %s before deletion: %v", clusterID, err)
		return droplets
	}
	for _, pool := range pools {
		for _, node := range pool.Nodes {
			if node == nil || node.DropletID == "" {
				continue
			}
			id, convErr := strconv.Atoi(node.DropletID)
			if convErr != nil {
				continue
			}
			droplets[id] = true
		}
	}
	return droplets
}

// sweepDOKSClusterResources removes what a managed cluster's own adhar-controlplane
// controllers created and no tracker knows about: the CCM's load balancers and
// the CSI driver's block volumes.
//
// WHY THIS EXISTS. Both sweeps were written for the compute teardown
// (deleteComputeCluster) and wired ONLY there. The managed DeleteCluster called
// Kubernetes.Delete, waited for the cluster to disappear, dropped it from local
// state and returned — so on DOKS, `adhar down` deleted the cluster and left
// every load balancer and every pvc-* volume behind, billing.
//
// Found by auditing the identical bug on Civo, where a managed teardown left 36
// volumes / 317 GB on the account (2026-10-09) and the next bring-up then
// stalled with PVCs Pending and the CSI driver answering `OutOfRange:
// Requested volume would exceed volume count limit quota`. AWS, Azure and GCP
// already sweep in their managed paths; Civo and DigitalOcean were the two that
// did not.
//
// MATCHING IS BY ATTACHMENT, deliberately. DOKS tags its resources with its own
// conventions, and this platform cannot verify those against a live DOKS
// account in CI — guessing a tag format risks either missing resources or, far
// worse, deleting another cluster's. A volume attached to a droplet in THIS
// cluster's node pools, and a load balancer fronting one, are unambiguous.
// Volumes that are already detached are NOT touched here: those need
// `--purge-orphaned-volumes`, which is what PurgeOrphanedVolumes is for.
//
// Load balancers go first: one holds a reference to the VPC and blocks its
// deletion.
func (p *Provider) sweepDOKSClusterResources(ctx context.Context, clusterID, clusterName string) {
	droplets := p.doksClusterDroplets(ctx, clusterID)
	if len(droplets) == 0 {
		log.Printf("Warning: no DOKS node droplets found for %s; its load balancers and volumes "+
			"cannot be attributed and may be left behind — `adhar down --purge-orphaned-volumes` "+
			"can sweep detached volumes afterwards", clusterID)
		return
	}
	p.deleteComputeLoadBalancers(ctx, clusterName, droplets)
	if !p.config.KeepClusterVolumes {
		// Under `adhar down` the volume step attributes them by the cluster's
		// `k8s:<uuid>` tag once the cluster is gone, and asks first.
		p.deleteDOKSVolumes(ctx, droplets)
	}
}

// deleteDOKSVolumes removes the block volumes attached to a DOKS cluster's own
// node droplets. Attachment is the only claim used, for the reason given on
// sweepDOKSClusterResources.
func (p *Provider) deleteDOKSVolumes(ctx context.Context, clusterDroplets map[int]bool) {
	vols, _, err := p.client.Storage.ListVolumes(ctx, &godo.ListVolumeParams{
		Region:      p.config.Region,
		ListOptions: &godo.ListOptions{PerPage: 200},
	})
	if err != nil {
		log.Printf("Warning: listing volumes: %v", err)
		return
	}
	for _, v := range vols {
		ours := false
		for _, id := range v.DropletIDs {
			if clusterDroplets[id] {
				ours = true
				break
			}
		}
		if !ours {
			continue
		}
		var delErr error
		for attempt := 0; attempt < 6; attempt++ {
			if _, delErr = p.client.Storage.DeleteVolume(ctx, v.ID); delErr == nil {
				break
			}
			time.Sleep(10 * time.Second)
		}
		if delErr != nil {
			log.Printf("Warning: deleting volume %s (%s): %v", v.Name, v.ID, delErr)
			continue
		}
		log.Printf("Deleted volume %s (%d GiB) — attached to a node of this DOKS cluster", v.Name, v.SizeGigaBytes)
	}
}

// ensureComputeWorkers creates (or adopts, by name) the spec's worker
// droplets — the default pool when the spec declares none.
func (p *Provider) ensureComputeWorkers(ctx context.Context, spec *types.ClusterSpec, naming computeNaming, existingByName map[string]*godo.Droplet,
	vpcUUID string, keyID int, tag, userData string) ([]*godo.Droplet, error) {
	type workerReq struct {
		name string
		size string
	}
	var workers []workerReq
	for _, ng := range spec.NodeGroups {
		size := p.config.workerSize(ng.InstanceType, "", false)
		count := ng.Replicas
		if count <= 0 {
			count = 1
		}
		for _, wn := range naming.createNames(ng.Name, count) {
			workers = append(workers, workerReq{wn, size})
		}
	}
	if len(workers) == 0 {
		for _, wn := range naming.defaultWorkers() {
			workers = append(workers, workerReq{wn, p.config.workerSize("", "", false)})
		}
	}

	workerDroplets := make([]*godo.Droplet, 0, len(workers))
	for _, w := range workers {
		if d := existingByName[w.name]; d != nil {
			log.Printf("Adopting existing worker droplet %s", w.name)
			workerDroplets = append(workerDroplets, d)
			continue
		}
		d, err := p.createComputeDroplet(ctx, w.name, vpcUUID, keyID, w.size, userData, []string{tag, computeWorkerTag})
		if err != nil {
			return nil, err
		}
		workerDroplets = append(workerDroplets, d)
	}
	return workerDroplets, nil
}

// joinComputeWorkers prepares and joins every worker droplet not yet in the
// cluster. Adopted workers that are already registered need no SSH at all.
func (p *Provider) joinComputeWorkers(ctx context.Context, signer ssh.Signer, masterIP, joinCmd string, workerDroplets []*godo.Droplet, naming computeNaming) error {
	joined := provider.KubeadmJoinedNodes(signer, computeSSHUser, masterIP)
	for _, d := range workerDroplets {
		ip, _ := d.PublicIPv4()
		privIP, _ := d.PrivateIPv4()
		if joined.Has(d.Name, ip, privIP) {
			log.Printf("Worker %s is already part of the cluster; skipping prep/join", d.Name)
			continue
		}
		if err := provider.WaitForNodePrep(ctx, signer, computeSSHUser, ip, 15*time.Minute); err != nil {
			return fmt.Errorf("worker %s not ready: %w", d.Name, err)
		}
		if err := provider.EnableWorkerKubelet(signer, computeSSHUser, ip, privIP, true, true, provider.WorkerRegistration(d.Name), naming.identity(d.Name)...); err != nil {
			return fmt.Errorf("worker %s: %w", d.Name, err)
		}
		if err := provider.KubeadmJoinWorker(signer, computeSSHUser, ip, joinCmd, naming.nodeName(d.Name)...); err != nil {
			return fmt.Errorf("worker %s: %w", d.Name, err)
		}
	}
	return nil
}
