package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Open sign-up (anyone may register in Keycloak) made two Gitea defaults unsafe
// (2026-12-02):
//
//   - ACCOUNT_LINKING=auto links a Keycloak sign-in to ANY existing local Gitea
//     account with the same email or username. Registering the admin's address
//     (gitea@local.domain) or a bot's name (delivery-<org>) signed the new user
//     in AS that account. `login` makes Gitea ask for the local password first;
//     people have no local account, so their first SSO sign-in still
//     auto-registers.
//   - DEFAULT_ALLOW_CREATE_ORGANIZATION defaults to true, so any signed-in user
//     could create the Gitea organisation a future tenant's slug needs. Only the
//     platform (the Organisation composition's setup Job, as admin) creates them.
//
// Both settings are pinned in the generator's values AND in the rendered
// manifests, because a regeneration from stale values reverts them silently.
func TestGiteaIsSafeForOpenSignUp(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	want := map[string][]string{
		"hack/gitea/values.yaml":    {"ACCOUNT_LINKING: login", "DEFAULT_ALLOW_CREATE_ORGANIZATION: false"},
		"hack/gitea/values-ha.yaml": {"ACCOUNT_LINKING: login", "DEFAULT_ALLOW_CREATE_ORGANIZATION: false"},
		"platform/controllers/adharplatform/resources/gitea/install.yaml":    {"ACCOUNT_LINKING=login", "DEFAULT_ALLOW_CREATE_ORGANIZATION=false"},
		"platform/controllers/adharplatform/resources/gitea/install-ha.yaml": {"ACCOUNT_LINKING=login", "DEFAULT_ALLOW_CREATE_ORGANIZATION=false"},
	}
	for file, needles := range want {
		raw, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		for _, n := range needles {
			if !strings.Contains(s, n) {
				t.Errorf("%s lacks %q; with open sign-up Gitea would link a self-registered account to the admin/bot account, or let anyone take a tenant's organisation name", file, n)
			}
		}
		for _, bad := range []string{"ACCOUNT_LINKING: auto", "ACCOUNT_LINKING=auto", "DEFAULT_ALLOW_CREATE_ORGANIZATION: true", "DEFAULT_ALLOW_CREATE_ORGANIZATION=true"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s carries %q", file, bad)
			}
		}
	}
}
