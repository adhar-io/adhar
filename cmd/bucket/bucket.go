/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

// Package bucket provides `adhar bucket` — self-service S3 object storage.
//
// A bucket is a namespaced `Bucket` XR (platform.adhar.io), the kind a manifest
// or the Console's catalogue asks for (2026-12-02; until then this command made a
// `Storage` with `type: object`, so a bucket made here and one made anywhere
// else were two different objects with different fields). It resolves to a
// bucket in RustFS, the platform's object store, with the versioning, quota and
// lifecycle rule a bucket is useless without, and a connection Secret the
// application binds. In a tenant namespace the bucket is `<organisation>.<name>`
// and its keys are the ORGANISATION's object-store identity, which reaches only
// its own buckets; the composition decides both from the namespace.
//
// Buckets requested by an older release as `Storage` are not listed here; see
// `adhar storage list`.
package bucket

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/logger"

	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/spf13/cobra"
)

const (
	// xrKind and xrPlural address the Bucket XRD (xrd/bucket.xrd.yaml). It has
	// one composition, its defaultCompositionRef, so the request names none: a
	// provider-derived selector would match nothing on a cloud platform.
	xrKind   = "Bucket"
	xrPlural = "buckets"
)

var (
	bucketName      string
	bucketNamespace string
	bucketSize      string
	versioning      bool
	expireDays      int
	public          bool
	keepData        bool
	outputFormat    string
)

// BucketCmd is `adhar bucket`.
var BucketCmd = &cobra.Command{
	Use:     "bucket",
	Aliases: []string{"buckets", "objectstore"},
	Short:   "Self-service S3 object storage for your applications",
	Long: `Request and manage S3 buckets without filing a ticket.

A bucket is an ordinary Kubernetes resource in your namespace (a Bucket), so who
may create one is decided by RBAC you already have. The platform creates it in
its object store and publishes the endpoint, bucket name and where the keys live
as a Secret; bind that Secret to a workload and the application is done.

In a team's namespace the bucket is named <organisation>.<name> and its keys are
your organisation's own object-store identity, which reaches your organisation's
buckets and nothing else.

Examples:
  adhar bucket create uploads -n shop-dev           # acme.uploads, in shop-dev
  adhar bucket create uploads --versioning          # keep old versions of objects
  adhar bucket create artefacts --size 100Gi --expire-after 30
  adhar bucket list -n shop-dev
  adhar bucket status uploads -n shop-dev
  adhar bucket credentials uploads -n shop-dev      # where the keys live
  adhar bucket delete uploads -n shop-dev           # the data is KEPT by default

Related:
  adhar application bind <app> <bucket>   mount the bucket's Secret into a workload
  adhar storage                           block and file volumes (and buckets an
                                          older release requested as Storage)`,
}

func init() {
	BucketCmd.PersistentFlags().StringVarP(&bucketNamespace, "namespace", "n", "", "Namespace (default: the platform namespace)")
	BucketCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "table", "Output format (table, json, yaml)")

	createCmd.Flags().StringVar(&bucketSize, "size", "", "Hard size limit, e.g. 100Gi or 50G (omit for none: the bucket may then fill the store)")
	createCmd.Flags().BoolVar(&versioning, "versioning", false, "Keep previous versions of overwritten objects")
	createCmd.Flags().IntVar(&expireDays, "expire-after", 0, "Delete objects this many days after they are written (0 = keep forever)")
	createCmd.Flags().BoolVar(&public, "public", false, "Anonymous read access from inside the cluster")
	createCmd.Flags().BoolVar(&keepData, "keep-data", true, "Keep the bucket and its objects when the Bucket is deleted")

	BucketCmd.AddCommand(createCmd, listCmd, statusCmd, credentialsCmd, deleteCmd)
}

// ns resolves the namespace a bucket lives in.
func ns() string {
	if bucketNamespace != "" {
		return bucketNamespace
	}
	// The platform namespace: every platform package lives there (ADR-0011), and a
	// bucket requested without a namespace belongs with them.
	return globals.AdharSystemNamespace
}

// quotaGB turns --size into the Bucket's whole-GiB quota. Bare numbers are GiB.
func quotaGB(size string) (int, error) {
	s := strings.TrimSpace(size)
	if s == "" {
		return 0, nil
	}
	mult := 1
	for _, u := range []struct {
		suffix string
		m      int
	}{{"Ti", 1024}, {"T", 1024}, {"Gi", 1}, {"G", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSuffix(s, u.suffix), u.m
			break
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("--size %q: want a whole number of GiB or TiB, e.g. 100Gi or 1Ti", size)
	}
	return n * mult, nil
}

// bucketSpec is the Bucket's spec for the create flags.
func bucketSpec() (map[string]interface{}, error) {
	q, err := quotaGB(bucketSize)
	if err != nil {
		return nil, err
	}
	if expireDays < 0 {
		return nil, fmt.Errorf("--expire-after must be zero or more days")
	}
	p := map[string]interface{}{"versioning": versioning, "public": public}
	if q > 0 {
		p["quotaGB"] = int64(q)
	}
	if expireDays > 0 {
		p["expireAfterDays"] = int64(expireDays)
	}
	if keepData {
		p["deletionPolicy"] = "Orphan"
	} else {
		p["deletionPolicy"] = "Delete"
	}
	return map[string]interface{}{"parameters": p}, nil
}

var createCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Request a new S3 bucket",
	Long: `Request a new S3 bucket.

The name is the Kubernetes resource name and, in the platform namespace, the
bucket name too; in a team's namespace the bucket is <organisation>.<name>. It
must be a valid DNS label: lowercase letters, digits and dashes.

Decide versioning here if the data matters, and set a size: a bucket with no
limit can fill the object store, which takes every bucket down, not just yours.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		bucketName = args[0]
		if err := validateName(bucketName); err != nil {
			return err
		}
		spec, err := bucketSpec()
		if err != nil {
			return err
		}
		obj := helpers.NewDefaultXR(xrKind, bucketName, ns(), spec)

		logger.Info(fmt.Sprintf("▥ Requesting bucket %s in %s", bucketName, ns()))
		if err := helpers.ApplyXR(ctx(cmd), xrPlural, obj); err != nil {
			return fmt.Errorf("requesting bucket %s: %w", bucketName, err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Bucket %s requested in namespace %s", bucketName, ns())))
		helpers.Printf("  connection details will appear in Secret %s-bucket; see: adhar bucket credentials %s\n", bucketName, bucketName)
		return nil
	},
}

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List buckets in the namespace",
	RunE: func(cmd *cobra.Command, args []string) error {
		items, err := listBuckets(ctx(cmd))
		if err != nil {
			return err
		}
		if len(items) == 0 {
			helpers.Printf("No buckets in namespace %s\n", ns())
			return nil
		}
		switch outputFormat {
		case "json":
			return helpers.PrintJSON(items)
		case "yaml":
			return helpers.PrintYAML(items)
		}

		t := helpers.NewTable(helpers.IconStorage+" NAME", "BUCKET", "READY", "SIZE", "VERSIONING", "AGE")
		for _, b := range items {
			t.Row(b.Name, dash(b.Bucket), readyLabel(b.Ready), dash(b.Size), yesNo(b.Versioning), b.Age)
		}
		fmt.Println(t.Render())
		return nil
	},
}

var statusCmd = &cobra.Command{
	Use:   "status <name>",
	Short: "Show one bucket's readiness and connection details",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		b, err := getBucket(ctx(cmd), args[0])
		if err != nil {
			return err
		}
		helpers.Printf("%s %s\n", helpers.IconStorage, b.Name)
		fmt.Printf("  namespace   %s\n", ns())
		fmt.Printf("  bucket      %s\n", dash(b.Bucket))
		fmt.Printf("  ready       %s\n", readyLabel(b.Ready))
		fmt.Printf("  size        %s\n", dash(b.Size))
		fmt.Printf("  versioning  %s\n", yesNo(b.Versioning))
		fmt.Printf("  endpoint    %s\n", dash(b.Endpoint))
		fmt.Printf("  secret      %s\n", dash(b.SecretName))
		if !b.Ready && b.Message != "" {
			// The composition's own words: a bucket that is not ready is usually
			// waiting on a provider credential or a quota, and paraphrasing that
			// loses the detail that identifies which.
			fmt.Printf("  waiting on  %s\n", b.Message)
		}
		return nil
	},
}

var credentialsCmd = &cobra.Command{
	Use:     "credentials <name>",
	Aliases: []string{"creds"},
	Short:   "Show where the bucket's endpoint and keys are published",
	Long: `Show the Secret holding the bucket's endpoint and access keys.

The values are NOT printed. A bucket credential is a live secret, and echoing it
into a terminal puts it in scrollback, shell history and any CI log that captured
the command. Bind the Secret to a workload instead:

  adhar application bind <app> <bucket>

To read it deliberately, ask for the one key you need:
  kubectl -n <namespace> get secret <secret> -o jsonpath='{.data.AWS_ACCESS_KEY_ID}' | base64 -d`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		b, err := getBucket(ctx(cmd), args[0])
		if err != nil {
			return err
		}
		if b.SecretName == "" {
			return fmt.Errorf("bucket %s has not published a credentials Secret yet (ready: %v)", b.Name, b.Ready)
		}
		helpers.Printf("%s %s\n", helpers.IconSecurity, b.SecretName)
		fmt.Printf("  namespace  %s\n", ns())
		if len(b.SecretKeys) > 0 {
			fmt.Printf("  keys       %s\n", strings.Join(b.SecretKeys, ", "))
		}
		fmt.Printf("\n  bind it:   adhar application bind <app> %s\n", b.Name)
		return nil
	},
}

var deleteCmd = &cobra.Command{
	Use:     "delete <name>",
	Aliases: []string{"rm"},
	Short:   "Delete a bucket",
	Long: `Delete a bucket.

Whether the OBJECTS go with it was decided when the bucket was created: by
default (--keep-data) the bucket and everything in it stay in the object store
after the Bucket is deleted, so a stray delete loses no data. A bucket created
with --keep-data=false is removed with its contents.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		client, err := helpers.DynamicClient()
		if err != nil {
			return err
		}
		if err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).
			Delete(ctx(cmd), name, metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("deleting bucket %s: %w", name, err)
		}
		fmt.Println(helpers.CreateSuccess(fmt.Sprintf("Bucket %s deleted from namespace %s", name, ns())))
		return nil
	},
}

func ctx(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}

func validateName(name string) error {
	if name == "" {
		return fmt.Errorf("a bucket name is required")
	}
	if len(name) > 63 {
		return fmt.Errorf("bucket name %q is too long (63 characters maximum)", name)
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' {
			return fmt.Errorf("bucket name %q is not a valid DNS label: use lowercase letters, digits and dashes", name)
		}
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return fmt.Errorf("bucket name %q may not start or end with a dash", name)
	}
	return nil
}

// readyLabel renders the Crossplane Ready condition with the shared state icons.
func readyLabel(ready bool) string {
	if ready {
		return helpers.StateReady("Ready")
	}
	return helpers.StatePending("Pending")
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// bucketInfo is the flattened view the commands print.
type bucketInfo struct {
	Name       string   `json:"name"`
	Bucket     string   `json:"bucket,omitempty"`
	Ready      bool     `json:"ready"`
	Size       string   `json:"size,omitempty"`
	Versioning bool     `json:"versioning"`
	Endpoint   string   `json:"endpoint,omitempty"`
	SecretName string   `json:"secretName,omitempty"`
	SecretKeys []string `json:"secretKeys,omitempty"`
	Message    string   `json:"message,omitempty"`
	Age        string   `json:"age"`
}

func listBuckets(c context.Context) ([]bucketInfo, error) {
	client, err := helpers.DynamicClient()
	if err != nil {
		return nil, err
	}
	list, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).
		List(c, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing buckets in %s: %w", ns(), err)
	}
	out := make([]bucketInfo, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, flatten(&list.Items[i]))
	}
	return out, nil
}

func getBucket(c context.Context, name string) (bucketInfo, error) {
	client, err := helpers.DynamicClient()
	if err != nil {
		return bucketInfo{}, err
	}
	obj, err := client.Resource(helpers.XRGVR(xrPlural)).Namespace(ns()).
		Get(c, name, metav1.GetOptions{})
	if err != nil {
		return bucketInfo{}, fmt.Errorf("reading bucket %s in %s (a bucket an older release made is a Storage: adhar storage list): %w", name, ns(), err)
	}
	return flatten(obj), nil
}

// flatten reads the fields the commands display out of a Bucket.
func flatten(obj *unstructured.Unstructured) bucketInfo {
	params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	vers, _ := params["versioning"].(bool)
	size := ""
	switch q := params["quotaGB"].(type) {
	case int64:
		if q > 0 {
			size = fmt.Sprintf("%dGi", q)
		}
	case float64:
		if q > 0 {
			size = fmt.Sprintf("%dGi", int64(q))
		}
	}
	ready, message := readiness(obj)
	bucket, _, _ := unstructured.NestedString(obj.Object, "status", "bucket")
	endpoint, _, _ := unstructured.NestedString(obj.Object, "status", "endpoint")
	secret, _, _ := unstructured.NestedString(obj.Object, "status", "connectionSecret")
	var keys []string
	if secret != "" {
		// What the composition publishes: where the bucket is, and which Secret
		// and keys hold the credential (referenced, never copied into it).
		keys = []string{"endpoint", "bucket", "region", "credentialsSecret", "accessKeyKey", "secretKeyKey"}
	}
	return bucketInfo{
		Name:       obj.GetName(),
		Bucket:     bucket,
		Ready:      ready,
		Size:       size,
		Versioning: vers,
		Endpoint:   endpoint,
		SecretName: secret,
		SecretKeys: keys,
		Message:    message,
		Age:        duration.HumanDuration(time.Since(obj.GetCreationTimestamp().Time)),
	}
}

// readiness reads the standard Crossplane Ready condition.
func readiness(obj *unstructured.Unstructured) (bool, string) {
	conds, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !found {
		return false, ""
	}
	for _, c := range conds {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if cond["type"] == "Ready" {
			msg, _ := cond["message"].(string)
			if msg == "" {
				msg, _ = cond["reason"].(string)
			}
			return cond["status"] == "True", msg
		}
	}
	return false, ""
}
