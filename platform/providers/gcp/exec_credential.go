package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/oauth2/google"
)

// GKE kubeconfigs authenticate through a client-go credential exec plugin. The
// conventional one is `gke-gcloud-auth-plugin`, which ships with the gcloud
// SDK — and a machine that runs `adhar up` with a service-account key needs no
// gcloud for anything else. Without it the kubeconfig the provider wrote for
// the cluster it had just created could not be used, by `adhar up` itself
// included, so a GKE bring-up stopped at its first API call (2026-12-09, the
// first live `clusterMode: managed` run on GCP).
//
// The adhar binary is therefore a credential plugin of its own:
// `adhar cluster gke-token` prints the ExecCredential, minting an OAuth2 access
// token from Application Default Credentials — the service-account key named
// by GOOGLE_APPLICATION_CREDENTIALS (which the kubeconfig sets), else gcloud's
// own user credentials, else the metadata server on a Google Cloud machine.
// GKE accepts any Google access token with the cloud-platform scope.

// GKETokenCommand is the `adhar` subcommand that prints a GKE ExecCredential.
var GKETokenCommand = []string{"cluster", "gke-token"}

const gkeAuthPlugin = "gke-gcloud-auth-plugin"

// gkeCredentialPlugin chooses the kubeconfig's exec command: gcloud's plugin
// when it is installed (the convention every GKE user already has), else this
// adhar binary, by absolute path so the kubeconfig works from any directory.
// lookPath and executable are parameters for the test.
func gkeCredentialPlugin(lookPath func(string) (string, error), executable func() (string, error)) (string, []string) {
	if _, err := lookPath(gkeAuthPlugin); err == nil {
		return gkeAuthPlugin, nil
	}
	self, err := executable()
	if err != nil {
		return gkeAuthPlugin, nil
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	return self, append([]string(nil), GKETokenCommand...)
}

// execCredential is client.authentication.k8s.io/v1beta1 ExecCredential, the
// only fields a token plugin sets.
type execCredential struct {
	APIVersion string               `json:"apiVersion"`
	Kind       string               `json:"kind"`
	Status     execCredentialStatus `json:"status"`
}

type execCredentialStatus struct {
	Token               string `json:"token"`
	ExpirationTimestamp string `json:"expirationTimestamp,omitempty"`
}

// GKEExecCredential returns the ExecCredential JSON for a GKE API server,
// from Application Default Credentials.
func GKEExecCredential(ctx context.Context) ([]byte, error) {
	creds, err := google.FindDefaultCredentials(ctx, gkeCloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("no Google credentials: set GOOGLE_APPLICATION_CREDENTIALS to a service-account key, or run `gcloud auth application-default login`: %w", err)
	}
	tok, err := creds.TokenSource.Token()
	if err != nil {
		return nil, fmt.Errorf("minting a Google access token: %w", err)
	}
	return marshalExecCredential(tok.AccessToken, tok.Expiry)
}

func marshalExecCredential(token string, expiry time.Time) ([]byte, error) {
	if token == "" {
		return nil, fmt.Errorf("the Google credential produced an empty access token")
	}
	ec := execCredential{
		APIVersion: "client.authentication.k8s.io/v1beta1",
		Kind:       "ExecCredential",
		Status:     execCredentialStatus{Token: token},
	}
	// client-go re-runs the plugin once the token has expired; without an
	// expiry it would reuse a one-hour token forever.
	if !expiry.IsZero() {
		ec.Status.ExpirationTimestamp = expiry.UTC().Format(time.RFC3339)
	}
	return json.Marshal(ec)
}

// defaultGKECredentialPlugin is gkeCredentialPlugin against the real system.
func defaultGKECredentialPlugin() (string, []string) {
	return gkeCredentialPlugin(exec.LookPath, os.Executable)
}
