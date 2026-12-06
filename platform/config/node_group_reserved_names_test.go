package config

import (
	"strings"
	"testing"
)

// A compute-mode machine is named <cluster>-<group>-<n> and the control plane
// <cluster>-cp-<n> (legacy <cluster>-master-<n>), so a node group called `cp`
// or `master` would name its workers exactly like the control plane — and
// discovery would take one for the other.
func TestNodeGroupsCannotTakeTheControlPlanesName(t *testing.T) {
	for _, name := range []string{"cp", "master"} {
		cfg := validCloudConfig("aws", "ap-southeast-1")
		e := cfg.Environments["dev"]
		e.NodeGroups = []NodeGroupConfig{{Name: name, Count: 1}}
		cfg.Environments["dev"] = e
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "names the control plane") {
			t.Errorf("node group %q: want it refused, got %v", name, err)
		}
	}
	cfg := validCloudConfig("aws", "ap-southeast-1")
	e := cfg.Environments["dev"]
	e.NodeGroups = []NodeGroupConfig{{Name: "gpu", Count: 1}}
	cfg.Environments["dev"] = e
	if err := ValidateConfig(cfg); err != nil {
		t.Errorf("an ordinary group must still validate: %v", err)
	}
}
