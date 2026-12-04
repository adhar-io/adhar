package modelcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPHub reads the Hugging Face Hub's public model API:
//
//	GET {BaseURL}/api/models/{repo}/revision/{revision}?blobs=true
//
// 200 → the repository at that revision (gated, cardData.license,
// config.architectures, siblings with sizes); 404 → the revision does not
// exist; 401 → the repository does not exist or is private (the Hub answers
// both the same way without a token, deliberately). Measured 2026-12-05.
type HTTPHub struct {
	// BaseURL defaults to https://huggingface.co.
	BaseURL string
	// Token, when set, is sent as a bearer: a private repository is then
	// readable, and a gated one reports its files. Never logged.
	Token  string
	Client *http.Client
}

// NewHTTPHub is a Hub with a short timeout: a check that hangs on a slow
// network would hold `adhar up` hostage for an advisory result.
func NewHTTPHub(token string) *HTTPHub {
	return &HTTPHub{Token: token, Client: &http.Client{Timeout: 15 * time.Second}}
}

type hubModel struct {
	SHA      string          `json:"sha"`
	Gated    json.RawMessage `json:"gated"`
	CardData *struct {
		License json.RawMessage `json:"license"`
	} `json:"cardData"`
	Config *struct {
		Architectures []string `json:"architectures"`
	} `json:"config"`
	Siblings []struct {
		RFilename string `json:"rfilename"`
		Size      *int64 `json:"size"`
	} `json:"siblings"`
}

// Repo implements Hub.
func (h *HTTPHub) Repo(ctx context.Context, repo, revision string) (RepoInfo, error) {
	base := strings.TrimRight(h.BaseURL, "/")
	if base == "" {
		base = "https://huggingface.co"
	}
	u := fmt.Sprintf("%s/api/models/%s/revision/%s?blobs=true", base, repo, url.PathEscape(revision))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return RepoInfo{}, err
	}
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return RepoInfo{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return RepoInfo{}, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		if h.Token == "" || resp.StatusCode == http.StatusUnauthorized {
			return RepoInfo{}, ErrRepoNotFound
		}
		return RepoInfo{}, fmt.Errorf("hugging face answered %d for %s", resp.StatusCode, repo)
	case http.StatusNotFound:
		return RepoInfo{}, ErrRevisionNotFound
	default:
		return RepoInfo{}, fmt.Errorf("hugging face answered %d for %s", resp.StatusCode, repo)
	}
	var m hubModel
	if err := json.Unmarshal(body, &m); err != nil {
		return RepoInfo{}, fmt.Errorf("reading hugging face metadata for %s: %w", repo, err)
	}
	info := RepoInfo{Files: map[string]int64{}}
	// `gated` is false, or the gating mode ("auto", "manual").
	var g any
	if len(m.Gated) > 0 && json.Unmarshal(m.Gated, &g) == nil {
		switch v := g.(type) {
		case bool:
			info.Gated = v
		case string:
			info.Gated = v != "" && v != "false"
		}
	}
	if m.CardData != nil && len(m.CardData.License) > 0 {
		var l any
		if json.Unmarshal(m.CardData.License, &l) == nil {
			switch v := l.(type) {
			case string:
				info.License = v
			case []any:
				var parts []string
				for _, p := range v {
					parts = append(parts, fmt.Sprint(p))
				}
				info.License = strings.Join(parts, ",")
			}
		}
	}
	if m.Config != nil {
		info.Architectures = m.Config.Architectures
	}
	for _, sb := range m.Siblings {
		size := int64(-1)
		if sb.Size != nil {
			size = *sb.Size
		}
		info.Files[sb.RFilename] = size
	}
	return info, nil
}

// RevisionResolver pins a repository's current revision (the commit SHA its
// default branch points at). HTTPHub implements it; `adhar ai models add`
// uses it when no --revision is given, because a model is always pinned.
type RevisionResolver interface {
	LatestRevision(ctx context.Context, repo string) (string, error)
}

// LatestRevision implements RevisionResolver: GET /api/models/{repo} → sha.
func (h *HTTPHub) LatestRevision(ctx context.Context, repo string) (string, error) {
	base := strings.TrimRight(h.BaseURL, "/")
	if base == "" {
		base = "https://huggingface.co"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/models/%s", base, repo), nil)
	if err != nil {
		return "", err
	}
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound {
		return "", ErrRepoNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("hugging face answered %d for %s", resp.StatusCode, repo)
	}
	var m struct {
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&m); err != nil {
		return "", err
	}
	if len(m.SHA) != 40 {
		return "", fmt.Errorf("hugging face returned no commit for %s", repo)
	}
	return m.SHA, nil
}
