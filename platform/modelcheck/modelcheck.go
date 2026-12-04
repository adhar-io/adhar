// Package modelcheck checks a resolved model catalog against what is publicly
// known about each model BEFORE a platform tries to serve it: that the
// Hugging Face repository and the pinned revision exist, whether the
// repository is gated (and a token is there for it), its license and
// architecture, how much the weights weigh — and from that, what memory the
// model needs and whether the models-pool node can hold it.
//
// It runs at `adhar up` and `adhar ai models add`. Without it, every one of
// these mistakes surfaces an hour later as a model pod in ImagePullBackOff's
// cousin — a download Job looping on 401/404, or a llama.cpp pod OOM-killed
// on a node that was never big enough — with nothing pointing back at the
// line of config.yaml that caused it.
//
// Only PUBLIC metadata is read (the Hub's model API); weights are never
// downloaded. With no network the checks degrade to warnings and the catalog's
// own values stand: a catalog of built-in models never fails for want of a
// network.
package modelcheck

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"adhar-io/adhar/platform/models"
)

// HFTokenEnv is the environment variable a Hugging Face token comes from at
// `adhar up` (staged into OpenBao `secret/huggingface`, projected as Secret
// adhar-hf-token). Never configuration, never printed.
const HFTokenEnv = "ADHAR_HF_TOKEN"

// RepoInfo is what the Hub publishes about one repository at one revision.
type RepoInfo struct {
	// Gated is true for a repository that requires accepting its terms (and
	// so a token) to download.
	Gated   bool
	License string
	// Architectures is config.json's `architectures` (empty for a GGUF repo).
	Architectures []string
	// Files maps every file at the revision to its size in bytes (-1 unknown).
	Files map[string]int64
}

// Hub is the slice of the Hugging Face Hub API the checks need. The real
// client is HTTPHub; tests use a fake, so they never touch the network.
type Hub interface {
	// Repo returns the repository at the revision. A missing repository or
	// revision is ErrRepoNotFound / ErrRevisionNotFound; any other error is
	// treated as "cannot tell" (offline), never as a refusal.
	Repo(ctx context.Context, repo, revision string) (RepoInfo, error)
}

// Sentinel errors a Hub returns for things that ARE wrong with the model.
var (
	ErrRepoNotFound     = errors.New("repository not found")
	ErrRevisionNotFound = errors.New("revision not found")
)

// NodeCapacity is one models-pool node shape (Lane B's
// providers.ModelNodeCapacity): its memory and its GPUs.
type NodeCapacity struct {
	MachineType string
	// MemoryBytes is the node's memory.
	MemoryBytes int64
	// GPUs and GPUMemoryBytes (per GPU). GPUs 0 = a CPU node.
	GPUs           int
	GPUMemoryBytes int64
}

// Options are the facts the checks need beyond the catalog.
type Options struct {
	// HFTokenPresent says whether a Hugging Face token is configured
	// (ADHAR_HF_TOKEN at `adhar up`, or already in the cluster).
	HFTokenPresent bool
	// CPUNode and GPUNode are the models pool's possible node shapes; nil when
	// unknown (no capacity check on that side). With both nil the capacity
	// check is skipped.
	CPUNode, GPUNode *NodeCapacity
}

// Result is the checked catalog.
type Result struct {
	// Specs are the input specs with MinMemory / MinGPUMemory / License filled
	// where the catalog left them empty and the Hub could tell.
	Specs []models.Spec
	// Computed names the models whose memory needs were computed here, so the
	// caller can record them.
	Computed map[string]bool
	// Warnings are for the operator: things that could not be checked.
	Warnings []string
}

// Check checks every spec. It returns the refusals joined into one error;
// Result is always usable (with warnings) when err is nil.
func Check(ctx context.Context, hub Hub, specs []models.Spec, opt Options) (Result, error) {
	res := Result{Computed: map[string]bool{}}
	var refusals []error
	for _, s := range specs {
		checked, warnings, refusal := checkOne(ctx, hub, s, opt)
		res.Specs = append(res.Specs, checked)
		res.Warnings = append(res.Warnings, warnings...)
		if checked.MinMemory != s.MinMemory || checked.MinGPUMemory != s.MinGPUMemory {
			res.Computed[s.Name] = true
		}
		if refusal != nil {
			refusals = append(refusals, refusal)
		}
	}
	return res, errors.Join(refusals...)
}

func checkOne(ctx context.Context, hub Hub, s models.Spec, opt Options) (models.Spec, []string, error) {
	var warnings []string
	var refusals []string
	gatedRepos := []string{}

	type side struct {
		label, repo, revision string
		bytes                 int64
		known                 bool
	}
	var hfSide, ggSide *side

	if hf := s.Source.HuggingFace; hf != nil && hub != nil {
		info, err := hub.Repo(ctx, hf.Repo, hf.Revision)
		switch {
		case errors.Is(err, ErrRepoNotFound):
			refusals = append(refusals, fmt.Sprintf("source.huggingface.repo %q does not exist on Hugging Face (or is private)", hf.Repo))
		case errors.Is(err, ErrRevisionNotFound):
			refusals = append(refusals, fmt.Sprintf("source.huggingface.revision %s does not exist in %s", hf.Revision, hf.Repo))
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("model %q: could not read %s from Hugging Face (%v); using the catalog's values unchecked", s.Name, hf.Repo, err))
		default:
			if info.Gated {
				gatedRepos = append(gatedRepos, hf.Repo)
			}
			if s.License == "" {
				s.License = info.License
			}
			b, ok := weightBytes(info.Files)
			hfSide = &side{label: "huggingface", repo: hf.Repo, bytes: b, known: ok}
		}
	}
	if gg := s.Source.GGUF; gg != nil && hub != nil {
		info, err := hub.Repo(ctx, gg.Repo, gg.Revision)
		switch {
		case errors.Is(err, ErrRepoNotFound):
			refusals = append(refusals, fmt.Sprintf("source.gguf.repo %q does not exist on Hugging Face (or is private)", gg.Repo))
		case errors.Is(err, ErrRevisionNotFound):
			refusals = append(refusals, fmt.Sprintf("source.gguf.revision %s does not exist in %s", gg.Revision, gg.Repo))
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("model %q: could not read %s from Hugging Face (%v); using the catalog's values unchecked", s.Name, gg.Repo, err))
		default:
			if info.Gated {
				gatedRepos = append(gatedRepos, gg.Repo)
			}
			if s.License == "" {
				s.License = info.License
			}
			b, ok := ggufBytes(info.Files, gg.File)
			if !ok {
				if _, listed := info.Files[gg.File]; !listed && len(info.Files) > 0 {
					refusals = append(refusals, fmt.Sprintf("source.gguf.file %q is not in %s at %s", gg.File, gg.Repo, gg.Revision))
				}
			}
			ggSide = &side{label: "gguf", repo: gg.Repo, bytes: b, known: ok}
		}
	}

	if len(gatedRepos) > 0 && !opt.HFTokenPresent && !hasOwnTokenSecret(s) {
		refusals = append(refusals, fmt.Sprintf("%s is gated on Hugging Face and no token is configured: accept its terms on huggingface.co, then export %s=<token> before `adhar up` (or run `adhar ai key set --provider huggingface`)",
			strings.Join(gatedRepos, " and "), HFTokenEnv))
	}

	// What the model needs, when the catalog does not say: the weights plus a
	// fifth for activations and runtime, plus room for the KV cache.
	if s.MinMemory == "" && ggSide != nil && ggSide.known {
		s.MinMemory = gibString(needBytes(ggSide.bytes, s.ContextLength))
	}
	if s.MinGPUMemory == "" && hfSide != nil && hfSide.known {
		s.MinGPUMemory = gibString(needBytes(hfSide.bytes, s.ContextLength))
	}

	if r := capacityRefusal(s, opt); r != "" {
		refusals = append(refusals, r)
	}

	if len(refusals) > 0 {
		return s, warnings, fmt.Errorf("model %q: %s", s.Name, strings.Join(refusals, "; "))
	}
	return s, warnings, nil
}

// hasOwnTokenSecret: an entry that names its own token Secret has taken care
// of the token itself (it lives in the cluster, out of the CLI's sight).
func hasOwnTokenSecret(s models.Spec) bool {
	hf := s.Source.HuggingFace
	return hf != nil && hf.TokenSecret != nil && hf.TokenSecret.Name != "" && hf.TokenSecret.Name != models.HFTokenSecret
}

// capacityRefusal says why the model fits on NO models-pool node the platform
// can build, or "" when it fits one (or capacity is unknown). The engine
// decides which side counts: vLLM needs the GPU node (huggingface source),
// llama.cpp the CPU node (gguf source); auto may use either it has a source for.
func capacityRefusal(s models.Spec, opt Options) string {
	if opt.CPUNode == nil && opt.GPUNode == nil {
		return ""
	}
	canGPU := s.Source.HuggingFace != nil && s.Engine != models.EngineLlamaCpp
	canCPU := s.Source.GGUF != nil && s.Engine != models.EngineVLLM
	var why []string
	fits := false

	if canGPU && opt.GPUNode != nil && opt.GPUNode.GPUs > 0 {
		need, ok := parseBytes(s.MinGPUMemory)
		gpus := opt.GPUNode.GPUs
		if s.GPUs != nil && *s.GPUs > 0 && *s.GPUs < gpus {
			gpus = *s.GPUs
		}
		have := int64(gpus) * opt.GPUNode.GPUMemoryBytes
		if !ok || need <= have {
			fits = true
		} else {
			why = append(why, fmt.Sprintf("it needs %s of GPU memory and a %s node has %s (%d GPU)", s.MinGPUMemory, opt.GPUNode.MachineType, gibString(have), gpus))
		}
	}
	if !fits && canCPU && opt.CPUNode != nil {
		need, ok := parseBytes(s.MinMemory)
		if !ok || need <= opt.CPUNode.MemoryBytes {
			fits = true
		} else {
			why = append(why, fmt.Sprintf("it needs %s of memory on the CPU node and a %s node has %s", s.MinMemory, opt.CPUNode.MachineType, gibString(opt.CPUNode.MemoryBytes)))
		}
	}
	if fits {
		return ""
	}
	if len(why) == 0 {
		// It has a source only for the side whose node is unknown.
		return ""
	}
	return "it does not fit the models-pool node: " + strings.Join(why, "; ") +
		" — set globalSettings.ai.models.gpuMachineType to a GPU type with enough GPU memory (multi-GPU types are fine; the model's `gpus` sets tensor parallelism), or globalSettings.ai.models.machineType to a larger CPU type"
}

// needBytes is weights × 1.2 plus KV headroom: 1 GiB, and 1 GiB more per
// 32k tokens of context.
func needBytes(weights int64, contextLength int) int64 {
	kv := int64(1) << 30
	if contextLength > 0 {
		kv += int64(math.Ceil(float64(contextLength)/32768)) << 30
	}
	return int64(math.Ceil(float64(weights)*1.2)) + kv
}

// gibString renders bytes as whole GiB, rounded up ("48Gi").
func gibString(b int64) string {
	return fmt.Sprintf("%dGi", int64(math.Ceil(float64(b)/float64(int64(1)<<30))))
}

func parseBytes(q string) (int64, bool) {
	if strings.TrimSpace(q) == "" {
		return 0, false
	}
	v, err := resource.ParseQuantity(q)
	if err != nil {
		return 0, false
	}
	return v.Value(), true
}

var weightFileRe = regexp.MustCompile(`\.(safetensors|bin)$`)

// weightBytes sums the weight files of a Transformers repository:
// safetensors when there are any (the .bin copies many repos also carry are
// not downloaded then), else the PyTorch files.
func weightBytes(files map[string]int64) (int64, bool) {
	var st, other int64
	haveST := false
	for f, size := range files {
		// original/ holds the publisher's own-format copy of the same weights
		// (Llama's consolidated.pth), which no engine downloads.
		if size < 0 || !weightFileRe.MatchString(f) || strings.HasPrefix(f, "original/") {
			continue
		}
		if strings.HasSuffix(f, ".safetensors") {
			st += size
			haveST = true
		} else if strings.HasSuffix(f, ".bin") && strings.Contains(f, "pytorch_model") {
			other += size
		}
	}
	switch {
	case haveST:
		return st, true
	case other > 0:
		return other, true
	}
	return 0, false
}

var shardRe = regexp.MustCompile(`^(.*)-(\d{5})-of-(\d{5})\.gguf$`)

// ggufBytes is the size of a GGUF file and, for the first shard of a split
// model, every shard of the split.
func ggufBytes(files map[string]int64, file string) (int64, bool) {
	size, ok := files[file]
	if !ok || size < 0 {
		return 0, false
	}
	m := shardRe.FindStringSubmatch(file)
	if m == nil {
		return size, true
	}
	var total int64
	for f, sz := range files {
		if mm := shardRe.FindStringSubmatch(f); mm != nil && mm[1] == m[1] && mm[3] == m[3] {
			if sz < 0 {
				return 0, false
			}
			total += sz
		}
	}
	return total, true
}
