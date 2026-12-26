package adharplatform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

// The platform's own PlatformConfig. The kind existed — an XRD, a Composition
// rendering ConfigMap adhar-platform-config, a Console page under Adhar
// Resources → Tenancy — and nothing ever created one, so that page was empty
// on every cluster and a workload asking "what host am I on?" found no answer.
// It describes the platform as `adhar up` built it; it does not configure
// anything. The controller re-applies it on every pass under its own field
// manager, so a field someone adds by hand is kept while the facts it
// publishes cannot drift from the AdharPlatform they come from.
const (
	// PlatformConfigName is the one PlatformConfig the platform publishes.
	PlatformConfigName = "platform"
	// platformConfigFieldManager owns the fields below, and only them.
	platformConfigFieldManager = "adhar-platform-config"
)

var platformConfigGVK = schema.GroupVersionKind{Group: "platform.adhar.io", Version: "v1alpha1", Kind: "PlatformConfig"}

// platformConfigObject is the PlatformConfig a platform with this spec
// publishes. Pure, so a test can read it without a cluster.
func platformConfigObject(spec v1alpha1.AdharPlatformSpec) *unstructured.Unstructured {
	bc := spec.BuildCustomization
	bc.Normalize()

	provider := string(spec.Provider)
	if provider == "" {
		provider = string(v1alpha1.ProviderKind) // empty is treated as kind everywhere
	}
	protocol := bc.Protocol
	if protocol == "" {
		protocol = "https"
	}

	// The schema declares features as booleans and settings as strings; a
	// value of any other type is refused by the API server for the whole object.
	features := map[string]interface{}{
		"edgeDNS":            bc.DNSProvider != "",
		"publicCertificates": bc.HasDNS01(),
		"highAvailability":   bc.EnableHAMode,
		"nodeAutoscaling":    spec.Autoscaling != nil && spec.Autoscaling.Enabled,
		"selfHostedModels":   bc.AIModelsEnabled,
	}
	settings := map[string]interface{}{}
	if bc.Host != "" {
		settings["url"] = protocol + "://" + bc.Host + bc.PortSuffix
	}
	if bc.ClusterName != "" {
		settings["clusterName"] = bc.ClusterName
	}
	if bc.DNSProvider != "" {
		settings["dnsProvider"] = bc.DNSProvider
	}

	parameters := map[string]interface{}{
		"namespace":       globals.AdharSystemNamespace,
		"defaultProvider": provider,
		"features":        features,
		"settings":        settings,
	}
	if bc.Host != "" {
		parameters["domain"] = bc.Host
	}

	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"parameters": parameters},
	}}
	obj.SetGroupVersionKind(platformConfigGVK)
	obj.SetName(PlatformConfigName)
	obj.SetNamespace(globals.AdharSystemNamespace)
	obj.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "adhar"})
	obj.SetAnnotations(map[string]string{
		"adhar.io/description": "The platform as adhar up built it, published by the adhar controller. " +
			"Read it (or ConfigMap adhar-platform-config); editing these fields changes nothing.",
	})
	return obj
}

// reconcilePlatformConfig applies the platform's PlatformConfig once the
// control plane has defined the kind. Best effort: a refusal is returned for
// the caller to log, never allowed to hold the reconcile. Skips the request
// when the spec has not changed since the last successful apply.
func (r *AdharPlatformReconciler) reconcilePlatformConfig(ctx context.Context, resource *v1alpha1.AdharPlatform) error {
	obj := platformConfigObject(resource.Spec)
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if digest == r.platformConfigApplied {
		return nil
	}
	if err := r.Patch(ctx, obj, client.Apply,
		client.FieldOwner(platformConfigFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("publishing PlatformConfig %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	r.platformConfigApplied = digest
	log.FromContext(ctx).Info("Published the platform's PlatformConfig", "name", PlatformConfigName)
	return nil
}
