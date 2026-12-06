package adharplatform

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// The console's Adhar Resources pages (sidebar categories, catalog cards,
// notification links) are curated in packages/shell-ui/src/xr-sections.ts of
// the adhar-console repo: label, category and description per XRD. A kind it
// does not name is still listed — under a category derived from the XRD's
// `names.categories` and a label made from its plural — so a missing entry is
// not invisible, just badly presented, and the Model XRD (2026-12-05) sat in
// exactly that state. This fails here, where the XRD is added, rather than
// waiting for someone to notice the page.
var tsXRSectionPluralRe = regexp.MustCompile(`plural:\s*'([a-z]+)'`)

// consoleXRSectionsFile locates xr-sections.ts in a checkout of the console
// repo: $ADHAR_CONSOLE_DIR, else the workspace layout the two repos are
// developed in (as consoleEventsDir does). Absent, the check is skipped.
func consoleXRSectionsFile() string {
	candidates := []string{}
	if d := os.Getenv("ADHAR_CONSOLE_DIR"); d != "" {
		candidates = append(candidates, d)
	}
	candidates = append(candidates, "../../../../../Anication/AdharWS/adhar-console")
	for _, c := range candidates {
		f := filepath.Join(c, "packages/shell-ui/src/xr-sections.ts")
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}

func TestConsoleHasAResourcePageForEveryXRD(t *testing.T) {
	file := consoleXRSectionsFile()
	if file == "" {
		t.Skip("adhar-console checkout not found; set ADHAR_CONSOLE_DIR to cross-check the console's Adhar Resources pages")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	curated := map[string]bool{}
	for _, m := range tsXRSectionPluralRe.FindAllStringSubmatch(string(b), -1) {
		curated[m[1]] = true
	}
	if len(curated) == 0 {
		t.Fatalf("parsed no `plural: '...'` entries from %s — the XR_SECTIONS literal shape changed; update the regexp", file)
	}
	for _, p := range xrdPlurals(t) {
		if !curated[p] {
			t.Errorf("XRD %s.platform.adhar.io has no entry in the console's XR_SECTIONS (%s) — give it a label, category and description there", p, file)
		}
	}
	defined := map[string]bool{}
	for _, p := range xrdPlurals(t) {
		defined[p] = true
	}
	for p := range curated {
		if !defined[p] {
			t.Errorf("the console's XR_SECTIONS has a page for %s.platform.adhar.io, which no XRD defines", p)
		}
	}
}
