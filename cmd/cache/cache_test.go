/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package cache

import (
	"strings"
	"testing"

	"adhar-io/adhar/cmd/helpers"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The one mistake this command must never make is provisioning something other
// than a cache, and since 2026-12-02 the request is a Cache XR — never a
// Database, whose engine default is postgresql.

func TestEngineNeverFallsThroughToADatabase(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"", "valkey", "VALKEY", " valkey "} {
		got, err := normalizeEngine(in)
		if err != nil || got != engineValkey {
			t.Errorf("normalizeEngine(%q) = %q, %v; want valkey", in, got, err)
		}
	}
	// Redis is a Database engine now (the Cache kind is Valkey), and a durable
	// engine is refused outright — each pointing at the command that does it.
	for _, in := range []string{"redis", "postgresql", "postgres", "mysql", "mongodb", "memcached", "valkeyy"} {
		got, err := normalizeEngine(in)
		if err == nil {
			t.Errorf("normalizeEngine(%q) = %q, want an error", in, got)
			continue
		}
		if (in == "postgresql" || in == "redis") && !strings.Contains(err.Error(), "adhar database") {
			t.Errorf("refusing %q should point at the right command, got: %v", in, err)
		}
	}
}

func TestACacheRequestIsACacheThatNamesNoComposition(t *testing.T) {
	cacheReplicas, cacheNodes, cacheMemory, cachePassword = 2, 1, "512Mi", true
	defer func() { cacheReplicas, cacheNodes, cacheMemory, cachePassword = 0, 1, "", false }()
	spec, err := cacheSpec(engineValkey)
	if err != nil {
		t.Fatal(err)
	}
	obj := helpers.NewDefaultXR(xrKind, "sessions", "shop-dev", spec)
	if obj.GetKind() != "Cache" || xrPlural != "caches" {
		t.Errorf("the request is a %s (%s); it must be a Cache", obj.GetKind(), xrPlural)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "crossplane"); found {
		t.Error("the request names a composition; a provider-derived selector matches nothing on a cloud platform")
	}
	p, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	if p["engine"] != "valkey" || p["replicas"] != int64(2) || p["maxMemory"] != "512Mi" || p["password"] != true {
		t.Errorf("parameters %v do not carry the flags", p)
	}
	if _, ok := p["engineVersion"]; ok {
		t.Error("engineVersion is a Database field; the Cache XRD has none")
	}
	for _, bad := range [][2]int{{-1, 1}, {6, 1}, {0, 0}, {0, 7}} {
		cacheReplicas, cacheNodes = bad[0], bad[1]
		if _, err := cacheSpec(engineValkey); err == nil {
			t.Errorf("replicas=%d nodes=%d accepted; outside the XRD's bounds", bad[0], bad[1])
		}
	}
}

func TestFlattenReadsTheCacheStatus(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]interface{}{"int64": int64(3), "float64": float64(3)} {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "sessions"},
			"spec":     map[string]interface{}{"parameters": map[string]interface{}{"engine": "valkey", "replicas": value}},
			"status": map[string]interface{}{
				"host": "sessions.shop-dev.svc.cluster.local", "port": value, "connectionSecret": "sessions-cache",
				"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}},
			},
		}}
		info := flatten(obj)
		if !info.Ready || info.Replicas != 3 || info.Endpoint != "sessions.shop-dev.svc.cluster.local:3" || info.SecretName != "sessions-cache" {
			t.Errorf("numbers as %s: flatten lost detail: %+v", name, info)
		}
	}
}

func TestNameMustBeADNSLabel(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"sessions", "web-cache", "c1", "a-b-c-1"} {
		if err := validateName(ok); err != nil {
			t.Errorf("validateName(%q) rejected a valid name: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Sessions", "web_cache", "-lead", "trail-", "sessions.prod", strings.Repeat("a", 64)} {
		if err := validateName(bad); err == nil {
			t.Errorf("validateName(%q) accepted an invalid name", bad)
		}
	}
}
