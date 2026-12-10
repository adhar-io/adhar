package adharplatform

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"
)

// The T6-12 drill (AWS compute, 2026-12-10) restored temporal-db to a point in
// time by hand: the Database XR paused, the Cluster re-created with
// bootstrap.recovery and a new archive serverName. Unpaused, this composition
// re-applied bootstrap.initdb beside the recovery, CNPG's webhook refused "Only
// one bootstrap method can be specified at a time", and the XR stayed
// Synced=False for good (the Temporal Application read Degraded). A restore is
// now a parameter of the Database itself.

const localCNPGComposition = "compositions/database/local-cnpg.yaml"

// renderLocalCNPG runs the composition's go-templating step for a Database with
// the given parameters (YAML, indented under spec.parameters) and returns the
// rendered Cluster, or the render error.
func renderLocalCNPG(t *testing.T, params string) (map[string]any, error) {
	t.Helper()
	var comp struct {
		Spec struct {
			Pipeline []struct {
				FunctionRef struct {
					Name string `json:"name"`
				} `json:"functionRef"`
				Input struct {
					Inline struct {
						Template string `json:"template"`
					} `json:"inline"`
				} `json:"input"`
			} `json:"pipeline"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(readConfigurationFile(t, localCNPGComposition)), &comp); err != nil {
		t.Fatalf("%s does not parse: %v", localCNPGComposition, err)
	}
	src := ""
	for _, s := range comp.Spec.Pipeline {
		if s.FunctionRef.Name == "function-go-templating" {
			src = s.Input.Inline.Template
		}
	}
	if src == "" {
		t.Fatalf("%s has no function-go-templating step", localCNPGComposition)
	}
	funcs := template.FuncMap{"getExtraResources": func(map[string]any, string) []any { return nil }}
	tpl, err := template.New("db").Funcs(sprig.TxtFuncMap()).Funcs(funcs).Parse(src)
	if err != nil {
		t.Fatalf("the template does not parse: %v", err)
	}
	var xr map[string]any
	if err := yaml.Unmarshal([]byte("apiVersion: platform.adhar.io/v1alpha1\nkind: Database\nmetadata: {name: temporal-db, namespace: adhar-system}\nspec:\n  parameters:\n"+params), &xr); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"observed": map[string]any{"composite": map[string]any{"resource": xr}}})
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	var out bytes.Buffer
	if err := tpl.Execute(&out, in); err != nil {
		return nil, err
	}
	for _, d := range strings.Split(out.String(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("a rendered document is not YAML: %v\n%s", err, d)
		}
		if m["kind"] == "Cluster" {
			return m, nil
		}
	}
	t.Fatal("the composition rendered no Cluster")
	return nil, nil
}

func TestADatabaseRestoreBootstrapsFromItsOwnArchive(t *testing.T) {
	c, err := renderLocalCNPG(t, `    databaseName: temporal
    restore: {targetTime: "2026-12-10T12:49:11Z", serverName: temporal-db-r1}
`)
	if err != nil {
		t.Fatal(err)
	}
	boot, _ := dig(c, "spec", "bootstrap").(map[string]any)
	if _, both := boot["initdb"]; both {
		t.Fatal("a restore still renders bootstrap.initdb: CNPG refuses two bootstrap methods and the XR stays Synced=False")
	}
	if dig(c, "spec", "bootstrap", "recovery", "source") != "origin" {
		t.Fatalf("bootstrap.recovery does not read the origin archive: %v", boot)
	}
	if dig(c, "spec", "bootstrap", "recovery", "recoveryTarget", "targetTime") != "2026-12-10T12:49:11Z" {
		t.Errorf("the restore point is not the requested one: %v", boot)
	}
	if dig(c, "spec", "bootstrap", "recovery", "database") != "temporal" {
		t.Errorf("recovery does not name the database: %v", boot)
	}
	ext, _ := dig(c, "spec", "externalClusters").([]any)
	if len(ext) != 1 {
		t.Fatalf("want one external cluster `origin`, got %v", ext)
	}
	origin, _ := ext[0].(map[string]any)
	if origin["name"] != "origin" ||
		dig(origin, "barmanObjectStore", "serverName") != "temporal-db" ||
		dig(origin, "barmanObjectStore", "destinationPath") != dig(c, "spec", "backup", "barmanObjectStore", "destinationPath") {
		t.Errorf("origin must be the database's own archive (same path, the original serverName): %v", origin)
	}
	if dig(origin, "barmanObjectStore", "s3Credentials", "accessKeyId", "name") != "root-creds" {
		t.Errorf("origin does not carry the object-store credential: %v", origin)
	}
	if got := dig(c, "spec", "backup", "barmanObjectStore", "serverName"); got != "temporal-db-r1" {
		t.Errorf("the restored timeline archives to %v; CNPG refuses the original, non-empty path", got)
	}
}

func TestASecondRestoreReadsTheFirstRestoresArchive(t *testing.T) {
	c, err := renderLocalCNPG(t, `    restore: {fromServerName: temporal-db-r1, serverName: temporal-db-r2}
`)
	if err != nil {
		t.Fatal(err)
	}
	ext, _ := dig(c, "spec", "externalClusters").([]any)
	if len(ext) != 1 || dig(ext[0].(map[string]any), "barmanObjectStore", "serverName") != "temporal-db-r1" {
		t.Errorf("fromServerName is not the archive recovered from: %v", ext)
	}
	if _, set := dig(c, "spec", "bootstrap", "recovery").(map[string]any)["recoveryTarget"]; set {
		t.Error("no targetTime must recover to the end of the WAL, not to an empty target")
	}
}

func TestADatabaseWithoutARestoreIsUnchanged(t *testing.T) {
	c, err := renderLocalCNPG(t, "    databaseName: temporal\n")
	if err != nil {
		t.Fatal(err)
	}
	if dig(c, "spec", "bootstrap", "initdb", "database") != "temporal" {
		t.Errorf("an ordinary database lost its initdb: %v", dig(c, "spec", "bootstrap"))
	}
	if _, set := dig(c, "spec", "bootstrap").(map[string]any)["recovery"]; set {
		t.Error("an ordinary database renders a recovery")
	}
	if _, set := c["spec"].(map[string]any)["externalClusters"]; set {
		t.Error("an ordinary database renders externalClusters")
	}
	if _, set := dig(c, "spec", "backup", "barmanObjectStore").(map[string]any)["serverName"]; set {
		t.Error("an ordinary database names a serverName: its archive path would move")
	}
}

func TestARestoreThatWouldArchiveIntoItsSourceIsRefused(t *testing.T) {
	for name, params := range map[string]string{
		"same as the default source": "    restore: {serverName: temporal-db}\n",
		"same as an explicit source": "    restore: {fromServerName: temporal-db-r1, serverName: temporal-db-r1}\n",
		"no object store":            "    enableBackup: false\n    restore: {serverName: temporal-db-r1}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := renderLocalCNPG(t, params); err == nil {
				t.Fatal("the composition rendered a restore CNPG cannot run")
			}
		})
	}
}

func TestTheDatabaseXRDDefinesTheRestore(t *testing.T) {
	x := readConfigurationFile(t, "xrd/database.xrd.yaml")
	i := strings.Index(x, "\n                    restore:\n")
	if i < 0 {
		t.Fatal("the Database XRD has no `restore` parameter: the XRD is strict, so a request using it is rejected")
	}
	block := x[i:]
	if j := strings.Index(block, "\n                    postInitSQL:"); j > 0 {
		block = block[:j]
	}
	for _, f := range []string{"targetTime:", "fromServerName:", "serverName:", "required: [serverName]"} {
		if !strings.Contains(block, f) {
			t.Errorf("restore does not define %s", f)
		}
	}
}

// A small database's shared buffers follow its memory limit (2026-12-10): at
// CNPG's fixed 128MB a 256Mi database (the batch template's size) was
// OOM-killed under a six-million-row run on AWS compute.
func TestASmallDatabaseSizesItsSharedBuffersToItsLimit(t *testing.T) {
	sb := func(params string) any {
		t.Helper()
		c, err := renderLocalCNPG(t, params)
		if err != nil {
			t.Fatal(err)
		}
		return dig(c, "spec", "postgresql", "parameters", "shared_buffers")
	}
	if got := sb("    resources: {memoryLimit: 256Mi}\n"); got != "64MB" {
		t.Errorf("a 256Mi database has shared_buffers %v, want 64MB (a quarter of the limit)", got)
	}
	if got := sb("    resources: {memoryLimit: 511Mi}\n"); got != "127MB" {
		t.Errorf("a 511Mi database has shared_buffers %v, want 127MB", got)
	}
	// At 512Mi and above CNPG's default already is a quarter or less: every
	// platform database (512Mi–1536Mi) renders as before and is not restarted.
	for _, l := range []string{"512Mi", "768Mi", "1Gi", ""} {
		if got := sb("    resources: {memoryLimit: \"" + l + "\"}\n"); got != nil {
			t.Errorf("a %q database got shared_buffers %v; it must keep CNPG's default", l, got)
		}
	}
	// The team's own setting wins, and its other parameters are kept.
	c, err := renderLocalCNPG(t, "    resources: {memoryLimit: 256Mi}\n    postgresqlParameters: {shared_buffers: 32MB, max_connections: \"40\"}\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := dig(c, "spec", "postgresql", "parameters", "shared_buffers"); got != "32MB" {
		t.Errorf("the team's shared_buffers was overridden: %v", got)
	}
	if got := dig(c, "spec", "postgresql", "parameters", "max_connections"); got != "40" {
		t.Errorf("the team's other parameters were dropped: %v", got)
	}
}
