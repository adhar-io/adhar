package adharplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A composition that decides readiness (or anything else) from an Object's
// OBSERVED manifest — `status.atProvider.manifest`, e.g. a Job's `succeeded` —
// sees that value change only when provider-kubernetes re-observes the Object.
// Unwatched, that is its poll interval: ten minutes. Every Object here is
// `readiness: SuccessfulCreate`, so nothing about the Object itself changes
// when its Job finishes, and the XR waits for the next poll. Live on Civo
// (2026-12-31) the `langfuse` Bucket's Job finished at 12:39:06 and the Bucket
// went Ready at 12:48:44; Projects, Teams, Organisations, TemporalNamespaces
// and Environments chained several such waits and took 10 to 37 minutes.
// `spec.watch: true` makes the provider watch the managed resource (watches are
// on in provider-kubernetes v1.5), and realtime compositions reconcile the XR
// as soon as the Object's status moves.
//
// Watches are deliberately NOT on every Object: the provider keeps a
// cluster-wide informer per watched kind, and watching the Secrets and
// ConfigMaps the compositions also emit would cache every one in the cluster.
// So only the Objects whose observed manifest is READ are listed here.
var watchedObjects = []struct {
	file       string
	annotation string // the composition-resource-name annotation value
	kind       string // when the annotation is shared, the manifest kind it must carry
}{
	{"bucket/local-rustfs.yaml", "{{ $res }}", ""},
	{"repository/local.yaml", "{{ $res }}", ""},
	{"organisation/local.yaml", "{{ $res }}", ""},
	{"project/local.yaml", "{{ $repoRes }}", ""},
	{"project/local.yaml", "{{ $giteaRes }}", ""},
	{"team/local.yaml", "{{ $gres }}", ""},
	{"team/local.yaml", "batch-queue-{{ $t }}", ""},
	{"temporalnamespace/local.yaml", "provisioner", ""},
	{"temporalnamespace/local.yaml", "interp-drain", ""},
	{"temporalnamespace/local.yaml", `{{ printf "interp-drained-%s" $b8 }}`, ""},
	{"release/kargo.yaml", "promotion-job", ""},
	{"function/local-knative.yaml", "knative-service", ""},
	{"function/local-knative.yaml", "domain-claim", ""},
	{"function/local-knative.yaml", "domain-mapping", ""},
	{"function/local-knative.yaml", "route", ""},
	{"function/local-knative.yaml", "{{ $res }}", "Trigger"},
	{"search/opensearch-operator.yaml", "cluster", ""},
	{"vector/qdrant.yaml", "collections", ""},
	{"apps/local.yaml", "tolgee-provision", ""},
	{"apps/argocd-application.yaml", "tolgee-provision", ""},
	{"apps/argocd-multienv.yaml", "project", ""},
	{"apps/argocd-multienv.yaml", "app-{{ $envName }}", ""},
	{"apps/argocd-multienv.yaml", "tolgee-provision", ""},
}

func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func TestObjectsWhoseObservedManifestIsReadAreWatched(t *testing.T) {
	root := filepath.Join(controlPlaneDir(t), "compositions")
	listed := map[string]bool{}
	for _, w := range watchedObjects {
		listed[w.file] = true
		b, err := os.ReadFile(filepath.Join(root, w.file))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(b), "\n")
		found := 0
		for i, l := range lines {
			if strings.TrimSpace(l) != "gotemplating.fn.crossplane.io/composition-resource-name: "+w.annotation {
				continue
			}
			k := i
			for k > 0 && strings.TrimSpace(lines[k]) != "kind: Object" {
				k--
			}
			if i-k > 8 {
				continue // the annotation of something that is not an Object
			}
			ind := indentOf(lines[k])
			s := i
			for s < len(lines) && !(strings.TrimSpace(lines[s]) == "spec:" && indentOf(lines[s]) == ind) {
				s++
			}
			end := s + 1
			for end < len(lines) && (strings.TrimSpace(lines[end]) == "" || indentOf(lines[end]) > ind) {
				end++
			}
			body := lines[s+1 : end]
			if w.kind != "" && !strings.Contains(strings.Join(body, "\n"), "kind: "+w.kind) {
				continue
			}
			found++
			watched := false
			for _, b := range body {
				if indentOf(b) == ind+2 && strings.TrimSpace(b) == "watch: true" {
					watched = true
				}
			}
			if !watched {
				t.Errorf("%s:%d: Object %q is read through status.atProvider.manifest but does not set spec.watch: true, so the XR sees it change only after provider-kubernetes' 10-minute poll", w.file, i+1, w.annotation)
			}
		}
		if found == 0 {
			t.Errorf("%s: no Object annotated %q (kind %q); update watchedObjects with the composition", w.file, w.annotation, w.kind)
		}
	}

	// A composition that starts reading an Object's observed manifest must
	// join the table above (and watch that Object).
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".yaml") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := string(b)
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		reads := strings.Contains(s, `"atProvider" "manifest"`) || strings.Contains(s, "atProvider?.manifest")
		if !reads || listed[rel] {
			return nil
		}
		switch rel {
		case "backup/velero.yaml":
			if !strings.Contains(s, `if resourceName in ["backup-storage-location", "backup-schedule"]:`) ||
				!strings.Contains(s, "watch: True") {
				t.Errorf("%s: the status step reads backup-storage-location and backup-schedule; both Objects must set watch: True", rel)
			}
			return nil
		}
		t.Errorf("%s reads an Object's status.atProvider.manifest; add the Object to watchedObjects and set spec.watch: true on it", rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
