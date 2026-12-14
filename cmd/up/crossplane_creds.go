package up

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
)

// Crossplane cloud-provider credentials.
//
// The control plane ships a ProviderConfig per cloud
// (platform/controlplane/configuration/providers/cloud/*-providerconfig.yaml),
// each reading its credentials from the Secret `<provider>-credentials` in the
// platform namespace. Nothing in Git carries a credential: the CLI materialises
// the Secret once from the same configuration the cluster itself was created
// with (providers.<name> in config.yaml, then the provider's conventional
// environment variables), exactly like the edge DNS credentials. Without it
// every Cluster / Database on that cloud would sit at
// "credentials not found".

// crossplaneCredentialSecretName returns the Secret name the ProviderConfigs
// reference for a canonical provider name ("" when the provider has none).
func crossplaneCredentialSecretName(provider string) string {
	switch provider {
	case dnsDigitalOcean, dnsAWS, dnsGCP, dnsAzure, dnsCivo:
		return provider + "-credentials"
	default:
		return ""
	}
}

// crossplaneCredentialData assembles the Secret contents each provider's
// ProviderConfig expects (key names are fixed by those manifests).
func crossplaneCredentialData(ctx context.Context, provider string, pc *config.ConfigProviderConfig) (map[string][]byte, error) {
	get := func(cfgVal string, envs ...string) string {
		if v := strings.TrimSpace(cfgVal); v != "" {
			return v
		}
		for _, e := range envs {
			if v := strings.TrimSpace(os.Getenv(e)); v != "" {
				return v
			}
		}
		return ""
	}
	var pcv config.ConfigProviderConfig
	if pc != nil {
		pcv = *pc
	}
	// Case- and separator-insensitive, because the map's keys arrive
	// lower-cased: the exact-case lookup this used to do meant
	// `config.subscriptionId` was never found, `azure-credentials` was never
	// written, and the node autoscaler then could not add a worker at all
	// ("reading azure-credentials: Secret not found") on a cluster whose pods
	// were Pending for capacity.
	extra := func(key string) string {
		return providerConfigString(pcv.Config, key)
	}

	switch provider {
	case dnsDigitalOcean:
		token := get(pcv.Token, "DIGITALOCEAN_TOKEN", "DIGITALOCEAN_ACCESS_TOKEN")
		if token == "" {
			return nil, fmt.Errorf("DigitalOcean: no API token (providers.digitalocean.token or DIGITALOCEAN_TOKEN)")
		}
		// provider-upjet-digitalocean json.Unmarshals the credential value
		// straight into the Terraform provider configuration, so it needs a
		// JSON object; `token` stays for the CLI/autoscaler and anything else
		// reading the raw value.
		creds, err := json.Marshal(map[string]string{"token": token})
		if err != nil {
			return nil, err
		}
		return map[string][]byte{"token": []byte(token), "credentials": creds}, nil
	case dnsCivo:
		token := get(pcv.Token, "CIVO_TOKEN", "CIVO_API_KEY")
		if token == "" {
			return nil, fmt.Errorf("Civo: no API key (providers.civo.token or CIVO_TOKEN)")
		}
		// `token` is what provider-civo v0.1 reads (civo-providerconfig.yaml,
		// key: token). `credentials` is the JSON object every upjet provider
		// unmarshals instead — the shape DigitalOcean needed when it moved to
		// upjet — written now so a Civo move to an upjet provider is a
		// ProviderConfig change, not a credential migration on every cluster.
		creds, err := json.Marshal(map[string]string{"token": token})
		if err != nil {
			return nil, err
		}
		return map[string][]byte{"token": []byte(token), "credentials": creds}, nil
	case dnsAWS:
		id := get(pcv.AccessKeyID, "AWS_ACCESS_KEY_ID")
		secret := get(pcv.SecretAccessKey, "AWS_SECRET_ACCESS_KEY")
		sessionToken := get("", "AWS_SESSION_TOKEN")
		if id == "" || secret == "" {
			// Same fallback as the edge DNS secret: resolve the AWS default
			// credential chain rather than insisting the keys be restated as
			// environment variables. Crossplane's AWS provider reads this Secret
			// adhar-controlplane, so it needs real key material — but the operator has
			// usually already configured the AWS CLI, and the platform's own
			// provider authenticates from that same chain.
			resolvedID, resolvedSecret, resolvedToken, err := awsStaticCredentials(ctx)
			if err != nil {
				return nil, fmt.Errorf("AWS: no usable credentials — set providers.aws.accessKeyId/secretAccessKey, "+
					"or AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, or configure the AWS CLI (~/.aws/credentials): %w", err)
			}
			id, secret, sessionToken = resolvedID, resolvedSecret, resolvedToken
		}
		// A shared-credentials INI, which is the format provider-aws expects.
		ini := fmt.Sprintf("[default]\naws_access_key_id = %s\naws_secret_access_key = %s\n", id, secret)
		if sessionToken != "" {
			// Temporary credentials work until they expire, after which every
			// composed AWS resource fails to reconcile. Carried so it works now,
			// warned about so the expiry is not a mystery later.
			ini += fmt.Sprintf("aws_session_token = %s\n", sessionToken)
			logger.Warn("Crossplane's AWS credentials are TEMPORARY; composed AWS resources will stop reconciling when they expire.")
		}
		return map[string][]byte{"credentials": []byte(ini)}, nil
	case dnsGCP:
		key := strings.TrimSpace(pcv.ServiceAccountKey)
		if key == "" {
			path := get(pcv.ServiceAccountKeyFile, "GOOGLE_APPLICATION_CREDENTIALS")
			if path == "" {
				return nil, fmt.Errorf("GCP: service account key required (providers.gcp.serviceAccountKey[File] or GOOGLE_APPLICATION_CREDENTIALS)")
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("GCP: reading service account key: %w", err)
			}
			key = string(b)
		}
		return map[string][]byte{"credentials": []byte(key)}, nil
	case dnsAzure:
		// The client secret comes from the SHARED resolver, not a local rule.
		//
		// This Secret is what the adhar-controlplane controllers authenticate with — the
		// node autoscaler among them. While this read only AZURE_CLIENT_SECRET it
		// could not see clientSecretFile, so `adhar up` built the cluster from the
		// file and then wrote a STALE environment value here. The autoscaler then
		// decided correctly that it needed another worker, failed on
		// AADSTS7000215 every three minutes for an hour, and the cluster stayed
		// CPU-starved with 52 pods Pending — including keycloak-db, which blocks
		// every SSO consumer on the platform (2026-10-04).
		//
		// This was the THIRD independent resolution of one credential. Any new
		// source belongs in config.ResolveSecret, never here.
		clientSecret, secretSource, serr := config.ResolveSecret(
			pcv.ClientSecret, pcv.ClientSecretFile, "AZURE_CLIENT_SECRET", "AZURE_CLIENT_SECRET_FILE")
		if serr != nil {
			return nil, fmt.Errorf("Azure: %w", serr)
		}
		if clientSecret == "" {
			// ARM_* is Terraform's spelling and is still accepted.
			clientSecret = get("", "ARM_CLIENT_SECRET")
			secretSource = "$ARM_CLIENT_SECRET"
		}
		if secretSource != "" {
			logger.Debugf("Azure credentials Secret: client secret from %s", secretSource)
		}
		creds := map[string]string{
			"clientId":       get(pcv.ClientID, "AZURE_CLIENT_ID", "ARM_CLIENT_ID"),
			"clientSecret":   clientSecret,
			"tenantId":       get(pcv.TenantID, "AZURE_TENANT_ID", "ARM_TENANT_ID"),
			"subscriptionId": get(extra("subscriptionId"), "AZURE_SUBSCRIPTION_ID", "ARM_SUBSCRIPTION_ID"),
		}
		for k, v := range creds {
			if v == "" {
				return nil, fmt.Errorf("Azure: %s required (providers.azure or AZURE_* environment)", k)
			}
		}
		b, err := json.Marshal(creds)
		if err != nil {
			return nil, err
		}
		return map[string][]byte{"credentials": b}, nil
	default:
		return nil, nil
	}
}

// ensureCrossplaneCredentialSecret materialises the cloud's Crossplane
// credentials Secret in the platform namespace (create or update, labelled).
// Providers without Crossplane packages (kind, custom) are a no-op.
func ensureCrossplaneCredentialSecret(ctx context.Context, c client.Client, provider string, pc *config.ConfigProviderConfig) error {
	name := crossplaneCredentialSecretName(provider)
	if name == "" {
		return nil
	}
	data, err := crossplaneCredentialData(ctx, provider, pc)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: globals.AdharSystemNamespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, c, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels["adhar.io/component"] = "crossplane-credentials"
		secret.Labels["adhar.io/provider"] = provider
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = data
		return nil
	})
	if err != nil {
		return fmt.Errorf("materialising Crossplane credentials %s: %w", name, err)
	}
	return nil
}
