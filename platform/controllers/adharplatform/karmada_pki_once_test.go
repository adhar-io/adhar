package adharplatform

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestKarmadaPreInstallIssuesThePKIOnlyOnce: the Karmada chart's pre-install
// Job mints a NEW CA, serving certificate and kubeconfig on every run and
// server-side-applies them. Helm runs it once; Argo CD runs it as a PreSync hook
// on every sync. etcd loads its CA at start, so the first re-sync left every
// Karmada component holding certificates from a CA etcd does not trust: `tls:
// unknown certificate authority`, karmada-apiserver failing "error creating
// storage factory", and the aggregated apiserver, controller managers and
// scheduler crash-looping behind it (GCP, 2026-12-05, 160 restarts in 13 h).
//
// The hook must skip the apply when the PKI already exists, and the existence
// check must cover every Secret the chart's PKI files write — a Secret the check
// forgets would be re-issued (or never issued) on its own.
func TestKarmadaPreInstallIssuesThePKIOnlyOnce(t *testing.T) {
	install := readStackFile(t, "core/karmada/manifests/install.yaml")

	type object struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name    string   `json:"name"`
						Command []string `json:"command"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	var job, config *object
	for _, doc := range strings.Split(install, "\n---") {
		var o object
		if yaml.Unmarshal([]byte(doc), &o) != nil {
			continue
		}
		switch {
		case o.Kind == "Job" && o.Metadata.Name == "karmada-pre-install":
			job = &o
		case o.Kind == "ConfigMap" && o.Metadata.Name == "karmada-config":
			config = &o
		}
	}
	if job == nil || config == nil {
		t.Fatal("install.yaml lacks the karmada-pre-install Job or the karmada-config ConfigMap it applies")
	}

	// The Secrets the hook's apply writes: every Secret in karmada-config.
	secretName := regexp.MustCompile(`(?m)^kind:\s*Secret\s*$[\s\S]*?^\s+name:\s*(\S+)`)
	var pki []string
	for _, file := range config.Data {
		for _, doc := range strings.Split(file, "\n---") {
			if m := secretName.FindStringSubmatch(doc); m != nil {
				pki = append(pki, m[1])
			}
		}
	}
	if len(pki) == 0 {
		t.Fatal("karmada-config carries no Secret: the chart changed how it issues the PKI — re-check this hook")
	}

	if hook := job.Metadata.Annotations["argocd.argoproj.io/hook"]; hook != "PreSync" && hook != "Sync" {
		return // not re-run on every sync: nothing to guard
	}
	var script string
	for _, c := range job.Spec.Template.Spec.Containers {
		script += strings.Join(c.Command, " ")
	}
	apply := strings.Index(script, "kubectl apply")
	if apply < 0 {
		t.Fatal("karmada-pre-install no longer applies /opt/configs: re-check how the chart issues its PKI")
	}
	guard := regexp.MustCompile(`if kubectl get secret ([^>]*?)>/dev/null 2>&1; then\s+echo [^\n]*\n\s*exit 0\s+fi`).FindStringSubmatchIndex(script)
	if guard == nil || guard[0] > apply {
		t.Fatalf("karmada-pre-install (an Argo CD %s hook) applies a freshly minted CA on every sync with no check that the PKI exists; etcd keeps the CA it started with and every Karmada component then fails TLS against it",
			job.Metadata.Annotations["argocd.argoproj.io/hook"])
	}
	checked := script[guard[2]:guard[3]]
	for _, s := range pki {
		if !regexp.MustCompile(`\b` + regexp.QuoteMeta(s) + `\b`).MatchString(checked) {
			t.Errorf("the pre-install guard does not check Secret %s, which the hook's apply writes", s)
		}
	}

	gen := readStackFile(t, "core/karmada/generate-manifests.sh")
	if !strings.Contains(gen, "karmada-pre-install") || !strings.Contains(gen, "exit 0") {
		t.Error("generate-manifests.sh does not add the pre-install guard: the next regeneration drops it")
	}
}
