package adharplatform

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/models"
)

// The platform's models are CONFIGURATION (globalSettings.ai.models), not stack
// content: `adhar up` records the catalog on the AdharPlatform spec, and
// staging — the same step that renders *.tmpl and rewrites the host — writes
// it over ai/adhar-models/manifests/models.yaml and sets the adhar-models
// ApplicationSet element from `enabled`. The checked-in models.yaml is the
// built-in catalog (TestAdharModelsManifestIsTheBuiltinCatalog), so a default
// configuration and an unconfigured stack seed the same bytes.
//
// A platform whose spec predates these fields (AIConfigured false) is staged
// exactly as the stack ships, so `adhar upgrade` of an older platform changes
// nothing about its models.

const (
	// adharModelsManifestSuffix is models.yaml relative to the packages tree.
	adharModelsManifestSuffix = "ai/adhar-models/manifests/models.yaml"
	// AdharModelsAppSetElement is the ApplicationSet element of ai/adhar-models.
	AdharModelsAppSetElement = "adhar-models"
)

// isAdharModelsManifest reports whether a source path being staged is
// models.yaml, whatever directory staging started from.
func isAdharModelsManifest(srcPath string) bool {
	return strings.HasSuffix(filepath.ToSlash(srcPath), "/"+adharModelsManifestSuffix)
}

// AIModelsManifest renders the configured catalog as the Model XRs
// models.yaml carries. ok is false when the stack's own file must stand: a
// spec that recorded no AI settings, or models off (the element is then
// disabled, and a catalog that was never validated is not rendered).
func AIModelsManifest(spec v1alpha1.BuildCustomizationSpec) (out []byte, ok bool, err error) {
	if !spec.AIConfigured || !spec.AIModelsEnabled {
		return nil, false, nil
	}
	var entries []models.Entry
	if strings.TrimSpace(spec.AIModelCatalog) != "" {
		if err := json.Unmarshal([]byte(spec.AIModelCatalog), &entries); err != nil {
			return nil, false, fmt.Errorf("reading the recorded model catalog: %w", err)
		}
	}
	specs, err := models.Resolve(entries, spec.AIModelDefault)
	if err != nil {
		return nil, false, fmt.Errorf("resolving globalSettings.ai.models.catalog: %w", err)
	}
	out, err = models.RenderXRs(specs, spec.AIModelDefault)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// AIAppSetToggles are the ApplicationSet elements the AI settings decide:
// adhar-models follows ai.models.enabled. Nil (nothing forced) for a spec that
// recorded no AI settings.
func AIAppSetToggles(spec v1alpha1.BuildCustomizationSpec) map[string]bool {
	if !spec.AIConfigured {
		return nil
	}
	return map[string]bool{AdharModelsAppSetElement: spec.AIModelsEnabled}
}

// withAppSetToggles sets the named elements' `enabled` flags; elements the
// file does not declare are left alone.
func withAppSetToggles(appset []byte, toggles map[string]bool) []byte {
	return setAppSetFlags(appset, toggles)
}
