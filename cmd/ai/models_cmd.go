/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/modelcheck"
	"adhar-io/adhar/platform/models"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// The platform's own models are Model XRs (platform.adhar.io, Lane A's XRD),
// composed into a serving Deployment and Service model-<name>:8000. The
// platform's catalog comes from globalSettings.ai.models (config.yaml →
// `adhar up` → ai/adhar-models, synced by Argo CD); these commands list every
// Model and add or remove ONE more — a team's model in its own namespace, or
// an extra platform model — the way `adhar bucket create` adds a Bucket.

var modelGVR = schema.GroupVersionResource{Group: "platform.adhar.io", Version: "v1alpha1", Resource: "models"}

var (
	modelsAvailable bool
	modelsRoutes    bool

	addHF           string
	addRevision     string
	addGGUF         string
	addGGUFRepo     string
	addGGUFRevision string
	addTask         string
	addServedNames  []string
	addEngine       string
	addGPUs         int
	addContext      int
	addDryRun       bool
	addSkipCheck    bool
)

var modelsListCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List the models the platform serves, and the external one",
	Long: `List every Model the platform serves: its served names (what --model takes),
engine, node, readiness and endpoint — plus the external provider's model when
globalSettings.ai.external is on.

  --available  every built-in model and preset, with licence and memory needs
  --routes     how the AI gateway routes a model name`,
	RunE:         runModelsList,
	SilenceUsage: true,
}

var modelsAddCmd = &cobra.Command{
	Use:   "add <name>",
	Short: "Serve one more model (any open model on Hugging Face)",
	Long: `Create a Model: a built-in or preset by name, or any open model on Hugging Face.

Before anything is created the model is checked against Hugging Face's public
metadata: the repository and the pinned revision exist, its licence, whether it
is gated (a gated model needs a token: export ADHAR_HF_TOKEN and run
` + "`adhar ai key set --provider huggingface`" + `), and how much memory its weights
need against the models-pool nodes. The revision is pinned to a commit: the
current one when --revision is not given.

A model added here lives in the cluster. To make a PLATFORM model part of the
platform's declared configuration, add it to globalSettings.ai.models.catalog
in config.yaml and re-run ` + "`adhar up -f config.yaml`" + ` — the catalog is what a
rebuilt platform serves.`,
	Example: `  adhar ai models add llama                                   # a preset
  adhar ai models add coder --hf Qwen/Qwen3-Coder-30B-A3B-Instruct \
      --gguf Qwen3-Coder-30B-A3B-Instruct-Q4_K_M.gguf --gguf-repo unsloth/Qwen3-Coder-30B-A3B-Instruct-GGUF
  adhar ai models add search --hf BAAI/bge-m3 --task embedding --served-name local/bge
  adhar ai models add coder --hf <repo> --dry-run              # print the Model, create nothing`,
	Args:         cobra.ExactArgs(1),
	RunE:         runModelsAdd,
	SilenceUsage: true,
}

var modelsRemoveCmd = &cobra.Command{
	Use:          "remove <name>",
	Aliases:      []string{"rm", "delete"},
	Short:        "Stop serving a model added with `adhar ai models add`",
	Args:         cobra.ExactArgs(1),
	RunE:         runModelsRemove,
	SilenceUsage: true,
}

func init() {
	modelsCmd.Flags().BoolVar(&modelsAvailable, "available", false, "List every built-in model and preset instead")
	modelsCmd.Flags().BoolVar(&modelsRoutes, "routes", false, "Show the gateway's routing table instead")
	modelsListCmd.Flags().BoolVar(&modelsAvailable, "available", false, "List every built-in model and preset instead")
	modelsListCmd.Flags().BoolVar(&modelsRoutes, "routes", false, "Show the gateway's routing table instead")

	f := modelsAddCmd.Flags()
	f.StringVar(&addHF, "hf", "", "Hugging Face repository vLLM serves (GPU), <owner>/<repo>")
	f.StringVar(&addRevision, "revision", "", "Commit SHA of --hf (default: its current commit, pinned)")
	f.StringVar(&addGGUF, "gguf", "", "GGUF file llama.cpp serves (CPU); the first shard of a split model")
	f.StringVar(&addGGUFRepo, "gguf-repo", "", "Repository holding --gguf (default: --hf)")
	f.StringVar(&addGGUFRevision, "gguf-revision", "", "Commit SHA of --gguf-repo (default: its current commit)")
	f.StringVar(&addTask, "task", models.TaskChat, "chat | embedding | rerank")
	f.StringSliceVar(&addServedNames, "served-name", nil, "Name the gateway routes to it (local/*; default local/<name>; repeatable)")
	f.StringVar(&addEngine, "engine", models.EngineAuto, "auto | vllm | llamacpp")
	f.IntVar(&addGPUs, "gpus", 0, "GPUs per replica (vLLM tensor parallelism; 0 = the default)")
	f.IntVar(&addContext, "context-length", 0, "Context length (0 = the engine's default)")
	f.BoolVar(&addDryRun, "dry-run", false, "Print the Model and create nothing")
	f.BoolVar(&addSkipCheck, "skip-check", false, "Do not check the model against Hugging Face (air-gapped mirrors)")

	modelsCmd.AddCommand(modelsListCmd, modelsAddCmd, modelsRemoveCmd)
}

// ---------------------------------------------------------------------------
// list
// ---------------------------------------------------------------------------

// modelRow is one served model as the list shows it.
type modelRow struct {
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Served    []string `json:"servedNames"`
	Engine    string   `json:"engine"`
	Node      string   `json:"node"`
	Status    string   `json:"status"`
	Waiting   string   `json:"waitingOn,omitempty"`
	Endpoint  string   `json:"endpoint"`
	License   string   `json:"license,omitempty"`
	External  bool     `json:"external,omitempty"`
}

// modelRows reads Model XRs into rows, sorted by namespace then name.
func modelRows(items []unstructured.Unstructured) []modelRow {
	var rows []modelRow
	for i := range items {
		it := &items[i]
		r := modelRow{Name: it.GetName(), Namespace: it.GetNamespace()}
		served, _, _ := unstructured.NestedStringSlice(it.Object, "spec", "parameters", "servedNames")
		r.Served = served
		r.Engine, _, _ = unstructured.NestedString(it.Object, "status", "engine")
		if r.Engine == "" {
			r.Engine, _, _ = unstructured.NestedString(it.Object, "spec", "parameters", "engine")
		}
		r.Node, _, _ = unstructured.NestedString(it.Object, "status", "node")
		r.Endpoint, _, _ = unstructured.NestedString(it.Object, "status", "endpoint")
		if r.Endpoint == "" {
			// The Service the composition creates; the short in-cluster form,
			// because the table has a terminal's width to share.
			r.Endpoint = fmt.Sprintf("http://model-%s.%s:8000/v1", r.Name, r.Namespace)
		}
		r.License, _, _ = unstructured.NestedString(it.Object, "spec", "parameters", "license")
		r.Status = xrState(it)
		r.Waiting = helpers.XRWaitingOn(it)
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].Name < rows[j].Name
	})
	return rows
}

// xrState is Ready / Pending / Refused, as words (the table colours them).
func xrState(obj *unstructured.Unstructured) string {
	if s, _, _, _ := helpers.XRCondition(obj, "Synced"); s == "False" {
		return "Refused"
	}
	if s, _, _, _ := helpers.XRCondition(obj, "Ready"); s == "True" {
		return "Ready"
	}
	return "Pending"
}

// externalRow is the external provider's model, when the platform uses one.
func externalRow(cfg *llmConfig) (modelRow, bool) {
	if cfg == nil || !cfg.SecretPresent || cfg.Model == "" || strings.HasPrefix(cfg.Model, "local/") {
		return modelRow{}, false
	}
	if cfg.Posture && !cfg.ExternalEnabled {
		return modelRow{}, false
	}
	status := "Ready"
	if !cfg.Keyed {
		status = "Pending"
	}
	return modelRow{
		Name: "external", Served: []string{cfg.Model}, Engine: orDash(cfg.Provider), Node: "—",
		Status: status, Endpoint: orDefault(cfg.Endpoint, "provider default"), External: true,
		Waiting: map[bool]string{true: "", false: "no key — run `adhar ai key set`"}[cfg.Keyed],
	}, true
}

// renderModelRows is the table `adhar ai models list` prints, fitted to
// budget display cells (0 = the terminal's width).
func renderModelRows(rows []modelRow, budget int) string {
	t := helpers.NewTable("MODEL", "SERVED AS", "ENGINE", "NODE", "STATUS", "ENDPOINT")
	if budget > 0 {
		t.WithBudget(budget)
	}
	for _, r := range rows {
		name := r.Name
		if r.Namespace != "" && r.Namespace != "adhar-system" {
			name = r.Namespace + "/" + r.Name
		}
		status := renderModelState(r.Status)
		if r.Waiting != "" && r.Status != "Ready" {
			status += " · " + r.Waiting
		}
		t.Row(name, strings.Join(r.Served, ", "), orDash(r.Engine), orDash(r.Node), status, r.Endpoint)
	}
	return t.Render()
}

func renderModelState(s string) string {
	switch s {
	case "Ready":
		return helpers.StateReady("Ready")
	case "Refused":
		return helpers.StateFailed("Refused")
	}
	return helpers.StatePending("Pending")
}

func (p *platform) listModels(ctx context.Context) ([]unstructured.Unstructured, error) {
	l, err := p.dyn.Resource(modelGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

func runModelsList(cmd *cobra.Command, _ []string) error {
	if modelsAvailable {
		return printAvailableModels()
	}
	if modelsRoutes {
		return runModels(cmd, nil)
	}
	ctx := ensureContext(cmd.Context())
	p, err := newPlatform()
	if err != nil {
		return err
	}
	cfg, _ := p.readLLMConfig(ctx)
	items, lerr := p.listModels(ctx)
	rows := modelRows(items)
	if ext, ok := externalRow(cfg); ok {
		rows = append(rows, ext)
	}
	pos := explainPosture(orEmptyConfig(cfg))

	if flagJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]interface{}{"models": rows, "primary": pos.Primary, "secondary": pos.Secondary, "fast": pos.Fast, "routing": pos.Routing})
	}
	fmt.Println()
	fmt.Println(helpers.SectionHeading("⎔", "Models"))
	fmt.Println()
	if len(rows) == 0 {
		if lerr != nil && !apierrors.IsNotFound(lerr) {
			fmt.Printf("  Could not list Models: %v\n", lerr)
		} else {
			fmt.Println("  The platform serves no models (globalSettings.ai.models) and no external provider is keyed.")
		}
	} else {
		fmt.Println(renderModelRows(rows, 0))
	}
	fmt.Println()
	fmt.Printf("  Primary: %s · Secondary: %s\n", orDash(pos.Primary), orDash(pos.Secondary))
	if pos.Routing != "" {
		fmt.Printf("  %s\n", pos.Routing)
	}
	hint("Why:  adhar ai key status   ·   every built-in and preset:  adhar ai models list --available")
	fmt.Println()
	return nil
}

func orEmptyConfig(c *llmConfig) *llmConfig {
	if c == nil {
		return &llmConfig{}
	}
	return c
}

// printAvailableModels lists every built-in model and preset.
func printAvailableModels() error {
	type avail struct {
		Name         string   `json:"name"`
		Builtin      bool     `json:"builtin"`
		Task         string   `json:"task"`
		Served       []string `json:"servedNames"`
		License      string   `json:"license"`
		MinMemory    string   `json:"minMemory"`
		MinGPUMemory string   `json:"minGPUMemory"`
	}
	var out []avail
	for _, s := range models.Builtin() {
		out = append(out, avail{s.Name, true, s.Task, s.ServedNames, s.License, s.MinMemory, s.MinGPUMemory})
	}
	for _, s := range models.Presets() {
		out = append(out, avail{s.Name, false, s.Task, s.ServedNames, s.License, s.MinMemory, s.MinGPUMemory})
	}
	if flagJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	fmt.Println()
	fmt.Println(helpers.SectionHeading("⎔", "Available models"))
	fmt.Println()
	t := helpers.NewTable("NAME", "KIND", "TASK", "SERVED AS", "LICENCE", "CPU NODE", "GPU")
	for _, a := range out {
		kind := "preset"
		if a.Builtin {
			kind = "built-in"
		}
		t.Row(a.Name, kind, a.Task, strings.Join(a.Served, ", "), orDash(a.License), orDash(a.MinMemory), orDash(a.MinGPUMemory))
	}
	fmt.Println(t.Render())
	fmt.Println()
	hint("Serve one: list it in globalSettings.ai.models.catalog, or  adhar ai models add <name>")
	fmt.Println()
	return nil
}

// ---------------------------------------------------------------------------
// add
// ---------------------------------------------------------------------------

// addOptions are the flags of `adhar ai models add`.
type addOptions struct {
	HF, Revision, GGUF, GGUFRepo, GGUFRevision string
	Task, Engine                               string
	ServedNames                                []string
	GPUs, ContextLength                        int
}

// buildModelSpec turns `add <name>` into a validated Spec: a built-in or preset
// by name when no source is given, else a new model, its revisions pinned
// through resolver when not given.
func buildModelSpec(ctx context.Context, name string, o addOptions, resolver modelcheck.RevisionResolver) (models.Spec, error) {
	if o.HF == "" && o.GGUF == "" {
		s, ok := models.Lookup(name)
		if !ok {
			return models.Spec{}, fmt.Errorf("%q is not a built-in model or preset (known: %s); give --hf <repo> (and/or --gguf <file>) for any other model", name, strings.Join(models.KnownNames(), ", "))
		}
		return s, nil
	}
	s := models.Spec{Name: name, Task: o.Task, Engine: o.Engine, ServedNames: o.ServedNames, ContextLength: o.ContextLength}
	if s.Task == "" {
		s.Task = models.TaskChat
	}
	if s.Engine == "" {
		s.Engine = models.EngineAuto
	}
	if len(s.ServedNames) == 0 {
		s.ServedNames = []string{models.ServedNamePrefix + name}
	}
	if o.GPUs > 0 {
		s.GPUs = models.IntPtr(o.GPUs)
	}
	pin := func(repo, rev string) (string, error) {
		if rev != "" {
			return rev, nil
		}
		if resolver == nil {
			return "", fmt.Errorf("no revision for %s and Hugging Face cannot be asked; pass it explicitly", repo)
		}
		sha, err := resolver.LatestRevision(ctx, repo)
		if errors.Is(err, modelcheck.ErrRepoNotFound) {
			return "", fmt.Errorf("%s does not exist on Hugging Face (or is private)", repo)
		}
		if err != nil {
			return "", fmt.Errorf("pinning %s: %w (pass the commit SHA explicitly)", repo, err)
		}
		return sha, nil
	}
	if o.HF != "" {
		rev, err := pin(o.HF, o.Revision)
		if err != nil {
			return s, err
		}
		s.Source.HuggingFace = &models.HuggingFaceSource{Repo: o.HF, Revision: rev}
	}
	if o.GGUF != "" {
		repo := o.GGUFRepo
		rev := o.GGUFRevision
		if repo == "" {
			repo = o.HF
			if rev == "" && s.Source.HuggingFace != nil {
				rev = s.Source.HuggingFace.Revision
			}
		}
		if repo == "" {
			return s, errors.New("--gguf needs --gguf-repo (or --hf, when the GGUF lives in the same repository)")
		}
		rev, err := pin(repo, rev)
		if err != nil {
			return s, err
		}
		s.Source.GGUF = &models.GGUFSource{Repo: repo, File: o.GGUF, Revision: rev}
	}
	return s, s.Validate()
}

// modelXR is the Model XR for a spec: spec.parameters are the Spec's fields
// (the XRD's names) minus name, which is metadata.name.
func modelXR(s models.Spec, namespace string) (*unstructured.Unstructured, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var params map[string]interface{}
	if err := json.Unmarshal(b, &params); err != nil {
		return nil, err
	}
	delete(params, "name")
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": modelGVR.Group + "/" + modelGVR.Version,
		"kind":       "Model",
		"metadata": map[string]interface{}{
			"name":      s.Name,
			"namespace": namespace,
			"labels": map[string]interface{}{
				"adhar.io/model":               s.Name,
				"app.kubernetes.io/managed-by": "adhar-cli",
			},
		},
		"spec": map[string]interface{}{"parameters": params},
	}}
	if s.License != "" {
		obj.SetAnnotations(map[string]string{"adhar.io/model-license": s.License})
	}
	return obj, nil
}

// clusterModelCapacity reads the models-pool nodes the cluster already has:
// the largest CPU node and the largest GPU node (GPU memory from the GPU
// feature discovery label nvidia.com/gpu.memory, MiB, when present).
func clusterModelCapacity(nodes []corev1.Node) (cpu, gpu *modelcheck.NodeCapacity) {
	for _, n := range nodes {
		if n.Labels["adhar.io/node-pool"] != "models" {
			continue
		}
		mem := n.Status.Allocatable.Memory().Value()
		gpus := int(n.Status.Allocatable.Name("nvidia.com/gpu", resource.DecimalSI).Value())
		machine := n.Labels["node.kubernetes.io/instance-type"]
		if machine == "" {
			machine = n.Name
		}
		if gpus == 0 {
			if cpu == nil || mem > cpu.MemoryBytes {
				cpu = &modelcheck.NodeCapacity{MachineType: machine, MemoryBytes: mem}
			}
			continue
		}
		var perGPU int64
		if v, err := resource.ParseQuantity(n.Labels["nvidia.com/gpu.memory"] + "Mi"); err == nil {
			perGPU = v.Value()
		}
		if perGPU == 0 {
			continue // GPU memory unknown: no GPU-side check rather than a guess
		}
		if gpu == nil || int64(gpus)*perGPU > int64(gpu.GPUs)*gpu.GPUMemoryBytes {
			gpu = &modelcheck.NodeCapacity{MachineType: machine, MemoryBytes: mem, GPUs: gpus, GPUMemoryBytes: perGPU}
		}
	}
	return cpu, gpu
}

// hfTokenConfigured: in the environment, or already in the cluster.
func (p *platform) hfTokenConfigured(ctx context.Context) bool {
	if strings.TrimSpace(os.Getenv(modelcheck.HFTokenEnv)) != "" {
		return true
	}
	s, err := p.clients.CoreV1().Secrets(p.ns).Get(ctx, models.HFTokenSecret, metav1.GetOptions{})
	return err == nil && strings.TrimSpace(string(s.Data[models.HFTokenKey])) != ""
}

func runModelsAdd(cmd *cobra.Command, args []string) error {
	ctx := ensureContext(cmd.Context())
	name := args[0]
	hub := modelcheck.NewHTTPHub(strings.TrimSpace(os.Getenv(modelcheck.HFTokenEnv)))
	var resolver modelcheck.RevisionResolver = hub
	if addSkipCheck {
		resolver = nil
	}
	spec, err := buildModelSpec(ctx, name, addOptions{
		HF: addHF, Revision: addRevision, GGUF: addGGUF, GGUFRepo: addGGUFRepo, GGUFRevision: addGGUFRevision,
		Task: addTask, Engine: addEngine, ServedNames: addServedNames, GPUs: addGPUs, ContextLength: addContext,
	}, resolver)
	if err != nil {
		return err
	}

	var p *platform
	if !addDryRun {
		if p, err = newPlatform(); err != nil {
			return err
		}
	}
	if !addSkipCheck {
		opt := modelcheck.Options{}
		if p != nil {
			opt.HFTokenPresent = p.hfTokenConfigured(ctx)
			if nodes, nerr := p.clients.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "adhar.io/node-pool=models"}); nerr == nil {
				opt.CPUNode, opt.GPUNode = clusterModelCapacity(nodes.Items)
			}
		} else {
			opt.HFTokenPresent = strings.TrimSpace(os.Getenv(modelcheck.HFTokenEnv)) != ""
		}
		res, cerr := modelcheck.Check(ctx, hub, []models.Spec{spec}, opt)
		for _, w := range res.Warnings {
			fmt.Printf("  %s\n", helpers.WarningStyle.Render(w))
		}
		if cerr != nil {
			return cerr
		}
		spec = res.Specs[0]
	}

	obj, err := modelXR(spec, flagNamespace)
	if err != nil {
		return err
	}
	if addDryRun {
		b, err := yaml.Marshal(obj.Object)
		if err != nil {
			return err
		}
		fmt.Print(string(b))
		return nil
	}
	if _, err := p.dyn.Resource(modelGVR).Namespace(flagNamespace).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("model %s/%s already exists", flagNamespace, name)
		}
		return fmt.Errorf("creating Model %s/%s: %w", flagNamespace, name, err)
	}
	fmt.Printf("\n  %s Model %s/%s created — served as %s once Ready.\n\n", helpers.StateReady("created"), flagNamespace, name, strings.Join(spec.ServedNames, ", "))
	hint("Watch it:  adhar ai models list")
	if flagNamespace == "adhar-system" {
		hint("Keep it in the platform's configuration: add it to globalSettings.ai.models.catalog")
	}
	fmt.Println()
	return nil
}

// ---------------------------------------------------------------------------
// remove
// ---------------------------------------------------------------------------

// catalogOwned reports whether a Model is the platform's declared catalog
// (synced by Argo CD from ai/adhar-models): deleting it by hand would only be
// undone, so the catalog is where it is removed.
func catalogOwned(obj *unstructured.Unstructured) bool {
	if _, ok := obj.GetAnnotations()["argocd.argoproj.io/tracking-id"]; ok {
		return true
	}
	return obj.GetLabels()["app.kubernetes.io/instance"] == "adhar-models"
}

func runModelsRemove(cmd *cobra.Command, args []string) error {
	ctx := ensureContext(cmd.Context())
	name := args[0]
	p, err := newPlatform()
	if err != nil {
		return err
	}
	obj, err := p.dyn.Resource(modelGVR).Namespace(flagNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("no Model %s/%s", flagNamespace, name)
	}
	if err != nil {
		return err
	}
	if catalogOwned(obj) {
		return fmt.Errorf("model %s is part of the platform's catalog (globalSettings.ai.models.catalog, synced by Argo CD): remove it there and re-run `adhar up -f <config>`; deleting it here would be undone", name)
	}
	if err := p.dyn.Resource(modelGVR).Namespace(flagNamespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		return err
	}
	fmt.Printf("\n  %s Model %s/%s removed.\n\n", helpers.StateReady("removed"), flagNamespace, name)
	return nil
}
