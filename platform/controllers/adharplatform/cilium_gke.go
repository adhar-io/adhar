package adharplatform

import (
	"bytes"
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
)

// GKE nodes keep their CNI plugins in /home/kubernetes/bin, and that is the
// only directory their containerd searches. The generated manifest installs
// cilium-cni into /opt/cni/bin — the chart default, right for kubeadm and
// Kind — so on GKE every pod sandbox would fail with "failed to find plugin
// cilium-cni" behind a Cilium that reports itself healthy. Cilium's own GKE
// install sets `cni.binPath=/home/kubernetes/bin`; this is that value applied
// to the rendered manifest, in the three places the chart puts it: the
// cni-path hostPath and the BIN_PATH of the two init containers that run
// helpers on the host (mount-cgroup, apply-sysctl-overwrites).
const gkeCNIBinDir = "/home/kubernetes/bin"

var (
	ciliumCNIHostPath = []byte("      - name: cni-path\n        hostPath:\n          path:  /opt/cni/bin\n")
	ciliumBinPathEnv  = []byte("        - name: BIN_PATH\n          value: /opt/cni/bin\n")
)

// On a cluster that had pods before Cilium (every GKE cluster: GKE starts its
// own system pods on its own CNI the moment a node registers), those pods keep
// GKE's network, and Cilium's IPAM allocates from the same per-node pod range
// without knowing which addresses GKE's plugin already handed out. The
// operator's unmanaged-pod watcher restarts such pods onto Cilium, but its
// default selector is `k8s-app=kube-dns`: on the first GKE run 75 of 79 pods
// were still on GKE's network after every agent was Ready. An EMPTY selector
// restarts every pod Cilium does not manage (verified live: the operator logs
// `--pod-restart-selector=”`); host-network pods are never restarted.
var (
	ciliumWatcherInterval = []byte("\n  unmanaged-pod-watcher-interval: \"15s\"\n")
	ciliumRestartAnyPod   = []byte("\n  unmanaged-pod-watcher-interval: \"15s\"\n  pod-restart-selector: \"\"\n")
)

// withCiliumRestartingEveryUnmanagedPod widens the unmanaged-pod watcher to
// every pod. False, unchanged, when the anchor is gone.
func withCiliumRestartingEveryUnmanagedPod(manifest []byte) ([]byte, bool) {
	if bytes.Count(manifest, ciliumWatcherInterval) != 1 || bytes.Contains(manifest, []byte("pod-restart-selector:")) {
		return manifest, false
	}
	return bytes.Replace(manifest, ciliumWatcherInterval, ciliumRestartAnyPod, 1), true
}

// ciliumBinPathEnvCount is how many init containers carry BIN_PATH.
const ciliumBinPathEnvCount = 2

// withCiliumCNIBinDir moves Cilium's CNI binaries to dir. It reports false,
// changing nothing, when the manifest no longer carries every anchor: a
// half-moved install (binaries in one directory, host helpers in another) is
// worse than a stock one, and a regenerated chart must be looked at.
func withCiliumCNIBinDir(manifest []byte, dir string) ([]byte, bool) {
	if bytes.Count(manifest, ciliumCNIHostPath) != 1 || bytes.Count(manifest, ciliumBinPathEnv) != ciliumBinPathEnvCount {
		return manifest, false
	}
	out := bytes.Replace(manifest, ciliumCNIHostPath,
		[]byte("      - name: cni-path\n        hostPath:\n          path:  "+dir+"\n"), 1)
	out = bytes.ReplaceAll(out, ciliumBinPathEnv,
		[]byte("        - name: BIN_PATH\n          value: "+dir+"\n"))
	return out, true
}

// cniBinDirFor is the CNI binary directory a cluster's nodes use when it is
// not the chart default, or "" when it is. Only GKE moves it; a provided
// cluster's CNI is its owner's and is never installed by the platform.
func cniBinDirFor(providerName, clusterMode string) string {
	mode, err := provider.NormalizeClusterMode(clusterMode)
	if err != nil || mode != provider.ClusterModeManaged {
		return ""
	}
	switch provider.CanonicalProviderName(providerName) {
	case "gcp", string(v1alpha1.ProviderGKE):
		return gkeCNIBinDir
	}
	return ""
}

// clusterCNIBinDir reads provider and mode from the cluster-spec ConfigMap
// the CLI records at bootstrap, falling back to the AdharPlatform's provider.
func (r *AdharPlatformReconciler) clusterCNIBinDir(ctx context.Context, resource *v1alpha1.AdharPlatform) string {
	providerName := string(resource.Spec.Provider)
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace}, cm); err != nil {
		return ""
	}
	if p := cm.Data["provider"]; p != "" {
		providerName = p
	}
	return cniBinDirFor(providerName, cm.Data[globals.ClusterSpecClusterModeKey])
}

// GKE admits a pod at the system-node-critical or system-cluster-critical
// priority only in a namespace holding a ResourceQuota scoped to those classes
// (it ships one, `gcp-critical-pods`, in kube-system). Cilium's agent, Envoy
// and operator run in adhar-system at exactly those classes, so on the first
// GKE run their controllers were refused every pod — "insufficient quota to
// match these scopes: [{PriorityClass In [system-node-critical
// system-cluster-critical]}]" — and the cluster had no Cilium at all while the
// rest of the platform came up on GKE's own network. Harbor's node trust
// DaemonSet, Karmada and the GPU operator use the same classes.
//
// Detected, not assumed: wherever kube-system carries GKE's quota (a managed
// GKE cluster, or one adopted with `clusterMode: provided`), adhar-system gets
// the same scope and limit. Elsewhere nothing is created. Cilium's own chart
// does the same on GKE (`resourceQuotas.enabled`). Guard:
// TestCriticalPodsAreAdmittedWhereTheClusterLimitsThem.
const (
	gkeCriticalPodsQuota   = "gcp-critical-pods"
	adharCriticalPodsQuota = "adhar-critical-pods"
)

// criticalPodsQuotaFor mirrors the cluster's critical-pods quota into the
// platform namespace, or returns nil when the cluster has none.
func criticalPodsQuotaFor(source *corev1.ResourceQuota) *corev1.ResourceQuota {
	if source == nil || source.Spec.ScopeSelector == nil {
		return nil
	}
	return &corev1.ResourceQuota{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      adharCriticalPodsQuota,
			Namespace: globals.AdharSystemNamespace,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "adhar"},
		},
		Spec: corev1.ResourceQuotaSpec{
			Hard:          source.Spec.Hard.DeepCopy(),
			ScopeSelector: source.Spec.ScopeSelector.DeepCopy(),
		},
	}
}

func (r *AdharPlatformReconciler) reconcileCriticalPodsQuota(ctx context.Context, resource *v1alpha1.AdharPlatform) error {
	source := &corev1.ResourceQuota{}
	err := r.Get(ctx, client.ObjectKey{Name: gkeCriticalPodsQuota, Namespace: "kube-system"}, source)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading kube-system/%s: %w", gkeCriticalPodsQuota, err)
	}
	quota := criticalPodsQuotaFor(source)
	if quota == nil {
		return nil
	}
	manifest, err := yaml.Marshal(quota)
	if err != nil {
		return err
	}
	if err := r.applyManifest(ctx, manifest, resource, "critical-pods quota"); err != nil {
		return fmt.Errorf("admitting critical-priority platform pods: %w", err)
	}
	return nil
}
