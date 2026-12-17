package up

import (
	"strings"
	"testing"

	provider "adhar-io/adhar/platform/providers"
)

// The failure panel must show WHAT failed preflight and the fix, not point at
// lines the operator may no longer have on screen (DigitalOcean, 2026-12-17).
func TestTheFailurePanelShowsTheFailedPreflightCheckAndItsFix(t *testing.T) {
	err := provider.PreflightError("digitalocean", []provider.Check{{
		Name: "droplet size m-4vcpu-32gb (control plane)", Status: provider.CheckFail,
		Detail: "m-4vcpu-32gb is not available in blr1 (offered in nyc1, nyc3, ams3, sfo3, sgp1, lon1, fra1, tor1, syd1)",
		Fix:    "set controlPlaneMachineType to a size offered in blr1, e.g. m-8vcpu-64gb, g-4vcpu-32gb, m3-4vcpu-32gb",
	}})
	panel := strings.Join(strings.Fields(renderProvisionSummary(0, 1, []string{"prod: " + err.Error()})), " ")
	for _, want := range []string{"m-4vcpu-32gb", "not available in blr1", "controlPlaneMachineType", "m-8vcpu-64gb"} {
		if !strings.Contains(panel, want) {
			t.Errorf("panel lacks %q:\n%s", want, panel)
		}
	}
}
