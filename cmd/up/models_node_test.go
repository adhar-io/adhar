package up

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	pfactory "adhar-io/adhar/platform/providers"
)

var gpuPlan = pfactory.ModelPoolPlan{Build: true, GPU: true, Nodes: 1,
	Machine: pfactory.ModelMachine{Type: "a2-ultragpu-1g", GPUs: 1},
	Summary: "GPU · a2-ultragpu-1g (1× A100-80GB 80 GiB) — NVIDIA_A100_80GB_GPUS: room for 1 in us-central1"}

// The "Models node" stage is the LAST one: its node is Ready only with the
// CNI, and its GPU advertised only once the device plugin runs — both later
// than every stage before the controller hands over.
func TestTheModelsStageComesAfterTheControllerStages(t *testing.T) {
	stages := cloudStages("adhar", "gcp", "us-central1")
	if cloudModelsStage != len(stages)-1 || stages[cloudModelsStage].Label != "Models node" {
		t.Fatalf("stage[%d] = %q of %d, want the last stage to be \"Models node\"", cloudModelsStage, stages[len(stages)-1].Label, len(stages))
	}
}

func TestTheModelsStageSaysCPUOrGPUAndWhy(t *testing.T) {
	if got := modelPoolStageDetail(gpuPlan); !strings.HasPrefix(got, "GPU · a2-ultragpu-1g") || !strings.Contains(got, "NVIDIA_A100_80GB_GPUS") {
		t.Errorf("detail = %q", got)
	}
	for _, tc := range []struct {
		name     string
		plan     pfactory.ModelPoolPlan
		st       modelsNodeState
		complete bool
		want     string
	}{
		{"GPU advertised", gpuPlan, modelsNodeState{ready: 1, gpus: 1}, true, "GPU · 1 nvidia.com/gpu"},
		{"GPU node Ready, no GPU yet", gpuPlan, modelsNodeState{ready: 1}, false, "not advertised yet"},
		{"not Ready", gpuPlan, modelsNodeState{}, false, "0/1 node(s) Ready"},
		{"CPU Ready", pfactory.ModelPoolPlan{Build: true, Nodes: 1, Summary: "CPU · n2-highmem-8 — no GPU quota"},
			modelsNodeState{ready: 1}, true, "CPU · 1 node(s) Ready"},
	} {
		complete, detail := modelsNodeVerdict(tc.plan, tc.st)
		if complete != tc.complete || !strings.Contains(detail, tc.want) {
			t.Errorf("%s: complete=%v detail=%q, want %v containing %q", tc.name, complete, detail, tc.complete, tc.want)
		}
	}
}

func TestTheAutoscalerKeepsTheModelsPoolAtItsConfiguredSize(t *testing.T) {
	two := gpuPlan
	two.Nodes = 2
	s := modelPoolSpecFromPlan(two)
	if s == nil || s.NodeGroup != globals.ModelNodeGroupName || s.MinNodes != 2 || s.MaxNodes != 2 {
		t.Errorf("model pool spec = %+v", s)
	}
	if modelPoolSpecFromPlan(pfactory.ModelPoolPlan{}) != nil {
		t.Error("an unbuilt pool reached the autoscaler")
	}
}

// The type `adhar up` chose by quota is recorded for the node autoscaler, which
// restores a lost models node at it (pfactory.KeyModelMachineType).
func TestTheClusterSpecRecordsTheModelsPoolType(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	env := &config.ResolvedEnvironmentConfig{Name: "dev", ResolvedProvider: "gcp", ResolvedRegion: "us-central1",
		ProviderConfig: &config.ConfigProviderConfig{Type: "gcp", Region: "us-central1"}}
	if err := ensureClusterSpecConfigMap(context.Background(), c, env, "dev", nil, modelPoolMachineType(gpuPlan)); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace}, cm); err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(cm.Data["providerConfig"]), &m); err != nil {
		t.Fatal(err)
	}
	if m[pfactory.KeyModelMachineType] != "a2-ultragpu-1g" {
		t.Errorf("recorded models type = %v", m[pfactory.KeyModelMachineType])
	}
}

func TestReadModelsNodesCountsReadyNodesAndTheirGPUs(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := func(name string, pool string, ready bool, gpus int64) *corev1.Node {
		st := corev1.ConditionFalse
		if ready {
			st = corev1.ConditionTrue
		}
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{globals.BatchNodePoolLabel: pool}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}},
				Allocatable: corev1.ResourceList{}}}
		if gpus > 0 {
			n.Status.Allocatable[corev1.ResourceName(globals.GPUResourceName)] = *resource.NewQuantity(gpus, resource.DecimalSI)
		}
		return n
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		node("m1", globals.ModelNodePoolValue, true, 1),
		node("m2", globals.ModelNodePoolValue, false, 1),
		node("b1", globals.BatchNodePoolValue, true, 8),
	).Build()
	st, err := readModelsNodes(context.Background(), c)
	if err != nil || st.ready != 1 || st.gpus != 1 {
		t.Errorf("state = %+v (%v), want 1 Ready node with 1 GPU", st, err)
	}
}

// While the checklist runs nothing may write to the terminal directly (the
// render counts the lines it drew). The stage's code speaks through the
// tracker and the logger only.
func TestTheModelsStageNeverWritesToTheTerminalDirectly(t *testing.T) {
	src, err := os.ReadFile("models_node.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"fmt.Print", "fmt.Fprint", "os.Stderr", "os.Stdout", "log.Print"} {
		if strings.Contains(string(src), banned) {
			t.Errorf("models_node.go writes to the terminal directly (%s)", banned)
		}
	}
}
