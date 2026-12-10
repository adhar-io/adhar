package adharplatform

import (
	"encoding/json"
	"strings"
	"testing"
)

// Every application dashboard marks that application's game days (design 0026
// §8.8). The console's recorder writes one Grafana annotation per run window and
// per fault, tagged `gameday` plus the application (recorder.ts annotationsFor),
// into Grafana's own annotation store — so the query is Grafana's built-in
// datasource filtering by BOTH tags: `gameday` alone would mark every game day
// on every application's dashboard, the app tag alone anything else tagged so.
func TestEveryAppDashboardMarksItsGameDays(t *testing.T) {
	for _, kind := range dashboardTypes {
		t.Run(kind, func(t *testing.T) {
			body, _ := dashboardOfType(t, kind)
			var d struct {
				Annotations struct {
					List []struct {
						Name       string `json:"name"`
						Enable     bool   `json:"enable"`
						Datasource struct {
							Type string `json:"type"`
						} `json:"datasource"`
						Target struct {
							Type     string   `json:"type"`
							Tags     []string `json:"tags"`
							MatchAny bool     `json:"matchAny"`
						} `json:"target"`
					} `json:"list"`
				} `json:"annotations"`
			}
			if err := json.Unmarshal([]byte(body), &d); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, a := range d.Annotations.List {
				if a.Target.Type != "tags" || !containsString(a.Target.Tags, "gameday") {
					continue
				}
				found = true
				if a.Datasource.Type != "grafana" || !a.Enable {
					t.Errorf("the game-day annotation %q reads %q (enabled %v); the recorder writes Grafana's own store", a.Name, a.Datasource.Type, a.Enable)
				}
				if strings.Join(a.Target.Tags, ",") != "gameday,cart" || a.Target.MatchAny {
					t.Errorf("the game-day annotation matches tags %v (matchAny %v); want gameday AND the application (cart), both required",
						a.Target.Tags, a.Target.MatchAny)
				}
			}
			if !found {
				t.Error("no annotation query on tag gameday: the application's game days are invisible on its own dashboard")
			}
		})
	}
}
