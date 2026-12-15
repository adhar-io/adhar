package dataplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"adhar-io/adhar/api/v1alpha1"
)

// A composite plane's kubeconfig comes from its cloud provider, and what it
// carries differs by cloud: DigitalOcean's holds a token that expires, AKS and
// k3s hold client certificates, and GKE's holds NO credential at all — the
// endpoint and CA, and an empty user, because GKE expects a Google OAuth token
// from an exec plugin the controller does not have. Argo CD can store a token
// or a certificate; Karmada's push mode accepts only a bearer token.
//
// So the provider's kubeconfig is used once, to BOOTSTRAP: the controller
// creates its own ServiceAccount on the plane, bound to cluster-admin (what
// `karmadactl join` creates too), and publishes a kubeconfig carrying that
// account's token as `<dp>-access`. Argo CD, Karmada, the mesh and the
// observability phase all read that Secret, so every phase works the same way
// whatever the cloud put in the original.
const (
	planeIdentityName      = "adhar-dataplane"
	planeIdentityNamespace = "kube-system"
	planeIdentityTokenName = "adhar-dataplane-token"

	// gcpCredentialsSecret is the service-account key the CLI stores for the
	// platform (also read by the Crossplane ProviderConfig); key `credentials`.
	gcpCredentialsSecret = "gcp-credentials"
	gcpCredentialsKey    = "credentials"
	gcpCloudPlatform     = "https://www.googleapis.com/auth/cloud-platform"
)

// planeAccessSecretName is the kubeconfig every phase after infra reads for a
// composite plane: the controller's own identity on it.
func planeAccessSecretName(dp *v1alpha1.DataPlane) string {
	return dp.Name + "-access"
}

// waitingError is a reason the plane is not ready YET. It is not a failure: the
// DataPlane stays Provisioning, and the reason is shown instead of a bare
// "waiting for infra" that leaves an operator to guess (a GKE plane once sat
// behind exactly that for twenty minutes, every request answered 401).
type waitingError struct{ reason string }

func (w *waitingError) Error() string { return w.reason }

func waitingf(format string, a ...any) error {
	return &waitingError{reason: fmt.Sprintf(format, a...)}
}

// asWaiting reports the reason when err only means "not yet".
func asWaiting(err error) (string, bool) {
	var w *waitingError
	if errors.As(err, &w) {
		return w.reason, true
	}
	return "", false
}

// carriesCredential reports whether a rest.Config can authenticate on its own.
func carriesCredential(c *rest.Config) bool {
	return c.BearerToken != "" || c.BearerTokenFile != "" ||
		len(c.CertData) > 0 || c.CertFile != "" ||
		c.ExecProvider != nil || c.AuthProvider != nil || c.Username != ""
}

// withProviderCredential supplies the credential a provider-issued kubeconfig
// cannot give the controller. GKE's kubeconfig leaves it out (a Google token
// is added); an EKS kubeconfig delegates it to an exec plugin the controller
// image does not have (a token is minted in process, eks_identity.go). Any
// other exec plugin, and any other cloud whose kubeconfig has no credential,
// is reported rather than tried anonymously.
func (r *DataPlaneReconciler) withProviderCredential(ctx context.Context, dp *v1alpha1.DataPlane, cfg *rest.Config) error {
	if cfg.ExecProvider != nil {
		return r.withEKSToken(ctx, dp, cfg)
	}
	if carriesCredential(cfg) {
		return nil
	}
	if compositionProvider(dp.Spec.Infrastructure.Provider) != "gcp" {
		return fmt.Errorf("the kubeconfig the %s composition published carries no credential, and the controller "+
			"knows no way to supply one for that cloud", dp.Spec.Infrastructure.Provider)
	}
	ts, err := r.googleTokenSource(ctx)
	if err != nil {
		return err
	}
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &oauth2.Transport{Source: ts, Base: rt}
	})
	return nil
}

// googleTokenSource mints Google OAuth tokens as the platform's GCP service
// account (the same key Crossplane uses to create the cluster, so the identity
// that created the cluster is the one that bootstraps it), falling back to the
// pod's ambient credentials when no key is stored.
func (r *DataPlaneReconciler) googleTokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	s := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: controlPlaneNamespace, Name: gcpCredentialsSecret}, s)
	switch {
	case err == nil && len(s.Data[gcpCredentialsKey]) > 0:
		// The token source outlives this reconcile, so it must not hold its context.
		creds, cerr := google.CredentialsFromJSONWithType(context.Background(), s.Data[gcpCredentialsKey],
			google.ServiceAccount, gcpCloudPlatform)
		if cerr != nil {
			return nil, fmt.Errorf("reading %s/%s: %w", controlPlaneNamespace, gcpCredentialsSecret, cerr)
		}
		return creds.TokenSource, nil
	case err != nil && !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("reading %s/%s: %w", controlPlaneNamespace, gcpCredentialsSecret, err)
	}
	ts, err := google.DefaultTokenSource(context.Background(), gcpCloudPlatform)
	if err != nil {
		return nil, fmt.Errorf("no %s/%s Secret and no ambient Google credentials: %w",
			controlPlaneNamespace, gcpCredentialsSecret, err)
	}
	return ts, nil
}

// bootstrapPlaneIdentity creates the controller's identity on the plane from
// the provider's kubeconfig and publishes `<dp>-access`. Idempotent; returns a
// waitingError while the plane cannot be reached or the token is not minted.
func (r *DataPlaneReconciler) bootstrapPlaneIdentity(ctx context.Context, dp *v1alpha1.DataPlane, providerSecret string) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: providerSecret, Namespace: controlPlaneNamespace}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return waitingf("the composition has not published %s/%s yet", controlPlaneNamespace, providerSecret)
		}
		return fmt.Errorf("getting kubeconfig secret %s/%s: %w", controlPlaneNamespace, providerSecret, err)
	}
	raw := kubeconfigBytes(secret)
	if len(raw) == 0 {
		return waitingf("%s/%s has no kubeconfig yet", controlPlaneNamespace, providerSecret)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(raw)
	if err != nil {
		return fmt.Errorf("parsing kubeconfig from %s/%s: %w", controlPlaneNamespace, providerSecret, err)
	}
	if err := r.withProviderCredential(ctx, dp, cfg); err != nil {
		return err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return fmt.Errorf("building discovery client: %w", err)
	}
	if _, err := disc.ServerVersion(); err != nil {
		return waitingf("the plane's API server at %s does not answer yet: %v", cfg.Host, err)
	}
	plane, err := client.New(cfg, client.Options{Scheme: r.Scheme})
	if err != nil {
		return fmt.Errorf("building data plane client: %w", err)
	}

	token, err := ensurePlaneServiceAccountToken(ctx, plane)
	if err != nil || token == "" {
		return err
	}

	kc := clientcmdapi.NewConfig()
	kc.Clusters[dp.Name] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos[planeIdentityName] = &clientcmdapi.AuthInfo{Token: token}
	kc.Contexts[dp.Name] = &clientcmdapi.Context{Cluster: dp.Name, AuthInfo: planeIdentityName}
	kc.CurrentContext = dp.Name
	out, err := clientcmd.Write(*kc)
	if err != nil {
		return fmt.Errorf("writing the access kubeconfig: %w", err)
	}
	access := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      planeAccessSecretName(dp),
			Namespace: controlPlaneNamespace,
			Labels:    map[string]string{dataPlaneLabelKey: dp.Name, "adhar.io/component": "dataplane-access"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"kubeconfig": out},
	}
	if err := controllerutil.SetControllerReference(dp, access, r.Scheme); err != nil {
		return fmt.Errorf("setting owner reference on %s: %w", access.Name, err)
	}
	if err := ssaApply(ctx, r.Client, access); err != nil {
		return fmt.Errorf("publishing %s: %w", access.Name, err)
	}
	return nil
}

// ensurePlaneServiceAccountToken creates the ServiceAccount, its cluster-admin
// binding and a long-lived token Secret on the plane, and returns the token
// once the plane's token controller has filled it in ("" + waiting until then).
func ensurePlaneServiceAccountToken(ctx context.Context, plane client.Client) (string, error) {
	labels := map[string]string{"app.kubernetes.io/managed-by": "adhar"}
	sa := &corev1.ServiceAccount{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{Name: planeIdentityName, Namespace: planeIdentityNamespace, Labels: labels},
	}
	crb := &rbacv1.ClusterRoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: planeIdentityName, Labels: labels},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: planeIdentityName, Namespace: planeIdentityNamespace}},
	}
	tok := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: planeIdentityTokenName, Namespace: planeIdentityNamespace, Labels: labels,
			Annotations: map[string]string{corev1.ServiceAccountNameKey: planeIdentityName},
		},
		Type: corev1.SecretTypeServiceAccountToken,
	}
	for _, obj := range []client.Object{sa, crb, tok} {
		if err := ssaApply(ctx, plane, obj); err != nil {
			return "", fmt.Errorf("creating %s %s on the plane: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	got := &corev1.Secret{}
	if err := plane.Get(ctx, client.ObjectKeyFromObject(tok), got); err != nil {
		return "", fmt.Errorf("reading %s/%s on the plane: %w", planeIdentityNamespace, planeIdentityTokenName, err)
	}
	token := string(got.Data[corev1.ServiceAccountTokenKey])
	if token == "" {
		return "", waitingf("the plane has not minted the %s token yet", planeIdentityName)
	}
	return token, nil
}
