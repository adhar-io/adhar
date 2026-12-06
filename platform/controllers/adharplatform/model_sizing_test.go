package adharplatform

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"adhar-io/adhar/platform/models"
)

// What the first live bring-up of self-hosted models (GCP, 2026-12-05) taught
// about how a model is sized and run on its node. Each test names the failure
// it prevents.

// The planner packs the catalog with models.HostRequests; the scheduler sees
// what the composition renders. If the two disagree the planner builds a node
// the default model stays Pending on — which is what happened: the catalog
// asked 9 CPU of a node offering 7.5 and qwen4 sat Pending for 13 hours.
func TestHostRequestDefaultsMatchTheComposition(t *testing.T) {
	check := func(label string, s models.Spec, cluster []map[string]any, vllm bool) {
		t.Helper()
		xr := mdXRs(t, []models.Spec{models.Builtin()[0], s}, models.DefaultModel)[s.Name]
		if s.Name == models.DefaultModel {
			xr = mdXRs(t, []models.Spec{s}, models.DefaultModel)[s.Name]
		}
		srv := mdContainer(t, mdRender(t, xr, cluster, nil), "server")
		want := models.HostRequests(s, vllm)
		gotCPU := resource.MustParse(fmt.Sprint(dig(srv, "resources", "requests", "cpu")))
		gotMem := resource.MustParse(fmt.Sprint(dig(srv, "resources", "requests", "memory")))
		if gotCPU.MilliValue() != want.CPUMilli || gotMem.Value() != want.MemoryBytes {
			t.Errorf("%s: the composition requests %s CPU / %s, models.HostRequests says %dm / %d bytes",
				label, gotCPU.String(), gotMem.String(), want.CPUMilli, want.MemoryBytes)
		}
	}
	// Every built-in, on the node it lands on.
	for _, s := range models.Builtin() {
		check(s.Name+" on CPU", s, mdCPU, false)
		check(s.Name+" on GPU", s, mdGPU, models.RunsOnVLLMOnGPUNode(s))
	}
	// A model that states no resources: the composition's own defaults.
	bare := models.Builtin()[1]
	bare.Name, bare.ServedNames, bare.Resources = "bare", []string{"local/bare"}, nil
	check("bare on CPU (llama.cpp default)", bare, mdCPU, false)
	bare.MinMemory = ""
	check("bare without minMemory on CPU", bare, mdCPU, false)
	bare.Engine = models.EngineAuto
	if !models.RunsOnVLLMOnGPUNode(bare) {
		t.Error("an auto model with a Hugging Face source takes vLLM on a GPU node")
	}
	check("bare on GPU (vLLM default)", bare, mdGPU, models.RunsOnVLLMOnGPUNode(bare))
	if models.RunsOnVLLMOnGPUNode(models.Builtin()[1]) {
		t.Error("fast is pinned to llama.cpp: it never takes the pool's GPU")
	}
}

// llama.cpp's host-RAM prompt cache defaults to 8 GiB on top of the weights and
// the KV cache. model-fast (limit 8Gi) filled it, the kernel evicted the
// mmapped weights, and the model answered at 0.24 tokens/s on an idle node.
func TestLlamaCppPromptCacheIsBounded(t *testing.T) {
	for name, want := range map[string]string{"qwen4": "--cache-ram 1024", "fast": "--cache-ram 1024", "embedding": "--cache-ram 0"} {
		args := mdArgs(mdContainer(t, mdRender(t, mdXR(t, name), mdCPU, nil), "server"))
		if !strings.Contains(args, want) {
			t.Errorf("%s on llama.cpp: args %q lack %q", name, args, want)
		}
		// The composition's own value must be the bound, not only an
		// engineArgs copy on a built-in: a custom model has none.
		s, _ := models.Lookup(name)
		s.EngineArgs = nil
		s.Name, s.ServedNames = "custom-"+name, []string{"local/custom-" + name}
		xr := mdXRs(t, []models.Spec{models.Builtin()[0], s}, models.DefaultModel)[s.Name]
		if args := mdArgs(mdContainer(t, mdRender(t, xr, mdCPU, nil), "server")); !strings.Contains(args, want) {
			t.Errorf("a %s-like model without engineArgs: args %q lack %q", name, args, want)
		}
	}
}

// fast answers k8sgpt, query rewrite and rerank. Thinking, it spent every
// k8sgpt request's whole max_tokens (2048) reasoning — 4.5 minutes each, an
// empty answer, and no k8sgpt Result in the first hour.
func TestTheFastModelDoesNotThink(t *testing.T) {
	args := mdArgs(mdContainer(t, mdRender(t, mdXR(t, "fast"), mdCPU, nil), "server"))
	if !strings.Contains(args, "--reasoning off") {
		t.Errorf("fast must run with thinking off; args %q", args)
	}
	if strings.Contains(mdArgs(mdContainer(t, mdRender(t, mdXR(t, "qwen4"), mdCPU, nil), "server")), "--reasoning off") {
		t.Error("the default model keeps its reasoning: adhar-ai's agent loop relies on it")
	}
}

// llama.cpp takes every physical core by default, and a catalog's models share
// one node: three servers × 4 threads on a 4-core n2-highmem-8 spun against
// each other (node 106% CPU) and a k8sgpt explanation went from 13 s to 345 s
// (GCP, 2026-12-06). The composition runs ceil(CPU request) threads, so the
// threads the planner packed are the threads that run.
func TestLlamaCppThreadsFollowTheCPURequest(t *testing.T) {
	threadArgs := func(args []string) []string {
		var out []string
		for i, a := range args {
			if (a == "--threads" || a == "--threads-batch") && i+1 < len(args) {
				out = append(out, args[i+1])
			}
		}
		return out
	}
	ceilCPU := func(s models.Spec) string {
		q := resource.MustParse(s.Resources.Requests.CPU)
		return fmt.Sprint((q.MilliValue() + 999) / 1000)
	}
	// Built-ins: every --threads (the composition's and any the XR carries)
	// is ceil(request).
	for _, s := range models.Builtin() {
		got := threadArgs(toStrings(mdContainer(t, mdRender(t, mdXR(t, s.Name), mdCPU, nil), "server")["args"]))
		if len(got) < 2 {
			t.Errorf("%s on llama.cpp: no --threads/--threads-batch; args %v", s.Name, got)
		}
		for _, v := range got {
			if v != ceilCPU(s) {
				t.Errorf("%s: --threads %s, but it requests %s CPU (want %s)", s.Name, v, s.Resources.Requests.CPU, ceilCPU(s))
			}
		}
	}
	// The composition alone, for a model that carries no engineArgs.
	for req, want := range map[string]string{"500m": "1", "1": "1", "1500m": "2", "1.5": "2", "2.0": "2", "3": "3", "": "2"} {
		s := models.Builtin()[1]
		s.Name, s.ServedNames, s.EngineArgs = "custom", []string{"local/custom"}, nil
		s.Resources = &models.Resources{Requests: &models.ResourceList{CPU: req, Memory: "6Gi"}}
		xr := mdXRs(t, []models.Spec{models.Builtin()[0], s}, models.DefaultModel)["custom"]
		got := threadArgs(toStrings(mdContainer(t, mdRender(t, xr, mdCPU, nil), "server")["args"]))
		if strings.Join(got, ",") != want+","+want {
			t.Errorf("cpu request %q: --threads/--threads-batch %v, want %s", req, got, want)
		}
	}
	// On GPUs the threads are not the composition's business.
	s := models.Builtin()[1]
	s.Name, s.ServedNames, s.EngineArgs, s.GPUs = "gpu-llama", []string{"local/gpu-llama"}, nil, models.IntPtr(1)
	xr := mdXRs(t, []models.Spec{models.Builtin()[0], s}, models.DefaultModel)["gpu-llama"]
	if got := threadArgs(toStrings(mdContainer(t, mdRender(t, xr, mdGPU, nil), "server")["args"])); len(got) > 0 {
		t.Errorf("a llama.cpp model on GPUs must not be pinned to CPU threads: %v", got)
	}
}
