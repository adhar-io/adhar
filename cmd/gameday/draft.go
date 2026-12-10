package gameday

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"adhar-io/adhar/cmd/auth"
	gd "adhar-io/adhar/platform/gameday"
)

var (
	draftIncident   string
	draftIncidentID string
	draftApp        string
	draftEnv        string
	draftEndpoint   string
	draftModel      string
	draftOut        string
)

// draftCmd (G3) turns a post-mortem into a DRAFT plan. It writes a file (or
// stdout) and never applies or runs anything: a person reviews, edits and
// applies it with `plan apply`, and the platform validates it like any plan.
var draftCmd = &cobra.Command{
	Use:   "draft --from-incident FILE --app APP NAME",
	Short: "Draft a plan from an incident post-mortem with the platform model (writes a file, never runs)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ns, err := needNamespace()
		if err != nil {
			return err
		}
		if draftApp == "" {
			return fmt.Errorf("--app names the application the incident was about")
		}
		text, err := readIncident(draftIncident)
		if err != nil {
			return err
		}
		cl, err := connect()
		if err != nil {
			return err
		}
		c := ctxOf(cmd)
		cm, err := cl.kube.CoreV1().ConfigMaps(gd.PlatformNamespace).Get(c, gd.CatalogueConfigMap, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading the catalogue: %w", err)
		}
		cat, err := gd.ParseCatalogue(cm.Data)
		if err != nil {
			return err
		}
		req := gd.DraftRequest{Incident: text, App: draftApp, Environment: draftEnv, Catalogue: cat}
		answer, err := complete(c, gd.DraftSystemPrompt(cat), gd.DraftUserPrompt(req))
		if err != nil {
			return err
		}
		obj, notes, err := gd.ParseDraft(answer, req, args[0], ns, draftIncidentID)
		if err != nil {
			return err
		}
		b, err := yaml.Marshal(obj)
		if err != nil {
			return err
		}
		header := "# DRAFT drafted by adhar-ai from an incident; review before `adhar gameday plan apply -f`.\n"
		for _, n := range notes {
			header += "#   " + n + "\n"
		}
		out := header + string(b)
		if draftOut == "" || draftOut == "-" {
			fmt.Print(out)
			return nil
		}
		if err := os.WriteFile(draftOut, []byte(out), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote %s (a draft: nothing was applied)\n", draftOut)
		return nil
	},
}

func readIncident(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("--from-incident names the post-mortem (a file, or - for stdin)")
	}
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("the incident is empty")
	}
	return string(b), nil
}

// complete asks agentgateway's OpenAI-compatible endpoint as the PERSON (their
// platform token): the gateway meters and guards it like any other completion.
func complete(ctx context.Context, system, user string) (string, error) {
	base := firstSet(draftEndpoint, os.Getenv("ADHAR_AI_ENDPOINT"))
	if base == "" {
		return "", fmt.Errorf("set --ai-endpoint or ADHAR_AI_ENDPOINT to the platform's AI gateway (https://ai.<host>/v1), as `adhar ai` uses")
	}
	token, err := auth.PlatformToken(ctx)
	if err != nil {
		return "", fmt.Errorf("a platform sign-in is needed (adhar auth login): %w", err)
	}
	body, _ := json.Marshal(map[string]any{
		"model":       firstSet(draftModel, "local/default"),
		"messages":    []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": user}},
		"temperature": 0.2,
		"max_tokens":  1500,
	})
	url := strings.TrimRight(base, "/")
	if !strings.HasSuffix(url, "/v1") {
		url += "/v1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return "", fmt.Errorf("the AI gateway: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the AI gateway answered %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return "", fmt.Errorf("the AI gateway's answer has no completion")
	}
	return out.Choices[0].Message.Content, nil
}

func init() {
	draftCmd.Flags().StringVar(&draftIncident, "from-incident", "", "The post-mortem: a file, or - for stdin")
	draftCmd.Flags().StringVar(&draftIncidentID, "incident-id", "", "The incident's id, recorded on the draft")
	draftCmd.Flags().StringVar(&draftApp, "app", "", "The application the incident was about")
	draftCmd.Flags().StringVar(&draftEnv, "env", "test", "The environment to rehearse in (never prod in a draft)")
	draftCmd.Flags().StringVar(&draftEndpoint, "ai-endpoint", "", "The AI gateway (default $ADHAR_AI_ENDPOINT)")
	draftCmd.Flags().StringVar(&draftModel, "model", "", "The model (default local/default)")
	draftCmd.Flags().StringVar(&draftOut, "out", "", "Write the draft here (default stdout)")
}
