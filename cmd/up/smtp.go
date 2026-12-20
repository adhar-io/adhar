package up

import (
	"context"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
	pfactory "adhar-io/adhar/platform/providers"
)

// SMTPSecretName is the Secret Keycloak's realm smtpServer and the Console's
// mail both follow (keycloak-config.yaml `# >>> smtp`, console smtp-config.ts).
// Its name, namespace and keys are a contract with both: change none of them.
const SMTPSecretName = "adhar-smtp"

// preflightSMTP resolves globalSettings.smtp, password included, before
// anything is built: a username whose password is in no source, or a file that
// cannot be read, would otherwise surface as a warning forty minutes into the
// bring-up — or as an invitation that silently never arrives.
func preflightSMTP(cfg *config.Config) error {
	if cfg == nil || cfg.GlobalSettings.SMTP == nil {
		return nil
	}
	if _, _, err := config.SMTPSecretData(cfg.GlobalSettings.SMTP); err != nil {
		return fmt.Errorf("outgoing mail (globalSettings.smtp): %w", err)
	}
	return nil
}

// ensureSMTPSecret writes globalSettings.smtp into Secret adhar-system/adhar-smtp.
// With no block it does nothing, so mail configured in Console → Settings →
// Email survives every `adhar up`; with one, the configuration is the source
// of truth and each run re-applies it. Keycloak picks the Secret up within five
// minutes (keycloak-client-reconcile) and the Console on its next message.
//
// The Secret holds exactly the contract's eight keys and nothing else, so a
// key the Console wrote earlier cannot outlive the configuration. The password
// goes from the operator's file or environment into this one Secret only; the
// log line names its source, never the value.
func ensureSMTPSecret(ctx context.Context, c client.Client, cfg *config.Config) error {
	if cfg == nil || cfg.GlobalSettings.SMTP == nil {
		return nil
	}
	fields, source, err := config.SMTPSecretData(cfg.GlobalSettings.SMTP)
	if err != nil {
		return fmt.Errorf("outgoing mail (globalSettings.smtp): %w", err)
	}
	data := make(map[string][]byte, len(fields))
	for k, v := range fields {
		data[k] = []byte(v)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SMTPSecretName, Namespace: globals.AdharSystemNamespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels["app.kubernetes.io/managed-by"] = "adhar-cli"
		secret.Labels["adhar.io/contract"] = "smtp"
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations["adhar.io/purpose"] = "outgoing mail from globalSettings.smtp; re-applied by every adhar up"
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = data
		return nil
	}); err != nil {
		return fmt.Errorf("writing Secret %s/%s: %w", globals.AdharSystemNamespace, SMTPSecretName, err)
	}
	if fields["enabled"] != "true" {
		logger.Debugf("Outgoing mail disabled by globalSettings.smtp.enabled: false")
		return nil
	}
	auth := "no AUTH"
	if fields["username"] != "" {
		if source == "configuration" {
			source = "the config file"
		}
		auth = "AUTH as " + fields["username"] + ", password from " + source
	}
	logger.Debugf("Outgoing mail: %s:%s (%s, %s), sender %s", fields["host"], fields["port"], fields["security"], auth, fields["from"])
	return nil
}

// mailBlocker records why the configured mail cannot leave the cluster, so the
// closing output says it next to the URLs; "" when nothing is known to stop it.
// Until 2026-12-19 the only trace was a WARNING in a Keycloak CronJob's log,
// while `adhar up` ended in success and no mail ever arrived.
var mailBlocker string

// mailBlockerFor judges globalSettings.smtp against the environment's cloud. A
// provided cluster's provider names the cloud hosting its DNS zone, not where
// it runs, so nothing is known about its network and nothing is said.
func mailBlockerFor(cfg *config.Config, envConfig *config.ResolvedEnvironmentConfig) string {
	if cfg == nil || cfg.GlobalSettings.SMTP == nil || envConfig == nil {
		return ""
	}
	if mode, err := pfactory.EnvironmentClusterMode(envConfig); err == nil && mode == pfactory.ClusterModeProvided {
		return ""
	}
	return cfg.GlobalSettings.SMTP.BlockedPortReason(envProviderName(envConfig))
}

// printMailBlocker tells the operator mail will not be delivered, and the two
// ways out of it.
func printMailBlocker(w io.Writer, reason string) {
	if reason == "" {
		return
	}
	_, _ = fmt.Fprintf(w, "  %s\n", helpers.WarningStyle.Render("▲ The platform will probably not be able to send email"))
	_, _ = fmt.Fprintf(w, "   why: %s\n", reason)
	_, _ = fmt.Fprintf(w, "   fix: ask the cloud to lift the block for your account, or use a mail provider that\n")
	_, _ = fmt.Fprintf(w, "        also listens on 2525 (SendGrid, Mailgun, Brevo, Postmark) or 2587 (Amazon SES)\n")
	_, _ = fmt.Fprintf(w, "        in globalSettings.smtp, then run adhar up again.\n")
	_, _ = fmt.Fprintf(w, "   Until then sign-up works without email verification and invitations are not mailed.\n")
	_, _ = fmt.Fprintf(w, "   Check it in Console → Settings → Email, \"Send test\".\n\n")
}
