package adharplatform

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// An Issuer must be in an EARLIER sync wave than every Certificate that names it.
//
// On a fresh cluster every package syncs at once, so a package's first Issuer can
// reach the API server before cert-manager's webhook answers: the apply fails with
// `failed calling webhook "webhook.cert-manager.io" … connection refused`. If the
// Certificate naming that Issuer is in the SAME wave it is applied anyway and waits
// for health, and Argo CD checks for running tasks BEFORE failed ones — so the
// operation waits on a Certificate that can never be issued, the failed Issuer is
// never re-applied, and the retry policy never fires. adhar-tenant-quotas sat at
// `waiting for healthy state of cert-manager.io/Certificate/adhar-webhook-ca` for
// 90 minutes on DOKS (2026-12-10). With the Issuer a wave ahead, its failure fails
// that wave alone and the retry re-applies it once the webhook is up.
func TestEveryIssuerSyncsBeforeTheCertificatesThatNameIt(t *testing.T) {
	const waveKey = "argocd.argoproj.io/sync-wave"
	root := filepath.Join(stackRoot(t), "packages")

	type ref struct {
		file string
		wave int
	}
	// package directory → issuer key (kind/name) → declaration
	issuers := map[string]map[string]ref{}
	type cert struct {
		file, name, issuer string
		wave               int
	}
	certs := map[string][]cert{}

	packageOf := func(path string) string {
		r, _ := filepath.Rel(root, path)
		parts := strings.Split(filepath.ToSlash(r), "/")
		if len(parts) < 2 {
			return r
		}
		return parts[0] + "/" + parts[1]
	}

	for _, path := range stackPackageManifests(t) {
		pkg := packageOf(path)
		for _, doc := range yamlDocs(t, path) {
			api, _ := doc["apiVersion"].(string)
			if !strings.HasPrefix(api, "cert-manager.io/") {
				continue
			}
			kind, _ := doc["kind"].(string)
			name, _ := metaName(doc).(string)
			wave, _ := syncWave(doc, waveKey)
			switch kind {
			case "Issuer", "ClusterIssuer":
				if issuers[pkg] == nil {
					issuers[pkg] = map[string]ref{}
				}
				issuers[pkg][kind+"/"+name] = ref{file: rel(t, path), wave: wave}
			case "Certificate":
				spec, _ := doc["spec"].(map[string]any)
				ir, _ := spec["issuerRef"].(map[string]any)
				iname, _ := ir["name"].(string)
				ikind, _ := ir["kind"].(string)
				if ikind == "" {
					ikind = "Issuer"
				}
				certs[pkg] = append(certs[pkg], cert{file: rel(t, path), name: name, issuer: ikind + "/" + iname, wave: wave})
			}
		}
	}

	checked := 0
	pkgs := make([]string, 0, len(certs))
	for p := range certs {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)
	for _, pkg := range pkgs {
		for _, c := range certs[pkg] {
			is, ok := issuers[pkg][c.issuer]
			if !ok {
				continue // an Issuer from another package (or a ClusterIssuer the platform ships elsewhere)
			}
			checked++
			if is.wave >= c.wave {
				t.Errorf("%s: Certificate %q (wave %d) names %s (%s, wave %d) — put the Issuer in an earlier wave, or a failed Issuer apply wedges the sync on a Certificate that can never be issued",
					c.file, c.name, c.wave, c.issuer, is.file, is.wave)
			}
		}
	}
	if checked < 5 {
		t.Fatalf("checked only %d Certificate→Issuer pairs; the stack walk is not seeing the packages that ship their own CA", checked)
	}
}
