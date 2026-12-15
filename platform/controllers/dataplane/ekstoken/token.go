// Package ekstoken mints the bearer token an EKS API server accepts, in
// process, from AWS credentials.
//
// An EKS kubeconfig authenticates through an exec plugin — `aws eks get-token`
// or `aws-iam-authenticator token` — and the controller image carries neither
// binary. Both plugins do the same small thing, which this package does
// without them: presign an STS GetCallerIdentity request with SigV4, binding
// the cluster's name into the signature through the `x-k8s-aws-id` header,
// and hand the URL over as the token. The API server replays the URL against
// STS and learns WHO signed it; access entries (or aws-auth) map that identity
// to Kubernetes permissions. Nothing secret leaves the process except a URL
// that is only good for this cluster and only for a few minutes.
//
// Token format (the one both plugins emit):
//
//	"k8s-aws-v1." + base64url-without-padding(presigned STS URL)
//
// where the URL carries X-Amz-Expires=60 and lists x-k8s-aws-id in
// X-Amz-SignedHeaders. The API server accepts it for 15 minutes from its
// X-Amz-Date; the plugins report 14 minutes as its expiry, and so does this.
package ekstoken

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"golang.org/x/oauth2"
)

const (
	// Prefix starts every EKS token.
	Prefix = "k8s-aws-v1."
	// ClusterIDHeader is the signed header that binds a token to one cluster:
	// a token minted for cluster A does not verify on cluster B.
	ClusterIDHeader = "x-k8s-aws-id"
	// presignExpires is the X-Amz-Expires the plugins set; the parameter must
	// be present, and the API server applies its own 15-minute window.
	presignExpires = "60"

	// Lifetime is how long a minted token is treated as valid — what
	// `aws eks get-token` reports as expirationTimestamp, a minute inside the
	// API server's 15-minute window.
	Lifetime = 14 * time.Minute
	// RefreshBefore is how long before Lifetime runs out a cached token is
	// replaced, so a request never leaves with a token about to expire.
	RefreshBefore = time.Minute
)

// Token mints one EKS token for clusterName as the identity in cfg. cfg.Region
// picks the STS endpoint the URL is signed for (EKS accepts the global and any
// regional endpoint of its partition; the plugins use the cluster's region).
func Token(ctx context.Context, cfg aws.Config, clusterName string) (string, error) {
	if clusterName == "" {
		return "", errors.New("an EKS token is bound to a cluster, and no cluster name was given")
	}
	presigner := sts.NewPresignClient(sts.NewFromConfig(cfg))
	req, err := presigner.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{},
		func(o *sts.PresignOptions) {
			o.ClientOptions = append(o.ClientOptions, func(so *sts.Options) {
				so.APIOptions = append(so.APIOptions,
					smithyhttp.SetHeaderValue(ClusterIDHeader, clusterName),
					// SigV4 presigning hoists X-Amz-* headers into the query.
					smithyhttp.SetHeaderValue("X-Amz-Expires", presignExpires),
				)
			})
		})
	if err != nil {
		return "", fmt.Errorf("presigning sts:GetCallerIdentity for EKS cluster %s: %w", clusterName, err)
	}
	return Prefix + base64.RawURLEncoding.EncodeToString([]byte(req.URL)), nil
}

// NewTokenSource returns an oauth2.TokenSource that mints EKS tokens for
// clusterName and re-mints one RefreshBefore its Lifetime runs out, so a
// client built on it (oauth2.Transport) keeps working for as long as it lives
// — a 15-minute token would otherwise end a long-running client mid-reconcile.
// Safe for concurrent use.
func NewTokenSource(cfg aws.Config, clusterName string) oauth2.TokenSource {
	return &source{
		now: time.Now,
		mint: func() (string, error) {
			// The source outlives the reconcile that built it, so it must not
			// hold that reconcile's context.
			return Token(context.Background(), cfg, clusterName)
		},
	}
}

type source struct {
	now  func() time.Time
	mint func() (string, error)

	mu     sync.Mutex
	token  string
	expiry time.Time
}

func (s *source) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.token == "" || !now.Before(s.expiry.Add(-RefreshBefore)) {
		tok, err := s.mint()
		if err != nil {
			return nil, err
		}
		s.token, s.expiry = tok, now.Add(Lifetime)
	}
	return &oauth2.Token{AccessToken: s.token, TokenType: "Bearer", Expiry: s.expiry}, nil
}
