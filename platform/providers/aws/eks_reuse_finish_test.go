package aws

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/eks"

	"adhar-io/adhar/platform/types"
)

// A re-run of `adhar up` reuses the EKS cluster an earlier run left behind,
// and must still give it what creation would have: the first live EKS run
// died waiting for its node group, the re-run reused the cluster in a second,
// and the cluster never got CoreDNS (every pod's DNS timed out, 2026-12-10).
func TestAReusedEKSClusterIsFinishedLikeACreatedOne(t *testing.T) {
	var mu sync.Mutex
	var addons, created []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/node-groups/workers"):
			_, _ = io.WriteString(w, `{"nodegroup":{"nodegroupName":"workers","status":"CREATE_FAILED","scalingConfig":{"desiredSize":2}}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/addons"):
			var in struct {
				AddonName string `json:"addonName"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			addons = append(addons, in.AddonName)
			_, _ = io.WriteString(w, `{"addon":{"addonName":"`+in.AddonName+`","status":"CREATING"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/node-groups"):
			created = append(created, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"unexpected `+r.Method+` `+r.URL.Path+`"}`)
		}
	}))
	defer srv.Close()

	p := &Provider{config: &Config{}, eksClient: eks.New(eks.Options{
		Region: "ap-southeast-2", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
	})}
	spec := &types.ClusterSpec{NodeGroups: []types.NodeGroupSpec{{Name: "workers", Replicas: 2, InstanceType: "r6i.4xlarge"}}}
	spec.Name = "adhar"
	if err := p.finishManagedCluster(context.Background(), spec, "adhar", "arn:aws:iam::0:role/n", "subnet-1", true); err != nil {
		t.Fatalf("finishing a reused cluster whose node group EKS gave up on: %v", err)
	}
	if len(created) != 0 {
		t.Errorf("a reused cluster's existing node group was created again: %v", created)
	}
	got := strings.Join(addons, ",")
	if !strings.Contains(got, "coredns") || !strings.Contains(got, "aws-ebs-csi-driver") {
		t.Errorf("a reused cluster must get CoreDNS and the EBS CSI add-on, got %q", got)
	}

	// And the reuse path calls it: ProvisionEnvironment's reuse branch asks
	// the provider to finish, and the AWS provider finishes as a reuse.
	src, err := os.ReadFile("../provider.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	i := strings.Index(body, "if existing := findExistingCluster(")
	j := strings.Index(body[i:], "return &ProvisionResult{")
	if i < 0 || j < 0 || !strings.Contains(body[i:i+j], "CompleteExistingCluster(ctx, spec, existing)") {
		t.Error("ProvisionEnvironment's reuse branch must call CompleteExistingCluster before returning the existing cluster")
	}
	m, err := os.ReadFile("managed.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(m), "return p.finishManagedCluster(ctx, spec, name, nodeRole, publicSubnet, true)") {
		t.Error("CompleteExistingCluster must finish the cluster as a reuse")
	}
}
