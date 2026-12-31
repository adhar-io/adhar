package aws

import (
	"strconv"
	"strings"
	"testing"

	"adhar-io/adhar/globals"
)

// The cloud-controller-manager is versioned with Kubernetes, and the
// version-skew policy allows it to be at most ONE minor behind the API server
// and never ahead. Until 2026-12-31 the pin trailed the platform's v1.38 by
// five or six minors. Guard: the pinned controller stays inside that window of
// globals.DefaultKubernetesVersion.
func TestTheCloudControllerManagerIsWithinSkewOfThePlatformKubernetes(t *testing.T) {
	minor := func(v string) int {
		parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
		if len(parts) < 2 {
			t.Fatalf("%q is not a version", v)
		}
		n, err := strconv.Atoi(parts[1])
		if err != nil {
			t.Fatalf("%q is not a version", v)
		}
		return n
	}
	platform, ccm := minor(globals.DefaultKubernetesVersion), minor(awsCCMImageTag)
	if ccm > platform || ccm < platform-1 {
		t.Errorf("the cloud-controller-manager is %s against Kubernetes %s; it must be the same minor or one behind", awsCCMImageTag, globals.DefaultKubernetesVersion)
	}
	steps := (&Provider{config: &Config{Region: "ap-southeast-1", UseInstanceProfile: true}}).cloudIntegrationSteps("c", "id")
	found := false
	for _, s := range steps {
		if strings.Contains(s.Cmd, "aws-cloud-controller-manager") && strings.Contains(s.Cmd, "image.tag="+awsCCMImageTag) {
			found = true
		}
	}
	if !found {
		t.Errorf("the AWS CCM install does not set image.tag=%s; the chart would run its own older default", awsCCMImageTag)
	}
}
