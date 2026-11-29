package adharplatform

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Gitea manifests are GENERATED (hack/gitea/generate-manifests.sh renders
// the chart from hack/gitea/values*.yaml), and three things the bootstrap
// depends on used to exist only as hand-edits on that output: the
// `{{ .Host }}`/`{{ .PortSuffix }}` tokens the controller renders per cluster,
// and the comments beside the CPU limit and the backup annotation. A
// regeneration at the SAME chart version reverted the tokens to
// adhar.localtest.me:8443 with nothing to notice it — the result is valid YAML
// that installs cleanly and gives a cloud Gitea a host that does not exist.
//
// These tests hold both halves: the embedded output carries what the platform
// needs, and the generator's INPUTS carry it too, so the next regeneration
// cannot take it away.

func giteaRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", rel))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(b)
}

var giteaVariants = []struct{ manifest, values string }{
	{"resources/gitea/install.yaml", "hack/gitea/values.yaml"},
	{"resources/gitea/install-ha.yaml", "hack/gitea/values-ha.yaml"},
}

// hasGiteaLine reports whether some line of s is exactly want, leading
// indentation aside. A substring test cannot hold the host keys apart:
// "DOMAIN={{ .Host }}" is contained in "SSH_DOMAIN={{ .Host }}", so a literal
// DOMAIN passed strings.Contains while SSH_DOMAIN still carried the token.
func hasGiteaLine(s, want string) bool {
	return regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(want) + `[ \t]*$`).MatchString(s)
}

func TestGiteaHostIsTemplatedInTheGeneratorInputsAndItsOutput(t *testing.T) {
	for _, v := range giteaVariants {
		raw, err := giteaFS.ReadFile(v.manifest)
		if err != nil {
			t.Fatalf("reading %s: %v", v.manifest, err)
		}
		manifest := string(raw)
		for _, want := range []string{
			"DOMAIN={{ .Host }}",
			"SSH_DOMAIN={{ .Host }}",
			"ROOT_URL=https://gitea.{{ .Host }}{{ .PortSuffix }}/",
		} {
			if !hasGiteaLine(manifest, want) {
				t.Errorf("%s: missing %q — the manifest was regenerated from values that name a literal host", v.manifest, want)
			}
		}
		if strings.Contains(manifest, "localtest.me") {
			t.Errorf("%s: carries a literal local host; every provider installs this manifest", v.manifest)
		}

		values := giteaRepoFile(t, v.values)
		for _, want := range []string{
			`DOMAIN: "{{ .Host }}"`,
			`SSH_DOMAIN: "{{ .Host }}"`,
			`ROOT_URL: "https://gitea.{{ .Host }}{{ .PortSuffix }}/"`,
		} {
			if !hasGiteaLine(values, want) {
				t.Errorf("%s: missing %s — the token must live in the generator's input, or the next regeneration reverts it", v.values, want)
			}
		}
	}
}

// giteaDeployment returns the `kind: Deployment` document named gitea.
func giteaDeployment(t *testing.T, manifest string) string {
	t.Helper()
	for _, doc := range strings.Split(manifest, "\n---") {
		if strings.Contains(doc, "\nkind: Deployment") && regexp.MustCompile(`(?m)^metadata:\n  name: gitea$`).MatchString(doc) {
			return doc
		}
	}
	t.Fatal("no Deployment named gitea in the manifest")
	return ""
}

func TestGiteaKeepsItsPushCPULimitAndBackupAnnotation(t *testing.T) {
	// The main container: CFS throttling at the chart default 200m turned the
	// GitOps seed push from seconds into a minute.
	limit := regexp.MustCompile(`(?s)\n        - name: gitea\n.*?resources:\n\s+limits:\n\s+cpu: "2"\n`)
	for _, v := range giteaVariants {
		raw, err := giteaFS.ReadFile(v.manifest)
		if err != nil {
			t.Fatalf("reading %s: %v", v.manifest, err)
		}
		dep := giteaDeployment(t, string(raw))
		if !limit.MatchString(dep) {
			t.Errorf("%s: the gitea container no longer has a 2-CPU limit", v.manifest)
		}
		if !strings.Contains(dep, "backup.velero.io/backup-volumes: data") {
			t.Errorf("%s: the gitea pod no longer opts its data volume in to Velero file backup", v.manifest)
		}
	}
}

// Left unset, the bitnami postgresql subchart draws a new random
// postgres-password on every `helm template`. Postgres reads it only at
// initdb, so a regenerated Secret stops describing the database it sits beside.
func TestGiteaBundledPostgresPasswordIsPinnedNotRandom(t *testing.T) {
	values := giteaRepoFile(t, "hack/gitea/values.yaml")
	m := regexp.MustCompile(`(?m)^        postgresPassword: (\S+)$`).FindStringSubmatch(values)
	if m == nil {
		t.Fatal("hack/gitea/values.yaml: postgresql.global.postgresql.auth.postgresPassword is not pinned")
	}
	raw, err := giteaFS.ReadFile("resources/gitea/install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := regexp.MustCompile(`(?m)^  postgres-password: "([^"]+)"$`).FindStringSubmatch(string(raw))
	if s == nil {
		t.Fatal("install.yaml: Secret gitea-postgresql has no postgres-password")
	}
	got, err := base64.StdEncoding.DecodeString(s[1])
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != strings.Trim(m[1], `"`) {
		t.Error("install.yaml's postgres-password is not the one pinned in values.yaml: the manifest was regenerated with a random password")
	}
}

// One version, recorded in four places. A bump that misses one leaves the
// documents describing a Gitea the platform does not install.
func TestGiteaVersionPinsAgree(t *testing.T) {
	script := giteaRepoFile(t, "hack/gitea/generate-manifests.sh")
	m := regexp.MustCompile(`GITEA_VERSION=\$\{1:-"([0-9.]+)"\} # gitea chart ([0-9.]+) (?:packages|runs) Gitea app v([0-9.]+)`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("generate-manifests.sh: cannot read the pinned chart and app version")
	}
	chart, app := m[1], m[3]
	if m[2] != chart {
		t.Errorf("generate-manifests.sh: comment names chart %s, the pin is %s", m[2], chart)
	}
	for _, v := range giteaVariants {
		raw, err := giteaFS.ReadFile(v.manifest)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "helm.sh/chart: gitea-"+chart+"\n") {
			t.Errorf("%s was not rendered from chart %s", v.manifest, chart)
		}
		if !strings.Contains(string(raw), `image: "docker.gitea.com/gitea:`+app+`-rootless"`) {
			t.Errorf("%s does not run Gitea %s", v.manifest, app)
		}
	}
	for file, want := range map[string]string{
		"docs/ARCHITECTURE.md":                             "| Gitea | `" + app + "` (chart " + chart + ") |",
		"hack/gitea/README.md":                             "Gitea v" + app + " (gitea chart " + chart + ")",
		"docs/design/0006-embedded-bootstrap-manifests.md": "`gitea-charts/gitea` Helm chart | `" + chart + "`",
		"docs/design/0003-in-cluster-gitea.md":             "image `docker.gitea.com/gitea:" + app + "-rootless`",
	} {
		if !strings.Contains(giteaRepoFile(t, file), want) {
			t.Errorf("%s does not record %q", file, want)
		}
	}
}

// The app runs AHEAD of the chart (1.27.3 on chart 12.7.0, whose appVersion is
// 1.27.0), and what makes it so is `image.tag` — one line in each of TWO
// values files. TestGiteaVersionPinsAgree reads the app version from a comment
// in the generator, so until this test nothing tied that comment to the
// values: resetting the tag in values-ha.yaml alone (the README's own
// instruction for the next chart bump, followed in one file) left every guard
// green while the generator's inputs described a local platform on 1.27.3 and
// an HA platform on 1.27.0.
func TestGiteaImageTagIsOnePinInBothValuesFilesAndEveryContainer(t *testing.T) {
	script := giteaRepoFile(t, "hack/gitea/generate-manifests.sh")
	m := regexp.MustCompile(`# gitea chart [0-9.]+ (?:packages|runs) Gitea app v([0-9.]+)`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("generate-manifests.sh: cannot read the app version")
	}
	app := m[1]

	// The top-level `image:` block; every line in it is indented two spaces.
	tagRe := regexp.MustCompile(`(?m)^image:\n(?:  [^\n]*\n)*?  tag: "([^"]*)"\n`)
	imageRe := regexp.MustCompile(`image: "docker\.gitea\.com/gitea:([^"]+)"`)
	tags := map[string]string{}
	for _, v := range giteaVariants {
		tm := tagRe.FindStringSubmatch(giteaRepoFile(t, v.values))
		if tm == nil {
			t.Fatalf("%s: no image.tag in the top-level image block", v.values)
		}
		tags[v.values] = tm[1]
		// "" is legitimate: the chart's own appVersion, which is then what
		// the generator comment must name.
		if tm[1] != "" && tm[1] != app {
			t.Errorf("%s pins image.tag %q, generate-manifests.sh says the app is %s", v.values, tm[1], app)
		}

		raw, err := giteaFS.ReadFile(v.manifest)
		if err != nil {
			t.Fatal(err)
		}
		images := imageRe.FindAllStringSubmatch(string(raw), -1)
		// Three init containers and the server, all from one image.
		if len(images) < 4 {
			t.Errorf("%s: %d Gitea containers, want the three init containers and the server", v.manifest, len(images))
		}
		for _, im := range images {
			if im[1] != app+"-rootless" {
				t.Errorf("%s: a container runs gitea:%s, the pin is %s-rootless", v.manifest, im[1], app)
			}
		}
	}
	if a, b := tags[giteaVariants[0].values], tags[giteaVariants[1].values]; a != b {
		t.Errorf("image.tag is %q in %s and %q in %s: the two renderings would run different Gitea releases",
			a, giteaVariants[0].values, b, giteaVariants[1].values)
	}
}
