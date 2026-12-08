package adharplatform

import (
	"bufio"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	sigyaml "sigs.k8s.io/yaml"
)

// The local profile differs from production for a few packages through a
// kustomize overlay: <package>/manifests/kustomization.yaml lists the package's
// manifests (the base both profiles deploy), <package>/local/ patches it, and
// only adhar-appset-local.yaml points at local/. These guards build both the
// way Argo CD's repo server does (kustomize, default load restrictions) from a
// tree staged the way the stack is seeded into Gitea (templates rendered).

// overlayPackages are the packages with a local overlay.
var overlayPackages = []string{"security/kyverno", "application/harbor", "data/rustfs"}

// stageOverlayPackages stages just the named packages and returns the staged
// packages directory.
func stageOverlayPackages(t *testing.T, pkgs ...string) string {
	t.Helper()
	src := t.TempDir()
	for _, p := range pkgs {
		from := filepath.Join(stackPackagesDir(t), p)
		err := filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(from, path)
			to := filepath.Join(src, "packages", p, rel)
			if d.IsDir() {
				return os.MkdirAll(to, 0o755)
			}
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.Create(to)
			if err != nil {
				return err
			}
			defer out.Close()
			_, err = io.Copy(out, in)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	spec := v1alpha1.BuildCustomizationSpec{Protocol: "https", Host: "adhar.localtest.me", Port: "8443"}
	spec.Normalize()
	out, cleanup, err := StageStack(src, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return filepath.Join(out, "packages")
}

type k8sObject = map[string]any

func objKey(o k8sObject) string {
	md, _ := o["metadata"].(map[string]any)
	return toString(o["kind"]) + "/" + toString(md["namespace"]) + "/" + toString(md["name"])
}

// kustomizeBuild builds dir with kustomize's default options, as Argo CD does.
func kustomizeBuild(t *testing.T, dir string) map[string]k8sObject {
	t.Helper()
	rm, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), dir)
	if err != nil {
		t.Fatalf("kustomize build %s: %v", dir, err)
	}
	raw, err := rm.AsYaml()
	if err != nil {
		t.Fatal(err)
	}
	return decodeObjects(t, raw, dir)
}

func decodeObjects(t *testing.T, raw []byte, where string) map[string]k8sObject {
	t.Helper()
	out := map[string]k8sObject{}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	for {
		doc, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		var o k8sObject
		if err := sigyaml.Unmarshal(doc, &o); err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		if o == nil || o["kind"] == nil {
			continue
		}
		if _, dup := out[objKey(o)]; dup {
			t.Fatalf("%s: %s appears twice", where, objKey(o))
		}
		out[objKey(o)] = o
	}
	return out
}

// Every base must list EVERY manifest beside it: production points at the
// directory too, and Argo CD builds a directory holding a kustomization.yaml
// with kustomize, so an unlisted file is silently dropped from BOTH profiles.
// A rendered template is listed under its rendered name.
func TestPackageBasesListEveryManifest(t *testing.T) {
	bases, _ := filepath.Glob(filepath.Join(stackPackagesDir(t), "*", "*", "manifests", "kustomization.yaml"))
	found := map[string]bool{}
	for _, b := range bases {
		dir := filepath.Dir(b)
		pkg, _ := filepath.Rel(stackPackagesDir(t), filepath.Dir(dir))
		found[pkg] = true
		var k struct {
			Resources []string `json:"resources"`
		}
		raw, _ := os.ReadFile(b)
		if err := sigyaml.Unmarshal(raw, &k); err != nil {
			t.Fatal(err)
		}
		var want []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			n := e.Name()
			switch {
			case e.IsDir() || n == "kustomization.yaml":
			case strings.HasSuffix(n, ".yaml.tmpl"):
				want = append(want, strings.TrimSuffix(n, stackTemplateSuffix))
			case strings.HasSuffix(n, ".yaml"):
				want = append(want, n)
			}
		}
		got := append([]string(nil), k.Resources...)
		sort.Strings(got)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s lists %v; the directory holds %v — an unlisted manifest is deployed by neither profile", b, got, want)
		}
	}
	for _, p := range overlayPackages {
		if !found[p] {
			t.Errorf("%s has a local overlay but no manifests/kustomization.yaml base", p)
		}
	}
}

// A base must deploy its files exactly as they are: production went from a
// plain directory to a kustomize build of the same directory, and nothing may
// change underneath it.
func TestPackageBasesDeployTheirFilesUnchanged(t *testing.T) {
	staged := stageOverlayPackages(t, overlayPackages...)
	for _, p := range overlayPackages {
		dir := filepath.Join(staged, p, "manifests")
		built := kustomizeBuild(t, dir)
		files := map[string]k8sObject{}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() || e.Name() == "kustomization.yaml" || !strings.HasSuffix(e.Name(), ".yaml") {
				continue
			}
			raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			for k, o := range decodeObjects(t, raw, e.Name()) {
				if _, dup := files[k]; dup {
					t.Fatalf("%s: %s appears twice", p, k)
				}
				files[k] = o
			}
		}
		if len(built) != len(files) {
			t.Errorf("%s: the base builds %d objects, the files hold %d", p, len(built), len(files))
		}
		for k, o := range files {
			if !reflect.DeepEqual(built[k], o) {
				t.Errorf("%s: kustomize changed %s", p, k)
			}
		}
	}
}

// Each local overlay is reached ONLY from the local ApplicationSet, and the
// production element of the same package still deploys the base.
func TestOnlyTheLocalProfileDeploysTheOverlays(t *testing.T) {
	paths := func(file string) map[string]string {
		out := map[string]string{}
		doc := map[string]any{}
		if err := sigyaml.Unmarshal([]byte(readStackRootFile(t, file)), &doc); err != nil {
			t.Fatal(err)
		}
		for _, g := range anySlice(dig(doc, "spec", "generators")) {
			gm, _ := g.(map[string]any)
			for _, e := range anySlice(dig(gm, "list", "elements")) {
				em, _ := e.(map[string]any)
				out[toString(em["name"])] = toString(em["manifestPath"])
			}
		}
		return out
	}
	local, prod := paths("adhar-appset-local.yaml"), paths("adhar-appset-production.yaml")
	for _, p := range overlayPackages {
		name := filepath.Base(p)
		if local[name] != p+"/local" {
			t.Errorf("local element %s points at %q, want %s/local", name, local[name], p)
		}
		if prod[name] != p+"/manifests" {
			t.Errorf("production element %s points at %q, want the base %s/manifests", name, prod[name], p)
		}
	}
	for name, path := range prod {
		if strings.HasSuffix(path, "/local") {
			t.Errorf("production element %s deploys a local overlay (%s)", name, path)
		}
	}
}

// overlayDiff builds a package's base and local overlay.
func overlayDiff(t *testing.T, pkg string) (base, local map[string]k8sObject) {
	t.Helper()
	staged := stageOverlayPackages(t, pkg)
	return kustomizeBuild(t, filepath.Join(staged, pkg, "manifests")), kustomizeBuild(t, filepath.Join(staged, pkg, "local"))
}

func deploymentArgs(t *testing.T, objs map[string]k8sObject, deployment string) []string {
	t.Helper()
	o, ok := objs["Deployment/adhar-system/"+deployment]
	if !ok {
		t.Fatalf("Deployment %s is not in the build", deployment)
	}
	var args []string
	for _, c := range anySlice(dig(o, "spec", "template", "spec", "containers")) {
		cm, _ := c.(map[string]any)
		for _, a := range anySlice(cm["args"]) {
			args = append(args, toString(a))
		}
	}
	return args
}

// Locally Kyverno writes no admission reports (policy reports come from the
// hourly background scan, with one worker); production keeps both. Everything
// else in the overlay is the base, object for object.
func TestTheLocalKyvernoSkipsAdmissionReports(t *testing.T) {
	base, local := overlayDiff(t, "security/kyverno")
	for _, d := range []string{"kyverno-admission-controller", "kyverno-reports-controller"} {
		if a := deploymentArgs(t, local, d); !hasString(a, "--admissionReports=false") || hasString(a, "--admissionReports=true") {
			t.Errorf("local %s runs with %v; want --admissionReports=false", d, a)
		}
		if a := deploymentArgs(t, base, d); !hasString(a, "--admissionReports=true") {
			t.Errorf("production %s lost --admissionReports=true", d)
		}
	}
	if a := deploymentArgs(t, local, "kyverno-reports-controller"); !hasString(a, "--backgroundScanWorkers=1") {
		t.Errorf("local reports controller runs with %v; want --backgroundScanWorkers=1", a)
	}
	if a := deploymentArgs(t, local, "kyverno-reports-controller"); !hasString(a, "--backgroundScan=true") {
		t.Error("the local reports controller no longer scans in the background; with admission reports off that is the only source of policy reports")
	}
	assertOnlyChanged(t, base, local, "Deployment/adhar-system/kyverno-admission-controller", "Deployment/adhar-system/kyverno-reports-controller")
}

// Locally Harbor runs no registry-side scanner (the pipelines' own Trivy gate
// decides what ships); production keeps it.
func TestTheLocalHarborRunsNoRegistryScanner(t *testing.T) {
	base, local := overlayDiff(t, "application/harbor")
	gone := []string{
		"StatefulSet/adhar-system/harbor-trivy", "Service/adhar-system/harbor-trivy",
		"Secret/adhar-system/harbor-trivy", "Job/adhar-system/harbor-scanner-config",
	}
	for _, k := range gone {
		if _, ok := local[k]; ok {
			t.Errorf("the local Harbor still ships %s", k)
		}
		if _, ok := base[k]; !ok {
			t.Errorf("production Harbor lost %s", k)
		}
	}
	core := local["ConfigMap/adhar-system/harbor-core"]
	if v := toString(dig(core, "data", "WITH_TRIVY")); v != "false" {
		t.Errorf("local harbor-core WITH_TRIVY = %q; Harbor would register a scanner that does not exist", v)
	}
	if _, ok := dig(core, "data").(map[string]any)["TRIVY_ADAPTER_URL"]; ok {
		t.Error("local harbor-core still points at a Trivy adapter")
	}
	if v := toString(dig(base["ConfigMap/adhar-system/harbor-core"], "data", "WITH_TRIVY")); v != "true" {
		t.Errorf("production harbor-core WITH_TRIVY = %q", v)
	}
	keep := append([]string{"ConfigMap/adhar-system/harbor-core", "PersistentVolumeClaim/adhar-system/harbor-registry"}, gone...)
	assertOnlyChanged(t, base, local, keep...)
}

// Local claims are sized for what a laptop platform stores, not a cloud one.
func TestLocalClaimsAreSizedForALaptop(t *testing.T) {
	for _, c := range []struct{ pkg, claim, local, prod string }{
		{"data/rustfs", "rustfs-data", "20Gi", "150Gi"},
		{"application/harbor", "harbor-registry", "20Gi", "100Gi"},
	} {
		base, local := overlayDiff(t, c.pkg)
		k := "PersistentVolumeClaim/adhar-system/" + c.claim
		if got := toString(dig(local[k], "spec", "resources", "requests", "storage")); got != c.local {
			t.Errorf("local %s requests %q, want %s", c.claim, got, c.local)
		}
		if got := toString(dig(base[k], "spec", "resources", "requests", "storage")); got != c.prod {
			t.Errorf("production %s requests %q, want %s", c.claim, got, c.prod)
		}
		if c.pkg == "data/rustfs" {
			assertOnlyChanged(t, base, local, k)
		}
	}
}

// A claim cannot shrink, so every claim a local overlay makes SMALLER than its
// base must be one the local ApplicationSet ignores the size of, naming the
// storage pin (which co-owns the size: TestTheStoragePinCoOwnsAStrandedSize).
// Without that an existing local cluster reads ComparisonError on the claim and
// nothing later in the app syncs again.
func TestAShrunkLocalClaimCannotWedgeAnExistingCluster(t *testing.T) {
	doc := map[string]any{}
	if err := sigyaml.Unmarshal([]byte(readStackRootFile(t, "adhar-appset-local.yaml")), &doc); err != nil {
		t.Fatal(err)
	}
	ignored := map[string]bool{}
	for _, r := range anySlice(dig(doc, "spec", "template", "spec", "ignoreDifferences")) {
		rm, _ := r.(map[string]any)
		if toString(rm["kind"]) != "PersistentVolumeClaim" {
			continue
		}
		ptrs, mgrs := anySlice(rm["jsonPointers"]), anySlice(rm["managedFieldsManagers"])
		if containsAny(ptrs, "/spec/resources/requests/storage") && containsAny(mgrs, storageClassPinManager) {
			ignored[toString(rm["name"])] = true
		}
	}
	if !containsAny(anySlice(dig(doc, "spec", "template", "spec", "syncPolicy", "syncOptions")), "RespectIgnoreDifferences=true") {
		t.Error("the local ApplicationSet no longer syncs with RespectIgnoreDifferences; an ignored size would still be applied")
	}
	shrunk := 0
	for _, p := range overlayPackages {
		base, local := overlayDiff(t, p)
		for k, o := range local {
			if !strings.HasPrefix(k, "PersistentVolumeClaim/") {
				continue
			}
			lq := toString(dig(o, "spec", "resources", "requests", "storage"))
			bq := toString(dig(base[k], "spec", "resources", "requests", "storage"))
			if lq == bq {
				continue
			}
			shrunk++
			name := toString(dig(o, "metadata", "name"))
			if !ignored[name] {
				t.Errorf("%s: local requests %s where production requests %s, but adhar-appset-local.yaml does not ignore %s's /spec/resources/requests/storage with managedFieldsManagers [%s]", p, lq, bq, name, storageClassPinManager)
			}
		}
	}
	if shrunk == 0 {
		t.Fatal("no local overlay resizes a claim; this guard checks nothing")
	}
}

func containsAny(list []any, s string) bool {
	for _, v := range list {
		if toString(v) == s {
			return true
		}
	}
	return false
}

// assertOnlyChanged fails if the overlay differs from the base anywhere but
// the named objects (changed or removed).
func assertOnlyChanged(t *testing.T, base, local map[string]k8sObject, allowed ...string) {
	t.Helper()
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for k, o := range base {
		if ok[k] {
			continue
		}
		if !reflect.DeepEqual(local[k], o) {
			t.Errorf("the local overlay changes %s, which it is not meant to touch", k)
		}
	}
	for k := range local {
		if _, inBase := base[k]; !inBase {
			t.Errorf("the local overlay adds %s", k)
		}
	}
}
