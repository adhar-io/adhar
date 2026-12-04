package modelcheck

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"adhar-io/adhar/platform/models"
)

const gib = int64(1) << 30

// fakeHub answers from a table; a repo it does not know is offline.
type fakeHub map[string]RepoInfo

func (f fakeHub) Repo(_ context.Context, repo, revision string) (RepoInfo, error) {
	switch {
	case repo == "gone/repo":
		return RepoInfo{}, ErrRepoNotFound
	case revision == strings.Repeat("0", 40):
		return RepoInfo{}, ErrRevisionNotFound
	}
	info, ok := f[repo]
	if !ok {
		return RepoInfo{}, errors.New("dial tcp: no route to host")
	}
	return info, nil
}

const rev = "0123456789abcdef0123456789abcdef01234567"

func custom(name, hfRepo, ggRepo, ggFile string) models.Spec {
	s := models.Spec{Name: name, Task: models.TaskChat, Engine: models.EngineAuto, ServedNames: []string{"local/" + name}}
	if hfRepo != "" {
		s.Source.HuggingFace = &models.HuggingFaceSource{Repo: hfRepo, Revision: rev}
	}
	if ggRepo != "" {
		s.Source.GGUF = &models.GGUFSource{Repo: ggRepo, File: ggFile, Revision: rev}
	}
	return s
}

// A gated repository with no token is refused, naming the variable that fixes
// it — otherwise the model's download Job loops on 401 an hour later.
func TestAGatedModelWithoutATokenIsRefused(t *testing.T) {
	hub := fakeHub{"meta/llama": {Gated: true, License: "llama3.2", Files: map[string]int64{"model.safetensors": 2 * gib}}}
	s := custom("llama", "meta/llama", "", "")
	_, err := Check(context.Background(), hub, []models.Spec{s}, Options{})
	if err == nil || !strings.Contains(err.Error(), "gated") || !strings.Contains(err.Error(), HFTokenEnv) {
		t.Fatalf("want a gated refusal naming %s, got %v", HFTokenEnv, err)
	}
	if _, err := Check(context.Background(), hub, []models.Spec{s}, Options{HFTokenPresent: true}); err != nil {
		t.Errorf("with a token the gated model must pass: %v", err)
	}
	// A model that names its own token Secret has taken care of the token.
	own := s
	own.Source.HuggingFace = &models.HuggingFaceSource{Repo: "meta/llama", Revision: rev, TokenSecret: &models.SecretKeyRef{Name: "team-hf", Key: "token"}}
	if _, err := Check(context.Background(), hub, []models.Spec{own}, Options{}); err != nil {
		t.Errorf("a model with its own token Secret must pass: %v", err)
	}
}

// A model that fits no models-pool node is refused, naming the setting that
// fixes it.
func TestAModelTooBigForTheNodeIsRefused(t *testing.T) {
	big := custom("kimi", "moonshot/kimi", "", "")
	big.MinGPUMemory = "600Gi"
	gpu := &NodeCapacity{MachineType: "g6e.xlarge", MemoryBytes: 32 * gib, GPUs: 1, GPUMemoryBytes: 48 * gib}
	_, err := Check(context.Background(), nil, []models.Spec{big}, Options{GPUNode: gpu})
	if err == nil || !strings.Contains(err.Error(), "gpuMachineType") || !strings.Contains(err.Error(), "g6e.xlarge") {
		t.Fatalf("want a capacity refusal naming gpuMachineType, got %v", err)
	}
	eight := &NodeCapacity{MachineType: "p5.48xlarge", MemoryBytes: 2048 * gib, GPUs: 8, GPUMemoryBytes: 80 * gib}
	if _, err := Check(context.Background(), nil, []models.Spec{big}, Options{GPUNode: eight}); err != nil {
		t.Errorf("600Gi fits 8 x 80Gi: %v", err)
	}
	// The CPU side: a GGUF model above the CPU node's memory.
	cpuModel := custom("deepseek", "", "ds/gguf", "m.gguf")
	cpuModel.MinMemory = "64Gi"
	cpu := &NodeCapacity{MachineType: "r6i.xlarge", MemoryBytes: 32 * gib}
	if _, err := Check(context.Background(), nil, []models.Spec{cpuModel}, Options{CPUNode: cpu}); err == nil || !strings.Contains(err.Error(), "r6i.xlarge") {
		t.Errorf("want a CPU capacity refusal, got %v", err)
	}
	// Either side fitting is enough.
	both := custom("both", "a/hf", "a/gguf", "m.gguf")
	both.MinMemory, both.MinGPUMemory = "16Gi", "600Gi"
	if _, err := Check(context.Background(), nil, []models.Spec{both}, Options{CPUNode: cpu, GPUNode: gpu}); err != nil {
		t.Errorf("a model that fits the CPU node must pass: %v", err)
	}
	// Unknown capacity never refuses.
	if _, err := Check(context.Background(), nil, []models.Spec{big}, Options{}); err != nil {
		t.Errorf("unknown capacity refused: %v", err)
	}
}

// Missing repositories and revisions are refusals; an unreachable Hub is a
// warning, and a catalog of built-in models never fails for want of a network.
func TestExistenceAndOffline(t *testing.T) {
	hub := fakeHub{}
	if _, err := Check(context.Background(), hub, []models.Spec{custom("x", "gone/repo", "", "")}, Options{}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("a missing repository must be refused: %v", err)
	}
	bad := custom("x", "a/b", "", "")
	bad.Source.HuggingFace.Revision = strings.Repeat("0", 40)
	if _, err := Check(context.Background(), fakeHub{"a/b": {}}, []models.Spec{bad}, Options{}); err == nil || !strings.Contains(err.Error(), "revision") {
		t.Errorf("a missing revision must be refused: %v", err)
	}
	res, err := Check(context.Background(), hub, models.Builtin(), Options{})
	if err != nil {
		t.Fatalf("offline, the built-in catalog must pass: %v", err)
	}
	if len(res.Warnings) == 0 {
		t.Error("offline must warn")
	}
	for i, s := range res.Specs {
		if s.MinMemory != models.Builtin()[i].MinMemory {
			t.Errorf("offline changed %s's measured memory", s.Name)
		}
	}
}

// A model's memory need is computed from its weights when it does not say.
func TestMemoryIsComputedFromTheWeights(t *testing.T) {
	hub := fakeHub{
		"o/hf":   {License: "mit", Architectures: []string{"LlamaForCausalLM"}, Files: map[string]int64{"model-00001-of-00002.safetensors": 8 * gib, "model-00002-of-00002.safetensors": 8 * gib, "pytorch_model.bin": 16 * gib, "original/consolidated.pth": 16 * gib}},
		"o/gguf": {Files: map[string]int64{"m-00001-of-00002.gguf": 10 * gib, "m-00002-of-00002.gguf": 10 * gib, "other.gguf": 99 * gib}},
	}
	s := custom("m", "o/hf", "o/gguf", "m-00001-of-00002.gguf")
	s.ContextLength = 32768
	res, err := Check(context.Background(), hub, []models.Spec{s}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := res.Specs[0]
	// 16Gi safetensors (not the .bin or original/ copies) x 1.2 + 2Gi = 21.2 -> 22Gi
	if got.MinGPUMemory != "22Gi" {
		t.Errorf("minGPUMemory %s, want 22Gi", got.MinGPUMemory)
	}
	// 20Gi of shards x 1.2 + 2Gi = 26Gi
	if got.MinMemory != "26Gi" {
		t.Errorf("minMemory %s, want 26Gi", got.MinMemory)
	}
	if got.License != "mit" || !res.Computed["m"] {
		t.Errorf("license %q computed %v", got.License, res.Computed)
	}
	// A given value is kept.
	s.MinMemory = "40Gi"
	res, _ = Check(context.Background(), hub, []models.Spec{s}, Options{})
	if res.Specs[0].MinMemory != "40Gi" {
		t.Error("a configured minMemory was overwritten")
	}
	// A GGUF file the repository does not have is refused.
	missing := custom("m", "", "o/gguf", "nope.gguf")
	if _, err := Check(context.Background(), hub, []models.Spec{missing}, Options{}); err == nil || !strings.Contains(err.Error(), "nope.gguf") {
		t.Errorf("a missing GGUF file must be refused: %v", err)
	}
}

// The real client reads the Hub's answers as measured on 2026-12-05.
func TestHTTPHubReadsTheHubAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/gone/"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Invalid username or password."}`))
		case strings.Contains(r.URL.Path, "/revision/"+strings.Repeat("0", 40)):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"Invalid rev id"}`))
		case r.URL.Path == "/api/models/meta/llama/revision/"+rev:
			_, _ = w.Write([]byte(`{"sha":"` + rev + `","gated":"manual","cardData":{"license":"llama3.2"},"config":{"architectures":["LlamaForCausalLM"]},"siblings":[{"rfilename":"model.safetensors","size":2147483648},{"rfilename":"README.md"}]}`))
		case r.URL.Path == "/api/models/meta/llama":
			_, _ = w.Write([]byte(`{"sha":"` + rev + `"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	h := &HTTPHub{BaseURL: srv.URL}
	info, err := h.Repo(context.Background(), "meta/llama", rev)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Gated || info.License != "llama3.2" || info.Architectures[0] != "LlamaForCausalLM" || info.Files["model.safetensors"] != 2*gib || info.Files["README.md"] != -1 {
		t.Errorf("parsed %+v", info)
	}
	if _, err := h.Repo(context.Background(), "gone/x", rev); !errors.Is(err, ErrRepoNotFound) {
		t.Errorf("401 must be ErrRepoNotFound: %v", err)
	}
	if _, err := h.Repo(context.Background(), "meta/llama", strings.Repeat("0", 40)); !errors.Is(err, ErrRevisionNotFound) {
		t.Errorf("404 must be ErrRevisionNotFound: %v", err)
	}
	if _, err := h.Repo(context.Background(), "x/y", rev); err == nil || errors.Is(err, ErrRepoNotFound) {
		t.Errorf("a 500 must be 'cannot tell', not a refusal: %v", err)
	}
	if sha, err := h.LatestRevision(context.Background(), "meta/llama"); err != nil || sha != rev {
		t.Errorf("latest revision %q %v", sha, err)
	}
}
