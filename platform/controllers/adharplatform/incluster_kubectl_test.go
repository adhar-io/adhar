package adharplatform

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// kubectlClientConfigFlag matches the kubectl flags that build a client
// configuration of their own. kubectl (client-go's DeferredLoadingClientConfig)
// falls back to the pod's service account ONLY while the merged configuration
// equals the empty default; one of these flags makes it differ, so kubectl then
// uses that configuration, whose server is http://localhost:8080. In a pod with
// a perfectly good service-account token every call fails with
// `The connection to the server localhost:8080 was refused`.
//
// Reproduced in docker.io/alpine/k8s:1.31.0 with a service-account token and
// KUBERNETES_SERVICE_HOST set: `kubectl get cm` dials the in-cluster address,
// `kubectl --request-timeout=2s get cm` dials localhost:8080.
var kubectlClientConfigFlag = regexp.MustCompile(
	`--(request-timeout|insecure-skip-tls-verify|tls-server-name|certificate-authority|client-certificate|client-key|token|username|password|disable-compression)\b`)

// A kubectl call that names its cluster explicitly does not need the fallback.
var kubectlExplicitConfig = regexp.MustCompile(`--(server|kubeconfig)\b|\bKUBECONFIG=`)

// kubectlLogicalLines joins shell continuations so a flag on the next line of
// a `kubectl … \` call is seen with it, and drops comments.
func kubectlLogicalLines(src string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasSuffix(trimmed, `\`) {
			cur.WriteString(strings.TrimSuffix(trimmed, `\`) + " ")
			continue
		}
		cur.WriteString(trimmed)
		out = append(out, cur.String())
		cur.Reset()
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// GCP, 2026-12-05: app-ci-catchup ran `kubectl -n adhar-system
// --request-timeout=30s …`, so every run of it in every cluster failed on
// localhost:8080 before reading anything, while every offline test passed
// (their stub kubectl ignored the flag). Nothing that runs IN a pod may pass
// kubectl a client-config flag without also naming the server; bound a call
// with the caller's own timeout instead.
func TestNoInClusterKubectlCallDisablesTheServiceAccountFallback(t *testing.T) {
	roots := []string{
		filepath.Join(stackRoot(t), "packages"),
		filepath.Join(stackRoot(t), "..", "controlplane", "configuration"),
	}
	exts := map[string]bool{".yaml": true, ".yml": true, ".tmpl": true, ".sh": true, ".py": true, ".k": true}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !exts[filepath.Ext(path)] {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, l := range kubectlLogicalLines(string(b)) {
				if !strings.Contains(l, "kubectl") || kubectlExplicitConfig.MatchString(l) {
					continue
				}
				if f := kubectlClientConfigFlag.FindString(l); f != "" {
					rel, _ := filepath.Rel(stackRoot(t), path)
					t.Errorf("%s: kubectl %s in a pod makes kubectl ignore the service account and dial localhost:8080 — bound the call another way (e.g. a subprocess timeout):\n  %s", rel, f, l)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
