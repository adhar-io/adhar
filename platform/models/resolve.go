package models

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	nameRe     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	revisionRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	servedRe   = regexp.MustCompile(`^local/[A-Za-z0-9][A-Za-z0-9._/:-]*$`)
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// maxNameLen keeps Service `model-<name>` and the derived object names within
// the 63-character DNS label limit.
const maxNameLen = 50

// deniedEngineFlags are flags engineArgs may never carry: the listen address,
// the port and the API key belong to the platform (the gateway and the probes
// depend on them), and each of the rest is owned by a first-class field, so a
// second copy in engineArgs would silently win or conflict.
var deniedEngineFlags = []string{
	"--host", "--port", "--api-key", "--api-key-file",
	"--ssl-keyfile", "--ssl-certfile", "--ssl-key-file", "--ssl-cert-file",
	"--model", "-m", "--model-url", "-mu", "--hf-repo", "-hf", "--hf-file", "-hff", "--hf-token", "-hft",
	"--served-model-name", "--alias", "-a",
	"--trust-remote-code", "--download-dir", "--revision", "--tokenizer-revision",
	"--tensor-parallel-size", "-tp", "--n-gpu-layers", "-ngl", "--gpu-layers",
	"--tool-call-parser", "--reasoning-parser", "--chat-template", "--chat-template-file",
	"--max-model-len", "--ctx-size", "-c",
	"--metrics", "--embedding", "--embeddings", "--rerank", "--reranking", "--runner", "--task",
}

// shellMeta are characters engineArgs may never contain. The args are passed
// as an exec list (no shell), so this is defence in depth against an argument
// reaching a shell later; braces and quotes stay allowed because vLLM takes
// JSON arguments (--speculative-config '{"method":"mtp"}').
const shellMeta = ";&|`$<>\n\r\\"

// ValidateEngineArgs refuses an engineArgs entry that overrides a platform-owned
// flag (as `--flag`, `--flag=value` or a short alias) or carries a shell
// metacharacter.
func ValidateEngineArgs(args []string) error {
	for _, a := range args {
		if strings.ContainsAny(a, shellMeta) {
			return fmt.Errorf("engineArgs %q: shell metacharacters (%q) are not allowed", a, shellMeta)
		}
		flag := a
		if i := strings.IndexByte(flag, '='); i >= 0 {
			flag = flag[:i]
		}
		if slices.Contains(deniedEngineFlags, flag) {
			return fmt.Errorf("engineArgs %q: %s is set by the platform or by a first-class Model field and cannot be overridden", a, flag)
		}
	}
	return nil
}

// DeniedEngineFlags returns a copy of the denylist (the XRD's CEL rule and the
// composition carry the same list; tests keep them equal).
func DeniedEngineFlags() []string { return slices.Clone(deniedEngineFlags) }

// Validate checks one fully-merged spec.
func (s Spec) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !nameRe.MatchString(s.Name) || len(s.Name) > maxNameLen {
		add("name %q must be a lowercase DNS label of at most %d characters", s.Name, maxNameLen)
	}
	switch s.Task {
	case TaskChat, TaskEmbedding, TaskRerank:
	default:
		add("task %q must be one of chat, embedding, rerank", s.Task)
	}
	switch s.Engine {
	case "", EngineAuto, EngineVLLM, EngineLlamaCpp:
	default:
		add("engine %q must be one of auto, vllm, llamacpp", s.Engine)
	}
	switch s.Placement {
	case "", PlacementModelsPool, PlacementAny:
	default:
		add("placement %q must be models-pool or any", s.Placement)
	}
	if len(s.ServedNames) == 0 {
		add("servedNames must name at least one local/* model name")
	}
	for _, n := range s.ServedNames {
		if !servedRe.MatchString(n) {
			add("served name %q must start with %s", n, ServedNamePrefix)
		}
	}
	hf, gg := s.Source.HuggingFace, s.Source.GGUF
	if hf == nil && gg == nil {
		add("source needs huggingface (vLLM) and/or gguf (llama.cpp)")
	}
	if hf != nil {
		if !repoRe.MatchString(hf.Repo) {
			add("source.huggingface.repo %q must be <owner>/<repo>", hf.Repo)
		}
		if !revisionRe.MatchString(hf.Revision) {
			add("source.huggingface.revision %q must be a 40-character commit SHA (pin it)", hf.Revision)
		}
	}
	if gg != nil {
		if !repoRe.MatchString(gg.Repo) {
			add("source.gguf.repo %q must be <owner>/<repo>", gg.Repo)
		}
		if !strings.HasSuffix(gg.File, ".gguf") || strings.Contains(gg.File, "..") || strings.HasPrefix(gg.File, "/") {
			add("source.gguf.file %q must be a relative path to a .gguf file", gg.File)
		}
		if !revisionRe.MatchString(gg.Revision) {
			add("source.gguf.revision %q must be a 40-character commit SHA (pin it)", gg.Revision)
		}
	}
	switch s.Engine {
	case EngineVLLM:
		if hf == nil {
			add("engine vllm needs source.huggingface")
		}
	case EngineLlamaCpp:
		if gg == nil {
			add("engine llamacpp needs source.gguf")
		}
	}
	if s.GPUs != nil && (*s.GPUs < 0 || *s.GPUs > 16) {
		add("gpus %d must be between 0 and 16", *s.GPUs)
	}
	if s.Replicas < 0 || s.ContextLength < 0 || s.Parallel < 0 {
		add("replicas, contextLength and parallel cannot be negative")
	}
	if s.EngineArgs != nil {
		if err := ValidateEngineArgs(s.EngineArgs.VLLM); err != nil {
			add("%v", err)
		}
		if err := ValidateEngineArgs(s.EngineArgs.LlamaCpp); err != nil {
			add("%v", err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("model %q: %w", s.Name, err)
	}
	return nil
}

// merge overlays the non-zero fields of o onto base.
func merge(base, o Spec) Spec {
	out := base
	str := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	str(&out.DisplayName, o.DisplayName)
	str(&out.License, o.License)
	str(&out.Task, o.Task)
	str(&out.Engine, o.Engine)
	str(&out.ToolCallParser, o.ToolCallParser)
	str(&out.ReasoningParser, o.ReasoningParser)
	str(&out.ChatTemplate, o.ChatTemplate)
	str(&out.MinMemory, o.MinMemory)
	str(&out.MinGPUMemory, o.MinGPUMemory)
	str(&out.CacheSize, o.CacheSize)
	str(&out.CacheStorageClass, o.CacheStorageClass)
	str(&out.Placement, o.Placement)
	str(&out.Organisation, o.Organisation)
	str(&out.Team, o.Team)
	str(&out.Project, o.Project)
	str(&out.Environment, o.Environment)
	if len(o.ServedNames) > 0 {
		out.ServedNames = slices.Clone(o.ServedNames)
	}
	if o.ContextLength != 0 {
		out.ContextLength = o.ContextLength
	}
	if o.Parallel != 0 {
		out.Parallel = o.Parallel
	}
	if o.Replicas != 0 {
		out.Replicas = o.Replicas
	}
	if o.GPUs != nil {
		out.GPUs = IntPtr(*o.GPUs)
	}
	if o.TrustRemoteCode {
		out.TrustRemoteCode = true
	}
	// A source given in an override replaces that engine's source whole: a
	// repo with the old revision would be a different, unpinned model.
	if o.Source.HuggingFace != nil {
		hf := *o.Source.HuggingFace
		out.Source.HuggingFace = &hf
	}
	if o.Source.GGUF != nil {
		gg := *o.Source.GGUF
		out.Source.GGUF = &gg
	}
	if o.Resources != nil {
		r := Resources{}
		if out.Resources != nil {
			r = *out.Resources
		}
		r.Requests = mergeList(r.Requests, o.Resources.Requests)
		r.Limits = mergeList(r.Limits, o.Resources.Limits)
		out.Resources = &r
	}
	if o.Images != nil {
		im := Images{}
		if out.Images != nil {
			im = *out.Images
		}
		str(&im.VLLM, o.Images.VLLM)
		str(&im.LlamaCpp, o.Images.LlamaCpp)
		out.Images = &im
	}
	if o.EngineArgs != nil {
		ea := EngineArgs{}
		if out.EngineArgs != nil {
			ea = *out.EngineArgs
		}
		if o.EngineArgs.VLLM != nil {
			ea.VLLM = slices.Clone(o.EngineArgs.VLLM)
		}
		if o.EngineArgs.LlamaCpp != nil {
			ea.LlamaCpp = slices.Clone(o.EngineArgs.LlamaCpp)
		}
		out.EngineArgs = &ea
	}
	return out
}

func mergeList(base, o *ResourceList) *ResourceList {
	if o == nil {
		return base
	}
	out := ResourceList{}
	if base != nil {
		out = *base
	}
	if o.CPU != "" {
		out.CPU = o.CPU
	}
	if o.Memory != "" {
		out.Memory = o.Memory
	}
	return &out
}

// Resolve turns configured catalog entries into validated specs. No entries
// means the built-in catalog. A bare name is the built-in entry or preset; an
// object with a known name overrides that entry's fields; an object with a new
// name is a new model and must be complete. defaultName ("" = DefaultModel when
// it is in the catalog, else the first chat model) must name a chat model in
// the result; RenderXRs gives it local/default.
func Resolve(entries []Entry, defaultName string) ([]Spec, error) {
	var specs []Spec
	if len(entries) == 0 {
		specs = Builtin()
	}
	var errs []error
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if name == "" {
			errs = append(errs, errors.New("a catalog entry has no name"))
			continue
		}
		if seen[name] {
			errs = append(errs, fmt.Errorf("model %q is listed twice", name))
			continue
		}
		seen[name] = true
		base, known := Lookup(name)
		switch {
		case e.Spec == nil && !known:
			errs = append(errs, fmt.Errorf("model %q is not a built-in model or preset (known: %s); give it as an object with task, servedNames and source", name, strings.Join(KnownNames(), ", ")))
			continue
		case e.Spec == nil:
			specs = append(specs, base)
		case known:
			specs = append(specs, merge(base, *e.Spec))
		default:
			s := *e.Spec
			if s.Engine == "" {
				s.Engine = EngineAuto
			}
			if s.Task == "" {
				s.Task = TaskChat
			}
			if len(s.ServedNames) == 0 {
				s.ServedNames = []string{ServedNamePrefix + s.Name}
			}
			specs = append(specs, s)
		}
	}
	served := map[string]string{}
	for _, s := range specs {
		if err := s.Validate(); err != nil {
			errs = append(errs, err)
		}
		for _, n := range s.ServedNames {
			if n == DefaultServedName {
				errs = append(errs, fmt.Errorf("model %q: %s is given to the default model (globalSettings.ai.models.default), not listed in servedNames", s.Name, DefaultServedName))
			}
			if other, dup := served[n]; dup {
				errs = append(errs, fmt.Errorf("served name %q is claimed by both %q and %q", n, other, s.Name))
			}
			served[n] = s.Name
		}
	}
	if _, err := pickDefault(specs, defaultName); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return specs, nil
}

// pickDefault resolves which spec answers local/default.
func pickDefault(specs []Spec, defaultName string) (string, error) {
	if defaultName == "" {
		for _, s := range specs {
			if s.Name == DefaultModel && s.Task == TaskChat {
				return s.Name, nil
			}
		}
		for _, s := range specs {
			if s.Task == TaskChat {
				return s.Name, nil
			}
		}
		if len(specs) == 0 {
			return "", nil
		}
		return "", errors.New("the catalog has no chat model to answer " + DefaultServedName)
	}
	for _, s := range specs {
		if s.Name == defaultName {
			if s.Task != TaskChat {
				return "", fmt.Errorf("default model %q is a %s model; %s must be a chat model", defaultName, s.Task, DefaultServedName)
			}
			return s.Name, nil
		}
	}
	return "", fmt.Errorf("default model %q is not in the catalog", defaultName)
}

// xr is the Model XR document RenderXRs writes.
type xr struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   xrMeta `yaml:"metadata"`
	Spec       xrSpec `yaml:"spec"`
}

type xrMeta struct {
	Name        string            `yaml:"name"`
	Namespace   string            `yaml:"namespace"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

type xrSpec struct {
	Parameters *yaml.Node `yaml:"parameters"`
}

// parameters encodes a Spec as spec.parameters: every field but name, which
// is metadata.name.
func parameters(s Spec) (*yaml.Node, error) {
	var n yaml.Node
	if err := n.Encode(s); err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "name" {
			n.Content = append(n.Content[:i], n.Content[i+2:]...)
			break
		}
	}
	return &n, nil
}

// header is the comment at the top of the rendered manifest.
const header = `# Platform models — GENERATED by platform/models.RenderXRs. Do not edit by hand.
#
# This file is what an unconfigured stack (and a config.yaml with the default
# catalog) deploys: RenderXRs(Builtin(), %q). At stack staging, adhar writes the
# catalog from globalSettings.ai.models over it; TestAdharModelsManifestIsTheBuiltinCatalog
# keeps the two identical. Change the catalog in platform/models/catalog.go and
# regenerate with:  go run ./platform/models/cmd/render-models > <this file>
#
# Each Model is composed by compositions/model/serving.yaml into a weights cache
# (PVC), a Deployment on the models pool, Service model-<name>:8000, a
# ServiceMonitor, a PrometheusRule and its routes on the AI gateway.
`

// RenderXRs renders specs as Model XRs in adhar-system, in order. The default
// model's servedNames gain local/default (last). The output is deterministic.
func RenderXRs(specs []Spec, defaultName string) ([]byte, error) {
	def, err := pickDefault(specs, defaultName)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, header, def)
	for _, s := range specs {
		p := s
		p.ServedNames = slices.Clone(s.ServedNames)
		if s.Name == def && !slices.Contains(p.ServedNames, DefaultServedName) {
			p.ServedNames = append(p.ServedNames, DefaultServedName)
		}
		ann := map[string]string{
			"argocd.argoproj.io/sync-wave":    "10",
			"argocd.argoproj.io/sync-options": "SkipDryRunOnMissingResource=true",
		}
		if s.License != "" {
			ann["adhar.io/model-license"] = s.License
		}
		doc := xr{
			APIVersion: "platform.adhar.io/v1alpha1",
			Kind:       "Model",
			Metadata: xrMeta{
				Name:      s.Name,
				Namespace: Namespace,
				Labels: map[string]string{
					"app.kubernetes.io/part-of": "adhar-models",
					"adhar.io/model":            s.Name,
				},
				Annotations: ann,
			},
		}
		if doc.Spec.Parameters, err = parameters(p); err != nil {
			return nil, fmt.Errorf("render model %q: %w", s.Name, err)
		}
		buf.WriteString("---\n")
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(doc); err != nil {
			return nil, fmt.Errorf("render model %q: %w", s.Name, err)
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}
