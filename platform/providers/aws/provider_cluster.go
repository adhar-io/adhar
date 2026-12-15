package aws

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// Ubuntu AMIs only allow SSH as the "ubuntu" user (no direct root login).
const awsSSHUser = "ubuntu"

// CreateCluster creates a new manual Kubernetes cluster on EC2 instances
func (p *Provider) CreateCluster(ctx context.Context, spec *types.ClusterSpec) (*types.Cluster, error) {
	if spec.Provider != "aws" {
		return nil, fmt.Errorf("provider mismatch: expected aws, got %s", spec.Provider)
	}

	// Default mode: self-managed Kubernetes on EC2. EKS is the explicit
	// opt-in (`clusterMode: managed`).
	if p.isManagedMode() {
		return p.createManagedCluster(ctx, spec)
	}

	// A highly available control plane (controlPlaneReplicas 3/5/7, or
	// enableHAMode): refuse an unusable count before anything is created.
	if provider.IsHAControlPlane(spec) {
		if err := provider.ValidateControlPlaneCount(provider.ControlPlaneCount(spec)); err != nil {
			return nil, err
		}
	}

	// Quota preflight, before a single resource exists. A new AWS account has a
	// 5 vCPU default for standard on-demand instances — one node — and without
	// this the create provisions a VPC, subnets, security groups and some of the
	// instances before failing with VcpuLimitExceeded, which names neither the
	// limit nor how much room is left.
	if err := p.checkQuota(ctx, plannedNodeCount(spec), plannedInstanceType(spec, p.config)); err != nil {
		return nil, err
	}

	log.Printf("▣ Creating self-managed Kubernetes cluster '%s' on EC2 instances...\n", spec.Name)
	log.Printf("◌ This will take several minutes to provision real AWS infrastructure...\n")

	cluster := &types.Cluster{
		ID:        fmt.Sprintf("aws-%s", spec.Name),
		Name:      spec.Name,
		Provider:  "aws",
		Region:    p.config.Region,
		Version:   spec.Version,
		Status:    types.ClusterStatusCreating,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Tags:      spec.Tags,
	}

	// Create cluster infrastructure synchronously so CLI waits for completion
	log.Printf("▸ Step 1/3: Creating AWS infrastructure (VPC, subnets, security groups)...\n")
	infrastructure, err := p.createClusterInfrastructure(ctx, spec.Name, spec)
	if err != nil {
		log.Printf("✖ Failed to create cluster infrastructure: %v\n", err)

		// Check if this is an AWS account verification issue
		if strings.Contains(err.Error(), "PendingVerification") {
			log.Printf("\n▸ AWS Account Verification Required:\n")
			log.Printf("   • Your AWS account is being validated for this region\n")
			log.Printf("   • This is a normal process that usually completes within minutes\n")
			log.Printf("   • You will receive an email notification when complete\n")
			log.Printf("   • Please try creating the cluster again in a few minutes\n\n")
		}

		// Attempt to clean up any partially created resources
		log.Printf("✖ Cleaning up partially created resources...\n")
		cleanupErr := p.cleanupPartialInfrastructure(ctx, spec.Name)
		if cleanupErr != nil {
			log.Printf("▲ Warning: Failed to cleanup some resources: %v\n", cleanupErr)
			log.Printf("▸ You may need to manually delete orphaned resources in AWS console\n")
		} else {
			log.Printf("● Cleanup completed successfully\n")
		}

		cluster.Status = types.ClusterStatusError
		return cluster, fmt.Errorf("failed to create cluster infrastructure: %w", err)
	}

	log.Printf("⎔ Step 2/3: Setting up Kubernetes cluster...\n")
	err = p.setupKubernetesCluster(ctx, spec, cluster, infrastructure)
	if err != nil {
		log.Printf("✖ Failed to setup Kubernetes cluster: %v\n", err)
		cluster.Status = types.ClusterStatusError
		return cluster, fmt.Errorf("failed to setup Kubernetes cluster: %w", err)
	}

	log.Printf("⇄ Step 3/3: Configuring cluster endpoint and domain management...\n")
	// Update cluster endpoint with actual infrastructure details
	if lb := infrastructure.apiLoadBalancer(); lb != nil {
		cluster.Endpoint = provider.APIEndpointURL(lb.DNSName)
	} else if len(infrastructure.MasterNodes) > 0 {
		masterIP := infrastructure.MasterNodes[0].PublicIP
		if masterIP != "" {
			cluster.Endpoint = fmt.Sprintf("https://%s:6443", masterIP)
		} else if infrastructure.MasterNodes[0].PrivateIP != "" {
			cluster.Endpoint = fmt.Sprintf("https://%s:6443", infrastructure.MasterNodes[0].PrivateIP)
		}
	}

	cluster.Status = types.ClusterStatusRunning
	cluster.UpdatedAt = time.Now()

	log.Printf("● Cluster '%s' is ready!\n", spec.Name)
	log.Printf("▸ Cluster endpoint: %s\n", cluster.Endpoint)
	log.Printf("▸ Cluster ID: %s\n", cluster.ID)
	log.Printf("▸ Nodes stay NotReady until the platform bootstrap installs Cilium.\n")

	// Generate and save kubeconfig
	log.Printf("▸ Generating kubeconfig...\n")
	_, err = p.generateKubeconfig(ctx, cluster)
	if err != nil {
		log.Printf("▲ Warning: Failed to generate kubeconfig: %v\n", err)
	} else {
		log.Printf("● Kubeconfig generated and saved\n")
		log.Printf("▸ Use: export KUBECONFIG=~/.kube/config-%s\n", cluster.Name)
	}

	return cluster, nil
}

// createClusterInfrastructure creates the AWS infrastructure for a manual Kubernetes cluster
func (p *Provider) createClusterInfrastructure(ctx context.Context, clusterName string, spec *types.ClusterSpec) (*ClusterInfrastructure, error) {
	log.Printf("Creating infrastructure for cluster %s", clusterName)
	log.Printf("▸ Starting AWS infrastructure provisioning...\n")

	// Validate AWS credentials and connection
	log.Printf("⛨ Validating AWS credentials and connection...\n")
	_, err := p.ec2Client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{})
	if err != nil {
		return nil, fmt.Errorf("failed to validate AWS credentials: %w", err)
	}
	log.Printf("● AWS credentials validated for region %s\n", p.config.Region)

	// Create VPC
	log.Printf("⇄ Creating VPC for cluster...\n")
	vpcID, err := p.createVPCForCluster(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("failed to create VPC: %w", err)
	}
	log.Printf("● VPC created: %s\n", vpcID)

	// Create subnets
	log.Printf("⇄ Creating subnets (public and private)...\n")
	publicSubnetID, privateSubnetID, err := p.createSubnets(ctx, vpcID, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to create subnets: %w", err)
	}
	log.Printf("● Public subnet created: %s\n", publicSubnetID)
	log.Printf("● Private subnet created: %s\n", privateSubnetID)

	// Create security groups
	log.Printf("⛨ Creating security groups for Kubernetes cluster...\n")
	sgID, err := p.createSecurityGroups(ctx, vpcID, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to create security groups: %w", err)
	}
	log.Printf("● Security group created: %s\n", sgID)

	// A highly available control plane stands behind an NLB that must exist
	// before `kubeadm init`: its DNS name is the controlPlaneEndpoint.
	var apiLB *apiLoadBalancer
	if provider.IsHAControlPlane(spec) {
		apiLB, err = p.ensureAPILoadBalancer(ctx, clusterName, vpcID, publicSubnetID, spec.Tags)
		if err != nil {
			return nil, fmt.Errorf("failed to create the API load balancer: %w", err)
		}
	}

	// Create master nodes
	log.Printf("⎔ Creating master nodes (%d instances)...\n", provider.ControlPlaneCount(spec))
	// A NEW cluster: CreateCluster runs only when no cluster of this name exists
	// (provider.ProvisionEnvironment reuses an existing one), so it gets simple
	// names. A cluster built earlier keeps its own (awsNamingFromMasters).
	naming := awsSimpleNaming(clusterName)
	masterNodes, err := p.createMasterNodes(ctx, publicSubnetID, sgID, clusterName, spec, naming)
	if err != nil {
		return nil, fmt.Errorf("failed to create master nodes: %w", err)
	}
	log.Printf("● Master nodes created: %d instances\n", len(masterNodes))

	// Create worker nodes. Workers go into the public subnet too: kubeadm is
	// driven over SSH, which requires every node to have a public IP.
	var workerNodes []NodeInfo
	if len(spec.NodeGroups) > 0 {
		log.Printf("▸ Creating worker nodes (%d instances)...\n", spec.NodeGroups[0].Replicas)
		workerNodes, err = p.createWorkerNodes(ctx, publicSubnetID, sgID, clusterName, spec, naming)
		if err != nil {
			return nil, fmt.Errorf("failed to create worker nodes: %w", err)
		}
		log.Printf("● Worker nodes created: %d instances\n", len(workerNodes))
	}

	infra := &ClusterInfrastructure{
		VPCId:          vpcID,
		SubnetIds:      []string{publicSubnetID, privateSubnetID},
		SecurityGroups: []string{sgID},
		MasterNodes:    masterNodes,
		WorkerNodes:    workerNodes,
	}
	infra.setAPILoadBalancer(apiLB)
	return infra, nil
}

// setupKubernetesCluster bootstraps Kubernetes on the created infrastructure
// by driving kubeadm over SSH: kube-proxy is skipped and no CNI is installed
// here — the platform bootstrap installs Cilium with kubeProxyReplacement, so
// nodes stay NotReady until then.
func (p *Provider) setupKubernetesCluster(ctx context.Context, spec *types.ClusterSpec, cluster *types.Cluster, infrastructure *ClusterInfrastructure) error {
	log.Printf("⎔ Setting up Kubernetes cluster with kubeadm...\n")

	if len(infrastructure.MasterNodes) == 0 {
		return fmt.Errorf("no master nodes found")
	}
	if len(infrastructure.MasterNodes) > 1 {
		return p.setupHAKubernetesCluster(ctx, spec, cluster, infrastructure)
	}

	signer, err := provider.LoadClusterSSHKey(cluster.Name)
	if err != nil {
		return err
	}

	primaryMaster := infrastructure.MasterNodes[0]
	if primaryMaster.PublicIP == "" {
		return fmt.Errorf("master node %s has no public IP", primaryMaster.InstanceId)
	}

	log.Printf("◌ Waiting for node preparation on master %s (%s)...\n", primaryMaster.InstanceId, primaryMaster.PublicIP)
	if err := provider.WaitForNodePrep(ctx, signer, awsSSHUser, primaryMaster.PublicIP, 15*time.Minute); err != nil {
		return fmt.Errorf("control-plane node not ready: %w", err)
	}

	log.Printf("▸ Running kubeadm init on primary master %s...\n", primaryMaster.InstanceId)
	// External cloud provider: the kubelet defers node initialisation to the
	// AWS cloud-controller-manager installed right after the joins.
	//
	// The node registers under the name the cluster's scheme gives it — the
	// Name tag plus a providerID for a cluster built with simple names — and
	// kubeadm is told the same name, or `kubeadm init` dies at
	// mark-control-plane looking for a node registered under another one.
	naming := awsNamingFromMasters(cluster.Name, infrastructure.MasterNodes)
	masterID, masterNode, err := naming.identity(primaryMaster)
	if err != nil {
		return fmt.Errorf("control plane: %w", err)
	}
	if err := provider.EnableExternalCloudProvider(signer, awsSSHUser, primaryMaster.PublicIP, primaryMaster.PrivateIP, true, false, masterID); err != nil {
		return fmt.Errorf("control plane %s: %w", primaryMaster.InstanceId, err)
	}
	joinCmd, err := provider.KubeadmInitMaster(signer, awsSSHUser, primaryMaster.PublicIP, primaryMaster.PrivateIP, provider.PodCIDROrDefault(spec), spec.ControlPlane.APIServer.ExtraArgs, masterNode)
	if err != nil {
		return fmt.Errorf("failed to initialize primary master: %w", err)
	}

	if err := p.joinWorkers(ctx, signer, naming, primaryMaster.PublicIP, infrastructure.WorkerNodes, joinCmd); err != nil {
		return err
	}

	if err := p.installCloudIntegration(signer, primaryMaster.PublicIP, spec.Name, spec.ClusterInstallID); err != nil {
		return err
	}
	log.Printf("● Kubernetes cluster setup complete!\n")

	cluster.Endpoint = fmt.Sprintf("https://%s:6443", primaryMaster.PublicIP)

	// Setup domain management if configured
	if spec.Domain != nil {
		err := p.setupDomainManagementBasic(ctx, spec, cluster)
		if err != nil {
			log.Printf("▲ Warning: Failed to setup domain management: %v\n", err)
		} else {
			log.Printf("● Domain management configured\n")
		}
	}

	return nil
}

// joinWorkers joins every worker not yet in the cluster with joinCmd, read
// through the control plane at masterIP. The join command names the API
// endpoint: a control plane's own address, or the API load balancer's.
func (p *Provider) joinWorkers(ctx context.Context, signer ssh.Signer, naming awsNodeNaming, masterIP string, workers []NodeInfo, joinCmd string) error {
	joined := provider.KubeadmJoinedNodes(signer, awsSSHUser, masterIP)
	for i, worker := range workers {
		if joined.Has(worker.InstanceId, worker.PublicIP, worker.PrivateIP) {
			log.Printf("▸ Worker node %s is already part of the cluster; skipping prep/join\n", worker.InstanceId)
			continue
		}
		log.Printf("▸ Joining worker node %d: %s\n", i+1, worker.InstanceId)
		if worker.PublicIP == "" {
			return fmt.Errorf("worker node %s has no public IP", worker.InstanceId)
		}
		if err := provider.WaitForNodePrep(ctx, signer, awsSSHUser, worker.PublicIP, 15*time.Minute); err != nil {
			return fmt.Errorf("worker node %s not ready: %w", worker.InstanceId, err)
		}
		workerID, workerNode, err := naming.identity(worker)
		if err != nil {
			return fmt.Errorf("worker node: %w", err)
		}
		if err := provider.EnableWorkerKubelet(signer, awsSSHUser, worker.PublicIP, worker.PrivateIP, true, true, provider.WorkerRegistration(worker.Name), workerID); err != nil {
			return fmt.Errorf("worker node %s: %w", worker.InstanceId, err)
		}
		if err := provider.KubeadmJoinWorker(signer, awsSSHUser, worker.PublicIP, joinCmd, workerNode); err != nil {
			return fmt.Errorf("failed to join worker node %s: %w", worker.InstanceId, err)
		}
	}
	return nil
}

// setupDomainManagementBasic provides basic domain management setup
func (p *Provider) setupDomainManagementBasic(ctx context.Context, spec *types.ClusterSpec, cluster *types.Cluster) error {
	if spec.Domain == nil {
		log.Printf("No domain configuration provided, skipping domain management setup")
		return nil
	}

	log.Printf("⇄ Setting up domain management for %s", spec.Domain.BaseDomain)

	// Real domain management setup for production Kubernetes cluster
	// This sets up the foundation for hosting the Adhar platform

	// 1. Verify domain configuration
	if spec.Domain.BaseDomain == "" {
		return fmt.Errorf("base domain is required for domain management")
	}

	// 2. Log domain management components that would be installed
	log.Printf("  ▸ Domain management components to install:")
	log.Printf("    - cert-manager for automatic TLS certificate management")
	log.Printf("    - external-dns for automatic DNS record management")
	log.Printf("    - nginx-ingress-controller for ingress traffic management")
	log.Printf("    - Route53 integration for AWS DNS management")

	// 3. Prepare domain-related metadata for cluster
	if cluster.Metadata == nil {
		cluster.Metadata = make(map[string]interface{})
	}

	cluster.Metadata["domain"] = map[string]interface{}{
		"baseDomain":   spec.Domain.BaseDomain,
		"provider":     "aws-route53",
		"certManager":  true,
		"externalDns":  true,
		"ingressClass": "nginx",
		"tlsEnabled":   true,
	}

	// 4. Configure ingress endpoint for Adhar platform
	ingressEndpoint := fmt.Sprintf("*.%s", spec.Domain.BaseDomain)
	cluster.Metadata["ingressEndpoint"] = ingressEndpoint

	// 5. Log next steps for domain setup
	log.Printf("  ⎔ Next steps for complete domain setup:")
	log.Printf("    1. Apply cert-manager CRDs and deployment")
	log.Printf("    2. Configure AWS IAM permissions for Route53")
	log.Printf("    3. Install external-dns with AWS provider")
	log.Printf("    4. Deploy nginx-ingress-controller")
	log.Printf("    5. Create ClusterIssuer for Let's Encrypt")
	log.Printf("    6. Configure ingress resources for Adhar services")

	log.Printf("● Domain management foundation configured for %s", spec.Domain.BaseDomain)
	return nil
}

// DeleteCluster deletes an EKS cluster and ALL associated AWS resources
func (p *Provider) DeleteCluster(ctx context.Context, clusterID string) error {
	clusterName := extractClusterName(clusterID)
	log.Printf("✖ Starting comprehensive deletion of cluster %s and ALL associated AWS resources...", clusterName)
	log.Printf("✖ Deleting cluster '%s' and ALL associated AWS resources...\n", clusterName)

	// A managed (EKS) cluster: remove node groups, control plane and IAM roles
	// first; the tag-based network cleanup below is shared with compute mode.
	if p.isManagedCluster(ctx, clusterID) {
		if err := p.deleteManagedControlPlane(ctx, clusterName); err != nil {
			return err
		}
	}

	// Create resource tracker to find all resources
	tracker, err := p.discoverClusterResources(ctx, clusterName)
	if err != nil {
		log.Printf("Warning: Could not discover all cluster resources: %v", err)
		log.Printf("▲ Warning: Could not discover all resources, proceeding with tag-based cleanup\n")
	}

	// Print what resources were found
	if tracker != nil {
		p.printResourceSummary(tracker)
	}

	// Step 1: Terminate all EC2 instances first (this releases ENIs and other attached resources)
	log.Printf("\n⎔ Step 1/8: Terminating EC2 instances...\n")
	err = p.deleteClusterInstancesComprehensive(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to delete some cluster instances: %v", err)
		log.Printf("▲ Warning: Failed to delete some instances: %v\n", err)
	} else {
		log.Printf("● All cluster instances terminated\n")
	}

	// Step 2: Release Elastic IPs
	log.Printf("\n▸ Step 2/8: Releasing Elastic IPs...\n")
	err = p.deleteElasticIPs(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to release some Elastic IPs: %v", err)
		log.Printf("▲ Warning: Failed to release some Elastic IPs: %v\n", err)
	} else {
		log.Printf("● Elastic IPs released\n")
	}

	// Step 3: Delete NAT Gateways (must be done before deleting subnets)
	log.Printf("\n⇄ Step 3/8: Deleting NAT Gateways...\n")
	err = p.deleteNATGateways(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to delete some NAT Gateways: %v", err)
		log.Printf("▲ Warning: Failed to delete some NAT Gateways: %v\n", err)
	} else {
		log.Printf("● NAT Gateways deleted\n")
	}

	// Step 4: Delete Network Interfaces (should be auto-deleted with instances, but clean up any orphans)
	log.Printf("\n� Step 4/8: Cleaning up Network Interfaces...\n")
	err = p.deleteNetworkInterfaces(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to delete some Network Interfaces: %v", err)
		log.Printf("▲ Warning: Failed to delete some Network Interfaces: %v\n", err)
	} else {
		log.Printf("● Network Interfaces cleaned up\n")
	}

	// The adhar-controlplane controllers created resources no tracker knows about: a load
	// balancer per LoadBalancer Service (in either AWS flavour), the `k8s-elb-*`
	// security group that goes with it, and an EBS volume per PersistentVolume.
	// They are swept HERE, before the security groups, subnets and VPC below: an
	// ELB and its security group each hold a reference to the VPC, so leaving one
	// behind made step 8 fail with DependencyViolation and the whole network
	// survive the teardown.
	log.Printf("\n✖ Sweeping resources created from inside the cluster (load balancers, CSI volumes)...\n")
	for _, problem := range p.sweepInClusterResources(ctx, clusterName, tracker) {
		log.Printf("Warning: %s", problem)
		log.Printf("▲ %s\n", problem)
	}

	// Step 5: Delete Security Groups (except default VPC security group)
	log.Printf("\n⛨ Step 5/8: Deleting security groups...\n")
	err = p.deleteClusterSecurityGroupsComprehensive(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to delete security groups: %v", err)
		log.Printf("▲ Warning: Failed to delete some security groups: %v\n", err)
	} else {
		log.Printf("● Security groups deleted\n")
	}

	// Step 6: Delete Route Tables (except main route table)
	log.Printf("\n⇄ Step 6/8: Deleting route tables...\n")
	err = p.deleteRouteTables(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to delete some route tables: %v", err)
		log.Printf("▲ Warning: Failed to delete some route tables: %v\n", err)
	} else {
		log.Printf("● Route tables deleted\n")
	}

	// Step 7: Delete Subnets
	log.Printf("\n⇄ Step 7/8: Deleting subnets...\n")
	err = p.deleteClusterSubnetsComprehensive(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to delete subnets: %v", err)
		log.Printf("▲ Warning: Failed to delete some subnets: %v\n", err)
	} else {
		log.Printf("● Subnets deleted\n")
	}

	// Step 8: Delete Internet Gateways and VPC
	log.Printf("\n⇄ Step 8/8: Deleting Internet Gateway and VPC...\n")
	err = p.deleteVPCAndGateway(ctx, clusterName, tracker)
	if err != nil {
		log.Printf("Warning: Failed to delete VPC/Gateway: %v", err)
		log.Printf("▲ Warning: Failed to delete VPC/Gateway: %v\n", err)
	} else {
		log.Printf("● Internet Gateway and VPC deleted\n")
	}

	// Delete the imported SSH key pair and the local cluster state
	log.Printf("\n⛨ Deleting SSH key pair and local cluster state...\n")
	if _, err := p.ec2Client.DeleteKeyPair(ctx, &ec2.DeleteKeyPairInput{
		KeyName: aws.String("adhar-" + clusterName),
	}); err != nil {
		log.Printf("Warning: Failed to delete SSH key pair adhar-%s: %v", clusterName, err)
	}

	// The verdict is read back from AWS, not taken from the steps above: each
	// of them logs a refusal and carries on, and on 2026-12-10 an EKS teardown
	// reported "Internet Gateway and VPC deleted" and exited 0 with the VPC,
	// its gateway, a subnet and a security group still in the account. Local
	// state is kept while anything survives, so a re-run has a record to work
	// from.
	if left := teardownLeftovers(p.discoverVPCs(ctx, clusterName), p.discoverInternetGateways(ctx, clusterName)); len(left) > 0 {
		return fmt.Errorf("cluster %s deleted but its network is still in AWS (%s); run `adhar down` again to finish, or delete them in the console",
			clusterName, strings.Join(left, ", "))
	}
	provider.RemoveClusterState(clusterName)

	log.Printf("\n● Cluster '%s' comprehensive deletion completed!\n", clusterName)
	log.Printf("● No VPC or internet gateway of the cluster is left in AWS.\n")
	return nil
}

// cleanupPartialInfrastructure cleans up partially created infrastructure when cluster creation fails
func (p *Provider) cleanupPartialInfrastructure(ctx context.Context, clusterName string) error {
	log.Printf("Starting cleanup of partial infrastructure for cluster %s", clusterName)

	// 1. Try to delete any instances that might have been created
	err := p.deleteClusterInstances(ctx, clusterName)
	if err != nil {
		log.Printf("Warning: Failed to cleanup instances: %v", err)
	}

	// 1b. The API load balancer of a highly available control plane, before
	// the subnet it sits in and the VPC.
	p.cleanupAPILoadBalancer(ctx, clusterName)

	// 2. Try to delete security groups
	err = p.deleteClusterSecurityGroups(ctx, clusterName)
	if err != nil {
		log.Printf("Warning: Failed to cleanup security groups: %v", err)
	}

	// 3. Try to delete subnets created by us
	// Find subnets by cluster tag
	subnetResult, err := p.ec2Client.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("tag:Cluster"),
				Values: []string{clusterName},
			},
		},
	})
	if err == nil {
		var subnetIds []string
		for _, subnet := range subnetResult.Subnets {
			if subnet.SubnetId != nil {
				subnetIds = append(subnetIds, *subnet.SubnetId)
			}
		}
		if len(subnetIds) > 0 {
			err = p.deleteClusterSubnets(ctx, subnetIds)
			if err != nil {
				log.Printf("Warning: Failed to cleanup subnets: %v", err)
			}
		}
	}

	// 4. Try to delete VPCs created by us
	vpcResult, err := p.ec2Client.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("tag:Created-By"),
				Values: []string{"adhar-platform"},
			},
			{
				Name:   aws.String("state"),
				Values: []string{"available"},
			},
		},
	})
	if err == nil {
		for _, vpc := range vpcResult.Vpcs {
			if vpc.VpcId != nil {
				// Check if this VPC has our cluster-related resources
				vpcId := *vpc.VpcId
				err = p.deleteClusterVPC(ctx, vpcId, clusterName)
				if err != nil {
					log.Printf("Warning: Failed to cleanup VPC %s: %v", vpcId, err)
				}
			}
		}
	}

	log.Printf("Cleanup completed for cluster %s", clusterName)
	return nil
}

// UpdateCluster updates a Kubernetes cluster by scaling nodes or updating configuration
func (p *Provider) UpdateCluster(ctx context.Context, clusterID string, spec *types.ClusterSpec) error {
	clusterName := extractClusterName(clusterID)
	log.Printf("Updating cluster %s", clusterName)

	// Get current cluster infrastructure
	infrastructure, err := p.getClusterInfrastructure(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to get cluster infrastructure: %w", err)
	}

	// Handle control plane scaling. A spec that names no control-plane count
	// leaves it alone; a change goes through the HA operations — a new control
	// plane joins etcd and the API load balancer, a departing one leaves both
	// before its instance is terminated.
	currentMasterCount := len(infrastructure.MasterNodes)
	desiredMasterCount := desiredControlPlanes(spec.ControlPlane.Replicas, spec.ControlPlane.HighAvailability)

	log.Printf("Current cluster state: %d masters, %d workers", currentMasterCount, len(infrastructure.WorkerNodes))
	log.Printf("Desired control plane replicas: %d", desiredMasterCount)

	if desiredMasterCount > 0 && desiredMasterCount != currentMasterCount {
		if err := p.scaleControlPlanes(ctx, clusterName, infrastructure, spec, desiredMasterCount); err != nil {
			return fmt.Errorf("failed to scale the control plane from %d to %d: %w", currentMasterCount, desiredMasterCount, err)
		}
	}

	// Handle node group scaling (process only the first node group for simplicity)
	if len(spec.NodeGroups) > 0 {
		nodeGroup := spec.NodeGroups[0]
		currentWorkerCount := len(infrastructure.WorkerNodes)
		desiredWorkerCount := nodeGroup.Replicas

		log.Printf("Node group %s: current %d, desired %d workers", nodeGroup.Name, currentWorkerCount, desiredWorkerCount)

		if desiredWorkerCount > currentWorkerCount {
			log.Printf("Scaling up worker nodes from %d to %d", currentWorkerCount, desiredWorkerCount)
			err = p.scaleUpWorkerNodes(ctx, infrastructure, spec, desiredWorkerCount-currentWorkerCount)
			if err != nil {
				return fmt.Errorf("failed to scale up worker nodes: %w", err)
			}
		} else if desiredWorkerCount < currentWorkerCount {
			log.Printf("Scaling down worker nodes from %d to %d", currentWorkerCount, desiredWorkerCount)
			err = p.scaleDownWorkerNodes(ctx, infrastructure, currentWorkerCount-desiredWorkerCount)
			if err != nil {
				return fmt.Errorf("failed to scale down worker nodes: %w", err)
			}
		}
	}

	log.Printf("● Cluster %s update completed", clusterName)
	return nil
}

// GetCluster retrieves cluster information from AWS infrastructure
func (p *Provider) GetCluster(ctx context.Context, clusterID string) (*types.Cluster, error) {
	clusterName := extractClusterName(clusterID)
	if c, err := p.describeEKS(ctx, clusterName); err == nil {
		return p.eksToCluster(c), nil
	}

	// Get infrastructure details to build cluster information
	infrastructure, err := p.getClusterInfrastructure(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster infrastructure: %w", err)
	}

	// The endpoint: the API load balancer of a highly available control
	// plane, else the (one) control plane's own address.
	endpoint := "https://api.kubernetes.local:6443" // Default
	apiDNS := ""
	if len(infrastructure.MasterNodes) > 1 {
		if lb, err := p.findAPILoadBalancer(ctx, clusterName); err == nil && lb != nil {
			apiDNS = lb.DNSName
		}
	}
	if e := clusterEndpoint(apiDNS, sortedMasters(infrastructure.MasterNodes)); e != "" {
		endpoint = e
	}

	return &types.Cluster{
		ID:        clusterID,
		Name:      clusterName,
		Provider:  "aws",
		Region:    p.config.Region,
		Status:    types.ClusterStatusRunning,
		Endpoint:  endpoint,
		CreatedAt: time.Now().Add(-1 * time.Hour),
		UpdatedAt: time.Now(),
	}, nil
}

// ListClusters lists all Kubernetes clusters by querying EC2 instances with cluster tags
func (p *Provider) ListClusters(ctx context.Context) ([]*types.Cluster, error) {
	// Query EC2 instances that are part of Kubernetes clusters
	result, err := p.ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("tag-key"),
				Values: []string{"Cluster"},
			},
			{
				Name:   aws.String("instance-state-name"),
				Values: []string{"running", "pending"},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to describe instances: %w", err)
	}

	// Group instances by cluster name
	clusterMap := make(map[string]*types.Cluster)

	for _, reservation := range result.Reservations {
		for _, instance := range reservation.Instances {
			var clusterName string
			for _, tag := range instance.Tags {
				if *tag.Key == "Cluster" {
					clusterName = *tag.Value
					break
				}
			}

			if clusterName == "" {
				continue
			}

			// Create or update cluster info
			if cluster, exists := clusterMap[clusterName]; exists {
				// Update existing cluster
				if instance.LaunchTime.After(cluster.CreatedAt) {
					cluster.UpdatedAt = *instance.LaunchTime
				}
			} else {
				// Create new cluster entry
				clusterMap[clusterName] = &types.Cluster{
					ID:        fmt.Sprintf("aws-%s", clusterName),
					Name:      clusterName,
					Provider:  "aws",
					Region:    p.config.Region,
					Status:    types.ClusterStatusRunning,
					CreatedAt: *instance.LaunchTime,
					UpdatedAt: *instance.LaunchTime,
				}
			}
		}
	}

	// Convert map to slice
	var clusters []*types.Cluster
	for _, cluster := range clusterMap {
		clusters = append(clusters, cluster)
	}

	// Managed (EKS) clusters have no tagged control-plane instance.
	if managed, err := p.managedListClusters(ctx); err != nil {
		log.Printf("Warning: listing EKS clusters: %v", err)
	} else {
		clusters = append(clusters, managed...)
	}

	return clusters, nil
}

// GetKubeconfig fetches the admin kubeconfig from the cluster's control-plane
// node over SSH.
func (p *Provider) GetKubeconfig(ctx context.Context, clusterID string) (string, error) {
	clusterName := extractClusterName(clusterID)
	if p.isManagedCluster(ctx, clusterID) {
		return p.managedKubeconfig(ctx, clusterName)
	}

	masters, err := p.getClusterMasterNodes(ctx, clusterName)
	if err != nil {
		return "", fmt.Errorf("failed to find master nodes: %w", err)
	}

	hasPublic := false
	for _, master := range masters {
		if master.PublicIP != "" {
			hasPublic = true
			break
		}
	}
	if !hasPublic {
		return "", fmt.Errorf("no running master node with a public IP found for cluster %s", clusterName)
	}

	signer, err := provider.LoadClusterSSHKey(clusterName)
	if err != nil {
		return "", err
	}

	// Any control plane that answers: on a highly available cluster admin.conf
	// names the API load balancer, so one machine being down loses nothing.
	return adminKubeconfigFromAny(signer, masters)
}

// generateKubeconfig fetches and saves the kubeconfig for a cluster
func (p *Provider) generateKubeconfig(ctx context.Context, cluster *types.Cluster) (string, error) {
	kubeconfig, err := p.GetKubeconfig(ctx, cluster.ID)
	if err != nil {
		return "", fmt.Errorf("failed to fetch kubeconfig: %w", err)
	}

	// Save kubeconfig to file
	kubeconfigPath := fmt.Sprintf("%s/.kube/config-%s", os.Getenv("HOME"), cluster.Name)

	// Create .kube directory if it doesn't exist
	kubeDirPath := fmt.Sprintf("%s/.kube", os.Getenv("HOME"))
	err = os.MkdirAll(kubeDirPath, 0755)
	if err != nil {
		return "", fmt.Errorf("failed to create .kube directory: %w", err)
	}

	err = os.WriteFile(kubeconfigPath, []byte(kubeconfig), 0600)
	if err != nil {
		return "", fmt.Errorf("failed to write kubeconfig: %w", err)
	}

	// Merge with main kubeconfig and fix authentication if needed
	log.Printf("⎔ Merging kubeconfig and setting up authentication...\n")
	err = p.setupKubeconfigAuthentication(cluster, kubeconfigPath)
	if err != nil {
		log.Printf("▲ Warning: Failed to setup authentication: %v\n", err)
		log.Printf("▸ You may need to manually configure authentication\n")
	} else {
		log.Printf("● Authentication configured successfully\n")
	}

	return kubeconfig, nil
}

// === COMPREHENSIVE RESOURCE DELETION METHODS ===

// discoverClusterResources discovers all AWS resources associated with a cluster
func (p *Provider) discoverClusterResources(ctx context.Context, clusterName string) (*ResourceTracker, error) {
	tracker := &ResourceTracker{
		ClusterName: clusterName,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	// Discover VPCs
	tracker.VPCs = p.discoverVPCs(ctx, clusterName)

	// Discover Subnets
	tracker.Subnets = p.discoverSubnets(ctx, clusterName)

	// Discover Security Groups
	tracker.SecurityGroups = p.discoverSecurityGroups(ctx, clusterName)

	// Discover Instances
	tracker.Instances = p.discoverInstances(ctx, clusterName)

	// Discover Internet Gateways
	tracker.InternetGateways = p.discoverInternetGateways(ctx, clusterName)

	// Discover NAT Gateways
	tracker.NATGateways = p.discoverNATGateways(ctx, clusterName)

	// Discover Route Tables
	tracker.RouteTables = p.discoverRouteTables(ctx, clusterName)

	// Discover Network Interfaces
	tracker.NetworkInterfaces = p.discoverNetworkInterfaces(ctx, clusterName)

	// Discover Elastic IPs
	tracker.ElasticIPs = p.discoverElasticIPs(ctx, clusterName)

	return tracker, nil
}

// printResourceSummary prints a summary of discovered resources
func (p *Provider) printResourceSummary(tracker *ResourceTracker) {
	log.Printf("\n▸ Discovered cluster resources:\n")
	log.Printf("   • VPCs: %d\n", len(tracker.VPCs))
	log.Printf("   • Subnets: %d\n", len(tracker.Subnets))
	log.Printf("   • Security Groups: %d\n", len(tracker.SecurityGroups))
	log.Printf("   • Instances: %d\n", len(tracker.Instances))
	log.Printf("   • Internet Gateways: %d\n", len(tracker.InternetGateways))
	log.Printf("   • NAT Gateways: %d\n", len(tracker.NATGateways))
	log.Printf("   • Route Tables: %d\n", len(tracker.RouteTables))
	log.Printf("   • Network Interfaces: %d\n", len(tracker.NetworkInterfaces))
	log.Printf("   • Elastic IPs: %d\n", len(tracker.ElasticIPs))
}

// === RESOURCE DISCOVERY METHODS ===

// ensureSSHKeyPair imports the cluster's local SSH public key (generated on
// first use in ~/.adhar/clusters/<name>/) as an EC2 key pair, reusing the key
// pair when it already exists.
func (p *Provider) ensureSSHKeyPair(ctx context.Context, clusterName string) (string, error) {
	keyName := "adhar-" + clusterName

	_, pubKey, err := provider.EnsureClusterSSHKey(clusterName)
	if err != nil {
		return "", err
	}

	// Reuse the imported key pair when present
	if _, err := p.ec2Client.DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{
		KeyNames: []string{keyName},
	}); err == nil {
		log.Printf("● Using existing SSH key pair: %s\n", keyName)
		return keyName, nil
	}

	log.Printf("⛨ Importing SSH key pair: %s\n", keyName)
	_, err = p.ec2Client.ImportKeyPair(ctx, &ec2.ImportKeyPairInput{
		KeyName:           aws.String(keyName),
		PublicKeyMaterial: []byte(pubKey),
		TagSpecifications: []ec2types.TagSpecification{
			{
				ResourceType: ec2types.ResourceTypeKeyPair,
				Tags: []ec2types.Tag{
					{Key: aws.String("Cluster"), Value: aws.String(clusterName)},
					{Key: aws.String("CreatedBy"), Value: aws.String("Adhar")},
				},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to import SSH key pair: %w", err)
	}

	return keyName, nil
}

// setupKubeconfigAuthentication merges the fetched kubeconfig into the main
// kubeconfig (admin.conf already carries client-certificate credentials)
func (p *Provider) setupKubeconfigAuthentication(cluster *types.Cluster, kubeconfigPath string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("failed to get home directory: %w", err)
	}

	mainKubeconfigPath := fmt.Sprintf("%s/.kube/config", homeDir)

	// Read the generated kubeconfig
	kubeconfigContent, err := os.ReadFile(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("failed to read generated kubeconfig: %w", err)
	}

	// Merge with main kubeconfig using kubectl
	if isKubectlAvailable() {
		return p.mergeKubeconfigWithKubectl(kubeconfigPath, mainKubeconfigPath, cluster.Name)
	}

	// Fallback: simple append if kubectl is not available
	return p.appendToMainKubeconfig(string(kubeconfigContent), mainKubeconfigPath, cluster.Name)
}

// mergeKubeconfigWithKubectl merges kubeconfig using kubectl
func (p *Provider) mergeKubeconfigWithKubectl(sourcePath, targetPath string, clusterName string) error {
	// Create backup
	if _, err := os.Stat(targetPath); err == nil {
		backupPath := fmt.Sprintf("%s.backup.%d", targetPath, os.Getpid())
		data, err := os.ReadFile(targetPath)
		if err != nil {
			return fmt.Errorf("failed to read kubeconfig for backup: %w", err)
		}
		if err := os.WriteFile(backupPath, data, 0600); err != nil {
			return fmt.Errorf("failed to create backup: %w", err)
		}
	}

	// Set KUBECONFIG to include both files for merging
	mergedKubeconfig := fmt.Sprintf("%s:%s", targetPath, sourcePath)
	if _, err := os.Stat(targetPath); os.IsNotExist(err) {
		mergedKubeconfig = sourcePath
	}

	// Use kubectl config view to merge and flatten the configs
	cmd := exec.Command("kubectl", "config", "view", "--flatten")
	cmd.Env = append(os.Environ(), fmt.Sprintf("KUBECONFIG=%s", mergedKubeconfig))

	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("failed to merge kubeconfigs with kubectl: %w", err)
	}

	// Write the merged config back
	return os.WriteFile(targetPath, output, 0600)
}

// appendToMainKubeconfig appends kubeconfig content to main config (fallback)
func (p *Provider) appendToMainKubeconfig(kubeconfigContent, mainKubeconfigPath, clusterName string) error {
	var existingConfig []byte

	// Read existing config if it exists
	if _, err := os.Stat(mainKubeconfigPath); err == nil {
		existingConfig, err = os.ReadFile(mainKubeconfigPath)
		if err != nil {
			return fmt.Errorf("failed to read existing kubeconfig: %w", err)
		}
	}

	// Simple merge: append with separator
	var finalConfig []byte
	if len(existingConfig) > 0 {
		finalConfig = append(existingConfig, []byte(fmt.Sprintf("\n\n# Added by Adhar for cluster: %s\n", clusterName))...)
	}
	finalConfig = append(finalConfig, []byte(kubeconfigContent)...)

	// Write the final config
	return os.WriteFile(mainKubeconfigPath, finalConfig, 0600)
}
