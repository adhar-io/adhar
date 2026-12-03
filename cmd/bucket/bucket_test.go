/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package bucket

import (
	"testing"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// `adhar bucket` asks for a Bucket (2026-12-02), not a Storage of type object:
// the kind the Console and manifests use, with the quota and lifecycle rule a
// bucket needs, composed by the XRD's default composition on every platform.
func TestABucketRequestIsABucketThatNamesNoComposition(t *testing.T) {
	bucketSize, versioning, expireDays, public, keepData = "100Gi", true, 30, false, true
	defer func() { bucketSize, versioning, expireDays, public, keepData = "", false, 0, false, true }()
	spec, err := bucketSpec()
	if err != nil {
		t.Fatal(err)
	}
	obj := helpers.NewDefaultXR(xrKind, "uploads", "shop-dev", spec)
	if obj.GetKind() != "Bucket" || xrPlural != "buckets" {
		t.Errorf("the request is a %s (%s); it must be a Bucket", obj.GetKind(), xrPlural)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "crossplane"); found {
		t.Error("the request names a composition; a provider-derived selector matches nothing on a cloud platform")
	}
	p, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	if p["quotaGB"] != int64(100) || p["versioning"] != true || p["expireAfterDays"] != int64(30) || p["deletionPolicy"] != "Orphan" {
		t.Errorf("parameters %v do not carry the flags", p)
	}
	if _, ok := p["type"]; ok {
		t.Error("`type` is a Storage field; a Bucket has none")
	}
	keepData = false
	spec, _ = bucketSpec()
	if dp, _, _ := unstructured.NestedString(spec, "parameters", "deletionPolicy"); dp != "Delete" {
		t.Errorf("--keep-data=false gives deletionPolicy %q, want Delete", dp)
	}
}

func TestSizeBecomesWholeGiB(t *testing.T) {
	for in, want := range map[string]int{"": 0, "100Gi": 100, "50G": 50, "7": 7, "1Ti": 1024, "2T": 2048} {
		if got, err := quotaGB(in); err != nil || got != want {
			t.Errorf("quotaGB(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"10Mi", "1.5Gi", "-3Gi", "0Gi", "lots"} {
		if _, err := quotaGB(bad); err == nil {
			t.Errorf("quotaGB(%q) accepted; a Bucket quota is whole GiB", bad)
		}
	}
}
