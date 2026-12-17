package aws

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/eks"

	"adhar-io/adhar/platform/types"
)

// A managed EKS create asked for a minor EKS does not offer (the platform
// default ran ahead of it) is refused FIRST, naming the newest it does: EKS
// itself refuses only at CreateCluster, after the IAM roles, the VPC, the
// subnets and the security group exist. The provider here has no IAM or EC2
// client, so reaching them panics.
func TestEKSRefusesAnUnofferedVersionBeforeBuildingAnything(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet && r.URL.Path == "/cluster-versions" {
			_, _ = io.WriteString(w, `{"clusterVersions":[{"clusterVersion":"1.36","status":"standard-support"},{"clusterVersion":"1.37","status":"standard-support"},{"clusterVersion":"1.30","status":"unsupported"}]}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"unexpected"}`)
	}))
	defer srv.Close()
	p := &Provider{config: &Config{Region: "ap-southeast-2"}, eksClient: eks.New(eks.Options{
		Region: "ap-southeast-2", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
	})}

	spec := &types.ClusterSpec{Version: "v1.38.0"}
	spec.Name = "adhar"
	_, err := p.createManagedCluster(t.Context(), spec)
	if err == nil || !strings.Contains(err.Error(), "EKS does not offer Kubernetes 1.38") || !strings.Contains(err.Error(), "1.37") {
		t.Fatalf("got %v; want a refusal naming 1.37", err)
	}
	if len(asked) != 1 {
		t.Errorf("EKS was called %v; only the version list should have been read", asked)
	}

	// An offered minor passes the check (and would go on to build).
	if err := p.checkEKSVersion(t.Context(), "v1.37.0"); err != nil {
		t.Errorf("1.37 refused: %v", err)
	}
}
