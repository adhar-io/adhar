package azure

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
	platform, ccm := minor(globals.DefaultKubernetesVersion), minor(azureCCMImageTag)
	if ccm > platform || ccm < platform-1 {
		t.Errorf("the cloud-controller-manager is %s against Kubernetes %s; it must be the same minor or one behind", azureCCMImageTag, globals.DefaultKubernetesVersion)
	}
	if !strings.HasPrefix(azureCCMImageRepository, "mcr.microsoft.com/oss/v2/") {
		t.Errorf("Azure CCM images come from %s; releases after v1.34 are published under mcr.microsoft.com/oss/v2 only", azureCCMImageRepository)
	}
}
