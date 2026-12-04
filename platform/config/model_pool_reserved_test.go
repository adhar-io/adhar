package config

import (
	"strings"
	"testing"

	"adhar-io/adhar/globals"
)

// The models pool's nodes are recognised by their `-models-<n>` machine names
// (providers.WorkerRegistration): a hand-written node group called `models`
// would come up with the pool's taint, and the GPU probe, and no sizing.
func TestTheModelsNodeGroupNameIsReserved(t *testing.T) {
	cfg := validCloudConfig("aws", "ap-southeast-1")
	e := cfg.Environments["dev"]
	e.NodeGroups = []NodeGroupConfig{{Name: globals.ModelNodeGroupName, Count: 1}}
	cfg.Environments["dev"] = e
	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "reserved for the models node pool") || !strings.Contains(err.Error(), "globalSettings.ai.models") {
		t.Errorf("nodeGroups named models: %v", err)
	}
}
