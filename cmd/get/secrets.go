/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package get

import (
	"adhar-io/adhar/globals"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/platform/logger"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// Seeded Keycloak test users, as they are ACTUALLY addressable at the login page.
//
// The `adhar` realm is created with `registrationEmailAsUsername: true` (see
// security/keycloak/manifests/keycloak-config.yaml — it keeps every identity
// addressable by email). With that setting Keycloak OVERWRITES the submitted
// username with the email when the account is created, so the provisioning
// payload `{"username":"user1","email":"user1@noreply.com"}` produces an account
// whose username is `user1@noreply.com`.
//
// This command used to print `user1`, which cannot authenticate: Keycloak answers
// `user_not_found` and the login page shows the deliberately vague "Invalid
// username or password". Print what actually works.
const (
	keycloakSeedUser1 = "user1@noreply.com"
	keycloakSeedUser2 = "user2@noreply.com"

	// user2's password is generated into its own secret rather than alongside
	// user1's in keycloak-config -- see the comment on the keycloak-user2
	// ExternalSecret in the keycloak package for why they cannot share one.
	keycloakUser2Secret = "keycloak-user2"
)

// The test users exist only on a cluster running the LOCAL profile (2026-12-01):
// security/keycloak's config Job creates them there and, on any other cluster,
// disables an account an earlier release created while it still holds its
// seeded password. Their passwords stay in keycloak-config / keycloak-user2
// everywhere (the generators cannot be split without rotating the Keycloak
// admin and database passwords too), so this command must decide on its own
// whether to print them — by the same rule, read from the same object, as the
// Job's seed_test_users_wanted: the platform ApplicationSet's name.
func localProfileApplicationSets(names []string) bool {
	local := false
	for _, n := range names {
		if strings.HasSuffix(n, "-production") {
			return false
		}
		if strings.HasSuffix(n, "-local") {
			local = true
		}
	}
	return local
}

func isSeedUserEntry(e SecretEntry) bool {
	return e.Username == keycloakSeedUser1 || e.Username == keycloakSeedUser2
}

// hideAbsentSeedUsers drops the test users' rows unless the cluster runs the
// local profile. Anything it cannot read counts as production, like the Job: a
// row too few locally is a nuisance, a printed platform-admin credential for an
// account that should not exist is not.
func hideAbsentSeedUsers(clientset kubernetes.Interface, entries []SecretEntry) []SecretEntry {
	has := false
	for _, e := range entries {
		has = has || isSeedUserEntry(e)
	}
	if !has || localProfileApplicationSets(platformApplicationSetNames(clientset)) {
		return entries
	}
	out := make([]SecretEntry, 0, len(entries))
	for _, e := range entries {
		if !isSeedUserEntry(e) {
			out = append(out, e)
		}
	}
	logger.Info("Keycloak test users (user1/user2) exist only on the local profile; sign in with a real account, or as the Keycloak admin to create one")
	return out
}

func platformApplicationSetNames(clientset kubernetes.Interface) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := clientset.CoreV1().RESTClient().Get().
		AbsPath("/apis/argoproj.io/v1alpha1/namespaces", globals.AdharSystemNamespace, "applicationsets").
		DoRaw(ctx)
	if err != nil {
		return nil
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	names := make([]string, 0, len(list.Items))
	for _, it := range list.Items {
		names = append(names, it.Metadata.Name)
	}
	return names
}

// secretsCmd represents the secrets command
var secretsCmd = &cobra.Command{
	Use:   "secrets",
	Short: "Get platform secrets and credentials",
	Long: `Get platform secrets and credentials for various services.

This command retrieves and displays:
• ArgoCD admin credentials
• Gitea admin credentials
• Keycloak admin credentials
• Database credentials
• API tokens and keys

By default only the credentials needed to sign in to the platform are shown
(ArgoCD, Gitea, the Keycloak admin and, on the local profile only, the
Keycloak test users). Pass --all for every
credential in the cluster, including each package's databases and API tokens.

Examples:
  adhar get secrets                    # The credentials needed to sign in
  adhar get secrets --all             # Every credential in the cluster
  adhar get secrets -p argocd         # Get ArgoCD specific secrets
  adhar get secrets -p gitea          # Get Gitea specific secrets
  adhar get secrets -p keycloak       # Get Keycloak specific secrets`,
	RunE: runGetSecrets,
}

var (
	provider string
	showAll  bool
	debug    bool
)

func init() {
	secretsCmd.Flags().StringVarP(&provider, "provider", "p", "", "Filter secrets by provider (argocd, gitea, keycloak, adhar-console, openbao, vault, postgres, redis, harbor, rustfs)")
	secretsCmd.Flags().BoolVarP(&showAll, "all", "a", false, "Show all secrets including system ones")
	secretsCmd.Flags().BoolVarP(&debug, "debug", "d", false, "Show debug information about secret keys")
}

// providerConfig defines where to look for each provider's secrets
type providerConfig struct {
	namespaces []string // namespaces to search
	patterns   []string // secret name patterns to match
}

// essentialProviders are shown by default with `adhar get secrets`
// The console has no password of its own: users log in through Keycloak SSO
// (user1/user2 above on the local profile), so its OIDC client secret is not listed by default —
// `-p adhar-console` shows it for operators who need the client credential.
var essentialProviders = []string{"argocd", "gitea", "keycloak-admin", "keycloak-user"}

// knownProviders maps provider names to their search configuration.
// "keycloak-admin" and "keycloak-user" both read keycloak-config but extract different fields.
// "keycloak" as a -p filter returns both.
// All platform packages deploy into adhar-system.
//
//nolint:goconst // provider names and secret patterns repeat by design in this lookup table
var knownProviders = map[string]providerConfig{
	"argocd":         {namespaces: []string{"adhar-system"}, patterns: []string{"argocd-initial-admin-secret"}},
	"gitea":          {namespaces: []string{"adhar-system"}, patterns: []string{"gitea-admin-credentials"}},
	"keycloak-admin": {namespaces: []string{"adhar-system"}, patterns: []string{"keycloak-config"}},
	// keycloak-user2 must be listed explicitly: patterns match by substring, and
	// the seed users' passwords live in DIFFERENT secrets (user1 in
	// keycloak-config, user2 in keycloak-user2 — see the ExternalSecret comment
	// in the keycloak package), so "keycloak-config" alone silently drops user2.
	"keycloak-user": {namespaces: []string{"adhar-system"}, patterns: []string{"keycloak-config", keycloakUser2Secret}},
	"keycloak":      {namespaces: []string{"adhar-system"}, patterns: []string{"keycloak-config", "keycloak-clients", keycloakUser2Secret}},
	// The Adhar Console's own SSO client (id + secret) — the confidential
	// Keycloak client the console authenticates with. Shown by default so
	// operators can see the console is wired and grab the client secret.
	"adhar-console": {namespaces: []string{"adhar-system"}, patterns: []string{"keycloak-clients"}},
	"vault":         {namespaces: []string{"adhar-system"}, patterns: []string{"vault-keys", "vault-unseal-keys", "vault-root-token"}},
	// OpenBao is the platform's production secrets backend (the `vault` package is
	// disabled), so its unseal keys and root token are the ones an operator
	// actually needs — and they were not listed at all.
	"openbao":  {namespaces: []string{"adhar-system"}, patterns: []string{"openbao-keys", "openbao-unseal-keys", "openbao-root-token", "openbao-init"}},
	"postgres": {namespaces: []string{"adhar-system"}, patterns: []string{"postgres", "postgresql"}},
	"redis":    {namespaces: []string{"adhar-system"}, patterns: []string{"redis"}},
	"harbor":   {namespaces: []string{"adhar-system"}, patterns: []string{"harbor-admin", "harbor-core"}},
	"rustfs":   {namespaces: []string{"adhar-system"}, patterns: []string{"root-creds"}},
}

func runGetSecrets(cmd *cobra.Command, args []string) error {
	logger.Info("Retrieving platform secrets...")

	clientset, err := getKubernetesClient()
	if err != nil {
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		return helpers.FriendlyError(fmt.Errorf("could not connect to the cluster: %w", err),
			"Is the cluster running? Try: adhar up")
	}

	if provider != "" {
		return getProviderSecrets(clientset, strings.ToLower(provider))
	}
	return getAllPlatformSecrets(clientset)
}

func getKubernetesClient() (*kubernetes.Clientset, error) {
	kubeconfig := clientcmd.NewDefaultClientConfigLoadingRules().GetDefaultFilename()
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("failed to load kubeconfig: %w", err)
	}
	return kubernetes.NewForConfig(config)
}

// getProviderSecrets retrieves secrets for a specific provider
func getProviderSecrets(clientset *kubernetes.Clientset, providerName string) error {
	if _, exists := knownProviders[providerName]; !exists {
		// Not a built-in: any package that labels its credential Secret
		// adhar.io/cli-secret=true + adhar.io/package-name=<name> is served here.
		if entries := labelledPackageEntries(clientset, providerName); len(entries) > 0 {
			return displaySecretEntries(entries, providerName)
		}
		available := []string{"argocd", "gitea", "keycloak", "adhar-console", "openbao", "vault", "postgres", "redis", "harbor", "rustfs"}
		available = append(available, labelledPackageNames(clientset)...)
		return fmt.Errorf("unknown provider %q (available: %s)", providerName, strings.Join(available, ", "))
	}

	// "keycloak" expands to both admin and user
	names := []string{providerName}
	if providerName == "keycloak" {
		names = []string{"keycloak-admin", "keycloak-user", "keycloak"}
	}
	entries := hideAbsentSeedUsers(clientset, resolveSecrets(clientset, names))

	if len(entries) == 0 {
		logger.Info(fmt.Sprintf("No secrets found for provider: %s", providerName))
		return nil
	}

	return displaySecretEntries(entries, providerName)
}

// getAllPlatformSecrets retrieves admin credentials for core services.
// By default only shows ArgoCD, Gitea, Keycloak admin + user. Use --all for everything.
func getAllPlatformSecrets(clientset *kubernetes.Clientset) error {
	providers := essentialProviders
	if showAll {
		providers = make([]string, 0, len(knownProviders))
		for name := range knownProviders {
			providers = append(providers, name)
		}
	}

	entries := resolveSecrets(clientset, providers)
	if showAll {
		entries = append(entries, labelledPackageEntries(clientset, "")...)
		// …and everything neither the registry nor the label covers, so `--all`
		// means all. Without this the flag reported a small, arbitrary subset.
		seen := map[string]bool{}
		for _, e := range entries {
			seen[e.Service] = true
		}
		entries = append(entries, discoveredCredentialEntries(clientset, seen)...)
	}
	entries = hideAbsentSeedUsers(clientset, entries)

	if len(entries) == 0 {
		logger.Info("No platform secrets found")
		return nil
	}

	label := "platform"
	if showAll {
		label = "all"
	}
	return displaySecretEntries(entries, label)
}

// resolveSecrets collects secrets for given provider names and extracts credential entries
func resolveSecrets(clientset *kubernetes.Clientset, providerNames []string) []SecretEntry {
	var entries []SecretEntry
	seen := make(map[string]bool)

	for _, name := range providerNames {
		cfg, ok := knownProviders[name]
		if !ok {
			continue
		}

		secrets := collectSecrets(clientset, cfg.namespaces, cfg.patterns)

		// Gitea: add virtual secret from deployment env vars
		if name == "gitea" {
			if s := buildGiteaAdminSecret(clientset); s != nil {
				secrets = append(secrets, *s)
			}
		}

		for _, secret := range secrets {
			for _, entry := range extractEntries(name, secret) {
				key := entry.Service + "/" + entry.Username
				if !seen[key] {
					seen[key] = true
					entries = append(entries, entry)
				}
			}
		}
	}

	return entries
}

// collectSecrets searches namespaces for secrets matching the given name patterns
func collectSecrets(clientset *kubernetes.Clientset, namespaces, patterns []string) []corev1.Secret {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var result []corev1.Secret
	for _, ns := range namespaces {
		secrets, err := clientset.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			logger.Debugf("Failed to list secrets in namespace %s: %v", ns, err)
			continue
		}
		for _, secret := range secrets.Items {
			if matchesAny(secret.Name, patterns) {
				result = append(result, secret)
			}
		}
	}
	return result
}

// matchesAny returns true if name contains any of the patterns
func matchesAny(name string, patterns []string) bool {
	lower := strings.ToLower(name)
	for _, p := range patterns {
		if strings.Contains(lower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// buildGiteaAdminSecret returns the Gitea admin credentials as a virtual
// secret. The platform's gitea-credential Secret is authoritative — it holds
// the password actually in force (production clusters rotate the bootstrap
// password, so the deployment's env var is stale there); the deployment env
// vars are only a fallback for clusters that predate that Secret.
func buildGiteaAdminSecret(clientset *kubernetes.Clientset) *corev1.Secret {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if s, err := clientset.CoreV1().Secrets("adhar-system").Get(ctx, "gitea-credential", metav1.GetOptions{}); err == nil &&
		len(s.Data["username"]) > 0 && len(s.Data["password"]) > 0 {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "gitea-admin-credentials", Namespace: "adhar-system"},
			Data:       map[string][]byte{"username": s.Data["username"], "password": s.Data["password"]},
		}
	}

	deployments, err := clientset.AppsV1().Deployments("adhar-system").List(ctx, metav1.ListOptions{
		LabelSelector: "app=gitea",
	})
	if err != nil || len(deployments.Items) == 0 {
		return nil
	}

	var username, password string
	// Search all containers (init + main) for credentials
	allContainers := append(deployments.Items[0].Spec.Template.Spec.InitContainers,
		deployments.Items[0].Spec.Template.Spec.Containers...)
	for _, c := range allContainers {
		for _, env := range c.Env {
			switch env.Name {
			case "GITEA_ADMIN_USERNAME":
				username = env.Value
			case "GITEA_ADMIN_PASSWORD":
				password = env.Value
			}
		}
	}

	if username == "" || password == "" {
		return nil
	}

	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gitea-admin-credentials",
			Namespace: "adhar-system",
		},
		Data: map[string][]byte{
			"username": []byte(username),
			"password": []byte(password),
		},
	}
}

// SecretEntry is a single row in the output table.
//
// The json tags are the machine-readable contract for `-o json|yaml`. Icon is
// decorative, so it is omitted rather than baked into a consumer's expectations.
type SecretEntry struct {
	Icon     string `json:"-" yaml:"-"`
	Service  string `json:"service" yaml:"service"`
	Username string `json:"username" yaml:"username"`
	Password string `json:"password" yaml:"password"`
}

// extractEntries converts a K8s secret into one or more display entries based on provider context
func extractEntries(providerName string, secret corev1.Secret) []SecretEntry {
	switch providerName {
	case "argocd":
		if strings.Contains(secret.Name, "argocd-initial-admin-secret") {
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "ArgoCD",
				Username: "admin", Password: string(secret.Data["password"]),
			}}
		}
	case "gitea":
		if strings.Contains(secret.Name, "gitea-admin") {
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "Gitea",
				Username: string(secret.Data["username"]), Password: string(secret.Data["password"]),
			}}
		}
	case "adhar-console":
		// Only the secret that actually carries the console client (name-pattern
		// matching also catches e.g. keycloak-clients-* helper secrets, and an
		// empty entry would win the de-duplication over the real one).
		if strings.Contains(secret.Name, "keycloak-clients") && len(secret.Data["ADHAR_CONSOLE_CLIENT_SECRET"]) > 0 {
			id := string(secret.Data["ADHAR_CONSOLE_CLIENT_ID"])
			if id == "" {
				id = "adhar-console"
			}
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "Adhar Console OIDC client (not a login)",
				Username: id, Password: string(secret.Data["ADHAR_CONSOLE_CLIENT_SECRET"]),
			}}
		}
	case "keycloak-admin":
		if strings.Contains(secret.Name, "keycloak-config") {
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "Keycloak (admin)",
				Username: "adhar-admin", Password: string(secret.Data["KEYCLOAK_ADMIN_PASSWORD"]),
			}}
		}
	case "keycloak-user":
		// The two seed users hold SEPARATE passwords in SEPARATE secrets --
		// keycloak-config for user1, keycloak-user2 for user2 -- so each secret
		// contributes only its own row. Matching keycloak-user2 first matters:
		// its name contains neither "keycloak-config" nor "keycloak-clients",
		// but a looser test would have caught it in the wrong branch.
		if secret.Name == keycloakUser2Secret {
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "Keycloak user2 (developer)",
				Username: keycloakSeedUser2, Password: string(secret.Data["USER_PASSWORD"]),
			}}
		}
		if strings.Contains(secret.Name, "keycloak-config") {
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "Keycloak user1 (admin)",
				Username: keycloakSeedUser1, Password: string(secret.Data["USER_PASSWORD"]),
			}}
		}
	case "keycloak":
		// When using -p keycloak, return both admin + users + clients
		var entries []SecretEntry
		if secret.Name == keycloakUser2Secret {
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "Keycloak user2 (developer)",
				Username: keycloakSeedUser2, Password: string(secret.Data["USER_PASSWORD"]),
			}}
		}
		if strings.Contains(secret.Name, "keycloak-config") {
			entries = append(entries, SecretEntry{
				Icon: helpers.IconSecurity, Service: "Keycloak (admin)",
				Username: "adhar-admin", Password: string(secret.Data["KEYCLOAK_ADMIN_PASSWORD"]),
			}, SecretEntry{
				Icon: helpers.IconSecurity, Service: "Keycloak user1 (admin)",
				Username: keycloakSeedUser1, Password: string(secret.Data["USER_PASSWORD"]),
			})
		}
		if strings.Contains(secret.Name, "keycloak-clients") {
			entries = append(entries, SecretEntry{
				Icon: helpers.IconSecurity, Service: "Keycloak (adhar-console)",
				Username: string(secret.Data["ADHAR_CONSOLE_CLIENT_ID"]),
				Password: string(secret.Data["ADHAR_CONSOLE_CLIENT_SECRET"]),
			})
		}
		return entries
	case "harbor":
		if strings.Contains(secret.Name, "harbor-admin") {
			return []SecretEntry{{Icon: helpers.IconSecurity, Service: "Harbor", Username: "admin", Password: string(secret.Data["HARBOR_ADMIN_PASSWORD"])}}
		}
		if strings.Contains(secret.Name, "harbor-core") {
			return []SecretEntry{{Icon: helpers.IconSecurity, Service: "Harbor (core)", Username: "harbor", Password: string(secret.Data["secret"])}}
		}
	case "rustfs":
		if strings.Contains(secret.Name, "root-creds") {
			return []SecretEntry{{
				Icon: helpers.IconSecurity, Service: "RustFS (S3/console)",
				Username: string(secret.Data["RUSTFS_ACCESS_KEY"]),
				Password: string(secret.Data["RUSTFS_SECRET_KEY"]),
			}}
		}
	case "postgres":
		entry := SecretEntry{Icon: helpers.IconSecurity, Service: "PostgreSQL (" + secret.Namespace + ")"}
		if p, ok := secret.Data["postgres-password"]; ok {
			entry.Username = "postgres"
			entry.Password = string(p)
		} else if p, ok := secret.Data["password"]; ok {
			entry.Username = string(secret.Data["username"])
			entry.Password = string(p)
		}
		if entry.Password != "" {
			return []SecretEntry{entry}
		}
	case "redis":
		if p, ok := secret.Data["auth"]; ok {
			return []SecretEntry{{Icon: helpers.IconSecurity, Service: "Redis", Username: "default", Password: string(p)}}
		}
		if p, ok := secret.Data["password"]; ok {
			return []SecretEntry{{Icon: helpers.IconSecurity, Service: "Redis", Username: "default", Password: string(p)}}
		}
	case "vault":
		entry := SecretEntry{Icon: helpers.IconSecurity, Service: "Vault (root token — UI/CLI 'Token' login)"}
		if p, ok := secret.Data["root-token"]; ok {
			entry.Username = "root"
			entry.Password = string(p)
		}
		// The vault package's bootstrap job stores the whole init response
		// (root token + unseal key) as JSON under init.json in vault-keys.
		if entry.Password == "" {
			var initResp struct {
				RootToken string `json:"root_token"`
			}
			if err := json.Unmarshal(secret.Data["init.json"], &initResp); err == nil && initResp.RootToken != "" {
				entry.Username = "root"
				entry.Password = initResp.RootToken
			}
		}
		if entry.Password != "" {
			return []SecretEntry{entry}
		}
	}

	// Generic fallback
	entry := SecretEntry{Icon: helpers.IconSecurity, Service: secret.Name}
	for _, k := range []string{"username", "user", "admin-user", "login"} {
		if v, ok := secret.Data[k]; ok && len(v) > 0 {
			entry.Username = string(v)
			break
		}
	}
	for _, k := range []string{"password", "pass", "secret", "token", "key", "auth"} {
		if v, ok := secret.Data[k]; ok && len(v) > 0 {
			entry.Password = string(v)
			break
		}
	}
	if entry.Username != "" || entry.Password != "" {
		return []SecretEntry{entry}
	}
	return nil
}

// displaySecretEntries renders the entries as a clean table
func displaySecretEntries(entries []SecretEntry, label string) error {
	// `get secrets` was the one `get` subcommand that declared the inherited
	// -o/--output flag and then ignored it, so `-o json` silently printed the
	// human table. Honour it the same way status/apps/environments do.
	switch outputFormat {
	case "json":
		return helpers.PrintJSON(entries)
	case "yaml":
		return helpers.PrintYAML(entries)
	}

	logger.Info(fmt.Sprintf("Found %d credential(s) for %s\n", len(entries), label))

	// The shared aligned table (cmd/helpers/table.go): one implementation for
	// every table in the CLI, sized by display width. Nothing is truncated here
	// — a credential you cannot read in full is useless — so the table is given
	// a budget wide enough for its own content.
	// Nested (the panel supplies the gutter) and Unbounded: a credential you
	// cannot read in full is useless, so nothing here is ever shortened.
	//
	// This used to compute its own budget wide enough to avoid truncation, which
	// meant the caller had to know the table's internal arithmetic — and when
	// the table began charging the gutter to that budget, every password lost
	// its last two characters to an ellipsis. `Unbounded()` states the intent
	// instead of restating the sum.
	t := helpers.NewTable("SERVICE", "USERNAME", "PASSWORD").Nested().Unbounded()
	for _, e := range entries {
		t.Row(helpers.IconSecurity+" "+e.Service, orDash(e.Username), orDash(e.Password))
	}

	fmt.Println(helpers.BorderStyle.Width(t.Width() + 4).Render(t.Render()))
	fmt.Println()
	return nil
}

// Package-provided credentials: a package ships its admin credentials as a
// Secret labelled adhar.io/cli-secret="true" and adhar.io/package-name=<pkg>
// with `username`/`password` keys (email/passwords for apps whose login is
// their own, e.g. Plane, Airbyte). Nothing here needs a code change per app.
const (
	cliSecretLabel   = "adhar.io/cli-secret"
	packageNameLabel = "adhar.io/package-name"
)

func listLabelledSecrets(clientset *kubernetes.Clientset) []corev1.Secret {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	list, err := clientset.CoreV1().Secrets("").List(ctx, metav1.ListOptions{LabelSelector: cliSecretLabel + "=true"})
	if err != nil {
		logger.Debugf("Failed to list package credential secrets: %v", err)
		return nil
	}
	return list.Items
}

// labelledPackageNames returns the distinct package names that ship
// CLI-visible credentials.
func labelledPackageNames(clientset *kubernetes.Clientset) []string {
	seen := map[string]bool{}
	var names []string
	for _, s := range listLabelledSecrets(clientset) {
		if n := s.Labels[packageNameLabel]; n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// labelledPackageEntries turns the labelled Secrets (optionally of one package)
// into display entries. A Secret without a username key is shown by its
// password-like key only when it is the sole credential (tokens).
func labelledPackageEntries(clientset *kubernetes.Clientset, pkg string) []SecretEntry {
	var entries []SecretEntry
	for _, s := range listLabelledSecrets(clientset) {
		name := s.Labels[packageNameLabel]
		if name == "" || (pkg != "" && name != pkg) {
			continue
		}
		user := firstKey(s, "username", "user", "email", "instance-admin-email", "rootUser", "admin-user")
		pass := firstKey(s, "password", "instance-admin-password", "rootPassword", "admin-password", "token")
		if pass == "" {
			continue
		}
		service := name
		if len(listLabelledSecretsOf(clientset, name)) > 1 {
			service = name + " (" + s.Name + ")"
		}
		entries = append(entries, SecretEntry{Icon: helpers.IconSecurity, Service: service, Username: user, Password: pass})
	}
	return entries
}

func listLabelledSecretsOf(clientset *kubernetes.Clientset, pkg string) []corev1.Secret {
	var out []corev1.Secret
	for _, s := range listLabelledSecrets(clientset) {
		if s.Labels[packageNameLabel] == pkg {
			out = append(out, s)
		}
	}
	return out
}

func firstKey(s corev1.Secret, keys ...string) string {
	for _, k := range keys {
		if v, ok := s.Data[k]; ok && len(v) > 0 {
			return string(v)
		}
	}
	return ""
}

// nonCredentialSecretTypes never hold an operator-facing credential, whatever
// keys they carry.
var nonCredentialSecretTypes = map[corev1.SecretType]bool{
	corev1.SecretTypeServiceAccountToken: true,
	corev1.SecretTypeTLS:                 true,
	corev1.SecretTypeDockerConfigJson:    true,
	corev1.SecretTypeDockercfg:           true,
	corev1.SecretTypeSSHAuth:             true,
	"helm.sh/release.v1":                 true,
}

// discoveredCredentialEntries finds credential-bearing Secrets that neither the
// hand-written registry nor the `adhar.io/cli-secret` label covers.
//
// Both of those mechanisms under-report badly. The registry lists thirteen
// providers; the label is applied by fourteen files across seventy-five enabled
// packages. So `adhar get secrets --all` silently omitted the credentials for
// most of the platform — Grafana, Nexus, OpenSearch, Kafka, RabbitMQ, Trino,
// Headlamp, MongoDB and the rest — while the command's own help said it returned
// "all platform secrets". Maintaining a registry entry per package would drift
// the moment a package was added; reading the cluster cannot.
//
// `skip` carries the Secret names already reported, so a credential is never
// listed twice.
func discoveredCredentialEntries(clientset *kubernetes.Clientset, skip map[string]bool) []SecretEntry {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	list, err := clientset.CoreV1().Secrets(globals.AdharSystemNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		logger.Debugf("Failed to list secrets for credential discovery: %v", err)
		return nil
	}

	var entries []SecretEntry
	for i := range list.Items {
		s := list.Items[i]
		if nonCredentialSecretTypes[s.Type] || skip[s.Name] {
			continue
		}
		// An ExternalSecret's own bookkeeping, and Kubernetes' bound-token
		// secrets, are not credentials anyone signs in with.
		if strings.HasPrefix(s.Name, "sh.helm.release.") || strings.HasSuffix(s.Name, "-token") && s.Type == corev1.SecretTypeOpaque && len(s.Data) == 1 {
			continue
		}
		user := firstKey(s, "username", "user", "email", "instance-admin-email", "rootUser", "admin-user", "adminUser")
		pass := firstKey(s, "password", "admin-password", "adminPassword", "instance-admin-password",
			"rootPassword", "root-password", "postgres-password", "mysql-root-password",
			"admin-token", "api-token", "access-token", "token")
		if pass == "" {
			continue
		}
		entries = append(entries, SecretEntry{
			Icon:     helpers.IconSecurity,
			Service:  s.Name,
			Username: user,
			Password: pass,
		})
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].Service < entries[b].Service })
	return entries
}
