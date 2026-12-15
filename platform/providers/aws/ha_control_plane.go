package aws

// Highly available control planes on EC2 (`clusterMode: compute` with
// controlPlaneReplicas 3/5/7, or globalSettings.enableHAMode): N kubeadm
// control planes with stacked etcd behind an internet-facing Network Load
// Balancer that forwards TCP 6443 to them. The kubeadm side — init with the
// NLB as controlPlaneEndpoint, the joins, the ordering against the load
// balancer — is provider.BootstrapHAControlPlane; this file is the AWS half:
// the NLB, its target group and listener, registering a control plane, finding
// all three again on a cluster this machine holds no state for, and deleting
// them on teardown.
//
// Why these choices:
//
//   - TARGET TYPE ip, client-IP preservation OFF. A control plane reaches the
//     API through the NLB too (its kubelet.conf and admin.conf name the
//     endpoint). With instance targets AWS preserves the client IP, and a
//     target the NLB routes back to ITSELF then sees a packet from its own
//     address and drops the reply — the NLB "hairpin" that breaks kubeadm
//     clusters on AWS. ip targets with preservation off see the NLB's own
//     address instead, so a member reaching itself through the endpoint works.
//   - The endpoint is the NLB's DNS NAME. An NLB's addresses are AWS's to
//     change; its name is not.
//   - No security group change is needed: the cluster group already opens 6443
//     to 0.0.0.0/0 (the NLB's private addresses and its health checks are
//     inside that) and every port between members of the group (etcd
//     2379-2380, kubelet 10250). clusterIngressRules is pinned by a test so
//     that stays true.
//   - The NLB sits in the cluster's public subnet, the one the control planes
//     are in. That is one availability zone: the control plane survives the
//     loss of a MACHINE, not of the zone (docs/AWS_PROVIDER.md).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"

	provider "adhar-io/adhar/platform/providers"
)

// apiLoadBalancerAPI is the part of the ELBv2 API the API load balancer
// needs; *elbv2.Client has it, tests substitute a fake.
type apiLoadBalancerAPI interface {
	DescribeLoadBalancers(context.Context, *elbv2.DescribeLoadBalancersInput, ...func(*elbv2.Options)) (*elbv2.DescribeLoadBalancersOutput, error)
	CreateLoadBalancer(context.Context, *elbv2.CreateLoadBalancerInput, ...func(*elbv2.Options)) (*elbv2.CreateLoadBalancerOutput, error)
	DeleteLoadBalancer(context.Context, *elbv2.DeleteLoadBalancerInput, ...func(*elbv2.Options)) (*elbv2.DeleteLoadBalancerOutput, error)
	DescribeTargetGroups(context.Context, *elbv2.DescribeTargetGroupsInput, ...func(*elbv2.Options)) (*elbv2.DescribeTargetGroupsOutput, error)
	CreateTargetGroup(context.Context, *elbv2.CreateTargetGroupInput, ...func(*elbv2.Options)) (*elbv2.CreateTargetGroupOutput, error)
	DeleteTargetGroup(context.Context, *elbv2.DeleteTargetGroupInput, ...func(*elbv2.Options)) (*elbv2.DeleteTargetGroupOutput, error)
	ModifyTargetGroupAttributes(context.Context, *elbv2.ModifyTargetGroupAttributesInput, ...func(*elbv2.Options)) (*elbv2.ModifyTargetGroupAttributesOutput, error)
	DescribeListeners(context.Context, *elbv2.DescribeListenersInput, ...func(*elbv2.Options)) (*elbv2.DescribeListenersOutput, error)
	CreateListener(context.Context, *elbv2.CreateListenerInput, ...func(*elbv2.Options)) (*elbv2.CreateListenerOutput, error)
	RegisterTargets(context.Context, *elbv2.RegisterTargetsInput, ...func(*elbv2.Options)) (*elbv2.RegisterTargetsOutput, error)
	DeregisterTargets(context.Context, *elbv2.DeregisterTargetsInput, ...func(*elbv2.Options)) (*elbv2.DeregisterTargetsOutput, error)
	DescribeTags(context.Context, *elbv2.DescribeTagsInput, ...func(*elbv2.Options)) (*elbv2.DescribeTagsOutput, error)
}

// apiLB returns the ELBv2 API for the API load balancer, or nil when there is
// none (a provider built without credentials).
func (p *Provider) apiLB() apiLoadBalancerAPI {
	if p.lbAPI != nil {
		return p.lbAPI
	}
	if p.elbv2Client == nil {
		return nil
	}
	return p.elbv2Client
}

const (
	// apiLBRoleTag marks the NLB and target group as the cluster's API load
	// balancer (as opposed to one the in-cluster CCM made for a Service).
	apiLBRoleTag   = "adhar.io/role"
	apiLBRoleValue = "api-server"

	apiLBSuffix = "api"
	apiTGSuffix = "api-tg"

	// elbv2NameMax is the longest name ELBv2 accepts for a load balancer or a
	// target group.
	elbv2NameMax = 32
)

// How long to wait for a new NLB to become active, and how often to look.
// Variables so tests need not wait.
var (
	apiLBActiveTimeout = 10 * time.Minute
	apiLBPollInterval  = 15 * time.Second
	// A target group the deleted NLB's listener still held is "in use" for a
	// few seconds after the NLB is gone.
	apiTGDeleteAttempts = 8
	apiTGDeleteBackoff  = 5 * time.Second
)

var elbv2NameUnsafe = regexp.MustCompile(`[^a-zA-Z0-9-]+`)

// apiResourceName is `<cluster>-<suffix>` when that is a valid ELBv2 name, and
// otherwise the cluster name shortened and made unique with a hash of the FULL
// cluster name: `<prefix>-<8 hex>-<suffix>`. The suffix is always kept, so the
// teardown can find the cluster's API resources by it.
func apiResourceName(cluster, suffix string) string {
	base := strings.Trim(elbv2NameUnsafe.ReplaceAllString(cluster, "-"), "-")
	name := base + "-" + suffix
	if len(name) <= elbv2NameMax && base == cluster && base != "" && !strings.HasPrefix(name, "internal-") {
		return name
	}
	sum := sha256.Sum256([]byte(cluster))
	h := hex.EncodeToString(sum[:])[:8]
	keep := elbv2NameMax - len(suffix) - len(h) - 2
	if len(base) > keep {
		base = strings.TrimRight(base[:keep], "-")
	}
	if base == "" || strings.HasPrefix(base, "internal") {
		base = "adhar"
	}
	return base + "-" + h + "-" + suffix
}

func apiLoadBalancerName(cluster string) string { return apiResourceName(cluster, apiLBSuffix) }
func apiTargetGroupName(cluster string) string  { return apiResourceName(cluster, apiTGSuffix) }

// apiLoadBalancer is a cluster's API NLB as the create and scale paths use it.
type apiLoadBalancer struct {
	ARN            string
	DNSName        string
	TargetGroupARN string
}

// apiLBTags are the tags the NLB and its target group carry: the cluster's
// own `Cluster` tag (what every teardown matches), the role, and the spec's.
func apiLBTags(clusterName, name string, extra map[string]string) []elbv2types.Tag {
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tags := []elbv2types.Tag{
		{Key: aws.String("Name"), Value: aws.String(name)},
		{Key: aws.String("Cluster"), Value: aws.String(clusterName)},
		{Key: aws.String(apiLBRoleTag), Value: aws.String(apiLBRoleValue)},
		{Key: aws.String("CreatedBy"), Value: aws.String("Adhar")},
	}
	for _, k := range keys {
		switch k {
		case "Name", "Cluster", apiLBRoleTag:
			continue
		}
		tags = append(tags, elbv2types.Tag{Key: aws.String(k), Value: aws.String(extra[k])})
	}
	return tags
}

// isAPILoadBalancerOf reports whether a resource's tags make it THIS
// cluster's API load balancer (or target group).
func isAPILoadBalancerOf(tags map[string]string, clusterName string) bool {
	return tags["Cluster"] == clusterName && tags[apiLBRoleTag] == apiLBRoleValue
}

// isELBNotFound reports ELBv2's "no such load balancer / target group /
// listener".
func isELBNotFound(err error) bool {
	if err == nil {
		return false
	}
	var lb *elbv2types.LoadBalancerNotFoundException
	var tg *elbv2types.TargetGroupNotFoundException
	var l *elbv2types.ListenerNotFoundException
	return errors.As(err, &lb) || errors.As(err, &tg) || errors.As(err, &l) ||
		strings.Contains(err.Error(), "NotFound")
}

func isELBInUse(err error) bool {
	if err == nil {
		return false
	}
	var inUse *elbv2types.ResourceInUseException
	return errors.As(err, &inUse) || strings.Contains(err.Error(), "ResourceInUse")
}

func (p *Provider) elbv2TagsOf(ctx context.Context, api apiLoadBalancerAPI, arn string) (map[string]string, error) {
	out, err := api.DescribeTags(ctx, &elbv2.DescribeTagsInput{ResourceArns: []string{arn}})
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for _, d := range out.TagDescriptions {
		for _, t := range d.Tags {
			if t.Key != nil {
				tags[*t.Key] = aws.ToString(t.Value)
			}
		}
	}
	return tags, nil
}

// findNamedAPILoadBalancer returns the NLB of the cluster's API name, nil when
// there is none. One of that name that is NOT this cluster's is an error, never
// adopted: a load balancer belonging to someone else must not get our control
// planes registered behind it.
func (p *Provider) findNamedAPILoadBalancer(ctx context.Context, api apiLoadBalancerAPI, clusterName string) (*elbv2types.LoadBalancer, error) {
	name := apiLoadBalancerName(clusterName)
	out, err := api.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{Names: []string{name}})
	if err != nil {
		if isELBNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("looking up API load balancer %s: %w", name, err)
	}
	if len(out.LoadBalancers) == 0 {
		return nil, nil
	}
	lb := out.LoadBalancers[0]
	tags, err := p.elbv2TagsOf(ctx, api, aws.ToString(lb.LoadBalancerArn))
	if err != nil {
		return nil, fmt.Errorf("reading the tags of load balancer %s: %w", name, err)
	}
	if !isAPILoadBalancerOf(tags, clusterName) {
		return nil, fmt.Errorf("a load balancer named %s exists but is not cluster %s's API load balancer (tags %v); refusing to use it", name, clusterName, tags)
	}
	return &lb, nil
}

// findNamedAPITargetGroup is findNamedAPILoadBalancer for the target group.
func (p *Provider) findNamedAPITargetGroup(ctx context.Context, api apiLoadBalancerAPI, clusterName string) (*elbv2types.TargetGroup, error) {
	name := apiTargetGroupName(clusterName)
	out, err := api.DescribeTargetGroups(ctx, &elbv2.DescribeTargetGroupsInput{Names: []string{name}})
	if err != nil {
		if isELBNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("looking up API target group %s: %w", name, err)
	}
	if len(out.TargetGroups) == 0 {
		return nil, nil
	}
	tg := out.TargetGroups[0]
	tags, err := p.elbv2TagsOf(ctx, api, aws.ToString(tg.TargetGroupArn))
	if err != nil {
		return nil, fmt.Errorf("reading the tags of target group %s: %w", name, err)
	}
	if !isAPILoadBalancerOf(tags, clusterName) {
		return nil, fmt.Errorf("a target group named %s exists but is not cluster %s's API target group; refusing to use it", name, clusterName)
	}
	return &tg, nil
}

// findAPILoadBalancer returns the cluster's API load balancer with its target
// group, or nil when the cluster has none (a single control plane).
func (p *Provider) findAPILoadBalancer(ctx context.Context, clusterName string) (*apiLoadBalancer, error) {
	api := p.apiLB()
	if api == nil {
		return nil, nil
	}
	lb, err := p.findNamedAPILoadBalancer(ctx, api, clusterName)
	if err != nil || lb == nil {
		return nil, err
	}
	out := &apiLoadBalancer{ARN: aws.ToString(lb.LoadBalancerArn), DNSName: aws.ToString(lb.DNSName)}
	tg, err := p.findNamedAPITargetGroup(ctx, api, clusterName)
	if err != nil {
		return nil, err
	}
	if tg != nil {
		out.TargetGroupARN = aws.ToString(tg.TargetGroupArn)
	}
	return out, nil
}

// ensureAPILoadBalancer creates — or, on a re-run, adopts — the cluster's API
// NLB in subnetID, its TCP 6443 target group (ip targets, TCP health check on
// 6443, client-IP preservation off) and the TCP 6443 listener, and waits until
// the NLB is active. Every step adopts what exists.
func (p *Provider) ensureAPILoadBalancer(ctx context.Context, clusterName, vpcID, subnetID string, extraTags map[string]string) (*apiLoadBalancer, error) {
	api := p.apiLB()
	if api == nil {
		return nil, fmt.Errorf("no Elastic Load Balancing client: a highly available control plane needs one for its API load balancer")
	}
	lbName, tgName := apiLoadBalancerName(clusterName), apiTargetGroupName(clusterName)

	lb, err := p.findNamedAPILoadBalancer(ctx, api, clusterName)
	if err != nil {
		return nil, err
	}
	if lb != nil && vpcID != "" && aws.ToString(lb.VpcId) != "" && aws.ToString(lb.VpcId) != vpcID {
		return nil, fmt.Errorf("API load balancer %s is in VPC %s, not the cluster's %s", lbName, aws.ToString(lb.VpcId), vpcID)
	}
	if lb == nil {
		log.Printf("⇄ Creating API load balancer %s (NLB, TCP 6443)...\n", lbName)
		out, err := api.CreateLoadBalancer(ctx, &elbv2.CreateLoadBalancerInput{
			Name:          aws.String(lbName),
			Type:          elbv2types.LoadBalancerTypeEnumNetwork,
			Scheme:        elbv2types.LoadBalancerSchemeEnumInternetFacing,
			IpAddressType: elbv2types.IpAddressTypeIpv4,
			Subnets:       []string{subnetID},
			Tags:          apiLBTags(clusterName, lbName, extraTags),
		})
		if err != nil {
			return nil, fmt.Errorf("creating API load balancer %s: %w", lbName, err)
		}
		if len(out.LoadBalancers) == 0 {
			return nil, fmt.Errorf("creating API load balancer %s: AWS returned no load balancer", lbName)
		}
		lb = &out.LoadBalancers[0]
	}

	tg, err := p.findNamedAPITargetGroup(ctx, api, clusterName)
	if err != nil {
		return nil, err
	}
	if tg == nil {
		out, err := api.CreateTargetGroup(ctx, &elbv2.CreateTargetGroupInput{
			Name:                       aws.String(tgName),
			Protocol:                   elbv2types.ProtocolEnumTcp,
			Port:                       aws.Int32(provider.APIServerPort),
			VpcId:                      aws.String(vpcID),
			TargetType:                 elbv2types.TargetTypeEnumIp,
			HealthCheckEnabled:         aws.Bool(true),
			HealthCheckProtocol:        elbv2types.ProtocolEnumTcp,
			HealthCheckPort:            aws.String(strconv.Itoa(provider.APIServerPort)),
			HealthCheckIntervalSeconds: aws.Int32(10),
			HealthyThresholdCount:      aws.Int32(2),
			UnhealthyThresholdCount:    aws.Int32(2),
			Tags:                       apiLBTags(clusterName, tgName, extraTags),
		})
		if err != nil {
			return nil, fmt.Errorf("creating API target group %s: %w", tgName, err)
		}
		if len(out.TargetGroups) == 0 {
			return nil, fmt.Errorf("creating API target group %s: AWS returned no target group", tgName)
		}
		tg = &out.TargetGroups[0]
	}
	if _, err := api.ModifyTargetGroupAttributes(ctx, &elbv2.ModifyTargetGroupAttributesInput{
		TargetGroupArn: tg.TargetGroupArn,
		Attributes:     apiTargetGroupAttributes(),
	}); err != nil {
		return nil, fmt.Errorf("configuring API target group %s: %w", tgName, err)
	}

	listeners, err := api.DescribeListeners(ctx, &elbv2.DescribeListenersInput{LoadBalancerArn: lb.LoadBalancerArn})
	if err != nil && !isELBNotFound(err) {
		return nil, fmt.Errorf("listing the listeners of %s: %w", lbName, err)
	}
	if !hasAPIListener(listeners) {
		if _, err := api.CreateListener(ctx, &elbv2.CreateListenerInput{
			LoadBalancerArn: lb.LoadBalancerArn,
			Protocol:        elbv2types.ProtocolEnumTcp,
			Port:            aws.Int32(provider.APIServerPort),
			DefaultActions: []elbv2types.Action{{
				Type:           elbv2types.ActionTypeEnumForward,
				TargetGroupArn: tg.TargetGroupArn,
			}},
		}); err != nil {
			return nil, fmt.Errorf("creating the 6443 listener of %s: %w", lbName, err)
		}
	}

	dns, err := p.waitAPILoadBalancerActive(ctx, api, aws.ToString(lb.LoadBalancerArn), aws.ToString(lb.DNSName))
	if err != nil {
		return nil, err
	}
	log.Printf("● API load balancer %s: %s\n", lbName, dns)
	return &apiLoadBalancer{ARN: aws.ToString(lb.LoadBalancerArn), DNSName: dns, TargetGroupARN: aws.ToString(tg.TargetGroupArn)}, nil
}

// apiTargetGroupAttributes turns client-IP preservation off (the hairpin, see
// the file comment) and shortens deregistration to 30s, so a retired control
// plane leaves the rotation quickly.
func apiTargetGroupAttributes() []elbv2types.TargetGroupAttribute {
	return []elbv2types.TargetGroupAttribute{
		{Key: aws.String("preserve_client_ip.enabled"), Value: aws.String("false")},
		{Key: aws.String("deregistration_delay.timeout_seconds"), Value: aws.String("30")},
	}
}

func hasAPIListener(out *elbv2.DescribeListenersOutput) bool {
	if out == nil {
		return false
	}
	for _, l := range out.Listeners {
		if aws.ToInt32(l.Port) == provider.APIServerPort {
			return true
		}
	}
	return false
}

// waitAPILoadBalancerActive polls the NLB until it is active and returns its
// DNS name.
func (p *Provider) waitAPILoadBalancerActive(ctx context.Context, api apiLoadBalancerAPI, arn, dns string) (string, error) {
	deadline := time.Now().Add(apiLBActiveTimeout)
	for {
		out, err := api.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{LoadBalancerArns: []string{arn}})
		if err == nil && len(out.LoadBalancers) > 0 {
			lb := out.LoadBalancers[0]
			if d := aws.ToString(lb.DNSName); d != "" {
				dns = d
			}
			if lb.State != nil && lb.State.Code == elbv2types.LoadBalancerStateEnumActive && dns != "" {
				return dns, nil
			}
			if lb.State != nil && lb.State.Code == elbv2types.LoadBalancerStateEnumFailed {
				return "", fmt.Errorf("API load balancer %s failed to provision: %s", arn, aws.ToString(lb.State.Reason))
			}
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("API load balancer %s was not active after %s", arn, apiLBActiveTimeout)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(apiLBPollInterval):
		}
	}
}

// registerAPITarget puts a control plane behind the API load balancer by its
// PRIVATE address. Registering a registered target is a no-op in ELBv2, which
// is what makes provider.HAControlPlaneBootstrap.AddBackend safe to re-run.
func (p *Provider) registerAPITarget(ctx context.Context, targetGroupARN, privateIP string) error {
	if targetGroupARN == "" || privateIP == "" {
		return fmt.Errorf("registering a control plane needs the target group and the machine's private address (got %q, %q)", targetGroupARN, privateIP)
	}
	api := p.apiLB()
	if api == nil {
		return fmt.Errorf("no Elastic Load Balancing client")
	}
	_, err := api.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{
		TargetGroupArn: aws.String(targetGroupARN),
		Targets:        []elbv2types.TargetDescription{{Id: aws.String(privateIP), Port: aws.Int32(provider.APIServerPort)}},
	})
	if err != nil {
		return fmt.Errorf("registering %s with the API load balancer: %w", privateIP, err)
	}
	return nil
}

// deregisterAPITarget takes a retired control plane out of the rotation.
func (p *Provider) deregisterAPITarget(ctx context.Context, targetGroupARN, privateIP string) error {
	api := p.apiLB()
	if api == nil || targetGroupARN == "" || privateIP == "" {
		return nil
	}
	_, err := api.DeregisterTargets(ctx, &elbv2.DeregisterTargetsInput{
		TargetGroupArn: aws.String(targetGroupARN),
		Targets:        []elbv2types.TargetDescription{{Id: aws.String(privateIP), Port: aws.Int32(provider.APIServerPort)}},
	})
	if err != nil && !isELBNotFound(err) {
		return fmt.Errorf("deregistering %s from the API load balancer: %w", privateIP, err)
	}
	return nil
}

// sweepAPILoadBalancer deletes the cluster's API NLB and target group. It needs
// no local state: candidates are found by their deterministic NAME and each is
// confirmed by
// its tags (Cluster=<cluster>, adhar.io/role=api-server) before it is touched,
// so another cluster's load balancer is never deleted. The NLB goes first (its
// listener goes with it), then the target group, which the listener held.
func (p *Provider) sweepAPILoadBalancer(ctx context.Context, clusterName string) []string {
	api := p.apiLB()
	if api == nil {
		return nil
	}
	var problems []string

	lbName, tgName := apiLoadBalancerName(clusterName), apiTargetGroupName(clusterName)
	var lbs []elbv2types.LoadBalancer
	pager := elbv2.NewDescribeLoadBalancersPaginator(api, &elbv2.DescribeLoadBalancersInput{})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return append(problems, fmt.Sprintf("could not list load balancers to find the API load balancer of %s: %v", clusterName, err))
		}
		lbs = append(lbs, page.LoadBalancers...)
	}
	for _, lb := range lbs {
		name := aws.ToString(lb.LoadBalancerName)
		if name != lbName {
			continue
		}
		tags, err := p.elbv2TagsOf(ctx, api, aws.ToString(lb.LoadBalancerArn))
		if err != nil {
			problems = append(problems, fmt.Sprintf("could not read the tags of load balancer %s: %v", name, err))
			continue
		}
		if !isAPILoadBalancerOf(tags, clusterName) {
			continue
		}
		if _, err := api.DeleteLoadBalancer(ctx, &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: lb.LoadBalancerArn}); err != nil && !isELBNotFound(err) {
			problems = append(problems, fmt.Sprintf("failed to delete API load balancer %s: %v", name, err))
			continue
		}
		log.Printf("Deleted API load balancer %s", name)
	}

	// The target group by name, after the NLB: its listener held it. Found by
	// name rather than through the NLB, so one whose NLB never got a listener
	// (a create that stopped half-way) goes too.
	tgARNs := map[string]bool{}
	tgPager := elbv2.NewDescribeTargetGroupsPaginator(api, &elbv2.DescribeTargetGroupsInput{})
	for tgPager.HasMorePages() {
		page, err := tgPager.NextPage(ctx)
		if err != nil {
			problems = append(problems, fmt.Sprintf("could not list target groups to find the API target group of %s: %v", clusterName, err))
			break
		}
		for _, tg := range page.TargetGroups {
			name := aws.ToString(tg.TargetGroupName)
			if name == tgName {
				tgARNs[aws.ToString(tg.TargetGroupArn)] = true
			}
		}
	}
	arns := make([]string, 0, len(tgARNs))
	for arn := range tgARNs {
		arns = append(arns, arn)
	}
	sort.Strings(arns)
	for _, arn := range arns {
		tags, err := p.elbv2TagsOf(ctx, api, arn)
		if err != nil {
			if !isELBNotFound(err) {
				problems = append(problems, fmt.Sprintf("could not read the tags of target group %s: %v", arn, err))
			}
			continue
		}
		if !isAPILoadBalancerOf(tags, clusterName) {
			continue
		}
		if err := deleteTargetGroupWhenFree(ctx, api, arn); err != nil {
			problems = append(problems, fmt.Sprintf("failed to delete API target group %s: %v", arn, err))
			continue
		}
		log.Printf("Deleted API target group %s", arn)
	}
	return problems
}

// deleteTargetGroupWhenFree deletes a target group, retrying while ELBv2 still
// counts it in use by the listener of a load balancer being deleted.
func deleteTargetGroupWhenFree(ctx context.Context, api apiLoadBalancerAPI, arn string) error {
	var err error
	for attempt := 1; attempt <= apiTGDeleteAttempts; attempt++ {
		_, err = api.DeleteTargetGroup(ctx, &elbv2.DeleteTargetGroupInput{TargetGroupArn: aws.String(arn)})
		if err == nil || isELBNotFound(err) {
			return nil
		}
		if !isELBInUse(err) || attempt == apiTGDeleteAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(apiTGDeleteBackoff):
		}
	}
	return err
}

// ─── The control planes themselves ──────────────────────────────────────────

var trailingIndex = regexp.MustCompile(`-(\d+)$`)

// sortedMasters orders control planes by the index in their Name tag (cp-0
// first; a legacy master-1 first), then by name and instance id. EC2 lists
// instances in no particular order, and "the first control plane" — the one an
// upgrade runs `upgrade apply` on, the one a removal acts through — must not
// change from one run to the next.
func sortedMasters(masters []NodeInfo) []NodeInfo {
	out := append([]NodeInfo(nil), masters...)
	idx := func(n NodeInfo) int {
		if m := trailingIndex.FindStringSubmatch(n.Name); m != nil {
			if i, err := strconv.Atoi(m[1]); err == nil {
				return i
			}
		}
		return 1 << 30
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ia, ib := idx(a), idx(b); ia != ib {
			return ia < ib
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.InstanceId < b.InstanceId
	})
	return out
}

// haControlPlaneMachines turns the (sorted) control-plane instances into the
// machines provider.BootstrapHAControlPlane drives, plus each machine's kubelet
// identity (EnableExternalCloudProvider) keyed by machine name.
func haControlPlaneMachines(naming awsNodeNaming, masters []NodeInfo) ([]provider.ControlPlaneMachine, map[string]provider.NodeIdentity, error) {
	machines := make([]provider.ControlPlaneMachine, 0, len(masters))
	ids := map[string]provider.NodeIdentity{}
	for _, m := range sortedMasters(masters) {
		if m.PublicIP == "" {
			return nil, nil, fmt.Errorf("control plane %s (%s) has no public IP", m.Name, m.InstanceId)
		}
		id, nodeName, err := naming.identity(m)
		if err != nil {
			return nil, nil, fmt.Errorf("control plane: %w", err)
		}
		name := m.Name
		if name == "" {
			name = m.InstanceId
		}
		machines = append(machines, provider.ControlPlaneMachine{Name: name, PublicIP: m.PublicIP, PrivateIP: m.PrivateIP, NodeName: nodeName})
		ids[name] = id
	}
	return machines, ids, nil
}

// missingControlPlaneNames are the Name tags of control planes 0..desired-1
// that no existing master carries: what a scale-up creates. Never a name in
// use, so a scale-up cannot build a second cp-0.
func missingControlPlaneNames(naming awsNodeNaming, masters []NodeInfo, desired int) []string {
	have := map[string]bool{}
	for _, m := range masters {
		have[m.Name] = true
	}
	var out []string
	for i := 0; len(out)+len(masters) < desired && i < desired+len(masters); i++ {
		if name := naming.controlPlaneName(i); !have[name] {
			out = append(out, name)
		}
	}
	return out
}

// planControlPlaneRemoval picks which control planes a scale-down retires —
// the highest-indexed — and the one it acts through (the lowest), after the
// quorum check: never more than the cluster can lose at once, never an even
// remainder.
func planControlPlaneRemoval(masters []NodeInfo, count int) (survivor NodeInfo, departing []NodeInfo, err error) {
	if err := provider.ValidateControlPlaneRemoval(len(masters), count); err != nil {
		return NodeInfo{}, nil, err
	}
	sorted := sortedMasters(masters)
	departing = append([]NodeInfo(nil), sorted[len(sorted)-count:]...)
	// Highest index first.
	for i, j := 0, len(departing)-1; i < j; i, j = i+1, j-1 {
		departing[i], departing[j] = departing[j], departing[i]
	}
	return sorted[0], departing, nil
}

// desiredControlPlanes is the control-plane count an UpdateCluster spec asks
// for, or 0 when it says nothing about the control plane.
func desiredControlPlanes(replicas int, ha bool) int {
	if ha && replicas <= 1 {
		return provider.DefaultHAControlPlanes
	}
	if replicas <= 0 {
		return 0
	}
	return replicas
}

// checkControlPlaneScale refuses a control-plane change that cannot be done:
// an invalid target count, a quorum-breaking removal, or growing a cluster
// that has no API load balancer — a single control plane, whose endpoint is
// its own address in every certificate and kubeconfig.
func checkControlPlaneScale(current, desired int, hasAPILoadBalancer bool) error {
	if err := provider.ValidateControlPlaneChange(current, desired); err != nil {
		return err
	}
	if desired > current && !hasAPILoadBalancer {
		return fmt.Errorf("the cluster has a single control plane and no API load balancer: its endpoint is that machine's own "+
			"address, so it cannot grow to %d control planes in place — build a new cluster with controlPlaneReplicas %d", desired, desired)
	}
	return nil
}

// controlPlaneUpgradeOrder is the first control plane's address (it runs
// `kubeadm upgrade apply`) and the others' (`kubeadm upgrade node`, one at a
// time), in index order. A control plane with no public address cannot be
// reached to upgrade it, and an upgrade that silently skipped it would leave
// the control plane at two versions: first is "" then.
func controlPlaneUpgradeOrder(masters []NodeInfo) (first string, others []string) {
	for _, m := range sortedMasters(masters) {
		if m.PublicIP == "" {
			return "", nil
		}
		if first == "" {
			first = m.PublicIP
			continue
		}
		others = append(others, m.PublicIP)
	}
	return first, others
}

// clusterEndpoint is the API URL of a cluster: its API load balancer's when it
// has one, else the first control plane's public (or private) address — what
// it always was for a single control plane.
func clusterEndpoint(apiDNS string, masters []NodeInfo) string {
	if apiDNS != "" {
		return provider.APIEndpointURL(apiDNS)
	}
	if len(masters) > 0 {
		if ip := masters[0].PublicIP; ip != "" {
			return fmt.Sprintf("https://%s:6443", ip)
		}
		if ip := masters[0].PrivateIP; ip != "" {
			return fmt.Sprintf("https://%s:6443", ip)
		}
	}
	return ""
}

// cleanupAPILoadBalancer removes the API load balancer of a create that failed
// part-way, and waits for AWS to release its network interfaces: until they are
// gone the subnet it sat in refuses deletion.
func (p *Provider) cleanupAPILoadBalancer(ctx context.Context, clusterName string) {
	api := p.apiLB()
	if api == nil {
		return
	}
	vpcID := ""
	if lb, err := p.findNamedAPILoadBalancer(ctx, api, clusterName); err == nil && lb != nil {
		vpcID = aws.ToString(lb.VpcId)
	}
	for _, problem := range p.sweepAPILoadBalancer(ctx, clusterName) {
		log.Printf("Warning: %s", problem)
	}
	if vpcID != "" && p.ec2Client != nil {
		if left := waitForLoadBalancerInterfaces(ctx, p.ec2Client, vpcID, elbInterfaceTimeout, elbInterfacePoll); len(left) > 0 {
			log.Printf("Warning: load balancer network interfaces still present in %s: %s", vpcID, strings.Join(left, ", "))
		}
	}
}
