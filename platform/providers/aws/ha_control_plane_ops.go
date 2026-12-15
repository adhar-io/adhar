package aws

// The operations of a highly available control plane on EC2: build one (create),
// grow and shrink it (UpdateCluster). See ha_control_plane.go for the load
// balancer they stand behind.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// The kubeadm steps over SSH, as variables so the orchestration below can be
// tested without machines.
var (
	bootstrapHAControlPlane    = provider.BootstrapHAControlPlane
	joinAdditionalControlPlane = provider.JoinAdditionalControlPlane
	retireControlPlane         = provider.RetireControlPlane
	waitForControlPlanePrep    = provider.WaitForNodePrep
	enableControlPlaneKubelet  = func(signer ssh.Signer, master provider.ControlPlaneMachine, id provider.NodeIdentity) error {
		return provider.EnableExternalCloudProvider(signer, awsSSHUser, master.PublicIP, master.PrivateIP, true, false, id)
	}
	fetchAdminKubeconfig = provider.FetchAdminKubeconfig
)

// haBootstrap is the provider.HAControlPlaneBootstrap of an AWS cluster: the
// NLB's DNS name as the endpoint, the control planes in index order, the AWS
// kubelet flags on each, and AddBackend registering a control plane's PRIVATE
// address with the NLB's target group.
func (p *Provider) haBootstrap(spec *types.ClusterSpec, signer ssh.Signer, lb *apiLoadBalancer, naming awsNodeNaming, masters []NodeInfo) (provider.HAControlPlaneBootstrap, error) {
	if lb == nil || lb.DNSName == "" || lb.TargetGroupARN == "" {
		return provider.HAControlPlaneBootstrap{}, fmt.Errorf("a highly available control plane needs its API load balancer, and the cluster has none")
	}
	machines, ids, err := haControlPlaneMachines(naming, masters)
	if err != nil {
		return provider.HAControlPlaneBootstrap{}, err
	}
	return provider.HAControlPlaneBootstrap{
		Endpoint:           lb.DNSName,
		Machines:           machines,
		PodCIDR:            provider.PodCIDROrDefault(spec),
		APIServerExtraArgs: spec.ControlPlane.APIServer.ExtraArgs,
		Prepare: func(m provider.ControlPlaneMachine) error {
			return enableControlPlaneKubelet(signer, m, ids[m.Name])
		},
		AddBackend: p.apiBackend(lb),
	}, nil
}

// apiBackend registers a control plane with the API load balancer by its
// private address.
func (p *Provider) apiBackend(lb *apiLoadBalancer) func(context.Context, provider.ControlPlaneMachine) error {
	return func(ctx context.Context, m provider.ControlPlaneMachine) error {
		return p.registerAPITarget(ctx, lb.TargetGroupARN, m.PrivateIP)
	}
}

// setupHAKubernetesCluster is setupKubernetesCluster for N control planes:
// kubeadm init behind the NLB, the other control planes joined, then the
// workers joined through the NLB with the same steps as a single control plane.
func (p *Provider) setupHAKubernetesCluster(ctx context.Context, spec *types.ClusterSpec, cluster *types.Cluster, infrastructure *ClusterInfrastructure) error {
	if err := provider.ValidateControlPlaneCount(len(infrastructure.MasterNodes)); err != nil {
		return err
	}
	lb := infrastructure.apiLoadBalancer()
	signer, err := provider.LoadClusterSSHKey(cluster.Name)
	if err != nil {
		return err
	}
	naming := awsNamingFromMasters(cluster.Name, infrastructure.MasterNodes)
	b, err := p.haBootstrap(spec, signer, lb, naming, infrastructure.MasterNodes)
	if err != nil {
		return err
	}
	log.Printf("▸ Building a highly available control plane: %d control planes behind %s\n", len(b.Machines), lb.DNSName)
	joinCmd, err := bootstrapHAControlPlane(ctx, signer, awsSSHUser, b)
	if err != nil {
		return fmt.Errorf("failed to build the highly available control plane: %w", err)
	}
	first := b.Machines[0]
	if err := p.joinWorkers(ctx, signer, naming, first.PublicIP, infrastructure.WorkerNodes, joinCmd); err != nil {
		return err
	}
	if err := p.installCloudIntegration(signer, first.PublicIP, spec.Name, spec.ClusterInstallID); err != nil {
		return err
	}
	log.Printf("● Kubernetes cluster setup complete!\n")
	cluster.Endpoint = provider.APIEndpointURL(lb.DNSName)
	if spec.Domain != nil {
		if err := p.setupDomainManagementBasic(ctx, spec, cluster); err != nil {
			log.Printf("▲ Warning: Failed to setup domain management: %v\n", err)
		} else {
			log.Printf("● Domain management configured\n")
		}
	}
	return nil
}

// apiLoadBalancer is the API load balancer recorded on the infrastructure, nil
// when there is none.
func (infra *ClusterInfrastructure) apiLoadBalancer() *apiLoadBalancer {
	if infra == nil || infra.LoadBalancerDNS == "" || len(infra.LoadBalancerArns) == 0 || len(infra.TargetGroupArns) == 0 {
		return nil
	}
	return &apiLoadBalancer{ARN: infra.LoadBalancerArns[0], DNSName: infra.LoadBalancerDNS, TargetGroupARN: infra.TargetGroupArns[0]}
}

func (infra *ClusterInfrastructure) setAPILoadBalancer(lb *apiLoadBalancer) {
	if lb == nil {
		return
	}
	infra.LoadBalancerDNS = lb.DNSName
	infra.LoadBalancerArns = []string{lb.ARN}
	infra.TargetGroupArns = []string{lb.TargetGroupARN}
}

// scaleControlPlanes moves a running cluster to `desired` control planes.
func (p *Provider) scaleControlPlanes(ctx context.Context, clusterName string, infrastructure *ClusterInfrastructure, spec *types.ClusterSpec, desired int) error {
	current := len(infrastructure.MasterNodes)
	if desired == current {
		return nil
	}
	lb, err := p.findAPILoadBalancer(ctx, clusterName)
	if err != nil {
		return err
	}
	if err := checkControlPlaneScale(current, desired, lb != nil && lb.TargetGroupARN != ""); err != nil {
		return err
	}
	signer, err := provider.LoadClusterSSHKey(clusterName)
	if err != nil {
		return err
	}
	naming := awsNamingFromMasters(clusterName, infrastructure.MasterNodes)
	if desired > current {
		log.Printf("Scaling the control plane up from %d to %d", current, desired)
		return p.addControlPlanes(ctx, signer, clusterName, naming, infrastructure, spec, lb, desired)
	}
	log.Printf("Scaling the control plane down from %d to %d", current, desired)
	survivor, departing, err := planControlPlaneRemoval(infrastructure.MasterNodes, current-desired)
	if err != nil {
		return err
	}
	return p.removeControlPlanes(ctx, signer, naming, lb, survivor, departing, p.terminateInstance)
}

// addControlPlanes creates the missing control planes in their peers' subnet,
// joins each through an existing control plane and registers it with the NLB.
func (p *Provider) addControlPlanes(ctx context.Context, signer ssh.Signer, clusterName string, naming awsNodeNaming,
	infrastructure *ClusterInfrastructure, spec *types.ClusterSpec, lb *apiLoadBalancer, desired int) error {
	if len(infrastructure.SecurityGroups) == 0 {
		return fmt.Errorf("missing infrastructure information for scaling: no security group")
	}
	peers := sortedMasters(infrastructure.MasterNodes)
	subnetID := peers[0].SubnetID
	if subnetID == "" {
		return fmt.Errorf("control plane %s has no known subnet to place new control planes beside", peers[0].Name)
	}
	names := missingControlPlaneNames(naming, infrastructure.MasterNodes, desired)
	created, err := p.createNamedMasterNodes(ctx, subnetID, infrastructure.SecurityGroups[0], clusterName, spec, names)
	if err != nil {
		return fmt.Errorf("failed to create control planes: %w", err)
	}
	return p.joinControlPlanes(ctx, signer, naming, peers[0], created, spec.ControlPlane.APIServer.ExtraArgs, lb)
}

// joinControlPlanes prepares each new control plane and joins it through
// `via`, registering it with the NLB only once it joined.
func (p *Provider) joinControlPlanes(ctx context.Context, signer ssh.Signer, naming awsNodeNaming, via NodeInfo, created []NodeInfo,
	extraArgs map[string]string, lb *apiLoadBalancer) error {
	viaMachines, _, err := haControlPlaneMachines(naming, []NodeInfo{via})
	if err != nil {
		return err
	}
	machines, ids, err := haControlPlaneMachines(naming, created)
	if err != nil {
		return err
	}
	for _, m := range machines {
		if err := waitForControlPlanePrep(ctx, signer, awsSSHUser, m.PublicIP, 15*time.Minute); err != nil {
			return fmt.Errorf("control plane %s not ready: %w", m.Name, err)
		}
		if err := enableControlPlaneKubelet(signer, m, ids[m.Name]); err != nil {
			return fmt.Errorf("control plane %s: %w", m.Name, err)
		}
		if err := joinAdditionalControlPlane(ctx, signer, awsSSHUser, viaMachines[0], m, extraArgs, p.apiBackend(lb)); err != nil {
			return fmt.Errorf("joining control plane %s: %w", m.Name, err)
		}
		log.Printf("● Control plane %s joined", m.Name)
	}
	return nil
}

// removeControlPlanes retires each departing control plane through the
// survivor — drained, its etcd member removed, its Node deleted — and only
// then takes it out of the NLB and terminates it. A failed retirement stops
// the scale-down before the machine is deleted.
func (p *Provider) removeControlPlanes(ctx context.Context, signer ssh.Signer, naming awsNodeNaming, lb *apiLoadBalancer,
	survivor NodeInfo, departing []NodeInfo, terminate func(context.Context, string) error) error {
	if survivor.PublicIP == "" {
		return fmt.Errorf("control plane %s has no public IP to act through", survivor.Name)
	}
	for _, d := range departing {
		_, nodeName, err := naming.identity(d)
		if err != nil {
			return fmt.Errorf("control plane %s: %w", d.Name, err)
		}
		if err := retireControlPlane(signer, awsSSHUser, survivor.PublicIP, d.PublicIP, nodeName); err != nil {
			return fmt.Errorf("retiring control plane %s: %w", d.Name, err)
		}
		if lb != nil {
			if err := p.deregisterAPITarget(ctx, lb.TargetGroupARN, d.PrivateIP); err != nil {
				return err
			}
		}
		if err := terminate(ctx, d.InstanceId); err != nil {
			return fmt.Errorf("terminating control plane %s: %w", d.Name, err)
		}
		log.Printf("● Control plane %s retired and terminated", d.Name)
	}
	return nil
}

func (p *Provider) terminateInstance(ctx context.Context, instanceID string) error {
	_, err := p.ec2Client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{instanceID}})
	return err
}

// adminKubeconfigFromAny reads admin.conf from the first control plane that
// answers. On a highly available cluster it names the NLB, so any of them
// gives the same kubeconfig, and one machine being down must not lose it.
func adminKubeconfigFromAny(signer ssh.Signer, masters []NodeInfo) (string, error) {
	var errs []error
	for _, m := range sortedMasters(masters) {
		if m.PublicIP == "" {
			continue
		}
		kc, err := fetchAdminKubeconfig(signer, awsSSHUser, m.PublicIP)
		if err == nil {
			return kc, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", m.PublicIP, err))
	}
	if len(errs) == 0 {
		return "", fmt.Errorf("no running master node with a public IP found")
	}
	return "", errors.Join(errs...)
}
