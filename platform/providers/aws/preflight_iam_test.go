package aws

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	provider "adhar-io/adhar/platform/providers"
)

// The first live EKS run passed every EC2 check with an identity that had no
// IAM rights, then failed four seconds into the create (2026-12-10).
func TestEKSPreflightAsksIAMBeforeAnythingIsBuilt(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want provider.CheckStatus
		fix  string
	}{
		"role exists":          {nil, provider.CheckPass, ""},
		"role not created yet": {&iamtypes.NoSuchEntityException{}, provider.CheckPass, ""},
		"no IAM rights": {errors.New("api error AccessDenied: User: arn:aws:iam::0:user/adhar-admin is not authorized to perform: iam:GetRole"),
			provider.CheckFail, "iam:CreateRole"},
		"denied by an SCP": {errors.New("api error AccessDenied: ... with an explicit deny in a service control policy"),
			provider.CheckFail, "management account"},
	} {
		got := eksIAMCheck("adhar-adhar-eks-cluster", func(string) error { return c.err })
		if got.Status != c.want {
			t.Errorf("%s: status %v, want %v (%s)", name, got.Status, c.want, got.Detail)
		}
		if c.fix != "" && !strings.Contains(got.Fix, c.fix) {
			t.Errorf("%s: fix %q does not mention %q", name, got.Fix, c.fix)
		}
	}
}

// And a refusal that preflight cannot foresee must still leave nothing behind:
// the roles come before the VPC, subnets and security group.
func TestManagedEKSCreatesItsRolesBeforeItsNetwork(t *testing.T) {
	src, err := os.ReadFile("managed.go")
	if err != nil {
		t.Fatal(err)
	}
	body := regexp.MustCompile(`(?s)func \(p \*Provider\) createManagedCluster\(.*?\n}\n`).Find(src)
	if body == nil {
		t.Fatal("createManagedCluster not found")
	}
	role := strings.Index(string(body), "p.ensureIAMRole(")
	for _, step := range []string{"p.createVPCForCluster(", "p.createSubnets(", "p.createSecurityGroups("} {
		if at := strings.Index(string(body), step); at < 0 || role < 0 || role > at {
			t.Errorf("createManagedCluster calls %s before it creates the IAM roles", step)
		}
	}
}
