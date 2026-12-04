package civo

import (
	"strings"
	"testing"

	"github.com/civo/civogo"

	provider "adhar-io/adhar/platform/providers"
)

// Civo publishes no GPU quota: a listed GPU size is UNKNOWN (auto then takes
// the CPU node), an unlisted one unavailable.
func TestCivoGPUQuotaVerdict(t *testing.T) {
	m, _ := provider.ModelMachineFor("civo", "an.g1.l40s.kube.x1")
	if q := civoGPUQuotaVerdict(m, []string{"g4s.kube.large", "an.g1.l40s.kube.x1"}); q.Status != provider.GPUQuotaUnknown {
		t.Errorf("listed: %+v", q)
	}
	if q := civoGPUQuotaVerdict(m, []string{"g4s.kube.large"}); q.Status != provider.GPUQuotaUnavailable {
		t.Errorf("unlisted: %+v", q)
	}
	if q := civoGPUQuotaVerdict(m, nil); q.Status != provider.GPUQuotaUnknown {
		t.Errorf("unread: %+v", q)
	}
	c := &Config{ModelSize: "g4c.kube.large", WorkerSize: "g3.xlarge"}
	if got := c.scaleWorkerSize("models", ""); got != "g4c.kube.large" {
		t.Errorf("an empty models pool scales at %s", got)
	}
}

func TestCivoClusterQuotaShortWithTheModelsNode(t *testing.T) {
	q := &civogo.Quota{CPUCoreLimit: 16, CPUCoreUsage: 0, InstanceCountLimit: 10}
	// 4 + 6 + 6 = 16 fits; the 32-core models node beside them does not.
	if short := quotaShortfall(q, 3, 16, 0, 0); len(short) != 0 {
		t.Fatalf("general cluster: %v", short)
	}
	short := quotaShortfall(q, 4, 48, 0, 0)
	a := civoClusterQuota(short, false)
	if a.Status != provider.GPUQuotaUnavailable || !strings.Contains(a.Detail, "CPU cores: need 48") {
		t.Errorf("short: %+v", a)
	}
	if a := civoClusterQuota(short, true); a.Status != provider.GPUQuotaUnknown {
		t.Errorf("phantom usage must not skip: %+v", a)
	}
	if a := civoClusterQuota(nil, false); a.Status != provider.GPUQuotaAvailable {
		t.Errorf("fits: %+v", a)
	}
}
