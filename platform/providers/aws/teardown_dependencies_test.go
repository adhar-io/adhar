/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package aws

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// The EKS teardown of 2026-12-10 deleted the Gateway's classic ELB and, one
// second later, tried to delete its `k8s-elb-*` security group, the subnets and
// the internet gateway. AWS was still releasing the ELB's interfaces, so every
// one was refused with DependencyViolation — and the run printed "Internet
// Gateway and VPC deleted", "All AWS resources … cleaned up" and exited 0.

type fakeENIs struct {
	rounds [][]ec2types.NetworkInterface
	calls  int
}

func (f *fakeENIs) DescribeNetworkInterfaces(_ context.Context, _ *ec2.DescribeNetworkInterfacesInput,
	_ ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error) {
	i := f.calls
	if i >= len(f.rounds) {
		i = len(f.rounds) - 1
	}
	f.calls++
	return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: f.rounds[i]}, nil
}

func elbENI(id string) ec2types.NetworkInterface {
	return ec2types.NetworkInterface{NetworkInterfaceId: aws.String(id),
		Description: aws.String("ELB a85dd3212fc9a43f19123c3e6d5ed674"), RequesterId: aws.String("amazon-elb")}
}

func TestLoadBalancerInterfacesAreRecognised(t *testing.T) {
	cases := []struct {
		name string
		eni  ec2types.NetworkInterface
		want bool
	}{
		{"classic ELB", elbENI("eni-1"), true},
		{"NLB by description", ec2types.NetworkInterface{Description: aws.String("ELB net/k8s-x/abc")}, true},
		{"NLB by type", ec2types.NetworkInterface{InterfaceType: ec2types.NetworkInterfaceTypeNetworkLoadBalancer}, true},
		{"requested by amazon-elb", ec2types.NetworkInterface{RequesterId: aws.String("amazon-elb")}, true},
		{"a node's interface", ec2types.NetworkInterface{Description: aws.String("aws-K8S-i-0abc")}, false},
		{"an EKS control-plane interface", ec2types.NetworkInterface{Description: aws.String("Amazon EKS adhar")}, false},
	}
	for _, c := range cases {
		if got := isLoadBalancerInterface(c.eni); got != c.want {
			t.Errorf("%s: isLoadBalancerInterface = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTeardownWaitsForLoadBalancerInterfacesToBeReleased(t *testing.T) {
	node := ec2types.NetworkInterface{NetworkInterfaceId: aws.String("eni-node"), Description: aws.String("aws-K8S-i-1")}
	f := &fakeENIs{rounds: [][]ec2types.NetworkInterface{
		{elbENI("eni-a"), node}, {elbENI("eni-a"), node}, {node},
	}}
	if left := waitForLoadBalancerInterfaces(context.Background(), f, "vpc-1", time.Minute, time.Millisecond); left != nil {
		t.Fatalf("interfaces were released on the third look, but the wait reported %v", left)
	}
	if f.calls != 3 {
		t.Errorf("the wait looked %d times; it must keep looking until the ELB interface is gone (3)", f.calls)
	}

	stuck := &fakeENIs{rounds: [][]ec2types.NetworkInterface{{elbENI("eni-b")}}}
	left := waitForLoadBalancerInterfaces(context.Background(), stuck, "vpc-1", 0, time.Millisecond)
	if len(left) != 1 || left[0] != "eni-b" {
		t.Errorf("an interface still present at the deadline must be reported, got %v", left)
	}
}

func TestDeletionsRetryOnlyWhileADependencyIsReleased(t *testing.T) {
	noWait := func(int) time.Duration { return 0 }
	dep := errors.New("api error DependencyViolation: resource sg-1 has a dependent object")

	calls := 0
	err := retryOnDependency(context.Background(), 6, noWait, func() error {
		calls++
		if calls < 3 {
			return dep
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Errorf("a refusal that clears must be retried until it succeeds: err=%v calls=%d", err, calls)
	}

	calls = 0
	other := errors.New("api error UnauthorizedOperation")
	if err := retryOnDependency(context.Background(), 6, noWait, func() error { calls++; return other }); !errors.Is(err, other) || calls != 1 {
		t.Errorf("any other error must be returned at once: err=%v calls=%d", err, calls)
	}

	calls = 0
	if err := retryOnDependency(context.Background(), 4, noWait, func() error { calls++; return dep }); !isDependencyViolation(err) || calls != 4 {
		t.Errorf("a dependency that never clears must fail after the attempts: err=%v calls=%d", err, calls)
	}
}

func TestTeardownVerdictNamesWhatSurvives(t *testing.T) {
	if left := teardownLeftovers(nil, nil); len(left) != 0 {
		t.Errorf("nothing left must read as nothing left, got %v", left)
	}
	left := teardownLeftovers([]string{"vpc-1"}, []string{"igw-1"})
	if strings.Join(left, ",") != "VPC vpc-1,internet gateway igw-1" {
		t.Errorf("the verdict must name each survivor, got %v", left)
	}
}

// The two call sites hold *ec2.Client, so their ORDER is pinned from source:
// the wait sits between the load-balancer sweep and the security-group sweep,
// and DeleteCluster reads the leftovers back before it forgets the cluster.
func TestTeardownOrdersTheWaitAndReadsTheVerdictBack(t *testing.T) {
	src, err := os.ReadFile("teardown.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	sweep := body[strings.Index(body, "func (p *Provider) sweepInClusterResources"):]
	lb, wait, sg := strings.Index(sweep, "p.sweepLoadBalancers("), strings.Index(sweep, "waitForLoadBalancerInterfaces("), strings.Index(sweep, "p.sweepCCMSecurityGroups(")
	if lb < 0 || wait < 0 || sg < 0 || !(lb < wait && wait < sg) {
		t.Error("sweepInClusterResources must wait for the load balancers' interfaces between deleting them and deleting their security groups")
	}
	if !strings.Contains(body, "retryOnDependency(ctx, dependencyAttempts, dependencyBackoff, func() error {\n\t\t\t_, err := p.ec2Client.DeleteSecurityGroup(") {
		t.Error("the k8s-elb-* security group deletion must retry on DependencyViolation")
	}

	cl, err := os.ReadFile("provider_cluster.go")
	if err != nil {
		t.Fatal(err)
	}
	c := string(cl)
	del := c[strings.Index(c, "func (p *Provider) DeleteCluster"):]
	del = del[:strings.Index(del, "\n}\n")]
	verdict, forget := strings.Index(del, "teardownLeftovers("), strings.Index(del, "provider.RemoveClusterState(")
	if verdict < 0 || forget < 0 || verdict > forget {
		t.Error("DeleteCluster must read back what is left in AWS before it removes the local state")
	}
	if strings.Contains(del, "have been cleaned up") {
		t.Error("DeleteCluster must not claim everything was cleaned up without reading it back")
	}

	nw, err := os.ReadFile("provider_network.go")
	if err != nil {
		t.Fatal(err)
	}
	n := string(nw)
	vg := n[strings.Index(n, "func (p *Provider) deleteVPCAndGateway"):]
	vg = vg[:strings.Index(vg, "\n}\n")]
	if !strings.Contains(vg, "retryOnDependency(") || !strings.Contains(vg, `failed = append(failed, fmt.Sprintf("internet gateway`) ||
		!strings.Contains(vg, `failed = append(failed, fmt.Sprintf("VPC`) ||
		!strings.Contains(vg, "if len(failed) > 0 {\n\t\treturn fmt.Errorf(") {
		t.Error("deleteVPCAndGateway must retry the gateway detach and return its failures")
	}
}
