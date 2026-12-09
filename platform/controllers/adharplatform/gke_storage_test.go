package adharplatform

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

// On GKE the default class (standard-rwo) is pd-balanced and draws on the
// SSD_TOTAL_GB quota. The stores that name adhar-block are the largest volumes
// the platform has (~310 GiB), so adhar-block there is pd-standard through
// GKE's PD CSI driver, labelled with the install id, and never the default —
// not an alias of standard-rwo.
func TestGKEBlockStorageStaysOffTheSSDQuota(t *testing.T) {
	ctx := context.Background()
	s := storageScheme(t)
	r := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(
		class("standard-rwo", gkePDProvisioner, true),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace},
			Data: map[string]string{"provider": "gcp", globals.ClusterSpecClusterModeKey: "managed",
				globals.ClusterSpecInstallIDKey: "abc123"},
		},
	).Build(), Scheme: s}
	gke := &v1alpha1.AdharPlatform{Spec: v1alpha1.AdharPlatformSpec{Provider: v1alpha1.ProviderGKE}}
	if err := r.reconcileBlockStorageClass(ctx, gke); err != nil {
		t.Fatal(err)
	}
	got := &storagev1.StorageClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: globals.BlockStorageClass}, got); err != nil {
		t.Fatalf("a managed GKE cluster has no %s: %v", globals.BlockStorageClass, err)
	}
	if got.Provisioner != gkePDProvisioner || got.Parameters["type"] != "pd-standard" {
		t.Errorf("adhar-block on GKE = %s %v, want %s with type pd-standard (DISKS_TOTAL_GB, not SSD_TOTAL_GB)",
			got.Provisioner, got.Parameters, gkePDProvisioner)
	}
	if got.Parameters["labels"] != "adhar-cluster-id=abc123" {
		t.Errorf("adhar-block disks carry labels %q; `adhar down` finds a cluster's disks by its install id", got.Parameters["labels"])
	}
	if got.Annotations[defaultStorageClassAnnotation] == "true" {
		t.Error("adhar-block must not become the default: small database volumes stay on pd-balanced")
	}
	if got.VolumeBindingMode == nil || *got.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer {
		t.Error("a zonal disk must bind where its pod schedules (WaitForFirstConsumer)")
	}

	for _, tc := range []struct{ provider, mode string }{
		{"gcp", "compute"}, {"aws", "managed"}, {"civo", "managed"}, {"gcp", "provided"},
	} {
		if sc := managedBlockStorageClass(tc.provider, tc.mode, "x"); sc != nil {
			t.Errorf("%s/%s got the GKE block class; only a managed GKE cluster should", tc.provider, tc.mode)
		}
	}
}
