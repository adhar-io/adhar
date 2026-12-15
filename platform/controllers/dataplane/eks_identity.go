package dataplane

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"golang.org/x/oauth2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/controllers/dataplane/ekstoken"
)

// An EKS kubeconfig authenticates through an exec plugin — `aws eks get-token`
// or `aws-iam-authenticator token` — and the controller image carries neither
// binary, so a plane whose kubeconfig named one failed its bootstrap on "exec:
// executable aws not found". The plugin only presigns an STS request, which the
// controller can do itself (package ekstoken): the exec stanza is replaced by a
// bearer token minted in process as the platform's AWS identity — the one the
// CLI stores for Crossplane's AWS ProviderConfig, i.e. the identity that
// CREATED the cluster, which the EKS composition makes cluster-admin through
// accessConfig.bootstrapClusterCreatorAdminPermissions.
const (
	// awsCredentialsSecret is the shared-credentials INI the CLI stores for the
	// platform (`[default]` aws_access_key_id / aws_secret_access_key /
	// aws_session_token), read by the AWS ClusterProviderConfig too.
	awsCredentialsSecret = "aws-credentials"
	awsCredentialsKey    = "credentials"
)

// eksExecTarget is what an EKS exec plugin's arguments say about the token it
// would mint.
type eksExecTarget struct {
	plugin  string // "aws eks get-token" or "aws-iam-authenticator"
	cluster string
	region  string
	roleARN string
}

// parseEKSExec reports whether an exec stanza is one of the two EKS token
// plugins and, if so, which cluster, region and role it names. Flags are read
// wherever they appear (`aws --region r eks get-token …` is valid) in both
// `--flag value` and `--flag=value` forms.
func parseEKSExec(e *clientcmdapi.ExecConfig) (eksExecTarget, bool) {
	if e == nil {
		return eksExecTarget{}, false
	}
	// The base name, whichever separator the kubeconfig was written with.
	cmd := e.Command[strings.LastIndexAny(e.Command, `/\`)+1:]
	cmd = strings.TrimSuffix(strings.ToLower(cmd), ".exe")
	// The subcommand is matched on the raw arguments: a boolean flag such as
	// `aws --debug eks get-token` would otherwise swallow "eks" as its value.
	flags := map[string]string{}
	for i := 0; i < len(e.Args); i++ {
		a := e.Args[i]
		if !strings.HasPrefix(a, "-") {
			continue
		}
		if k, v, ok := strings.Cut(a, "="); ok {
			flags[k] = v
			continue
		}
		if i+1 < len(e.Args) && !strings.HasPrefix(e.Args[i+1], "-") {
			flags[a] = e.Args[i+1]
			i++
			continue
		}
		flags[a] = ""
	}
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := flags[k]; v != "" {
				return v
			}
		}
		return ""
	}
	var t eksExecTarget
	switch cmd {
	case "aws":
		// Only `aws eks get-token`: any other aws subcommand is not a token.
		if !containsSequence(e.Args, "eks", "get-token") {
			return eksExecTarget{}, false
		}
		t = eksExecTarget{plugin: "aws eks get-token", cluster: first("--cluster-name", "--cluster-id"), roleARN: first("--role-arn")}
	case "aws-iam-authenticator":
		if !containsSequence(e.Args, "token") {
			return eksExecTarget{}, false
		}
		t = eksExecTarget{plugin: "aws-iam-authenticator", cluster: first("-i", "--cluster-id"), roleARN: first("-r", "--role")}
	default:
		return eksExecTarget{}, false
	}
	t.region = first("--region")
	if t.region == "" {
		for _, name := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
			for _, ev := range e.Env {
				if ev.Name == name && ev.Value != "" && t.region == "" {
					t.region = ev.Value
				}
			}
		}
	}
	return t, true
}

func containsSequence(words []string, seq ...string) bool {
	for i := 0; i+len(seq) <= len(words); i++ {
		match := true
		for j, s := range seq {
			if words[i+j] != s {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// withEKSToken replaces an EKS exec plugin in cfg with in-process tokens. Any
// other exec plugin is refused by name: the controller runs no plugin, and
// trying the plane anonymously would only turn that into an opaque 401.
func (r *DataPlaneReconciler) withEKSToken(ctx context.Context, dp *v1alpha1.DataPlane, cfg *rest.Config) error {
	target, ok := parseEKSExec(cfg.ExecProvider)
	if !ok {
		return fmt.Errorf("the plane's kubeconfig authenticates through the exec plugin %q, which the controller "+
			"does not run and cannot stand in for (only `aws eks get-token` and `aws-iam-authenticator token` are understood)",
			cfg.ExecProvider.Command)
	}
	if target.cluster == "" {
		return fmt.Errorf("the plane's kubeconfig runs %s without naming a cluster, so no token can be bound to one", target.plugin)
	}
	region := target.region
	if region == "" {
		region = dp.Spec.Infrastructure.Region
	}
	if region == "" {
		return fmt.Errorf("the plane's kubeconfig runs %s for %s without a region, and the DataPlane names none", target.plugin, target.cluster)
	}
	awsCfg, err := r.awsConfig(ctx, region, target.roleARN)
	if err != nil {
		return err
	}
	ts := ekstoken.NewTokenSource(awsCfg, target.cluster)
	// Mint once now, so missing or unusable credentials are reported here and
	// not as a 401 from the plane.
	if _, err := ts.Token(); err != nil {
		return fmt.Errorf("minting an EKS token for %s in %s: %w", target.cluster, region, err)
	}
	cfg.ExecProvider = nil
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &oauth2.Transport{Source: ts, Base: rt}
	})
	return nil
}

// awsConfig is the AWS identity the controller acts as on an EKS plane: the
// platform's stored credentials (the identity Crossplane created the cluster
// with), else the pod's ambient credentials (environment, IRSA, instance
// role). A stored Secret that cannot be read is an error, never a silent fall
// back to some other identity the cluster may not admit. roleARN, when the
// kubeconfig's plugin names one, is assumed on top, as the plugin would.
func (r *DataPlaneReconciler) awsConfig(ctx context.Context, region, roleARN string) (aws.Config, error) {
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	s := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: controlPlaneNamespace, Name: awsCredentialsSecret}, s)
	switch {
	case err == nil && len(s.Data[awsCredentialsKey]) > 0:
		creds, perr := parseAWSCredentialsINI(s.Data[awsCredentialsKey])
		if perr != nil {
			return aws.Config{}, fmt.Errorf("reading %s/%s: %w", controlPlaneNamespace, awsCredentialsSecret, perr)
		}
		opts = append(opts, awsconfig.WithCredentialsProvider(credentials.StaticCredentialsProvider{Value: creds}))
	case err != nil && !apierrors.IsNotFound(err):
		return aws.Config{}, fmt.Errorf("reading %s/%s: %w", controlPlaneNamespace, awsCredentialsSecret, err)
	}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("no usable %s/%s Secret and no ambient AWS credentials: %w",
			controlPlaneNamespace, awsCredentialsSecret, err)
	}
	if roleARN != "" {
		cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleARN))
	}
	return cfg, nil
}

// parseAWSCredentialsINI reads the `[default]` profile of a shared-credentials
// file — the format the CLI writes and provider-aws reads.
func parseAWSCredentialsINI(b []byte) (aws.Credentials, error) {
	section := ""
	vals := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.TrimSpace(line[1 : len(line)-1])
		case section == "default":
			if k, v, ok := strings.Cut(line, "="); ok {
				vals[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
			}
		}
	}
	c := aws.Credentials{
		AccessKeyID:     vals["aws_access_key_id"],
		SecretAccessKey: vals["aws_secret_access_key"],
		SessionToken:    vals["aws_session_token"],
		Source:          awsCredentialsSecret,
	}
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return aws.Credentials{}, fmt.Errorf("key %q has no [default] aws_access_key_id and aws_secret_access_key", awsCredentialsKey)
	}
	return c, nil
}
