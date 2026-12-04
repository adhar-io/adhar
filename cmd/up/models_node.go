package up

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/cmd/ai"
	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
	pfactory "adhar-io/adhar/platform/providers"
)

// The "Models node" stage of a cloud `adhar up` (globalSettings.ai.models).
//
// The decision — CPU or GPU, which machine, and why — is made in the provider
// preflight (pfactory.PlanModelPool), and lands on this stage's detail the moment
// it is made (trackModelPool), so the operator reads it while the cluster is
// still being built. The stage itself is LAST: a models node is Ready only once
// the CNI is up, and a GPU is advertised only once the NVIDIA device plugin's
// pod runs, both of which happen during the controller-driven stages. Every
// write goes through the tracker or the logger: the live checklist owns the
// terminal (see TestTheAppsBudgetWatchdogNeverWritesToTheTerminalDirectly).

// cloudModelsStage is the "Models node" stage: after every controller-driven one.
const cloudModelsStage = cloudControllerStageBase + ControllerStageCount

// modelsNodeWait bounds how long the stage waits for the node (and its GPU).
const modelsNodeWait = 5 * time.Minute

// modelPoolStageDetail is the stage's text for a decision.
func modelPoolStageDetail(plan pfactory.ModelPoolPlan) string {
	if !plan.Build {
		return plan.Summary
	}
	return fmt.Sprintf("%s · %d node(s)", plan.Summary, plan.Nodes)
}

// trackModelPool puts the decision on the checklist as soon as it is made; a
// decision that fails the preflight fails the stage too. A pool `placement:
// auto` skipped for quota is a WARNING, through the logger (which the
// checklist routes above itself): what was short, that models are off, and
// how to turn them on (pfactory.ModelPoolSkipWarning). envConfig is read after
// the skip turned models off on it, so the key question is asked of the
// posture this bring-up will actually record.
func trackModelPool(tracker *helpers.StageTracker, envConfig *config.ResolvedEnvironmentConfig) func(pfactory.ModelPoolPlan) {
	return func(plan pfactory.ModelPoolPlan) {
		if plan.Skipped {
			logger.Warnf("%s", pfactory.ModelPoolSkipWarning(plan, configFile, externalAIKeyed(envConfig)))
		}
		if tracker == nil {
			return
		}
		tracker.SetDetail(cloudModelsStage, modelPoolStageDetail(plan))
		if plan.Check.Failed() {
			tracker.Fail(cloudModelsStage)
		}
	}
}

// modelPoolSpecFromPlan is the bounds the node autoscaler keeps the pool in:
// exactly the configured size.
func modelPoolSpecFromPlan(plan pfactory.ModelPoolPlan) *v1alpha1.ModelPoolSpec {
	if !plan.Build {
		return nil
	}
	n := int32(plan.Nodes)
	if n < 1 {
		n = 1
	}
	return &v1alpha1.ModelPoolSpec{NodeGroup: globals.ModelNodeGroupName, MinNodes: n, MaxNodes: n}
}

// applyNVIDIADevicePlugin server-side-applies the device plugin DaemonSet.
func applyNVIDIADevicePlugin(ctx context.Context, c client.Client) error {
	dec := yaml.NewYAMLOrJSONDecoder(strings.NewReader(pfactory.NVIDIADevicePluginManifest()), 4096)
	for {
		var obj map[string]interface{}
		if err := dec.Decode(&obj); err != nil {
			if err.Error() == "EOF" {
				return nil
			}
			return fmt.Errorf("decoding the NVIDIA device plugin manifest: %w", err)
		}
		if len(obj) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: obj}
		if err := c.Patch(ctx, u, client.Apply, client.ForceOwnership, client.FieldOwner(v1alpha1.FieldManager)); err != nil {
			return fmt.Errorf("applying %s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
}

// prepareModelPool is what bootstrap does for the pool right after the cluster
// answers: the device plugin, where the cloud gives a GPU pool none.
func prepareModelPool(ctx context.Context, c client.Client, plan pfactory.ModelPoolPlan, providerName, clusterMode string) {
	if !plan.Build || !plan.GPU || !pfactory.NeedsNVIDIADevicePlugin(providerName, clusterMode) {
		return
	}
	actx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := applyNVIDIADevicePlugin(actx, c); err != nil {
		logger.Warnf("Models node: the NVIDIA device plugin was not applied (%v); the GPU will not be schedulable until it runs", err)
	}
}

// modelsNodeState is what the cluster says about the pool.
type modelsNodeState struct {
	ready, gpus int
}

// readModelsNodes counts the pool's Ready nodes and the GPUs they advertise.
func readModelsNodes(ctx context.Context, c client.Client) (modelsNodeState, error) {
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes, client.MatchingLabels{globals.BatchNodePoolLabel: globals.ModelNodePoolValue}); err != nil {
		return modelsNodeState{}, err
	}
	var st modelsNodeState
	for _, n := range nodes.Items {
		ready := false
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready {
			continue
		}
		st.ready++
		if q, ok := n.Status.Allocatable[corev1.ResourceName(globals.GPUResourceName)]; ok {
			st.gpus += int(q.Value())
		}
	}
	return st, nil
}

// modelsNodeVerdict is the stage's result for what was observed: done, and the
// line to leave on it. A GPU plan whose node advertises no GPU is reported, not
// failed — the platform is up and the Model composition serves on CPU until it
// does.
func modelsNodeVerdict(plan pfactory.ModelPoolPlan, st modelsNodeState) (complete bool, detail string) {
	kind := "CPU"
	if plan.GPU {
		kind = "GPU"
	}
	switch {
	case st.ready < plan.Nodes:
		return false, fmt.Sprintf("%s · %d/%d node(s) Ready — %s", kind, st.ready, plan.Nodes, plan.Summary)
	case plan.GPU && st.gpus == 0:
		return false, fmt.Sprintf("GPU · node Ready, %s not advertised yet (nvidia-device-plugin) — %s", globals.GPUResourceName, plan.Summary)
	case plan.GPU:
		return true, fmt.Sprintf("GPU · %d %s on %d node(s) — %s", st.gpus, globals.GPUResourceName, st.ready, plan.Summary)
	default:
		return true, fmt.Sprintf("CPU · %d node(s) Ready — %s", st.ready, plan.Summary)
	}
}

// finishModelsStage activates the stage, waits (bounded) for the pool, and
// finalises it.
func finishModelsStage(ctx context.Context, c client.Client, tracker *helpers.StageTracker, plan pfactory.ModelPoolPlan) {
	if tracker == nil {
		return
	}
	if plan.Skipped {
		tracker.DoneWith(cloudModelsStage, pfactory.SkippedForQuota)
		return
	}
	if !plan.Build {
		tracker.DoneWith(cloudModelsStage, "skipped")
		return
	}
	tracker.Activate(cloudModelsStage)
	deadline := time.Now().Add(modelsNodeWait)
	detail := modelPoolStageDetail(plan)
	for {
		st, err := readModelsNodes(ctx, c)
		if err == nil {
			var complete bool
			complete, detail = modelsNodeVerdict(plan, st)
			tracker.SetDetail(cloudModelsStage, detail)
			if complete {
				tracker.Done(cloudModelsStage)
				return
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			logger.Warnf("Models node: %s (still converging; check `kubectl get nodes -l %s=%s`)",
				detail, globals.BatchNodePoolLabel, globals.ModelNodePoolValue)
			tracker.DoneWith(cloudModelsStage, "pending")
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
}

// envProviderName is the environment's provider type ("" for none).
func envProviderName(envConfig *config.ResolvedEnvironmentConfig) string {
	if envConfig == nil {
		return ""
	}
	if envConfig.ProviderConfig != nil && envConfig.ProviderConfig.Type != "" {
		return envConfig.ProviderConfig.Type
	}
	return envConfig.ResolvedProvider
}

// modelPoolMachineType is the type the pool was built with, which the node
// autoscaler needs when it finds the pool empty (pfactory.KeyModelMachineType).
func modelPoolMachineType(plan pfactory.ModelPoolPlan) string {
	if !plan.Build {
		return ""
	}
	return plan.Machine.Type
}

// externalAIKeyed reports whether this environment's AI will answer from an
// external provider with a key (ai.PlanLLMSeed with the process environment):
// false means the platform AI is unkeyed until `adhar ai key set`.
func externalAIKeyed(envConfig *config.ResolvedEnvironmentConfig) bool {
	if envConfig == nil {
		return false
	}
	mode, _ := pfactory.EnvironmentClusterMode(envConfig)
	plan, err := ai.PlanLLMSeed(aiSettings(nil, envConfig), envConfig.ResolvedProvider, mode, os.Getenv)
	return err == nil && plan.ExternalEnabled && plan.Seed != nil && plan.Seed.Provider != "local" && plan.Seed.APIKey != ""
}
