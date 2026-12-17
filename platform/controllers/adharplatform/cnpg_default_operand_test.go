package adharplatform

import (
	"os"
	"regexp"
	"testing"
)

// The PostgreSQL major every platform database runs. Moving it is a planned
// migration (a pg_upgrade through each Cluster's imageName), never a side
// effect of an operator bump.
const platformPostgresMajor = "18"

// A CNPG operator bump must not move NEW databases to a new PostgreSQL major.
//
// The operator picks the image of every Cluster that names none, and the
// Database composition emits `imageName` only when a request pins it (CLAUDE.md:
// deriving it from engineVersion would have DOWNGRADED live databases) — so the
// operator's default IS the PostgreSQL of every platform database created from
// now on. CNPG 1.30.3 and 1.31.0 moved that default from 18.7 to 19.0: without
// the POSTGRES_IMAGE_NAME pin in data/cnpg/values.yaml a fresh `adhar up` would
// have run its databases on a new major while every existing cluster (stamped by
// the defaulting webhook) stayed on 18, and the apps on top are certified
// against 18. Both copies are checked: the stack's, and the one the controller
// embeds for the HA bootstrap, which generate-manifests.sh writes identically.
func TestCNPGDefaultOperandStaysOnThePlatformPostgresMajor(t *testing.T) {
	pin := regexp.MustCompile(`(?m)^\s+POSTGRES_IMAGE_NAME:\s*"?ghcr\.io/cloudnative-pg/postgresql:(\d+)\.\d+-[a-z0-9-]+"?\s*$`)

	stack := readStackFile(t, "data/cnpg/manifests/install.yaml")
	embedded, err := os.ReadFile("resources/cnpg/install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"data/cnpg/manifests/install.yaml": stack,
		"resources/cnpg/install.yaml":      string(embedded),
	} {
		m := pin.FindStringSubmatch(body)
		if m == nil {
			t.Errorf("%s: the operator config sets no POSTGRES_IMAGE_NAME, so a new Cluster gets whatever "+
				"PostgreSQL major the operator release defaults to (19 since CNPG 1.30.3/1.31.0); pin it in "+
				"data/cnpg/values.yaml (config.data) and regenerate", name)
			continue
		}
		if m[1] != platformPostgresMajor {
			t.Errorf("%s: POSTGRES_IMAGE_NAME runs PostgreSQL %s for new databases, but the platform's databases "+
				"run %s; a major move is a planned migration, not an operator bump", name, m[1], platformPostgresMajor)
		}
	}
	if stack != string(embedded) {
		t.Error("the stack's CNPG install.yaml and the copy the controller embeds differ; regenerate both with " +
			"data/cnpg/generate-manifests.sh (drift makes Argo CD and the controller flip the operator, restarting every database)")
	}
}
