package adharplatform

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
)

// Until 2026-12-16 the supply-chain package's Kyverno policy copied
// adhar-system/harbor-dockercfg — Harbor's ADMIN login — and root-creds — the
// object store's root — into every namespace labelled adhar.io/environment,
// tenant environments included, where the team holding `admin` reads them.
// The copy now reaches the platform organisation's environments only (pinned by
// the policy's own kyverno test), and a tenant environment gets a
// harbor-dockercfg of its own built from its organisation's pull-only robot.

func renderEnvFor(t *testing.T, org string) []map[string]any {
	t.Helper()
	req := tenancyRequest("Environment", "dev", map[string]any{"name": "dev", "organisation": org, "team": "web", "project": "shop"})
	docs, err := tryRenderGoTemplate(t, req, "compositions", "env", "local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

func TestATenantEnvironmentPullsWithItsOwnOrganisationsRobot(t *testing.T) {
	es := composedManifest(renderEnvFor(t, "acme"), "ExternalSecret", "harbor-dockercfg")
	if es == nil {
		t.Fatal("a tenant environment composes no harbor-dockercfg of its own; its Functions and BatchJobs name that Secret")
	}
	if got := dig(es, "spec", "secretStoreRef", "name"); got != "tenant-acme" {
		t.Errorf("the pull secret reads store %v; it must be the organisation's own tenant-acme", got)
	}
	props := map[string]string{}
	for _, d := range toSlice(dig(es, "spec", "data")) {
		dm := d.(map[string]any)
		if k := toString(dig(dm, "remoteRef", "key")); k != "tenant-acme-delivery" {
			t.Errorf("the pull secret reads %q; it must read the organisation's delivery Secret", k)
		}
		props[toString(dm["secretKey"])] = toString(dig(dm, "remoteRef", "property"))
	}
	// The Harbor robot (organisation/local.yaml writes it as imageUsername /
	// imagePassword), not the Gitea bot or the object-store user beside it.
	if props["user"] != "imageUsername" || props["pass"] != "imagePassword" {
		t.Errorf("the pull secret reads %v; want user=imageUsername, pass=imagePassword", props)
	}
	if dig(es, "spec", "target", "template", "type") != "kubernetes.io/dockerconfigjson" {
		t.Error("the pull secret is not a kubernetes.io/dockerconfigjson Secret")
	}
	// What ESO will write: run the template the way ESO does (Go templates + sprig).
	tmpl := toString(dig(es, "spec", "target", "template", "data", ".dockerconfigjson"))
	out := &strings.Builder{}
	if err := template.Must(template.New("cfg").Funcs(sprig.TxtFuncMap()).Parse(tmpl)).Execute(out, map[string]string{"user": `robot$kargo-acme`, "pass": `p"w`}); err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Auths map[string]struct{ Username, Password, Auth string } `json:"auths"`
	}
	if err := json.Unmarshal([]byte(out.String()), &cfg); err != nil {
		t.Fatalf("the rendered .dockerconfigjson is not JSON: %v\n%s", err, out)
	}
	a, ok := cfg.Auths["harbor-core.adhar-system.svc.cluster.local"]
	want := base64.StdEncoding.EncodeToString([]byte(`robot$kargo-acme:p"w`))
	if !ok || a.Username != `robot$kargo-acme` || a.Password != `p"w` || a.Auth != want {
		t.Errorf("the pull secret does not authenticate the robot to Harbor: %+v", cfg)
	}
}

func TestThePlatformOrganisationKeepsThePlatformsPullSecret(t *testing.T) {
	if es := composedManifest(renderEnvFor(t, "adhar"), "ExternalSecret", "harbor-dockercfg"); es != nil {
		t.Error("the platform organisation's environment composed a robot pull secret; it receives the platform's copy")
	}
	b, err := os.ReadFile(filepath.Join("../../stack/packages/application/adhar-supply-chain/manifests/55-pull-secret-sync.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "name: platform-organisation-only") {
		t.Error("sync-harbor-pull-secret has no platform-organisation-only matchCondition; it copies admin credentials into tenant environments")
	}
}
