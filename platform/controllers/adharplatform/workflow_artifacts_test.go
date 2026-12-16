package adharplatform

// W5 (docs/design/0026 §14, D-12): a team's workflow artifacts go to its
// environment's own bucket, `<org>.<namespace>.workflows`, as the ORGANISATION's
// RustFS identity `org-<org>` (policy: buckets `<org>.*` only), served into the
// namespace by the organisation's own store `tenant-<org>`. The store's root
// credential (`root-creds`) must never be what a team namespace's repository
// names, and nothing may name another organisation.

import (
	"fmt"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const workflowArtifactCreds = "adhar-workflow-artifacts"

// composedXR returns the directly composed (not Object-wrapped) resource of kind.
func composedXR(docs []map[string]any, kind string) map[string]any {
	for _, d := range docs {
		if d["kind"] == kind && d["apiVersion"] == "platform.adhar.io/v1alpha1" && d["metadata"] != nil && d["spec"] != nil {
			return d
		}
	}
	return nil
}

// artifactRepo is the env namespace's default artifact repository, parsed.
func artifactRepo(t *testing.T, cm map[string]any) map[string]any {
	t.Helper()
	key := argoStr(dig(cm, "metadata", "annotations", "workflows.argoproj.io/default-artifact-repository"))
	raw := argoStr(dig(cm, "data", key))
	if key == "" || raw == "" {
		t.Fatalf("artifact-repositories names default key %q, which it does not hold: %v", key, cm["data"])
	}
	var repo map[string]any
	if err := yaml.Unmarshal([]byte(raw), &repo); err != nil {
		t.Fatalf("artifact-repositories[%s] is not YAML: %v", key, err)
	}
	return repo
}

func TestEnvironmentArtifactsUseTheOrganisationsOwnBucketAndCredential(t *testing.T) {
	// Without the engine there is nothing to store artifacts for.
	if docs := renderGoTemplate(t, workflowEnvRequest("dev", nil, false), "compositions", "env", "local.yaml"); composedManifest(docs, "ConfigMap", "artifact-repositories") != nil || composedXR(docs, "Bucket") != nil {
		t.Error("an environment without Argo Workflows composes an artifact repository")
	}

	for _, tc := range []struct{ org, ns, xrns, tier string }{
		{"acme", "shop-dev", "team-payments", "dev"},
		{"globex", "shop-prod", "team-payments", "prod"},
		{"adhar", "adhar-dev", "adhar-system", "dev"}, // the platform organisation's own environments
	} {
		t.Run(tc.org+"/"+tc.ns, func(t *testing.T) {
			req := workflowEnvRequest(tc.tier, map[string]any{"organisation": tc.org, "name": tc.ns}, true)
			dig(req, "observed", "composite", "resource", "metadata").(map[string]any)["namespace"] = tc.xrns
			docs := renderGoTemplate(t, req, "compositions", "env", "local.yaml")
			wantBucket := tc.org + "." + tc.ns + ".workflows"

			bucket := composedXR(docs, "Bucket")
			if bucket == nil {
				t.Fatal("no Bucket composed for the environment's artifacts")
			}
			if got := argoStr(dig(bucket, "spec", "parameters", "bucketName")); got != wantBucket {
				t.Errorf("Bucket bucketName = %q; want %q (the organisation's identity reaches only %s.*)", got, wantBucket, tc.org)
			}
			if dig(bucket, "metadata", "namespace") != tc.xrns {
				t.Errorf("Bucket in namespace %v; a composed XR lives beside its Environment (%s)", dig(bucket, "metadata", "namespace"), tc.xrns)
			}
			if argoStr(dig(bucket, "spec", "parameters", "organisation")) != tc.org {
				t.Errorf("Bucket organisation = %v; want %s", dig(bucket, "spec", "parameters", "organisation"), tc.org)
			}
			if argoNum(dig(bucket, "spec", "parameters", "quotaGB")) <= 0 || argoNum(dig(bucket, "spec", "parameters", "expireAfterDays")) <= 0 {
				t.Errorf("Bucket parameters %v: artifacts need a quota and an expiry, or one environment fills the whole store", dig(bucket, "spec", "parameters"))
			}
			if dig(bucket, "metadata", "annotations", "gotemplating.fn.crossplane.io/ready") != "True" {
				t.Error("the artifact Bucket holds the Environment's readiness; a slow object store must not hold a namespace")
			}

			es := composedManifest(docs, "ExternalSecret", workflowArtifactCreds)
			if es == nil {
				t.Fatalf("no ExternalSecret %s in %s", workflowArtifactCreds, tc.ns)
			}
			if dig(es, "metadata", "namespace") != tc.ns || dig(es, "spec", "target", "name") != workflowArtifactCreds {
				t.Errorf("ExternalSecret %s/%v -> %v; want it in %s, writing %s", dig(es, "metadata", "namespace"), dig(es, "metadata", "name"), dig(es, "spec", "target", "name"), tc.ns, workflowArtifactCreds)
			}
			if got := mustJSON(dig(es, "spec", "secretStoreRef")); got != fmt.Sprintf(`{"kind":"ClusterSecretStore","name":"tenant-%s"}`, tc.org) {
				t.Errorf("ExternalSecret store %s; want the organisation's own ClusterSecretStore tenant-%s", got, tc.org)
			}
			props := map[string]string{}
			for _, d := range asList(dig(es, "spec", "data")) {
				dm, _ := d.(map[string]any)
				if k := argoStr(dig(dm, "remoteRef", "key")); k != "tenant-"+tc.org+"-delivery" {
					t.Errorf("ExternalSecret reads %q; want only the organisation's credential Secret tenant-%s-delivery", k, tc.org)
				}
				props[argoStr(dm["secretKey"])] = argoStr(dig(dm, "remoteRef", "property"))
			}
			if props["accessKey"] != "s3AccessKey" || props["secretKey"] != "s3SecretKey" {
				t.Errorf("ExternalSecret maps %v; want accessKey<-s3AccessKey, secretKey<-s3SecretKey (the org-%s RustFS user)", props, tc.org)
			}

			cm := composedManifest(docs, "ConfigMap", "artifact-repositories")
			if cm == nil {
				t.Fatalf("no ConfigMap artifact-repositories in %s", tc.ns)
			}
			if dig(cm, "metadata", "namespace") != tc.ns {
				t.Errorf("artifact-repositories in %v; want the environment namespace %s", dig(cm, "metadata", "namespace"), tc.ns)
			}
			s3, _ := artifactRepo(t, cm)["s3"].(map[string]any)
			if s3 == nil {
				t.Fatal("the default artifact repository is not S3")
			}
			if s3["bucket"] != wantBucket {
				t.Errorf("repository bucket %v; want %s", s3["bucket"], wantBucket)
			}
			for _, ref := range []string{"accessKeySecret", "secretKeySecret"} {
				if dig(s3, ref, "name") != workflowArtifactCreds {
					t.Errorf("repository %s = %v; want the organisation's keys in Secret %s", ref, dig(s3, ref, "name"), workflowArtifactCreds)
				}
			}
			if dig(s3, "accessKeySecret", "key") != "accessKey" || dig(s3, "secretKeySecret", "key") != "secretKey" {
				t.Errorf("repository secret keys %v/%v; want accessKey/secretKey", dig(s3, "accessKeySecret", "key"), dig(s3, "secretKeySecret", "key"))
			}
			if s3["addressingStyle"] != "path" {
				t.Error("repository is not path-style: virtual-host addressing asks DNS for <bucket>.rustfs.adhar-system.svc, which does not exist")
			}
			if !strings.Contains(argoStr(s3["keyFormat"]), "{{workflow.name}}") {
				t.Errorf("keyFormat %v; the Argo placeholder must survive the composition's own templating", s3["keyFormat"])
			}

			// Never the root credential, never another organisation, anywhere in
			// what reaches the namespace.
			text := mustJSON(cm) + mustJSON(es) + mustJSON(bucket)
			if strings.Contains(text, "root-creds") || strings.Contains(text, "rootUser") || strings.Contains(text, "rootPassword") {
				t.Errorf("the environment's artifact repository names RustFS's root credential: %s", text)
			}
			for _, other := range []string{"acme", "globex", "adhar"} {
				if other != tc.org && strings.Contains(mustJSON(cm)+mustJSON(es), "tenant-"+other) {
					t.Errorf("organisation %s's repository names organisation %s's credentials", tc.org, other)
				}
			}
		})
	}
}

// The Bucket the Environment composes is accepted by the Bucket composition:
// the name carries the organisation's prefix (a tenant Bucket otherwise FAILS),
// and in a tenant namespace its credential is the organisation's.
func TestEnvironmentArtifactBucketPassesTheBucketComposition(t *testing.T) {
	req := workflowEnvRequest("dev", nil, true)
	bucket := composedXR(renderGoTemplate(t, req, "compositions", "env", "local.yaml"), "Bucket")
	if bucket == nil {
		t.Fatal("no Bucket composed")
	}
	bucket["metadata"].(map[string]any)["uid"] = "00000000-0000-0000-0000-000000000001"
	ns := argoStr(dig(bucket, "metadata", "namespace"))
	bReq := map[string]any{
		"observed": map[string]any{"composite": map[string]any{"resource": bucket}},
		"extraResources": map[string]any{"tenantNamespace": map[string]any{"items": []any{map[string]any{"resource": map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": ns, "labels": map[string]any{"adhar.io/organisation": "acme"}},
		}}}}},
	}
	docs := renderGoTemplate(t, bReq, "compositions", "bucket", "local-rustfs.yaml")
	job := composedManifest(docs, "Job", "")
	for _, m := range manifestsOfKind(docs, "Job") {
		job = m
	}
	// The bucket reaches the script as $BUCKET (never spliced into it).
	var bucketEnv string
	if job != nil {
		for _, c := range toSlice(dig(job, "spec", "template", "spec", "containers")) {
			if v := envOf(c.(map[string]any))["BUCKET"]; v != "" {
				bucketEnv = v
			}
		}
	}
	if job == nil || bucketEnv != "acme.shop-dev.workflows" || !strings.Contains(mustJSON(job), `local/$BUCKET`) {
		t.Errorf("the Bucket composition does not create acme.shop-dev.workflows: %s", mustJSON(job))
	}
}

// A long namespace still yields a valid S3 name (at most 63) and XR name.
func TestEnvironmentArtifactNamesStayWithinTheirLimits(t *testing.T) {
	long := "a-very-long-environment-namespace-name-that-goes-on-and-on-dev"
	docs := renderGoTemplate(t, workflowEnvRequest("dev", map[string]any{"name": long}, true), "compositions", "env", "local.yaml")
	bucket := composedXR(docs, "Bucket")
	if bucket == nil {
		t.Fatal("no Bucket composed")
	}
	name := argoStr(dig(bucket, "spec", "parameters", "bucketName"))
	if len(name) > 63 || !strings.HasPrefix(name, "acme.") {
		t.Errorf("bucketName %q: want at most 63 characters, starting acme.", name)
	}
	if xr := argoStr(dig(bucket, "metadata", "name")); len(xr) > 63 || xr == "" {
		t.Errorf("Bucket XR name %q: want 1-63 characters", xr)
	}
	s3, _ := artifactRepo(t, composedManifest(docs, "ConfigMap", "artifact-repositories"))["s3"].(map[string]any)
	if s3["bucket"] != name {
		t.Errorf("repository bucket %v differs from the Bucket's %s", s3["bucket"], name)
	}
}
