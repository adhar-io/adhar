package adharplatform

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"adhar-io/adhar/api/v1alpha1"
	"adhar-io/adhar/platform/utils/files"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// The storage-class pin (resources/argocd/storage-class-pin.yaml).
//
// Under server-side apply a field ONE manager owns is removed when that manager
// applies a manifest without it, and a PVC's spec is immutable. Once
// argocd-controller alone owns a claim's spec.storageClassName — it applies the
// live value whenever RespectIgnoreDifferences covers that field, and a chart
// may stop naming a class — every sync and every server-side diff of a manifest
// that names no class is refused with `spec is immutable`, and the app reads
// ComparisonError / sync Unknown (harbor, oncall, prefect, strapi on Azure,
// 2026-12-07). A second manager holding the SAME value makes that apply a
// release instead of a removal. Reproduced and fixed on Kind (pvc-ssa,
// 2026-12-07), with the CronJob's own script running as its own identity.

const (
	storageClassPinManifest = "resources/argocd/storage-class-pin.yaml"
	storageClassPinManager  = "adhar-storage-class-pin"
	storageClassPinUser     = "system:serviceaccount:adhar-system:adhar-storage-class-pin"
)

func storageClassPinObjects(t *testing.T) map[string]*unstructured.Unstructured {
	t.Helper()
	raw, err := argoCDFS.ReadFile(storageClassPinManifest)
	if err != nil {
		t.Fatal(err)
	}
	spec := v1alpha1.BuildCustomizationSpec{Protocol: "https", Host: "adhar.localtest.me", Port: "8443"}
	spec.Normalize()
	out, err := files.ApplyTemplate(raw, spec)
	if err != nil {
		t.Fatalf("rendering %s: %v", storageClassPinManifest, err)
	}
	objs := map[string]*unstructured.Unstructured{}
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decoding %s: %v", storageClassPinManifest, err)
		}
		if u.Object == nil {
			continue
		}
		if _, dup := objs[u.GetKind()]; dup {
			t.Fatalf("%s carries two %s objects", storageClassPinManifest, u.GetKind())
		}
		objs[u.GetKind()] = u
	}
	return objs
}

func storageClassPinScript(t *testing.T) string {
	t.Helper()
	cm := storageClassPinObjects(t)["ConfigMap"]
	if cm == nil {
		t.Fatal("the storage-class pin ships no ConfigMap")
	}
	script, _, _ := unstructured.NestedString(cm.Object, "data", "pin.sh")
	if script == "" {
		t.Fatal("the storage-class pin's ConfigMap has no pin.sh")
	}
	return script
}

// It ships with Argo CD, so it exists on every cluster before the first
// Application and no profile can switch it off.
func TestArgoCDShipsTheStorageClassPin(t *testing.T) {
	if !slices.Contains(argoCDCompanionManifests, filepath.Base(storageClassPinManifest)) {
		t.Fatalf("ReconcileArgo does not apply %s: every claim Argo CD comes to own the class of wedges its app on the first manifest that names none", storageClassPinManifest)
	}
	for _, name := range argoCDCompanionManifests {
		if _, err := argoCDFS.ReadFile("resources/argocd/" + name); err != nil {
			t.Errorf("argoCDCompanionManifests names %s, which is not embedded: %v", name, err)
		}
	}
	objs := storageClassPinObjects(t)
	cj := objs["CronJob"]
	if cj == nil {
		t.Fatal("the storage-class pin ships no CronJob")
	}
	pod, _, _ := unstructured.NestedMap(cj.Object, "spec", "jobTemplate", "spec", "template", "spec")
	if sa, _ := pod["serviceAccountName"].(string); sa != storageClassPinManager {
		t.Errorf("the pin runs as %q, not %s: its RBAC and admission policy are written for that identity", sa, storageClassPinManager)
	}
	containers, _ := pod["containers"].([]any)
	if len(containers) != 1 {
		t.Fatalf("the pin's Job has %d containers, want 1", len(containers))
	}
	c := containers[0].(map[string]any)
	image, _ := c["image"].(string)
	if i := strings.LastIndex(image, ":"); i < 0 || strings.HasSuffix(image, ":latest") {
		t.Errorf("the pin's image %q is not pinned to a version", image)
	}
	if cmd := strings.Join(pinStrings(c["command"]), " "); !strings.Contains(cmd, "/var/script/pin.sh") {
		t.Errorf("the pin's container runs %q, not the ConfigMap's pin.sh", cmd)
	}
}

func pinStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

// Read and patch claims, nothing else; and the patch may change ownership only.
func TestStorageClassPinIsLeastPrivilege(t *testing.T) {
	objs := storageClassPinObjects(t)

	role := objs["ClusterRole"]
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	if len(rules) != 1 {
		t.Fatalf("the pin's ClusterRole has %d rules, want exactly one (claims: get, list, patch)", len(rules))
	}
	r := rules[0].(map[string]any)
	verbs := pinStrings(r["verbs"])
	slices.Sort(verbs)
	if !reflect.DeepEqual(pinStrings(r["apiGroups"]), []string{""}) ||
		!reflect.DeepEqual(pinStrings(r["resources"]), []string{"persistentvolumeclaims"}) ||
		!reflect.DeepEqual(verbs, []string{"get", "list", "patch"}) {
		t.Errorf("the pin's ClusterRole grants %v on %v/%v; it needs get, list and patch (server-side apply) on persistentvolumeclaims and nothing more", verbs, r["apiGroups"], r["resources"])
	}

	binding := objs["ClusterRoleBinding"]
	if name, _, _ := unstructured.NestedString(binding.Object, "roleRef", "name"); name != role.GetName() {
		t.Errorf("the pin's binding grants %q, not its own ClusterRole %q", name, role.GetName())
	}
	subjects, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
	if len(subjects) != 1 || subjects[0].(map[string]any)["name"] != storageClassPinManager || subjects[0].(map[string]any)["namespace"] != "adhar-system" {
		t.Errorf("the pin's binding names %v, want only ServiceAccount adhar-system/%s", subjects, storageClassPinManager)
	}

	vap := objs["ValidatingAdmissionPolicy"]
	if vap == nil {
		t.Fatal("no ValidatingAdmissionPolicy confines the pin: RBAC's patch would let it resize, relabel or re-annotate any claim")
	}
	if fp, _, _ := unstructured.NestedString(vap.Object, "spec", "failurePolicy"); fp != "Fail" {
		t.Errorf("the pin's admission policy fails %q; it must fail closed", fp)
	}
	conds, _, _ := unstructured.NestedSlice(vap.Object, "spec", "matchConditions")
	var condText string
	for _, c := range conds {
		condText += c.(map[string]any)["expression"].(string)
	}
	if !strings.Contains(condText, `"`+storageClassPinUser+`"`) {
		t.Errorf("the pin's admission policy does not match the pin's identity %s (matchConditions: %q)", storageClassPinUser, condText)
	}
	vals, _, _ := unstructured.NestedSlice(vap.Object, "spec", "validations")
	var valText string
	for _, v := range vals {
		valText += v.(map[string]any)["expression"].(string) + "\n"
	}
	for _, must := range []string{
		`request.operation == "UPDATE"`,
		"object.spec == oldObject.spec",
		"object.metadata.?labels.orValue({}) == oldObject.metadata.?labels.orValue({})",
		"object.metadata.?annotations.orValue({}) == oldObject.metadata.?annotations.orValue({})",
		"object.metadata.?finalizers.orValue([]) == oldObject.metadata.?finalizers.orValue([])",
		"object.metadata.?ownerReferences.orValue([]) == oldObject.metadata.?ownerReferences.orValue([])",
	} {
		if !strings.Contains(valText, must) {
			t.Errorf("the pin's admission policy does not require %q", must)
		}
	}
	vb := objs["ValidatingAdmissionPolicyBinding"]
	if pn, _, _ := unstructured.NestedString(vb.Object, "spec", "policyName"); pn != vap.GetName() {
		t.Errorf("the admission policy binding names policy %q, not %q", pn, vap.GetName())
	}
	if acts, _, _ := unstructured.NestedStringSlice(vb.Object, "spec", "validationActions"); !reflect.DeepEqual(acts, []string{"Deny"}) {
		t.Errorf("the admission policy binding's actions are %v, want [Deny]", acts)
	}
}

// pinClaim is a claim as `kubectl get -o json --show-managed-fields` lists it.
func pinClaim(ns, name, class string, deleting bool, owners ...[3]string) map[string]any {
	meta := map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name}
	if deleting {
		meta["deletionTimestamp"] = "2026-12-07T00:00:00Z"
	}
	var mf []any
	sized := false
	// manager, operation, and what it owns: "class" (spec.storageClassName),
	// "size" (spec.resources.requests.storage) or "class+size".
	for _, o := range owners {
		spec := map[string]any{"f:accessModes": map[string]any{}}
		if strings.Contains(o[2], "class") {
			spec["f:storageClassName"] = map[string]any{}
		}
		if strings.Contains(o[2], "size") {
			spec["f:resources"] = map[string]any{"f:requests": map[string]any{"f:storage": map[string]any{}}}
			sized = true
		}
		mf = append(mf, map[string]any{"manager": o[0], "operation": o[1], "fieldsType": "FieldsV1", "fieldsV1": map[string]any{"f:spec": spec}})
	}
	meta["managedFields"] = mf
	spec := map[string]any{"accessModes": []any{"ReadWriteOnce"}}
	if class != "" {
		spec["storageClassName"] = class
	}
	if sized {
		spec["resources"] = map[string]any{"requests": map[string]any{"storage": "150Gi"}}
	}
	return map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta, "spec": spec}
}

type pinRun struct {
	exit   int
	stdout string
	args   []string         // one line per kubectl apply
	pinned []map[string]any // the apply configurations, in order
}

// runStorageClassPin runs the CronJob's own script against a fake kubectl that
// lists claims and records every apply. Like the real one, the fake strips
// managedFields unless --show-managed-fields is passed.
func runStorageClassPin(t *testing.T, claims []any, failName string) pinRun {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	bash := modernBash(t)
	dir := t.TempDir()
	list, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": claims})
	if err := os.WriteFile(filepath.Join(dir, "claims.json"), list, 0o600); err != nil {
		t.Fatal(err)
	}
	fake := `#!/usr/bin/env bash
set -u
case "$1" in
  get)
    if [[ " $* " == *" --show-managed-fields "* ]]; then cat "$FAKE_DIR/claims.json"
    else jq '.items[].metadata |= del(.managedFields)' "$FAKE_DIR/claims.json"; fi ;;
  apply)
    printf '%s\n' "$*" >> "$FAKE_DIR/apply.args"
    cfg=$(cat)
    printf '%s\n' "$(jq -c . <<<"$cfg")" >> "$FAKE_DIR/apply.cfg"
    [ "$(jq -r .metadata.name <<<"$cfg")" = "$FAKE_FAIL" ] && { echo "refused" >&2; exit 1; }
    echo "persistentvolumeclaim/x serverside-applied" ;;
  *) echo "unexpected kubectl $*" >&2; exit 2 ;;
esac
`
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "pin.sh")
	if err := os.WriteFile(script, []byte(storageClassPinScript(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, script)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_DIR="+dir, "FAKE_FAIL="+failName)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	run := pinRun{}
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		run.exit = ee.ExitCode()
	}
	run.stdout = out.String()
	if b, err := os.ReadFile(filepath.Join(dir, "apply.args")); err == nil {
		run.args = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "apply.cfg")); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("the pin applied something that is not JSON: %q", l)
			}
			run.pinned = append(run.pinned, m)
		}
	}
	if strings.Contains(errb.String(), "unexpected kubectl") {
		t.Fatalf("the pin ran a kubectl verb it has no business with: %s", errb.String())
	}
	return run
}

func TestStorageClassPinCoOwnsEveryClaimArgoCDApplied(t *testing.T) {
	argo := func(class string) [3]string { return [3]string{"argocd-controller", "Apply", class} }
	claims := []any{
		// Argo CD alone owns the class (RespectIgnoreDifferences applied it): the Azure case.
		pinClaim("adhar-system", "harbor-jobservice", "adhar-local", false, argo("class"), [3]string{"kube-controller-manager", "Update", ""}),
		// Argo CD applied it and nobody owns the class (the admission default).
		pinClaim("adhar-system", "prefect-data", "adhar-local", false, argo("")),
		// Any namespace: team Applications sync claims outside adhar-system.
		pinClaim("dev", "orders-data", "managed-csi", false, argo("class")),
		// Already co-owned: nothing to do.
		pinClaim("adhar-system", "strapi-app", "adhar-local", false, [3]string{storageClassPinManager, "Apply", "class"}, argo("class")),
		// Another manager holds the class (the retroactive default-class assignment): safe as it is.
		pinClaim("adhar-system", "gitea-like", "adhar-local", false, argo(""), [3]string{"kube-controller-manager", "Update", "class"}),
		// Not applied by Argo CD.
		pinClaim("adhar-system", "model-cache", "adhar-local", false, [3]string{"crossplane-composed", "Apply", ""}),
		// Argo CD's client-side apply (an Update entry) does not strip fields.
		pinClaim("adhar-system", "legacy-csa", "adhar-local", false, [3]string{"argocd-controller", "Update", "class"}),
		// No class to pin.
		pinClaim("adhar-system", "no-class", "", false, argo("")),
		// Being deleted.
		pinClaim("adhar-system", "going-away", "adhar-local", true, argo("class")),
	}
	want := []string{"harbor-jobservice", "prefect-data", "orders-data"}

	run := runStorageClassPin(t, claims, "")
	if run.exit != 0 {
		t.Fatalf("the pin exited %d with nothing refused:\n%s", run.exit, run.stdout)
	}
	var got []string
	live := map[string]map[string]any{}
	for _, c := range claims {
		m := c.(map[string]any)["metadata"].(map[string]any)
		live[m["name"].(string)] = c.(map[string]any)
	}
	for i, cfg := range run.pinned {
		name := cfg["metadata"].(map[string]any)["name"].(string)
		got = append(got, name)
		src := live[name]
		srcMeta := src["metadata"].(map[string]any)
		// Exactly the claim's identity (uid: a claim re-created since the list is
		// refused, never created) and its LIVE class — nothing it could change.
		wantCfg := map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": map[string]any{"name": name, "namespace": srcMeta["namespace"], "uid": srcMeta["uid"]},
			"spec":     map[string]any{"storageClassName": src["spec"].(map[string]any)["storageClassName"]},
		}
		if !reflect.DeepEqual(cfg, wantCfg) {
			t.Errorf("the pin applied %v to %s, want exactly %v", cfg, name, wantCfg)
		}
		args := " " + run.args[i] + " "
		for _, must := range []string{" apply ", " --server-side ", " --field-manager=" + storageClassPinManager + " ", " -f - "} {
			if !strings.Contains(args, must) {
				t.Errorf("the pin's apply of %s lacks %q: %s", name, strings.TrimSpace(must), run.args[i])
			}
		}
		if strings.Contains(args, "--force-conflicts") {
			t.Errorf("the pin forces conflicts on %s: it must only ever share a value, never take one", name)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the pin co-owned %v, want %v", got, want)
	}

	// One claim refused: the rest are still pinned, and the Job fails visibly.
	run = runStorageClassPin(t, claims, "harbor-jobservice")
	if run.exit == 0 {
		t.Errorf("the pin exited 0 although the API server refused a claim:\n%s", run.stdout)
	}
	if len(run.pinned) != len(want) {
		t.Errorf("after one refusal the pin attempted %d claims, want all %d", len(run.pinned), len(want))
	}
}

// The local profile requests smaller claims than production (rustfs-data,
// harbor-registry), and a claim cannot shrink: the API server refuses a smaller
// size even in the dry-run Argo CD diffs with. The local ApplicationSet ignores
// the size of those claims with managedFieldsManagers [pin], which only keeps
// the field out of that dry-run if the pin OWNS it — so the pin co-owns a size
// Argo CD alone owns, at its live value, exactly as it does a class.
func TestTheStoragePinCoOwnsAStrandedSize(t *testing.T) {
	argo := func(owns string) [3]string { return [3]string{"argocd-controller", "Apply", owns} }
	pin := func(owns string) [3]string { return [3]string{storageClassPinManager, "Apply", owns} }
	claims := []any{
		// Argo CD alone owns both: co-own both.
		pinClaim("adhar-system", "rustfs-data", "adhar-block", false, argo("class+size")),
		// Class already co-owned, size Argo CD's alone: co-own the size only.
		pinClaim("adhar-system", "harbor-registry", "adhar-block", false, pin("class"), argo("class+size")),
		// Both already co-owned: nothing to do.
		pinClaim("adhar-system", "nexus-data", "adhar-block", false, pin("class+size"), argo("class+size")),
		// Another manager shares the size (an expansion by hand): nothing to do.
		pinClaim("adhar-system", "expanded", "adhar-block", false, pin("class"), argo("class+size"), [3]string{"kubectl-patch", "Update", "size"}),
		// Not applied by Argo CD.
		pinClaim("adhar-system", "composed", "adhar-local", false, [3]string{"crossplane-composed", "Apply", "class+size"}),
	}
	run := runStorageClassPin(t, claims, "")
	if run.exit != 0 {
		t.Fatalf("the pin exited %d:\n%s", run.exit, run.stdout)
	}
	size := map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": "150Gi"}}}
	want := map[string]map[string]any{
		"rustfs-data":     {"storageClassName": "adhar-block", "resources": size["resources"]},
		"harbor-registry": {"resources": size["resources"]},
	}
	got := map[string]map[string]any{}
	for _, cfg := range run.pinned {
		got[cfg["metadata"].(map[string]any)["name"].(string)] = cfg["spec"].(map[string]any)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the pin applied %v, want exactly %v (live values, only what Argo CD alone owns)", got, want)
	}
}

// Argo CD 3.6 diffs every ServerSideApply app with a server-side dry-run of the
// manifest as it is in Git: jsonPointers never reach it (gitops-engine Diff
// skips full normalization when it runs a server-side diff). So the rules that
// keep a MOVED store on its old class hid nothing from the comparison, and a
// claim still on that class read ComparisonError `spec is immutable`. For a
// field the manifest changes and a listed manager owns, preDiffNormalize
// (util/argo/diff) drops it from the manifest before that dry-run — Argo CD's
// own managedfields.Normalize, run on the Kind proof, left the class out and
// the dry-run passed. The pin is that manager.
func TestTheMovedStoresCompareOnTheirOldClass(t *testing.T) {
	if !strings.Contains(storageClassPinScript(t), `PIN_MANAGER="${PIN_MANAGER:-`+storageClassPinManager+`}"`) {
		t.Fatalf("the pin no longer applies as %s; the ignore rules name that manager", storageClassPinManager)
	}
	for _, f := range []string{"adhar-appset-local.yaml", "adhar-appset-production.yaml"} {
		var doc struct {
			Spec struct {
				Template struct {
					Spec struct {
						IgnoreDifferences []struct {
							Group                 string   `yaml:"group"`
							Kind                  string   `yaml:"kind"`
							Name                  string   `yaml:"name"`
							JSONPointers          []string `yaml:"jsonPointers"`
							ManagedFieldsManagers []string `yaml:"managedFieldsManagers"`
						} `yaml:"ignoreDifferences"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(readStackRootFile(t, f)), &doc); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range doc.Spec.Template.Spec.IgnoreDifferences {
			if r.Group != "" || r.Kind != "PersistentVolumeClaim" || !hasString(r.JSONPointers, "/spec/storageClassName") {
				continue
			}
			n++
			if !hasString(r.ManagedFieldsManagers, storageClassPinManager) {
				t.Errorf("%s: the storage-class rule for PVC %s does not name managedFieldsManagers [%s]; an existing claim on its old class reads ComparisonError", f, r.Name, storageClassPinManager)
			}
		}
		if n == 0 {
			t.Errorf("%s has no PVC storage-class rule; the scan is not reading the ApplicationSet", f)
		}
	}
}
