package adharplatform

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"adhar-io/adhar/api/v1alpha1"
	provider "adhar-io/adhar/platform/providers"
)

// The Cilium manifests are GENERATED (hack/cilium/generate-manifests.sh and
// generate-clustermesh.sh). These guards pin the properties of that rendering
// which fail silently: a pin that drifted, a hand edit a regeneration reverted,
// and the two halves of the Envoy xDS contract disagreeing.

const (
	ciliumInstallRel     = "platform/controllers/adharplatform/resources/cilium/install.yaml"
	ciliumClusterMeshRel = "platform/controllers/adharplatform/resources/cilium/clustermesh.yaml"

	// SHA-256 of the DER `cilium-ca` certificate every Adhar cluster ships.
	// A Cluster Mesh is defined by a shared CA: a release with a different one
	// cannot authenticate a peer that has not been upgraded yet. Helm mints a
	// fresh CA on every render, so the generator feeds the existing one back
	// in — and this is what notices if it did not. Change it only for a
	// deliberate CA rotation, with a plan for the meshes already joined.
	ciliumCAFingerprint = "cbf840835e00ebfb2d9e2de6a07bf99897e0969e567e2ee5e845494744ca5615"
)

var (
	ciliumVersionPinRe = regexp.MustCompile(`(?m)^CILIUM_VERSION="(\d+\.\d+\.\d+)"`)
	ciliumKubePinRe    = regexp.MustCompile(`(?m)^KUBE_VERSION="(\d+\.\d+\.\d+)"`)
	ciliumImageRe      = regexp.MustCompile(`(?m)^\s*(?:-\s+)?image:\s*"?(quay\.io/cilium/[^"\s:]+):([^"\s]+)"?\s*$`)
	preloadImagesRe    = regexp.MustCompile(`(?s)ADHAR_PRELOAD_IMAGES \?= \\\n(.*?)\n\n`)
)

func ciliumRepoFile(t *testing.T, rel string) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(b)
}

// ciliumManifestDocs splits a rendered manifest into its documents, decoded.
func ciliumManifestDocs(t *testing.T, rel string) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, raw := range yamlDocSepRe.Split(ciliumRepoFile(t, rel), -1) {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("%s: a document does not parse: %v", rel, err)
		}
		if len(doc) > 0 {
			docs = append(docs, doc)
		}
	}
	return docs
}

func ciliumDoc(docs []map[string]any, kind, name string) map[string]any {
	for _, d := range docs {
		meta, _ := d["metadata"].(map[string]any)
		if d["kind"] == kind && meta != nil && meta["name"] == name {
			return d
		}
	}
	return nil
}

// One Cilium version is written in seven places, and nothing but this test
// connects them. The two that bite: `values.yaml` is a full copy of the chart's
// values INCLUDING the image tags, so bumping CILIUM_VERSION alone renders the
// new chart around the old images; and the pre-pull list is a separate literal,
// so a bump that misses it makes every node download the old CNI image first
// and then the new one, on the critical path of `adhar up`.
func TestCiliumVersionIsPinnedConsistently(t *testing.T) {
	gen := ciliumRepoFile(t, "hack/cilium/generate-manifests.sh")
	mesh := ciliumRepoFile(t, "hack/cilium/generate-clustermesh.sh")

	m := ciliumVersionPinRe.FindStringSubmatch(gen)
	if m == nil {
		t.Fatal(`hack/cilium/generate-manifests.sh no longer pins CILIUM_VERSION="x.y.z"`)
	}
	version := m[1]
	if mm := ciliumVersionPinRe.FindStringSubmatch(mesh); mm == nil || mm[1] != version {
		t.Errorf("generate-clustermesh.sh pins %v but generate-manifests.sh pins %s: the clustermesh-apiserver "+
			"would run a different Cilium from the agents it serves", mm, version)
	}

	// Both renders must name the Kubernetes version they are for.
	k := ciliumKubePinRe.FindStringSubmatch(gen)
	km := ciliumKubePinRe.FindStringSubmatch(mesh)
	if k == nil || km == nil || k[1] != km[1] {
		t.Errorf("both generators must pin the same KUBE_VERSION; got %v and %v", k, km)
	}
	for name, script := range map[string]string{"generate-manifests.sh": gen, "generate-clustermesh.sh": mesh} {
		if !strings.Contains(script, `--kube-version "$KUBE_VERSION"`) {
			t.Errorf("%s does not pass --kube-version: the chart branches on it (AppArmor field vs annotation, "+
				"hostUsers), so the rendering would depend on the local helm binary", name)
		}
	}

	for _, rel := range []string{ciliumInstallRel, ciliumClusterMeshRel} {
		body := ciliumRepoFile(t, rel)
		labels := chartLabelRe.FindAllStringSubmatch(body, -1)
		if len(labels) == 0 {
			t.Errorf("%s has no helm.sh/chart label; it is no longer the generator's output", rel)
		}
		for _, c := range labels {
			if c[1] != "cilium-"+version {
				t.Errorf("%s carries helm.sh/chart %q but the generator pins %s: regenerate it", rel, c[1], version)
				break
			}
		}
		images := ciliumImageRe.FindAllStringSubmatch(body, -1)
		if len(images) == 0 {
			t.Errorf("%s names no quay.io/cilium image", rel)
		}
		for _, img := range images {
			switch img[1] {
			case "quay.io/cilium/cilium", "quay.io/cilium/operator-generic",
				"quay.io/cilium/hubble-relay", "quay.io/cilium/clustermesh-apiserver":
				if img[2] != "v"+version {
					t.Errorf("%s runs %s:%s under chart %s. hack/cilium/values.yaml carries the image tags, "+
						"so it must be rebased onto the new chart's values on every bump (hack/cilium/README.md)",
						rel, img[1], img[2], version)
				}
			}
		}
	}
	if !strings.Contains(ciliumRepoFile(t, ciliumClusterMeshRel), "the Cilium "+version+" Helm chart") {
		t.Errorf("clustermesh.yaml's header does not name Cilium %s", version)
	}

	// The pre-pulled images are exactly images the manifest runs.
	install := ciliumRepoFile(t, ciliumInstallRel)
	for _, img := range provider.CriticalPathImages {
		if !strings.Contains(install, `image: "`+img+`"`) {
			t.Errorf("provider.CriticalPathImages pre-pulls %s, which install.yaml does not run", img)
		}
	}
	pm := preloadImagesRe.FindStringSubmatch(ciliumRepoFile(t, "Makefile"))
	if pm == nil {
		t.Fatal("the Makefile no longer defines ADHAR_PRELOAD_IMAGES as a continued list")
	}
	var preload []string
	for _, line := range strings.Split(pm[1], "\n") {
		if img := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), `\`)); img != "" {
			preload = append(preload, img)
		}
	}
	want := append([]string(nil), provider.CriticalPathImages...)
	sort.Strings(preload)
	sort.Strings(want)
	if strings.Join(preload, " ") != strings.Join(want, " ") {
		t.Errorf("Makefile ADHAR_PRELOAD_IMAGES = %v, provider.CriticalPathImages = %v", preload, want)
	}

	if !strings.Contains(ciliumRepoFile(t, "docs/ARCHITECTURE.md"), "| Cilium | `v"+version+"` |") {
		t.Errorf("docs/ARCHITECTURE.md does not record Cilium v%s in its pinned-versions table", version)
	}

	// The design doc QUOTES the generator command. The 1.20.0 -> 1.20.5 bump
	// updated its prose and left the quoted pin behind, so the "authoritative
	// as-built description" told a reader to render the old chart (and without
	// --kube-version, the flag whose absence produced the wrong rendering).
	const designRel = "docs/design/0002-cilium-cni-and-gateway.md"
	design := ciliumRepoFile(t, designRel)
	pins := map[string]string{"CILIUM_VERSION": version}
	if k != nil { // a missing generator pin is already reported above
		pins["KUBE_VERSION"] = k[1]
	}
	for pin, want := range pins {
		quoted := regexp.MustCompile(pin+`="(\d+\.\d+\.\d+)"`).FindAllStringSubmatch(design, -1)
		if len(quoted) == 0 {
			t.Errorf("%s no longer quotes the generator's %s; this guard reads it", designRel, pin)
		}
		for _, q := range quoted {
			if q[1] != want {
				t.Errorf("%s quotes %s=%q but the generators pin %s", designRel, pin, q[1], want)
			}
		}
	}
}

// install.yaml used to carry three hand edits, each silently reverted by a
// plain regeneration. They now live in the generator and values.yaml; this
// holds the OUTPUT to what those produce, so reverting either side fails here
// rather than on a cluster.
func TestCiliumManifestIsWhatTheGeneratorProduces(t *testing.T) {
	install := ciliumRepoFile(t, ciliumInstallRel)
	installDocs := ciliumManifestDocs(t, ciliumInstallRel)
	meshDocs := ciliumManifestDocs(t, ciliumClusterMeshRel)

	// (1) No Namespace. The chart's "secrets namespace" is the platform
	// namespace here, and rendering it would force-apply `adhar-system` with
	// Cilium's labels and field ownership.
	for rel, docs := range map[string][]map[string]any{ciliumInstallRel: installDocs, ciliumClusterMeshRel: meshDocs} {
		for _, d := range docs {
			if d["kind"] == "Namespace" {
				t.Errorf("%s renders a Namespace (%v): secretsNamespace.create must stay false in "+
					"hack/cilium/values.yaml", rel, d["metadata"])
			}
		}
	}
	var values map[string]any
	if err := yaml.Unmarshal([]byte(ciliumRepoFile(t, "hack/cilium/values.yaml")), &values); err != nil {
		t.Fatalf("hack/cilium/values.yaml does not parse: %v", err)
	}
	for _, block := range []string{"envoyConfig", "ingressController", "gatewayAPI", "tls"} {
		cfg, _ := values[block].(map[string]any)
		ns, _ := cfg["secretsNamespace"].(map[string]any)
		if ns == nil {
			t.Errorf("values.yaml: %s.secretsNamespace is gone; this guard reads it", block)
			continue
		}
		if ns["name"] != "adhar-system" {
			t.Errorf("values.yaml: %s.secretsNamespace.name = %v, want the platform namespace (ADR-0011)", block, ns["name"])
		}
		if ns["create"] != false {
			t.Errorf("values.yaml: %s.secretsNamespace.create = %v. It must be false: the namespace is "+
				"adhar-system, and `true` renders a Namespace for it into install.yaml", block, ns["create"])
		}
	}

	// (2) Helm 4 keeps an explicit null from a -f file as a present key, so
	// the chart's hasKey tests pass and render empty settings Helm 3 never
	// emitted. The three keys are commented out in values.yaml. Helm 3 gets to
	// the same empty settings the OTHER way round — it keeps the chart's own
	// null default when the -f file leaves the key unset — which is why the
	// generators refuse to run under it
	// (TestCiliumGeneratorsRefuseAHelmTheyWereNotWrittenFor).
	for _, empty := range []string{`debug-verbose: ""`, `nodeport-addresses: ""`, `--k8s-api-server-urls="`} {
		if strings.Contains(install, empty) {
			t.Errorf("install.yaml carries the empty rendering %q. Either hack/cilium/values.yaml sets that key to "+
				"an explicit null (`~`), which Helm 4 treats as present (leave the key unset), or the manifest was "+
				"rendered with Helm 3, which renders it from the chart's own null default (use the Makefile-pinned "+
				"Helm 4: `make helm`)", empty)
		}
	}

	// (3) Rendered for a Kubernetes that has AppArmor as a field. The beta
	// annotation is the pre-1.30 form the chart falls back to when no
	// --kube-version is given to an old helm.
	if strings.Contains(install, "container.apparmor.security.beta.kubernetes.io") {
		t.Error("install.yaml carries the deprecated AppArmor ANNOTATIONS: it was rendered without " +
			"--kube-version, or for a Kubernetes below 1.30")
	}
	for _, ds := range []string{"cilium", "cilium-envoy"} {
		d := ciliumDoc(installDocs, "DaemonSet", ds)
		if d == nil {
			t.Fatalf("install.yaml has no DaemonSet %q", ds)
		}
		profile, _, _ := nestedString(d, "spec", "template", "spec", "securityContext", "appArmorProfile", "type")
		if profile != "Unconfined" {
			t.Errorf("DaemonSet %s: pod appArmorProfile.type = %q, want Unconfined (the eBPF data path cannot "+
				"load under the default profile)", ds, profile)
		}
	}

	// (4) The CA survives regeneration, and the mesh manifest is issued from it.
	ca := ciliumDoc(installDocs, "Secret", "cilium-ca")
	if ca == nil {
		t.Fatal("install.yaml has no cilium-ca Secret")
	}
	caB64, _, _ := nestedString(ca, "data", "ca.crt")
	caPEM, err := base64.StdEncoding.DecodeString(caB64)
	if err != nil {
		t.Fatalf("cilium-ca ca.crt is not base64: %v", err)
	}
	block, _ := pem.Decode(caPEM)
	if block == nil {
		t.Fatal("cilium-ca ca.crt holds no PEM certificate")
	}
	sum := sha256.Sum256(block.Bytes)
	if got := hex.EncodeToString(sum[:]); got != ciliumCAFingerprint {
		t.Errorf("the embedded cilium-ca changed (sha256 %s, want %s). Helm mints a new CA on every render; "+
			"generate-manifests.sh must feed the existing one back in (--set tls.ca.cert/key), or an upgraded "+
			"cluster cannot authenticate a mesh peer still on the previous release", got, ciliumCAFingerprint)
	}
	if !strings.Contains(ciliumRepoFile(t, "hack/cilium/generate-manifests.sh"), `tls.ca.cert=$CA_CRT`) {
		t.Error("generate-manifests.sh no longer feeds the existing cilium-ca into the render")
	}
	meshSecrets := 0
	for _, d := range meshDocs {
		if d["kind"] != "Secret" {
			continue
		}
		if got, found, _ := nestedString(d, "data", "ca.crt"); found {
			meshSecrets++
			if got != caB64 {
				meta, _ := d["metadata"].(map[string]any)
				t.Errorf("clustermesh.yaml Secret %v is issued by a different CA from install.yaml's cilium-ca: "+
					"run generate-clustermesh.sh after generate-manifests.sh", meta["name"])
			}
		}
	}
	if meshSecrets == 0 {
		t.Error("clustermesh.yaml carries no certificate Secret to compare against cilium-ca")
	}
}

// The agent's xDS server mode and Envoy's bootstrap are rendered into two
// different ConfigMaps and must describe the SAME protocol. Chart 1.20.0
// defaulted new installs to ADS; 1.20.5 leaves `envoy-xds-mode` unset — which
// the agent reads as the per-resource-type "split" mode — and renders the
// bootstrap to match. If only one side moves (a values override of
// envoy.xdsMode that a stale bootstrap override does not follow, or the
// reverse), Envoy subscribes over a stream the agent does not serve: it gets no
// listeners, the Gateway reports Programmed, and every URL times out.
func TestCiliumEnvoyXDSModeAgreesWithTheBootstrap(t *testing.T) {
	docs := ciliumManifestDocs(t, ciliumInstallRel)

	cfg := ciliumDoc(docs, "ConfigMap", "cilium-config")
	if cfg == nil {
		t.Fatal("install.yaml has no cilium-config ConfigMap")
	}
	mode, set, _ := nestedString(cfg, "data", "envoy-xds-mode")
	if !set {
		mode = "split" // the agent's default for a missing option
	}

	envoyCfg := ciliumDoc(docs, "ConfigMap", "cilium-envoy-config")
	if envoyCfg == nil {
		t.Fatal("install.yaml has no cilium-envoy-config ConfigMap")
	}
	raw, found, _ := nestedString(envoyCfg, "data", "bootstrap-config.json")
	if !found {
		t.Fatal("cilium-envoy-config has no bootstrap-config.json")
	}
	var bootstrap struct {
		DynamicResources map[string]json.RawMessage `json:"dynamicResources"`
	}
	if err := json.Unmarshal([]byte(raw), &bootstrap); err != nil {
		t.Fatalf("the Envoy bootstrap is not JSON: %v", err)
	}
	_, ads := bootstrap.DynamicResources["adsConfig"]
	cds := strings.Contains(string(bootstrap.DynamicResources["cdsConfig"]), "apiConfigSource")
	lds := strings.Contains(string(bootstrap.DynamicResources["ldsConfig"]), "apiConfigSource")

	switch mode {
	case "split":
		if ads || !cds || !lds {
			t.Errorf("the agent serves split xDS (envoy-xds-mode unset or \"split\") but the Envoy bootstrap is not "+
				"a split one (adsConfig=%v, cds apiConfigSource=%v, lds apiConfigSource=%v)", ads, cds, lds)
		}
	case "ads", "strict-ads":
		if !ads {
			t.Errorf("the agent serves %s but the Envoy bootstrap has no dynamicResources.adsConfig", mode)
		}
	default:
		t.Errorf("unknown envoy-xds-mode %q", mode)
	}
}

// Two rewrites cilium.go applies to the rendered text had no test against the
// real manifests. Both are plain string replacements, so a chart that changes
// its quoting or field order turns them into no-ops with nothing logged: every
// cloud agent would dial the Kind node name for its API server, and the
// clustermesh-apiserver would stay a ClusterIP no peer can reach.
func TestCiliumTextRewritesFindTheirAnchors(t *testing.T) {
	install := ciliumRepoFile(t, ciliumInstallRel)
	if n := strings.Count(install, `value: "adhar-control-plane"`); n == 0 {
		t.Error(`install.yaml has no KUBERNETES_SERVICE_HOST 'value: "adhar-control-plane"' for ` +
			"rewriteCiliumAPIEndpoint to replace: on a cloud cluster Cilium would dial the Kind node name")
	}

	mesh := ciliumRepoFile(t, ciliumClusterMeshRel)
	const svc = "spec:\n  type: ClusterIP\n  selector:\n    k8s-app: clustermesh-apiserver\n  ports:\n  - port: 2379"
	if strings.Count(mesh, svc) != 1 {
		t.Errorf("clustermesh.yaml does not carry the Service spec reconcileClusterMeshAPIServer rewrites exactly "+
			"once (found %d): the apiserver would stay ClusterIP and no peer could join", strings.Count(mesh, svc))
	}

	// The mesh identity is stamped by replacing the management defaults.
	for _, anchor := range []string{
		`cluster-name: "` + v1alpha1.DefaultClusterMeshName + `"`,
		"\n    cluster-name: " + v1alpha1.DefaultClusterMeshName + "\n",
		`cluster-id: "1"`,
	} {
		if !strings.Contains(install, anchor) {
			t.Errorf("install.yaml no longer carries %q for rewriteCiliumClusterIdentity", anchor)
		}
	}
}

// rewriteCiliumAPIEndpoint carries a third replacement the test above cannot
// list as a found anchor, because it has never been one: the per-provider
// device pin (cloudPrivateNIC) is anchored on the UNQUOTED text
// `  routing-mode: tunnel`, and the chart has rendered that value QUOTED in
// every install.yaml this repository has shipped (Cilium 1.17.4 through
// 1.20.5). The pin has therefore never been applied — every cloud cluster that
// was live-verified runs Cilium's own device detection — while the function
// logs "Pinned Cilium network device" on each reconcile.
//
// That is recorded here, not fixed here, because making the anchor match is a
// change to the CNI of every cloud cluster on its next upgrade: it would add
// `direct-routing-device` and a `devices` key to a ConfigMap that already
// carries `devices: ""` further down (a duplicate key), and restrict the eBPF
// NodePort/host datapath to one interface, with no live run behind it. What
// this guards is the same change arriving BY ACCIDENT: a chart or Helm bump
// that drops the quotes would switch the pin on with nothing in the diff to
// show for it. Activate it, or delete it, deliberately — then update this test.
func TestCiliumCloudDevicePinDoesNotActivateSilently(t *testing.T) {
	const anchor = "  routing-mode: tunnel"
	src := ciliumRepoFile(t, "platform/controllers/adharplatform/cilium.go")
	if !strings.Contains(src, `[]byte("`+anchor+`")`) {
		t.Fatalf("cilium.go no longer anchors the cloudPrivateNIC device pin on %q. If the pin was removed, delete "+
			"this test; if its anchor was changed so that it now matches install.yaml, that switches on "+
			"`direct-routing-device`/`devices` for every cloud cluster and needs a live bring-up first", anchor)
	}

	install := ciliumRepoFile(t, ciliumInstallRel)
	if strings.Contains(install, anchor) {
		t.Errorf("install.yaml now renders %q unquoted, so rewriteCiliumAPIEndpoint's cloudPrivateNIC replacement "+
			"matches for the first time: every AWS/Azure/GCP/DigitalOcean/Civo cluster would be pinned to one "+
			"network device on its next upgrade, beside the `devices: \"\"` the manifest already carries. No cluster "+
			"has ever run with that pin; decide it on a live cluster, not as a side effect of a regeneration", anchor)
	}
	// The mode itself is load-bearing (VXLAN between nodes on every provider)
	// and is how the quoted form above is known to be the rendered one.
	cfg := ciliumDoc(ciliumManifestDocs(t, ciliumInstallRel), "ConfigMap", "cilium-config")
	if cfg == nil {
		t.Fatal("install.yaml has no cilium-config ConfigMap")
	}
	if mode, _, _ := nestedString(cfg, "data", "routing-mode"); mode != "tunnel" {
		t.Errorf("cilium-config routing-mode = %q, want tunnel", mode)
	}
	if !strings.Contains(install, `  routing-mode: "tunnel"`) {
		t.Error(`install.yaml no longer renders routing-mode as the quoted "tunnel" this guard reasons about`)
	}
}

// The generators' output depends on the Helm MAJOR version, and a wrong one
// fails silently: Helm 3 and Helm 4 coalesce a null the opposite way round, so
// from the same values.yaml Helm 3 renders `debug-verbose: ""`,
// `nodeport-addresses: ""` and an empty `--k8s-api-server-urls=` agent flag,
// passes the generator's own refusals and overwrites install.yaml. The Makefile
// pins Helm 4, but a `helm` found on PATH is very often 3.x (it was on the
// machine this was written on), and the scripts are run by hand.
//
// Run for real, against a COPY of the generator directory with a stub `helm`:
// a generator that got past its check would overwrite the manifests it was
// pointed at, and that must never be the tracked ones.
func TestCiliumGeneratorsRefuseAHelmTheyWereNotWrittenFor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the generators are bash scripts")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	const resRel = "platform/controllers/adharplatform/resources/cilium"

	for _, script := range []string{"generate-manifests.sh", "generate-clustermesh.sh"} {
		for _, tc := range []struct {
			helm    string
			refused bool
		}{
			{helm: "v3.13.1+g3547a4b", refused: true},
			{helm: "", refused: true},      // a helm that cannot say what it is
			{helm: "v4.2", refused: false}, // what the Makefile-pinned build reports
		} {
			t.Run(script+"/helm="+tc.helm, func(t *testing.T) {
				work := t.TempDir()
				// The scripts resolve everything from their own location.
				for _, f := range []string{"generate-manifests.sh", "generate-clustermesh.sh", "read-cilium-ca.py", "values.yaml"} {
					copyFileForTest(t, filepath.Join(root, "hack/cilium", f), filepath.Join(work, "hack/cilium", f))
				}
				for _, f := range []string{"install.yaml", "clustermesh.yaml"} {
					copyFileForTest(t, filepath.Join(root, resRel, f), filepath.Join(work, resRel, f))
				}

				// A helm that reports the version under test, records every
				// other call, and renders nothing.
				bin := filepath.Join(work, "bin")
				calls := filepath.Join(work, "helm-calls.log")
				stub := "#!/bin/sh\n" +
					"if [ \"$1\" = version ]; then\n" +
					"  [ -n \"$STUB_HELM_VERSION\" ] || exit 1\n" +
					"  printf '%s' \"$STUB_HELM_VERSION\"; exit 0\n" +
					"fi\n" +
					"echo \"$*\" >> \"$STUB_HELM_CALLS\"\n"
				if err := os.MkdirAll(bin, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bin, "helm"), []byte(stub), 0o755); err != nil { //nolint:gosec // a test stub that must be executable
					t.Fatal(err)
				}

				cmd := exec.Command(bash, filepath.Join(work, "hack/cilium", script)) //nolint:gosec // fixed script, copied above
				cmd.Dir = work
				cmd.Env = []string{
					"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
					"HOME=" + work,
					"STUB_HELM_VERSION=" + tc.helm,
					"STUB_HELM_CALLS=" + calls,
				}
				out, runErr := cmd.CombinedOutput()
				logged, _ := os.ReadFile(calls)

				if tc.refused {
					if runErr == nil {
						t.Fatalf("%s ran to completion under helm %q:\n%s", script, tc.helm, out)
					}
					if !strings.Contains(string(out), "written for Helm 4") {
						t.Errorf("%s failed under helm %q without saying why:\n%s", script, tc.helm, out)
					}
					if len(logged) != 0 {
						t.Errorf("%s called helm before checking its version (helm %q): %s", script, tc.helm, logged)
					}
					for _, f := range []string{"install.yaml", "clustermesh.yaml"} {
						want, _ := os.ReadFile(filepath.Join(root, resRel, f))
						got, _ := os.ReadFile(filepath.Join(work, resRel, f))
						if !bytes.Equal(want, got) {
							t.Errorf("%s rewrote %s under helm %q", script, f, tc.helm)
						}
					}
					return
				}
				// Helm 4 gets past the check: the stub is asked to do the work
				// (and renders nothing, so what happens after that is not this
				// test's business).
				if strings.Contains(string(out), "written for Helm 4") {
					t.Errorf("%s refused helm %q:\n%s", script, tc.helm, out)
				}
				if !strings.Contains(string(logged), "repo ") {
					t.Errorf("%s never reached helm under %q (calls: %q):\n%s", script, tc.helm, logged, out)
				}
			})
		}
	}
}

func copyFileForTest(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatalf("reading %s: %v", from, err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o644); err != nil { //nolint:gosec // a scratch copy under t.TempDir
		t.Fatal(err)
	}
}

// The workloads must decode STRICTLY against the Kubernetes API this platform
// builds with. The rendering depends on --kube-version (appArmorProfile,
// hostUsers), and server-side apply rejects a field the API server does not
// know — which would fail the first step of every bootstrap.
func TestCiliumWorkloadsDecodeStrictly(t *testing.T) {
	for _, rel := range []string{ciliumInstallRel, ciliumClusterMeshRel} {
		workloads := 0
		for _, raw := range yamlDocSepRe.Split(ciliumRepoFile(t, rel), -1) {
			var head struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			if err := yaml.Unmarshal([]byte(raw), &head); err != nil {
				t.Fatalf("%s: %v", rel, err)
			}
			var into any
			switch head.Kind {
			case "DaemonSet":
				into = &appsv1.DaemonSet{}
			case "Deployment":
				into = &appsv1.Deployment{}
			default:
				continue
			}
			workloads++
			if err := yaml.UnmarshalStrict([]byte(raw), into); err != nil {
				t.Errorf("%s: %s %s does not decode strictly: %v", rel, head.Kind, head.Metadata.Name, err)
			}
		}
		if workloads == 0 {
			t.Errorf("%s holds no DaemonSet or Deployment", rel)
		}
	}
}

// nestedString walks string-keyed maps and returns the string at the path.
func nestedString(obj map[string]any, path ...string) (string, bool, error) {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false, nil
		}
		if cur, ok = m[p]; !ok {
			return "", false, nil
		}
	}
	s, ok := cur.(string)
	return s, ok, nil
}
