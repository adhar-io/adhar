package workflow

import "testing"

// adhar-steps/durable-run runs `adhar workflow submit --engine temporal --from
// durable/NAME --parameters-json=… -n … --wait --timeout=… -o json`
// (docs/design/0029 §7.10). Its command line is the CLI's: a flag the catalogue
// step passes and the CLI lacks fails every run of every workflow that uses the
// step, with a usage error in a pod log. TestPlatformStepsDurableRunRunsTheCLIContract
// (platform/controllers/adharplatform) pins the template side.
func TestSubmitAcceptsTheDurableRunStepsFlags(t *testing.T) {
	for _, f := range []string{"engine", "from", "parameters-json", "wait", "timeout"} {
		if submitCmd.Flags().Lookup(f) == nil {
			t.Errorf("adhar workflow submit lacks --%s, which adhar-steps/durable-run passes", f)
		}
	}
	for _, f := range []string{"namespace", "output"} {
		if submitCmd.InheritedFlags().Lookup(f) == nil {
			t.Errorf("adhar workflow submit does not inherit --%s, which adhar-steps/durable-run passes", f)
		}
	}
	// --from durable/NAME alone selects the Temporal engine, so a step (or a
	// person) that leaves --engine out still reaches the durable path.
	prevFrom, prevEngine := submitFrom, engineFlag
	submitFrom, engineFlag = "durable/order-flow", ""
	defer func() { submitFrom, engineFlag = prevFrom, prevEngine }()
	eng, err := engineOf(submitCmd, nil)
	if err != nil || eng != engineTemporal {
		t.Errorf("submit --from durable/order-flow resolves to %q (%v), want the Temporal engine", eng, err)
	}
}
