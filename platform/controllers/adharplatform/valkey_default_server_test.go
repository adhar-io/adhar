package adharplatform

import (
	"regexp"
	"strings"
	"testing"
)

// The Valkey server major every platform cache runs. An RDB written by a newer
// major cannot be read by an older one, so moving it is a planned migration.
const platformValkeyMajor = "8"

// A valkey-operator bump must not move every cache to a new Valkey major.
//
// The operator's ConfigMap names the server image of every Valkey CR without
// `spec.image`, which is every cache the Cache composition makes (it sets
// none). valkey-operator v0.5.0 moved that default from Valkey 8.1 to 9.2, so
// vendoring its bundle as is would have rolled every cache on the platform —
// the shared adhar-cache behind the SSO session stores included — onto a new
// major, irreversibly. data/valkey/generate-manifests.sh pins it; this keeps
// the pin, and the rewrite into adhar-system (ADR-0011) the same script makes,
// from being lost to a plain re-vendoring.
func TestValkeyOperatorDefaultServerStaysOnThePlatformMajor(t *testing.T) {
	body := readStackFile(t, "data/valkey/manifests/install.yaml")

	m := regexp.MustCompile(`(?m)^\s+valkeyImage:\s*"?ghcr\.io/hyperspike/valkey:(\d+)\.\d+\.\d+"?\s*$`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("the valkey-operator ConfigMap names no valkeyImage, so every cache runs whatever Valkey major " +
			"the operator release defaults to; pin it in data/valkey/generate-manifests.sh")
	}
	if m[1] != platformValkeyMajor {
		t.Errorf("valkey-operator defaults caches to Valkey %s, but the platform's caches run %s; "+
			"a major move is a planned migration, not an operator bump", m[1], platformValkeyMajor)
	}

	if strings.Contains(body, "valkey-operator-system") {
		t.Error("install.yaml still names the upstream valkey-operator-system namespace; every package installs into adhar-system (ADR-0011)")
	}
	if regexp.MustCompile(`(?m)^kind: Namespace\s*$`).MatchString(body) {
		t.Error("install.yaml ships a Namespace object; a package that owns a Namespace deletes it when pruned")
	}
}
