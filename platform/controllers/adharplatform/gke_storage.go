package adharplatform

import (
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"adhar-io/adhar/globals"
	provider "adhar-io/adhar/platform/providers"
)

// adhar-block on GKE.
//
// Everywhere else a managed cluster gets adhar-block as an alias of its default
// class (reconcileBlockStorageClass). On GKE that default is `standard-rwo`, a
// pd-balanced disk, and pd-balanced draws on the region's SSD_TOTAL_GB quota —
// 500 GB on the project this was built against, 250 GB by default. The stores
// that ask for adhar-block by name are the big ones (RustFS 150 GiB, the
// Harbor registry 100 GiB, Loki 50 GiB, Nexus), ~310 GiB together, and the
// production profile's static claims come to ~510 GiB before a single CNPG
// database: on the alias the quota ran out partway through the bring-up and
// the remaining claims sat Pending on QUOTA_EXCEEDED.
//
// So on GKE adhar-block is what it is on a self-managed GCP cluster under
// `disk_type: auto` (gcp.persistentVolumeDiskType): pd-standard through GKE's
// own PD CSI driver, drawing on DISKS_TOTAL_GB, with the install id as a disk
// label so `adhar down` can find the disks. Throughput on pd-standard scales
// with size, which suits exactly these large volumes. The default class stays
// pd-balanced for the small database volumes, where pd-standard's per-GB
// throughput would be a few MB/s; CI workspaces have their own pd-balanced
// class (adhar-ci). Guard: TestGKEBlockStorageStaysOffTheSSDQuota.
const (
	gkePDProvisioner = "pd.csi.storage.gke.io"
	gkePDStandard    = "pd-standard"
)

// managedBlockStorageClass is the adhar-block a managed cluster gets instead of
// the alias of its default class, or nil when the alias is right.
func managedBlockStorageClass(providerName, clusterMode, installID string) *storagev1.StorageClass {
	mode, err := provider.NormalizeClusterMode(clusterMode)
	if err != nil || mode != provider.ClusterModeManaged {
		return nil
	}
	if c := provider.CanonicalProviderName(providerName); c != "gcp" && c != "gke" {
		return nil
	}
	params := map[string]string{"type": gkePDStandard}
	if installID != "" {
		params["labels"] = provider.ClusterIDLabel + "=" + installID
	}
	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingWaitForFirstConsumer
	expand := true
	return &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:   globals.BlockStorageClass,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "adhar"},
			// Opt-in, never the default: see the note above.
			Annotations: map[string]string{defaultStorageClassAnnotation: "false"},
		},
		Provisioner:          gkePDProvisioner,
		Parameters:           params,
		ReclaimPolicy:        &reclaim,
		VolumeBindingMode:    &binding,
		AllowVolumeExpansion: &expand,
	}
}
