package adharplatform

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/globals"
)

// The stores that grow without bound live on block storage (2026-12-06).
//
// On the node-local default (adhar-local, the node's boot disk) RustFS's 150Gi,
// Harbor's 100Gi registry and Loki's 50Gi shared a 100 GB boot disk with a
// ~40 GB image cache: whichever node they landed on went DiskPressure as they
// grew, and then nothing scheduled there. A node-local copy of every backup
// also dies with its node, and a node-local volume pins its pod to that node
// (the autoscaler stranded Harbor's for 30 h, 2026-12-01). CLAUDE.md had said
// RustFS "names adhar-block explicitly" for months; the manifest did not.
//
// The rule is general, not a list: a claim of 50Gi or more in a package some
// profile enables is half a worker's boot disk, so it must name adhar-block
// (enabling MinIO's 100Gi or llm-d's 80Gi model cache, both off everywhere,
// trips it and forces the same decision). Read from the rendered manifests AND
// the generators' values, because a re-render from values that lost the class
// would silently move the store back.
func TestTheGrowingStoresLiveOnBlockStorage(t *testing.T) {
	const threshold = 50 // GiB
	root := filepath.Join(stackRoot(t), "packages")
	enabled := enabledManifestPaths(t)
	type claim struct{ where, class string }
	var big []claim
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.Contains(path, string(filepath.Separator)+"manifests"+string(filepath.Separator)) ||
			!(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yaml.tmpl")) {
			return err
		}
		if !underAny(path, root, enabled) {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		for _, d := range yamlDocs(t, path) {
			kind, _ := d["kind"].(string)
			name, _ := dig(d, "metadata", "name").(string)
			var specs []map[string]any
			switch kind {
			case "PersistentVolumeClaim":
				if s, ok := d["spec"].(map[string]any); ok {
					specs = append(specs, s)
				}
			case "StatefulSet":
				vcts, _ := dig(d, "spec", "volumeClaimTemplates").([]any)
				for _, v := range vcts {
					if vm, ok := v.(map[string]any); ok {
						if s, ok := vm["spec"].(map[string]any); ok {
							specs = append(specs, s)
						}
					}
				}
			}
			for _, s := range specs {
				size := fmt.Sprint(dig(s, "resources", "requests", "storage"))
				q, err := resource.ParseQuantity(size)
				if err != nil || q.Value() < threshold<<30 {
					continue
				}
				class, _ := s["storageClassName"].(string)
				big = append(big, claim{rel + " " + kind + "/" + name + " (" + size + ")", class})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(big) < 3 {
		t.Fatalf("found %d claims of %dGi or more; RustFS, Harbor's registry and Loki at least — this guard is checking nothing", len(big), threshold)
	}
	for _, c := range big {
		if c.class != globals.BlockStorageClass {
			t.Errorf("%s is on %q, not %s: a store that size on the node-local default fills its node's boot disk (DiskPressure) and dies with the node",
				c.where, c.class, globals.BlockStorageClass)
		}
	}

	// The generators keep the class (install.yaml is rendered from these).
	for file, want := range map[string]*regexp.Regexp{
		"application/harbor/values.yaml":           regexp.MustCompile(`(?m)^    registry:\n      size: 100Gi\n(?:      #.*\n)*      storageClass: adhar-block$`),
		"observability/loki-stack/values.yaml":     regexp.MustCompile(`(?m)^  persistence:\n    enabled: true\n(?:    #.*\n)*    size: 50Gi\n(?:    #.*\n)*    storageClass: adhar-block$`),
		"data/rustfs/manifests/install.yaml":       regexp.MustCompile(`(?m)^  name: rustfs-data\n(?:.*\n){1,40}?  storageClassName: adhar-block$`),
		"application/nexus/manifests/install.yaml": regexp.MustCompile(`(?m)^  storageClassName: adhar-block$`),
	} {
		b, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		if !want.Match(b) {
			t.Errorf("%s no longer puts its store on %s; the next render or sync moves it back onto the node's disk", file, globals.BlockStorageClass)
		}
	}
}

// Moving a store to another class must not wedge a cluster that already has it.
//
// A PVC's spec.storageClassName — and a StatefulSet's volumeClaimTemplates —
// are immutable. Argo CD's next sync of an existing cluster would apply the new
// class, the API server would refuse it, and the app's sync would fail at that
// wave on every retry (limit -1), with every later wave never applied. Both
// ApplicationSets therefore ignore those fields AND sync with
// RespectIgnoreDifferences=true, which applies the LIVE value to an object that
// exists (Git's to a new one). An ignore rule without RespectIgnoreDifferences
// only hides the diff: the sync still applies Git's value (production ran
// without it until 2026-12-06).
func TestAStorageClassMoveCannotWedgeAnExistingCluster(t *testing.T) {
	for _, f := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		var doc struct {
			Spec struct {
				Template struct {
					Spec struct {
						IgnoreDifferences []struct {
							Group             string   `yaml:"group"`
							Kind              string   `yaml:"kind"`
							Name              string   `yaml:"name"`
							JSONPointers      []string `yaml:"jsonPointers"`
							JQPathExpressions []string `yaml:"jqPathExpressions"`
						} `yaml:"ignoreDifferences"`
						SyncPolicy struct {
							SyncOptions []string `yaml:"syncOptions"`
						} `yaml:"syncPolicy"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(readStackRootFile(t, f)), &doc); err != nil {
			t.Fatal(err)
		}
		spec := doc.Spec.Template.Spec
		// A rule SCOPED BY NAME to every claim that names adhar-block, and no
		// unscoped rule. With RespectIgnoreDifferences an ignored field's LIVE
		// value is applied, so an unscoped rule made argocd-controller the owner
		// of every claim's default class; narrowing it then stranded those claims
		// (ComparisonError `spec is immutable`, Azure 2026-12-07). The
		// storage-class pin (resources/argocd/storage-class-pin.yaml) now co-owns
		// those classes; scoping keeps Argo CD from owning what Git never names.
		pvcRules, stsRules := map[string]bool{}, map[string]bool{}
		for _, r := range spec.IgnoreDifferences {
			isPVC := r.Group == "" && r.Kind == "PersistentVolumeClaim" && hasString(r.JSONPointers, "/spec/storageClassName")
			isSTS := r.Group == "apps" && r.Kind == "StatefulSet" && hasString(r.JQPathExpressions, ".spec.volumeClaimTemplates[]?.spec.storageClassName")
			if (isPVC || isSTS) && r.Name == "" {
				t.Errorf("%s ignores the storage class of EVERY %s: unscoped, RespectIgnoreDifferences makes Argo CD own every claim's default class — scope it with name:", f, r.Kind)
			}
			if isPVC {
				pvcRules[r.Name] = true
			}
			if isSTS {
				stsRules[r.Name] = true
			}
		}
		for _, c := range blockClaims(t) {
			rules := pvcRules
			if c.kind == "StatefulSet" {
				rules = stsRules
			}
			if !rules[c.name] {
				t.Errorf("%s has no storage-class ignore rule for %s %s (it names adhar-block): an existing cluster whose claim predates the move wedges its app's sync", f, c.kind, c.name)
			}
		}
		if !hasString(spec.SyncPolicy.SyncOptions, "RespectIgnoreDifferences=true") {
			t.Errorf("%s syncs without RespectIgnoreDifferences=true: the ignore rules only hide the diff, and the sync still applies the new class", f)
		}
	}
}

// enabledManifestPaths is every manifestPath an element of the local or the
// production ApplicationSet enables.
func enabledManifestPaths(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, f := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		var doc struct {
			Spec struct {
				Generators []struct {
					List struct {
						Elements []map[string]any `yaml:"elements"`
					} `yaml:"list"`
				} `yaml:"generators"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(readStackRootFile(t, f)), &doc); err != nil {
			t.Fatal(err)
		}
		for _, g := range doc.Spec.Generators {
			for _, e := range g.List.Elements {
				if fmt.Sprint(e["enabled"]) == "true" {
					out = append(out, fmt.Sprint(e["manifestPath"]))
				}
			}
		}
	}
	if len(out) < 20 {
		t.Fatalf("found %d enabled manifest paths; the ApplicationSets changed shape", len(out))
	}
	return out
}

func underAny(path, root string, dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(path, filepath.Join(root, d)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// adhar-block must resolve on EVERY kind of cluster the platform runs on, or
// the stores that name it sit Pending forever (Nexus on Kind, 2026-11-18). On
// a self-managed AWS/Azure/GCP/DigitalOcean cluster the cloud integration
// creates it; everywhere else the controller aliases the default class.
func TestAdharBlockResolvesOnEveryKindOfCluster(t *testing.T) {
	integration := map[string]string{
		"aws":          filepath.Join("..", "..", "providers", "aws", "cloud_integration.go"),
		"azure":        filepath.Join("..", "..", "providers", "azure", "cloud_integration.go"),
		"gcp":          filepath.Join("..", "..", "providers", "gcp", "cloud_integration.go"),
		"digitalocean": filepath.Join("..", "..", "providers", "digitalocean", "compute.go"),
	}
	creates := regexp.MustCompile(`StepStorageClass\("adhar-block"`)
	for _, prov := range []string{"aws", "azure", "gcp", "digitalocean", "civo", "kind", "custom"} {
		for _, mode := range []string{"", "compute", "managed", "provided"} {
			if !blockClassFromCloudIntegration(prov, mode) {
				continue // the controller publishes the alias
			}
			src, ok := integration[prov]
			if !ok {
				t.Errorf("%s/%s is left to its cloud integration, which has no source here that creates adhar-block", prov, mode)
				continue
			}
			b, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if !creates.Match(b) {
				t.Errorf("%s/%s is left to its cloud integration (%s), which no longer creates adhar-block", prov, mode, src)
			}
		}
	}
	// The spellings the platform CR carries resolve too.
	for _, p := range []string{"gke", "do"} {
		if !blockClassFromCloudIntegration(p, "") {
			t.Errorf("provider %q (the AdharPlatform spelling) is aliased although its integration creates the class", p)
		}
	}
}

// Through the reconciler: the alias appears where no integration made the
// class (Civo compute and managed, a provided cluster, Kind; a managed GKE
// gets a pd-standard class of its own, TestGKEBlockStorageStaysOffTheSSDQuota),
// copies the default class, and never takes the name on a self-managed cloud.
func TestTheBlockClassAliasFollowsTheClusterSpec(t *testing.T) {
	ctx := context.Background()
	s := storageScheme(t)
	for _, tc := range []struct {
		platformProvider, cmProvider, mode string
		alias                              bool
	}{
		{"civo", "civo", "compute", true},
		{"civo", "civo", "managed", true},
		{"aws", "aws", "provided", true},
		{"kind", "kind", "", true},
		{"gke", "gcp", "compute", false},
		{"aws", "aws", "", false},
		{"do", "", "", false}, // no cluster spec: the CR's spelling, compute
	} {
		objs := []client.Object{class(globals.DefaultStorageClass, "rancher.io/local-path", true)}
		if tc.cmProvider != "" || tc.mode != "" {
			objs = append(objs, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: globals.ClusterSpecConfigMapName, Namespace: globals.AdharSystemNamespace},
				Data:       map[string]string{"provider": tc.cmProvider, globals.ClusterSpecClusterModeKey: tc.mode},
			})
		}
		r := &AdharPlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(), Scheme: s}
		p := &v1alpha1.AdharPlatform{Spec: v1alpha1.AdharPlatformSpec{Provider: v1alpha1.EnvironmentProvider(tc.platformProvider)}}
		if err := r.reconcileBlockStorageClass(ctx, p); err != nil {
			t.Fatal(err)
		}
		got := &storagev1.StorageClass{}
		err := r.Get(ctx, client.ObjectKey{Name: globals.BlockStorageClass}, got)
		switch {
		case tc.alias && err != nil:
			t.Errorf("%s/%s/%s: no %s — every claim naming it stays Pending", tc.platformProvider, tc.cmProvider, tc.mode, globals.BlockStorageClass)
		case tc.alias && got.Provisioner != "rancher.io/local-path":
			t.Errorf("%s/%s: the alias does not copy the default class: %s", tc.cmProvider, tc.mode, got.Provisioner)
		case !tc.alias && err == nil:
			t.Errorf("%s/%s/%s: an alias holds the name the cloud integration's real block class needs", tc.platformProvider, tc.cmProvider, tc.mode)
		}
	}
}

type blockClaim struct{ kind, name string }

// blockClaims is every PVC and StatefulSet (by its volumeClaimTemplates) in an
// enabled package whose claim names adhar-block explicitly.
func blockClaims(t *testing.T) []blockClaim {
	t.Helper()
	seen := map[blockClaim]bool{}
	var out []blockClaim
	for _, mp := range enabledManifestPaths(t) {
		_ = filepath.WalkDir(filepath.Join(stackPackagesDir(t), mp), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
				return nil
			}
			raw, _ := os.ReadFile(path)
			dec := yaml.NewDecoder(bytes.NewReader(raw))
			for {
				var o struct {
					Kind     string `yaml:"kind"`
					Metadata struct {
						Name string `yaml:"name"`
					} `yaml:"metadata"`
					Spec struct {
						StorageClassName     string `yaml:"storageClassName"`
						VolumeClaimTemplates []struct {
							Spec struct {
								StorageClassName string `yaml:"storageClassName"`
							} `yaml:"spec"`
						} `yaml:"volumeClaimTemplates"`
					} `yaml:"spec"`
				}
				if dec.Decode(&o) != nil {
					break
				}
				var c blockClaim
				switch {
				case o.Kind == "PersistentVolumeClaim" && o.Spec.StorageClassName == "adhar-block":
					c = blockClaim{"PersistentVolumeClaim", o.Metadata.Name}
				case o.Kind == "StatefulSet":
					for _, v := range o.Spec.VolumeClaimTemplates {
						if v.Spec.StorageClassName == "adhar-block" {
							c = blockClaim{"StatefulSet", o.Metadata.Name}
						}
					}
				}
				if c.name != "" && !seen[c] {
					seen[c] = true
					out = append(out, c)
				}
			}
			return nil
		})
	}
	if len(out) == 0 {
		t.Fatal("no claim names adhar-block; the scan is not reading the stack")
	}
	return out
}
