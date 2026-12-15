package dataplane

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// eksKubeconfig is what `aws eks update-kubeconfig` writes, and what an EKS
// kubeconfig from any tool looks like: endpoint, CA, and an exec plugin.
const eksKubeconfig = `apiVersion: v1
kind: Config
clusters: [{name: eks, cluster: {server: SERVER, certificate-authority-data: dGVzdC1jYQ==}}]
contexts: [{name: eks, context: {cluster: eks, user: eks}}]
current-context: eks
users:
- name: eks
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: COMMAND
      args: [ARGS]
      env: ENV
`

func eksConfig(t *testing.T, server, command, args, env string) *rest.Config {
	t.Helper()
	if env == "" {
		env = "null"
	}
	kc := strings.NewReplacer("SERVER", server, "COMMAND", command, "ARGS", args, "ENV", env).Replace(eksKubeconfig)
	cfg, err := clientcmd.RESTConfigFromKubeConfig([]byte(kc))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

const platformAWSCredentials = "[default]\naws_access_key_id = AKIAPLATFORM\naws_secret_access_key = platform-secret\n"

func awsCredentialsSecretObj(ini string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: awsCredentialsSecret, Namespace: controlPlaneNamespace},
		Data:       map[string][]byte{awsCredentialsKey: []byte(ini)},
	}
}

func reconcilerWith(t *testing.T, objs ...client.Object) *DataPlaneReconciler {
	t.Helper()
	return &DataPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(identityScheme(t)).WithObjects(objs...).Build()}
}

// isolateAWSEnv gives the test its own ambient AWS identity (or none) and
// shuts out the developer's ~/.aws and the instance metadata service.
func isolateAWSEnv(t *testing.T, keyID string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, k := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_SESSION_TOKEN", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_ACCESS_KEY_ID", keyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", map[bool]string{true: "", false: "ambient-secret"}[keyID == ""])
}

// tokenURL decodes the presigned STS URL inside an EKS bearer token.
func tokenURL(t *testing.T, auth string) *url.URL {
	t.Helper()
	tok, ok := strings.CutPrefix(auth, "Bearer k8s-aws-v1.")
	if !ok {
		t.Fatalf("Authorization %q is not an EKS bearer token", auth)
	}
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// mintedToken runs withProviderCredential on an EKS kubeconfig and returns the
// Authorization header the plane's API server saw on /version.
func mintedToken(t *testing.T, r *DataPlaneReconciler, region, args, env string) (string, error) {
	t.Helper()
	var sawAuth string
	// TLS: client-go applies a kubeconfig's user credentials only to https servers.
	apiServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sawAuth = req.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"major":"1","minor":"34","gitVersion":"v1.34.2-eks"}`))
	}))
	defer apiServer.Close()
	cfg := eksConfig(t, apiServer.URL, "aws", args, env)
	dp := compositePlane("aws")
	dp.Spec.Infrastructure.Region = region
	if err := r.withProviderCredential(context.Background(), dp, cfg); err != nil {
		return "", err
	}
	if cfg.ExecProvider != nil {
		t.Fatal("the exec plugin is still configured; client-go would try to run `aws` before the minted token")
	}
	cfg.TLSClientConfig = rest.TLSClientConfig{Insecure: true}
	rc, err := rest.UnversionedRESTClientFor(withCodecs(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Get().AbsPath("/version").Do(context.Background()).Error(); err != nil {
		t.Fatal(err)
	}
	return sawAuth, nil
}

// An EKS kubeconfig's exec plugin is replaced by a token minted in process as
// the platform's stored AWS identity, bound to the cluster the plugin names
// and signed for its region.
func TestAnEKSKubeconfigIsGivenAMintedToken(t *testing.T) {
	isolateAWSEnv(t, "AKIAAMBIENT")
	r := reconcilerWith(t, awsCredentialsSecretObj(platformAWSCredentials))
	auth, err := mintedToken(t, r, "us-east-1", `eks, get-token, --cluster-name, payments-syd, --region, ap-southeast-2, --output, json`, "")
	if err != nil {
		t.Fatal(err)
	}
	u := tokenURL(t, auth)
	q := u.Query()
	if u.Host != "sts.ap-southeast-2.amazonaws.com" {
		t.Errorf("signed for %s; the plugin's --region (ap-southeast-2) must win over the DataPlane's", u.Host)
	}
	if !strings.HasPrefix(q.Get("X-Amz-Credential"), "AKIAPLATFORM/") {
		t.Errorf("signed as %s; want the platform's stored identity (the one that created the cluster), not the ambient one", q.Get("X-Amz-Credential"))
	}
	if q.Get("X-Amz-Expires") != "60" || !strings.Contains(q.Get("X-Amz-SignedHeaders"), "x-k8s-aws-id") {
		t.Errorf("not an EKS token: %s", u.RawQuery)
	}
}

// With no stored Secret (or an empty one) the pod's ambient credentials are
// used; a stored Secret that cannot be parsed is an error, never a silent
// switch to an identity the cluster may not admit.
func TestEKSCredentialPrecedence(t *testing.T) {
	args := `eks, get-token, --cluster-name, c1, --region, eu-west-1`
	for name, tc := range map[string]struct {
		secret  *corev1.Secret
		wantKey string
		wantErr bool
	}{
		"the stored Secret wins":             {awsCredentialsSecretObj(platformAWSCredentials), "AKIAPLATFORM", false},
		"no Secret: ambient credentials":     {nil, "AKIAAMBIENT", false},
		"an empty Secret: ambient":           {awsCredentialsSecretObj(""), "AKIAAMBIENT", false},
		"a session token is carried":         {awsCredentialsSecretObj(platformAWSCredentials + "aws_session_token = sess\n"), "AKIAPLATFORM", false},
		"an unreadable Secret is an error":   {awsCredentialsSecretObj("[other]\naws_access_key_id = AKIAOTHER\naws_secret_access_key = x\n"), "", true},
		"a Secret missing its secret is too": {awsCredentialsSecretObj("[default]\naws_access_key_id = AKIAPLATFORM\n"), "", true},
	} {
		t.Run(name, func(t *testing.T) {
			isolateAWSEnv(t, "AKIAAMBIENT")
			var objs []client.Object
			if tc.secret != nil {
				objs = append(objs, tc.secret)
			}
			auth, err := mintedToken(t, reconcilerWith(t, objs...), "", args, "")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("accepted; signed as %s", tokenURL(t, auth).Query().Get("X-Amz-Credential"))
				}
				if !strings.Contains(err.Error(), awsCredentialsSecret) {
					t.Errorf("err = %v; the refusal must name the Secret to fix", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			q := tokenURL(t, auth).Query()
			if !strings.HasPrefix(q.Get("X-Amz-Credential"), tc.wantKey+"/") {
				t.Errorf("signed as %s, want %s", q.Get("X-Amz-Credential"), tc.wantKey)
			}
			if strings.Contains(name, "session") && q.Get("X-Amz-Security-Token") != "sess" {
				t.Errorf("X-Amz-Security-Token = %q; a temporary key signs nothing STS accepts without it", q.Get("X-Amz-Security-Token"))
			}
		})
	}
}

// With no credentials anywhere the bootstrap says so instead of trying the
// plane anonymously.
func TestNoAWSCredentialsAnywhereIsReported(t *testing.T) {
	isolateAWSEnv(t, "")
	_, err := mintedToken(t, reconcilerWith(t), "eu-west-1", `eks, get-token, --cluster-name, c1`, "")
	if err == nil || !strings.Contains(err.Error(), "c1") {
		t.Errorf("err = %v, want a minting failure naming the cluster", err)
	}
}

// The region comes from the plugin's --region, then its AWS_REGION /
// AWS_DEFAULT_REGION, then the DataPlane; with none the plane is refused.
func TestEKSRegionPrecedence(t *testing.T) {
	isolateAWSEnv(t, "AKIAAMBIENT")
	r := reconcilerWith(t, awsCredentialsSecretObj(platformAWSCredentials))
	for name, tc := range map[string]struct{ dpRegion, args, env, want string }{
		"--region":           {"us-east-1", `eks, get-token, --cluster-name, c, --region=eu-central-1`, `[{name: AWS_REGION, value: us-west-2}]`, "eu-central-1"},
		"AWS_REGION":         {"us-east-1", `eks, get-token, --cluster-name, c`, `[{name: AWS_REGION, value: us-west-2}]`, "us-west-2"},
		"AWS_DEFAULT_REGION": {"us-east-1", `eks, get-token, --cluster-name, c`, `[{name: AWS_DEFAULT_REGION, value: ca-central-1}]`, "ca-central-1"},
		"the DataPlane":      {"ap-south-1", `eks, get-token, --cluster-name, c`, "", "ap-south-1"},
		"none":               {"", `eks, get-token, --cluster-name, c`, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			auth, err := mintedToken(t, r, tc.dpRegion, tc.args, tc.env)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "without a region") {
					t.Errorf("err = %v; want the plane refused for naming no region", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if h := tokenURL(t, auth).Host; h != "sts."+tc.want+".amazonaws.com" {
				t.Errorf("signed for %s, want %s", h, tc.want)
			}
		})
	}
}

func TestParseEKSExec(t *testing.T) {
	ev := func(n, v string) clientcmdapi.ExecEnvVar { return clientcmdapi.ExecEnvVar{Name: n, Value: v} }
	for name, tc := range map[string]struct {
		cmd  string
		args []string
		env  []clientcmdapi.ExecEnvVar
		want eksExecTarget
		ok   bool
	}{
		"aws eks get-token": {"aws", []string{"eks", "get-token", "--cluster-name", "c1", "--region", "r1", "--output", "json"}, nil,
			eksExecTarget{plugin: "aws eks get-token", cluster: "c1", region: "r1"}, true},
		"= form, global flags first, a path": {"/usr/local/bin/aws", []string{"--debug", "--region=r2", "eks", "get-token", "--cluster-name=c2", "--role-arn=arn:aws:iam::1:role/x"}, nil,
			eksExecTarget{plugin: "aws eks get-token", cluster: "c2", region: "r2", roleARN: "arn:aws:iam::1:role/x"}, true},
		"aws.exe": {`C:\aws\aws.exe`, []string{"eks", "get-token", "--cluster-name", "c3"}, []clientcmdapi.ExecEnvVar{ev("AWS_REGION", "r3")},
			eksExecTarget{plugin: "aws eks get-token", cluster: "c3", region: "r3"}, true},
		"aws-iam-authenticator": {"aws-iam-authenticator", []string{"token", "-i", "c4", "-r", "arn:role"}, []clientcmdapi.ExecEnvVar{ev("AWS_DEFAULT_REGION", "r4")},
			eksExecTarget{plugin: "aws-iam-authenticator", cluster: "c4", region: "r4", roleARN: "arn:role"}, true},
		"aws-iam-authenticator --cluster-id": {"aws-iam-authenticator", []string{"token", "--cluster-id=c5"}, nil,
			eksExecTarget{plugin: "aws-iam-authenticator", cluster: "c5"}, true},
		"AWS_REGION wins over AWS_DEFAULT_REGION": {"aws", []string{"eks", "get-token", "--cluster-name", "c6"}, []clientcmdapi.ExecEnvVar{ev("AWS_DEFAULT_REGION", "late"), ev("AWS_REGION", "early")},
			eksExecTarget{plugin: "aws eks get-token", cluster: "c6", region: "early"}, true},
		"another aws subcommand":              {"aws", []string{"sts", "get-caller-identity"}, nil, eksExecTarget{}, false},
		"eks without get-token":               {"aws", []string{"eks", "describe-cluster", "--name", "c"}, nil, eksExecTarget{}, false},
		"aws-iam-authenticator without token": {"aws-iam-authenticator", []string{"verify", "-i", "c"}, nil, eksExecTarget{}, false},
		"gke-gcloud-auth-plugin":              {"gke-gcloud-auth-plugin", nil, nil, eksExecTarget{}, false},
		"kubelogin":                           {"kubelogin", []string{"get-token", "--server-id", "x"}, nil, eksExecTarget{}, false},
		"a binary that merely ends in aws":    {"notaws", []string{"eks", "get-token", "--cluster-name", "c"}, nil, eksExecTarget{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := parseEKSExec(&clientcmdapi.ExecConfig{Command: tc.cmd, Args: tc.args, Env: tc.env})
			if ok != tc.ok || got != tc.want {
				t.Errorf("parseEKSExec = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
	if _, ok := parseEKSExec(nil); ok {
		t.Error("no exec stanza parsed as an EKS plugin")
	}
}

// Any exec plugin the controller cannot stand in for is an explicit error,
// and the plane is never tried anonymously — the exec stanza is left alone.
func TestAnUnknownExecPluginIsRefusedByName(t *testing.T) {
	isolateAWSEnv(t, "AKIAAMBIENT")
	r := reconcilerWith(t, awsCredentialsSecretObj(platformAWSCredentials))
	for _, tc := range []struct{ cmd, args string }{
		{"gke-gcloud-auth-plugin", `--use_application_default_credentials`},
		{"kubelogin", `get-token, --server-id, x`},
		{"aws", `sts, get-caller-identity`},
	} {
		cfg := eksConfig(t, "https://plane.example", tc.cmd, tc.args, "")
		err := r.withProviderCredential(context.Background(), compositePlane("aws"), cfg)
		if err == nil || !strings.Contains(err.Error(), tc.cmd) {
			t.Errorf("%s: err = %v, want an error naming the plugin", tc.cmd, err)
		}
		if cfg.ExecProvider == nil || cfg.WrapTransport != nil {
			t.Errorf("%s: the config was rewritten although no credential could be supplied", tc.cmd)
		}
	}
	// An EKS plugin that names no cluster cannot bind a token to one.
	cfg := eksConfig(t, "https://plane.example", "aws", `eks, get-token, --region, us-east-1`, "")
	if err := r.withProviderCredential(context.Background(), compositePlane("aws"), cfg); err == nil || !strings.Contains(err.Error(), "without naming a cluster") {
		t.Errorf("an EKS plugin with no cluster: err = %v", err)
	}
}

// A plugin that assumes a role signs as that role, as the plugin would.
func TestAnEKSPluginsRoleIsAssumed(t *testing.T) {
	isolateAWSEnv(t, "AKIAAMBIENT")
	r := reconcilerWith(t, awsCredentialsSecretObj(platformAWSCredentials))
	cfg, err := r.awsConfig(context.Background(), "us-east-1", "arn:aws:iam::123456789012:role/eks-admin")
	if err != nil {
		t.Fatal(err)
	}
	cache, ok := cfg.Credentials.(*aws.CredentialsCache)
	if !ok || !cache.IsCredentialsProvider(&stscreds.AssumeRoleProvider{}) {
		t.Errorf("credentials are %T; want an assume-role provider for the plugin's role", cfg.Credentials)
	}
	cfg, err = r.awsConfig(context.Background(), "us-east-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := cfg.Credentials.(*aws.CredentialsCache); ok && c.IsCredentialsProvider(&stscreds.AssumeRoleProvider{}) {
		t.Error("a role was assumed although the plugin names none")
	}
}

// A stored Secret the controller cannot read (RBAC, an API outage) is an
// error: falling back to ambient credentials would sign as an identity the
// cluster may not admit, and hide the real fault behind a 401.
func TestAnUnreadableAWSCredentialSecretIsNotAFallback(t *testing.T) {
	isolateAWSEnv(t, "AKIAAMBIENT")
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == awsCredentialsSecret {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, nil)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	_, err := mintedToken(t, &DataPlaneReconciler{Client: c}, "eu-west-1", `eks, get-token, --cluster-name, c1`, "")
	if err == nil || !strings.Contains(err.Error(), awsCredentialsSecret) {
		t.Errorf("err = %v; want the unreadable Secret reported, not ambient credentials used", err)
	}
}
