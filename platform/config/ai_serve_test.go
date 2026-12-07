package config

import (
	"strings"
	"testing"
)

// globalSettings.ai.models.serve: auto (default), interactive, background.
func TestResolvedServe(t *testing.T) {
	for in, want := range map[string]string{"": AIServeAuto, "auto": AIServeAuto, "Interactive": AIServeInteractive, " background ": AIServeBackground, "nonsense": AIServeAuto} {
		a := &AIConfig{Models: &AIModelsConfig{Serve: in}}
		if got := a.ResolvedServe(); got != want {
			t.Errorf("serve %q resolved to %q, want %q", in, got, want)
		}
	}
	if (*AIConfig)(nil).ResolvedServe() != AIServeAuto || (&AIConfig{}).ResolvedServe() != AIServeAuto {
		t.Error("an absent ai block is serve: auto")
	}
}

// An unknown serve value is refused, and so is `background` with the external
// provider explicitly disabled (it would send the console nowhere). No external
// block at all is accepted: a key in ADHAR_AI_LLM_API_KEY turns it on.
func TestValidateAIConfigChecksServe(t *testing.T) {
	off := &AIExternalConfig{Enabled: false}
	on := &AIExternalConfig{Enabled: true, Provider: "openrouter"}
	for _, c := range []struct {
		serve    string
		external *AIExternalConfig
		refuse   string
	}{
		{"", nil, ""},
		{"auto", off, ""},
		{"interactive", off, ""},
		{"background", on, ""},
		{"background", nil, ""},
		{"background", off, "external.enabled is false"},
		{"sometimes", on, "serve must be auto, interactive or background"},
	} {
		errs := ValidateAIConfig(&AIConfig{Models: &AIModelsConfig{Serve: c.serve}, External: c.external})
		var msgs []string
		for _, e := range errs {
			msgs = append(msgs, e.field+": "+e.msg)
		}
		got := strings.Join(msgs, "; ")
		if (c.refuse == "") != (got == "") || !strings.Contains(got, c.refuse) {
			t.Errorf("serve %q external %+v: errors %q, want %q", c.serve, c.external, got, c.refuse)
		}
	}
}
