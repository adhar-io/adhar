package adharplatform

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// An application's Tolgee keys sit in Secrets named after the application, and
// adhar-system is shared by every organisation. So two organisations' applications
// called alike wrote one Secret, and app-ci could not sync translations for a tenant
// at all. The names now carry the organisation (2026-12-19).

// localisationEnv is the provisioning Job's environment for an application of org,
// in the Application composition f.
func localisationEnv(t *testing.T, f, org string) map[string]string {
	t.Helper()
	return envOf(firstContainer(t, provisioningJob(t, renderLocalisationFor(t, f, tolgeeParams, []string{"dev"}, f == "argocd-multienv.yaml", org))))
}

func TestAnApplicationsTranslationKeysAreItsOrganisationsAlone(t *testing.T) {
	const f = "argocd-multienv.yaml" // the step is identical in the other two
	for org, want := range map[string][2]string{
		"adhar": {"shopfront-tolgee-ci", "shopfront-tolgee"}, // what is already on every platform
		"acme":  {"acme.shopfront-tolgee-ci", "acme.shopfront-tolgee"},
	} {
		env := localisationEnv(t, f, org)
		if env["CI_SECRET"] != want[0] || env["SYS_RT_SECRET"] != want[1] {
			t.Errorf("%s: Secrets %q and %q, want %q and %q", org, env["CI_SECRET"], env["SYS_RT_SECRET"], want[0], want[1])
		}

		// The Secret the pipeline of that organisation opens is the one written here.
		prefix := ""
		if org != "adhar" {
			for _, raw := range sgList(tenantRunSpec(t)["params"]) {
				if sgDig(raw, "name") == "tolgee-secret-prefix" {
					prefix = strings.ReplaceAll(fmt.Sprint(sgDig(raw, "value")), "$(tt.params.organisation)", org)
				}
			}
		} else {
			for _, raw := range sgList(sgDig(findDoc(t, docsOf(t, appCIManifest), "Pipeline", "app-ci"), "spec", "params")) {
				if sgDig(raw, "name") == "tolgee-secret-prefix" {
					prefix = fmt.Sprint(sgDig(raw, "default"))
				}
			}
		}
		localise := pipelineTasks(t, findDoc(t, docsOf(t, appCIManifest), "Pipeline", "app-ci"), "tasks")["localise"]
		opened := strings.NewReplacer("$(params.tolgee-secret-prefix)", prefix, "$(params.repo-name)", "shopfront").Replace(taskParams(localise)["secret"])
		if opened != env["CI_SECRET"] {
			t.Errorf("%s: app-ci reads Secret %q, the Application writes %q", org, opened, env["CI_SECRET"])
		}
		if strings.Contains(mustJSON(localise["when"]), "params.organisation") {
			t.Error("localise is gated on the organisation again: a tenant's translations never reach Tolgee")
		}
	}
	// A dot cannot be in an organisation's name, so `a.b` is org a's app b only.
	if !strings.Contains(readConfigurationFile(t, "xrd", "organisation.xrd.yaml"), `pattern: '^[a-z]([-a-z0-9]*[a-z0-9])?$'`) {
		t.Error("the Organisation XRD no longer confines names to [a-z0-9-]; a dot would make two Secrets one")
	}
}

// Tolgee wants 3-60 characters with a letter; an organisation may be called `ab`.
func TestEveryOrganisationGetsATolgeeOrganisationOfItsOwn(t *testing.T) {
	seen := map[string]string{}
	for _, org := range []string{"a", "ab", "abc", "a-org", "ab-org", "org-12", "acme", strings.Repeat("a", 40)} {
		slug := localisationEnv(t, "argocd-multienv.yaml", org)["ORG"]
		if len(slug) < 3 || len(slug) > 60 || strings.Trim(slug, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			t.Errorf("%s: Tolgee refuses the slug %q", org, slug)
		}
		if was := seen[slug]; was != "" {
			t.Errorf("organisations %s and %s share the Tolgee organisation %q", was, org, slug)
		}
		seen[slug] = org
	}
}

// A change of Secret names must run the Job again on an application that has one.
func TestMovingATranslationSecretRunsTheProvisionerAgain(t *testing.T) {
	src := compositionStepTemplate(t, "argocd-multienv.yaml", "localisation")
	if !strings.Contains(src, `"ciSecret" $ciSecret`) {
		t.Error("the Job's hash does not cover the Secret's name: an application provisioned before the rename never gets <org>.<app>-tolgee-ci")
	}
}

func TestATenantsLocaliseReachesOnlyTolgee(t *testing.T) {
	p := findDoc(t, docsOf(t, tenantsManifest), "CiliumNetworkPolicy", "app-ci-tenant-localise")
	want := map[string]any{"adhar.io/app-ci": "tenant", "tekton.dev/pipelineTask": "localise"}
	if got := sgDig(p, "spec", "endpointSelector", "matchLabels"); !reflect.DeepEqual(got, any(want)) {
		t.Errorf("it selects %v, want %v", got, want)
	}
	services := []string{}
	for _, raw := range sgList(sgDig(p, "spec", "egress")) {
		for _, e := range sgList(sgDig(raw, "toEndpoints")) {
			m := sgDig(e, "matchLabels").(map[string]any)
			services = append(services, fmt.Sprint(m["k8s:io.kubernetes.pod.namespace"], "/", m["k8s-app"], m["app.kubernetes.io/name"], " ", sgDig(raw, "toPorts", 0, "ports", 0, "port")))
		}
		if sgDig(raw, "toEntities") != nil {
			t.Errorf("it opens %v", sgDig(raw, "toEntities"))
		}
		for _, c := range sgList(sgDig(raw, "toCIDRSet")) {
			if x := strList(sgDig(c, "except")); !sgHas(x, "169.254.0.0/16") || !sgHas(x, "10.0.0.0/8") {
				t.Errorf("the internet rule leaves %v reachable", c)
			}
		}
	}
	if want := []string{"kube-system/kube-dns<nil> 53", "adhar-system/<nil>tolgee 8080"}; !reflect.DeepEqual(services, want) {
		t.Errorf("it opens %v, want %v", services, want)
	}
	// Tolgee's pod is the one that selector names, on that port.
	d := docNamed(tolgeeDocs(t, "install.yaml"), "Deployment", "tolgee")
	if d == nil || sgDig(d, "spec", "template", "metadata", "labels", "app.kubernetes.io/name") != "tolgee" {
		t.Error("the tolgee Deployment's pods do not carry app.kubernetes.io/name: tolgee")
	} else if b := mustJSON(sgDig(d, "spec", "template", "spec")); !strings.Contains(b, `"containerPort":8080`) {
		t.Error("tolgee does not listen on 8080")
	}
}
