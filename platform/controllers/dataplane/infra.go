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

package dataplane

import (
	"adhar-io/adhar/globals"
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"adhar-io/adhar/api/v1alpha1"
)

// ssaFieldOwner is the field manager used for all server-side applies.
const ssaFieldOwner = client.FieldOwner(v1alpha1.FieldManager)

// ssaApply server-side-applies obj with force ownership — the platform-wide SSA
// idiom (see platform/controllers/adharplatform/helpers.go). Centralised here so
// the one deprecation shim for client.Apply lives in a single place.
func ssaApply(ctx context.Context, c client.Client, obj client.Object) error {
	//nolint:staticcheck // client.Apply is the established platform-wide SSA patch idiom
	return c.Patch(ctx, obj, client.Apply, ssaFieldOwner, client.ForceOwnership)
}

// ensureInfra realises the underlying cluster and returns a client to it once
// reachable. The second return value reports readiness; a nil error with
// ready=false means "still provisioning, requeue".
func (r *DataPlaneReconciler) ensureInfra(ctx context.Context, dp *v1alpha1.DataPlane) (client.Client, bool, error) {
	switch dp.Spec.Infrastructure.Mode {
	case v1alpha1.InfraModeAdopt:
		return r.ensureAdopt(ctx, dp)
	case v1alpha1.InfraModeComposite:
		return r.ensureComposite(ctx, dp)
	case v1alpha1.InfraModeVCluster:
		return r.ensureVCluster(ctx, dp)
	default:
		return nil, false, fmt.Errorf("unknown infrastructure mode %q", dp.Spec.Infrastructure.Mode)
	}
}

// ensureAdopt registers an existing cluster from a referenced kubeconfig
// secret. Fully implemented: load the secret, build a client, verify
// reachability by querying the discovery endpoint.
func (r *DataPlaneReconciler) ensureAdopt(ctx context.Context, dp *v1alpha1.DataPlane) (client.Client, bool, error) {
	ref := dp.Spec.Infrastructure.KubeconfigSecretRef
	if ref == nil || ref.Name == "" {
		return nil, false, fmt.Errorf("mode=adopt requires spec.infrastructure.kubeconfigSecretRef")
	}
	ns := ref.Namespace
	if ns == "" {
		ns = controlPlaneNamespace
	}
	return r.clientFromKubeconfigSecret(ctx, dp, ref.Name, ns, true)
}

// ensureComposite server-side-applies a Cluster XR (owned for GC) and
// waits for the composition to publish a `<dp>-kubeconfig` connection secret.
// Real but tolerant: if the Cluster CRD is absent (e.g. envtest) the
// apply is skipped so reconciliation still converges deterministically.
func (r *DataPlaneReconciler) ensureComposite(ctx context.Context, dp *v1alpha1.DataPlane) (client.Client, bool, error) {
	logger := log.FromContext(ctx)

	xr := r.clusterFor(dp)
	if err := controllerutil.SetControllerReference(dp, xr, r.Scheme); err != nil {
		return nil, false, fmt.Errorf("setting owner reference on Cluster: %w", err)
	}
	if err := ssaApply(ctx, r.Client, xr); err != nil {
		if !isMissingKind(err) {
			return nil, false, fmt.Errorf("applying Cluster: %w", err)
		}
		logger.V(1).Info("Cluster CRD not installed; skipping XR apply", "error", err.Error())
	}

	// Record the composite reference on the spec once, so re-runs adopt the
	// existing XR rather than re-deriving it.
	if dp.Spec.Infrastructure.CompositeRef == nil {
		dp.Spec.Infrastructure.CompositeRef = &v1alpha1.NamedRef{Name: dp.Name, Namespace: controlPlaneNamespace}
		if err := r.Update(ctx, dp); err != nil {
			return nil, false, fmt.Errorf("recording compositeRef: %w", err)
		}
	}

	// The composition publishes the provider's kubeconfig as <dp>-kubeconfig;
	// every later phase uses the controller's own identity on the plane,
	// published as <dp>-access (see plane_identity.go).
	cl, ok, err := r.clientThroughPlaneIdentity(ctx, dp, dp.Name+"-kubeconfig")
	// A cloud refusing the composed resources is the likeliest reason the
	// kubeconfig never comes; say so rather than "not published yet".
	if reason, waiting := asWaiting(err); waiting {
		if failing := r.composedFailures(ctx, dp.Name); failing != "" {
			return nil, false, waitingf("%s; the cloud is refusing: %s", reason, failing)
		}
	}
	return cl, ok, err
}

// clientThroughPlaneIdentity returns a client on the plane as the controller's
// own identity (`<dp>-access`, a ServiceAccount token), bootstrapping it from
// providerSecret the first time. Every plane the platform builds goes through
// it: Karmada's push mode needs a bearer token, and both a composite plane's
// provider kubeconfig and a vcluster's (a client certificate) lack one, so
// without this neither could ever join the fleet (vcluster on AKS, 2026-12-10).
func (r *DataPlaneReconciler) clientThroughPlaneIdentity(ctx context.Context, dp *v1alpha1.DataPlane, providerSecret string) (client.Client, bool, error) {
	if cl, ok, err := r.clientFromKubeconfigSecret(ctx, dp, planeAccessSecretName(dp), controlPlaneNamespace, false); err != nil || ok {
		return cl, ok, err
	}
	if err := r.bootstrapPlaneIdentity(ctx, dp, providerSecret); err != nil {
		return nil, false, err
	}
	return r.clientFromKubeconfigSecret(ctx, dp, planeAccessSecretName(dp), controlPlaneNamespace, false)
}

// ensureVCluster realises a mode=vcluster plane as a vcluster (loft.sh) control
// plane running ON the management cluster, installed through an ArgoCD
// Application that ArgoCD is guaranteed to have (the foundation installs it
// before anything else). vcluster publishes its admin kubeconfig into the
// Secret `vc-<name>` in its own namespace; the controller copies that into the
// control-plane namespace as `<dp>-kubeconfig` (the name every later phase
// reads) and verifies the API server answers before reporting ready.
//
// Tolerant of ArgoCD not being installed yet (envtest, very early bootstrap):
// the phase simply stays "provisioning" until it is.
func (r *DataPlaneReconciler) ensureVCluster(ctx context.Context, dp *v1alpha1.DataPlane) (client.Client, bool, error) {
	logger := log.FromContext(ctx)

	app := r.vclusterFor(dp)
	if err := controllerutil.SetControllerReference(dp, app, r.Scheme); err != nil {
		return nil, false, fmt.Errorf("setting owner reference on vcluster Application: %w", err)
	}
	if err := ssaApply(ctx, r.Client, app); err != nil {
		if !isMissingKind(err) {
			return nil, false, fmt.Errorf("applying vcluster Application: %w", err)
		}
		logger.V(1).Info("ArgoCD Application CRD not installed; vcluster provisioning deferred", "error", err.Error())
		return nil, false, nil
	}

	// vcluster writes vc-<name> (key "config") into its namespace once the
	// syncer is up. Mirror it into the control-plane namespace under the
	// canonical name; the copy is owned by the DataPlane for garbage collection.
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: "vc-" + dp.Name, Namespace: vclusterNamespace(dp)}, src); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil // vcluster still coming up
		}
		return nil, false, fmt.Errorf("reading vcluster kubeconfig secret: %w", err)
	}
	raw := kubeconfigBytes(src)
	if len(raw) == 0 {
		return nil, false, nil
	}
	dst := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      dp.Name + "-kubeconfig",
			Namespace: controlPlaneNamespace,
			Labels:    map[string]string{dataPlaneLabelKey: dp.Name, "adhar.io/component": "vcluster-kubeconfig"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"config": raw},
	}
	if err := controllerutil.SetControllerReference(dp, dst, r.Scheme); err != nil {
		return nil, false, fmt.Errorf("setting owner reference on kubeconfig secret: %w", err)
	}
	if err := ssaApply(ctx, r.Client, dst); err != nil {
		return nil, false, fmt.Errorf("publishing %s-kubeconfig: %w", dp.Name, err)
	}

	return r.clientThroughPlaneIdentity(ctx, dp, dp.Name+"-kubeconfig")
}

// clientFromKubeconfigSecret loads a kubeconfig secret and builds a
// client.Client for the data plane, verifying reachability via discovery.
// When required is false, a missing secret is treated as "still provisioning"
// (ready=false, nil error) rather than a hard failure.
func (r *DataPlaneReconciler) clientFromKubeconfigSecret(ctx context.Context, dp *v1alpha1.DataPlane, name, ns string, required bool) (client.Client, bool, error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			if required {
				return nil, false, fmt.Errorf("kubeconfig secret %s/%s not found", ns, name)
			}
			return nil, false, nil // still provisioning
		}
		return nil, false, fmt.Errorf("getting kubeconfig secret %s/%s: %w", ns, name, err)
	}

	raw := kubeconfigBytes(secret)
	if len(raw) == 0 {
		if required {
			return nil, false, fmt.Errorf("kubeconfig secret %s/%s has no usable data", ns, name)
		}
		return nil, false, nil
	}

	restCfg, err := clientcmd.RESTConfigFromKubeConfig(raw)
	if err != nil {
		return nil, false, fmt.Errorf("parsing kubeconfig from %s/%s: %w", ns, name, err)
	}

	// Verify reachability and record the server version + endpoint.
	disc, err := discovery.NewDiscoveryClientForConfig(restCfg)
	if err != nil {
		return nil, false, fmt.Errorf("building discovery client: %w", err)
	}
	ver, err := disc.ServerVersion()
	if err != nil {
		// Unreachable — surface for adopt (hard), tolerate for provisioning.
		if required {
			return nil, false, fmt.Errorf("data plane unreachable: %w", err)
		}
		return nil, false, nil
	}
	dp.Status.KubernetesVersion = ver.GitVersion
	dp.Status.Endpoint = restCfg.Host

	cl, err := client.New(restCfg, client.Options{Scheme: r.Scheme})
	if err != nil {
		return nil, false, fmt.Errorf("building data plane client: %w", err)
	}
	return cl, true, nil
}

// clusterFor builds the Cluster XR for a mode=composite plane
// in the exact shape the XRD (platform/controlplane/configuration/xrd/
// cluster.xrd.yaml) validates: everything under spec.parameters, the provider
// as the XRD enum, node pools keyed by instanceType, and a compositionSelector
// that picks the per-cloud composition by its `provider` label.
func (r *DataPlaneReconciler) clusterFor(dp *v1alpha1.DataPlane) *unstructured.Unstructured {
	infra := dp.Spec.Infrastructure
	pools := make([]interface{}, 0, len(infra.NodePools))
	for _, p := range infra.NodePools {
		pool := map[string]interface{}{
			keyName:        p.Name,
			"instanceType": p.Size,
			"count":        int64(p.Count),
		}
		if p.GPU {
			pool["gpu"] = true
		}
		pools = append(pools, pool)
	}
	if len(pools) == 0 {
		pools = append(pools, map[string]interface{}{keyName: "default", "instanceType": defaultNodeSize(infra.Provider), "count": int64(2)})
	}
	xr := &unstructured.Unstructured{}
	xr.SetGroupVersionKind(clusterGVK)
	xr.SetName(dp.Name)
	xr.SetNamespace(controlPlaneNamespace)
	xr.SetLabels(map[string]string{dataPlaneLabelKey: dp.Name})
	selector := map[string]interface{}{
		"matchLabels": map[string]interface{}{"feature": "cluster", "provider": compositionProvider(infra.Provider)},
	}
	// Crossplane v2 namespaced XRs read composition selection from
	// spec.crossplane.*; the top-level copy satisfies the XRD's legacy
	// `required: [compositionSelector]` but is otherwise ignored.
	_ = unstructured.SetNestedMap(xr.Object, selector, "spec", "crossplane", "compositionSelector")
	_ = unstructured.SetNestedMap(xr.Object, selector, "spec", "compositionSelector")
	_ = unstructured.SetNestedMap(xr.Object, map[string]interface{}{
		"provider":     xrdProvider(infra.Provider),
		"region":       infra.Region,
		"version":      infra.Version,
		"controlPlane": map[string]interface{}{"endpointAccess": "Public"},
		"nodePools":    pools,
		"displayName":  dp.Name,
	}, "spec", "parameters")
	_ = unstructured.SetNestedMap(xr.Object, map[string]interface{}{
		keyName:     dp.Name + "-kubeconfig",
		"namespace": controlPlaneNamespace,
	}, "spec", "writeConnectionSecretToRef")
	return xr
}

// compositionProvider maps the platform provider names onto the `provider`
// label the cluster Compositions carry.
func compositionProvider(p v1alpha1.EnvironmentProvider) string {
	switch strings.ToLower(string(p)) {
	case "aws", "eks":
		return "aws"
	case "gcp", "gke", "google":
		return "gcp"
	case "azure", "aks":
		return "azure"
	case "do", "doks", "digitalocean":
		return "digitalocean"
	case "civo", "k3s":
		return "civo"
	default:
		return "kind"
	}
}

// xrdProvider maps the platform provider names onto the Cluster XRD
// enum (AWS_EKS, GCP_GKE, AZURE_AKS, DIGITALOCEAN_DOKS, CIVO_K3S, KIND).
func xrdProvider(p v1alpha1.EnvironmentProvider) string {
	switch compositionProvider(p) {
	case "aws":
		return "AWS_EKS"
	case "gcp":
		return "GCP_GKE"
	case "azure":
		return "AZURE_AKS"
	case "digitalocean":
		return "DIGITALOCEAN_DOKS"
	case "civo":
		return "CIVO_K3S"
	default:
		return "KIND"
	}
}

// defaultNodeSize is the smallest sensible worker size per cloud, used when a
// composite plane declares no node pools.
func defaultNodeSize(p v1alpha1.EnvironmentProvider) string {
	switch compositionProvider(p) {
	case "aws":
		return "t3.medium"
	case "gcp":
		return "e2-standard-2"
	case "azure":
		return "Standard_B2s"
	case "digitalocean":
		return "s-2vcpu-4gb"
	case "civo":
		return "g4s.kube.medium"
	default:
		return "local"
	}
}

// vclusterChartVersion pins the vcluster chart the controller installs for
// mode=vcluster; keep it in step with platform/stack/packages/core/vcluster.
const (
	vclusterChartRepo    = "https://charts.loft.sh"
	vclusterChartName    = "vcluster"
	vclusterChartVersion = "0.38.1"

	// vclusterKubernetesImageTag is the Kubernetes INSIDE a vcluster plane
	// (ghcr.io/loft-sh/kubernetes). Chart 0.38.1 defaults to v1.36.8; the
	// platform runs v1.38 and loft publishes no v1.38 image yet (2026-12-31),
	// so this is the newest there is. Move it to v1.38.x as soon as it is
	// published. Keep in step with platform/stack/packages/core/vcluster
	// values.yaml and compositions/cluster/vcluster.yaml
	// (TestVclusterKubernetesIsPinnedEverywhere).
	vclusterKubernetesImageTag = "v1.37.4"
)

// vclusterNamespace is the host namespace a mode=vcluster plane runs in.
func vclusterNamespace(dp *v1alpha1.DataPlane) string { return "dp-" + dp.Name }

// vclusterServer is the adhar-controlplane URL of the vcluster API server — what the
// exported kubeconfig points at, so ArgoCD on the management cluster can reach
// the plane without any external exposure.
func vclusterServer(dp *v1alpha1.DataPlane) string {
	return fmt.Sprintf("https://%s.%s.svc.cluster.local", dp.Name, vclusterNamespace(dp))
}

// vclusterFor builds the ArgoCD Application that installs the vcluster chart
// for a mode=vcluster plane. ArgoCD (not Helm-in-process) so the install is
// declarative, self-healing and visible in the same UI as every other
// platform component.
func (r *DataPlaneReconciler) vclusterFor(dp *v1alpha1.DataPlane) *unstructured.Unstructured {
	ns := vclusterNamespace(dp)
	values := map[string]interface{}{
		"exportKubeConfig": map[string]interface{}{
			"server": vclusterServer(dp),
		},
		// A vcluster has no kubelets of its own: serve metrics.k8s.io by
		// proxying the host's metrics API instead of running metrics-server
		// inside (which only sees 403s from the host kubelets). The workload
		// profile skips metrics-server on vcluster planes accordingly.
		"integrations": map[string]interface{}{
			"metricsServer": map[string]interface{}{"enabled": true, "nodes": true, "pods": true},
		},
		"controlPlane": map[string]interface{}{
			"distro": map[string]interface{}{
				"k8s": map[string]interface{}{
					"image": map[string]interface{}{"tag": vclusterKubernetesImageTag},
				},
			},
			"ingress": map[string]interface{}{"enabled": false},
			"proxy": map[string]interface{}{
				"extraSANs": []interface{}{
					dp.Name + "." + ns + ".svc.cluster.local",
					dp.Name + "." + ns + ".svc",
				},
			},
			"statefulSet": map[string]interface{}{
				"persistence": map[string]interface{}{
					"volumeClaim": map[string]interface{}{"enabled": true, "size": "10Gi"},
				},
			},
		},
	}
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(argoApplicationGVK)
	app.SetName("dp-" + dp.Name + "-vcluster")
	app.SetNamespace(controlPlaneNamespace)
	app.SetLabels(map[string]string{dataPlaneLabelKey: dp.Name, "adhar.io/component": "vcluster"})
	// Cascade: deleting the Application removes the vcluster it installed.
	//
	// The name must be `resources-finalizer.argocd.argoproj.io` — with the
	// `argocd.` segment. ArgoCD recognises only that string; the shorter
	// `resources-finalizer.argoproj.io` is added happily by the API server and
	// then never removed by anyone, so the Application hangs in Terminating
	// forever and the resources it owns are never pruned. Verified on a live
	// cluster: an Application carrying the short name sat deleting for 12+
	// minutes while the controller logged `process_finalizers_ms=0` every pass.
	app.SetFinalizers([]string{globals.ArgoCDResourcesFinalizer})
	app.Object["spec"] = map[string]interface{}{
		"project": "default",
		"source": map[string]interface{}{
			"repoURL":        vclusterChartRepo,
			"chart":          vclusterChartName,
			"targetRevision": vclusterChartVersion,
			"helm": map[string]interface{}{
				"releaseName":  dp.Name,
				"valuesObject": values,
			},
		},
		"destination": map[string]interface{}{
			"server":    "https://kubernetes.default.svc",
			"namespace": ns,
		},
		"syncPolicy": map[string]interface{}{
			"automated":   map[string]interface{}{"prune": true, "selfHeal": true},
			"syncOptions": []interface{}{"CreateNamespace=true", "ServerSideApply=true"},
		},
	}
	return app
}

// deleteManagedInfra deletes the controller-created infra (Cluster or
// vcluster) during finalize. Best-effort and tolerant of already-deleted or
// never-created resources (missing CRD).
func (r *DataPlaneReconciler) deleteManagedInfra(ctx context.Context, dp *v1alpha1.DataPlane) error {
	var obj *unstructured.Unstructured
	switch dp.Spec.Infrastructure.Mode {
	case v1alpha1.InfraModeComposite:
		obj = r.clusterFor(dp)
	case v1alpha1.InfraModeVCluster:
		obj = r.vclusterFor(dp)
	default:
		return nil
	}
	if err := r.Delete(ctx, obj); err != nil {
		if !apierrors.IsNotFound(err) && !isMissingKind(err) {
			return err
		}
	}
	if dp.Spec.Infrastructure.Mode == v1alpha1.InfraModeVCluster {
		// ArgoCD created the host namespace (CreateNamespace=true) but does not
		// own it; remove it once the Application cascade has run.
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: vclusterNamespace(dp)}}
		if err := r.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// kubeconfigBytes extracts kubeconfig data from a connection/kubeconfig secret,
// tolerating the common key names used by Crossplane, vcluster and adopt flows.
func kubeconfigBytes(secret *corev1.Secret) []byte {
	for _, key := range []string{"kubeconfig", "value", "config", "kubeConfig"} {
		if v, ok := secret.Data[key]; ok && len(v) > 0 {
			return v
		}
	}
	return nil
}

// isMissingKind reports whether an apply/delete failed because the target CRD
// is not installed — the tolerated case under envtest and pre-CRD clusters.
func isMissingKind(err error) bool {
	if err == nil {
		return false
	}
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err)
}
