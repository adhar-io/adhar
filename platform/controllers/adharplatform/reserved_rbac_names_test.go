package adharplatform

import (
	"strings"
	"testing"
)

// No package may ship RBAC named under `system:`. Kubernetes reserves that
// prefix for its own roles, and DigitalOcean enforces the reservation: DOKS's
// ValidatingAdmissionPolicy `deny-system-rbac-deletion` refuses to DELETE any
// Role, ClusterRole or binding so named — including ones the platform created.
// The metrics-server chart's `system:metrics-server` roles therefore could not be
// pruned, and a composite DOKS DataPlane hung in deletion behind that Argo CD
// Application's resources finalizer (2026-12-10). A roleRef TO a real system
// role (`system:auth-delegator`) is fine; only the objects we create matter.
func TestNoPackageShipsRBACUnderTheReservedSystemPrefix(t *testing.T) {
	rbacKinds := map[string]bool{"Role": true, "ClusterRole": true, "RoleBinding": true, "ClusterRoleBinding": true}
	seen := 0
	for _, path := range stackPackageManifests(t) {
		for _, doc := range yamlDocs(t, path) {
			api, _ := doc["apiVersion"].(string)
			kind, _ := doc["kind"].(string)
			if !strings.HasPrefix(api, "rbac.authorization.k8s.io/") || !rbacKinds[kind] {
				continue
			}
			seen++
			if name, _ := metaName(doc).(string); strings.HasPrefix(name, "system:") {
				t.Errorf("%s: %s %q uses the reserved `system:` prefix — DOKS refuses to delete it, so Argo CD can never prune it; rename it in the package's generator",
					rel(t, path), kind, name)
			}
		}
	}
	if seen < 50 {
		t.Fatalf("saw only %d RBAC objects; the stack walk is not reading the packages", seen)
	}
}
