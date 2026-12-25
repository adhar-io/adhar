package adharplatform

import (
	"context"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const backupVerifyManifest = "core/velero/manifests/backup-verify.yaml"

// The restore test of a BackupPolicy creates and deletes namespaces as
// adhar-backup-verify. RBAC cannot limit either to the test's own namespaces, so
// the shipped ValidatingAdmissionPolicy does: on a real API server, that identity
// creates, and deletes, only namespaces labelled adhar.io/backup-verify.
func TestTheBackupRestoreTestIdentityReachesOnlyItsOwnNamespaces(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping the envtest API server")
	}
	env := &envtest.Environment{BinaryAssetsDirectory: envtestAssets(t)}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting the test API server: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	ctx := context.Background()
	admin := kubernetes.NewForConfigOrDie(cfg)
	dyn := dynamic.NewForConfigOrDie(cfg)
	for _, ns := range []string{"adhar-system", "payments"} {
		if _, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	resources := map[string]schema.GroupVersionResource{
		"ServiceAccount":                   {Version: "v1", Resource: "serviceaccounts"},
		"Role":                             {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
		"RoleBinding":                      {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
		"ClusterRole":                      {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		"ClusterRoleBinding":               {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
		"ValidatingAdmissionPolicy":        {Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"},
		"ValidatingAdmissionPolicyBinding": {Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"},
	}
	applied := map[string]bool{}
	for _, doc := range manifestDocs(readStackFile(t, backupVerifyManifest)) {
		kind := toString(doc["kind"])
		gvr, ok := resources[kind]
		if !ok {
			t.Fatalf("%s carries a %s this test does not know; add it here", backupVerifyManifest, kind)
		}
		c := dyn.Resource(gvr)
		if ns := toString(dig(doc, "metadata", "namespace")); ns != "" {
			_, err = c.Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: doc}, metav1.CreateOptions{})
		} else {
			_, err = c.Create(ctx, &unstructured.Unstructured{Object: doc}, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatalf("creating %s/%s: %v", kind, metaName(doc), err)
		}
		applied[kind] = true
	}
	for kind := range resources {
		if !applied[kind] {
			t.Fatalf("%s ships no %s", backupVerifyManifest, kind)
		}
	}

	asCfg := rest.CopyConfig(cfg)
	asCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:adhar-system:adhar-backup-verify",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:adhar-system", "system:authenticated"},
	}
	as := kubernetes.NewForConfigOrDie(asCfg)
	labelled := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"adhar.io/backup-verify": "nightly"}}}
	}

	// The API server loads a new policy asynchronously; a dry-run create of an
	// unlabelled namespace shows when it is in force.
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := as.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "unlabelled"}}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("as adhar-backup-verify, creating an unlabelled namespace was never refused by an admission policy (last answer: %v): the ClusterRole alone lets it create and delete any namespace", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	if _, err := as.CoreV1().Namespaces().Create(ctx, labelled("nightly-verify"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("the restore test cannot create its own labelled namespace: %v", err)
	}
	if err := as.CoreV1().Namespaces().Delete(ctx, "nightly-verify", metav1.DeleteOptions{}); err != nil {
		t.Errorf("the restore test cannot delete its own namespace: %v", err)
	}
	for _, ns := range []string{"payments", "adhar-system"} {
		err := as.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}})
		if err == nil {
			t.Errorf("as adhar-backup-verify, deleting namespace %s was admitted", ns)
		} else if !strings.Contains(err.Error(), "may create a namespace only with the label") {
			t.Errorf("deleting namespace %s was refused, but not by the shipped policy: %v", ns, err)
		}
	}
	// Labelling somebody else's namespace to make it deletable: no patch is granted.
	ns, _ := admin.CoreV1().Namespaces().Get(ctx, "payments", metav1.GetOptions{})
	ns.Labels = map[string]string{"adhar.io/backup-verify": "nightly"}
	if _, err := as.CoreV1().Namespaces().Update(ctx, ns, metav1.UpdateOptions{}); err == nil {
		t.Errorf("as adhar-backup-verify, labelling namespace payments was admitted: it could then delete it")
	}

	// What it may do with Velero, and where.
	for _, c := range []struct {
		ns, group, resource, verb string
		want                      bool
	}{
		{"adhar-system", "velero.io", "restores", "create", true},
		{"adhar-system", "velero.io", "backups", "list", true},
		{"adhar-system", "velero.io", "backups", "delete", false},
		{"adhar-system", "velero.io", "schedules", "patch", false},
		{"payments", "velero.io", "restores", "create", false},
		{"adhar-system", "", "secrets", "get", false},
	} {
		r, err := admin.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   asCfg.Impersonate.UserName,
			Groups: asCfg.Impersonate.Groups,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: c.ns, Group: c.group, Resource: c.resource, Verb: c.verb,
			},
		}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if r.Status.Allowed != c.want {
			t.Errorf("adhar-backup-verify %s %s.%s in %s: allowed=%v, want %v", c.verb, c.resource, c.group, c.ns, r.Status.Allowed, c.want)
		}
	}
}
