package down

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A config that does not load must never be announced as a local teardown, and
// the operator must not be asked to confirm a teardown that will fail on the
// same error. On 2026-12-06 a GCP config rejected by a newer validator showed
// "This deletes your local cluster", took "yes", then failed loading.
func TestAnUnloadableConfigIsNeverCalledLocalAndIsRefusedBeforeThePrompt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(path, []byte("globalSettings: [not, a, map]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := buildTeardownPlan(path, "", "")
	if plan.LoadErr == nil {
		t.Fatal("an unloadable config produced no LoadErr; the caller would prompt for a teardown that cannot run")
	}
	if !plan.CloudResources {
		t.Error("an unloadable config was treated as local: the panel would say \"your local cluster\"")
	}
	if strings.Contains(RenderTeardownConfirmation(plan), "local cluster") {
		t.Error("the panel calls an unknown teardown a local cluster")
	}

	// A valid cloud config still loads cleanly and is cloud.
	ok := buildTeardownPlan("../../examples/gcp-config.yaml", "", "")
	if ok.LoadErr != nil || !ok.CloudResources {
		t.Errorf("gcp example: LoadErr=%v cloud=%v", ok.LoadErr, ok.CloudResources)
	}

	// The command refuses before printing the panel.
	src, err := os.ReadFile("down.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	refuse, prompt := strings.Index(s, "if plan.LoadErr != nil"), strings.Index(s, "fmt.Println(RenderTeardownConfirmation(plan))")
	if refuse < 0 || prompt < 0 || refuse > prompt {
		t.Error("down.go does not refuse an unloadable config before showing the confirmation")
	}
}
