package gcp

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	provider "adhar-io/adhar/platform/providers"
)

// A GKE kubeconfig must be usable on a machine with no gcloud: the first live
// `clusterMode: managed` run on GCP (2026-12-09) wrote a kubeconfig naming
// gke-gcloud-auth-plugin on a machine that had only a service-account key, so
// `adhar up` could not reach the cluster it had just created.
func TestAGKEKubeconfigNeedsNoGcloud(t *testing.T) {
	notFound := func(string) (string, error) { return "", errors.New("not found") }
	self := func() (string, error) { return "/opt/bin/adhar", nil }

	command, args := gkeCredentialPlugin(notFound, self)
	if command != "/opt/bin/adhar" || strings.Join(args, " ") != "cluster gke-token" {
		t.Fatalf("without gcloud's plugin the kubeconfig must run this binary's `cluster gke-token`, got %q %v", command, args)
	}

	kc := provider.ExecKubeconfig("c", "https://1.2.3.4", "Q0E=", command, args, nil, true)
	for _, want := range []string{"command: /opt/bin/adhar", `- "cluster"`, `- "gke-token"`} {
		if !strings.Contains(kc, want) {
			t.Errorf("kubeconfig lacks %q:\n%s", want, kc)
		}
	}
}

// Where gcloud's plugin IS installed it stays the credential plugin: it is
// what every GKE user's existing kubeconfigs already run.
func TestGcloudsPluginIsPreferredWhenInstalled(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/gke-gcloud-auth-plugin", nil }
	self := func() (string, error) { return "/opt/bin/adhar", nil }
	command, args := gkeCredentialPlugin(found, self)
	if command != gkeAuthPlugin || len(args) != 0 {
		t.Fatalf("got %q %v, want %s with no args", command, args, gkeAuthPlugin)
	}
}

// client-go decodes the plugin's stdout as an ExecCredential and re-runs the
// plugin when expirationTimestamp passes; without it a one-hour token would be
// reused until every call failed with 401.
func TestTheGKEExecCredentialCarriesTokenAndExpiry(t *testing.T) {
	expiry := time.Date(2026, 12, 9, 3, 0, 0, 0, time.FixedZone("x", 8*3600))
	out, err := marshalExecCredential("ya29.token", expiry)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	status, _ := got["status"].(map[string]any)
	if got["apiVersion"] != "client.authentication.k8s.io/v1beta1" || got["kind"] != "ExecCredential" {
		t.Errorf("not a v1beta1 ExecCredential: %s", out)
	}
	if status["token"] != "ya29.token" {
		t.Errorf("token = %v", status["token"])
	}
	if status["expirationTimestamp"] != "2026-12-08T19:00:00Z" {
		t.Errorf("expirationTimestamp = %v, want the expiry in UTC RFC 3339", status["expirationTimestamp"])
	}
	if _, err := marshalExecCredential("", expiry); err == nil {
		t.Error("an empty token must be an error, never a credential client-go would send")
	}
}

// The platform installs its own Cilium, so a GKE cluster must come up without
// Dataplane V2 (Google's Cilium, `anetd`), and must say so rather than take
// whatever GKE's default is that year.
func TestGKEClustersAskForTheLegacyDatapath(t *testing.T) {
	c := gkeCluster("dev", "net", "sub", nil, nil, "")
	if c.NetworkConfig == nil || c.NetworkConfig.DatapathProvider != "LEGACY_DATAPATH" {
		t.Fatalf("GKE cluster datapath = %+v, want LEGACY_DATAPATH stated explicitly", c.NetworkConfig)
	}
	if c.IpAllocationPolicy == nil || !c.IpAllocationPolicy.UseIpAliases {
		t.Error("the cluster must stay VPC-native (alias IPs): nodes get their pod CIDR from it")
	}
}
