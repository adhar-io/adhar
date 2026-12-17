package adharplatform

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// Gitea 28 refuses a team body that carries both `units` and `units_map`:
//
//	{"message":"only one of units or units_map can be set"}   -> 400
//
// Until 1.27 both were accepted, and every team payload here sent both. After
// the bump to 28.4.0 (2026-12-17) the Organisation setup Job crash-looped on
// "gitea team create -> 400" right after "gitea org adhar exists", so no
// organisation — the platform's own included — ever finished provisioning.
// Both shapes were checked against a real 28.4.0: the old ones answer 400, a
// units_map-only body (and a units-only body with `permission`) answer 201.

// teamCreate matches one `POST $API/orgs/$ORG/teams -d '<json>'` in a script.
var teamCreate = regexp.MustCompile(`\$API/orgs/\$ORG/teams" -d '(\{[^']*\})'`)

func TestOrganisationTeamPayloadsSendOnlyUnitsMap(t *testing.T) {
	_, job := organisationSetupJob(t, renderOrganisation(t, nil))
	var script strings.Builder
	containers, _ := dig(job, "spec", "template", "spec", "containers").([]any)
	for _, c := range containers {
		for _, key := range []string{"command", "args"} {
			list, _ := c.(map[string]any)[key].([]any)
			for _, s := range list {
				script.WriteString(toString(s) + "\n")
			}
		}
	}

	want := map[string]map[string]string{
		"delivery": {"repo.code": "write"},
		"members":  {"repo.code": "read", "repo.issues": "read", "repo.pulls": "read"},
	}
	seen := map[string]bool{}
	for _, m := range teamCreate.FindAllStringSubmatch(script.String(), -1) {
		var body map[string]any
		if err := json.Unmarshal([]byte(m[1]), &body); err != nil {
			t.Fatalf("a team payload is not JSON (%v): %s", err, m[1])
		}
		name := toString(body["name"])
		seen[name] = true
		if _, both := body["units"]; both {
			t.Errorf("team %q sends `units` beside `units_map`; Gitea 28 answers 400 and the setup Job never finishes", name)
		}
		got := map[string]string{}
		um, _ := body["units_map"].(map[string]any)
		for k, v := range um {
			got[k] = toString(v)
		}
		if w, ok := want[name]; ok && !reflect.DeepEqual(got, w) {
			t.Errorf("team %q units_map = %v, want %v", name, got, w)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("the setup Job no longer creates team %q (or its payload changed shape and this test cannot read it)", name)
		}
	}
}

// Every other Gitea team payload the platform sends, in any file under
// platform/: no line naming units_map may have a `units` key beside it.
func TestNoGiteaTeamPayloadCarriesUnitsAndUnitsMap(t *testing.T) {
	// JSON / jq (`"units": [`, `units: (`) and the go-template dict form the
	// Team composition uses (`"units" (list ...)`).
	unitsKey := regexp.MustCompile(`(^|[^A-Za-z_])("?units"?\s*:\s*[\[(]|"units"\s+\(list\b)`)
	root := filepath.Join("..", "..")
	var offenders []string
	for _, dir := range []string{"stack", "controlplane", "controllers"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") {
				return err
			}
			switch filepath.Ext(path) {
			case ".yaml", ".yml", ".tmpl", ".sh", ".py", ".go", ".json":
			default:
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(b), "units_map") {
				return err
			}
			lines := strings.Split(string(b), "\n")
			for i, l := range lines {
				if !strings.Contains(l, "units_map") {
					continue
				}
				for j := max(0, i-3); j <= min(len(lines)-1, i+3); j++ {
					if unitsKey.MatchString(lines[j]) {
						offenders = append(offenders, fmt.Sprintf("%s:%d", path, j+1))
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(offenders) > 0 {
		t.Errorf("Gitea team payloads carry both units and units_map (Gitea 28 answers 400); send units_map only:\n  %s",
			strings.Join(offenders, "\n  "))
	}
}
