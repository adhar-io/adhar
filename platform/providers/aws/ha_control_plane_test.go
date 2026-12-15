package aws

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"golang.org/x/crypto/ssh"

	provider "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/types"
)

// fakeELB is an in-memory ELBv2 with the behaviour the API load balancer
// depends on: lookups by name fail with NotFound, a target group a listener
// forwards to is "in use" until its load balancer is deleted, registering a
// registered target is a no-op.
type fakeELB struct {
	mu         sync.Mutex
	n          int
	lbs        []elbv2types.LoadBalancer
	tgs        []elbv2types.TargetGroup
	tgLB       map[string]string // target group -> load balancer its listener is on
	tags       map[string]map[string]string
	listeners  map[string][]elbv2types.Listener
	attrs      map[string][]elbv2types.TargetGroupAttribute
	targets    map[string]map[string]bool // tg -> "ip:port"
	calls      []string
	inUseTimes int // DeleteTargetGroup answers ResourceInUse this many more times

	createLB *elbv2.CreateLoadBalancerInput
	createTG *elbv2.CreateTargetGroupInput
}

func newFakeELB() *fakeELB {
	return &fakeELB{
		tgLB: map[string]string{}, tags: map[string]map[string]string{}, listeners: map[string][]elbv2types.Listener{},
		attrs: map[string][]elbv2types.TargetGroupAttribute{}, targets: map[string]map[string]bool{},
	}
}

func (f *fakeELB) call(s string) { f.calls = append(f.calls, s) }

func (f *fakeELB) addLB(name, vpc string, tags map[string]string) string {
	f.n++
	arn := fmt.Sprintf("arn:lb/%s/%d", name, f.n)
	f.lbs = append(f.lbs, elbv2types.LoadBalancer{
		LoadBalancerArn: aws.String(arn), LoadBalancerName: aws.String(name), VpcId: aws.String(vpc),
		DNSName: aws.String(name + ".elb.example"), State: &elbv2types.LoadBalancerState{Code: elbv2types.LoadBalancerStateEnumActive},
	})
	f.tags[arn] = tags
	return arn
}

func (f *fakeELB) addTG(name string, tags map[string]string) string {
	f.n++
	arn := fmt.Sprintf("arn:tg/%s/%d", name, f.n)
	f.tgs = append(f.tgs, elbv2types.TargetGroup{TargetGroupArn: aws.String(arn), TargetGroupName: aws.String(name)})
	f.tags[arn] = tags
	return arn
}

func elbTagMap(in []elbv2types.Tag) map[string]string {
	out := map[string]string{}
	for _, t := range in {
		out[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return out
}

func (f *fakeELB) DescribeLoadBalancers(_ context.Context, in *elbv2.DescribeLoadBalancersInput, _ ...func(*elbv2.Options)) (*elbv2.DescribeLoadBalancersOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(in.Names) > 0 {
		for _, lb := range f.lbs {
			if aws.ToString(lb.LoadBalancerName) == in.Names[0] {
				return &elbv2.DescribeLoadBalancersOutput{LoadBalancers: []elbv2types.LoadBalancer{lb}}, nil
			}
		}
		return nil, &elbv2types.LoadBalancerNotFoundException{Message: aws.String("not found")}
	}
	if len(in.LoadBalancerArns) > 0 {
		for _, lb := range f.lbs {
			if aws.ToString(lb.LoadBalancerArn) == in.LoadBalancerArns[0] {
				return &elbv2.DescribeLoadBalancersOutput{LoadBalancers: []elbv2types.LoadBalancer{lb}}, nil
			}
		}
		return nil, &elbv2types.LoadBalancerNotFoundException{Message: aws.String("not found")}
	}
	return &elbv2.DescribeLoadBalancersOutput{LoadBalancers: append([]elbv2types.LoadBalancer(nil), f.lbs...)}, nil
}

func (f *fakeELB) CreateLoadBalancer(_ context.Context, in *elbv2.CreateLoadBalancerInput, _ ...func(*elbv2.Options)) (*elbv2.CreateLoadBalancerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("CreateLoadBalancer")
	f.createLB = in
	arn := f.addLB(aws.ToString(in.Name), "vpc-1", elbTagMap(in.Tags))
	lb := f.lbs[len(f.lbs)-1]
	lb.State = &elbv2types.LoadBalancerState{Code: elbv2types.LoadBalancerStateEnumProvisioning}
	_ = arn
	return &elbv2.CreateLoadBalancerOutput{LoadBalancers: []elbv2types.LoadBalancer{lb}}, nil
}

func (f *fakeELB) DeleteLoadBalancer(_ context.Context, in *elbv2.DeleteLoadBalancerInput, _ ...func(*elbv2.Options)) (*elbv2.DeleteLoadBalancerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	arn := aws.ToString(in.LoadBalancerArn)
	f.call("DeleteLoadBalancer " + arn)
	for i, lb := range f.lbs {
		if aws.ToString(lb.LoadBalancerArn) == arn {
			f.lbs = append(f.lbs[:i], f.lbs[i+1:]...)
			delete(f.listeners, arn)
			for tg, l := range f.tgLB {
				if l == arn {
					delete(f.tgLB, tg)
				}
			}
			return &elbv2.DeleteLoadBalancerOutput{}, nil
		}
	}
	return nil, &elbv2types.LoadBalancerNotFoundException{Message: aws.String("not found")}
}

func (f *fakeELB) DescribeTargetGroups(_ context.Context, in *elbv2.DescribeTargetGroupsInput, _ ...func(*elbv2.Options)) (*elbv2.DescribeTargetGroupsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []elbv2types.TargetGroup
	for _, tg := range f.tgs {
		arn := aws.ToString(tg.TargetGroupArn)
		switch {
		case len(in.Names) > 0:
			if aws.ToString(tg.TargetGroupName) != in.Names[0] {
				continue
			}
		case in.LoadBalancerArn != nil:
			if f.tgLB[arn] != aws.ToString(in.LoadBalancerArn) {
				continue
			}
		}
		out = append(out, tg)
	}
	if len(in.Names) > 0 && len(out) == 0 {
		return nil, &elbv2types.TargetGroupNotFoundException{Message: aws.String("not found")}
	}
	return &elbv2.DescribeTargetGroupsOutput{TargetGroups: out}, nil
}

func (f *fakeELB) CreateTargetGroup(_ context.Context, in *elbv2.CreateTargetGroupInput, _ ...func(*elbv2.Options)) (*elbv2.CreateTargetGroupOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("CreateTargetGroup")
	f.createTG = in
	f.addTG(aws.ToString(in.Name), elbTagMap(in.Tags))
	return &elbv2.CreateTargetGroupOutput{TargetGroups: []elbv2types.TargetGroup{f.tgs[len(f.tgs)-1]}}, nil
}

func (f *fakeELB) DeleteTargetGroup(_ context.Context, in *elbv2.DeleteTargetGroupInput, _ ...func(*elbv2.Options)) (*elbv2.DeleteTargetGroupOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	arn := aws.ToString(in.TargetGroupArn)
	f.call("DeleteTargetGroup " + arn)
	if _, held := f.tgLB[arn]; held || f.inUseTimes > 0 {
		if f.inUseTimes > 0 {
			f.inUseTimes--
		}
		return nil, &elbv2types.ResourceInUseException{Message: aws.String("in use by a listener")}
	}
	for i, tg := range f.tgs {
		if aws.ToString(tg.TargetGroupArn) == arn {
			f.tgs = append(f.tgs[:i], f.tgs[i+1:]...)
			return &elbv2.DeleteTargetGroupOutput{}, nil
		}
	}
	return nil, &elbv2types.TargetGroupNotFoundException{Message: aws.String("not found")}
}

func (f *fakeELB) ModifyTargetGroupAttributes(_ context.Context, in *elbv2.ModifyTargetGroupAttributesInput, _ ...func(*elbv2.Options)) (*elbv2.ModifyTargetGroupAttributesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attrs[aws.ToString(in.TargetGroupArn)] = in.Attributes
	return &elbv2.ModifyTargetGroupAttributesOutput{}, nil
}

func (f *fakeELB) DescribeListeners(_ context.Context, in *elbv2.DescribeListenersInput, _ ...func(*elbv2.Options)) (*elbv2.DescribeListenersOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &elbv2.DescribeListenersOutput{Listeners: f.listeners[aws.ToString(in.LoadBalancerArn)]}, nil
}

func (f *fakeELB) CreateListener(_ context.Context, in *elbv2.CreateListenerInput, _ ...func(*elbv2.Options)) (*elbv2.CreateListenerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("CreateListener")
	lb := aws.ToString(in.LoadBalancerArn)
	f.listeners[lb] = append(f.listeners[lb], elbv2types.Listener{Port: in.Port, Protocol: in.Protocol, DefaultActions: in.DefaultActions})
	for _, a := range in.DefaultActions {
		f.tgLB[aws.ToString(a.TargetGroupArn)] = lb
	}
	return &elbv2.CreateListenerOutput{}, nil
}

func (f *fakeELB) RegisterTargets(_ context.Context, in *elbv2.RegisterTargetsInput, _ ...func(*elbv2.Options)) (*elbv2.RegisterTargetsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tg := aws.ToString(in.TargetGroupArn)
	if f.targets[tg] == nil {
		f.targets[tg] = map[string]bool{}
	}
	for _, t := range in.Targets {
		key := fmt.Sprintf("%s:%d", aws.ToString(t.Id), aws.ToInt32(t.Port))
		f.targets[tg][key] = true
		f.call("Register " + key)
	}
	return &elbv2.RegisterTargetsOutput{}, nil
}

func (f *fakeELB) DeregisterTargets(_ context.Context, in *elbv2.DeregisterTargetsInput, _ ...func(*elbv2.Options)) (*elbv2.DeregisterTargetsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tg := aws.ToString(in.TargetGroupArn)
	for _, t := range in.Targets {
		key := fmt.Sprintf("%s:%d", aws.ToString(t.Id), aws.ToInt32(t.Port))
		delete(f.targets[tg], key)
		f.call("Deregister " + key)
	}
	return &elbv2.DeregisterTargetsOutput{}, nil
}

func (f *fakeELB) DescribeTags(_ context.Context, in *elbv2.DescribeTagsInput, _ ...func(*elbv2.Options)) (*elbv2.DescribeTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []elbv2types.TagDescription
	for _, arn := range in.ResourceArns {
		tags, ok := f.tags[arn]
		if !ok {
			return nil, &elbv2types.LoadBalancerNotFoundException{Message: aws.String("not found")}
		}
		d := elbv2types.TagDescription{ResourceArn: aws.String(arn)}
		for k, v := range tags {
			d.Tags = append(d.Tags, elbv2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		out = append(out, d)
	}
	return &elbv2.DescribeTagsOutput{TagDescriptions: out}, nil
}

func fastAPILB(t *testing.T) {
	t.Helper()
	oldPoll, oldTimeout, oldBackoff := apiLBPollInterval, apiLBActiveTimeout, apiTGDeleteBackoff
	apiLBPollInterval, apiLBActiveTimeout, apiTGDeleteBackoff = time.Millisecond, time.Second, time.Millisecond
	t.Cleanup(func() { apiLBPollInterval, apiLBActiveTimeout, apiTGDeleteBackoff = oldPoll, oldTimeout, oldBackoff })
}

func apiTags(cluster string) map[string]string {
	return map[string]string{"Cluster": cluster, apiLBRoleTag: apiLBRoleValue}
}

// ─── Names ──────────────────────────────────────────────────────────────────

func TestAPILoadBalancerNamesAreValidELBv2Names(t *testing.T) {
	t.Parallel()
	valid := regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)
	if got := apiLoadBalancerName("dev"); got != "dev-api" {
		t.Errorf("apiLoadBalancerName(dev) = %q, want dev-api", got)
	}
	if got := apiTargetGroupName("dev"); got != "dev-api-tg" {
		t.Errorf("apiTargetGroupName(dev) = %q, want dev-api-tg", got)
	}
	long1 := "a-very-long-cluster-name-for-production-eu"
	long2 := "a-very-long-cluster-name-for-production-us"
	for _, c := range []string{"dev", long1, long2, "x--", "under_score.dots", "internal-thing", strings.Repeat("z", 64), "exactly-28-characters-long-x"} {
		for _, name := range []string{apiLoadBalancerName(c), apiTargetGroupName(c)} {
			if len(name) > elbv2NameMax {
				t.Errorf("%q: %q is %d characters; ELBv2 allows %d", c, name, len(name), elbv2NameMax)
			}
			if !valid.MatchString(name) || strings.Contains(name, "--") && !strings.Contains(c, "--") {
				t.Errorf("%q: %q is not a valid ELBv2 name", c, name)
			}
			if strings.HasPrefix(name, "internal-") {
				t.Errorf("%q: %q starts with internal-, which ELBv2 refuses", c, name)
			}
		}
		if !strings.HasSuffix(apiLoadBalancerName(c), "-api") || !strings.HasSuffix(apiTargetGroupName(c), "-api-tg") {
			t.Errorf("%q: the API suffix must survive shortening, the teardown finds the resources by it", c)
		}
		if apiLoadBalancerName(c) != apiLoadBalancerName(c) {
			t.Errorf("%q: names must be deterministic", c)
		}
	}
	if apiLoadBalancerName(long1) == apiLoadBalancerName(long2) || apiTargetGroupName(long1) == apiTargetGroupName(long2) {
		t.Error("two long cluster names sharing a prefix must not get the same API load balancer")
	}
	if apiLoadBalancerName("a.b") == apiLoadBalancerName("a-b") {
		t.Error("a sanitised name must not collide with the cluster it was sanitised into")
	}
}

// ─── Create ─────────────────────────────────────────────────────────────────

func TestEnsureAPILoadBalancerBuildsAnInternetFacingNLBWithIPTargets(t *testing.T) {
	fastAPILB(t)
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: f}
	lb, err := p.ensureAPILoadBalancer(context.Background(), "dev", "vpc-1", "subnet-pub", map[string]string{"team": "core"})
	if err != nil {
		t.Fatal(err)
	}
	if lb.DNSName != "dev-api.elb.example" || lb.ARN == "" || lb.TargetGroupARN == "" {
		t.Fatalf("ensure returned %+v", lb)
	}
	in := f.createLB
	if in.Type != elbv2types.LoadBalancerTypeEnumNetwork || in.Scheme != elbv2types.LoadBalancerSchemeEnumInternetFacing {
		t.Errorf("the API load balancer must be an internet-facing NLB, got %s/%s", in.Type, in.Scheme)
	}
	if len(in.Subnets) != 1 || in.Subnets[0] != "subnet-pub" {
		t.Errorf("the NLB must be in the control planes' public subnet, got %v", in.Subnets)
	}
	tags := elbTagMap(in.Tags)
	if tags["Cluster"] != "dev" || tags[apiLBRoleTag] != apiLBRoleValue || tags["team"] != "core" {
		t.Errorf("NLB tags = %v: it needs the cluster's Cluster tag (the teardown matches it), the role, and the spec's tags", tags)
	}
	tg := f.createTG
	if tg.TargetType != elbv2types.TargetTypeEnumIp {
		t.Errorf("target type %s: control planes must be registered by IP (instance targets break the hairpin)", tg.TargetType)
	}
	if tg.Protocol != elbv2types.ProtocolEnumTcp || aws.ToInt32(tg.Port) != 6443 || aws.ToString(tg.VpcId) != "vpc-1" {
		t.Errorf("target group %s:%d in %s, want TCP:6443 in vpc-1", tg.Protocol, aws.ToInt32(tg.Port), aws.ToString(tg.VpcId))
	}
	if tg.HealthCheckProtocol != elbv2types.ProtocolEnumTcp || aws.ToString(tg.HealthCheckPort) != "6443" {
		t.Errorf("health check %s:%s, want TCP:6443", tg.HealthCheckProtocol, aws.ToString(tg.HealthCheckPort))
	}
	if elbTagMap(tg.Tags)["Cluster"] != "dev" || elbTagMap(tg.Tags)[apiLBRoleTag] != apiLBRoleValue {
		t.Error("the target group must carry the Cluster and role tags too")
	}
	attrs := map[string]string{}
	for _, a := range f.attrs[lb.TargetGroupARN] {
		attrs[aws.ToString(a.Key)] = aws.ToString(a.Value)
	}
	if attrs["preserve_client_ip.enabled"] != "false" {
		t.Errorf("client-IP preservation must be off (a control plane reaching itself through the NLB), attributes %v", attrs)
	}
	ls := f.listeners[lb.ARN]
	if len(ls) != 1 || aws.ToInt32(ls[0].Port) != 6443 || ls[0].Protocol != elbv2types.ProtocolEnumTcp ||
		aws.ToString(ls[0].DefaultActions[0].TargetGroupArn) != lb.TargetGroupARN || ls[0].DefaultActions[0].Type != elbv2types.ActionTypeEnumForward {
		t.Errorf("listeners %+v, want one TCP:6443 forwarding to the target group", ls)
	}
}

func TestEnsureAPILoadBalancerAdoptsItsOwnOnARerun(t *testing.T) {
	fastAPILB(t)
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: f}
	first, err := p.ensureAPILoadBalancer(context.Background(), "dev", "vpc-1", "subnet-pub", nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.ensureAPILoadBalancer(context.Background(), "dev", "vpc-1", "subnet-pub", nil)
	if err != nil {
		t.Fatal(err)
	}
	if *first != *second {
		t.Errorf("a re-run returned %+v, first run %+v", second, first)
	}
	count := map[string]int{}
	for _, c := range f.calls {
		count[c]++
	}
	if count["CreateLoadBalancer"] != 1 || count["CreateTargetGroup"] != 1 || count["CreateListener"] != 1 {
		t.Errorf("a re-run must create nothing; calls %v", f.calls)
	}
}

func TestEnsureAPILoadBalancerRefusesOneThatIsNotThisClusters(t *testing.T) {
	fastAPILB(t)
	for _, c := range []struct {
		name string
		seed func(*fakeELB)
	}{
		{"load balancer of another cluster", func(f *fakeELB) { f.addLB("dev-api", "vpc-1", apiTags("other")) }},
		{"load balancer the CCM made", func(f *fakeELB) { f.addLB("dev-api", "vpc-1", map[string]string{"Cluster": "dev"}) }},
		{"target group of another cluster", func(f *fakeELB) { f.addTG("dev-api-tg", apiTags("other")) }},
		{"own load balancer in another VPC", func(f *fakeELB) { f.addLB("dev-api", "vpc-9", apiTags("dev")) }},
	} {
		f := newFakeELB()
		c.seed(f)
		p := &Provider{config: &Config{}, lbAPI: f}
		if _, err := p.ensureAPILoadBalancer(context.Background(), "dev", "vpc-1", "subnet-pub", nil); err == nil {
			t.Errorf("%s: adopted; our control planes would be registered behind it", c.name)
		}
		for _, call := range f.calls {
			if strings.HasPrefix(call, "Register") {
				t.Errorf("%s: registered a target", c.name)
			}
		}
	}
}

func TestEnsureAPILoadBalancerWithoutAClientIsAnError(t *testing.T) {
	t.Parallel()
	p := &Provider{config: &Config{}}
	if _, err := p.ensureAPILoadBalancer(context.Background(), "dev", "vpc-1", "subnet-pub", nil); err == nil {
		t.Error("no ELBv2 client must be an error, not a cluster without its endpoint")
	}
}

// ─── Backends ───────────────────────────────────────────────────────────────

func haMasters() []NodeInfo {
	mk := func(i int, pub, priv string) NodeInfo {
		return NodeInfo{InstanceId: fmt.Sprintf("i-%d", i), Name: fmt.Sprintf("dev-cp-%d", i), PublicIP: pub, PrivateIP: priv,
			AvailabilityZone: "ap-southeast-2a", Role: "master", SubnetID: "subnet-pub"}
	}
	// Out of order, as EC2 lists them.
	return []NodeInfo{mk(2, "3.3.3.3", "10.0.0.12"), mk(0, "1.1.1.1", "10.0.0.10"), mk(1, "2.2.2.2", "10.0.0.11")}
}

func TestHABootstrapRegistersControlPlanesByPrivateIPBehindTheNLB(t *testing.T) {
	t.Parallel()
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: f}
	lb := &apiLoadBalancer{ARN: "arn:lb", DNSName: "dev-api.elb.example", TargetGroupARN: "arn:tg"}
	spec := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 3}}
	b, err := p.haBootstrap(spec, nil, lb, awsSimpleNaming("dev"), haMasters())
	if err != nil {
		t.Fatal(err)
	}
	if b.Endpoint != "dev-api.elb.example" {
		t.Errorf("endpoint %q, want the NLB's DNS name", b.Endpoint)
	}
	var names []string
	for _, m := range b.Machines {
		names = append(names, m.Name)
	}
	if strings.Join(names, ",") != "dev-cp-0,dev-cp-1,dev-cp-2" {
		t.Errorf("machines %v: cp-0 must run kubeadm init, in index order", names)
	}
	if b.Machines[0].NodeName != "dev-cp-0" || b.Machines[0].PrivateIP != "10.0.0.10" {
		t.Errorf("first machine %+v", b.Machines[0])
	}
	if b.Prepare == nil || b.AddBackend == nil {
		t.Fatal("Prepare and AddBackend must be set")
	}
	for _, m := range b.Machines {
		if err := b.AddBackend(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for k := range f.targets["arn:tg"] {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "10.0.0.10:6443,10.0.0.11:6443,10.0.0.12:6443" {
		t.Errorf("registered %v: control planes must be registered by PRIVATE address on 6443", got)
	}
	for _, bad := range []*apiLoadBalancer{nil, {ARN: "arn:lb", DNSName: "d"}, {ARN: "arn:lb", TargetGroupARN: "arn:tg"}} {
		if _, err := p.haBootstrap(spec, nil, bad, awsSimpleNaming("dev"), haMasters()); err == nil {
			t.Errorf("an HA bootstrap with API load balancer %+v must be refused", bad)
		}
	}
}

func TestRegisterAPITargetNeedsAnAddress(t *testing.T) {
	t.Parallel()
	p := &Provider{config: &Config{}, lbAPI: newFakeELB()}
	if err := p.registerAPITarget(context.Background(), "arn:tg", ""); err == nil {
		t.Error("registering a machine with no private address must fail")
	}
}

// ─── Teardown ───────────────────────────────────────────────────────────────

func TestSweepAPILoadBalancerDeletesOnlyThisClustersAndTheLoadBalancerFirst(t *testing.T) {
	fastAPILB(t)
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: f}
	ctx := context.Background()
	if _, err := p.ensureAPILoadBalancer(ctx, "dev", "vpc-1", "subnet-pub", nil); err != nil {
		t.Fatal(err)
	}
	// Another cluster's API load balancer, a CCM load balancer of THIS cluster
	// (sweepELBv2's), and an orphan target group of this cluster from a create
	// that stopped before its listener.
	otherLB := f.addLB("prod-api", "vpc-2", apiTags("prod"))
	otherTG := f.addTG("prod-api-tg", apiTags("prod"))
	ccm := f.addLB("k8s-dev-svc", "vpc-1", map[string]string{"Cluster": "dev"})
	f.calls = nil

	if problems := p.sweepAPILoadBalancer(ctx, "dev"); len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	remaining := map[string]bool{}
	for _, lb := range f.lbs {
		remaining[aws.ToString(lb.LoadBalancerArn)] = true
	}
	for _, tg := range f.tgs {
		remaining[aws.ToString(tg.TargetGroupArn)] = true
	}
	if len(remaining) != 3 || !remaining[otherLB] || !remaining[otherTG] || !remaining[ccm] {
		t.Errorf("left %v; want exactly the other cluster's NLB and target group and the CCM's load balancer", remaining)
	}
	lbAt, tgAt := -1, -1
	for i, c := range f.calls {
		if strings.HasPrefix(c, "DeleteLoadBalancer") && lbAt < 0 {
			lbAt = i
		}
		if strings.HasPrefix(c, "DeleteTargetGroup") && tgAt < 0 {
			tgAt = i
		}
	}
	if lbAt < 0 || tgAt < 0 || tgAt < lbAt {
		t.Errorf("calls %v: the load balancer must be deleted before the target group its listener forwards to", f.calls)
	}
}

func TestSweepAPILoadBalancerFindsAShortenedNameAndRetriesAnInUseTargetGroup(t *testing.T) {
	fastAPILB(t)
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: f}
	cluster := "a-very-long-cluster-name-for-production-eu"
	ctx := context.Background()
	if _, err := p.ensureAPILoadBalancer(ctx, cluster, "vpc-1", "subnet-pub", nil); err != nil {
		t.Fatal(err)
	}
	f.inUseTimes = 2 // AWS still counts it in use for a moment after the NLB is gone
	if problems := p.sweepAPILoadBalancer(ctx, cluster); len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	if len(f.lbs) != 0 || len(f.tgs) != 0 {
		t.Errorf("left %d load balancers and %d target groups", len(f.lbs), len(f.tgs))
	}
}

func TestSweepAPILoadBalancerRemovesAnOrphanTargetGroup(t *testing.T) {
	fastAPILB(t)
	f := newFakeELB()
	// A create that stopped after the target group and before the NLB.
	f.addTG("dev-api-tg", apiTags("dev"))
	f.addTG("prod-api-tg", apiTags("prod"))
	p := &Provider{config: &Config{}, lbAPI: f}
	if problems := p.sweepAPILoadBalancer(context.Background(), "dev"); len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	if len(f.tgs) != 1 || aws.ToString(f.tgs[0].TargetGroupName) != "prod-api-tg" {
		t.Errorf("left %v; want only prod's target group", f.tgs)
	}
}

func TestSweepAPILoadBalancerLeavesAnotherOwnersResourceOfTheSameName(t *testing.T) {
	fastAPILB(t)
	f := newFakeELB()
	// Same names, not ours: one of another cluster's, one the CCM made.
	f.addLB("dev-api", "vpc-1", map[string]string{"Cluster": "dev"})
	f.addTG("dev-api-tg", apiTags("someone-else"))
	p := &Provider{config: &Config{}, lbAPI: f}
	_ = p.sweepAPILoadBalancer(context.Background(), "dev")
	if len(f.lbs) != 1 || len(f.tgs) != 1 {
		t.Errorf("left %d load balancers and %d target groups; a name match alone must never delete", len(f.lbs), len(f.tgs))
	}
}

func TestSweepAPILoadBalancerWithNothingToDeleteIsQuiet(t *testing.T) {
	t.Parallel()
	p := &Provider{config: &Config{}, lbAPI: newFakeELB()}
	if problems := p.sweepAPILoadBalancer(context.Background(), "dev"); len(problems) > 0 {
		t.Errorf("a cluster with no API load balancer (single control plane) reported %v", problems)
	}
	if problems := (&Provider{config: &Config{}}).sweepAPILoadBalancer(context.Background(), "dev"); problems != nil {
		t.Errorf("no client: %v", problems)
	}
}

func TestTeardownRemovesTheAPILoadBalancerBeforeTheNetwork(t *testing.T) {
	t.Parallel()
	sweep := awsMethodSource(t, "teardown.go", "sweepLoadBalancers")
	api, v2 := strings.Index(sweep, "p.sweepAPILoadBalancer(ctx, clusterName)"), strings.Index(sweep, "p.sweepELBv2(")
	if api < 0 || v2 < 0 || api > v2 {
		t.Error("sweepLoadBalancers must delete the API load balancer before sweepELBv2, which deletes target groups first")
	}
	partial := awsMethodSource(t, "provider_cluster.go", "cleanupPartialInfrastructure")
	at, sg := strings.Index(partial, "p.cleanupAPILoadBalancer(ctx, clusterName)"), strings.Index(partial, "p.deleteClusterSecurityGroups(")
	if at < 0 || sg < 0 || at > sg {
		t.Error("a failed create must remove its API load balancer before the security group, subnets and VPC")
	}
	del := awsMethodSource(t, "provider_cluster.go", "DeleteCluster")
	if s, g := strings.Index(del, "sweepInClusterResources("), strings.Index(del, "Step 5/8"); s < 0 || g < 0 || s > g {
		t.Error("DeleteCluster must sweep load balancers before deleting security groups")
	}
}

// ─── Planning ───────────────────────────────────────────────────────────────

func TestSortedMastersFollowsTheIndexNotTheListing(t *testing.T) {
	t.Parallel()
	in := []NodeInfo{{Name: "dev-cp-10"}, {Name: "dev-cp-2"}, {Name: "dev-cp-0"}, {Name: "dev-cp-1"}}
	var got []string
	for _, m := range sortedMasters(in) {
		got = append(got, m.Name)
	}
	if strings.Join(got, ",") != "dev-cp-0,dev-cp-1,dev-cp-2,dev-cp-10" {
		t.Errorf("sorted %v", got)
	}
	legacy := sortedMasters([]NodeInfo{{Name: "old-master-3"}, {Name: "old-master-1"}, {Name: "old-master-2"}})
	if legacy[0].Name != "old-master-1" || legacy[2].Name != "old-master-3" {
		t.Errorf("legacy order %v", legacy)
	}
	if in[0].Name != "dev-cp-10" {
		t.Error("sortedMasters must not reorder its input")
	}
}

func TestMissingControlPlaneNamesFillsGapsAndNeverDuplicates(t *testing.T) {
	t.Parallel()
	n := awsSimpleNaming("dev")
	got := missingControlPlaneNames(n, []NodeInfo{{Name: "dev-cp-0"}, {Name: "dev-cp-2"}}, 5)
	if strings.Join(got, ",") != "dev-cp-1,dev-cp-3,dev-cp-4" {
		t.Errorf("missing %v", got)
	}
	if got := missingControlPlaneNames(n, haMasters(), 3); len(got) != 0 {
		t.Errorf("at the desired count nothing is missing, got %v", got)
	}
	legacy := awsNodeNaming{cluster: "old", legacy: true}
	if got := missingControlPlaneNames(legacy, []NodeInfo{{Name: "old-master-1"}}, 3); strings.Join(got, ",") != "old-master-2,old-master-3" {
		t.Errorf("legacy missing %v", got)
	}
}

func TestPlanControlPlaneRemovalKeepsQuorum(t *testing.T) {
	t.Parallel()
	five := append(haMasters(), NodeInfo{Name: "dev-cp-4", PublicIP: "5.5.5.5"}, NodeInfo{Name: "dev-cp-3", PublicIP: "4.4.4.4"})
	survivor, departing, err := planControlPlaneRemoval(five, 2)
	if err != nil {
		t.Fatal(err)
	}
	if survivor.Name != "dev-cp-0" {
		t.Errorf("survivor %s, want the lowest index", survivor.Name)
	}
	if len(departing) != 2 || departing[0].Name != "dev-cp-4" || departing[1].Name != "dev-cp-3" {
		t.Errorf("departing %v, want cp-4 then cp-3", departing)
	}
	for _, c := range []struct {
		masters []NodeInfo
		remove  int
	}{{haMasters(), 2}, {haMasters(), 1}, {five, 3}, {five, 1}, {haMasters(), 3}} {
		if _, _, err := planControlPlaneRemoval(c.masters, c.remove); err == nil {
			t.Errorf("removing %d of %d must be refused", c.remove, len(c.masters))
		}
	}
}

func TestCheckControlPlaneScale(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		current, desired int
		lb, ok           bool
	}{
		{1, 3, false, false}, // a single control plane has no NLB to grow behind
		{1, 3, true, true},   // a create that stopped after its first control plane
		{3, 5, true, true},
		{3, 5, false, false},
		{5, 3, false, true},
		{5, 3, true, true},
		{3, 4, true, false}, // even
		{3, 1, true, false}, // quorum
		{3, 9, true, false}, // over the maximum
	} {
		err := checkControlPlaneScale(c.current, c.desired, c.lb)
		if (err == nil) != c.ok {
			t.Errorf("%d -> %d (load balancer %v): err %v, want ok=%v", c.current, c.desired, c.lb, err, c.ok)
		}
	}
}

func TestDesiredControlPlanes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		replicas int
		ha       bool
		want     int
	}{{0, false, 0}, {-1, false, 0}, {1, false, 1}, {3, false, 3}, {0, true, 3}, {1, true, 3}, {5, true, 5}} {
		if got := desiredControlPlanes(c.replicas, c.ha); got != c.want {
			t.Errorf("desiredControlPlanes(%d, %v) = %d, want %d", c.replicas, c.ha, got, c.want)
		}
	}
}

func TestControlPlaneUpgradeOrder(t *testing.T) {
	t.Parallel()
	first, others := controlPlaneUpgradeOrder(haMasters())
	if first != "1.1.1.1" || strings.Join(others, ",") != "2.2.2.2,3.3.3.3" {
		t.Errorf("first %s others %v", first, others)
	}
	single, none := controlPlaneUpgradeOrder([]NodeInfo{{Name: "dev-cp-0", PublicIP: "1.1.1.1"}})
	if single != "1.1.1.1" || len(none) != 0 {
		t.Errorf("single control plane: %s %v", single, none)
	}
	ms := haMasters()
	ms[2].PublicIP = ""
	if first, _ := controlPlaneUpgradeOrder(ms); first != "" {
		t.Error("an unreachable control plane must stop the upgrade, not be skipped")
	}
	upgrade := awsMethodSource(t, "provider_addons.go", "UpgradeCluster")
	if !strings.Contains(upgrade, "controlPlaneUpgradeOrder(infrastructure.MasterNodes)") || !strings.Contains(upgrade, "otherMasters...)") {
		t.Error("UpgradeCluster must upgrade every control plane")
	}
}

func TestClusterEndpointIsTheNLBForAnHAControlPlane(t *testing.T) {
	t.Parallel()
	if got := clusterEndpoint("dev-api.elb.example", haMasters()); got != "https://dev-api.elb.example:6443" {
		t.Errorf("HA endpoint %s", got)
	}
	if got := clusterEndpoint("", []NodeInfo{{PublicIP: "1.1.1.1"}}); got != "https://1.1.1.1:6443" {
		t.Errorf("single endpoint %s", got)
	}
	if got := clusterEndpoint("", []NodeInfo{{PrivateIP: "10.0.0.1"}}); got != "https://10.0.0.1:6443" {
		t.Errorf("private endpoint %s", got)
	}
	infra := &ClusterInfrastructure{}
	if infra.apiLoadBalancer() != nil {
		t.Error("an infrastructure with no API load balancer must report none")
	}
	infra.setAPILoadBalancer(&apiLoadBalancer{ARN: "a", DNSName: "d", TargetGroupARN: "t"})
	if lb := infra.apiLoadBalancer(); lb == nil || lb.DNSName != "d" || lb.TargetGroupARN != "t" {
		t.Errorf("round trip %+v", lb)
	}
}

// The single-control-plane path never creates or looks for an NLB.
func TestASingleControlPlaneNeverTouchesTheAPILoadBalancer(t *testing.T) {
	t.Parallel()
	infra := awsMethodSource(t, "provider_cluster.go", "createClusterInfrastructure")
	guard := strings.Index(infra, "if provider.IsHAControlPlane(spec) {")
	ensure := strings.Index(infra, "p.ensureAPILoadBalancer(")
	if guard < 0 || ensure < guard || strings.Count(infra[guard:ensure], "}") != 0 {
		t.Error("createClusterInfrastructure must create the API load balancer only for an HA control plane")
	}
	setup := awsMethodSource(t, "provider_cluster.go", "setupKubernetesCluster")
	if !strings.Contains(setup, "if len(infrastructure.MasterNodes) > 1 {\n\t\treturn p.setupHAKubernetesCluster(") {
		t.Error("setupKubernetesCluster must take the HA path only for more than one control plane")
	}
	get := awsMethodSource(t, "provider_cluster.go", "GetCluster")
	if !strings.Contains(get, "if len(infrastructure.MasterNodes) > 1 {\n\t\tif lb, err := p.findAPILoadBalancer(") {
		t.Error("GetCluster must look for an API load balancer only on a multi-control-plane cluster")
	}
	create := awsMethodSource(t, "provider_cluster.go", "CreateCluster")
	if strings.Contains(create, "not yet supported") || !strings.Contains(create, "provider.ValidateControlPlaneCount(provider.ControlPlaneCount(spec))") {
		t.Error("CreateCluster must validate an HA control-plane count instead of refusing it")
	}
}

// ─── Scaling ────────────────────────────────────────────────────────────────

type haRecorder struct {
	mu    sync.Mutex
	steps []string
}

func (r *haRecorder) add(s string) { r.mu.Lock(); r.steps = append(r.steps, s); r.mu.Unlock() }

func TestRemoveControlPlanesRetiresThenDeregistersThenTerminates(t *testing.T) {
	rec := &haRecorder{}
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: f}
	old := retireControlPlane
	retireControlPlane = func(_ ssh.Signer, _ string, survivorIP, departingIP, node string) error {
		rec.add(fmt.Sprintf("retire %s via %s (%s)", node, survivorIP, departingIP))
		return nil
	}
	t.Cleanup(func() { retireControlPlane = old })
	terminate := func(_ context.Context, id string) error { rec.add("terminate " + id); return nil }

	five := append(haMasters(),
		NodeInfo{InstanceId: "i-3", Name: "dev-cp-3", PublicIP: "4.4.4.4", PrivateIP: "10.0.0.13", AvailabilityZone: "a"},
		NodeInfo{InstanceId: "i-4", Name: "dev-cp-4", PublicIP: "5.5.5.5", PrivateIP: "10.0.0.14", AvailabilityZone: "a"})
	survivor, departing, err := planControlPlaneRemoval(five, 2)
	if err != nil {
		t.Fatal(err)
	}
	lb := &apiLoadBalancer{TargetGroupARN: "arn:tg"}
	if err := p.removeControlPlanes(context.Background(), nil, awsSimpleNaming("dev"), lb, survivor, departing, terminate); err != nil {
		t.Fatal(err)
	}
	var deregs []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "Deregister") {
			deregs = append(deregs, c)
		}
	}
	want := []string{"retire dev-cp-4 via 1.1.1.1 (5.5.5.5)", "terminate i-4", "retire dev-cp-3 via 1.1.1.1 (4.4.4.4)", "terminate i-3"}
	if strings.Join(rec.steps, "|") != strings.Join(want, "|") {
		t.Errorf("steps %v, want %v", rec.steps, want)
	}
	if strings.Join(deregs, ",") != "Deregister 10.0.0.14:6443,Deregister 10.0.0.13:6443" {
		t.Errorf("deregistered %v, want each departing control plane's private address", deregs)
	}

	// A failed retirement stops before the machine is touched.
	rec.steps, f.calls = nil, nil
	retireControlPlane = func(ssh.Signer, string, string, string, string) error { return errors.New("etcd unreachable") }
	if err := p.removeControlPlanes(context.Background(), nil, awsSimpleNaming("dev"), lb, survivor, departing, terminate); err == nil {
		t.Fatal("a failed retirement must fail the scale-down")
	}
	if len(rec.steps) != 0 || len(f.calls) != 0 {
		t.Errorf("after a failed retirement: steps %v, calls %v; the machine must be neither deregistered nor terminated", rec.steps, f.calls)
	}
}

func TestDeregisterHappensAfterRetireAndBeforeTerminate(t *testing.T) {
	order := []string{}
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: &orderedELB{fakeELB: f, order: &order}}
	old := retireControlPlane
	retireControlPlane = func(ssh.Signer, string, string, string, string) error { order = append(order, "retire"); return nil }
	t.Cleanup(func() { retireControlPlane = old })
	survivor, departing, _ := planControlPlaneRemoval(append(haMasters(),
		NodeInfo{InstanceId: "i-3", Name: "dev-cp-3", PublicIP: "4.4.4.4", PrivateIP: "10.0.0.13", AvailabilityZone: "a"},
		NodeInfo{InstanceId: "i-4", Name: "dev-cp-4", PublicIP: "5.5.5.5", PrivateIP: "10.0.0.14", AvailabilityZone: "a"}), 2)
	err := p.removeControlPlanes(context.Background(), nil, awsSimpleNaming("dev"), &apiLoadBalancer{TargetGroupARN: "arn:tg"},
		survivor, departing[:1], func(context.Context, string) error { order = append(order, "terminate"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "retire,deregister,terminate" {
		t.Errorf("order %v", order)
	}
}

type orderedELB struct {
	*fakeELB
	order *[]string
}

func (o *orderedELB) DeregisterTargets(ctx context.Context, in *elbv2.DeregisterTargetsInput, fns ...func(*elbv2.Options)) (*elbv2.DeregisterTargetsOutput, error) {
	*o.order = append(*o.order, "deregister")
	return o.fakeELB.DeregisterTargets(ctx, in, fns...)
}

func TestJoinControlPlanesJoinsThroughThePeerThenRegisters(t *testing.T) {
	rec := &haRecorder{}
	f := newFakeELB()
	p := &Provider{config: &Config{}, lbAPI: f}
	oldWait, oldEnable, oldJoin := waitForControlPlanePrep, enableControlPlaneKubelet, joinAdditionalControlPlane
	t.Cleanup(func() {
		waitForControlPlanePrep, enableControlPlaneKubelet, joinAdditionalControlPlane = oldWait, oldEnable, oldJoin
	})
	waitForControlPlanePrep = func(_ context.Context, _ ssh.Signer, _, ip string, _ time.Duration) error {
		rec.add("prep " + ip)
		return nil
	}
	enableControlPlaneKubelet = func(_ ssh.Signer, m provider.ControlPlaneMachine, id provider.NodeIdentity) error {
		rec.add("kubelet " + m.Name + " " + id.ProviderID)
		return nil
	}
	joinAdditionalControlPlane = func(ctx context.Context, _ ssh.Signer, _ string, via, m provider.ControlPlaneMachine,
		_ map[string]string, addBackend func(context.Context, provider.ControlPlaneMachine) error) error {
		rec.add("join " + m.Name + " via " + via.Name)
		return addBackend(ctx, m)
	}
	created := []NodeInfo{
		{InstanceId: "i-4", Name: "dev-cp-4", PublicIP: "5.5.5.5", PrivateIP: "10.0.0.14", AvailabilityZone: "ap-southeast-2a"},
		{InstanceId: "i-3", Name: "dev-cp-3", PublicIP: "4.4.4.4", PrivateIP: "10.0.0.13", AvailabilityZone: "ap-southeast-2a"},
	}
	via := sortedMasters(haMasters())[0]
	if err := p.joinControlPlanes(context.Background(), nil, awsSimpleNaming("dev"), via, created, nil, &apiLoadBalancer{TargetGroupARN: "arn:tg"}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"prep 4.4.4.4", "kubelet dev-cp-3 aws:///ap-southeast-2a/i-3", "join dev-cp-3 via dev-cp-0",
		"prep 5.5.5.5", "kubelet dev-cp-4 aws:///ap-southeast-2a/i-4", "join dev-cp-4 via dev-cp-0",
	}
	if strings.Join(rec.steps, "|") != strings.Join(want, "|") {
		t.Errorf("steps %v\nwant %v", rec.steps, want)
	}
	var regs []string
	for k := range f.targets["arn:tg"] {
		regs = append(regs, k)
	}
	sort.Strings(regs)
	if strings.Join(regs, ",") != "10.0.0.13:6443,10.0.0.14:6443" {
		t.Errorf("registered %v", regs)
	}
}

func TestScaleControlPlanesWiring(t *testing.T) {
	t.Parallel()
	upd := awsMethodSource(t, "provider_cluster.go", "UpdateCluster")
	if !strings.Contains(upd, "desiredControlPlanes(spec.ControlPlane.Replicas, spec.ControlPlane.HighAvailability)") ||
		!strings.Contains(upd, "if desiredMasterCount > 0 && desiredMasterCount != currentMasterCount {") ||
		!strings.Contains(upd, "p.scaleControlPlanes(ctx, clusterName, infrastructure, spec, desiredMasterCount)") {
		t.Error("UpdateCluster must scale the control plane through scaleControlPlanes, and leave it alone when the spec names no count")
	}
	scale := awsMethodSource(t, "ha_control_plane_ops.go", "scaleControlPlanes")
	check := strings.Index(scale, "checkControlPlaneScale(current, desired, lb != nil && lb.TargetGroupARN != \"\")")
	add := strings.Index(scale, "p.addControlPlanes(")
	plan := strings.Index(scale, "planControlPlaneRemoval(infrastructure.MasterNodes, current-desired)")
	remove := strings.Index(scale, "p.removeControlPlanes(")
	if check < 0 || add < check || plan < check || remove < plan {
		t.Error("scaleControlPlanes must check the change before adding, and plan the removal before removing")
	}
	addSrc := awsMethodSource(t, "ha_control_plane_ops.go", "addControlPlanes")
	if !strings.Contains(addSrc, "missingControlPlaneNames(naming, infrastructure.MasterNodes, desired)") ||
		!strings.Contains(addSrc, "subnetID := peers[0].SubnetID") {
		t.Error("addControlPlanes must create only the missing names, beside their peers")
	}
}

// ─── Kubeconfig ─────────────────────────────────────────────────────────────

func TestAdminKubeconfigFromAnyTriesEveryControlPlane(t *testing.T) {
	old := fetchAdminKubeconfig
	t.Cleanup(func() { fetchAdminKubeconfig = old })
	var tried []string
	fetchAdminKubeconfig = func(_ ssh.Signer, _ string, ip string) (string, error) {
		tried = append(tried, ip)
		if ip == "1.1.1.1" {
			return "", errors.New("connection refused")
		}
		return "apiVersion: v1 # from " + ip, nil
	}
	kc, err := adminKubeconfigFromAny(nil, haMasters())
	if err != nil {
		t.Fatal(err)
	}
	if kc != "apiVersion: v1 # from 2.2.2.2" || strings.Join(tried, ",") != "1.1.1.1,2.2.2.2" {
		t.Errorf("kubeconfig %q after trying %v: one control plane down must not lose the kubeconfig", kc, tried)
	}
	fetchAdminKubeconfig = func(ssh.Signer, string, string) (string, error) { return "", errors.New("down") }
	if _, err := adminKubeconfigFromAny(nil, haMasters()); err == nil {
		t.Error("every control plane failing must be an error")
	}
	if _, err := adminKubeconfigFromAny(nil, []NodeInfo{{Name: "dev-cp-0"}}); err == nil {
		t.Error("no public address must be an error")
	}
	tried = nil
	fetchAdminKubeconfig = func(_ ssh.Signer, _ string, ip string) (string, error) {
		tried = append(tried, ip)
		if ip == "" {
			return "", errors.New("no address")
		}
		return "apiVersion: v1", nil
	}
	if _, err := adminKubeconfigFromAny(nil, []NodeInfo{{Name: "dev-cp-0"}, {Name: "dev-cp-1", PublicIP: "2.2.2.2"}}); err != nil || strings.Join(tried, ",") != "2.2.2.2" {
		t.Errorf("tried %v (err %v): a control plane with no public address must be skipped", tried, err)
	}
}

// ─── Quota and network ──────────────────────────────────────────────────────

func TestQuotaCountsEveryControlPlane(t *testing.T) {
	t.Parallel()
	ha := &types.ClusterSpec{
		ControlPlane: types.ControlPlaneSpec{HighAvailability: true, InstanceType: "m6i.xlarge"},
		NodeGroups:   []types.NodeGroupSpec{{Name: "workers", Replicas: 2, InstanceType: "m6i.xlarge"}},
	}
	if got := plannedNodeCount(ha); got != 5 {
		t.Errorf("plannedNodeCount = %d, want 3 control planes + 2 workers", got)
	}
	if got, want := neededVCPUs(ha), 5*vcpusForInstanceType("m6i.xlarge"); got != want {
		t.Errorf("neededVCPUs = %d, want %d", got, want)
	}
	five := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{Replicas: 5, InstanceType: "m6i.xlarge"}}
	if got := plannedNodeCount(five); got != 5 {
		t.Errorf("plannedNodeCount(5 control planes) = %d", got)
	}
	single := &types.ClusterSpec{ControlPlane: types.ControlPlaneSpec{InstanceType: "m6i.xlarge"},
		NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2, InstanceType: "m6i.xlarge"}}}
	if got := plannedNodeCount(single); got != 3 {
		t.Errorf("single control plane: plannedNodeCount = %d, want 3", got)
	}
}

func TestClusterIngressRulesServeAnHAControlPlane(t *testing.T) {
	t.Parallel()
	rules := clusterIngressRules("sg-1")
	api, intra := false, false
	for _, r := range rules {
		if aws.ToString(r.IpProtocol) == "tcp" && aws.ToInt32(r.FromPort) <= 6443 && aws.ToInt32(r.ToPort) >= 6443 {
			for _, ip := range r.IpRanges {
				if aws.ToString(ip.CidrIp) == "0.0.0.0/0" {
					api = true
				}
			}
		}
		if aws.ToString(r.IpProtocol) == "-1" {
			for _, g := range r.UserIdGroupPairs {
				if aws.ToString(g.GroupId) == "sg-1" {
					intra = true
				}
			}
		}
	}
	if !api {
		t.Error("6443 must be open to the NLB's private addresses and health checks (and clients through it)")
	}
	if !intra {
		t.Error("all traffic between members of the group (etcd 2379-2380, kubelet 10250) must be allowed")
	}
}
