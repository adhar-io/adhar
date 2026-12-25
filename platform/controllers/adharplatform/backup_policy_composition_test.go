package adharplatform

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The BackupPolicy composition (compositions/backup/velero.yaml) was written for
// a Velero that runs in its own `velero` namespace. This platform runs Velero in
// adhar-system (ADR-0011), and Velero reads its BackupStorageLocations,
// Schedules, Restores and credential Secrets from its own namespace only, so
// until 2026-12-25 every BackupPolicy composed objects no Velero ever read. It
// also mapped `provider: minio` (the platform's RustFS) to no provider at all,
// read `snapshotVolumes: false` as true (`false or true`), wrote the field
// Velero 1.18 no longer has (defaultVolumesToRestic), and accepted
// `verification` and `notifications` without doing anything with them.

// backupPolicyItems renders the composition's KCL program with the CLI and
// returns what it composes; the error is the program's refusal.
func backupPolicyItems(t *testing.T, xr map[string]any, ocds map[string]any) ([]map[string]any, error) {
	t.Helper()
	if testing.Short() {
		t.Skip("renders with the kcl CLI")
	}
	bin, err := exec.LookPath("kcl")
	if err != nil {
		t.Skip("the kcl CLI is not installed")
	}
	if kclHome == "" {
		kclHome, _ = os.MkdirTemp("", "adhar-kcl-home-")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "main.k")
	if err := os.WriteFile(file, []byte(kclSource(t, "backup/velero.yaml")), 0o600); err != nil {
		t.Fatal(err)
	}
	if ocds == nil {
		ocds = map[string]any{}
	}
	p, _ := json.Marshal(map[string]any{"oxr": xr, "ocds": ocds})
	var out, stderr bytes.Buffer
	cmd := exec.Command(bin, "run", file, "-D", "params="+string(p))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+kclHome, "NO_COLOR=1")
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if runErr := cmd.Run(); runErr != nil {
		return nil, &kclError{msg: stderr.String() + out.String()}
	}
	var doc struct {
		Items []map[string]any `json:"items"`
	}
	if err := yaml.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("composition output does not parse: %v", err)
	}
	return doc.Items, nil
}

func backupPolicyXR(params map[string]any) map[string]any {
	p := map[string]any{"schedule": "0 2 * * *", "retentionDays": 7}
	for k, v := range params {
		p[k] = v
	}
	return map[string]any{
		"apiVersion": "platform.adhar.io/v1alpha1",
		"kind":       "BackupPolicy",
		"metadata":   map[string]any{"name": "nightly", "namespace": "adhar-system"},
		"spec":       map[string]any{"parameters": p},
	}
}

func backupPolicyExample(t *testing.T) map[string]any {
	t.Helper()
	docs := readYAMLDocs(t, filepath.Join(examplesDir(t), "backup-policy.yaml"))
	if len(docs) != 1 {
		t.Fatalf("examples/backup-policy.yaml holds %d documents", len(docs))
	}
	return docs[0]
}

// backupComposed is the manifest of the Object composed under resourceName.
func backupComposed(t *testing.T, items []map[string]any, resourceName string) map[string]any {
	t.Helper()
	for _, it := range items {
		if it["kind"] == "Object" && dig(it, "metadata", "name") == resourceName {
			if m, ok := dig(it, "spec", "forProvider", "manifest").(map[string]any); ok {
				return m
			}
		}
	}
	return nil
}

func mustRenderBackupPolicy(t *testing.T, xr map[string]any, ocds map[string]any) []map[string]any {
	t.Helper()
	items, err := backupPolicyItems(t, xr, ocds)
	if err != nil {
		t.Fatalf("BackupPolicy must compose: %v", err)
	}
	return items
}

func TestBackupPolicyWritesWhereVeleroLooks(t *testing.T) {
	items := mustRenderBackupPolicy(t, backupPolicyExample(t), nil)
	clusterScoped := map[string]bool{"ClusterRole": true, "ClusterRoleBinding": true}
	for _, it := range items {
		if it["kind"] == "Namespace" {
			t.Errorf("composes a Namespace: a namespaced XR may not compose a cluster-scoped object, and Velero's namespace exists")
		}
		if it["kind"] != "Object" {
			continue
		}
		m, _ := dig(it, "spec", "forProvider", "manifest").(map[string]any)
		kind, _ := m["kind"].(string)
		ns, _ := dig(m, "metadata", "namespace").(string)
		switch {
		case clusterScoped[kind] && ns != "":
			t.Errorf("%s %v carries namespace %q", kind, dig(m, "metadata", "name"), ns)
		case !clusterScoped[kind] && ns != "adhar-system":
			t.Errorf("%s %v is composed into namespace %q; Velero and everything around it live in adhar-system", kind, dig(m, "metadata", "name"), ns)
		}
	}
	for _, want := range []string{"backup-storage-location", "backup-schedule", "verify-modifiers", "verify-cronjob", "notify-rules", "notify-routes"} {
		if backupComposed(t, items, want) == nil {
			t.Errorf("the example asks for storage, a schedule, a restore test and notifications, and composed no %s", want)
		}
	}

	bsl := backupComposed(t, items, "backup-storage-location")
	if got := dig(bsl, "spec", "provider"); got != "aws" {
		t.Errorf("provider minio (the platform's RustFS) must be Velero's aws plugin, got %v", got)
	}
	if got := dig(bsl, "spec", "config", "s3Url"); got != "http://rustfs.adhar-system.svc.cluster.local:9000" {
		t.Errorf("provider minio must point at the platform's RustFS, got s3Url %v", got)
	}
	if got := dig(bsl, "spec", "config", "s3ForcePathStyle"); got != "true" {
		t.Errorf("RustFS needs path-style addressing, got %v", got)
	}
	if got := dig(bsl, "spec", "credential", "name"); got != "velero-s3-credentials" {
		t.Errorf("provider minio without a credential must use the platform's own (velero-s3-credentials), got %v", got)
	}
}

func TestBackupPolicyReadsFalseAsFalse(t *testing.T) {
	aws := map[string]any{"provider": "aws", "bucket": "b", "credentialsSecretRef": map[string]any{"name": "aws-backups"}}
	items := mustRenderBackupPolicy(t, backupPolicyXR(map[string]any{
		"storageLocation": aws,
		"snapshotVolumes": false,
		"encryption":      map[string]any{"enabled": false},
	}), nil)
	tmpl, _ := dig(backupComposed(t, items, "backup-schedule"), "spec", "template").(map[string]any)
	if tmpl["snapshotVolumes"] != false {
		t.Errorf("snapshotVolumes: false composed %v", tmpl["snapshotVolumes"])
	}
	if _, ok := tmpl["defaultVolumesToRestic"]; ok {
		t.Errorf("the Schedule carries defaultVolumesToRestic, which Velero 1.18 does not have")
	}
	if _, ok := tmpl["defaultVolumesToFsBackup"]; !ok {
		t.Errorf("the Schedule does not set defaultVolumesToFsBackup")
	}
	if got := dig(backupComposed(t, items, "backup-storage-location"), "spec", "config", "serverSideEncryption"); got != nil {
		t.Errorf("encryption.enabled: false still asked the store for %v", got)
	}

	items = mustRenderBackupPolicy(t, backupPolicyXR(map[string]any{"storageLocation": aws}), nil)
	if got := dig(backupComposed(t, items, "backup-storage-location"), "spec", "config", "serverSideEncryption"); got != "AES256" {
		t.Errorf("encryption is on by default; an aws store must be asked for SSE, got %v", got)
	}
	if got := dig(backupComposed(t, items, "backup-schedule"), "spec", "template", "snapshotVolumes"); got != false {
		t.Errorf("snapshotVolumes must default to false (no snapshot location, node-local volumes), got %v", got)
	}
}

func TestBackupPolicyRefusesWhatCannotWork(t *testing.T) {
	for name, params := range map[string]map[string]any{
		"credential outside Velero's namespace": {"storageLocation": map[string]any{"provider": "minio", "bucket": "b", "credentialsSecretRef": map[string]any{"name": "x", "namespace": "payments"}}},
		"cloud store without a credential":      {"storageLocation": map[string]any{"provider": "aws", "bucket": "b"}},
		"a customer encryption key":             {"encryption": map[string]any{"encryptionKeySecretRef": map[string]any{"name": "k"}}},
		"verification of every namespace":       {"verification": map[string]any{"enabled": true}},
		"restore into a backed-up namespace":    {"includedNamespaces": []any{"shop-dev"}, "verification": map[string]any{"enabled": true, "restoreNamespace": "shop-dev"}},
		"restore into a platform namespace":     {"includedNamespaces": []any{"shop-dev"}, "verification": map[string]any{"enabled": true, "restoreNamespace": "adhar-system"}},
		"slack without its webhook Secret":      {"notifications": map[string]any{"enabled": true, "channels": []any{map[string]any{"type": "slack", "config": map[string]any{"channel": "#ops"}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			if items, err := backupPolicyItems(t, backupPolicyXR(params), nil); err == nil {
				t.Errorf("composed %d objects; it must be refused", len(items))
			}
		})
	}
}

func TestBackupPolicyVerificationIsBounded(t *testing.T) {
	items := mustRenderBackupPolicy(t, backupPolicyExample(t), nil)
	cj := backupComposed(t, items, "verify-cronjob")
	if cj == nil {
		t.Fatal("verification.enabled composed no restore test")
	}
	containers, _ := dig(cj, "spec", "jobTemplate", "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("the restore test has %d containers", len(containers))
	}
	env := map[string]string{}
	for _, e := range containers[0].(map[string]any)["env"].([]any) {
		m := e.(map[string]any)
		env[m["name"].(string)], _ = m["value"].(string)
	}
	if env["TARGETS"] != "payments-restore-test-0 payments-restore-test-1 payments-restore-test-2" {
		t.Errorf("three included namespaces must restore into three namespaces of the policy's own, got %q", env["TARGETS"])
	}
	// An allowlist, not a denylist: anything else can claim a hostname, an
	// address, a volume, a credential or a cloud resource, or start work.
	allowed := map[string]bool{
		"configmaps": true, "serviceaccounts": true,
		"roles.rbac.authorization.k8s.io": true, "rolebindings.rbac.authorization.k8s.io": true,
		"deployments.apps": true, "statefulsets.apps": true, "cronjobs.batch": true,
	}
	var resources []string
	if err := json.Unmarshal([]byte(env["RESOURCES"]), &resources); err != nil || len(resources) == 0 {
		t.Fatalf("the restore test names no resources: %q", env["RESOURCES"])
	}
	for _, r := range resources {
		if !allowed[r] {
			t.Errorf("the restore test restores %s", r)
		}
	}
	mods := backupComposed(t, items, "verify-modifiers")
	data, _ := dig(mods, "data", "modifiers.yaml").(string)
	for _, want := range []string{`"deployments.apps"`, `"statefulsets.apps"`, `"/spec/replicas", "value": "0"`, `"cronjobs.batch"`, `"/spec/suspend", "value": "true"`} {
		if !strings.Contains(data, want) {
			t.Errorf("the restore test's resource modifiers lack %s; restored workloads would run", want)
		}
	}
	if sa := dig(cj, "spec", "jobTemplate", "spec", "template", "spec", "serviceAccountName"); sa != "adhar-backup-verify" {
		t.Errorf("the restore test runs as %v; only adhar-backup-verify is held to its own namespaces by the API server", sa)
	}
	for _, it := range items {
		m, _ := dig(it, "spec", "forProvider", "manifest").(map[string]any)
		switch k, _ := m["kind"].(string); k {
		case "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding", "ServiceAccount":
			t.Errorf("composes a %s: provider-kubernetes may not create ClusterRoles, and the restore test's identity ships with the velero package", k)
		}
	}
}

func TestBackupPolicyNotificationsAlertOnItsOwnSchedule(t *testing.T) {
	items := mustRenderBackupPolicy(t, backupPolicyExample(t), nil)
	rules := backupComposed(t, items, "notify-rules")
	groups, _ := dig(rules, "spec", "groups").([]any)
	if len(groups) != 1 {
		t.Fatalf("notifications composed %d rule groups", len(groups))
	}
	alerts := map[string]string{}
	for _, r := range groups[0].(map[string]any)["rules"].([]any) {
		m := r.(map[string]any)
		alerts[m["alert"].(string)] = m["expr"].(string)
		if dig(m, "labels", "backup_policy") != "payments-nightly" {
			t.Errorf("%s does not carry backup_policy=payments-nightly, which its route matches", m["alert"])
		}
	}
	for _, a := range []string{"BackupPolicyBackupFailed", "BackupPolicyBackupOverdue"} {
		if !strings.Contains(alerts[a], `schedule="payments-nightly"`) {
			t.Errorf("%s = %q; it must read this policy's schedule only", a, alerts[a])
		}
	}
	if _, ok := alerts["BackupPolicyVerificationFailed"]; !ok {
		t.Errorf("a policy with a restore test has no alert for it failing")
	}
	if _, ok := alerts["BackupPolicyBackupSucceeded"]; ok {
		t.Errorf("onSuccess: false composed a success alert")
	}
	am := backupComposed(t, items, "notify-routes")
	if got := dig(am, "spec", "route", "matchers"); !strings.Contains(toJSONString(got), `"value":"payments-nightly"`) {
		t.Errorf("the Alertmanager route matches %v, not this policy", got)
	}
	if got := dig(am, "spec", "receivers"); !strings.Contains(toJSONString(got), `"apiURL":{"key":"url","name":"payments-slack-webhook"}`) {
		t.Errorf("the Slack receiver does not read its URL from the named Secret: %v", got)
	}

	items = mustRenderBackupPolicy(t, backupPolicyXR(nil), nil)
	if backupComposed(t, items, "notify-rules") != nil || backupComposed(t, items, "verify-cronjob") != nil {
		t.Errorf("a policy without notifications or verification composed them")
	}
}

func TestBackupPolicyStatusReadsTheSchedulesOwnStatus(t *testing.T) {
	observed := func(resource string, status map[string]any) map[string]any {
		return map[string]any{resource: map[string]any{"Resource": map[string]any{
			"status": map[string]any{"atProvider": map[string]any{"manifest": map[string]any{"status": status}}},
		}}}
	}
	status := func(items []map[string]any) map[string]any {
		s, _ := items[len(items)-1]["status"].(map[string]any)
		return s
	}
	s := status(mustRenderBackupPolicy(t, backupPolicyXR(nil), observed("backup-schedule", map[string]any{"phase": "Enabled", "lastBackup": "2026-12-25T02:00:00Z"})))
	if s["phase"] != "Active" || s["lastBackupTime"] != "2026-12-25T02:00:00Z" || s["ready"] != true {
		t.Errorf("an enabled Schedule with a backup reads %v", s)
	}
	s = status(mustRenderBackupPolicy(t, backupPolicyXR(nil), observed("backup-storage-location", map[string]any{"phase": "Unavailable"})))
	if s["phase"] != "Failed" || s["ready"] != false {
		t.Errorf("an unavailable storage location reads %v", s)
	}
}

func toJSONString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// The restore test's script, run against a fake kubectl: the one thing it must
// never do is restore into, or delete, a namespace that is not its own.
func TestBackupPolicyRestoreTestNeverTouchesANamespaceItDoesNotOwn(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	items := mustRenderBackupPolicy(t, backupPolicyXR(map[string]any{
		"includedNamespaces": []any{"shop-dev"},
		"verification":       map[string]any{"enabled": true},
	}), nil)
	c, _ := dig(backupComposed(t, items, "verify-cronjob"), "spec", "jobTemplate", "spec", "template", "spec", "containers").([]any)
	container := c[0].(map[string]any)
	script := container["command"].([]any)[2].(string)
	baseEnv := []string{}
	for _, e := range container["env"].([]any) {
		m := e.(map[string]any)
		if m["name"] == "HOME" {
			continue
		}
		baseEnv = append(baseEnv, m["name"].(string)+"="+m["value"].(string))
	}

	run := func(t *testing.T, world string) (int, string) {
		t.Helper()
		dir := t.TempDir()
		log := filepath.Join(dir, "calls.log")
		fake := `#!/bin/bash
echo "$*" >> "$KUBECTL_LOG"
args="$*"
case "$args" in
  *"get backups.velero.io"*)
    if [ "$WORLD" = "no-backup" ]; then echo '{"items":[]}'; else
    echo '{"items":[{"metadata":{"name":"nightly-1"},"status":{"phase":"Completed","completionTimestamp":"2026-12-24T02:10:00Z"}},{"metadata":{"name":"nightly-2"},"status":{"phase":"PartiallyFailed","completionTimestamp":"2026-12-25T02:10:00Z"}}]}'; fi ;;
  *"get namespace nightly-verify -o name"*)
    if [ "$WORLD" = "foreign" ] || [ "$WORLD" = "leftover" ]; then exit 0; fi; exit 1 ;;
  *"get namespace nightly-verify -o jsonpath"*)
    [ "$WORLD" = "leftover" ] && printf nightly ;;
  *"create -f -"*)
    body=$(cat)
    case "$body" in
      *'"Restore"'*) printf '%s' "$body" > "$KUBECTL_DIR/restore.json" ;;
      *) printf '%s\n' "$body" >> "$KUBECTL_DIR/namespaces.json"; echo "namespace-manifest $body" >> "$KUBECTL_LOG" ;;
    esac ;;
  *"get restores.velero.io"*"jsonpath"*) printf Completed ;;
  *"get restores.velero.io"*"-o json"*) echo '{"status":{"phase":"Completed","progress":{"itemsRestored":4},"errors":0,"warnings":1}}' ;;
esac
exit 0
`
		if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(append([]string{}, baseEnv...),
			"PATH="+dir+":"+os.Getenv("PATH"), "KUBECTL_LOG="+log, "KUBECTL_DIR="+dir, "WORLD="+world, "HOME="+dir)
		out, _ := cmd.CombinedOutput()
		calls, _ := os.ReadFile(log)
		code := cmd.ProcessState.ExitCode()
		if world == "fresh" {
			restore, err := os.ReadFile(filepath.Join(dir, "restore.json"))
			if err != nil {
				t.Fatalf("no Restore was created: %s", out)
			}
			for _, want := range []string{`"backupName": "nightly-1"`, `"shop-dev": "nightly-verify"`, `"restorePVs": false`, `"existingResourcePolicy": "none"`, `"name": "nightly-backup-verify"`} {
				if !strings.Contains(string(restore), want) {
					t.Errorf("the Restore lacks %s:\n%s", want, restore)
				}
			}
		}
		return code, string(calls) + string(out)
	}

	t.Run("a namespace it does not own", func(t *testing.T) {
		code, calls := run(t, "foreign")
		if code != 2 {
			t.Errorf("exit %d, want 2", code)
		}
		if strings.Contains(calls, "delete namespace") || strings.Contains(calls, "create -f -") || strings.Contains(calls, "create namespace") {
			t.Errorf("it touched a namespace that is not its own:\n%s", calls)
		}
	})
	t.Run("no completed backup yet", func(t *testing.T) {
		if code, calls := run(t, "no-backup"); code != 1 || strings.Contains(calls, "create -f -") {
			t.Errorf("exit %d, want 1 before creating anything:\n%s", code, calls)
		}
	})
	t.Run("its own leftover from an earlier run", func(t *testing.T) {
		code, calls := run(t, "leftover")
		if code != 0 || !strings.Contains(calls, "delete namespace nightly-verify --wait=true") {
			t.Errorf("exit %d; its own leftover must be replaced:\n%s", code, calls)
		}
	})
	t.Run("a fresh run", func(t *testing.T) {
		code, calls := run(t, "fresh")
		if code != 0 {
			t.Errorf("exit %d:\n%s", code, calls)
		}
		// One request, label included: the admission policy refuses the
		// restore-test identity a namespace without it.
		if !regexp.MustCompile(`namespace-manifest .*"name":\s*"nightly-verify".*"adhar.io/backup-verify":\s*"nightly"`).MatchString(strings.ReplaceAll(calls, "\n", " ")) {
			t.Errorf("the restore namespace is not created with the policy's label:\n%s", calls)
		}
		if strings.Contains(calls, "label namespace") || strings.Contains(calls, "create namespace") {
			t.Errorf("the restore namespace is created first and labelled after, which the admission policy refuses:\n%s", calls)
		}
		if !strings.Contains(calls, "delete namespace nightly-verify --ignore-not-found --wait=false") {
			t.Errorf("the restore namespace is not removed afterwards:\n%s", calls)
		}
	})
}
