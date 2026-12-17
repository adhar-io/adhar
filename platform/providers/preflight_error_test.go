package provider

import (
	"strings"
	"testing"
)

// The 2026-12-17 DigitalOcean run: the panel said "fix the items marked ✖
// above" and the screen the operator copied said nothing about what failed.
func TestPreflightErrorNamesWhatFailedAndHowToFixIt(t *testing.T) {
	checks := []Check{
		{Name: "credentials and API access", Status: CheckPass, Detail: "ok"},
		{Name: "droplet size m-4vcpu-32gb (control plane)", Status: CheckFail,
			Detail: "m-4vcpu-32gb is not available in blr1", Fix: "set controlPlaneMachineType to a size offered in blr1, e.g. m-8vcpu-64gb"},
		{Name: "droplet size g-8vcpu-32gb (workers)", Status: CheckWarn, Detail: "unverified"},
		{Name: "droplet size x (node group batch)", Status: CheckFail, Detail: "x is not offered", Fix: "other fix"},
	}
	err := PreflightError("digitalocean", checks)
	if err == nil {
		t.Fatal("a failed check must produce an error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "droplet size m-4vcpu-32gb (control plane): ") {
		t.Errorf("what failed must lead (the panel truncates the tail):\n%s", msg)
	}
	for _, want := range []string{
		"droplet size m-4vcpu-32gb (control plane): m-4vcpu-32gb is not available in blr1 — preflight failed for the digitalocean provider, nothing was created",
		"(and 1 more failed check(s), marked ✖ above)",
		"\n\n  → set controlPlaneMachineType to a size offered in blr1, e.g. m-8vcpu-64gb",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "unverified") || strings.Contains(msg, "other fix") {
		t.Errorf("only the FIRST failure's detail and fix belong in the error, never a warning:\n%s", msg)
	}
}

func TestPreflightErrorIsNilWhenNothingFailed(t *testing.T) {
	if err := PreflightError("digitalocean", []Check{{Status: CheckPass}, {Status: CheckWarn}}); err != nil {
		t.Errorf("got %v", err)
	}
}

func TestPreflightErrorWithOneFailureClaimsNoOthers(t *testing.T) {
	err := PreflightError("aws", []Check{{Name: "quota", Status: CheckFail, Detail: "d"}})
	if err == nil || strings.Contains(err.Error(), "more failed") || strings.Contains(err.Error(), "→") {
		t.Errorf("got %v", err)
	}
}
